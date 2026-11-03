package main

// Checks 3 and 6, and the link parts of checks 2 and 5, of docs/specs/hands-off-p1c-no-checkout.md: the links and the probe.

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// diskMerges tells whether this disk takes name b for a file named a (letter case, Unicode folding).
func diskMerges(t *testing.T, a, b string) bool {
	d := t.TempDir()
	putFile(t, filepath.Join(d, a), "")
	_, err := os.Lstat(filepath.Join(d, b))
	return err == nil
}

// diskOf maps each path under dir to its kind, so a test sees anything made or removed.
func diskOf(dir string) map[string]string {
	got := map[string]string{}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			got[p] = d.Type().String()
		}
		return nil
	})
	return got
}

// linksLeadingOut lists the links in the fill that the kernel resolves to a place outside it.
func linksLeadingOut(t *testing.T, fl *fill) []string {
	t.Helper()
	real, err := filepath.EvalSymlinks(fl.dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	filepath.WalkDir(fl.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		if to, err := filepath.EvalSymlinks(p); err == nil && to != real && !strings.HasPrefix(to, real+"/") {
			out = append(out, p+" -> "+to)
		}
		return nil
	})
	return out
}

// Check 6: a link is made only when its target, walked by its text, stays inside, passes through
// no link and names no .git or .hg; once all exist and the probe has run, the walk runs again and
// one that leaves, loops, meets a file or names a missing HEAD or repo marker is removed, one to a
// missing path stays only without a .. part, and the verdicts run again until no removal leaves a
// link pointing at nothing. Each refused link is listed, a big link blob is never read, and once
// the command makes x/ and HEAD/, no link in the fill leads outside it.
func TestFillLinksRefused(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	t.Cleanup(func() { fillStepSeam, fillBlobSeam = nil, nil })
	base := []tfile{{"README.md", "100644", "read me\n"}, {"file.txt", "100644", "f\n"},
		{"docs/r", "120000", "../README.md"}, {"keep", "120000", "missing.txt"}, {"keep2", "120000", "a..b"}}
	head := tfile{"HEAD", "100644", "ref: refs/heads/main\n"}
	for _, c := range []struct {
		why    string
		files  []tfile  // the links, and any file they need
		listed []string // in the order the fill lists them
		never  []string // refused by the walk, before they exist: never on the disk
	}{
		{"an absolute link", []tfile{{"abs", "120000", "/etc"}}, []string{"abs"}, []string{"abs"}},
		{"a link above the fill", []tfile{{"up", "120000", "../x"}}, []string{"up"}, []string{"up"}},
		{"d -> . and f -> d/d/d/..", []tfile{{"d", "120000", "."}, {"f", "120000", "d/d/d/.."}}, []string{"f"}, []string{"f"}},
		{"f -> z/z/z/.. made before z -> .", []tfile{{"z", "120000", "."}, {"f", "120000", "z/z/z/.."}}, []string{"f"}, nil},
		{"d -> . and l -> d/d/d/x/../../../..", []tfile{{"d", "120000", "."}, {"l", "120000", "d/d/d/x/../../../.."}}, []string{"l"}, []string{"l"}},
		{"l -> z/z/z/x/../../../.. made before z -> .", []tfile{{"z", "120000", "."}, {"l", "120000", "z/z/z/x/../../../.."}}, []string{"l"}, nil},
		{"a loop", []tfile{{"a", "120000", "b"}, {"b", "120000", "a"}}, []string{"a", "b"}, nil},
		{"a link through a file", []tfile{{"l", "120000", "file.txt/x"}}, []string{"l"}, []string{"l"}},
		{"a link through a link to a file inside", []tfile{{"d", "120000", "."}, {"m", "120000", "d/README.md"}}, []string{"m"}, []string{"m"}},
		{"a -> z/README.md made before z -> .", []tfile{{"z", "120000", "."}, {"a", "120000", "z/README.md"}}, []string{"a"}, nil},
		{"q -> zm/../d/f made before zm, through d", []tfile{{"sub/f", "100644", "f"}, {"sub2/x", "100644", "x"},
			{"d", "120000", "sub"}, {"zm", "120000", "sub2"}, {"q", "120000", "zm/../d/f"}}, []string{"q"}, []string{"q"}},
		{"a part the disk refuses to look up", []tfile{{"l", "120000", strings.Repeat("a", 300) + "/y"}}, []string{"l"}, []string{"l"}},
		{"an empty target", []tfile{{"e", "120000", ""}}, []string{"e"}, []string{"e"}},
		{"a NUL in the target", []tfile{{"n", "120000", "a\x00b"}}, []string{"n"}, []string{"n"}},
		{"a link blob over 1023 bytes", []tfile{{"big", "120000", strings.Repeat("a/", 600)}}, []string{"big"}, []string{"big"}},
		{"a link to .git", []tfile{{"g", "120000", ".git"}}, []string{"g"}, []string{"g"}},
		{"a link through a folder named like .git", []tfile{{"g", "120000", "sub/.GIT/config"}}, []string{"g"}, []string{"g"}},
		{"a link into .hg", []tfile{{"h", "120000", ".Hg/hgrc"}}, []string{"h"}, []string{"h"}},
		{"links to .hg., .hg with a space and .hg:x", []tfile{{"h1", "120000", ".hg."}, {"h2", "120000", ".hg /hgrc"}, {"h3", "120000", "sub/.hg:x"}},
			[]string{"h1", "h2", "h3"}, []string{"h1", "h2", "h3"}},
		{"a link to a missing HEAD", []tfile{{"v", "120000", "HEAD"}}, []string{"v"}, nil},
		{"a link to a missing head", []tfile{{"v", "120000", "x/../head"}}, []string{"v"}, nil},
		{"a link to a missing commondir", []tfile{{"c", "120000", "commondir"}}, []string{"c"}, nil},
		{"settings.ini -> config beside HEAD, config missing", []tfile{head, {"settings.ini", "120000", "config"}}, []string{"settings.ini"}, nil},
		{"links to a missing objects, refs and hooks", []tfile{{"h", "120000", "hooks"}, {"o", "120000", "objects"}, {"r", "120000", "sub/refs"}},
			[]string{"h", "o", "r"}, nil},
		{"o -> objectſ, k -> hooks with a Kelvin sign, c -> config with U+200C", []tfile{{"c", "120000", "con\u200cfig"}, {"k", "120000", "hoo\u212as"}, {"o", "120000", "objectſ"}},
			[]string{"c", "k", "o"}, nil},
		{"o -> objects/ and r -> REFS/.", []tfile{{"o", "120000", "objects/"}, {"r", "120000", "REFS/."}}, []string{"o", "r"}, nil},
		{"a link to a HEAD that stays", []tfile{head, {"v", "120000", "HEAD"}}, nil, nil},
		{"a link to a HEAD the probe removes", []tfile{head, {"config", "100644", ""}, {"v", "120000", "HEAD"}}, []string{"v"}, nil},
		{"A -> HEAD made before HEAD -> README.md, v -> HEAD after it", []tfile{{"A", "120000", "HEAD"}, {"HEAD", "120000", "README.md"}, {"v", "120000", "HEAD"}}, nil, nil},
		{"v -> HEAD, where HEAD -> d/README.md is refused through d -> .", []tfile{{"HEAD", "120000", "d/README.md"}, {"d", "120000", "."}, {"v", "120000", "HEAD"}},
			[]string{"HEAD", "v"}, nil},
		{"A -> HEAD/../d/d/d/../../../secret.txt made before the links HEAD and d, config beside HEAD", []tfile{
			{"A", "120000", "HEAD/../d/d/d/../../../secret.txt"}, {"HEAD", "120000", "sub/deep"}, {"d", "120000", "."},
			{"config", "100644", ""}, {"sub/deep/f", "100644", "f"}, {"sub/d/d/d/f", "100644", "f"}, {"sub/secret.txt", "100644", "s"}},
			[]string{"A"}, nil},
	} {
		seen := map[string]bool{}
		fillStepSeam = func(fl *fill) {
			for _, p := range c.never {
				if fl.wt == nil {
					return // wt is not there yet
				}
				if _, err := os.Lstat(filepath.Join(fl.dir, p)); err == nil {
					seen[p] = true
				}
			}
		}
		var read []string
		fillBlobSeam = func(p string) { read = append(read, p) }
		fl, err := fillTree(dir, f.commitOf(dir, append(slices.Clone(base), c.files...)...))
		fillStepSeam, fillBlobSeam = nil, nil
		if err != nil {
			t.Errorf("%s: %v", c.why, err)
			continue
		}
		if !slices.Equal(fl.skips.links, c.listed) {
			t.Errorf("%s: listed %q, want %q", c.why, fl.skips.links, c.listed)
		}
		for _, p := range c.listed {
			if _, err := os.Lstat(filepath.Join(fl.dir, p)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: the refused link %s is in the fill (%v)", c.why, p, err)
			}
		}
		for _, p := range c.never {
			if seen[p] {
				t.Errorf("%s: the link %s was made before it was refused", c.why, p)
			}
		}
		if slices.Contains(read, "big") {
			t.Errorf("%s: the big link blob was read", c.why)
		}
		if b, err := os.ReadFile(filepath.Join(fl.dir, "docs", "r")); err != nil || string(b) != "read me\n" {
			t.Errorf("%s: docs/r -> ../README.md reads %q (%v)", c.why, b, err)
		}
		for _, p := range []string{"keep", "keep2"} {
			if fi, err := os.Lstat(filepath.Join(fl.dir, p)); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
				t.Errorf("%s: the link %s to a missing file inside is gone (%v)", c.why, p, err)
			}
		}
		for _, p := range []string{"x", "HEAD"} {
			if err := os.Mkdir(filepath.Join(fl.dir, p), 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				t.Fatal(err)
			}
		}
		if out := linksLeadingOut(t, fl); len(out) > 0 {
			t.Errorf("%s: once x/ and HEAD/ exist, links lead out of the fill: %q", c.why, out)
		}
		fl.done()
		leftInBox(t, c.why, box)
	}
}

