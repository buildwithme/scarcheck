package main

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// limitSeam sets a package variable for one test.
func limitSeam[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	t.Cleanup(func() { *p = old })
	*p = v
}

// limitRoomyDisk makes the free-space seam report a big empty disk, for tests about the other limits.
func limitRoomyDisk(t *testing.T) {
	limitSeam(t, &fillSpace, func(string) (uint64, uint64, uint64, error) { return 1 << 50, 1 << 40, 1 << 40, nil })
}

// limitErr fails the test unless err is an HSError with this code and message.
func limitErr(t *testing.T, how string, err error, code, msg string) *HSError {
	t.Helper()
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != code || herr.Message != msg {
		t.Errorf("%s: %#v, want %s %q", how, err, code, msg)
		return nil
	}
	return herr
}

// limitFiles is n top-level files of size bytes, all naming one blob.
func limitFiles(n int, size int64) []fillEntry {
	var es []fillEntry
	for i := range n {
		es = append(es, fillEntry{mode: "100644", typ: "blob", obj: strings.Repeat("a", 40), size: size, path: "f" + strconv.Itoa(i)})
	}
	return es
}

func limitPaths(es []fillEntry) []string {
	var ps []string
	for _, e := range es {
		ps = append(ps, e.path)
	}
	return ps
}

// Files, links and submodules count 1 each, and so does each distinct folder path they need; a
// submodule is a folder.
func TestLimitCountsFoldersAndSubmodules(t *testing.T) {
	limitRoomyDisk(t)
	entries := []fillEntry{
		{mode: "100644", path: "a/b/c.txt", size: 1},
		{mode: "100644", path: "a/b/d.txt", size: 1},
		{mode: "100755", path: "a/e.sh", size: 1},
		{mode: "100644", path: "f.txt", size: 1},
		{mode: "120000", path: "a/l", size: 5},
		{mode: "160000", typ: "commit", path: "s", size: -1},
		{mode: "160000", typ: "commit", path: "a/b/sub", size: -1},
	}
	// 4 files, 1 link and the folders a, a/b, s and a/b/sub: 9, while the entries alone are 7
	limitSeam(t, &fillMaxCount, 9)
	if kept, err := checkLimits(entries, &fillSkips{}); err != nil || len(kept) != len(entries) {
		t.Errorf("9 at a cap of 9: %d kept, %v", len(kept), err)
	}
	fillMaxCount = 8
	_, err := checkLimits(entries, &fillSkips{})
	limitErr(t, "entries under the cap, entries and folders over it", err, "SC002", "Scarcheck does not replay this commit: more than 8 files and folders")

	var subs []fillEntry
	for i := range 9 {
		subs = append(subs, fillEntry{mode: "160000", typ: "commit", path: "s" + strconv.Itoa(i), size: -1})
	}
	_, err = checkLimits(subs, &fillSkips{})
	limitErr(t, "9 submodules at a cap of 8", err, "SC002", "Scarcheck does not replay this commit: more than 8 files and folders")
	for i := range subs {
		subs[i].path = "s"
	}
	_, err = checkLimits(subs, &fillSkips{})
	limitErr(t, "9 submodules all named s at a cap of 8", err, "SC002", "Scarcheck does not replay this commit: more than 8 files and folders")
}

// Counting stops at the first count past the cap: entries after it are not looked at.
func TestLimitCountStopsAtTheCap(t *testing.T) {
	limitRoomyDisk(t)
	limitSeam(t, &fillMaxCount, 10)
	looked := 0
	limitSeam(t, &fillLookSeam, func(fillEntry) { looked++ })
	_, err := checkLimits(limitFiles(1000, 1), &fillSkips{})
	limitErr(t, "1000 files at a cap of 10", err, "SC002", "Scarcheck does not replay this commit: more than 10 files and folders")
	if looked != 11 {
		t.Errorf("looked at %d entries, want 11: counting went on past the cap", looked)
	}
}

// Sizes count per entry: one 1 KB blob named by 1025 entries is over a 1 MB cap.
func TestLimitSizesCountPerEntry(t *testing.T) {
	limitRoomyDisk(t)
	limitSeam(t, &fillMaxBytes, 1<<20)
	es := limitFiles(1025, 1024) // one object id for all
	_, err := checkLimits(es, &fillSkips{})
	limitErr(t, "one 1 KB blob named 1025 times", err, "SC002", "Scarcheck does not replay this commit: more than 1 GB of files")
	if kept, err := checkLimits(es[:1024], &fillSkips{}); err != nil || len(kept) != 1024 {
		t.Errorf("exactly the cap: %d kept, %v", len(kept), err)
	}
}

// A file over the per-file cap and a link blob over 1023 bytes leave the list, so the fill's
// reader never gets them, are listed in the skips, and count nothing toward the total.
func TestLimitSkipsBigBlobs(t *testing.T) {
	limitRoomyDisk(t)
	limitSeam(t, &fillMaxFile, 100)
	limitSeam(t, &fillMaxBytes, 150)
	entries := []fillEntry{
		{mode: "100644", path: "big", size: 101},
		{mode: "100755", path: "ok", size: 100},
		{mode: "120000", path: "long", size: 1024},
		{mode: "120000", path: "short", size: 1023},
	}
	var skips fillSkips
	kept, err := checkLimits(entries, &skips)
	if err != nil || !slices.Equal(limitPaths(kept), []string{"ok", "short"}) ||
		!slices.Equal(skips.big, []string{"big"}) || !slices.Equal(skips.links, []string{"long"}) {
		t.Errorf("kept %q, skips %+v, %v; want ok and short kept, big and long skipped", limitPaths(kept), skips, err)
	}
}

