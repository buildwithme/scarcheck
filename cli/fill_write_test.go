package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Acceptance checks 2, 5, 7 and 9 of docs/specs/hands-off-p1c-no-checkout.md: the list, the names, the writes.

// tfile is one entry of a test commit: data is the blob's bytes, or the commit id of a submodule (160000).
type tfile struct{ path, mode, data string }

// treeOf writes the tree of files with hash-object --literally, so names mktree refuses (empty, .., .git) are possible.
func (f *fixture) treeOf(dir string, files []tfile) string {
	f.t.Helper()
	type ent struct{ mode, name, obj string }
	var ents []ent
	sub := map[string][]tfile{}
	for _, fl := range files {
		if first, rest, nested := strings.Cut(fl.path, "/"); nested {
			sub[first] = append(sub[first], tfile{rest, fl.mode, fl.data})
			continue
		}
		obj := fl.data
		if fl.mode != "160000" {
			obj = f.gitStdin(dir, fl.data, "hash-object", "-w", "--no-filters", "--stdin")
		}
		ents = append(ents, ent{fl.mode, fl.path, obj})
	}
	for name, group := range sub {
		ents = append(ents, ent{"40000", name, f.treeOf(dir, group)})
	}
	key := func(e ent) string {
		if e.mode == "40000" {
			return e.name + "/"
		}
		return e.name
	}
	sort.Slice(ents, func(i, j int) bool { return key(ents[i]) < key(ents[j]) })
	var b bytes.Buffer
	for _, e := range ents {
		raw, err := hex.DecodeString(e.obj)
		if err != nil {
			f.t.Fatal(err)
		}
		b.WriteString(e.mode + " " + e.name + "\x00")
		b.Write(raw)
	}
	return f.gitStdin(dir, b.String(), "hash-object", "-t", "tree", "--literally", "-w", "--stdin")
}

// commitOf makes a repo at dir (once) and a commit holding files, and returns the commit id.
func (f *fixture) commitOf(dir string, files ...tfile) string {
	f.t.Helper()
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		f.repo(dir, map[string]string{"seed.txt": "seed\n"})
	}
	return f.git(dir, "commit-tree", f.treeOf(dir, files), "-m", "c")
}

// fillBox sets TMPDIR to an empty folder inside an empty box and returns both, so a test sees anything a fill leaves in or beside it.
func fillBox(t *testing.T) (box, tmp string) {
	box = t.TempDir()
	tmp = filepath.Join(box, "tmp")
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	return box, tmp
}

// leftInBox fails the test when the box holds anything but an empty tmp.
func leftInBox(t *testing.T, how, box string) {
	t.Helper()
	var left []string
	filepath.WalkDir(box, func(p string, d fs.DirEntry, err error) error {
		if p != box && p != filepath.Join(box, "tmp") {
			left = append(left, p)
		}
		return nil
	})
	if len(left) > 0 {
		t.Errorf("%s left %q", how, left)
	}
}

func isHS(t *testing.T, how string, err error, code, msg string) {
	t.Helper()
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != code || herr.Message != msg {
		t.Errorf("%s: %#v, want %s %q", how, err, code, msg)
	}
}

const refused = "Scarcheck does not replay this commit: "

func TestTreeListErrPromisorIsSC012(t *testing.T) {
	id := strings.Repeat("ab", 20)
	var ee *exec.ExitError
	if !errors.As(exec.Command("sh", "-c", "exit 128").Run(), &ee) {
		t.Fatal("sh did not exit 128")
	}
	err := treeListErr(fmt.Errorf("git ls-tree: %w: warning: lazy fetching disabled; some objects may not be available fatal: could not fetch %s from promisor remote", ee, id))
	isHS(t, "promisor", err, "SC012", "A file of this commit is not in this clone: a git object this clone does not hold "+id)
}

// Check 9: a blob or tree this clone does not hold is SC012 with the path, from the list alone.
func TestFillMissingObjectsAreSC012(t *testing.T) {
	f := newFixture(t)
	src := filepath.Join(t.TempDir(), "src")
	f.repo(src, map[string]string{"a.txt": "hi\n", "d/b.txt": "deep\n"})
	f.git(src, "config", "uploadpack.allowFilter", "true")
	rev := f.git(src, "rev-parse", "HEAD")
	box, _ := fillBox(t)
	for _, c := range []struct{ filter, want string }{
		{"blob:none", "A file of this commit is not in this clone: a.txt"},
		{"tree:0", "A file of this commit is not in this clone: the commit or its top folder"},
	} {
		clone := filepath.Join(t.TempDir(), "clone")
		f.git(filepath.Dir(clone), "clone", "-q", "--no-checkout", "--filter="+c.filter, "file://"+src, clone)
		if got := f.git(clone, "config", "remote.origin.partialclonefilter"); got != c.filter {
			t.Fatalf("the %s clone's filter is %q: the clone is not partial", c.filter, got)
		}
		_, err := fillTree(clone, rev)
		var herr *HSError
		held := errors.As(err, &herr) && herr.Code == "SC012" && strings.Contains(herr.Message, "a git object this clone does not hold ")
		if !held {
			isHS(t, c.filter+" clone", err, "SC012", c.want) // newer git names the path or the top folder
		}
	}

	// Positive control: the same names with every object present fill.
	dir := filepath.Join(t.TempDir(), "r")
	fl, err := fillTree(dir, f.commitOf(dir, tfile{"a.txt", "100644", "hi\n"}, tfile{"gone\n.txt", "100644", "x"}, tfile{"d/b.txt", "100644", "deep\n"}))
	if err != nil {
		t.Fatal(err)
	}
	fl.done()
	gone := strings.Repeat("ab", 20)
	blob := f.gitStdin(dir, "hi\n", "hash-object", "-w", "--stdin")
	tree := f.gitStdin(dir, "100644 blob "+gone+"\tgone\n.txt\x00100644 blob "+blob+"\ta.txt\x00", "mktree", "-z", "--missing")
	_, err = fillTree(dir, f.git(dir, "commit-tree", tree, "-m", "c"))
	isHS(t, "a blob mktree --missing named", err, "SC012", `A file of this commit is not in this clone: gone\n.txt`)
	tree = f.gitStdin(dir, "040000 tree "+gone+"\td\x00100644 blob "+blob+"\ta.txt\x00", "mktree", "-z", "--missing")
	_, err = fillTree(dir, f.git(dir, "commit-tree", tree, "-m", "c"))
	isHS(t, "a folder mktree --missing named", err, "SC012", "A file of this commit is not in this clone: the folder with git object "+gone)
	leftInBox(t, "a missing object", box)
}

