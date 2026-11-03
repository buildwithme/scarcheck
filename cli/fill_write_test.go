package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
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

const refused = "Hindsight does not replay this commit: "

// Check 9: a blob or tree this clone does not hold is HS012 with the path, from the list alone.
func TestFillMissingObjectsAreHS012(t *testing.T) {
	f := newFixture(t)
	src := filepath.Join(t.TempDir(), "src")
	f.repo(src, map[string]string{"a.txt": "hi\n", "d/b.txt": "deep\n"})
	f.git(src, "config", "uploadpack.allowFilter", "true")
	rev := f.git(src, "rev-parse", "HEAD")
	box, _ := fillBox(t)
	for _, c := range []struct{ filter, want string }{
		{"blob:none", "A file of this commit is not in this clone: a.txt"},
		{"tree:0", "A file of this commit is not in this clone: the commit's top folder"},
	} {
		clone := filepath.Join(t.TempDir(), "clone")
		f.git(filepath.Dir(clone), "clone", "-q", "--no-checkout", "--filter="+c.filter, "file://"+src, clone)
		if got := f.git(clone, "config", "remote.origin.partialclonefilter"); got != c.filter {
			t.Fatalf("the %s clone's filter is %q: the clone is not partial", c.filter, got)
		}
		_, err := fillTree(clone, rev)
		isHS(t, c.filter+" clone", err, "HS012", c.want)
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
	isHS(t, "a blob mktree --missing named", err, "HS012", `A file of this commit is not in this clone: gone\n.txt`)
	tree = f.gitStdin(dir, "040000 tree "+gone+"\td\x00100644 blob "+blob+"\ta.txt\x00", "mktree", "-z", "--missing")
	_, err = fillTree(dir, f.git(dir, "commit-tree", tree, "-m", "c"))
	isHS(t, "a folder mktree --missing named", err, "HS012", "A file of this commit is not in this clone: the folder with git object "+gone)
	leftInBox(t, "a missing object", box)
}

// Check 2: an unsafe name refuses the whole commit before any folder is made, and git with
// protectHFS and protectNTFS refuses every .git-like one too; a\b and ok/.gitx pass both.
func TestFillRefusesUnsafeNames(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	escapes := []string{"../x", "a/../../x", "./x", "a/."}
	gitLike := []string{".git/config", ".GIT/config", "git~1/config", "GIT~1/config", ".git./config", ".git /config", ".git. :x/config",
		".git::$INDEX_ALLOCATION/config", ".git:x/config", ".g\u200cit/config", ".\ufeffgit/config", "x/.git"}
	// Both foldings at once, which git applies one at a time (HFS+ ignorables, NTFS trailing dots and spaces).
	stricter := []string{".Git\u202e./x", "a/gIt~1. . ", "\u200d.GIT:"}
	for _, p := range slices.Concat(escapes, gitLike, stricter) {
		_, err := fillTree(dir, f.commitOf(dir, tfile{"ok.txt", "100644", "ok\n"}, tfile{p, "100644", "x"}))
		reason := "it holds a file named like .git: "
		if slices.Contains(escapes, p) {
			reason = "it holds a path with an empty, . or .. part: "
		}
		isHS(t, p, err, "HS002", refused+reason+visible(p))
		leftInBox(t, p, box)
	}
	// git 2.54 will not list a tree holding an empty name; the name rule keeps one out where a git does.
	_, err := fillTree(dir, f.commitOf(dir, tfile{"ok.txt", "100644", "ok\n"}, tfile{"a//b", "100644", "x"}))
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || herr.Message != refused+"git cannot list its files: fatal: empty filename in tree entry" &&
		herr.Message != refused+"it holds a path with an empty, . or .. part: a//b" {
		t.Errorf("a//b: %#v, want HS002 from git or the name rule", err)
	}
	leftInBox(t, "a//b", box)
	for _, p := range []string{"a//b", "/x", "x/", ""} {
		_, err := checkNames([]fillEntry{{mode: "100644", path: "ok"}, {mode: "100644", path: p}}, &fillSkips{})
		isHS(t, "the name rule on "+p, err, "HS002", refused+"it holds a path with an empty, . or .. part: "+p)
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
	fl, err := fillTree(dir, f.commitOf(dir, tfile{`a\b`, "100644", "1"}, tfile{"ok/.gitx", "100644", "2"}, tfile{".gitignore", "100644", "3"}, tfile{"git~2/x", "100644", "4"}))
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	for _, p := range []string{`a\b`, "ok/.gitx", ".gitignore", "git~2/x"} {
		if !byGit(p) {
			t.Errorf("git refuses %q, which the fill takes", p)
		}
		if _, err := os.Lstat(filepath.Join(fl.dir, p)); err != nil {
			t.Errorf("%q is not in the fill: %v", p, err)
		}
	}
}

// Check 2: entries under a folder named .hg (any ASCII case, HFS+ ignorables dropped) are
// skipped and listed; the rest of the commit fills.
func TestFillSkipsHgFolders(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fillBox(t)
	fl, err := fillTree(dir, f.commitOf(dir, tfile{".hg/hgrc", "100644", "[hooks]\n"}, tfile{"sub/.H\u200cg/store/x", "100644", "x"},
		tfile{".hgignore", "100644", "y"}, tfile{"a.txt", "100644", "a"}))
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	if want := []string{".hg/hgrc", "sub/.H\u200cg/store/x"}; !slices.Equal(fl.skips.hg, want) {
		t.Errorf("skipped .hg entries %q, want %q", fl.skips.hg, want)
	}
	for _, p := range []string{".hg", "sub/.H\u200cg"} {
		if _, err := os.Lstat(filepath.Join(fl.dir, p)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q in the fill: %v", p, err)
		}
	}
	for _, p := range []string{".hgignore", "a.txt"} {
		if _, err := os.Lstat(filepath.Join(fl.dir, p)); err != nil {
			t.Errorf("%q is not in the fill: %v", p, err)
		}
	}
}

// Check 2: a name the disk refuses is the commit's fault, HS002 on one line with the name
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
		isHS(t, visible(p), err, "HS002", refused+"this disk refuses a name in it ("+c.errno.Error()+"): "+visible(c.named))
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
		isHS(t, c.why, err, "HS002", refused+"two names in this commit are the same on this disk: "+visible(c.named))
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
		if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.HasPrefix(herr.Message, refused+"two names in this commit are the same on this disk: ") {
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

// Step 1: a record that does not parse is HS002, a mode the fill does not write is HS002 by
// name, BAD is HS012, and a last record without its NUL was cut short.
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
	isHS(t, "BAD", err, "HS012", `A file of this commit is not in this clone: gone\n`)
	for _, mode := range []string{"100664", "040000", "120755", "1006440"} {
		_, err := parseTreeList(rec(mode, "blob", "3", "x\ty") + "\x00")
		isHS(t, "mode "+mode, err, "HS002", refused+"it holds an entry of a kind Hindsight does not write (mode "+mode+`): x\ty`)
	}
	for _, r := range []string{
		rec("100644", "commit", "3", "x"), rec("160000", "commit", "3", "x"), rec("160000", "blob", "-", "x"), rec("100644", "blob", "-", "x"),
		rec("100644", "blob", "+3", "x"), rec("100644", "blob", "-3", "x"), rec("100644", "blob", "3x", "x"), rec("100644", "blob", "3 3", "x"),
		rec("100644", "blob", "99999999999999999999", "x"), rec("100644", "blob", "", "x"),
		"100644 blob " + sha + "\tx", "100644 blob " + sha + " 3", "100644 blob abc 3\tx", "100644  blob " + sha + " 3\tx",
		"100644 blob " + sha + "3\tx", "", "\n",
	} {
		_, err := parseTreeList(rec("100644", "blob", "1", "ok") + "\x00" + r + "\x00")
		isHS(t, visible(r), err, "HS002", refused+"git listed an entry Hindsight cannot read: "+visible(r))
	}
	_, err = parseTreeList(rec("100644", "blob", "1", "ok") + "\x00" + rec("100644", "blob", "1", "cut"))
	isHS(t, "a last record cut short", err, "HS002", refused+"git listed an entry Hindsight cannot read: "+visible(rec("100644", "blob", "1", "cut")))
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
	fl := &fill{dir: filepath.Join(t.TempDir(), "wt"), made: map[string]bool{}}
	blobs := map[string]string{}
	for _, e := range entries {
		if e.mode != "160000" {
			blobs[e.path] = e.obj
		}
	}
	fl.tree = &objTree{root: dir, blobs: blobs}
	defer fl.tree.Close()
	count := func() int {
		n := 0
		filepath.WalkDir(fl.dir, func(_ string, _ fs.DirEntry, err error) error {
			if err == nil {
				n++
			}
			return nil
		})
		return n
	}
	var seen []int
	fillStepSeam = func(*fill) { seen = append(seen, count()) }
	t.Cleanup(func() { fillStepSeam = nil })
	err = writeFill(fl, entries)
	fillStepSeam = nil
	if fl.wt != nil {
		defer fl.wt.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	seen = append(seen, count())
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

// Step 4: a write the disk refuses for rights is this machine's HS015, with the path escaped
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
	if !errors.As(err, &herr) || herr.Code != "HS015" || herr.Message != `The replay could not fill its files: writing d\n/x failed: `+syscall.EACCES.Error() ||
		!slices.Equal(herr.Fix, []string{"Free some disk space, or set TMPDIR to a folder you can write to"}) {
		t.Errorf("a write refused for rights: %#v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(box, "tmp", "hs-verify-*")); len(left) > 0 {
		os.Chmod(filepath.Join(left[0], "wt", "d\n"), 0o755) // so t.TempDir can remove it
		t.Errorf("the refused write left %q", left)
	}
}

// Step 4: room, rights and any other write error are this machine's HS015; a name the disk
// merges or refuses is the commit's HS002. The path is escaped, the OS error never shown whole.
func TestFillWriteErrorsNameTheirCause(t *testing.T) {
	for _, c := range []struct {
		errno      syscall.Errno
		code, text string
	}{
		{syscall.ENOSPC, "HS015", `The replay could not fill its files: writing a\nb failed: ` + syscall.ENOSPC.Error()},
		{syscall.EDQUOT, "HS015", `The replay could not fill its files: writing a\nb failed: ` + syscall.EDQUOT.Error()},
		{syscall.EPERM, "HS015", `The replay could not fill its files: writing a\nb failed: ` + syscall.EPERM.Error()},
		{syscall.EIO, "HS015", `The replay could not fill its files: writing a\nb failed: ` + syscall.EIO.Error()},
		{syscall.EEXIST, "HS002", refused + `two names in this commit are the same on this disk: a\nb`},
		{syscall.EILSEQ, "HS002", refused + "this disk refuses a name in it (" + syscall.EILSEQ.Error() + `): a\nb`},
		{syscall.ENAMETOOLONG, "HS002", refused + "this disk refuses a name in it (" + syscall.ENAMETOOLONG.Error() + `): a\nb`},
	} {
		isHS(t, c.errno.Error(), writeErr(&os.PathError{Op: "open", Path: "a\nb", Err: c.errno}, "a\nb"), c.code, c.text)
	}
	if err := writeErr(nil, "a"); err != nil {
		t.Errorf("no error: %v", err)
	}
}