// A path of 65 parts is refused, with the path escaped; 64 parts pass.
func TestLimitDepth(t *testing.T) {
	limitRoomyDisk(t)
	deep := strings.Repeat("d/", 63) + "x"
	if _, err := checkLimits([]fillEntry{{mode: "100644", path: deep, size: 1}}, &fillSkips{}); err != nil {
		t.Errorf("64 parts: %v", err)
	}
	deep = strings.Repeat("d/", 64) + "x\ny"
	_, err := checkLimits([]fillEntry{{mode: "100644", path: deep, size: 1}}, &fillSkips{})
	limitErr(t, "65 parts", err, "SC002", "Scarcheck does not replay this commit: a path in this commit is too deep: "+visible(deep))
}

// Free space: each file's size rounded up to 4096 (skipped files 0), 4096 for each folder,
// submodule and link, and 512 MB; inodes: files, folders and links plus 1000, where the disk
// counts inodes. The disk asked is the absolute temp folder.
func TestLimitFreeSpace(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	var asked string
	disk := func(free, inodes, freeInodes uint64) {
		limitSeam(t, &fillSpace, func(dir string) (uint64, uint64, uint64, error) {
			asked = dir
			return free, inodes, freeInodes, nil
		})
	}
	thousand := limitFiles(1000, 1)
	need := uint64(1000*4096 + 512<<20)
	disk(need, 0, 0)
	if _, err := checkLimits(thousand, &fillSkips{}); err != nil {
		t.Errorf("1000 one-byte files with exactly their need free: %v", err)
	}
	if asked != tmpdir {
		t.Errorf("free space asked of %q, want %q", asked, tmpdir)
	}
	disk(need-1, 0, 0)
	_, err := checkLimits(thousand, &fillSkips{})
	if herr := limitErr(t, "1 byte less free", err, "SC015", "The replay could not fill its files: not enough free disk space: 516 MB needed, 515 MB free"); herr != nil && herr.Exit != 1 {
		t.Errorf("exit %d, want 1", herr.Exit)
	}

	mixed := []fillEntry{
		{mode: "100644", path: "d/x", size: 1},
		{mode: "120000", path: "l", size: 3},
		{mode: "160000", typ: "commit", path: "s", size: -1},
		{mode: "100644", path: "big", size: fillMaxFile + 1},
	}
	need = 4*4096 + 512<<20 // x, the folder d, the submodule s and the link l; big is skipped
	disk(need, 0, 0)
	if _, err := checkLimits(mixed, &fillSkips{}); err != nil {
		t.Errorf("a file, a folder, a submodule, a link and a skipped file with exactly their need free: %v", err)
	}
	disk(need-1, 0, 0)
	if _, err := checkLimits(mixed, &fillSkips{}); err == nil {
		t.Error("a file, a folder, a submodule, a link and a skipped file with 1 byte less free passed")
	}

	disk(1<<50, 1<<30, 2000)
	if _, err := checkLimits(thousand, &fillSkips{}); err != nil {
		t.Errorf("1000 files with 2000 free inodes: %v", err)
	}
	disk(1<<50, 1<<30, 1999)
	_, err = checkLimits(thousand, &fillSkips{})
	limitErr(t, "1000 files with 1999 free inodes", err, "SC015", "The replay could not fill its files: not enough free inodes")
	disk(1<<50, 1<<30, 1003)
	if _, err := checkLimits(mixed, &fillSkips{}); err == nil {
		t.Error("a file, two folders and a link with 1003 free inodes passed, want 1004 needed")
	}
	disk(1<<50, 0, 0)
	if _, err := checkLimits(thousand, &fillSkips{}); err != nil {
		t.Errorf("a disk that counts no inodes: %v", err)
	}

	limitSeam(t, &fillSpace, func(string) (uint64, uint64, uint64, error) {
		return 0, 0, 0, &os.PathError{Op: "statfs", Path: "a\nb", Err: syscall.EIO}
	})
	_, err = checkLimits(thousand, &fillSkips{})
	limitErr(t, "statfs failing", err, "SC015", "The replay could not fill its files: the free space of the temp folder's disk cannot be read: "+syscall.EIO.Error())
}

// dfRow is df's line for dir, its numbers keyed by df's header in lower case; it fails without key.
func dfRow(t *testing.T, dir, key string, args ...string) map[string]uint64 {
	t.Helper()
	out, err := exec.Command("df", append(args, dir)...).Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	head, row := strings.Fields(lines[0]), strings.Fields(lines[len(lines)-1])
	nums := map[string]uint64{}
	for i := 0; i < len(head) && i < len(row); i++ {
		if n, err := strconv.ParseUint(row[i], 10, 64); err == nil {
			nums[strings.ToLower(head[i])] = n
		}
	}
	if _, ok := nums[key]; !ok {
		t.Fatalf("df %s %s has no %s: %q", strings.Join(args, " "), dir, key, out)
	}
	return nums
}