// Check 2: an unsafe name refuses the whole commit before any folder is made, and git with
// protectHFS and protectNTFS refuses every .git-like one too; a\b, ok/.gitx and a character
// just outside each HFS ignorable range pass both.
func TestFillRefusesUnsafeNames(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	escapes := []string{"../x", "a/../../x", "./x", "a/."}
	gitLike := []string{".git/config", ".GIT/config", "git~1/config", "GIT~1/config", ".git./config", ".git /config", ".git. :x/config",
		".git::$INDEX_ALLOCATION/config", ".git:x/config", ".g\u200cit/config", ".\ufeffgit/config", "x/.git",
		".g\u200eit/config", ".g\u200fit/config", ".g\u202ait/config", ".g\u202dit/config", ".g\u206ait/config", ".g\u206fit/config"}
	// Both foldings at once, which git applies one at a time (HFS+ ignorables, NTFS trailing dots and spaces).
	stricter := []string{".Git\u202e./x", "a/gIt~1. . ", "\u200d.GIT:"}
	for _, p := range slices.Concat(escapes, gitLike, stricter) {
		_, err := fillTree(dir, f.commitOf(dir, tfile{"ok.txt", "100644", "ok\n"}, tfile{p, "100644", "x"}))
		reason := "it holds a file named like .git: "
		if slices.Contains(escapes, p) {
			reason = "it holds a path with an empty, . or .. part: "
		}
		isHS(t, p, err, "SC002", refused+reason+visible(p))
		leftInBox(t, p, box)
	}
	// git 2.54 will not list a tree holding an empty name; the name rule keeps one out where a git does.
	_, err := fillTree(dir, f.commitOf(dir, tfile{"ok.txt", "100644", "ok\n"}, tfile{"a//b", "100644", "x"}))
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "SC002" || herr.Message != refused+"git cannot list its files: fatal: empty filename in tree entry" &&
		herr.Message != refused+"it holds a path with an empty, . or .. part: a//b" {
		t.Errorf("a//b: %#v, want SC002 from git or the name rule", err)
	}
	leftInBox(t, "a//b", box)
	for _, p := range []string{"a//b", "/x", "x/", ""} {
		_, err := checkNames([]fillEntry{{mode: "100644", path: "ok"}, {mode: "100644", path: p}}, &fillSkips{})
		isHS(t, "the name rule on "+p, err, "SC002", refused+"it holds a path with an empty, . or .. part: "+p)
	}
	blob := f.gitStdin(dir, "x", "hash-object", "-w", "--stdin")
	byGit := func(p string) bool {
		cmd := f.cmd(dir, "-c", "core.protectHFS=true", "-c", "core.protectNTFS=true", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+p)
		return cmd.Run() == nil
	}
	for _, p := range gitLike {
		if byGit(p) {
			t.Errorf("git takes %q, which the fill refuses as .git-like", p)
		}
	}
	takes := []string{`a\b`, "ok/.gitx", ".gitignore", "git~2/x",
		".g\u200bit/x", ".g\u2010it/x", ".g\u2029it/x", ".g\u202fit/x", ".g\u2069it/x", ".g\u2070it/x"}
	var files []tfile
	for i, p := range takes {
		files = append(files, tfile{p, "100644", strconv.Itoa(i)})
	}
	fl, err := fillTree(dir, f.commitOf(dir, files...))
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	for _, p := range takes {
		if !byGit(p) {
			t.Errorf("git refuses %q, which the fill takes", p)
		}
		if _, err := os.Lstat(filepath.Join(fl.dir, p)); err != nil {
			t.Errorf("%q is not in the fill: %v", p, err)
		}
	}
}

// Check 2: entries under a folder named .hg (any ASCII case, HFS+ ignorables dropped, trailing
// dots and spaces or an NTFS stream, which some disks drop) are skipped and listed, and so is a
// link named .hg (to a folder with an hgrc, Mercurial's repo); the rest of the commit fills.
func TestFillSkipsHgFolders(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fillBox(t)
	fl, err := fillTree(dir, f.commitOf(dir, tfile{".hg/hgrc", "100644", "[hooks]\n"}, tfile{"sub/.H\u200cg/store/x", "100644", "x"},
		tfile{".hgignore", "100644", "y"}, tfile{"a.txt", "100644", "a"}, tfile{"lnk/.hg", "120000", "../hgdir"}, tfile{"hgdir/hgrc", "100644", "[hooks]\n"},
		tfile{"x/.hg./hgrc", "100644", "[hooks]\n"}, tfile{"y/.hg /hgrc", "100644", "[hooks]\n"}, tfile{"z/.hg:x/hgrc", "100644", "[hooks]\n"}, tfile{"z/.hgx", "100644", "z"}))
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	if want := []string{".hg/hgrc", "lnk/.hg", "sub/.H\u200cg/store/x", "x/.hg./hgrc", "y/.hg /hgrc", "z/.hg:x/hgrc"}; !slices.Equal(fl.skips.hg, want) {
		t.Errorf("skipped .hg entries %q, want %q", fl.skips.hg, want)
	}
	for _, p := range []string{".hg", "sub/.H\u200cg", "lnk", "x", "y", "z/.hg:x"} {
		if _, err := os.Lstat(filepath.Join(fl.dir, p)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q in the fill: %v", p, err)
		}
	}
	for _, p := range []string{".hgignore", "a.txt", "z/.hgx"} {
		if _, err := os.Lstat(filepath.Join(fl.dir, p)); err != nil {
			t.Errorf("%q is not in the fill: %v", p, err)
		}
	}
}