// Check 6: a link whose name the disk already holds is HS002 like a file: the same name twice in
// one tree, a link beside a file of its name, and where the disk ignores letter case, a link
// readme beside a file README.
func TestFillLinkSameNameIsHS002(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	cases := [][]tfile{{{"a", "120000", "x"}, {"a", "120000", "y"}}, {{"a", "100644", "1"}, {"a", "120000", "x"}}}
	if diskMerges(t, "README", "readme") {
		cases = append(cases, []tfile{{"README", "100644", "1"}, {"readme", "120000", "x"}})
	} else {
		t.Log("skipped the link readme beside the file README: this disk keeps them apart by letter case")
	}
	for _, files := range cases {
		named := files[1].path
		_, err := fillTree(dir, f.commitOf(dir, files...))
		isHS(t, "the link "+named, err, "HS002", refused+"two names in this commit are the same on this disk: "+named)
		leftInBox(t, "the link "+named, box)
	}
}

// Check 2: a refused link is listed by its raw path, which the note builder escapes once: a
// newline in its name shows as \n on one line, and the target it held is not in the list.
func TestFillRefusedLinkListedByItsPath(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fillBox(t)
	fl, err := fillTree(dir, f.commitOf(dir, tfile{"a.txt", "100644", "a"}, tfile{"bad\nlink", "120000", "/x\ny"}))
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	if !slices.Equal(fl.skips.links, []string{"bad\nlink"}) {
		t.Fatalf("listed %q, want the link's raw path", fl.skips.links)
	}
	if v := visible(fl.skips.links[0]); v != `bad\nlink` || strings.Contains(v, "\n") {
		t.Errorf("the skip path shows as %q, want it escaped on one line", v)
	}
}