// freeSpace reads the disk df reads: the bytes df shows as available (on Linux that leaves out
// the root's reserve; APFS keeps none), and the inodes where df shows any; it fails on a missing
// folder. df runs before and after each read, and up to 5 times, as other test runs write meanwhile.
func TestLimitFreeSpaceMatchesDf(t *testing.T) {
	dir := t.TempDir()
	inodeArgs := []string{"-Pi"}
	if runtime.GOOS == "darwin" {
		inodeArgs = []string{"-i"} // macOS df -P drops the inode columns
	}
	between := func(got, a, b, slack uint64) bool { return got+slack >= min(a, b) && got <= max(a, b)+slack }
	var wrong []string
	for range 5 {
		k1, i1 := dfRow(t, dir, "available", "-Pk"), dfRow(t, dir, "ifree", inodeArgs...)
		free, inodes, freeInodes, err := freeSpace(dir)
		if err != nil {
			t.Fatal(err)
		}
		k2, i2 := dfRow(t, dir, "available", "-Pk"), dfRow(t, dir, "ifree", inodeArgs...)
		wrong = nil
		if !between(free>>10, k1["available"], k2["available"], 128<<10) {
			wrong = append(wrong, fmt.Sprintf("free %d KB, df says %d to %d KB available", free>>10, k1["available"], k2["available"]))
		}
		if all1, all2 := i1["iused"]+i1["ifree"], i2["iused"]+i2["ifree"]; all1 > 0 {
			if !between(inodes, all1, all2, all1/100) || !between(freeInodes, i1["ifree"], i2["ifree"], all1/100) {
				wrong = append(wrong, fmt.Sprintf("%d inodes, %d free; df says %d to %d, %d to %d free", inodes, freeInodes, all1, all2, i1["ifree"], i2["ifree"]))
			}
		}
		if freeInodes > inodes {
			wrong = append(wrong, fmt.Sprintf("%d free inodes of %d", freeInodes, inodes))
		}
		if wrong == nil {
			break
		}
	}
	for _, w := range wrong {
		t.Error(w)
	}
	if _, _, _, err := freeSpace(filepath.Join(dir, "missing")); !errors.Is(err, syscall.ENOENT) {
		t.Errorf("a missing folder: %v, want ENOENT", err)
	}
}

// Bavail*Bsize saturates instead of wrapping on a file system that reports odd numbers.
func TestLimitMulSat(t *testing.T) {
	if got := mulSat(3, 4096); got != 3*4096 {
		t.Errorf("3*4096 = %d", got)
	}
	if got := mulSat(1<<40, 1<<30); got != math.MaxUint64 {
		t.Errorf("2^40*2^30 = %d, want the largest uint64", got)
	}
}

// kernelPath gives the folder's real path: links resolved and, where the disk ignores case,
// the letter case on disk.
func TestLimitKernelPath(t *testing.T) {
	base := t.TempDir()
	inner := filepath.Join(base, "CaseDir", "Inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(inner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "CaseDir"), filepath.Join(base, "via")); err != nil {
		t.Fatal(err)
	}
	pathOf := func(p string) (string, error) {
		d, err := os.OpenFile(p, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return "", err
		}
		defer d.Close()
		return kernelPath(d)
	}
	if got, err := pathOf(filepath.Join(base, "via", "Inner")); err != nil || got != want {
		t.Errorf("through a link: %q, %v; want %q", got, err, want)
	}
	t.Run("letter case", func(t *testing.T) {
		got, err := pathOf(filepath.Join(base, "casedir", "inner"))
		if errors.Is(err, os.ErrNotExist) {
			t.Skip("the temp disk is case-sensitive")
		}
		if err != nil || got != want {
			t.Errorf("opened as casedir/inner: %q, %v; want %q", got, err, want)
		}
	})
}

// The 1024-byte rule counts the real <tmp>/wt/ in front of each path: 1023 passes, 1024 is
// refused with the path escaped (macOS PATH_MAX counts the NUL). checkTemp sets tmp to the real
// path, dir and the deadline.
func TestLimitPathLength(t *testing.T) {
	made := filepath.Join(t.TempDir(), "scar-verify-1")
	if err := os.Mkdir(made, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(made)
	if err != nil {
		t.Fatal(err)
	}
	room := 1023 - len(real+"/wt/")
	at := fillEntry{mode: "100644", path: strings.Repeat("a", room)}
	over := fillEntry{mode: "100644", path: "\n" + strings.Repeat("b", room)}
	fl := &fill{tmp: made}
	start := time.Now()
	if err := checkTemp(fl, []fillEntry{at}); err != nil {
		t.Fatalf("a path of 1023 bytes: %v", err)
	}
	if fl.tmp != real || fl.dir != real+"/wt" || fl.until.Before(start.Add(60*time.Second)) || fl.until.After(time.Now().Add(60*time.Second)) {
		t.Errorf("tmp %q, dir %q, until in %v; want %q, its wt and 60 s", fl.tmp, fl.dir, time.Until(fl.until), real)
	}
	err = checkTemp(&fill{tmp: made}, []fillEntry{at, over})
	limitErr(t, "a path of 1024 bytes", err, "SC002", "Scarcheck does not replay this commit: a path in this commit is too long: "+visible(over.path))
}

// The temp folder opens only as a folder and never through a link; a failed open names only the
// errno, never the raw path; checkTemp then sets nothing.
func TestLimitTempOpenRules(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		how, tmp string
		want     []string
	}{
		// macOS and Linux judge O_DIRECTORY on the link itself, before O_NOFOLLOW's ELOOP
		{"a link to a folder", link, []string{syscall.ENOTDIR.Error()}},
		{"a regular file", file, []string{syscall.ENOTDIR.Error()}},
		{"a missing x\\ny", filepath.Join(base, "x\ny"), []string{syscall.ENOENT.Error()}},
	} {
		fl := &fill{tmp: c.tmp}
		err := checkTemp(fl, nil)
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "SC015" || !slices.ContainsFunc(c.want, func(w string) bool {
			return herr.Message == "The replay could not fill its files: the temp folder cannot be opened: "+w
		}) {
			t.Errorf("%s: %#v, want SC015 ending in one of %q", c.how, err, c.want)
		}
		if fl.tmp != c.tmp || fl.dir != "" || !fl.until.IsZero() {
			t.Errorf("%s: tmp %q, dir %q, until %v; want them unchanged", c.how, fl.tmp, fl.dir, fl.until)
		}
	}
}