// Check 2: a name the disk refuses is the commit's fault, SC002 on one line with the name
// escaped (macOS: APFS refuses a newline and a 0xFF byte), and nothing is left.
func TestFillNameTheDiskRefuses(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	long := strings.Repeat("n", 300)
	type name struct {
		path, named string
		errno       syscall.Errno
	}
	cases := []name{{long, long, syscall.ENAMETOOLONG}, {"d/" + long + "/x", "d/" + long, syscall.ENAMETOOLONG}}
	if runtime.GOOS == "darwin" {
		cases = append(cases, name{"a\n\xffb", "a\n\xffb", syscall.EILSEQ}, name{"d\n\xff/x", "d\n\xff", syscall.EILSEQ})
	} else {
		t.Log("the 0xFF name runs on macOS only: APFS refuses a name that is not UTF-8, this disk may take it")
	}
	for _, c := range cases {
		p := c.path
		_, err := fillTree(dir, f.commitOf(dir, tfile{"ok.txt", "100644", "ok\n"}, tfile{p, "100644", "x"}))
		isHS(t, visible(p), err, "SC002", refused+"this disk refuses a name in it ("+c.errno.Error()+"): "+visible(c.named))
		var herr *HSError
		if errors.As(err, &herr) {
			lines := func(e *HSError) int {
				var b bytes.Buffer
				(&UI{err: &b}).PrintError(e)
				return strings.Count(b.String(), "\n")
			}
			if lines(herr) != lines(fillRefused("x")) {
				t.Errorf("the refusal of %q prints more lines than its own", visible(p))
			}
		}
		leftInBox(t, visible(p), box)
	}
}

// Check 5: a script is 0755, a file 0644, whatever the umask lets through, folders 0755, a
// submodule an empty folder, and `sh x.sh` runs in the fill.
func TestFillFilesAndModes(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fillBox(t)
	sub := f.commitOf(dir, tfile{"z.txt", "100644", "z"})
	rev := f.commitOf(dir, tfile{"x.sh", "100755", "test -f a.txt && test -d mod && test -f d/e/b.txt || exit 7\n"},
		tfile{"a.txt", "100644", "plain\n"}, tfile{"d/e/b.txt", "100644", "deep\n"}, tfile{"mod", "160000", sub}, tfile{"empty", "100644", ""})
	old := syscall.Umask(0) // a write that leaned on the umask would leave group and world write bits here
	fl, err := fillTree(dir, rev)
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	want := map[string]os.FileMode{"x.sh": 0o755, "a.txt": 0o644, "d/e/b.txt": 0o644, "empty": 0o644, "d": os.ModeDir | 0o755, "d/e": os.ModeDir | 0o755, "mod": os.ModeDir | 0o755}
	got := map[string]os.FileMode{}
	filepath.WalkDir(fl.dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != fl.dir {
			fi, _ := d.Info()
			rel, _ := filepath.Rel(fl.dir, p)
			got[rel] = fi.Mode()
		}
		return err
	})
	if !maps.Equal(got, want) {
		t.Errorf("the fill holds %v, want %v", got, want)
	}
	for p, s := range map[string]string{"a.txt": "plain\n", "d/e/b.txt": "deep\n", "empty": ""} {
		if b, err := os.ReadFile(filepath.Join(fl.dir, p)); err != nil || string(b) != s {
			t.Errorf("%s holds %q (%v), want %q", p, b, err, s)
		}
	}
	for _, c := range []string{"sh x.sh", "./x.sh"} {
		if ok, msg, err := runCommand(c, fl.dir, 30*time.Second, fl); !ok || err != nil {
			t.Errorf("%s in the fill: %s, %v", c, msg, err)
		}
	}
}

// Check 7: two names the disk takes as one (letter case, Unicode form) refuse the commit,
// naming the second, and the temp folder is gone.
func TestFillSameNameOnThisDisk(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	merges := func(a, b string) bool {
		d := t.TempDir()
		putFile(t, filepath.Join(d, a), "")
		_, err := os.Lstat(filepath.Join(d, b))
		return err == nil
	}
	nfc, nfd := "caf\u00e9", "cafe\u0301"
	for _, c := range []struct {
		why   string
		a, b  string
		files []tfile
		named string
	}{
		{"letter case", "A", "a", []tfile{{"A", "100644", "1"}, {"a", "100644", "2"}}, "a"},
		{"letter case", "D", "d", []tfile{{"D/x", "100644", "1"}, {"d/y", "100644", "2"}}, "d"},
		{"letter case", "M", "m", []tfile{{"M/x", "100644", "1"}, {"m", "160000", strings.Repeat("ab", 20)}}, "m"},
		{"letter case", "M", "m", []tfile{{"M", "160000", strings.Repeat("ab", 20)}, {"m/x", "100644", "2"}}, "m"},
		{"Unicode form", nfc, nfd, []tfile{{nfc + "/x", "100644", "1"}, {nfd + "/y", "100644", "2"}}, nfc},
	} {
		if !merges(c.a, c.b) {
			t.Logf("skipped %v: this disk keeps %q and %q apart by %s", c.files, c.a, c.b, c.why)
			continue
		}
		_, err := fillTree(dir, f.commitOf(dir, c.files...))
		isHS(t, c.why, err, "SC002", refused+"two names in this commit are the same on this disk: "+visible(c.named))
		leftInBox(t, c.why, box)
	}
	// The same entry name twice in one tree, which any disk merges.
	for _, files := range [][]tfile{
		{{"a", "100644", "1"}, {"a", "100644", "2"}},
		{{"a", "100644", "1"}, {"a/b", "100644", "2"}},
		{{"m", "160000", strings.Repeat("ab", 20)}, {"m/b", "100644", "2"}},
	} {
		_, err := fillTree(dir, f.commitOf(dir, files...))
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "SC002" || !strings.HasPrefix(herr.Message, refused+"two names in this commit are the same on this disk: ") {
			t.Errorf("%v: %v, want the same-name refusal", files, err)
		}
		leftInBox(t, "a name twice", box)
	}
}

