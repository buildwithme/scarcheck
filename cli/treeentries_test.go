package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Check 9 of docs/specs/hands-off-p1e-budgets.md: each listing a check or a replay reads is read as
// git writes it into compact entries, with at most listMaxEntries entries and listMaxPaths of paths;
// the fill's stream stops past fillMaxCount. On trees of a million entries scar stays under 200 MB,
// ls-tree and the batch readers too, and a git that reads a big index under the 1 GB guard.

// treePeak is the most memory scar, ls-tree or a batch reader may use on check 9's trees.
const treePeak = 200 << 20

// treeFixtures are check 9's big repos, each made once per test run by the first subtest that
// needs it, all under one folder TestTreeEntries removes at its end.
type treeFixtures struct {
	dir                          string
	fanout, distinct, big, filly *testRepo
	fanoutFix                    string // a commit whose parent is the fan-out commit
	once                         [3]sync.Once
}

// treeRepo is a repo at dir/name set up for Scarcheck with lesson L-001 grepping for grep. The
// .scarcheck folder stays untracked, so a tree holds only the entries a test gives it.
func (fx *treeFixtures) treeRepo(t *testing.T, name, grep string) *testRepo {
	tr := &testRepo{t: t, root: filepath.Join(fx.dir, name), home: os.Getenv("HOME")}
	if err := os.MkdirAll(tr.root, 0o755); err != nil {
		t.Fatal(err)
	}
	tr.git("init", "-q", "-b", "main")
	tr.git("config", "user.email", "alex@example.com")
	tr.git("config", "user.name", "Alex")
	tr.init("claude-code")
	readsLesson(tr, 1, grep)
	return tr
}

// treeGit runs git in tr's repo with stdin from feed, when it is not nil.
func treeGit(t *testing.T, tr *testRepo, feed func(w io.Writer), args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", tr.root}, args...)...)
	var werr error
	fed := make(chan struct{})
	if feed != nil {
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer close(fed)
			w := bufio.NewWriterSize(in, 1<<20)
			feed(w)
			if werr = w.Flush(); werr == nil {
				werr = in.Close()
			}
		}()
	} else {
		close(fed)
	}
	out, err := cmd.CombinedOutput()
	<-fed
	if err != nil || werr != nil {
		t.Fatalf("git %v: %v %v\n%s", args, err, werr, out)
	}
	return strings.TrimSpace(string(out))
}

// importFiles makes a commit on main of n files d<k>/f<n>, a thousand to a folder, with git
// fast-import: each its own blob when distinct, else all one blob. It returns the commit.
func importFiles(t *testing.T, tr *testRepo, n int, distinct bool) string {
	treeGit(t, tr, func(w io.Writer) {
		blob := func(mark int, s string) { fmt.Fprintf(w, "blob\nmark :%d\ndata %d\n%s\n", mark, len(s), s) }
		if distinct {
			for i := range n {
				blob(i+1, "x "+strconv.Itoa(i))
			}
		} else {
			blob(1, "x")
		}
		fmt.Fprintf(w, "commit refs/heads/main\ncommitter Alex <alex@example.com> 0 +0000\ndata 5\nfiles\n")
		for i := range n {
			mark := 1
			if distinct {
				mark = i + 1
			}
			fmt.Fprintf(w, "M 100644 :%d d%03d/f%07d\n", mark, i/1000, i)
		}
	}, "fast-import", "--quiet")
	return tr.git("rev-parse", "main")
}

// fanoutRepo's HEAD is a commit whose tree fans out to 2^20 + 1 paths of one blob in 21 tree
// objects, and its index holds the same entries. fanoutFix's parent is that commit.
func (fx *treeFixtures) fanoutRepo(t *testing.T) *testRepo {
	fx.once[0].Do(func() {
		tr := fx.treeRepo(t, "fanout", `qqq-never`)
		blob := treeGit(t, tr, func(w io.Writer) { io.WriteString(w, "x\n") }, "hash-object", "-w", "--stdin")
		mktree := func(body string) string {
			return treeGit(t, tr, func(w io.Writer) { io.WriteString(w, body) }, "mktree")
		}
		tree := mktree("100644 blob " + blob + "\ta\n100644 blob " + blob + "\tb\n")
		for range 19 {
			tree = mktree("040000 tree " + tree + "\ta\n040000 tree " + tree + "\tb\n")
		}
		root := mktree("040000 tree " + tree + "\td\n100644 blob " + blob + "\tz\n")
		head := tr.git("commit-tree", root, "-m", "fan out")
		tr.git("update-ref", "refs/heads/main", head)
		fx.fanoutFix = tr.git("commit-tree", root, "-p", head, "-m", "after")
		tr.git("read-tree", "HEAD")
		fx.fanout = tr
	})
	if fx.fanout == nil {
		t.Fatal("the fan-out fixture failed in an earlier subtest")
	}
	return fx.fanout
}

