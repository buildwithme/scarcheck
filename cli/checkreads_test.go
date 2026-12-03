package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// Check 8 of docs/specs/hands-off-p1e-budgets.md: a check reads each content once for all its grep
// checks, sizes first in a tree, at most checkReadCap of distinct content, and keeps at most
// checkKeepCap findings and checkTextCap of their lines.

// readsJSON is the part of scar check --json these tests read.
type readsJSON struct {
	Data struct {
		Repeats []struct {
			Lesson string `json:"lesson"`
			File   string `json:"file"`
			Line   int    `json:"line"`
		} `json:"repeats"`
		NotShown        int           `json:"repeats_not_shown"`
		SkippedFiles    []skippedFile `json:"skipped_files"`
		Allowed         []Allowed     `json:"allowed"`
		AllowedNotShown int           `json:"allowed_not_shown"`
		Skipped         []Skipped     `json:"skipped"`
		SkippedNotShown int           `json:"skipped_not_shown"`
	} `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func readsCheck(t *testing.T, tr *testRepo, want int, args ...string) readsJSON {
	t.Helper()
	code, so, se := hsRun(tr.root, append([]string{"check", "--json"}, args...)...)
	if code != want {
		t.Fatalf("scar check %v: exit %d, want %d\n%s%s", args, code, want, so, se)
	}
	var c readsJSON
	if err := json.Unmarshal([]byte(so), &c); err != nil {
		t.Fatalf("scar check %v --json: %v\n%s", args, err, so)
	}
	return c
}

// readsLesson writes the verified lesson L-<n> with one grep check.
func readsLesson(tr *testRepo, n int, grep string) {
	tr.lesson(fmt.Sprintf("L-%03d", n), fmt.Sprintf("rule: Rule %d stays.\nscope: repo\nstatus: verified\nchecks:\n  - grep: '%s'\n", n, grep))
}

// readsRepo is a set-up repo with the lesson L-001 for grep, all committed, so a check reads only
// the files a test adds.
func readsRepo(t *testing.T, grep string) *testRepo {
	tr := newTestRepo(t)
	tr.init("claude-code")
	readsLesson(tr, 1, grep)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "set up")
	return tr
}

// paths names files of tr for scar check <paths>: by tr's real path, which the repo's top is.
func (tr *testRepo) paths(names ...string) []string {
	var out []string
	for _, n := range names {
		out = append(out, filepath.Join(realPath(tr.root), n))
	}
	return out
}

// countOpens counts the opens of repo files outside .scarcheck, by path, until the test ends.
func countOpens(t *testing.T) map[string]int {
	opens := map[string]int{}
	limitSeam(t, &repoFileSeam, func(rel string) {
		if !strings.HasPrefix(rel, ".scarcheck") {
			opens[rel]++
		}
	})
	return opens
}

// countBatchReads counts the objects asked of the batch reader, by id, until the test ends.
func countBatchReads(t *testing.T) map[string]int {
	reads := map[string]int{}
	limitSeam(t, &batchReadSeam, func(obj string) { reads[obj]++ })
	return reads
}

// countBatchStarts counts the git cat-file processes started with option opt until the test ends.
func countBatchStarts(t *testing.T, opt string) *int {
	n := new(int)
	limitSeam(t, &gitStarted, func(c *exec.Cmd) {
		if slices.Equal(c.Args[1:], []string{"cat-file", opt}) {
			*n++
		}
	})
	return n
}

// 2000 tracked links to one 1 MB file with a match: --all opens the file once, --staged asks the
// batch reader for 2 objects (the shared link text and the blob), and each reports 2001 findings,
// one per path, in file order.
func TestCheckReadsLinksReadOnce(t *testing.T) {
	tr := readsRepo(t, `moment\(`)
	tr.write("big.js", "moment()\n"+strings.Repeat(strings.Repeat("x", 1023)+"\n", 1024))
	paths := []string{"big.js"}
	for i := range 2000 {
		p := fmt.Sprintf("l%04d.js", i)
		if err := os.Symlink("big.js", filepath.Join(tr.root, p)); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	tr.git("add", "-A")
	check := func(form string, c readsJSON) {
		t.Helper()
		if len(c.Data.Repeats) != len(paths) || c.Data.NotShown != 0 {
			t.Fatalf("scar check %s: %d findings, %d not shown; want %d and none", form, len(c.Data.Repeats), c.Data.NotShown, len(paths))
		}
		for i, r := range c.Data.Repeats {
			if r.File != paths[i] || r.Line != 1 || r.Lesson != "L-001" {
				t.Fatalf("scar check %s: finding %d is %+v, want %s:1", form, i, r, paths[i])
			}
		}
	}
	opens := countOpens(t)
	check("--all", readsCheck(t, tr, 1, "--all"))
	n := 0
	for _, p := range paths {
		n += opens[p]
	}
	if n != 1 {
		t.Errorf("scar check --all opened %d of its paths, want 1", n)
	}
	reads := countBatchReads(t)
	check("--staged", readsCheck(t, tr, 1, "--staged"))
	n = 0
	for _, k := range reads {
		n += k
	}
	if n > 2 || reads[tr.git("rev-parse", ":big.js")] != 1 {
		t.Errorf("scar check --staged made %d batch reads, want at most 2 (the link text and big.js once): %v", n, reads)
	}
}

// 5 grep lessons and 10 files: scar check opens each file once; markFailing and a replay ask the
// batch reader for each blob once.
func TestCheckReadsLessonsShareReads(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	var checks []Check
	for n := 1; n <= 5; n++ {
		pat := fmt.Sprintf("mark%d", n)
		readsLesson(tr, n, pat)
		checks = append(checks, Check{Grep: pat})
	}
	var files []string
	for i := range 10 {
		f := fmt.Sprintf("src/f%d.js", i)
		tr.write(f, fmt.Sprintf("// file %d\nmark%d()\n", i, i%5+1))
		files = append(files, f)
	}
	tr.git("add", "-A")
	tr.git("commit", "-qm", "files")
	opens := countOpens(t)
	if c := readsCheck(t, tr, 1, "--all"); len(c.Data.Repeats) != 10 {
		t.Fatalf("scar check --all: %d findings, want 10", len(c.Data.Repeats))
	}
	for _, f := range files {
		if opens[f] != 1 {
			t.Errorf("scar check --all opened %s %d times, want once", f, opens[f])
		}
	}
	r := tr.repo()
	blobs := map[string]string{}
	for _, f := range files {
		blobs[f] = tr.git("rev-parse", "HEAD:"+f)
	}
	once := func(what string, reads map[string]int) {
		t.Helper()
		for f, obj := range blobs {
			if reads[obj] != 1 {
				t.Errorf("%s asked the batch reader for %s %d times, want once", what, f, reads[obj])
			}
		}
		for obj, n := range reads {
			if n > 1 {
				t.Errorf("%s asked the batch reader for %s %d times", what, obj, n)
			}
		}
	}
	ls, err := r.loadLessons()
	if err != nil {
		t.Fatal(err)
	}
	reads := countBatchReads(t)
	if err := markFailing(r, ls); err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.State != "failing" {
			t.Errorf("markFailing left %s %s, want failing", l.ID, l.State)
		}
	}
	once("markFailing", reads)
	clear(reads)
	got, err := evalAt(r, &Lesson{ID: "L-009", Rule: "All marks."}, checks, "HEAD")
	fs := got.findings
	if err != nil || len(fs) != 10 {
		t.Fatalf("the replay: %d findings, %v; want 10", len(fs), err)
	}
	once("the replay", reads)
}

// Three staged blobs over the per-file cap (here 64 KB) are skipped and counted without asking
// the batch reader for them: one batch reader starts for the run, for the one small file.
func TestCheckReadsBigBlobsSkippedUnasked(t *testing.T) {
	tr := readsRepo(t, `moment\(`)
	for _, f := range []string{"a.js", "b.js", "c.js"} {
		tr.write(f, "moment()\n"+strings.Repeat("x", 100<<10)+"\n")
	}
	tr.write("small.js", "moment()\n")
	tr.git("add", "-A")
	limitSeam(t, &gitOutCap, 64<<10)
	batches, sizes := countBatchStarts(t, "--batch"), 0
	inner := gitStarted
	gitStarted = func(c *exec.Cmd) {
		inner(c)
		if slices.Equal(c.Args[1:], []string{"cat-file", "--batch-check"}) {
			sizes++
		}
	}
	reads := countBatchReads(t)
	c := readsCheck(t, tr, 1, "--staged")
	want := []skippedFile{{"a.js", "is over 64 KB"}, {"b.js", "is over 64 KB"}, {"c.js", "is over 64 KB"}}
	if !slices.Equal(c.Data.SkippedFiles, want) {
		t.Errorf("skipped_files %+v, want %+v", c.Data.SkippedFiles, want)
	}
	if len(c.Data.Repeats) != 1 || c.Data.Repeats[0].File != "small.js" {
		t.Errorf("findings %+v, want small.js only", c.Data.Repeats)
	}
	if *batches != 1 || sizes != 1 || len(reads) != 1 {
		t.Errorf("%d batch readers and %d size readers started, %d objects read; want one each", *batches, sizes, len(reads))
	}
}

// The read cap set to 1 MB: staged blobs of 1 MB and one byte in all stop with the cap's SC002
// before any batch read; the work tree stops before the read that would pass it, having read at
// most 1 MB; exactly 1 MB passes; 200 paths to one 600 KB content pass, since the cap counts each
// content once.
func TestCheckReadsReadCap(t *testing.T) {
	limitSeam(t, &checkReadCap, 1<<20)
	tr := readsRepo(t, `moment\(`)
	line := "moment()\n"
	tr.write("a.js", line+strings.Repeat("x", 600<<10-len(line)-1)+"\n")
	tr.write("b.js", line+strings.Repeat("x", 424<<10-len(line)-1)+"\n")
	tr.git("add", "-A")
	forms := [][]string{{"--staged"}, tr.paths("a.js", "b.js")} // the index, and the work tree
	for _, form := range forms {
		if c := readsCheck(t, tr, 1, form...); len(c.Data.Repeats) != 2 {
			t.Errorf("scar check %v at exactly 1 MB: %d findings, want 2", form, len(c.Data.Repeats))
		}
	}

	tr.write("b.js", line+strings.Repeat("x", 424<<10-len(line))+"\n") // one byte more
	tr.git("add", "-A")
	reads := countBatchReads(t)
	for _, form := range forms {
		c := readsCheck(t, tr, 3, form...)
		if c.Error == nil || c.Error.Code != "SC002" || c.Error.Message != "Scarcheck stopped this check: it would read more than 1 MB" || len(c.Data.Repeats) > 0 {
			t.Errorf("scar check %v past the cap: %+v, want the cap's SC002 and no findings", form, c)
		}
		if form[0] == "--staged" && len(reads) > 0 {
			t.Errorf("scar check --staged past the cap asked the batch reader for %v", reads)
		}
	}
	_, se := tr.hs(3, append([]string{"check"}, tr.paths("a.js", "b.js")...)...)
	if !strings.Contains(se, "Scarcheck reads at most 1 MB of files in one check, so a repo cannot make it read without end.") ||
		!strings.Contains(se, "Check fewer files: name them (scar check <paths>) or use --base <ref>") {
		t.Errorf("the cap's Why and Fix:\n%s", se)
	}
	// In the work tree a.js is read, b.js is opened, and its size at the open stops the run before its read.
	cr := &checkRun{tree: workTree{root: tr.root}, files: []string{"a.js", "b.js"}}
	l := &Lesson{ID: "L-001", Rule: "Rule 1 stays."}
	p := cr.add(l, Check{Grep: `moment\(`})
	if herr := cr.pass(); herr == nil || herr.Code != "SC002" {
		t.Fatalf("the work tree's pass past the cap: %v", herr)
	}
	if cr.read > 1<<20 || len(p.findings) != 1 || p.findings[0].File != "a.js" {
		t.Errorf("the work tree's pass read %d bytes and found %+v; want a.js only, at most 1 MB", cr.read, p.findings)
	}

	// 200 paths to one content: 199 hard links to a 600 KB file, staged and in the work tree.
	os.Remove(filepath.Join(tr.root, "b.js"))
	for i := range 199 {
		if err := os.Link(filepath.Join(tr.root, "a.js"), filepath.Join(tr.root, fmt.Sprintf("h%03d.js", i))); err != nil {
			t.Fatal(err)
		}
	}
	tr.git("add", "-A")
	for _, form := range []string{"--staged", "--all"} {
		if c := readsCheck(t, tr, 1, form); len(c.Data.Repeats) != 200 {
			t.Errorf("scar check %s with 200 paths to one 600 KB content: %d findings, want 200", form, len(c.Data.Repeats))
		}
	}
}

// The caps set to 10 findings and 1 KB of lines: 11 findings keep 10 and say 1 more is not shown,
// in text and in JSON, exit 1; 3 findings on 600-byte lines keep 1.
func TestCheckReadsFindingsCap(t *testing.T) {
	limitSeam(t, &checkKeepCap, 10)
	limitSeam(t, &checkTextCap, 1<<10)
	tr := readsRepo(t, `moment\(`)
	tr.write("a.js", strings.Repeat("moment()\n", 11))
	c := readsCheck(t, tr, 1, tr.paths("a.js")...)
	if len(c.Data.Repeats) != 10 || c.Data.NotShown != 1 {
		t.Errorf("11 findings: %d kept, %d not shown; want 10 and 1", len(c.Data.Repeats), c.Data.NotShown)
	}
	out, _ := tr.hs(1, "check", tr.paths("a.js")[0])
	if !strings.Contains(out, "\n1 more repeats not shown: Scarcheck keeps at most 10 repeats and 1 KB of their lines per check\n") ||
		!strings.Contains(out, "11 repeats in 1 file") || strings.Count(out, "a.js:") != 10 {
		t.Errorf("text output of 11 findings:\n%s", out)
	}
	if c := readsCheck(t, tr, 0, tr.paths("README.md")...); c.Data.NotShown != 0 || len(c.Data.Repeats) != 0 {
		t.Errorf("no findings: %+v, want repeats_not_shown 0", c.Data)
	}
	long := "moment() " + strings.Repeat("x", 590) + "\n"
	for _, f := range []string{"b.js", "c.js", "d.js"} {
		tr.write(f, long)
	}
	if c := readsCheck(t, tr, 1, tr.paths("b.js", "c.js", "d.js")...); len(c.Data.Repeats) != 1 || c.Data.NotShown != 2 {
		t.Errorf("3 findings on 600-byte lines: %d kept, %d not shown; want 1 and 2", len(c.Data.Repeats), c.Data.NotShown)
	}
}

// A kept finding holds copies of its match and lines, not parts of the file's text.
func TestCheckReadsFindingsCopyTheirLines(t *testing.T) {
	src := srcLines([]byte("a\nconst d = moment()\nb\n"))
	cr := &checkRun{}
	p := cr.add(&Lesson{ID: "L-001"}, Check{Grep: `moment\(`})
	cr.grepKey(p, "a.js", src, map[int]string{})
	if len(p.findings) != 1 || len(p.findings[0].frame) != 3 {
		t.Fatalf("findings %+v", p.findings)
	}
	fd := p.findings[0]
	in := func(s, of string) bool {
		a, b := uintptr(unsafe.Pointer(unsafe.StringData(s))), uintptr(unsafe.Pointer(unsafe.StringData(of)))
		return a >= b && a < b+uintptr(len(of))
	}
	for k := range fd.frame {
		if fd.frame[k] != src[k] || in(fd.frame[k], src[k]) {
			t.Errorf("frame line %d %q shares the file's text", k, fd.frame[k])
		}
	}
	if fd.Match != "moment(" || in(fd.Match, src[1]) || !in(fd.Match, fd.frame[1]) {
		t.Errorf("the match %q is not a part of its copied line", fd.Match)
	}
}

// allowedAt lists where the allowed lines of c are, as file:line.
func (c readsJSON) allowedAt() []string {
	var out []string
	for _, a := range c.Data.Allowed {
		out = append(out, fmt.Sprintf("%s:%d", a.File, a.Line))
	}
	return out
}

// The caps set to 10: 12 allowed lines keep the first 10 and count 2, and a link to their file
// counts its 12, as do a file of 2 allowed lines read past the cap and a link to it, in JSON only;
// the findings after them are kept, since allowed lines have a count of their own, and the exit
// code is 1 as for any finding.
func TestCheckReadsAllowedCap(t *testing.T) {
	limitSeam(t, &checkKeepCap, 10)
	tr := readsRepo(t, `moment\(`)
	var want []string
	for i := 1; i <= 10; i++ {
		want = append(want, fmt.Sprintf("a.js:%d", i))
	}
	tr.write("a.js", strings.Repeat("moment() // scar:allow L-001 legacy dates\n", 12)+"\nmoment()\n")
	symlink(t, "a.js", filepath.Join(tr.root, "b.js"))
	tr.write("c.js", strings.Repeat("moment() // scar:allow L-001 legacy dates\n", 2))
	symlink(t, "c.js", filepath.Join(tr.root, "d.js"))
	c := readsCheck(t, tr, 1, tr.paths("a.js", "b.js", "c.js", "d.js")...)
	if !slices.Equal(c.allowedAt(), want) || c.Data.AllowedNotShown != 18 {
		t.Errorf("12 and 2 allowed lines and a link to each: kept %v, %d not shown; want %v and 18", c.allowedAt(), c.Data.AllowedNotShown, want)
	}
	if len(c.Data.Repeats) != 2 || c.Data.Repeats[0].Line != 14 || c.Data.Repeats[1].File != "b.js" || c.Data.NotShown != 0 {
		t.Errorf("the findings after them: %+v, %d not shown; want a.js:14 and b.js:14 kept", c.Data.Repeats, c.Data.NotShown)
	}
	out, _ := tr.hs(1, "check", tr.paths("a.js")[0])
	if strings.Contains(out, "not shown") {
		t.Errorf("text output names the allowed lines not kept:\n%s", out)
	}
	if c := readsCheck(t, tr, 0, tr.paths("README.md")...); c.Data.AllowedNotShown != 0 || c.Data.SkippedNotShown != 0 {
		t.Errorf("nothing allowed or skipped: %+v, want allowed_not_shown and skipped_not_shown 0", c.Data)
	}
}

// The text cap set to 100 bytes: allowed lines keep 90 bytes of 30-byte reasons, and none after
// the first that does not fit, a shorter one too; a finding whose lines need 29 bytes is kept,
// since the reasons have a budget of their own.
func TestCheckReadsAllowedReasonsCap(t *testing.T) {
	limitSeam(t, &checkTextCap, 100)
	tr := readsRepo(t, `moment\(`)
	reason := strings.Repeat("r", 30)
	tr.write("a.js", strings.Repeat("moment() // scar:allow L-001 "+reason+"\n", 4)+"moment() // scar:allow L-001 ok\n\nmoment() "+strings.Repeat("x", 20)+"\n")
	c := readsCheck(t, tr, 1, tr.paths("a.js")...)
	if want := []string{"a.js:1", "a.js:2", "a.js:3"}; !slices.Equal(c.allowedAt(), want) || c.Data.AllowedNotShown != 2 {
		t.Errorf("5 allowed lines: kept %v, %d not shown; want %v and 2", c.allowedAt(), c.Data.AllowedNotShown, want)
	}
	for _, a := range c.Data.Allowed {
		if a.Reason != reason {
			t.Errorf("allowed %+v, want the reason %q", a, reason)
		}
	}
	if len(c.Data.Repeats) != 1 || c.Data.Repeats[0].Line != 7 || c.Data.NotShown != 0 {
		t.Errorf("the finding: %+v, %d not shown; want a.js:7 kept", c.Data.Repeats, c.Data.NotShown)
	}
}

// 2000 tracked links to one file with 3 allowed lines, the cap set to 1000: --all and --staged
// keep the first 1000 of the 6003 in file order and count the rest.
func TestCheckReadsAllowedLinks(t *testing.T) {
	limitSeam(t, &checkKeepCap, 1000)
	tr := readsRepo(t, `moment\(`)
	tr.write("big.js", strings.Repeat("moment() // scar:allow L-001 legacy dates\n", 3))
	paths := []string{"big.js"}
	for i := range 2000 {
		p := fmt.Sprintf("l%04d.js", i)
		symlink(t, "big.js", filepath.Join(tr.root, p))
		paths = append(paths, p)
	}
	tr.git("add", "-A")
	var want []string
	for i := range 1000 {
		want = append(want, fmt.Sprintf("%s:%d", paths[i/3], i%3+1))
	}
	for _, form := range []string{"--all", "--staged"} {
		c := readsCheck(t, tr, 0, form)
		if got := c.allowedAt(); !slices.Equal(got, want) || c.Data.AllowedNotShown != 3*len(paths)-1000 {
			t.Errorf("scar check %s: %d allowed lines kept, %d not shown; want the first 1000 in file order and %d", form, len(got), c.Data.AllowedNotShown, 3*len(paths)-1000)
		}
	}
}

// The cap set to 5: 3 grep lessons and 3 links out of the repo make 9 skipped entries; the run
// keeps 5 in today's order (lesson, then file) and counts 4, while skipped_files still counts each
// file once. Naming the paths is SC016, as --ci is. The parts' skips name each file once, in the
// first part that skipped it.
func TestCheckReadsSkippedCap(t *testing.T) {
	limitSeam(t, &checkKeepCap, 5)
	tr := readsRepo(t, `moment\(`)
	readsLesson(tr, 2, `left-pad`)
	readsLesson(tr, 3, `lodash`)
	files := []string{"x0.js", "x1.js", "x2.js"}
	for _, f := range files {
		symlink(t, "/etc/hosts", filepath.Join(tr.root, f))
	}
	c := readsCheck(t, tr, 1, tr.paths(files...)...)
	if c.Error == nil || c.Error.Code != "SC016" {
		t.Fatalf("a named unread file: error %+v, want SC016", c.Error)
	}
	var got []string
	for _, s := range c.Data.Skipped {
		got = append(got, s.Lesson+" "+strings.Fields(s.Reason)[0])
	}
	want := []string{"L-001 x0.js", "L-001 x1.js", "L-002 x0.js", "L-002 x1.js", "L-003 x0.js"}
	if !slices.Equal(got, want) || c.Data.SkippedNotShown != 4 {
		t.Errorf("9 skipped entries: kept %v, %d not shown; want %v and 4", got, c.Data.SkippedNotShown, want)
	}
	wantFiles := []skippedFile{{"x0.js", reasonAbsLink}, {"x1.js", reasonAbsLink}, {"x2.js", reasonAbsLink}}
	if !slices.Equal(c.Data.SkippedFiles, wantFiles) {
		t.Errorf("skipped_files %+v, want %+v", c.Data.SkippedFiles, wantFiles)
	}
	if _, se := tr.hs(1, append([]string{"check", "--ci"}, tr.paths(files...)...)...); !strings.Contains(se, "3 files could not be checked") {
		t.Errorf("scar check --ci: want SC016 for the 3 files:\n%s", se)
	}

	cr := &checkRun{tree: workTree{root: tr.root}, files: files}
	var parts []*part
	for _, g := range []string{`moment\(`, `left-pad`, `lodash`} {
		parts = append(parts, cr.add(&Lesson{ID: "L-001"}, Check{Grep: g}))
	}
	if herr := cr.finish(); herr != nil {
		t.Fatal(herr)
	}
	if len(parts[0].skips) != 3 || len(parts[1].skips)+len(parts[2].skips) != 0 || !slices.Equal(cr.skips, wantFiles) {
		t.Errorf("the parts' skips %v %v %v and the run's %v; want the 3 files in the first part", parts[0].skips, parts[1].skips, parts[2].skips, cr.skips)
	}
}

// SCAR_ALLOW entries, the command checks pre-commit skips, a grep check run alone (evalCheck) and
// the post-tool-use hook's grep go through the run's caps, first come first kept.
func TestCheckReadsCapsOtherRoutes(t *testing.T) {
	limitSeam(t, &checkKeepCap, 1)
	cr := &checkRun{allowEnv: map[string]bool{"L-001": true, "L-002": true}}
	for _, id := range []string{"L-001", "L-002", "L-003", "L-004"} {
		cr.run(&Lesson{ID: id, Checks: []Check{{Command: "true"}}})
	}
	if herr := cr.finish(); herr != nil {
		t.Fatal(herr)
	}
	if len(cr.allowed) != 1 || cr.allowed[0].Lesson != "L-001" || cr.allowedCap.notShown != 1 {
		t.Errorf("SCAR_ALLOW for 2 lessons: kept %+v, %d not shown; want L-001 and 1", cr.allowed, cr.allowedCap.notShown)
	}
	if len(cr.skipped) != 1 || cr.skipped[0].Lesson != "L-003" || cr.skippedCap.notShown != 1 {
		t.Errorf("2 command checks pre-commit skips: kept %+v, %d not shown; want L-003 and 1", cr.skipped, cr.skippedCap.notShown)
	}

	allows := strings.Repeat("moment() // scar:allow L-005 ok\n", 3)
	dir := fakeRepo(t)
	putFile(t, filepath.Join(dir, "a.js"), allows)
	cr.tree, cr.files = workTree{root: dir}, []string{"a.js"}
	l := &Lesson{ID: "L-005"}
	if _, err := evalCheck(Check{Grep: `moment\(`}, l, cr); err != nil || len(cr.allowed) != 1 || cr.allowedCap.notShown != 4 {
		t.Errorf("a grep check run alone past the cap: kept %+v, %d not shown, %v; want no more and 4", cr.allowed, cr.allowedCap.notShown, err)
	}
	hook := &checkRun{}
	grepFile(regexp.MustCompile(`moment\(`), l, Finding{}, "a.js", []byte(allows), hook)
	if len(hook.allowed) != 1 || hook.allowedCap.notShown != 2 {
		t.Errorf("the hook's grep of 3 allowed lines: kept %+v, %d not shown; want 1 and 2", hook.allowed, hook.allowedCap.notShown)
	}
}