// A temp folder whose name holds ":" and a newline gives one line, the path escaped.
func TestLimitTempPathEscaped(t *testing.T) {
	made := filepath.Join(t.TempDir(), "a:\nb", "scar-verify-1")
	if err := os.MkdirAll(made, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(made)
	if err != nil {
		t.Fatal(err)
	}
	err = checkTemp(&fill{tmp: made}, nil)
	herr := limitErr(t, "a folder named a:\\nb", err, "SC015", "The replay could not fill its files: the temp folder's path holds a \":\": "+visible(real))
	if herr != nil && (strings.Contains(herr.Message, "\n") || !strings.Contains(herr.Message, `a:\nb/scar-verify-1`)) {
		t.Errorf("%q, want one line with the newline escaped", herr.Message)
	}
}

// The kernel's path must still name the open folder: a path to another folder, or Linux's stale
// "<path> (deleted)", is refused and sets nothing.
func TestLimitTempPathNamesTheFolder(t *testing.T) {
	base := t.TempDir()
	made, other := filepath.Join(base, "scar-verify-1"), filepath.Join(base, "other")
	for _, d := range []string{made, other} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	real, err := filepath.EvalSymlinks(made)
	if err != nil {
		t.Fatal(err)
	}
	realOther, err := filepath.EvalSymlinks(other)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ how, path, reason string }{
		{"another folder", realOther, "it names another folder"},
		{"a stale /proc text", real + " (deleted)", syscall.ENOENT.Error()},
	} {
		limitSeam(t, &fillKernelPath, func(*os.File) (string, error) { return c.path, nil })
		fl := &fill{tmp: made}
		err := checkTemp(fl, nil)
		limitErr(t, c.how, err, "SC015", "The replay could not fill its files: the temp folder's real path cannot be read: "+c.reason)
		if fl.tmp != made || fl.dir != "" || !fl.until.IsZero() {
			t.Errorf("%s: tmp %q, dir %q, until %v; want them unchanged", c.how, fl.tmp, fl.dir, fl.until)
		}
	}
	limitSeam(t, &fillKernelPath, func(*os.File) (string, error) { return real, nil })
	if err := checkTemp(&fill{tmp: made}, nil); err != nil {
		t.Errorf("the folder's own path: %v", err)
	}
}

// A ":" in the temp folder's real path is SC015 with its Fix, also when TMPDIR is a link to such
// a folder, and the fill leaves nothing behind.
func TestLimitTempPathColon(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	rev := f.git(dir, "rev-parse", "HEAD")
	base := t.TempDir()
	colon := filepath.Join(base, "a:b")
	if err := os.Mkdir(colon, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "plain")
	if err := os.Symlink(colon, link); err != nil {
		t.Fatal(err)
	}
	for _, tmpdir := range []string{colon, link} {
		t.Setenv("TMPDIR", tmpdir)
		_, err := fillTree(dir, rev)
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "SC015" || herr.Exit != 1 ||
			!strings.HasPrefix(herr.Message, "The replay could not fill its files: the temp folder's path holds a \":\": ") ||
			!strings.Contains(herr.Message, "/a:b/scar-verify-") || !slices.Equal(herr.Fix, []string{"Set TMPDIR to a folder whose path has no \":\""}) {
			t.Errorf("TMPDIR %s: %#v, want SC015 for the \":\"", tmpdir, err)
		}
		if left, err := os.ReadDir(colon); err != nil || len(left) > 0 {
			t.Errorf("TMPDIR %s left %v (%v)", tmpdir, left, err)
		}
	}
}

// A relative TMPDIR gives a fill whose tmp and dir are the real absolute paths, and the free
// space is read of the absolute temp folder.
func TestLimitTempRelative(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	rev := f.git(dir, "rev-parse", "HEAD")
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "rel"), 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(filepath.Join(base, "rel"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	t.Setenv("TMPDIR", "rel")
	var asked string
	limitSeam(t, &fillSpace, func(d string) (uint64, uint64, uint64, error) {
		asked = d
		return freeSpace(d)
	})
	fl, err := fillTree(dir, rev)
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	if fl.tmp != filepath.Join(real, filepath.Base(fl.tmp)) || fl.dir != fl.tmp+"/wt" {
		t.Errorf("tmp %q, dir %q; want them under %q", fl.tmp, fl.dir, real)
	}
	a, err1 := os.Stat(asked)
	b, err2 := os.Stat(real)
	if !filepath.IsAbs(asked) || err1 != nil || err2 != nil || !os.SameFile(a, b) {
		t.Errorf("free space asked of %q, want the absolute temp folder", asked)
	}
}

// fillStep: the seam first, then the deadline; no deadline before checkTemp sets one.
func TestLimitStepDeadline(t *testing.T) {
	timeErr := "The replay could not fill its files: filling the files took longer than 60 s"
	if err := fillStep(&fill{}); err != nil {
		t.Errorf("no deadline yet: %v", err)
	}
	fl := &fill{until: time.Now().Add(time.Hour)}
	if err := fillStep(fl); err != nil {
		t.Errorf("before the deadline: %v", err)
	}
	fl.until = time.Now().Add(-time.Second)
	limitErr(t, "past the deadline", fillStep(fl), "SC015", timeErr)
	fl.until = time.Now().Add(time.Hour)
	limitSeam(t, &fillStepSeam, func(f *fill) { f.until = time.Now().Add(-time.Second) })
	limitErr(t, "a seam that ran past the deadline", fillStep(fl), "SC015", timeErr)
}

// The deadline through its seam: the fill stops with SC015 and leaves nothing behind.
func TestLimitDeadlineLeavesNothing(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	limitSeam(t, &fillDeadline, 0)
	_, err := fillTree(dir, f.git(dir, "rev-parse", "HEAD"))
	limitErr(t, "a deadline of 0", err, "SC015", "The replay could not fill its files: filling the files took longer than 60 s")
	if left, err := os.ReadDir(tmpdir); err != nil || len(left) > 0 {
		t.Errorf("the timed-out fill left %v (%v)", left, err)
	}
}

// Past until, a failed read is the fill's SC015, not the runner's SC002 about the repo; before
// it, the read's own error stays.
func TestLimitBlobPastUntil(t *testing.T) {
	soon := time.Now().Add(time.Hour)
	fl := &fill{tree: &objTree{blobs: map[string]string{"bad": "not an id"}, until: soon}, until: soon}
	_, err := fl.blob("bad")
	var herr *HSError
	if err == nil || errors.As(err, &herr) {
		t.Errorf("a bad object id before until: %#v, want its own error", err)
	}
	past := time.Now().Add(-time.Second)
	fl = &fill{tree: &objTree{blobs: map[string]string{"ok": strings.Repeat("a", 40)}, until: past}, until: past}
	_, err = fl.blob("ok")
	limitErr(t, "the reader's deadline past until", err, "SC015", "The replay could not fill its files: filling the files took longer than 60 s")
}

// --- a cancel stops the fill for good: the cancel flag sticks, so each case runs in a child ---

// limitChildStops prints why the fill did not stop: it returned, or kept tmp or the writing mark.
func limitChildStops(f *fill, returned chan string) {
	for end := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		select {
		case r := <-returned:
			fmt.Println("returned after the cancel:", r)
			return
		default:
		}
		cancelReg.Lock()
		writing := cancelReg.writing
		cancelReg.Unlock()
		if _, err := os.Lstat(f.tmp); errors.Is(err, fs.ErrNotExist) && !writing {
			break
		}
		if time.Now().After(end) {
			fmt.Println("after a minute: tmp still there or the writer still marked")
			return
		}
	}
	select {
	case r := <-returned:
		fmt.Println("returned after the cancel:", r)
	case <-time.After(2 * time.Second):
	}
}

