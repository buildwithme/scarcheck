package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Check 7 of docs/specs/hands-off-p1e-budgets.md, its reader and writer parts: hs reads at most
// 1000 lesson files and 8 MB of lessons, and every writer checks for room before it writes.

const (
	tooManyLessons = ".hindsight/lessons cannot be read: it holds more than 1000 lessons"
	tooBigLessons  = ".hindsight/lessons cannot be read: it holds more than 8 MB of lessons"
	noRoomCount    = "No room for another lesson: .hindsight/lessons holds 1000 lessons"
	noRoomBytes    = "No room for this lesson: .hindsight/lessons would pass 8 MB"
)

// capLesson is a verified lesson file of id L-<n> with a grep check that matches nothing, padded
// to size bytes when size is past its header.
func capLesson(n, size int) string {
	s := fmt.Sprintf("---\nid: L-%03d\nrule: Rule number %d stays short\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'nowhere-%d'\n---\n", n, n, n)
	if pad := size - len(s) - 1; pad > 0 {
		s += strings.Repeat("x", pad) + "\n"
	}
	return s
}

// fillLessons writes the lesson files L-<from> to L-<to> in root's .hindsight/lessons, each of size bytes.
func fillLessons(t *testing.T, root string, from, to, size int) {
	t.Helper()
	dir := filepath.Join(root, ".hindsight", "lessons")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n := from; n <= to; n++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("L-%03d.md", n)), []byte(capLesson(n, size)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// lessonNames is the L-*.md names in root's .hindsight/lessons.
func lessonNames(t *testing.T, root string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(root, ".hindsight", "lessons", "L-*.md"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// countLessonReads counts the lesson files loadLessons reads until the test ends.
func countLessonReads(t *testing.T) *int {
	n := new(int)
	lessonReadSeam = func(string) { *n++ }
	t.Cleanup(func() { lessonReadSeam = nil })
	return n
}

// capHook runs a pre-tool-use in tr: its exit code, within 3 s.
func capHook(t *testing.T, tr *testRepo) int {
	t.Helper()
	var out, errb bytes.Buffer
	start := time.Now()
	code := runHook("claude-code", "pre-tool-use", strings.NewReader(hookIn(tr, "Bash", `{"command":"ls"}`)), &out, &errb, true)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("pre-tool-use took %v, want under 3 s", d)
	}
	return code
}

// failClosed sets guards.fail = "closed" in tr's config.
func failClosed(tr *testRepo) {
	tr.write(".hindsight/config.toml", strings.Replace(tr.read(".hindsight/config.toml"), `fail = "open"`, `fail = "closed"`, 1))
}

// Past either cap, hs check exits 1 with the reader's HS020 and reads no lesson file; a
// pre-tool-use checks nothing and exits 0, or 2 with guards.fail = "closed". Positive control:
// 1000 lessons, and 35 of 230 KB (8050 KB), load and check.
func TestLessonCapReader(t *testing.T) {
	cases := []struct {
		name      string
		n, size   int
		want      string
		fit, over func(t *testing.T, tr *testRepo)
	}{
		{"1001 lessons", 1001, 0, tooManyLessons,
			func(t *testing.T, tr *testRepo) { fillLessons(t, tr.root, 1, 1000, 0) },
			func(t *testing.T, tr *testRepo) { fillLessons(t, tr.root, 1001, 1001, 0) }},
		{"9 MB in 40 files of 230 KB", 40, 230 << 10, tooBigLessons,
			func(t *testing.T, tr *testRepo) { fillLessons(t, tr.root, 1, 35, 230<<10) },
			func(t *testing.T, tr *testRepo) { fillLessons(t, tr.root, 36, 40, 230<<10) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := newTestRepo(t)
			tr.init("claude-code")
			c.fit(t, tr)
			reads := countLessonReads(t)
			tr.hs(0, "check")
			if *reads != len(lessonNames(t, tr.root)) {
				t.Fatalf("positive control: %d reads for %d lessons", *reads, len(lessonNames(t, tr.root)))
			}
			c.over(t, tr)
			if got := len(lessonNames(t, tr.root)); got != c.n {
				t.Fatalf("%d lesson files, want %d", got, c.n)
			}
			*reads = 0
			_, se := tr.hs(1, "check")
			if !strings.Contains(se, c.want) || !strings.Contains(se, "HS020 · exit 1") || !strings.Contains(se, "archived lessons count too") {
				t.Errorf("hs check:\n%s", se)
			}
			if *reads != 0 {
				t.Errorf("hs check read %d lesson files past the cap, want none", *reads)
			}
			if code := capHook(t, tr); code != 0 || *reads != 0 {
				t.Errorf("pre-tool-use: exit %d, %d reads; want 0 and none", code, *reads)
			}
			failClosed(tr)
			if code := capHook(t, tr); code != 2 || *reads != 0 {
				t.Errorf("pre-tool-use with guards.fail closed: exit %d, %d reads; want 2 and none", code, *reads)
			}
		})
	}
}

// A file that grows after the listing: 35 lessons of 230 KB pass the listing (8050 KB), then each
// is 250 KB when read. The reads stop once they pass 8 MB, with the reader's error.
func TestLessonCapReaderGrowth(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	fillLessons(t, tr.root, 1, 35, 230<<10)
	if ls, err := tr.repo().loadLessons(); err != nil || len(ls) != 35 {
		t.Fatalf("positive control: %d lessons, %v", len(ls), err)
	}
	reads, grown := countLessonReads(t), false
	lessonReadSeam = func(string) {
		if *reads++; !grown {
			fillLessons(t, tr.root, 1, 35, 250<<10)
			grown = true
		}
	}
	if _, err := tr.repo().loadLessons(); err == nil || lessonErr(err).Code != "HS020" || err.Error() != tooBigLessons {
		t.Fatalf("loadLessons after the growth: %v", err)
	}
	if *reads != 33 { // 33 x 250 KB is the first sum over 8192 KB
		t.Errorf("%d lesson files read, want 33", *reads)
	}
}

// At 1000 lessons hs learn stops with the writer's HS020 before its prompt (without --yes it
// would ask, which --no-input refuses with HS070) and writes no file. Saving a changed lesson that
// has its file still works. Positive control: at 999, hs learn writes L-1000.
func TestLessonCapLearn(t *testing.T) {
	tr := commitFix(t, "Use dayjs")
	learn := []string{"learn", "--from-commit", "HEAD", "--rule", "Use dayjs, not moment.", "--check", "grep:moment", "--draft"}
	fillLessons(t, tr.root, 1, 999, 0)
	tr.hs(0, append(learn, "--yes")...)
	if !strings.Contains(tr.read(".hindsight/lessons/L-1000.md"), "Use dayjs, not moment.") {
		t.Fatal("positive control: at 999 lessons hs learn did not write L-1000")
	}
	for _, args := range [][]string{append(learn, "--yes"), learn} {
		_, se := tr.hs(1, args...)
		if !strings.Contains(se, noRoomCount) || !strings.Contains(se, "HS020 · exit 1") || !strings.Contains(se, "archived lessons count too") {
			t.Errorf("hs %v at 1000 lessons:\n%s", args, se)
		}
		if got := len(lessonNames(t, tr.root)); got != 1000 {
			t.Errorf("hs %v at 1000 lessons: %d lesson files, want 1000", args, got)
		}
	}
	tr.hs(0, "lessons", "archive", "L-001", "--reason", "Replaced by L-1000")
	if !strings.Contains(tr.read(".hindsight/lessons/L-001.md"), "Replaced by L-1000") {
		t.Error("at 1000 lessons, archiving L-001 did not save it")
	}
}

// A save that replaces a lesson file checks only the 8 MB: archiving L-001 is refused when the
// lessons would then hold 8 MB and one byte. Positive control: exactly 8 MB is saved.
func TestLessonCapReplaceBytes(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	fillLessons(t, tr.root, 1, 1, 0)
	l, err := parseLesson("L-001.md", []byte(capLesson(1, 0)))
	if err != nil {
		t.Fatal(err)
	}
	l.Status, l.ArchivedReason = "archived", "Replaced"
	fillLessons(t, tr.root, 2, 33, 255<<10)
	rest := maxLessonBytes + 1 - len(l.Marshal()) - 32*(255<<10) // L-034, so the archived L-001 is one byte too many
	fillLessons(t, tr.root, 34, 34, rest)
	before := tr.read(".hindsight/lessons/L-001.md")
	_, se := tr.hs(1, "lessons", "archive", "L-001", "--reason", "Replaced")
	if !strings.Contains(se, noRoomBytes) || !strings.Contains(se, "HS020 · exit 1") || !strings.Contains(se, "archived lessons count too") {
		t.Errorf("an archive past 8 MB:\n%s", se)
	}
	if tr.read(".hindsight/lessons/L-001.md") != before {
		t.Error("an archive past 8 MB changed L-001.md")
	}
	fillLessons(t, tr.root, 34, 34, rest-1)
	tr.hs(0, "lessons", "archive", "L-001", "--reason", "Replaced")
	if got := tr.read(".hindsight/lessons/L-001.md"); got != string(l.Marshal()) {
		t.Errorf("positive control: at exactly 8 MB the archive saved L-001.md as\n%s", got)
	}
}

// The draft import of hs init takes all found rules or none: with room for one of its two rules
// it writes no draft. Positive control: with room for both it writes both.
func TestLessonCapImport(t *testing.T) {
	for _, c := range []struct {
		have, code, want int
	}{{999, 1, 999}, {998, 0, 1000}} {
		tr := newTestRepo(t)
		tr.write("CLAUDE.md", "# Rules\n\n- Always run the tests before you commit\n- Never push to main without a review\n")
		fillLessons(t, tr.root, 1, c.have, 0)
		_, se := tr.hs(c.code, "init", "--yes", "--no-hooks", "--targets", "claude-code")
		if c.code == 1 && (!strings.Contains(se, noRoomCount) || !strings.Contains(se, "HS020 · exit 1")) {
			t.Errorf("an import with room for 1 of 2 rules:\n%s", se)
		}
		if got := len(lessonNames(t, tr.root)); got != c.want {
			t.Errorf("import over %d lessons: %d lesson files, want %d", c.have, got, c.want)
		}
	}
}

// A pull checks for room for every lesson it would add before it writes any: two new lessons on
// two pages, at 999 lessons, write neither. Positive control: at 998 both are written.
func TestLessonCapSyncPull(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fillLessons(t, tr.root, 3, 999, 0)
	pullPages(fc, 1, 0)
	pulled := func() (n int) {
		for _, id := range []string{"L-2000", "L-2001"} {
			if fileExists(filepath.Join(tr.root, ".hindsight", "lessons", id+".md")) {
				n++
			}
		}
		return n
	}
	_, se := tr.hs(1, "sync", "pull")
	if !strings.Contains(se, noRoomCount) || !strings.Contains(se, "HS020 · exit 1") {
		t.Errorf("a pull past 1000 lessons:\n%s", se)
	}
	if n := pulled(); n != 0 || len(lessonNames(t, tr.root)) != 999 {
		t.Errorf("a pull past 1000 lessons wrote %d of its lessons; %d lesson files", n, len(lessonNames(t, tr.root)))
	}
	os.Remove(filepath.Join(tr.root, ".hindsight", "lessons", "L-999.md"))
	tr.hs(0, "sync", "pull")
	if n := pulled(); n != 2 || len(lessonNames(t, tr.root)) != 1000 {
		t.Errorf("positive control: a pull at 998 lessons wrote %d of 2; %d lesson files", n, len(lessonNames(t, tr.root)))
	}
}

// pullPages answers a pull with the pages since 0 to last, each with the new lesson L-<2000+since>
// and, when pad is over 0, a personal lesson no repo keeps (its body of pad bytes is over 4000
// characters). It returns the count of pages fetched.
func pullPages(fc *fakeCloud, last, pad int) *int {
	n, body := new(int), strings.Repeat("x", pad)
	fc.page = func(w http.ResponseWriter, since int) bool {
		*n++
		id := fmt.Sprintf("L-%d", 2000+since)
		lessons := []any{map[string]any{"id": id, "rule": "Pulled rule " + id, "scope": "org",
			"status": "verified", "checks": []any{}, "rev": 1, "updated_by": "sam@example.com"}}
		if pad > 0 {
			lessons = append(lessons, map[string]any{"id": fmt.Sprintf("L-%d", 3000+since), "rule": "A body too long to keep", "scope": "personal",
				"status": "verified", "checks": []any{}, "body": body, "rev": 1, "updated_by": "sam@example.com"})
		}
		json.NewEncoder(w).Encode(map[string]any{"lessons": lessons, "deleted": []any{}, "cursor": since + 1, "more": since < last})
		return true
	}
	return n
}

// pulledFiles is how many of the lessons L-2000 to L-2019 a pull wrote in root's .hindsight/lessons.
func pulledFiles(root string) (n int) {
	for i := 2000; i < 2020; i++ {
		if fileExists(filepath.Join(root, ".hindsight", "lessons", fmt.Sprintf("L-%d.md", i))) {
			n++
		}
	}
	return n
}

// A pull checks for room as each page arrives: at 999 lessons, five pages of one new lesson each
// stop at page 2 with the writer's HS020, fetch no page after it and write no lesson file.
// Positive control: at 995 the pull fetches all five and writes every lesson.
func TestLessonCapSyncPullStopsAtTheRoom(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fillLessons(t, tr.root, 3, 999, 0)
	pages := pullPages(fc, 4, 0)
	_, se := tr.hs(1, "sync", "pull")
	if !strings.Contains(se, noRoomCount) || !strings.Contains(se, "HS020 · exit 1") {
		t.Errorf("a pull past 1000 lessons:\n%s", se)
	}
	if *pages != 2 {
		t.Errorf("a pull with no room on page 2 fetched %d pages, want 2", *pages)
	}
	if n := pulledFiles(tr.root); n != 0 || len(lessonNames(t, tr.root)) != 999 {
		t.Errorf("a pull past 1000 lessons wrote %d of its lessons; %d lesson files", n, len(lessonNames(t, tr.root)))
	}
	for n := 996; n <= 999; n++ {
		os.Remove(filepath.Join(tr.root, ".hindsight", "lessons", fmt.Sprintf("L-%d.md", n)))
	}
	*pages = 0
	tr.hs(0, "sync", "pull")
	if n := pulledFiles(tr.root); *pages != 5 || n != 5 || len(lessonNames(t, tr.root)) != 1000 {
		t.Errorf("positive control: a pull at 995 lessons fetched %d of 5 pages and wrote %d of 5; %d lesson files", *pages, n, len(lessonNames(t, tr.root)))
	}
}

// A pull holds at most 64 MB of lessons of any kind: pages of 6 MB, each a personal lesson no repo
// keeps and one new lesson, stop with HS005 at page 11, the first past 64 MB, fetch no page after
// it and write no lesson file. Positive control: ten such pages (60 MB) write every new lesson.
func TestLessonCapSyncPullHold(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	pages := pullPages(fc, 19, 6<<20)
	_, se := tr.hs(5, "sync", "pull")
	if !strings.Contains(se, "The server sent more than 64 MB of lessons in one pull") || !strings.Contains(se, "HS005 · exit 5") ||
		!strings.Contains(se, "stops a server that sends more than any repo can keep") {
		t.Errorf("a pull past 64 MB:\n%s", se)
	}
	if *pages != 11 {
		t.Errorf("a pull past 64 MB at page 11 fetched %d pages, want 11", *pages)
	}
	if n := pulledFiles(tr.root); n != 0 || len(lessonNames(t, tr.root)) != 2 {
		t.Errorf("a pull past 64 MB wrote %d of its lessons; %d lesson files", n, len(lessonNames(t, tr.root)))
	}
	pages = pullPages(fc, 9, 6<<20)
	tr.hs(0, "sync", "pull")
	if n := pulledFiles(tr.root); *pages != 10 || n != 10 {
		t.Errorf("positive control: a pull of 60 MB fetched %d of 10 pages and wrote %d of 10 lessons", *pages, n)
	}
}