// Step 1: one runner call lists each entry with its mode, type, object, size and raw path.
func TestListTreeListsEveryEntry(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	sub := f.commitOf(dir, tfile{"z.txt", "100644", "z"})
	rev := f.commitOf(dir, tfile{"x.sh", "100755", "0123456789"}, tfile{"a\tb", "100644", "tab"}, tfile{"n\nl/c", "100644", ""},
		tfile{"ln", "120000", "x.sh"}, tfile{"mod", "160000", sub})
	hash := func(s string) string { return f.gitStdin(dir, s, "hash-object", "--stdin") }
	if _, err := runGit(dir, "rev-parse", "--verify", "-q", "HEAD"); err != nil {
		t.Fatal(err) // the repo's first calls, so the count below sees only the list
	}
	pids := countGitStarts(t)
	got, err := listTree(dir, rev)
	if err != nil {
		t.Fatal(err)
	}
	want := []fillEntry{
		{"100644", "blob", hash("tab"), 3, "a\tb"},
		{"120000", "blob", hash("x.sh"), 4, "ln"},
		{"160000", "commit", sub, -1, "mod"},
		{"100644", "blob", hash(""), 0, "n\nl/c"},
		{"100755", "blob", hash("0123456789"), 10, "x.sh"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("listTree:\n got %q\nwant %q", got, want)
	}
	if len(*pids) != 1 {
		t.Errorf("%d git processes for the list, want 1", len(*pids))
	}
}

// Step 1: a record that does not parse is SC002, a mode the fill does not write is SC002 by
// name, BAD is SC012, and a last record without its NUL was cut short.
func TestParseTreeListRefusesOddRecords(t *testing.T) {
	sha := strings.Repeat("ab", 20)
	rec := func(mode, typ, size, path string) string {
		return mode + " " + typ + " " + sha + " " + size + "\t" + path
	}
	if es, err := parseTreeList(""); err != nil || len(es) != 0 {
		t.Errorf("an empty tree: %v, %v", es, err)
	}
	es, err := parseTreeList(rec("100644", "blob", "12345678", "big") + "\x00" + rec("100755", "blob", "     0", "e") + "\x00")
	if want := []fillEntry{{"100644", "blob", sha, 12345678, "big"}, {"100755", "blob", sha, 0, "e"}}; err != nil || !slices.Equal(es, want) {
		t.Errorf("sizes padded or not: %v, %v", es, err)
	}
	_, err = parseTreeList(rec("100644", "blob", "    BAD", "gone\n") + "\x00")
	isHS(t, "BAD", err, "SC012", `A file of this commit is not in this clone: gone\n`)
	for _, mode := range []string{"100664", "040000", "120755", "1006440"} {
		_, err := parseTreeList(rec(mode, "blob", "3", "x\ty") + "\x00")
		isHS(t, "mode "+mode, err, "SC002", refused+"it holds an entry of a kind Scarcheck does not write (mode "+mode+`): x\ty`)
	}
	for _, r := range []string{
		rec("100644", "commit", "3", "x"), rec("160000", "commit", "3", "x"), rec("160000", "blob", "-", "x"), rec("100644", "blob", "-", "x"),
		rec("100644", "blob", "+3", "x"), rec("100644", "blob", "-3", "x"), rec("100644", "blob", "3x", "x"), rec("100644", "blob", "3 3", "x"),
		rec("100644", "blob", "99999999999999999999", "x"), rec("100644", "blob", "", "x"),
		"100644 blob " + sha + "\tx", "100644 blob " + sha + " 3", "100644 blob abc 3\tx", "100644  blob " + sha + " 3\tx",
		"100644 blob " + sha + "3\tx", "", "\n",
	} {
		_, err := parseTreeList(rec("100644", "blob", "1", "ok") + "\x00" + r + "\x00")
		isHS(t, visible(r), err, "SC002", refused+"git listed an entry Scarcheck cannot read: "+visible(r))
	}
	_, err = parseTreeList(rec("100644", "blob", "1", "ok") + "\x00" + rec("100644", "blob", "1", "cut"))
	isHS(t, "a last record cut short", err, "SC002", refused+"git listed an entry Scarcheck cannot read: "+visible(rec("100644", "blob", "1", "cut")))
}

// Steps 3 and 4: fillStep runs before each disk call that makes something, so the deadline or a
// cancel stops the writes between any two; links wait for the next step, unlisted.
func TestWriteFillStepsBeforeEachWrite(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	sub := f.commitOf(dir, tfile{"z.txt", "100644", "z"})
	entries, err := listTree(dir, f.commitOf(dir, tfile{"a", "100644", "1"}, tfile{"b", "100755", "2"}, tfile{"d/e/c", "100644", "3"},
		tfile{"d/f", "100644", "4"}, tfile{"ln", "120000", "a"}, tfile{"m", "160000", sub}))
	if err != nil {
		t.Fatal(err)
	}
	fl := writeFillOf(t, dir, entries)
	var seen []int
	fillStepSeam = func(*fill) { seen = append(seen, countIn(fl.dir)) }
	t.Cleanup(func() { fillStepSeam = nil })
	err = writeFill(fl, entries)
	fillStepSeam = nil
	if err != nil {
		t.Fatal(err)
	}
	seen = append(seen, countIn(fl.dir))
	if seen[0] != 0 || seen[len(seen)-1] != 8 {
		t.Errorf("made %v at each step, want 0 first (wt not made yet) and wt plus 7 at the end", seen)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i]-seen[i-1] > 1 {
			t.Errorf("%d things made between two steps (%v)", seen[i]-seen[i-1], seen)
		}
	}
	if _, err := os.Lstat(filepath.Join(fl.dir, "ln")); !errors.Is(err, fs.ErrNotExist) || len(fl.skips.links) > 0 {
		t.Errorf("the link before the links step: %v, listed %q", err, fl.skips.links)
	}
	if want := map[string]bool{"d": true, "d/e": true}; !maps.Equal(fl.made, want) {
		t.Errorf("made %v, want %v", fl.made, want)
	}
}