func limitChild(t *testing.T, mode string) {
	f := &fill{made: map[string]bool{}}
	returned := make(chan string, 1)
	switch mode {
	case "late": // cancelled and past the deadline: the cancel wins
		if err := makeTemp(f); err != nil {
			panic(err)
		}
		if err := checkTemp(f, nil); err != nil {
			panic(err)
		}
		cancelAll()
		setWriting(true)
		f.until = time.Now().Add(-time.Second)
		go func() { returned <- fmt.Sprint(fillStep(f)) }()
		limitChildStops(f, returned)
	case "blob": // the cancel lands during a blob read, which then fails past the deadline: the cancel wins
		fx := newFixture(t)
		dir := filepath.Join(t.TempDir(), "r")
		fx.repo(dir, map[string]string{"a": "a\n", "b": "b\n"})
		if err := makeTemp(f); err != nil {
			panic(err)
		}
		if err := checkTemp(f, nil); err != nil {
			panic(err)
		}
		f.tree = &objTree{root: dir, until: f.until,
			blobs: map[string]string{"a": fx.git(dir, "rev-parse", "HEAD:a"), "b": fx.git(dir, "rev-parse", "HEAD:b")}}
		if b, err := f.blob("a"); err != nil || string(b) != "a\n" {
			panic(fmt.Sprint("the read before the cancel: ", err))
		}
		setWriting(true)
		fillBlobSeam = func(string) {
			cancelAll()
			f.until = time.Now().Add(-time.Second)
			f.tree.batch.cmd.Process.Kill()
		}
		go func() {
			_, err := f.blob("b")
			returned <- fmt.Sprint(err)
		}()
		limitChildStops(f, returned)
	case "tree": // a step of fillTree fails after the cancel
		fx := newFixture(t)
		dir := filepath.Join(t.TempDir(), "r")
		fx.repo(dir, map[string]string{"a": "a\n"})
		rev := fx.git(dir, "rev-parse", "HEAD")
		failed := make(chan bool, 1)
		fillSpace = func(string) (uint64, uint64, uint64, error) {
			failed <- true
			return 0, 0, 0, syscall.EIO
		}
		cancelAll()
		go func() {
			_, err := fillTree(dir, rev)
			returned <- fmt.Sprint(err)
		}()
		select {
		case <-failed:
		case r := <-returned:
			fmt.Println("returned before its failing step:", r)
		case <-time.After(time.Minute):
			fmt.Println("the failing step never ran")
		}
		select {
		case r := <-returned:
			fmt.Println("returned after the cancel:", r)
		case <-time.After(2 * time.Second):
		}
		if ents, _ := filepath.Glob(filepath.Join(os.TempDir(), "scar-verify-*")); len(ents) > 0 {
			fmt.Println("a fill was made after the cancel:", ents)
		}
	case "temp": // a step of fillTree fails after the temp folder exists, the cancel in first
		fx := newFixture(t)
		dir := filepath.Join(t.TempDir(), "r")
		fx.repo(dir, map[string]string{"a": "a\n"})
		rev := fx.git(dir, "rev-parse", "HEAD")
		made := make(chan string, 1)
		fillKernelPath = func(d *os.File) (string, error) {
			cancelAll()
			made <- d.Name()
			return "", syscall.EIO
		}
		go func() {
			_, err := fillTree(dir, rev)
			returned <- fmt.Sprint(err)
		}()
		select {
		case tmp := <-made:
			limitChildStops(&fill{tmp: tmp}, returned)
		case r := <-returned:
			fmt.Println("returned before its failing step:", r)
		case <-time.After(time.Minute):
			fmt.Println("the failing step never ran")
		}
	}
	fmt.Println("done")
	os.Exit(0)
}

