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

// Check 6: a link is made only when its target, walked by its text, stays inside and passes
// through no link; once all exist, one that leaves, loops or meets a file is removed, and one to
// a missing path stays only without a .. part. Each refused link is listed, a big link blob is
// never read, and once the command makes x/, no link in the fill leads outside it.
func TestFillLinksRefused(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	box, _ := fillBox(t)
	t.Cleanup(func() { fillStepSeam, fillBlobSeam = nil, nil })
	base := []tfile{{"README.md", "100644", "read me\n"}, {"file.txt", "100644", "f\n"},
		{"docs/r", "120000", "../README.md"}, {"keep", "120000", "missing.txt"}}
	for _, c := range []struct {
		why    string
		links  []tfile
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
		{"an empty target", []tfile{{"e", "120000", ""}}, []string{"e"}, []string{"e"}},
		{"a NUL in the target", []tfile{{"n", "120000", "a\x00b"}}, []string{"n"}, []string{"n"}},
		{"a link blob over 1023 bytes", []tfile{{"big", "120000", strings.Repeat("a/", 600)}}, []string{"big"}, []string{"big"}},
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
		fl, err := fillTree(dir, f.commitOf(dir, append(slices.Clone(base), c.links...)...))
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
		if fi, err := os.Lstat(filepath.Join(fl.dir, "keep")); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("%s: the link to a missing file inside is gone (%v)", c.why, err)
		}
		if err := os.Mkdir(filepath.Join(fl.dir, "x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if out := linksLeadingOut(t, fl); len(out) > 0 {
			t.Errorf("%s: once x/ exists, links lead out of the fill: %q", c.why, out)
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

// Check 3: a HEAD file or link beside objects, refs, commondir or config, as the disk itself
// names them, is removed and listed, and git then finds no repo there; the same files with HEAD
// kept are a repo to the same git call. A folder named HEAD, and a HEAD with no marker beside it,
// stay.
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
		{"objects and refs spelled with U+017F", [][2]string{{"objects", objects}, {"refs", refs}}, []tfile{head("HEAD"), file(objects + "/x"), file(refs + "/x"), cfg("config")}, "", []string{"HEAD"}},
		{"an executable REFS file", [][2]string{{"refs", "REFS"}}, []tfile{head("HEAD"), {"REFS", "100755", ""}, file("objects/x"), cfg("config")}, "", []string{"HEAD"}},
		{"HEAD beside objects only", nil, []tfile{head("HEAD"), file("objects/x")}, "-", []string{"HEAD"}},
		{"HEAD beside refs only", nil, []tfile{head("HEAD"), file("refs/x")}, "-", []string{"HEAD"}},
		{"HEAD beside commondir only", nil, []tfile{head("HEAD"), file("commondir")}, "-", []string{"HEAD"}},
		{"HEAD beside config only", nil, []tfile{head("HEAD"), cfg("config")}, "-", []string{"HEAD"}},
		{"HEAD beside objects spelled with U+017F only", [][2]string{{"objects", objects}}, []tfile{head("HEAD"), file(objects + "/x")}, "-", []string{"HEAD"}},
		{"HEAD beside refs spelled with U+017F only", [][2]string{{"refs", refs}}, []tfile{head("HEAD"), file(refs + "/x")}, "-", []string{"HEAD"}},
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
		if !slices.Equal(fl.skips.heads, c.heads) {
			t.Errorf("%s: listed %q, want %q", c.why, fl.skips.heads, c.heads)
		}
		for _, e := range c.files {
			_, err := os.Lstat(filepath.Join(fl.dir, e.path))
			if gone := errors.Is(err, fs.ErrNotExist); gone != slices.Contains(c.heads, e.path) || err != nil && !gone {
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

// Step 3: fillStep runs before each disk call of the links step and the probe, so the deadline
// stops them between any two, with nothing made or removed after it.
func TestLinksAndProbeStepBeforeEachDiskCall(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	entries, err := listTree(dir, f.commitOf(dir, tfile{"HEAD", "100644", "ref: refs/heads/main\n"}, tfile{"config", "100644", ""},
		tfile{"a.txt", "100644", "a"}, tfile{"abs", "120000", "/x"}, tfile{"d/up", "120000", "../a.txt"},
		tfile{"f", "120000", "q/q/.."}, tfile{"keep", "120000", "d/none/x"}, tfile{"q", "120000", "."}))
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
	linksAndProbe := func(fl *fill) error {
		if err := fillLinks(fl, entries); err != nil {
			return err
		}
		return probeRepos(fl)
	}
	fl := written()
	steps := 0
	fillStepSeam = func(*fill) { steps++ }
	err = linksAndProbe(fl)
	fillStepSeam = nil
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fl.skips.links, []string{"abs", "f"}) || !slices.Equal(fl.skips.heads, []string{"HEAD"}) {
		t.Fatalf("listed links %q and heads %q, want [abs f] and [HEAD]", fl.skips.links, fl.skips.heads)
	}
	// links: d/up made 1, f looks up q and is made 2, keep looks up d and d/none and is made 3, q made 1,
	// 4 Stats, f removed 1; probe: wt's .git, HEAD, 4 markers and HEAD removed 7, d's .git and HEAD 2
	if steps != 21 {
		t.Fatalf("%d steps, want one before each of the 21 disk calls", steps)
	}
	for k := 1; k <= steps; k++ {
		fl := written()
		n := 0
		var atK map[string]string
		fillStepSeam = func(fl *fill) {
			if n++; n == k {
				atK = diskOf(fl.dir)
				fl.until = time.Now().Add(-time.Second)
			}
		}
		err := linksAndProbe(fl)
		fillStepSeam = nil
		isHS(t, "the deadline at step "+strconv.Itoa(k), err, "HS015", "The replay could not fill its files: filling the files took longer than 60 s")
		if after := diskOf(fl.dir); n != k || !maps.Equal(after, atK) {
			t.Errorf("the deadline at step %d: %d steps after it, the disk went from %v to %v", k, n-k, atK, after)
		}
	}
}