// Step 4: a write the disk refuses for rights is this machine's SC015, with the path escaped
// and only the error number's text, and nothing is left.
func TestFillWriteRefusedForRights(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a 0555 folder, so rights cannot refuse a write here")
	}
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	rev := f.commitOf(dir, tfile{"d\n/x", "100644", "x"})
	fillStepSeam = func(fl *fill) {
		if fl.made["d\n"] {
			os.Chmod(filepath.Join(fl.dir, "d\n"), 0o555)
		}
	}
	t.Cleanup(func() { fillStepSeam = nil })
	_, err := fillTree(dir, rev)
	fillStepSeam = nil
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "SC015" || herr.Message != `The replay could not fill its files: writing d\n/x failed: `+syscall.EACCES.Error() ||
		!slices.Equal(herr.Fix, []string{"Free some disk space, or set TMPDIR to a folder you can write to"}) {
		t.Errorf("a write refused for rights: %#v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(box, "tmp", "scar-verify-*")); len(left) > 0 {
		os.Chmod(filepath.Join(left[0], "wt", "d\n"), 0o755) // so t.TempDir can remove it
		t.Errorf("the refused write left %q", left)
	}
}

// Step 4: room, rights and any other write error are this machine's SC015; a name the disk
// merges or refuses is the commit's SC002. The path is escaped, the OS error never shown whole.
func TestFillWriteErrorsNameTheirCause(t *testing.T) {
	for _, c := range []struct {
		errno      syscall.Errno
		code, text string
	}{
		{syscall.ENOSPC, "SC015", `The replay could not fill its files: writing a\nb failed: ` + syscall.ENOSPC.Error()},
		{syscall.EDQUOT, "SC015", `The replay could not fill its files: writing a\nb failed: ` + syscall.EDQUOT.Error()},
		{syscall.EPERM, "SC015", `The replay could not fill its files: writing a\nb failed: ` + syscall.EPERM.Error()},
		{syscall.EIO, "SC015", `The replay could not fill its files: writing a\nb failed: ` + syscall.EIO.Error()},
		{syscall.EEXIST, "SC002", refused + `two names in this commit are the same on this disk: a\nb`},
		{syscall.EILSEQ, "SC002", refused + "this disk refuses a name in it (" + syscall.EILSEQ.Error() + `): a\nb`},
		{syscall.ENAMETOOLONG, "SC002", refused + "this disk refuses a name in it (" + syscall.ENAMETOOLONG.Error() + `): a\nb`},
		{syscall.EINVAL, "SC002", refused + "this disk refuses a name in it (" + syscall.EINVAL.Error() + `): a\nb`},
	} {
		isHS(t, c.errno.Error(), writeErr(&os.PathError{Op: "open", Path: "a\nb", Err: c.errno}, "a\nb"), c.code, c.text)
	}
	if err := writeErr(nil, "a"); err != nil {
		t.Errorf("no error: %v", err)
	}
}

// writeFillOf is a fill for writeFill alone, with wt under the test's temp folder and its own batch reader.
func writeFillOf(t *testing.T, repo string, entries []fillEntry) *fill {
	fl := &fill{dir: filepath.Join(t.TempDir(), "wt"), made: map[string]bool{}}
	blobs := map[string]string{}
	for _, e := range entries {
		if e.mode != "160000" {
			blobs[e.path] = e.obj
		}
	}
	fl.tree = &objTree{root: repo, blobs: blobs}
	t.Cleanup(func() {
		fl.tree.Close()
		if fl.wt != nil {
			fl.wt.Close()
		}
	})
	return fl
}

// countIn counts dir and everything in it; 0 when dir is not there.
func countIn(dir string) int {
	n := 0
	filepath.WalkDir(dir, func(_ string, _ fs.DirEntry, err error) error {
		if err == nil {
			n++
		}
		return nil
	})
	return n
}