// Only a cancelling signal holds a failed fill up for the handler: a git killed by SIGKILL, and on
// Linux the SIGPIPE a write to the dead batch reader raises, fail it at once.
func TestLimitOtherSignalsDoNotWait(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	fx := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fx.repo(dir, map[string]string{"a": "a\n"})
	rev := fx.git(dir, "rev-parse", "HEAD")
	limitSeam(t, &gitStarted, nil)
	for _, target := range []string{"ls-tree", "cat-file"} {
		var killed time.Time
		gitStarted = func(c *exec.Cmd) {
			if slices.Contains(c.Args, target) {
				c.Process.Kill()
				killed = time.Now()
			}
		}
		f, err := fillTree(dir, rev)
		if err == nil {
			f.done()
			t.Fatalf("%s killed: the fill passed", target)
		}
		if took := time.Since(killed); killed.IsZero() || took > 500*time.Millisecond {
			t.Errorf("%s killed by SIGKILL: the fill failed %v later, want at once (%v)", target, took, err)
		}
	}
}

// A batch reader killed by a signal fails with the runner's HSError, which every caller finds,
// and with git's exit, which the fill reads to tell a cancel from a broken repo.
func TestLimitBatchErrorKeepsHowGitDied(t *testing.T) {
	fx := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fx.repo(dir, map[string]string{"a": "a\n"})
	tree, err := commitTree(dir, fx.git(dir, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	limitSeam(t, &gitStarted, func(c *exec.Cmd) {
		if slices.Contains(c.Args, "cat-file") {
			c.Process.Signal(syscall.SIGINT)
		}
	})
	_, err = tree.Read("a")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || !diedOfCancel(ee.ProcessState) {
		t.Errorf("the read's error %#v holds no exit by SIGINT", err)
	}
	limitErr(t, "the read", err, "SC002", "git stopped halfway through a file in this repo")
	if got := replayErr(err); got.Code != "SC002" || got.Message != "git stopped halfway through a file in this repo" {
		t.Errorf("replayErr: %#v, want the runner's SC002", got)
	}
}

// The SIGTERM scar sends git itself, past the output cap or for an out-of-step answer, is no cancel:
// run then prints its error at once instead of waiting for a handler.
func TestLimitOwnSIGTERMIsNoCancel(t *testing.T) {
	t.Run("a call past the cap", func(t *testing.T) {
		limitSeam(t, &gitOutCap, 1024)
		useGitCandidates(t, fakeGit(t, "printf '%070000d' 0\nexec sleep 30\n"))
		gitCancelKill.Store(false)
		if _, err := runGit(fakeRepo(t), "ls-tree", "-r", "-z", "--full-tree", "HEAD"); err == nil {
			t.Fatal("a call past the cap passed")
		}
		if gitCancelKill.Load() {
			t.Error("the SIGTERM at the cap counts as a cancel")
		}
	})
	t.Run("the batch reader past the cap", func(t *testing.T) {
		fx := newFixture(t)
		dir := filepath.Join(t.TempDir(), "r")
		fx.repo(dir, map[string]string{"big": strings.Repeat("x", 1<<20)})
		tree, err := commitTree(dir, fx.git(dir, "rev-parse", "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		limitSeam(t, &gitOutCap, gitOutCap)
		limitSeam(t, &gitStarted, func(c *exec.Cmd) {
			if slices.Contains(c.Args, "cat-file") {
				gitOutCap = 1024 // only now: the config reads before it print more
			}
		})
		gitCancelKill.Store(false)
		if _, err := tree.Read("big"); !errors.Is(err, errObjectTooBig) {
			t.Fatalf("a blob past the cap: %v", err)
		}
		tree.Close()
		if gitCancelKill.Load() {
			t.Error("the SIGTERM for a blob nobody reads counts as a cancel")
		}
	})
	t.Run("run starts with no kill recorded", func(t *testing.T) {
		gitCancelKill.Store(true)
		start := time.Now()
		var out, errb strings.Builder
		if code := run([]string{"lessons", "--no-such-flag"}, &out, &errb); code != 2 {
			t.Fatalf("exit %d, want the usage error:\n%s", code, errb.String())
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Errorf("an earlier command's kill held this one up %v", took)
		}
	})
}

// After a cancel no step of the fill returns, so main never prints an error or exits before the
// signal handler's 130: fillStep (also past the deadline), a blob read that fails (also past the
// deadline), and fillTree before and after the temp folder exists, which is then gone.
func TestLimitCancelStopsTheFill(t *testing.T) {
	if mode := os.Getenv("SCAR_LIMIT_CHILD"); mode != "" {
		limitChild(t, mode)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"late", "blob", "tree", "temp"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(exe, "-test.run=^TestLimitCancelStopsTheFill$")
			cmd.Env = append(os.Environ(), "SCAR_LIMIT_CHILD="+mode, "TMPDIR="+t.TempDir())
			var out strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			timer := time.AfterFunc(3*time.Minute, func() { cmd.Process.Kill() })
			defer timer.Stop()
			if err := cmd.Wait(); err != nil || out.String() != "done\n" {
				t.Errorf("%v:\n%s", err, out.String())
			}
		})
	}
}

// --- the temp folder and its walk, damaged objects, the sweep and the writing mark ---

// checkLimits needs the working folder only for a relative TMPDIR, so when that folder cannot be
// found the Fix asks for an absolute TMPDIR, as makeTemp's does.
func TestLimitRelativeTMPDIRWithoutAWorkingFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a folder of mode 0000, so the working folder is always found")
	}
	wd := filepath.Join(t.TempDir(), "wd")
	if err := os.Mkdir(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(wd)
	// a working folder that cannot be looked up: Getwd fails as for a removed one, which macOS still names
	if err := os.Chmod(wd, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(wd, 0o755) })
	if _, err := os.Getwd(); err == nil {
		t.Fatal("positive control: the working folder is found")
	}
	t.Setenv("TMPDIR", "rel")
	limitRoomyDisk(t)
	_, err := checkLimits(limitFiles(1, 1), &fillSkips{})
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "SC015" || !strings.HasPrefix(herr.Message, "The replay could not fill its files: the temp folder cannot be found: ") ||
		!slices.Equal(herr.Fix, []string{"Set TMPDIR to an absolute path"}) {
		t.Errorf("a relative TMPDIR with the working folder gone: %#v, want SC015 asking for an absolute TMPDIR", err)
	}
}