// distinctRepo's HEAD is a commit of 1000000 files with distinct blobs, and its index holds them.
func (fx *treeFixtures) distinctRepo(t *testing.T) *testRepo {
	fx.once[1].Do(func() {
		tr := fx.treeRepo(t, "distinct", `qqq-never`)
		importFiles(t, tr, 1000000, true)
		tr.git("read-tree", "HEAD")
		fx.distinct = tr
	})
	if fx.distinct == nil {
		t.Fatal("the distinct fixture failed in an earlier subtest")
	}
	return fx.distinct
}

// fillRepo's HEAD is a commit of 200001 files of one blob.
func (fx *treeFixtures) fillRepo(t *testing.T) *testRepo {
	fx.once[2].Do(func() {
		tr := fx.treeRepo(t, "fill", `qqq-never`)
		importFiles(t, tr, 200001, false)
		fx.filly = tr
	})
	if fx.filly == nil {
		t.Fatal("the fill fixture failed in an earlier subtest")
	}
	return fx.filly
}

// gitPeakLine is what the SCAR_TEST_GIT_PEAKS seam prints for each git once its Wait returned.
var gitPeakLine = regexp.MustCompile(`scartest: git peak: (.+?): &\{.*?Maxrss:(\d+)`)

// treeRun runs the scar binary in tr's repo with the git peak seam on, and checks scar's peak memory
// and each git's: treePeak, or the memory guard's 1 GB for a git that reads the index. scar's own
// peak is its memory read every millisecond, as the memory guard reads git's: the max RSS of its
// rusage holds the largest git it waited for too, on macOS and on Linux.
func treeRun(t *testing.T, tr *testRepo, limit time.Duration, args ...string) e2eRun {
	t.Helper()
	cmd := exec.Command(hsBinary(t, true), args...)
	cmd.Dir, cmd.Env = tr.root, append(os.Environ(), "SCAR_TEST_GIT_PEAKS=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var r e2eRun
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			n, err := procMemory(cmd.Process.Pid)
			if err != nil {
				return // reaped
			}
			r.peak = max(r.peak, n)
			time.Sleep(time.Millisecond)
		}
	}()
	waited := make(chan struct{})
	go func() { cmd.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(limit):
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-waited
		t.Fatalf("scar %v still ran after %s:\n%s", args, limit, out.String())
	}
	<-sampled
	r.code, r.out, r.took = cmd.ProcessState.ExitCode(), out.String(), time.Since(start)
	t.Logf("scar %v: exit %d in %s, scar at %d MB", args, r.code, r.took.Round(time.Millisecond), r.peak>>20)
	if r.peak == 0 || r.peak > treePeak {
		t.Errorf("scar %v peaked at %d MB, want under %d MB", args, r.peak>>20, treePeak>>20)
	}
	gits := gitPeakLine.FindAllStringSubmatch(r.out, -1)
	if len(gits) == 0 {
		t.Errorf("scar %v reported no git peak:\n%s", args, r.out)
	}
	for _, g := range gits {
		peak, _ := strconv.ParseUint(g[2], 10, 64)
		if runtime.GOOS != "darwin" {
			peak <<= 10
		}
		want := uint64(treePeak)
		if strings.HasPrefix(g[1], "git ls-files") || strings.HasPrefix(g[1], "git diff") {
			want = gitMemLimit
		}
		if peak > 64<<20 {
			t.Logf("  %s at %d MB", g[1], peak>>20)
		}
		if peak > want {
			t.Errorf("scar %v: %s peaked at %d MB, want under %d MB", args, g[1], peak>>20, want>>20)
		}
	}
	return r
}