// Step 1: git's own words sort a list that fails, after an exit or a crash. A commit or tree git
// will not read, one past core.maxTreeDepth, or a list past the runner's output cap is SC002; an
// object this clone lacks or holds damaged is SC012 (the id from git's last line), and so is a name
// git finds no object for; any other failure is the runner's error as it came, never blamed on the commit.
func TestListTreeErrorKinds(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"seed.txt": "seed\n"})
	blob := f.gitStdin(dir, "x", "hash-object", "-w", "--stdin")
	raw := func(id string) string {
		b, err := hex.DecodeString(id)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	tree := func(body string) string {
		return f.gitStdin(dir, body, "hash-object", "-t", "tree", "--literally", "-w", "--stdin")
	}
	commit := func(tree string) string { return f.git(dir, "commit-tree", tree, "-m", "c") }
	literalCommit := func(body string) string {
		return f.gitStdin(dir, body, "hash-object", "-t", "commit", "--literally", "-w", "--stdin")
	}
	// damage rewrites a loose object: cut to its first 12 bytes, or not zlib at all, which inflate fails on.
	damage := func(id string, cut bool) {
		p := filepath.Join(dir, ".git", "objects", id[:2], id[2:])
		b := []byte("not zlib")
		if cut {
			old, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			b = old[:12]
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gone := strings.Repeat("ab", 20)
	cutFolder := tree("100644 x\x00" + raw(blob))
	notZlibTop := tree("100644 y\x00" + raw(blob))
	missing := "A file of this commit is not in this clone: "
	listErr := refused + "git cannot list its files: "
	seed := f.git(dir, "rev-parse", "HEAD")
	treeIsBlob := literalCommit("tree " + blob + "\nauthor a <a@b> 1 +0000\ncommitter a <a@b> 1 +0000\n\nc\n")
	garbage := literalCommit("garbage\n")
	badTreeLine := literalCommit("tree " + strings.Repeat("z", 40) + "\nauthor a <a@b> 1 +0000\ncommitter a <a@b> 1 +0000\n\nc\n")
	badParentLine := literalCommit("tree " + f.git(dir, "rev-parse", "HEAD^{tree}") + "\nparent nothex\nauthor a <a@b> 1 +0000\ncommitter a <a@b> 1 +0000\n\nc\n")
	deep := tree("100644 x\x00" + raw(blob))
	for range 5 {
		deep = tree("40000 d\x00" + raw(deep))
	}
	rows := []struct{ how, rev, code, msg string }{
		{"the commit's own tree not zlib", commit(notZlibTop), "SC012", missing + "a damaged git object " + notZlibTop},
		{"a folder's tree cut short", commit(tree("40000 d\x00" + raw(cutFolder))), "SC012", missing + "a damaged git object " + cutFolder},
		{"a folder this clone lacks", commit(tree("40000 d\x00" + raw(gone))), "SC012", missing + "the folder with git object " + gone},
		{"a commit this clone lacks", strings.Repeat("cd", 20), "SC012", missing + "the commit or its top folder"},
		{"a folder entry that names a file", commit(tree("40000 d\x00" + raw(blob))), "SC002", listErr + "error: Object " + blob + " not a tree"},
		{"a tree cut short", commit(tree("100644 x\x00abc")), "SC002", listErr + "fatal: too-short tree object"},
		{"a mode that is not octal", commit(tree("1x0644 x\x00" + raw(blob))), "SC002", listErr + "fatal: malformed mode in tree entry"},
		{"an empty name", commit(tree("100644 \x00" + raw(blob))), "SC002", listErr + "fatal: empty filename in tree entry"},
		{"a commit whose tree line names a file", treeIsBlob, "SC002", listErr + "error: object " + blob + " is a tree, not a blob fatal: not a tree object"},
		{"a commit holding garbage", garbage, "SC002", listErr + "error: bogus commit object " + garbage + " fatal: not a tree object"},
		{"a commit whose tree line is not an id", badTreeLine, "SC002", listErr + "error: bad tree pointer in commit " + badTreeLine + " fatal: not a tree object"},
		{"a commit whose parent line is not an id", badParentLine, "SC002", listErr + "error: bad parents in commit " + badParentLine + " fatal: not a tree object"},
		// git has parsed the parent as a commit, then segfaults on the folder entry naming it
		{"a folder entry that names the parent commit", f.git(dir, "commit-tree", tree("40000 d\x00"+raw(seed)), "-p", seed, "-m", "c"), "SC002", listErr + "error: object " + seed + " is a commit, not a tree"},
		{"a tree deeper than core.maxTreeDepth", commit(deep), "SC002", refused + "a path in this commit is deeper than git's core.maxTreeDepth allows"},
		{"a name git cannot resolve", "nope", "SC012", missing + "the commit nope"},
		{"a root commit's parent", seed + "^", "SC012", missing + "the commit " + seed + "^"},
	}
	f.git(dir, "config", "core.maxTreeDepth", "3")
	damage(notZlibTop, false)
	damage(cutFolder, true)
	for _, c := range rows {
		es, err := listTree(dir, c.rev)
		if c.how == "an empty name" && err == nil {
			t.Logf("this git lists a tree holding an empty name (%q); the name rule refuses it", es)
			continue
		}
		if c.how == "a tree deeper than core.maxTreeDepth" && !gitAtLeast(t, f, 2, 46) {
			t.Logf("skipped the core.maxTreeDepth row: git 2.46 brought that setting, and this git is older")
			continue
		}
		isHS(t, c.how, err, c.code, c.msg)
		var herr *HSError
		if c.code == "SC002" && errors.As(err, &herr) {
			want := []string{"Use a grep or file-absent check for this lesson: they read the commit without writing its files"}
			if c.how == "a tree deeper than core.maxTreeDepth" {
				want = []string{"Find the setting with git config --show-origin core.maxTreeDepth"}
			}
			if !slices.Equal(herr.Fix, want) {
				t.Errorf("%s: Fix %q, want %q", c.how, herr.Fix, want)
			}
		}
	}
	// a packed tree damaged at its type byte: git's first line names the pack, whose checksum and the 40-hex folder come before the tree's id
	packed := filepath.Join(t.TempDir(), strings.Repeat("ef", 20), "r")
	f.repo(packed, map[string]string{"d/b.txt": "deep\n"})
	sub := f.git(packed, "rev-parse", "HEAD:d")
	f.git(packed, "repack", "-a", "-d", "-q")
	pack, _ := filepath.Glob(filepath.Join(packed, ".git", "objects", "pack", "*.pack"))
	if len(pack) != 1 {
		t.Fatalf("packs: %q", pack)
	}
	off := -1
	for _, line := range strings.Split(f.git(packed, "verify-pack", "-v", strings.TrimSuffix(pack[0], ".pack")+".idx"), "\n") {
		if fs := strings.Fields(line); len(fs) >= 5 && fs[0] == sub {
			off, _ = strconv.Atoi(fs[4])
		}
	}
	b, err := os.ReadFile(pack[0])
	if err != nil || off < 0 || off >= len(b) {
		t.Fatalf("the folder's tree at %d in the pack (%v)", off, err)
	}
	b[off] ^= 0xff
	if err := os.Chmod(pack[0], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pack[0], b, 0o644); err != nil {
		t.Fatal(err)
	}
	// git 2.47 reads the damaged type byte as an unknown type and says only "Could not read <id>": the same SC012, also naming the id
	_, err = listTree(packed, f.git(packed, "rev-parse", "HEAD"))
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "SC012" || herr.Message != missing+"a damaged git object "+sub && herr.Message != missing+"the folder with git object "+sub {
		t.Errorf("a packed tree damaged: %#v, want SC012 naming %s", err, sub)
	}
	for _, c := range []struct{ how, repo, rev string }{
		{"a folder that is no repo", t.TempDir(), gone},
	} {
		_, want := runGit(c.repo, "ls-tree", "-r", "-z", "-l", "--full-tree", c.rev)
		_, err := listTree(c.repo, c.rev)
		var herr *HSError
		if want == nil || err == nil || err.Error() != want.Error() || errors.As(err, &herr) && (herr.Code == "SC002" || herr.Code == "SC012") {
			t.Errorf("%s: %v, want the runner's own error %v", c.how, err, want)
		}
	}
	// a list past the fill's count: the commit's files, not this repo's git
	limitSeam(t, &fillMaxCount, 39)
	many := make([]string, 40)
	for i := range many {
		many[i] = fmt.Sprintf("100644 f%02d\x00%s", i, raw(blob))
	}
	_, err = listTree(dir, commit(tree(strings.Join(many, ""))))
	isHS(t, "a list past the fill's count", err, "SC002", refused+"more than 39 files and folders")
}

// gitAtLeast says the git the runner uses is version major.minor or later.
func gitAtLeast(t *testing.T, f *fixture, major, minor int) bool {
	t.Helper()
	v := strings.TrimPrefix(f.git(t.TempDir(), "version"), "git version ")
	var ma, mi int
	if _, err := fmt.Sscanf(v, "%d.%d", &ma, &mi); err != nil {
		t.Fatalf("git version %q: %v", v, err)
	}
	return ma > major || ma == major && mi >= minor
}

// Steps 4 and 5: the writer makes every link's folders, so the links step makes none and a link's
// folder meets the same-name rule like any other.
func TestWriteFillMakesLinkFolders(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	fl, err := fillTree(dir, f.commitOf(dir, tfile{"a", "100644", "a"}, tfile{"x/y/ln", "120000", "../../a"}))
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"x": true, "x/y": true}; !maps.Equal(fl.made, want) {
		t.Errorf("made %v, want %v", fl.made, want)
	}
	if fi, err := os.Lstat(filepath.Join(fl.dir, "x", "y")); err != nil || !fi.IsDir() {
		t.Errorf("the link's folder x/y: %v", err)
	}
	fl.done()
	d := t.TempDir()
	if err := os.Mkdir(filepath.Join(d, "D"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(d, "d")); err != nil {
		t.Log("skipped the link D/ln beside the file d/f: this disk keeps D and d apart by letter case")
		return
	}
	_, err = fillTree(dir, f.commitOf(dir, tfile{"D/ln", "120000", "../a"}, tfile{"a", "100644", "a"}, tfile{"d/f", "100644", "f"}))
	isHS(t, "the link D/ln beside the file d/f", err, "SC002", refused+"two names in this commit are the same on this disk: d")
	leftInBox(t, "the link D/ln beside the file d/f", box)
}

// Step 3: the deadline met at any step stops the writes there: SC015, no further step, and nothing
// made after it.
func TestWriteFillStopsAtTheDeadline(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	sub := f.commitOf(dir, tfile{"z.txt", "100644", "z"})
	entries, err := listTree(dir, f.commitOf(dir, tfile{"a", "100644", "1"}, tfile{"d/e/c", "100755", "2"}, tfile{"d/f", "100644", "3"},
		tfile{"ln", "120000", "a"}, tfile{"m", "160000", sub}, tfile{"x/ln", "120000", "../a"}))
	if err != nil {
		t.Fatal(err)
	}
	steps := 0
	fillStepSeam = func(*fill) { steps++ }
	t.Cleanup(func() { fillStepSeam = nil })
	if err := writeFill(writeFillOf(t, dir, entries), entries); err != nil {
		t.Fatal(err)
	}
	if steps < 9 {
		t.Fatalf("%d steps for wt, its root, 3 files, 3 folders and a submodule, want 9 or more", steps)
	}
	for k := 1; k <= steps; k++ {
		fl := writeFillOf(t, dir, entries)
		n, atK := 0, 0
		fillStepSeam = func(fl *fill) {
			if n++; n == k {
				atK = countIn(fl.dir)
				fl.until = time.Now().Add(-time.Second)
			}
		}
		err := writeFill(fl, entries)
		isHS(t, "the deadline at step "+strconv.Itoa(k), err, "SC015", "The replay could not fill its files: filling the files took longer than 60 s")
		if left := countIn(fl.dir); n != k || left != atK {
			t.Errorf("the deadline at step %d: %d steps and %d things made after it", k, n-k, left-atK)
		}
	}
}

// Step 3: a cancel met at a step stops the writer there for good: it tells the signal handler it
// stopped, removes the fill with nothing made after that step, and never returns. The cancel
// stays on for the whole process, so the fill runs in a child: this test binary re-run.
func TestWriteFillStopsOnCancel(t *testing.T) {
	if os.Getenv("SCAR_WRITE_CHILD") == "1" {
		writeCancelChild(t)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWriteFillStopsOnCancel$")
	cmd.Env = append(os.Environ(), "SCAR_WRITE_CHILD=1", "TMPDIR="+t.TempDir())
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(3*time.Minute, func() { cmd.Process.Kill() })
	defer timer.Stop()
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 0 || out.String() != "stopped at step 6\n" {
		t.Errorf("the cancelled writer: exit %d, printed %q", code, out.String())
	}
}

// writeCancelChild is the child side: the cancel comes at step 6, before the folder d/e, once wt, a and d exist.
func writeCancelChild(t *testing.T) {
	const k = 6
	report := func(code int, s string) {
		fmt.Println(s)
		os.Exit(code)
	}
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	_, tmp := fillBox(t)
	rev := f.commitOf(dir, tfile{"a", "100644", "1"}, tfile{"d/e/c", "100644", "2"}, tfile{"d/f", "100644", "3"})
	var steps atomic.Int32
	type seen struct{ atK, atDone int }
	stopped := make(chan seen, 1)
	fillStepSeam = func(fl *fill) {
		if steps.Add(1) != k {
			return
		}
		atK, done := countIn(fl.dir), fl.done
		fl.done = func() {
			atDone := countIn(fl.dir)
			done()
			stopped <- seen{atK, atDone}
		}
		cancelReg.Lock()
		cancelReg.on = true
		cancelReg.Unlock()
	}
	go func() {
		var s seen
		select {
		case s = <-stopped:
		case <-time.After(time.Minute):
			report(4, "the cancelled writer did not remove its fill")
		}
		cancelReg.Lock()
		writing := cancelReg.writing
		cancelReg.Unlock()
		left, _ := os.ReadDir(tmp)
		switch {
		case writing:
			report(5, "the writer stopped without telling the handler")
		case s.atK != 3 || s.atDone != s.atK:
			report(6, fmt.Sprintf("%d things in the fill at the cancel, %d when it stopped; want 3 for both", s.atK, s.atDone))
		case len(left) > 0:
			report(7, fmt.Sprintf("the cancel left %v", left))
		}
		time.Sleep(time.Second) // a writer that returned would report first
		report(0, fmt.Sprintf("stopped at step %d", steps.Load()))
	}()
	_, err := fillTree(dir, rev)
	report(3, fmt.Sprintf("fillTree returned after the cancel: %v", err))
}

// Step 4: no write goes through a link: a link planted where a file of the commit goes, to a file
// outside the fill, is "exists" (SC002), and the file it points to is untouched.
func TestFillNeverWritesThroughALink(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	outside := filepath.Join(t.TempDir(), "outside")
	putFile(t, outside, "keep\n")
	rev := f.commitOf(dir, tfile{"a", "100644", "the commit's bytes\n"})
	planted := false
	fillStepSeam = func(fl *fill) {
		if fl.wt != nil && !planted { // the first step with the root open is the one before a opens
			planted = os.Symlink(outside, filepath.Join(fl.dir, "a")) == nil
		}
	}
	t.Cleanup(func() { fillStepSeam = nil })
	_, err := fillTree(dir, rev)
	fillStepSeam = nil
	if !planted {
		t.Fatal("the link was never planted")
	}
	isHS(t, "a link planted at a", err, "SC002", refused+"two names in this commit are the same on this disk: a")
	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep\n" {
		t.Errorf("the file outside holds %q (%v)", b, err)
	}
	leftInBox(t, "a planted link", box)
}

// Check 9 of docs/specs/hands-off-p1d-repo-files.md: a name is folded as APFS does, ligatures, ß, long s and the Kelvin sign included.
func TestFoldNameAsTheDisk(t *testing.T) {
	for _, c := range [][2]string{{"conﬁg", "config"}, {"hooKs", "hooks"}, {".ſcarcheck", ".scarcheck"}, {"straße", "strasse"},
		{"STRAẞE", "strasse"}, {"strasse", "straße"}, {"STRASSE", "STRAẞE"}, {"ﬀﬂﬃﬄﬅﬆ", "fffl" + "ffiffl" + "stst"}, {".SCARCHECK. :x", ".scarcheck"}} {
		if !likeName(c[0], c[1]) {
			t.Errorf("%q is not taken as %q", c[0], c[1])
		}
	}
	for _, c := range [][2]string{{"configs", "config"}, {"hook", "hooks"}, {".hindsigh", ".scarcheck"}, {"strase", "strasse"}, {"x.git", ".git"}} {
		if likeName(c[0], c[1]) {
			t.Errorf("%q is taken as %q", c[0], c[1])
		}
	}
}

// Check 9: a link to a missing conﬁg is refused as a link to a missing config is, on any disk.
func TestFillRefusesALinkToALigatureMarker(t *testing.T) {
	d := t.TempDir()
	putFile(t, filepath.Join(d, "A"), "")
	putFile(t, filepath.Join(d, "conﬁg"), "")
	_, caseErr := os.Lstat(filepath.Join(d, "a"))
	if _, err := os.Lstat(filepath.Join(d, "config")); err != nil {
		// Positive control: APFS that ignores case takes conﬁg as config.
		if runtime.GOOS == "darwin" && caseErr == nil {
			t.Errorf("this disk ignores case but keeps conﬁg and config apart")
		} else {
			t.Logf("this disk keeps conﬁg and config apart")
		}
	}
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	for _, target := range []string{"config", "conﬁg"} {
		fl, err := fillTree(dir, f.commitOf(dir, tfile{"README.md", "100644", "r\n"}, tfile{"x", "120000", target}))
		if err != nil {
			t.Fatalf("x -> %s: %v", target, err)
		}
		if !slices.Equal(fl.skips.links, []string{"x"}) {
			t.Errorf("x -> %s: listed %q, want [x]", target, fl.skips.links)
		}
		if _, err := os.Lstat(filepath.Join(fl.dir, "x")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("x -> %s: the refused link is in the fill (%v)", target, err)
		}
		fl.done()
		leftInBox(t, "x -> "+target, box)
	}
}