// A blob git finds damaged (a bad checksum in its loose object or in a pack, or a loose object cut
// short) is SC012 naming the object, through the fill and through a grep check's reader, never SC002 about the repo.
func TestLimitDamagedObjectIsMissing(t *testing.T) {
	for _, how := range []string{"loose", "packed", "cut"} {
		t.Run(how, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			fx := newFixture(t)
			dir := filepath.Join(t.TempDir(), "r")
			fx.repo(dir, map[string]string{"a.txt": strings.Repeat("a line of the blob git will find damaged\n", 50)})
			rev := fx.git(dir, "rev-parse", "HEAD")
			obj := fx.git(dir, "rev-parse", "HEAD:a.txt")
			file, at := filepath.Join(dir, ".git", "objects", obj[:2], obj[2:]), -1
			if how == "packed" {
				fx.git(dir, "repack", "-adq")
				idx, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.idx"))
				if len(idx) != 1 || fileExists(file) {
					t.Fatalf("positive control: repack left %q and the loose object (%v)", idx, fileExists(file))
				}
				file = strings.TrimSuffix(idx[0], ".idx") + ".pack"
				for _, ln := range lines(fx.git(dir, "verify-pack", "-v", idx[0])) {
					// <id> <type> <size> <size in pack> <offset>
					if f := strings.Fields(ln); len(f) >= 5 && f[0] == obj {
						inPack, _ := strconv.Atoi(f[3])
						offset, _ := strconv.Atoi(f[4])
						at = offset + inPack - 1
					}
				}
				if at < 0 {
					t.Fatalf("positive control: verify-pack does not list %s", obj)
				}
			}
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case how == "cut":
				b = b[:20] // the header still reads, the content does not
			case at < 0:
				b[len(b)-1] ^= 0xff // the loose object's own zlib checksum
			default:
				b[at] ^= 0xff // the packed object's own zlib checksum
			}
			if err := os.Chmod(file, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := fx.cmd(dir, "cat-file", "blob", obj).CombinedOutput(); err == nil {
				t.Fatalf("positive control: git reads the damaged blob:\n%s", out)
			}
			if how == "cut" {
				batch := fx.cmd(dir, "cat-file", "--batch")
				batch.Stdin = strings.NewReader(obj + "\n")
				var stderr strings.Builder
				batch.Stderr = &stderr
				batch.Run()
				if se := stderr.String(); !strings.Contains(se, "unable to stream") || strings.Contains(se, "inflate") || strings.Contains(se, "is corrupt") {
					t.Fatalf("positive control: for the cut object git says %q, want only \"unable to stream\"", se)
				}
			}
			msg := "A file of this commit is not in this clone: a damaged git object " + obj
			_, err = fillTree(dir, rev)
			limitErr(t, "the fill", err, "SC012", msg)
			if left, err := os.ReadDir(os.TempDir()); err != nil || len(left) > 0 {
				t.Errorf("the fill left %v (%v)", left, err)
			}
			tree, err := commitTree(dir, rev)
			if err != nil {
				t.Fatal(err)
			}
			defer tree.Close()
			_, err = tree.Read("a.txt")
			limitErr(t, "a grep check's read", err, "SC012", msg)
		})
	}
}