// countRecords counts the records streamed calls hand on until the test ends.
func countRecords(t *testing.T) *int {
	n := new(int)
	limitSeam(t, &gitRecordSeam, func() { *n++ })
	return n
}

func TestTreeEntries(t *testing.T) {
	newTestRepo(t) // the isolated home and environment every fixture uses
	fx := &treeFixtures{dir: t.TempDir()}
	hsBinary(t, true)

	// A commit whose tree fans out to 2^20 + 1 paths, and its index: --all, --staged and a replay
	// stop at the entry cap within their deadlines, and scar stays under 200 MB.
	t.Run("fan-out", func(t *testing.T) {
		tr := fx.fanoutRepo(t)
		want := "Scarcheck stopped this check: git listed more than 1000000 entries"
		for _, form := range []string{"--all", "--staged"} {
			r := treeRun(t, tr, 60*time.Second, "check", form)
			if r.code != 3 || !strings.Contains(r.out, want) || !strings.Contains(r.out, "SC002") || r.took > 30*time.Second {
				t.Errorf("scar check %s on the fan-out: exit %d in %s, want 3 with %q:\n%s", form, r.code, r.took, want, r.out)
			}
		}
		r := treeRun(t, tr, 60*time.Second, "lessons", "verify", "L-001", "--commit", fx.fanoutFix)
		replay := "Scarcheck does not replay this commit: its list of files has more than 1000000 entries"
		if r.code != 3 || !strings.Contains(r.out, replay) || r.took > 30*time.Second {
			t.Errorf("scar lessons verify on the fan-out: exit %d in %s, want 3 with %q:\n%s", r.code, r.took, replay, r.out)
		}
	})

	// A committed 1 GB zero blob, from a sparse file: --staged, --all and a replay skip and count
	// it, no --batch read asks for it, and scar and every git it starts stay under 200 MB.
	t.Run("big blob", func(t *testing.T) {
		tr := fx.treeRepo(t, "big", `moment\(`)
		tr.write("a.js", "moment()\n")
		big := filepath.Join(tr.root, "big.bin")
		f, err := os.Create(big)
		if err == nil {
			err = f.Truncate(1 << 30)
			f.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(big)
		tr.git("add", "a.js", "big.bin")
		obj := tr.git("rev-parse", ":big.bin")
		skipped := "1 file skipped (over 64 MB): big.bin"
		reads := countBatchReads(t)
		for _, form := range []string{"--staged", "--all"} {
			if _, se := tr.hs(1, "check", form); !strings.Contains(se, skipped) {
				t.Errorf("scar check %s: want %q:\n%s", form, skipped, se)
			}
			if r := treeRun(t, tr, 60*time.Second, "check", form); r.code != 1 || !strings.Contains(r.out, skipped) {
				t.Errorf("scar check %s through the binary: exit %d, want 1 with %q:\n%s", form, r.code, skipped, r.out)
			}
		}
		tr.git("commit", "-qm", "big")
		tr.write("a.js", "dayjs()\n")
		tr.git("commit", "-qam", "fix")
		fix := tr.git("rev-parse", "HEAD")
		warn := "big.bin was not checked: it is over 64 MB"
		if _, se := tr.hs(0, "lessons", "verify", "L-001", "--commit", fix); !strings.Contains(se, warn) {
			t.Errorf("scar lessons verify: want %q:\n%s", warn, se)
		}
		if r := treeRun(t, tr, 60*time.Second, "lessons", "verify", "L-001", "--commit", fix); r.code != 0 || !strings.Contains(r.out, warn) {
			t.Errorf("scar lessons verify through the binary: exit %d, want 0 with %q:\n%s", r.code, warn, r.out)
		}
		if reads[obj] > 0 {
			t.Errorf("the batch reader was asked for the 1 GB blob %d times", reads[obj])
		}
	})

	// A commit of 1000000 files with distinct blobs, and its index: exactly the entry cap, listed
	// whole. --staged with one staged change, --all with the files not checked out, and compile
	// finish, with scar under 200 MB.
	t.Run("distinct", func(t *testing.T) {
		tr := fx.distinctRepo(t)
		tree, err := commitTree(tr.root, "HEAD")
		if err != nil {
			t.Fatalf("commitTree of 1000000 entries: %v", err)
		}
		if files, _ := tree.Files(); len(files) != 1000000 || len(tree.ids)/tree.idLen != 1000000 {
			t.Errorf("commitTree of 1000000 distinct blobs: %d files, %d ids", len(files), len(tree.ids)/tree.idLen)
		}
		if b, err := tree.Read("d999/f0999999"); err != nil || string(b) != "x 999999" {
			t.Errorf("the last file reads %q, %v", b, err)
		}
		tree.Close()

		if r := treeRun(t, tr, 60*time.Second, "check", "--all"); r.code != 0 || !strings.Contains(r.out, "1,000,000 files") {
			t.Errorf("scar check --all: exit %d, want 0 over 1,000,000 files:\n%s", r.code, r.out)
		}
		blob := treeGit(t, tr, func(w io.Writer) { io.WriteString(w, "qqq-never\n") }, "hash-object", "-w", "--stdin")
		tr.git("update-index", "--cacheinfo", "100644,"+blob+",d500/f0500000")
		if r := treeRun(t, tr, 60*time.Second, "check", "--staged"); r.code != 1 || !strings.Contains(r.out, "d500/f0500000") {
			t.Errorf("scar check --staged: exit %d, want 1 with the staged change:\n%s", r.code, r.out)
		}
		r := treeRun(t, tr, 5*time.Minute, "compile")
		late := "Could not check verified lessons against HEAD"
		if r.code != 0 || strings.Contains(r.out, late) && !strings.Contains(r.out, "git took longer than 60 s") {
			t.Errorf("scar compile: exit %d, want 0, or its warning for a batch reader past its deadline:\n%s", r.code, r.out)
		}
	})

	// A commit of 200001 files: the fill refuses it at the first entry past 200000, having read no
	// more, before it looks at any entry's limits.
	t.Run("fill", func(t *testing.T) {
		tr := fx.fillRepo(t)
		recs := countRecords(t)
		looked := 0
		limitSeam(t, &fillLookSeam, func(fillEntry) { looked++ })
		_, err := fillTree(tr.root, tr.git("rev-parse", "HEAD"))
		limitErr(t, "a fill of 200001 files", err, "SC002", "Scarcheck does not replay this commit: more than 200000 files and folders")
		if *recs > 200001 || looked > 0 {
			t.Errorf("the fill read %d entries and looked at %d, want at most 200001 and none", *recs, looked)
		}
		// Its stream stops there: with room for 1000, it reads 1001 of the 200001.
		limitSeam(t, &fillMaxCount, 1000)
		*recs = 0
		_, err = fillTree(tr.root, tr.git("rev-parse", "HEAD"))
		limitErr(t, "a fill of 200001 files with room for 1000", err, "SC002", "Scarcheck does not replay this commit: more than 1000 files and folders")
		if *recs != 1001 {
			t.Errorf("with room for 1000 the fill read %d entries, want 1001", *recs)
		}
		// The stream stops git at once: past a cap of 10 entries it reads 11, and git is gone.
		limitSeam(t, &listMaxEntries, 10)
		*recs = 0
		pids := countGitStarts(t)
		start := time.Now()
		_, err = commitTree(tr.root, "HEAD")
		limitErr(t, "a commit past a cap of 10", err, "SC002", "Scarcheck stopped this check: git listed more than 10 entries")
		if *recs != 11 || time.Since(start) > 5*time.Second {
			t.Errorf("past a cap of 10 the listing read %d records in %s, want 11", *recs, time.Since(start))
		}
		for _, pid := range *pids {
			if !processGone(pid) {
				t.Errorf("git process %d is still there", pid)
			}
		}
	})
}

// The caps' texts at their real numbers, as the spec gives them.
func TestTreeEntriesTexts(t *testing.T) {
	fix := []string{"Check only what changed: scar check, or scar check --base <ref>"}
	for _, c := range []struct {
		got               *HSError
		msg, why, refusal string
	}{
		{listEntriesErr(), "Scarcheck stopped this check: git listed more than 1000000 entries",
			"Scarcheck keeps at most 1000000 entries of a tree or the index in one check, so a repo cannot make it hold them all in memory.",
			"Scarcheck does not replay this commit: its list of files has more than 1000000 entries"},
		{listPathsErr(), "Scarcheck stopped this check: git listed more than 100 MB of paths",
			"Scarcheck keeps at most 100 MB of paths from one listing in a check, so a repo cannot make it hold them all in memory.",
			"Scarcheck does not replay this commit: its list of files has more than 100 MB of paths"},
	} {
		if c.got.Code != "SC002" || c.got.Exit != 3 || c.got.Message != c.msg || c.got.Why != c.why || !slices.Equal(c.got.Fix, fix) {
			t.Errorf("the cap's error %+v, want SC002 exit 3 %q, %q, %q", c.got, c.msg, c.why, fix)
		}
		limitErr(t, "the replay's refusal", treeListErr(c.got), "SC002", c.refusal)
	}
}

// capRepo is a set-up repo with lesson L-001 and some files with a match, all committed, and four
// more staged and four untracked: each listing has at least four entries.
func capRepo(t *testing.T) *testRepo {
	tr := readsRepo(t, `moment\(`)
	for i := range 5 {
		tr.write(fmt.Sprintf("src/f%d.js", i), "moment()\n")
	}
	tr.git("add", "-A")
	tr.git("commit", "-qm", "files")
	for i := range 4 {
		tr.write(fmt.Sprintf("staged%d.js", i), "moment()\n")
		tr.git("add", fmt.Sprintf("staged%d.js", i))
		tr.write(fmt.Sprintf("untracked%d.js", i), "moment()\n")
	}
	return tr
}

// zlist is a -z listing as plain git prints it.
func zlist(tr *testRepo, args ...string) []string {
	return zsplit(tr.git(args...))
}

// Each listing at a lowered entry cap: the entry past it stops the listing before it is kept, with
// the cap's SC002 and no record read after it; exactly the cap is listed whole. scar check stops with
// it, the replay and the fill refuse with the replay's text.
func TestTreeEntriesCap(t *testing.T) {
	tr := capRepo(t)
	recs := countRecords(t)
	head := tr.git("rev-parse", "HEAD")
	for _, c := range []struct {
		what  string
		count int
		list  func() error
	}{
		{"ls-files", len(zlist(tr, "ls-files", "-z")), func() error { _, err := gitNames(tr.root, "ls-files", "-z"); return err }},
		{"ls-files --others", len(zlist(tr, "ls-files", "-z", "--others", "--exclude-standard")), func() error {
			_, err := gitNames(tr.root, "ls-files", "-z", "--others", "--exclude-standard")
			return err
		}},
		{"diff --cached", len(zlist(tr, "diff", "--cached", "--name-only", "-z")), func() error {
			_, err := gitNames(tr.root, "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR")
			return err
		}},
		{"ls-tree", len(zlist(tr, "ls-tree", "-r", "-z", "--full-tree", head)), func() error { _, err := commitTree(tr.root, head); return err }},
		{"ls-files -s", len(zlist(tr, "ls-files", "-s", "-z")), func() error { _, err := indexTree(tr.root, nil); return err }},
		{"the fill's ls-tree", len(zlist(tr, "ls-tree", "-r", "-z", "--full-tree", head)), func() error { _, err := listTree(tr.root, head); return err }},
	} {
		listMaxEntries = c.count - 3
		*recs = 0
		want := fmt.Sprintf("Scarcheck stopped this check: git listed more than %d entries", c.count-3)
		if c.what == "the fill's ls-tree" {
			want = fmt.Sprintf("Scarcheck does not replay this commit: its list of files has more than %d entries", c.count-3)
		}
		limitErr(t, c.what+" past the entry cap", c.list(), "SC002", want)
		if *recs != c.count-2 {
			t.Errorf("%s past an entry cap of %d read %d records, want %d", c.what, c.count-3, *recs, c.count-2)
		}
		listMaxEntries = c.count
		if err := c.list(); err != nil {
			t.Errorf("%s of exactly the entry cap: %v", c.what, err)
		}
	}
	listMaxEntries = 1000000

	n := len(zlist(tr, "ls-files", "-z"))
	limitSeam(t, &listMaxEntries, n-1)
	want := fmt.Sprintf("Scarcheck stopped this check: git listed more than %d entries", n-1)
	for _, args := range [][]string{{"--all"}, {"--staged"}, tr.paths("src")} {
		code, so, se := hsRun(tr.root, append([]string{"check"}, args...)...)
		if code != 3 || !strings.Contains(se, want) || !strings.Contains(se, "SC002") {
			t.Errorf("scar check %v past the entry cap: exit %d, want 3 with %q\n%s%s", args, code, want, so, se)
		}
	}
	listMaxEntries = n
	if code, so, se := hsRun(tr.root, "check", "--all"); code != 1 {
		t.Errorf("scar check --all at exactly the entry cap: exit %d, want 1\n%s%s", code, so, se)
	}
	m := len(zlist(tr, "ls-tree", "-r", "-z", "--full-tree", head))
	listMaxEntries = m - 1
	_, err := evalAt(tr.repo(), &Lesson{ID: "L-009", Rule: "No moment."}, []Check{{Grep: `moment\(`}}, head)
	limitErr(t, "the replay past the entry cap", err, "SC002", fmt.Sprintf("Scarcheck does not replay this commit: its list of files has more than %d entries", m-1))
}

// Each listing at a lowered path cap: one byte past it stops with its SC002; exactly the cap is
// listed whole. scar check stops with it, the replay and the fill refuse with the replay's text.
func TestTreeEntriesPathCap(t *testing.T) {
	tr := capRepo(t)
	recs := countRecords(t)
	head := tr.git("rev-parse", "HEAD")
	paths := func(names []string) int {
		n := 0
		for _, s := range names {
			_, p, ok := strings.Cut(s, "\t")
			if !ok {
				p = s
			}
			n += len(p)
		}
		return n
	}
	for _, c := range []struct {
		what  string
		bytes int
		list  func() error
	}{
		{"ls-files", paths(zlist(tr, "ls-files", "-z")), func() error { _, err := gitNames(tr.root, "ls-files", "-z"); return err }},
		{"ls-tree", paths(zlist(tr, "ls-tree", "-r", "-z", "--full-tree", head)), func() error { _, err := commitTree(tr.root, head); return err }},
		{"ls-files -s", paths(zlist(tr, "ls-files", "-s", "-z")), func() error { _, err := indexTree(tr.root, nil); return err }},
		{"the fill's ls-tree", paths(zlist(tr, "ls-tree", "-r", "-z", "--full-tree", head)), func() error { _, err := listTree(tr.root, head); return err }},
	} {
		listMaxPaths = 1 // every path is longer: the first record stops the listing
		*recs = 0
		c.list()
		if *recs != 1 {
			t.Errorf("%s past a path cap of 1 byte read %d records, want 1", c.what, *recs)
		}
		listMaxPaths = c.bytes - 1
		want := fmt.Sprintf("Scarcheck stopped this check: git listed more than %d bytes of paths", c.bytes-1)
		if c.what == "the fill's ls-tree" {
			want = fmt.Sprintf("Scarcheck does not replay this commit: its list of files has more than %d bytes of paths", c.bytes-1)
		}
		limitErr(t, c.what+" one byte past the path cap", c.list(), "SC002", want)
		listMaxPaths = c.bytes
		if err := c.list(); err != nil {
			t.Errorf("%s of exactly the path cap: %v", c.what, err)
		}
	}
	listMaxPaths = 100 << 20

	n := paths(zlist(tr, "ls-files", "-z"))
	limitSeam(t, &listMaxPaths, n-1)
	want := fmt.Sprintf("Scarcheck stopped this check: git listed more than %d bytes of paths", n-1)
	for _, args := range [][]string{{"--all"}, {"--staged"}} {
		code, so, se := hsRun(tr.root, append([]string{"check"}, args...)...)
		if code != 3 || !strings.Contains(se, want) || !strings.Contains(se, "Check only what changed: scar check, or scar check --base <ref>") {
			t.Errorf("scar check %v past the path cap: exit %d, want 3 with %q\n%s%s", args, code, want, so, se)
		}
	}
	listMaxPaths = 10
	_, err := evalAt(tr.repo(), &Lesson{ID: "L-009", Rule: "No moment."}, []Check{{Grep: `moment\(`}}, head)
	limitErr(t, "the replay past the path cap", err, "SC002", "Scarcheck does not replay this commit: its list of files has more than 10 bytes of paths")
}