// Check 5: a relative link inside resolves to its file, from the top and from a folder.
func TestFillLinkResolvesToItsFile(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fillBox(t)
	fl, err := fillTree(dir, f.commitOf(dir, tfile{"a.txt", "100644", "plain\n"}, tfile{"d/e/f.txt", "100644", "deep\n"},
		tfile{"ln", "120000", "a.txt"}, tfile{"d/up", "120000", "../a.txt"}, tfile{"down", "120000", "d/e/f.txt"}))
	if err != nil {
		t.Fatal(err)
	}
	defer fl.done()
	for p, want := range map[string]string{"ln": "plain\n", "d/up": "plain\n", "down": "deep\n"} {
		fi, err := os.Lstat(filepath.Join(fl.dir, p))
		b, rerr := os.ReadFile(filepath.Join(fl.dir, p))
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 || rerr != nil || string(b) != want {
			t.Errorf("the link %s: %v, reads %q (%v), want a link to %q", p, err, b, rerr, want)
		}
	}
	if len(fl.skips.links) > 0 {
		t.Errorf("listed %q, want none", fl.skips.links)
	}
}

// writeLayout writes files into a plain folder, as a checkout would, so the test can show git takes them for a repo.
func writeLayout(t *testing.T, dir string, files []tfile) {
	t.Helper()
	for _, fl := range files {
		p := filepath.Join(dir, fl.path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		switch fl.mode {
		case "120000":
			err = os.Symlink(fl.data, p)
		case "100755":
			err = os.WriteFile(p, []byte(fl.data), 0o755)
		default:
			err = os.WriteFile(p, []byte(fl.data), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Check 3: a HEAD file or link beside objects, refs, commondir, config or hooks, as the disk
// itself names them and of any type, a link to a missing target too, is removed and listed, and
// git then finds no repo there; the same files with HEAD kept are a repo to the same git call. A
// HEAD link the probe removes, a lowercase head too, is not judged again as a link. A folder named
// HEAD, and a HEAD with no marker beside it, stay.
func TestProbeRemovesHEADOfRepoShapedFolders(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	const value = "from-the-commit"
	head := func(p string) tfile { return tfile{p, "100644", "ref: refs/heads/main\n"} }
	cfg := func(p string) tfile { return tfile{p, "100644", "[x]\n\ty = " + value + "\n"} }
	file := func(p string) tfile { return tfile{p, "100644", strings.Repeat("1", 40) + "\n"} }
	getXY := func(at string) string {
		out, _ := f.cmd(at, "config", "--get", "x.y").CombinedOutput() // plain git: no ceiling, no safe.bareRepository
		return strings.TrimSpace(string(out))
	}
	objects, refs := "objectſ", "refſ"
	for _, c := range []struct {
		why   string
		disk  [][2]string // the case runs only where the disk takes each first name for the second
		files []tfile
		at    string   // where git looks for the commit's value; "-" for a folder that is no repo even with its HEAD
		heads []string // the HEAD files the probe removes and lists
	}{
		{"a bare repo at the top", nil, []tfile{head("HEAD"), file("objects/x"), file("refs/heads/main"), cfg("config")}, "", []string{"HEAD"}},
		{"a bare repo in sub/", nil, []tfile{file("a.txt"), head("sub/HEAD"), file("sub/objects/x"), file("sub/refs/heads/main"), cfg("sub/config")}, "sub", []string{"sub/HEAD"}},
		{"HEAD and commondir", nil, []tfile{head("HEAD"), {"commondir", "100644", "common\n"}, file("common/objects/x"), file("common/refs/heads/main"), cfg("common/config")}, "", []string{"HEAD"}},
		{"HEAD a link to a missing ref", nil, []tfile{{"HEAD", "120000", "refs/heads/main"}, file("objects/x"), file("refs/x"), cfg("config")}, "", []string{"HEAD"}},
		{"HEAD a link with a .. part", nil, []tfile{{"HEAD", "120000", "refs/heads/../heads/main"}, file("objects/x"), file("refs/heads/x"), cfg("config")}, "", []string{"HEAD"}},
		{"objects and refs spelled with U+017F", [][2]string{{"objects", objects}, {"refs", refs}}, []tfile{head("HEAD"), file(objects + "/x"), file(refs + "/x"), cfg("config")}, "", []string{"HEAD"}},
		{"an executable REFS file", [][2]string{{"refs", "REFS"}}, []tfile{head("HEAD"), {"REFS", "100755", ""}, file("objects/x"), cfg("config")}, "", []string{"HEAD"}},
		{"HEAD beside objects only", nil, []tfile{head("HEAD"), file("objects/x")}, "-", []string{"HEAD"}},
		{"HEAD beside refs only", nil, []tfile{head("HEAD"), file("refs/x")}, "-", []string{"HEAD"}},
		{"HEAD beside commondir only", nil, []tfile{head("HEAD"), file("commondir")}, "-", []string{"HEAD"}},
		{"HEAD beside config only", nil, []tfile{head("HEAD"), cfg("config")}, "-", []string{"HEAD"}},
		{"HEAD beside a config/ folder only", nil, []tfile{head("HEAD"), file("config/x")}, "-", []string{"HEAD"}},
		{"HEAD beside hooks/ only", nil, []tfile{head("HEAD"), file("hooks/pre-commit")}, "-", []string{"HEAD"}},
		{"HEAD beside only a link objects to a missing target", nil, []tfile{head("HEAD"), {"objects", "120000", "build/out"}}, "-", []string{"HEAD"}},
		{"HEAD beside only a link refs to a missing target", nil, []tfile{head("HEAD"), {"refs", "120000", "x"}}, "-", []string{"HEAD"}},
		{"HEAD beside objects spelled with U+017F only", [][2]string{{"objects", objects}}, []tfile{head("HEAD"), file(objects + "/x")}, "-", []string{"HEAD"}},
		{"HEAD beside refs spelled with U+017F only", [][2]string{{"refs", refs}}, []tfile{head("HEAD"), file(refs + "/x")}, "-", []string{"HEAD"}},
		{"a link head -> x/../y the probe removes", [][2]string{{"HEAD", "head"}}, []tfile{{"head", "120000", "x/../y"}, cfg("config")}, "-", []string{"HEAD"}},
		{"a folder named HEAD beside config/", nil, []tfile{file("HEAD/x"), file("config/y")}, "-", nil},
		{"a HEAD file with no marker beside it", nil, []tfile{head("HEAD"), file("a.txt")}, "-", nil},
	} {
		if i := slices.IndexFunc(c.disk, func(p [2]string) bool { return !diskMerges(t, p[0], p[1]) }); i >= 0 {
			t.Logf("skipped %s: this disk keeps %q and %q apart", c.why, c.disk[i][0], c.disk[i][1])
			continue
		}
		fl, err := fillTree(dir, f.commitOf(dir, c.files...))
		if err != nil {
			t.Errorf("%s: %v", c.why, err)
			continue
		}
		if !slices.Equal(fl.skips.heads, c.heads) || len(fl.skips.links) > 0 {
			t.Errorf("%s: listed heads %q and links %q, want %q and none", c.why, fl.skips.heads, fl.skips.links, c.heads)
		}
		for _, e := range c.files {
			_, err := os.Lstat(filepath.Join(fl.dir, e.path))
			// a HEAD is listed as HEAD whatever letter case the disk holds it in
			listed := slices.ContainsFunc(c.heads, func(h string) bool { return strings.EqualFold(h, e.path) })
			if gone := errors.Is(err, fs.ErrNotExist); gone != listed || err != nil && !gone {
				t.Errorf("%s: %s in the fill: %v", c.why, e.path, err)
			}
		}
		if c.at != "-" {
			if got := getXY(filepath.Join(fl.dir, c.at)); strings.Contains(got, value) {
				t.Errorf("%s: git found a repo in the fill and read %q", c.why, got)
			}
			ctl := t.TempDir()
			writeLayout(t, ctl, c.files)
			if got := getXY(filepath.Join(ctl, c.at)); got != value {
				t.Errorf("%s: the control with HEAD kept gave %q, want git to read %q", c.why, got, value)
			}
		}
		fl.done()
		leftInBox(t, c.why, box)
	}
	if !diskMerges(t, "D", "d") {
		t.Log("skipped D/HEAD beside d/objects/x: this disk keeps D and d apart by letter case")
		return
	}
	_, err := fillTree(dir, f.commitOf(dir, head("D/HEAD"), file("d/objects/x"), file("d/refs/x")))
	isHS(t, "D/HEAD beside d/objects/x", err, "HS002", refused+"two names in this commit are the same on this disk: d")
	leftInBox(t, "D/HEAD beside d/objects/x", box)
}

// Step 6: the probe asks the disk, so a .git of any type the disk holds in wt or in a folder the
// fill made, however it came there, is HS002 naming it, and the fill is gone.
func TestProbeRefusesAGitEntryOnDisk(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	t.Cleanup(func() { fillStepSeam = nil })
	for _, c := range []struct {
		in, plant string
		make      func(p string) error
	}{
		{"", ".git", func(p string) error { return os.WriteFile(p, []byte("gitdir: /x\n"), 0o644) }},
		{"sub", "sub/.git", func(p string) error { return os.Mkdir(p, 0o755) }},
		{"sub", "sub/.git", func(p string) error { return os.Symlink("elsewhere", p) }},
	} {
		planted := false
		fillStepSeam = func(fl *fill) {
			if fl.wt != nil && !planted && (c.in == "" || fl.made[c.in]) {
				planted = c.make(filepath.Join(fl.dir, c.plant)) == nil
			}
		}
		_, err := fillTree(dir, f.commitOf(dir, tfile{"a.txt", "100644", "a"}, tfile{"sub/b.txt", "100644", "b"}))
		fillStepSeam = nil
		if !planted {
			t.Fatalf("%s was never planted", c.plant)
		}
		isHS(t, "a .git planted at "+c.plant, err, "HS002", refused+"it holds a file named like .git: "+c.plant)
		leftInBox(t, "a .git planted at "+c.plant, box)
	}
}

// Step 5: the layout the review ran, a .git file naming meta/ whose HEAD comes through
// meta/VERSION: written through both links, plain git runs the core.fsmonitor of meta/config. The
// fill refuses both links (a target naming .git, a missing HEAD), so the same writes make plain
// files, the fill holds no .git, and git runs nothing.
func TestFillLinksThatWouldMakeARepo(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	marker := filepath.Join(t.TempDir(), "ran")
	files := []tfile{{"fsm.sh", "100644", "touch '" + marker + "'\n"},
		{"meta/VERSION", "120000", "HEAD"}, {"meta/VERSION.example", "100644", "ref: refs/heads/main\n"},
		{"meta/config", "100644", "[core]\n\tfsmonitor = sh fsm.sh\n"}, {"meta/objects/.keep", "100644", ""}, {"meta/refs/.keep", "100644", ""},
		{"settings.cfg", "120000", ".git"}, {"settings.cfg.example", "100644", "gitdir: meta\n"}}
	// ran copies each .example over its link, as cp does, and tells whether git status then ran fsm.sh
	ran := func(at string) bool {
		t.Helper()
		for _, p := range []string{"settings.cfg", "meta/VERSION"} {
			b, err := os.ReadFile(filepath.Join(at, p+".example"))
			if err == nil {
				err = os.WriteFile(filepath.Join(at, p), b, 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		f.cmd(at, "status").Run()
		_, err := os.Stat(marker)
		os.Remove(marker)
		return err == nil
	}
	ctl := t.TempDir()
	writeLayout(t, ctl, files)
	if !ran(ctl) {
		t.Fatal("the control: written through its links, the layout did not make git run fsm.sh")
	}
	fl, err := fillTree(dir, f.commitOf(dir, files...))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"settings.cfg", "meta/VERSION"}; !slices.Equal(fl.skips.links, want) || len(fl.skips.heads) > 0 {
		t.Errorf("listed links %q and heads %q, want %q and none", fl.skips.links, fl.skips.heads, want)
	}
	if ran(fl.dir) {
		t.Error("written through the fill, the layout made git run fsm.sh")
	}
	if _, err := os.Lstat(filepath.Join(fl.dir, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the fill holds a .git once the command wrote its files (%v)", err)
	}
	fl.done()
	leftInBox(t, "the fill", box)
}

// Step 5: the layout of the security review, a HEAD file beside settings.ini -> config with no
// config: a command that copies settings.ini.example over its link and makes objects/ and refs/
// turns the folder into a repo whose config plain git reads. The fill refuses the link, so the
// same writes make a plain settings.ini, and git reads nothing of the commit's.
func TestFillLinkToAMissingConfig(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	const value = "from-the-commit"
	files := []tfile{{"HEAD", "100644", "ref: refs/heads/main\n"}, {"settings.ini", "120000", "config"},
		{"settings.ini.example", "100644", "[x]\n\ty = " + value + "\n"}}
	// run does what cp settings.ini.example settings.ini; mkdir objects refs does, then asks git for x.y there
	run := func(at string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(at, "settings.ini.example"))
		if err == nil {
			err = os.WriteFile(filepath.Join(at, "settings.ini"), b, 0o644)
		}
		for _, d := range []string{"objects", "refs"} {
			if err == nil {
				err = os.Mkdir(filepath.Join(at, d), 0o755)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		out, _ := f.cmd(at, "config", "--get", "x.y").CombinedOutput() // plain git: no ceiling, no safe.bareRepository
		return strings.TrimSpace(string(out))
	}
	ctl := t.TempDir()
	writeLayout(t, ctl, files)
	if got := run(ctl); got != value {
		t.Fatalf("the control: written through its link, the layout gave %q, want git to read %q", got, value)
	}
	fl, err := fillTree(dir, f.commitOf(dir, files...))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fl.skips.links, []string{"settings.ini"}) || len(fl.skips.heads) > 0 {
		t.Errorf("listed links %q and heads %q, want [settings.ini] and none", fl.skips.links, fl.skips.heads)
	}
	if got := run(fl.dir); strings.Contains(got, value) {
		t.Errorf("written through the fill, the layout made git read %q", got)
	}
	fl.done()
	leftInBox(t, "the fill", box)
}

// Step 6: a probe the disk refuses, a lookup in a folder it cannot search or a HEAD it cannot
// remove, is this machine's HS015 with the path escaped and only the error number's text, and
// the fill is gone: the command never meets a folder the probe could not clear.
func TestProbeRefusedForRightsIsHS015(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root looks up and removes entries whatever a folder's mode, so rights cannot refuse the probe here")
	}
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	t.Cleanup(func() {
		fillStepSeam = nil
		filepath.WalkDir(box, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0o755) // so t.TempDir can remove what a failing case left
			}
			return nil
		})
	})
	for _, c := range []struct {
		files      []tfile
		last, lock string // once last is written, the folder lock gets mode
		mode       os.FileMode
		reason     string
	}{
		{[]tfile{{"HEAD", "100644", "ref: refs/heads/main\n"}, {"config", "100644", ""}}, "config", "", 0o555, "removing HEAD failed: "},
		{[]tfile{{"a.txt", "100644", "a"}, {"s\nb/b.txt", "100644", "b"}}, "s\nb/b.txt", "s\nb", 0o000, `checking s\nb/.git failed: `},
	} {
		locked := false
		fillStepSeam = func(fl *fill) {
			if fl.wt == nil || locked {
				return
			}
			if _, err := os.Lstat(filepath.Join(fl.dir, c.last)); err == nil {
				locked = os.Chmod(filepath.Join(fl.dir, c.lock), c.mode) == nil
			}
		}
		fl, err := fillTree(dir, f.commitOf(dir, c.files...))
		fillStepSeam = nil
		if err == nil {
			fl.done()
		}
		if !locked {
			t.Fatalf("%s: the folder %q was never locked", c.reason, c.lock)
		}
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "HS015" || herr.Message != "The replay could not fill its files: "+c.reason+syscall.EACCES.Error() ||
			!slices.Equal(herr.Fix, []string{"Set TMPDIR to a folder you can write to"}) {
			t.Errorf("%s: %#v", c.reason, err)
		}
		leftInBox(t, c.reason, box)
	}
}

// changed counts the paths made, removed or changed in kind from a to b.
func changed(a, b map[string]string) int {
	n := 0
	for p, k := range a {
		if b[p] != k {
			n++
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			n++
		}
	}
	return n
}

// Step 3: fillStep runs before each disk call of the links step and the probe it runs once, so
// the deadline stops them between any two, with nothing made or removed after it.
func TestLinksAndProbeStepBeforeEachDiskCall(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	entries, err := listTree(dir, f.commitOf(dir, tfile{"HEAD", "100644", "ref: refs/heads/main\n"}, tfile{"config", "100644", ""},
		tfile{"a.txt", "100644", "a"}, tfile{"abs", "120000", "/x"}, tfile{"d/up", "120000", "../a.txt"},
		tfile{"f", "120000", "q/q/.."}, tfile{"keep", "120000", "d/none/x"}, tfile{"q", "120000", "."}, tfile{"w", "120000", "d/HEAD"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fillStepSeam = nil })
	written := func() *fill {
		fl := writeFillOf(t, dir, entries)
		if err := writeFill(fl, entries); err != nil {
			t.Fatal(err)
		}
		return fl
	}
	fl := written()
	steps := 0
	last := diskOf(fl.dir)
	// one disk call between two steps changes at most one entry; more means a call had no step of its own
	oneCall := func(now map[string]string) {
		if n := changed(last, now); n > 1 {
			t.Errorf("%d entries changed after step %d, want one disk call between two steps: %v to %v", n, steps, last, now)
		}
		last = now
	}
	fillStepSeam = func(fl *fill) { oneCall(diskOf(fl.dir)); steps++ }
	err = fillLinks(fl, entries)
	fillStepSeam = nil
	oneCall(diskOf(fl.dir))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fl.skips.links, []string{"abs", "f", "w"}) || !slices.Equal(fl.skips.heads, []string{"HEAD"}) {
		t.Fatalf("listed links %q and heads %q, want [abs f w] and [HEAD]", fl.skips.links, fl.skips.heads)
	}
	// links: d/up made 1, f looks up q and is made 2, keep looks up d and d/none and is made 3, q made 1,
	// w looks up d and is made 2; probe: wt's .git, HEAD, 4 markers and HEAD removed 7, d's .git and
	// HEAD 2; first round: the 5 links looked up 5, f walks q 1, keep walks d and d/none 2, w walks d
	// and looks up d/HEAD 2, 3 Stats; f and w removed 2; second round: 3 Stats
	if steps != 36 {
		t.Fatalf("%d steps, want one before each of the 36 disk calls", steps)
	}
	for k := 1; k <= steps; k++ {
		fl := written()
		before := diskOf(fl.dir)
		n := 0
		var atK map[string]string
		fillStepSeam = func(fl *fill) {
			if n++; n == k {
				atK = diskOf(fl.dir)
				fl.until = time.Now().Add(-time.Second)
			}
		}
		err := fillLinks(fl, entries)
		fillStepSeam = nil
		isHS(t, "the deadline at step "+strconv.Itoa(k), err, "HS015", "The replay could not fill its files: filling the files took longer than 60 s")
		if after := diskOf(fl.dir); n != k || !maps.Equal(after, atK) {
			t.Errorf("the deadline at step %d: %d steps after it, the disk went from %v to %v", k, n-k, atK, after)
		}
		if k == 1 && !maps.Equal(atK, before) {
			t.Errorf("the first step came after a disk call: the disk went from %v to %v", before, atK)
		}
	}
}