// git out of memory (inflate's or malloc's) is about this machine, not a damaged object: the batch
// reader's failure is SC015 "git failed", whatever else git printed. Each of git's words for a
// damaged object alone is SC012, and a stop with none of them stays SC002.
func TestLimitGitOutOfMemoryIsNotDamage(t *testing.T) {
	obj := strings.Repeat("a", 40)
	gitFailed := fillMachine("git failed: ", "").Message
	for _, c := range []struct{ stderr, code string }{
		{"fatal: inflate: out of memory", "SC015"},
		{"fatal: Out of memory, malloc failed (tried to allocate 5 bytes)", "SC015"},
		{"error: inflate: out of memory (no message)\nfatal: unable to stream " + obj + " to stdout", "SC015"},
		{"error: inflate: data stream error (incorrect data check)", "SC012"},
		{"fatal: loose object " + obj + " (stored in x) is corrupt", "SC012"},
		{"fatal: unable to stream " + obj + " to stdout", "SC012"},
		{"fatal: something else", "SC002"},
	} {
		useGitCandidates(t, fakeGit(t, "read obj; echo \"$obj blob 5\"; echo '"+c.stderr+"' >&2; exit 128\n"))
		b, err := startGitBatchUntil(fakeRepo(t), time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.read(obj)
		b.close()
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != c.code || c.code == "SC015" && (!strings.HasPrefix(herr.Message, gitFailed) ||
			!strings.Contains(strings.ToLower(herr.Message), "out of memory") || herr.Why != replayErr(errors.New("x")).Why) {
			t.Errorf("git that printed %q: %#v, want %s", c.stderr, err, c.code)
		}
	}
}

// Every fill sweeps first: an old fill nothing holds is gone once fillTree ran.
func TestLimitFillSweepsFirst(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	limitSeam(t, &fillAge, 0)
	old := filepath.Join(tmpdir, "scar-verify-x")
	putFile(t, filepath.Join(old, "wt", "f"), "f\n")
	fx := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fx.repo(dir, map[string]string{"a": "a\n"})
	f, err := fillTree(dir, fx.git(dir, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	f.done()
	if _, err := os.Lstat(old); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the fill did not sweep the old unlocked fill: %v", err)
	}
}

// The writer is marked writing at every step of the writes, the links and the probe, so a
// cancel waits for it, and the mark is gone once fillTree returns.
func TestLimitFillMarksItsWrites(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	fx := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	rev := fx.commitOf(dir, tfile{"a.txt", "100644", "a\n"}, tfile{"d/b.txt", "100644", "b\n"}, tfile{"l", "120000", "a.txt"})
	steps, unmarked := 0, 0
	limitSeam(t, &fillStepSeam, func(*fill) {
		cancelReg.Lock()
		writing := cancelReg.writing
		cancelReg.Unlock()
		steps++
		if !writing {
			unmarked++
		}
	})
	f, err := fillTree(dir, rev)
	if err != nil {
		t.Fatal(err)
	}
	f.done()
	if steps < 5 || unmarked > 0 {
		t.Errorf("%d of %d steps ran with the writer unmarked; want every one of at least 5 marked", unmarked, steps)
	}
	cancelReg.Lock()
	writing := cancelReg.writing
	cancelReg.Unlock()
	if writing {
		t.Error("the writer is still marked once fillTree returned")
	}
}

// A temp folder inside a repository is SC015 naming the entry that marks it, with its Fix, whatever
// marks the repo: a .git folder or file, a .hg, a bare layout's HEAD, in TMPDIR itself or above it,
// also through a link to such a folder; the walk goes by the kernel's path. Without the mark, the same path passes.
func TestLimitTempOutsideAnyRepository(t *testing.T) {
	for _, c := range []struct {
		how     string
		marks   []string // a trailing / is a folder
		up      int      // how far above TMPDIR the marks are
		link    bool     // TMPDIR is a link to the folder
		refused bool
	}{
		{".git folder", []string{".git/"}, 2, false, true},
		{".git file", []string{".git"}, 0, false, true},
		{".hg folder", []string{".hg/"}, 1, false, true},
		{"bare layout", []string{"HEAD", "objects/", "refs/"}, 2, false, true},
		{"through a link", []string{".git/"}, 1, true, true},
		{"HEAD and objects only", []string{"HEAD", "objects/"}, 0, false, false},
		{"no mark", nil, 0, false, false},
	} {
		t.Run(c.how, func(t *testing.T) {
			base := t.TempDir()
			tmpdir := filepath.Join(base, "r", "a", "tmp")
			if err := os.MkdirAll(tmpdir, 0o755); err != nil {
				t.Fatal(err)
			}
			at := tmpdir
			for range c.up {
				at = filepath.Dir(at)
			}
			for _, m := range c.marks {
				if strings.HasSuffix(m, "/") {
					if err := os.Mkdir(filepath.Join(at, m), 0o755); err != nil {
						t.Fatal(err)
					}
				} else {
					putFile(t, filepath.Join(at, m), "gitdir: x\n")
				}
			}
			t.Setenv("TMPDIR", tmpdir)
			if c.link {
				link := filepath.Join(t.TempDir(), "tmp")
				if err := os.Symlink(tmpdir, link); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMPDIR", link)
			}
			f := &fill{made: map[string]bool{}}
			if err := makeTemp(f); err != nil {
				t.Fatal(err)
			}
			defer f.done()
			err := checkTemp(f, nil)
			if !c.refused {
				if err != nil {
					t.Errorf("TMPDIR outside any repository: %v", err)
				}
				return
			}
			real, rerr := filepath.EvalSymlinks(at)
			if rerr != nil {
				t.Fatal(rerr)
			}
			entry := filepath.Join(real, strings.TrimSuffix(c.marks[0], "/"))
			herr := limitErr(t, c.how, err, "SC015", "The replay could not fill its files: the temp folder is inside a repository: "+visible(entry))
			if herr != nil && !slices.Equal(herr.Fix, []string{"Set TMPDIR to a folder outside any repository"}) {
				t.Errorf("%s: Fix %q", c.how, herr.Fix)
			}
		})
	}
}

// A repository at / holds every TMPDIR, so its message names the entry at / and says replays
// cannot run on this machine until it is gone; one just above TMPDIR keeps the TMPDIR Fix.
func TestLimitTempUnderARepositoryAtRoot(t *testing.T) {
	for _, c := range []struct {
		marks []string
		want  string
	}{
		{[]string{".git/"}, ".git"}, {[]string{".hg"}, ".hg"}, {[]string{"HEAD", "objects/", "refs/"}, "HEAD"}, {[]string{"HEAD", "objects/"}, ""},
	} {
		dir := t.TempDir()
		for _, m := range c.marks {
			if strings.HasSuffix(m, "/") {
				if err := os.Mkdir(filepath.Join(dir, m), 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				putFile(t, filepath.Join(dir, m), "x\n")
			}
		}
		if got := repoAt(dir); got != c.want {
			t.Errorf("repoAt with %q: %q, want %q", c.marks, got, c.want)
		}
	}
	for _, mark := range []string{".git", ".hg", "HEAD", "parent"} {
		t.Run(mark, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			f := &fill{made: map[string]bool{}}
			if err := makeTemp(f); err != nil {
				t.Fatal(err)
			}
			defer f.done()
			real, err := filepath.EvalSymlinks(filepath.Dir(f.tmp))
			if err != nil {
				t.Fatal(err)
			}
			limitSeam(t, &fillRepoAt, func(d string) string {
				switch {
				case mark == "parent" && d == real:
					return ".git"
				case mark != "parent" && d == "/":
					return mark
				}
				return ""
			})
			err = checkTemp(f, nil)
			if mark == "parent" {
				limitErr(t, "a repository just above TMPDIR", err, "SC015", "The replay could not fill its files: the temp folder is inside a repository: "+visible(filepath.Join(real, ".git")))
				return
			}
			herr := limitErr(t, "a repository at /", err, "SC015", "The replay could not fill its files: the root folder is a repository: /"+mark)
			if herr != nil && !slices.Equal(herr.Fix, []string{"Replays cannot run on this machine until that entry is gone"}) {
				t.Errorf("a repository at /: Fix %q", herr.Fix)
			}
		})
	}
}
