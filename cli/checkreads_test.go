package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// Check 8 of docs/specs/hands-off-p1e-budgets.md: a check reads each content once for all its grep
// checks, sizes first in a tree, at most checkReadCap of distinct content, and keeps at most
// checkKeepCap findings and checkTextCap of their lines.

// readsJSON is the part of hs check --json these tests read.
type readsJSON struct {
	Data struct {
		Repeats []struct {
			Lesson string `json:"lesson"`
			File   string `json:"file"`
			Line   int    `json:"line"`
		} `json:"repeats"`
		NotShown     int           `json:"repeats_not_shown"`
		SkippedFiles []skippedFile `json:"skipped_files"`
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
		t.Fatalf("hs check %v: exit %d, want %d\n%s%s", args, code, want, so, se)
	}
	var c readsJSON
	if err := json.Unmarshal([]byte(so), &c); err != nil {
		t.Fatalf("hs check %v --json: %v\n%s", args, err, so)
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

// paths names files of tr for hs check <paths>: by tr's real path, which the repo's top is.
func (tr *testRepo) paths(names ...string) []string {
	var out []string
	for _, n := range names {
		out = append(out, filepath.Join(realPath(tr.root), n))
	}
	return out
}

// countOpens counts the opens of repo files outside .hindsight, by path, until the test ends.
func countOpens(t *testing.T) map[string]int {
	opens := map[string]int{}
	limitSeam(t, &repoFileSeam, func(rel string) {
		if !strings.HasPrefix(rel, ".hindsight") {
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
			t.Fatalf("hs check %s: %d findings, %d not shown; want %d and none", form, len(c.Data.Repeats), c.Data.NotShown, len(paths))
		}
		for i, r := range c.Data.Repeats {
			if r.File != paths[i] || r.Line != 1 || r.Lesson != "L-001" {
				t.Fatalf("hs check %s: finding %d is %+v, want %s:1", form, i, r, paths[i])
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
		t.Errorf("hs check --all opened %d of its paths, want 1", n)
	}
	reads := countBatchReads(t)
	check("--staged", readsCheck(t, tr, 1, "--staged"))
	n = 0
	for _, k := range reads {
		n += k
	}
	if n > 2 || reads[tr.git("rev-parse", ":big.js")] != 1 {
		t.Errorf("hs check --staged made %d batch reads, want at most 2 (the link text and big.js once): %v", n, reads)
	}
}

// 5 grep lessons and 10 files: hs check opens each file once; markFailing and a replay ask the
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
		t.Fatalf("hs check --all: %d findings, want 10", len(c.Data.Repeats))
	}
	for _, f := range files {
		if opens[f] != 1 {
			t.Errorf("hs check --all opened %s %d times, want once", f, opens[f])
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
	fs, _, _, err := evalAt(r, &Lesson{ID: "L-009", Rule: "All marks."}, checks, "HEAD")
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

// The read cap set to 1 MB: staged blobs of 1 MB and one byte in all stop with the cap's HS002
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
			t.Errorf("hs check %v at exactly 1 MB: %d findings, want 2", form, len(c.Data.Repeats))
		}
	}

	tr.write("b.js", line+strings.Repeat("x", 424<<10-len(line))+"\n") // one byte more
	tr.git("add", "-A")
	reads := countBatchReads(t)
	for _, form := range forms {
		c := readsCheck(t, tr, 3, form...)
		if c.Error == nil || c.Error.Code != "HS002" || c.Error.Message != "Hindsight stopped this check: it would read more than 1 MB" || len(c.Data.Repeats) > 0 {
			t.Errorf("hs check %v past the cap: %+v, want the cap's HS002 and no findings", form, c)
		}
		if form[0] == "--staged" && len(reads) > 0 {
			t.Errorf("hs check --staged past the cap asked the batch reader for %v", reads)
		}
	}
	_, se := tr.hs(3, append([]string{"check"}, tr.paths("a.js", "b.js")...)...)
	if !strings.Contains(se, "Hindsight reads at most 1 MB of files in one check, so a repo cannot make it read without end.") ||
		!strings.Contains(se, "Check fewer files: name them (hs check <paths>) or use --base <ref>") {
		t.Errorf("the cap's Why and Fix:\n%s", se)
	}
	// In the work tree a.js is read, b.js is opened, and its size at the open stops the run before its read.
	cr := &checkRun{tree: workTree{root: tr.root}, files: []string{"a.js", "b.js"}}
	l := &Lesson{ID: "L-001", Rule: "Rule 1 stays."}
	p := cr.add(l, Check{Grep: `moment\(`})
	if herr := cr.pass(); herr == nil || herr.Code != "HS002" {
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
			t.Errorf("hs check %s with 200 paths to one 600 KB content: %d findings, want 200", form, len(c.Data.Repeats))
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
	if !strings.Contains(out, "\n1 more repeats not shown: Hindsight keeps at most 10 repeats and 1 KB of their lines per check\n") ||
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
