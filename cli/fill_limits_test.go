package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
	limitErr(t, "entries under the cap, entries and folders over it", err, "HS002", "Hindsight does not replay this commit: more than 8 files and folders")

	var subs []fillEntry
	for i := range 9 {
		subs = append(subs, fillEntry{mode: "160000", typ: "commit", path: "s" + strconv.Itoa(i), size: -1})
	}
	_, err = checkLimits(subs, &fillSkips{})
	limitErr(t, "9 submodules at a cap of 8", err, "HS002", "Hindsight does not replay this commit: more than 8 files and folders")
}

// Counting stops at the first count past the cap: entries after it are not looked at.
func TestLimitCountStopsAtTheCap(t *testing.T) {
	limitRoomyDisk(t)
	limitSeam(t, &fillMaxCount, 10)
	looked := 0
	limitSeam(t, &fillLookSeam, func(fillEntry) { looked++ })
	_, err := checkLimits(limitFiles(1000, 1), &fillSkips{})
	limitErr(t, "1000 files at a cap of 10", err, "HS002", "Hindsight does not replay this commit: more than 10 files and folders")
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
	limitErr(t, "one 1 KB blob named 1025 times", err, "HS002", "Hindsight does not replay this commit: more than 1 GB of files")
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
	limitErr(t, "65 parts", err, "HS002", "Hindsight does not replay this commit: a path in this commit is too deep: "+visible(deep))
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
	if herr := limitErr(t, "1 byte less free", err, "HS015", "The replay could not fill its files: not enough free disk space: 516 MB needed, 515 MB free"); herr != nil && herr.Exit != 1 {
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
	limitErr(t, "1000 files with 1999 free inodes", err, "HS015", "The replay could not fill its files: not enough free inodes")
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
	limitErr(t, "statfs failing", err, "HS015", "The replay could not fill its files: the free space of the temp folder's disk cannot be read: "+syscall.EIO.Error())
}

// freeSpace reads the disk df reads, and fails on a missing folder.
func TestLimitFreeSpaceMatchesDf(t *testing.T) {
	dir := t.TempDir()
	free, inodes, freeInodes, err := freeSpace(dir)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("df", "-Pk", dir).Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	avail, err := strconv.ParseUint(fields[3], 10, 64)
	if err != nil {
		t.Fatalf("df -Pk %s: %q", dir, out)
	}
	// other test runs write while this one reads
	if gap := int64(free>>10) - int64(avail); gap > 2<<20 || gap < -2<<20 {
		t.Errorf("free %d KB, df says %d KB available", free>>10, avail)
	}
	if freeInodes > inodes {
		t.Errorf("%d free inodes of %d", freeInodes, inodes)
	}
	if _, _, _, err := freeSpace(filepath.Join(dir, "missing")); !errors.Is(err, syscall.ENOENT) {
		t.Errorf("a missing folder: %v, want ENOENT", err)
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

// The 1024-byte rule counts the real <tmp>/wt/ in front of each path: 1024 passes, 1025 is
// refused with the path escaped. checkTemp sets tmp to the real path, dir and the deadline.
func TestLimitPathLength(t *testing.T) {
	made := filepath.Join(t.TempDir(), "hs-verify-1")
	if err := os.Mkdir(made, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(made)
	if err != nil {
		t.Fatal(err)
	}
	room := 1024 - len(real+"/wt/")
	at := fillEntry{mode: "100644", path: strings.Repeat("a", room)}
	over := fillEntry{mode: "100644", path: "\n" + strings.Repeat("b", room)}
	fl := &fill{tmp: made}
	start := time.Now()
	if err := checkTemp(fl, []fillEntry{at}); err != nil {
		t.Fatalf("a path of 1024 bytes: %v", err)
	}
	if fl.tmp != real || fl.dir != real+"/wt" || fl.until.Before(start.Add(60*time.Second)) || fl.until.After(time.Now().Add(60*time.Second)) {
		t.Errorf("tmp %q, dir %q, until in %v; want %q, its wt and 60 s", fl.tmp, fl.dir, time.Until(fl.until), real)
	}
	err = checkTemp(&fill{tmp: made}, []fillEntry{at, over})
	limitErr(t, "a path of 1025 bytes", err, "HS002", "Hindsight does not replay this commit: a path in this commit is too long: "+visible(over.path))
}

// A ":" in the temp folder's real path is HS015 with its Fix, also when TMPDIR is a link to such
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
		if !errors.As(err, &herr) || herr.Code != "HS015" || herr.Exit != 1 ||
			!strings.HasPrefix(herr.Message, "The replay could not fill its files: the temp folder's path holds a \":\": ") ||
			!strings.Contains(herr.Message, "/a:b/hs-verify-") || !slices.Equal(herr.Fix, []string{"Set TMPDIR to a folder whose path has no \":\""}) {
			t.Errorf("TMPDIR %s: %#v, want HS015 for the \":\"", tmpdir, err)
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
	limitErr(t, "past the deadline", fillStep(fl), "HS015", timeErr)
	fl.until = time.Now().Add(time.Hour)
	limitSeam(t, &fillStepSeam, func(f *fill) { f.until = time.Now().Add(-time.Second) })
	limitErr(t, "a seam that ran past the deadline", fillStep(fl), "HS015", timeErr)
}

// The deadline through its seam: the fill stops with HS015 and leaves nothing behind.
func TestLimitDeadlineLeavesNothing(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	limitSeam(t, &fillDeadline, 0)
	_, err := fillTree(dir, f.git(dir, "rev-parse", "HEAD"))
	limitErr(t, "a deadline of 0", err, "HS015", "The replay could not fill its files: filling the files took longer than 60 s")
	if left, err := os.ReadDir(tmpdir); err != nil || len(left) > 0 {
		t.Errorf("the timed-out fill left %v (%v)", left, err)
	}
}
