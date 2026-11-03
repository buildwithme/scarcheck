package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Acceptance checks of the git runner (docs/specs/hands-off-p1a-git-runner.md), numbered as there.
// Each attack has a positive control: plain git in the same kind of fixture shows it works.

var hsBuildDir string

// TestMain refuses a run without the hstest tag, so nobody gets a green run that skipped the
// HS_TEST_HOME seam (check 11).
func TestMain(m *testing.M) {
	if !hstestBuild {
		fmt.Fprintln(os.Stderr, "run tests with -tags hstest")
		os.Exit(2)
	}
	code := m.Run()
	if hsBuildDir != "" {
		os.RemoveAll(hsBuildDir)
	}
	os.Exit(code)
}

var (
	hsBuildMu sync.Mutex
	hsBuilt   = map[bool]string{}
)

// hsBinary builds hs once per test process, with or without the hstest tag, into a folder
// named for the build so it can go first on PATH as "hs". Call it before t.Setenv("HOME"):
// go keeps its build cache under HOME.
func hsBinary(t *testing.T, hstest bool) string {
	t.Helper()
	hsBuildMu.Lock()
	defer hsBuildMu.Unlock()
	if p := hsBuilt[hstest]; p != "" {
		return p
	}
	if hsBuildDir == "" {
		d, err := os.MkdirTemp("", "hs-build-")
		if err != nil {
			t.Fatal(err)
		}
		hsBuildDir = d
	}
	sub, args := "prod", []string{"build"}
	if hstest {
		sub, args = "hstest", append(args, "-tags", "hstest")
	}
	p := filepath.Join(hsBuildDir, sub, "hs")
	if out, err := exec.Command("go", append(args, "-o", p, ".")...).CombinedOutput(); err != nil {
		t.Fatalf("build hs (%s): %v\n%s", sub, err, out)
	}
	hsBuilt[hstest] = p
	return p
}

// fixture runs plain git the way a person would, with an isolated home and no system config.
type fixture struct {
	t    *testing.T
	bin  string
	home string
	env  []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	bin, err := gitBinary()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	putFile(t, filepath.Join(home, ".gitconfig"), "[user]\n\tname = Alex\n\temail = alex@example.com\n[init]\n\tdefaultBranch = main\n[commit]\n\tgpgSign = false\n")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			env = append(env, kv)
		}
	}
	env = append(env, "HOME="+home, "GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"), "GIT_CONFIG_NOSYSTEM=1")
	t.Setenv("HS_TEST_HOME", home) // the runner's git reads the same home
	t.Setenv("GIT_INDEX_FILE", "")
	t.Setenv("CI", "")
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("NO_COLOR", "1")
	return &fixture{t: t, bin: bin, home: home, env: env}
}

func (f *fixture) cmd(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(f.bin, args...)
	cmd.Dir = dir
	cmd.Env = f.env
	return cmd
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	out, err := f.cmd(dir, args...).CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) gitStdin(dir, stdin string, args ...string) string {
	f.t.Helper()
	cmd := f.cmd(dir, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo makes a repo at dir with files and one commit.
func (f *fixture) repo(dir string, files map[string]string) {
	f.t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	f.git(dir, "init", "-q")
	for name, s := range files {
		putFile(f.t, filepath.Join(dir, name), s)
	}
	f.git(dir, "add", "-A")
	f.git(dir, "commit", "-qm", "start")
}

func putFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeScript(t *testing.T, p, body string) string {
	t.Helper()
	putFile(t, p, "#!/bin/sh\n"+body+"\n")
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// countGitStarts records every git process the runner starts.
func countGitStarts(t *testing.T) *[]int {
	var mu sync.Mutex
	pids := &[]int{}
	gitStarted = func(c *exec.Cmd) {
		mu.Lock()
		*pids = append(*pids, c.Process.Pid)
		mu.Unlock()
	}
	t.Cleanup(func() { gitStarted = nil })
	return pids
}

// useGitCandidates points the binary search at cands until the test ends.
func useGitCandidates(t *testing.T, cands ...string) {
	reset := func() {
		gitBinMu.Lock()
		gitBinDone, gitBinPath, gitBinErr = false, "", nil
		gitBinMu.Unlock()
	}
	reset()
	gitCandidates = func() []string { return cands }
	t.Cleanup(func() {
		gitCandidates = defaultGitCandidates
		reset()
	})
}

func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// processFilter answers git's long-running filter handshake and offers no capability, so git
// keeps the content as it is. It stays a second, while git writes its side of the handshake.
const processFilter = `printf '0016git-filter-server\n000eversion=2\n0000'
printf '0000'
sleep 1`

const mistakeLesson = "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n"

// --- 1. Repo config runs nothing ---

func TestRepoConfigRunsNothing(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	markers := filepath.Join(tmp, "markers")
	os.MkdirAll(markers, 0o755)
	script := func(name, body string) string {
		return writeScript(t, filepath.Join(tmp, "scripts", name), "touch '"+filepath.Join(markers, name)+"'\n"+body)
	}

	// A submodule whose own config defines filter s for its *.js.
	subsrc := filepath.Join(tmp, "subsrc")
	f.repo(subsrc, map[string]string{".gitattributes": "*.js filter=s\n", "s.js": "const s = 1\n"})

	repo := filepath.Join(tmp, "fixture")
	f.repo(repo, map[string]string{
		".gitattributes": "*.js filter=x\n*.ts filter=y\n*.md filter=a.b\n*.css filter=Up\n*.txt filter=z\n*.py diff=t\n*.rb diff=c\n",
		"a.js":           "const a = 1\n", "b.js": "const b = 1\n", "a.ts": "let t = 1\n", "a.md": "# a\n", "a.css": "a {}\n",
		"a.txt": "a\n", "a.go": "package a\n", "a.py": "a = 1\n", "a.rb": "a = 1\n",
		".hindsight/config.toml":      "version = 1\n",
		".hindsight/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n",
	})
	writeScript(t, filepath.Join(repo, "githooks", "post-index-change"), "touch '"+filepath.Join(markers, "hookspath")+"'")
	f.git(repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subsrc, "sub")
	f.git(repo, "add", "-A")
	f.git(repo, "commit", "-qm", "first")

	// The second commit carries a gpgsig header, written without gpg.
	putFile(t, filepath.Join(repo, "b.js"), "const b = 2\n")
	f.git(repo, "add", "b.js")
	commit := "tree " + f.git(repo, "write-tree") + "\nparent " + f.git(repo, "rev-parse", "HEAD") +
		"\nauthor Alex <alex@example.com> 1700000000 +0000\ncommitter Alex <alex@example.com> 1700000000 +0000\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n iQEzBAABCAAdFiEEfake\n -----END PGP SIGNATURE-----\n\nsecond\n"
	f.git(repo, "update-ref", "refs/heads/main", f.gitStdin(repo, commit, "hash-object", "-t", "commit", "-w", "--stdin"))

	// A content change to some files; the rest keep their content.
	putFile(t, filepath.Join(repo, "a.js"), "import m from \"moment\"\n")
	putFile(t, filepath.Join(repo, "a.py"), "a = 2\n")
	putFile(t, filepath.Join(repo, "a.rb"), "a = 2\n")

	// The attack config goes in after the commits, so building the fixture runs none of it.
	fifo := filepath.Join(tmp, "order.fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	zconf := filepath.Join(tmp, "z.gitconfig")
	putFile(t, zconf, "[filter \"z\"]\n\tclean = "+script("z", "cat")+"\n")
	for _, kv := range [][2]string{
		{"filter.x.clean", script("x-clean", "cat")}, {"filter.x.smudge", script("x-smudge", "cat")},
		{"filter.y.process", script("y", processFilter)}, {"filter.a.b.clean", script("ab", "cat")},
		{"filter.Up.clean", script("up", "cat")}, {"filter.w.clean", script("w", "cat")},
		{"filter.clean", script("nameless", "cat")}, // a [filter] section with no name
		{"include.path", zconf},
		{"core.fsmonitor", script("fsmonitor", "exit 1")}, {"diff.external", script("ext", "exit 0")},
		{"diff.t.textconv", script("textconv", `cat "$1"`)}, {"diff.c.command", script("diffcmd", "exit 0")},
		{"diff.orderFile", fifo}, {"log.showSignature", "true"}, {"gpg.program", script("gpg", "exit 1")},
	} {
		f.git(repo, "config", kv[0], kv[1])
	}
	putFile(t, filepath.Join(repo, ".git", "info", "attributes"), "*.go filter=w\n")
	writeScript(t, filepath.Join(repo, ".git", "hooks", "post-index-change"), "touch '"+filepath.Join(markers, "hook")+"'")
	f.git(filepath.Join(repo, "sub"), "config", "filter.s.clean", script("sub-s", "cat"))

	// A second copy runs its post-index-change hook from the tracked folder core.hooksPath names.
	hooksRepo := filepath.Join(tmp, "fixture-hookspath")
	if out, err := exec.Command("cp", "-R", repo, hooksRepo).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	f.git(hooksRepo, "config", "core.hooksPath", "githooks")

	runs := 0
	fresh := func(src string) string { // every file stat-dirty
		runs++
		dst := filepath.Join(tmp, "run-"+strconv.Itoa(runs))
		if out, err := exec.Command("cp", "-R", src, dst).CombinedOutput(); err != nil {
			t.Fatalf("cp: %v %s", err, out)
		}
		return dst
	}
	marked := func() []string {
		ents, _ := os.ReadDir(markers)
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
			os.Remove(filepath.Join(markers, e.Name()))
		}
		return names
	}
	marked() // whatever building the fixture wrote

	// Positive controls.
	written := map[string]bool{}
	for _, src := range []string{repo, hooksRepo} {
		// The order file FIFO would block status and diff before any diff driver or index write,
		// so these controls set it to /dev/null. The FIFO has its own control below.
		for _, args := range [][]string{{"status"}, {"diff", "-p", "HEAD"}, {"diff", "--no-ext-diff", "-p", "HEAD"}, {"log", "-1", "--format=%s"}} {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			cmd := exec.CommandContext(ctx, f.bin, append([]string{"-c", "diff.orderFile=/dev/null"}, args...)...)
			cmd.Dir, cmd.Env = fresh(src), f.env
			var ctl bytes.Buffer
			cmd.Stdout, cmd.Stderr = &ctl, &ctl
			cmd.Run()
			hung := ctx.Err() != nil
			cancel()
			if hung {
				t.Fatalf("plain git %v hung:\n%s", args, ctl.String())
			}
			for _, m := range marked() {
				written[m] = true
			}
		}
		cmd := f.cmd(fresh(src), "diff", "--name-only", "HEAD")
		var fifoOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &fifoOut, &fifoOut
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			t.Fatalf("plain git diff --name-only HEAD finished (%v); the order file FIFO should hang it:\n%s", err, fifoOut.String())
		case <-time.After(2 * time.Second):
		}
		cmd.Process.Kill()
		<-done
		for _, m := range marked() {
			written[m] = true
		}
	}
	// x-smudge is left out: none of these commands checks a file out. The runner part still
	// requires it unwritten.
	for _, m := range []string{"x-clean", "y", "ab", "up", "z", "w", "fsmonitor", "ext", "textconv", "diffcmd", "gpg", "hook", "hookspath", "sub-s"} {
		if !written[m] {
			t.Errorf("positive control: plain git never ran %s, so the fixture proves nothing for it", m)
		}
	}
	if written["nameless"] {
		t.Error("git ran a filter with no name")
	}
	if t.Failed() {
		t.FailNow()
	}

	// The runner and hs write none and finish.
	for _, src := range []string{repo, hooksRepo} {
		for _, args := range [][]string{
			{"status", "--porcelain", "-z", "--untracked-files=all"},
			{"diff", "--name-only", "-z", "--diff-filter=ACMR", "HEAD"},
			{"diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR"},
			{"ls-files", "-z", "--others", "--exclude-standard"},
			{"log", "-1", "--format=%s"},
		} {
			if _, err := runGit(fresh(src), args...); err != nil {
				t.Errorf("runner %v in %s: %v", args, filepath.Base(src), err)
			}
			if m := marked(); len(m) > 0 {
				t.Errorf("runner %v in %s ran %v", args, filepath.Base(src), m)
			}
		}
		for _, args := range [][]string{{"check"}, {"check", "--ci"}, {"check", "--base", "HEAD~1"}} {
			var out, errb bytes.Buffer
			code := run(append([]string{"-C", fresh(src), "--no-input"}, args...), &out, &errb)
			if code != 1 || !strings.Contains(out.String()+errb.String(), "a.js") {
				t.Errorf("hs %v in %s: exit %d, want 1 with a.js reported\n%s%s", args, filepath.Base(src), code, out.String(), errb.String())
			}
			if m := marked(); len(m) > 0 {
				t.Errorf("hs %v in %s ran %v", args, filepath.Base(src), m)
			}
		}
	}
}

func TestTooManyFilterDrivers(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a": "a\n"})
	var b strings.Builder
	for i := 0; i <= maxFilterDrivers; i++ {
		fmt.Fprintf(&b, "[filter \"f%d\"]\n\tclean = cat\n", i)
	}
	cfg := filepath.Join(dir, ".git", "config")
	old, _ := os.ReadFile(cfg)
	putFile(t, cfg, string(old)+b.String())
	_, err := runGit(dir, "status", "--porcelain")
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "too many filter drivers") {
		t.Fatalf("want HS002 too many filter drivers, got %v", err)
	}
}

// --- 2. Lazy fetch ---

// A repo's own .git/config can name a promisor remote with an ext:: URL. Reading a missing
// object then makes git fetch, which runs the URL's command.
func TestGitNeverLazyFetches(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "hs init")
	marker := filepath.Join(t.TempDir(), "ran")
	tr.git("config", "protocol.ext.allow", "always")
	tr.git("config", "remote.origin.url", "ext::sh -c touch% "+marker)
	tr.git("config", "remote.origin.promisor", "true")
	cmd := exec.Command("git", "hash-object", "--stdin")
	cmd.Stdin = strings.NewReader("import m from \"moment\"\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	blob := strings.TrimSpace(string(out)) // never written: the blob is missing
	tr.git("update-index", "--add", "--cacheinfo", "100644,"+blob+",src/a.js")
	os.Remove(marker)

	plain := exec.Command("git", "-C", tr.root, "cat-file", "-p", blob)
	plain.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=0")
	plain.Run()
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("positive control: plain git cat-file -p did not lazily fetch, so the fixture proves nothing")
	}
	os.Remove(marker)

	tree := &objTree{root: tr.root, blobs: map[string]string{"src/a.js": blob}}
	_, err = tree.Read("src/a.js")
	tree.Close()
	if err == nil {
		t.Fatal("the batch reader read a missing blob")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the batch reader lazily fetched: a repo's promisor remote ran a command")
	}
	var o, e bytes.Buffer
	run([]string{"-C", tr.root, "--no-input", "check", "--staged"}, &o, &e)
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("hs check --staged lazily fetched\n%s%s", o.String(), e.String())
	}
}

// --- 3. Environment ignored ---

func TestGitIgnoresEnvironment(t *testing.T) {
	hsTest, hsProd := hsBinary(t, true), hsBinary(t, false)
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("src/staged.js", "const s = 1\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "hs init")
	tr.write("src/staged.js", "import m from \"moment\"\n")
	tr.git("add", "src/staged.js")
	tr.write("src/new.js", "import m from \"moment\"\n") // untracked

	tmp := t.TempDir()
	repoB := filepath.Join(tmp, "b")
	putFile(t, filepath.Join(repoB, "b.txt"), "b\n")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=B", "-c", "user.email=b@example.com", "commit", "-qm", "b"}} {
		if out, err := exec.Command("git", append([]string{"-C", repoB}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	// Plain git in the controls reads HOME, not the test's GIT_CONFIG_GLOBAL.
	var base []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_CONFIG_GLOBAL=") && !strings.HasPrefix(kv, "GIT_INDEX_FILE=") {
			base = append(base, kv)
		}
	}

	// A home whose git config hides *.js from git ls-files --others --exclude-standard.
	poison := filepath.Join(tmp, "poison")
	ignore := filepath.Join(poison, "ignore")
	putFile(t, ignore, "*.js\n")
	putFile(t, filepath.Join(poison, ".gitconfig"), "[core]\n\texcludesFile = "+ignore+"\n")
	putFile(t, filepath.Join(poison, ".config", "git", "config"), "[core]\n\texcludesFile = "+ignore+"\n")
	fakeBin := filepath.Join(tmp, "fakebin")
	fakeRan := filepath.Join(tmp, "fake-git-ran")
	writeScript(t, filepath.Join(fakeBin, "git"), "touch '"+fakeRan+"'\nexit 1")

	settings := []struct {
		name    string
		env     []string
		hs      string
		control func(env []string) string // "" when plain git shows the setting works
	}{
		{"GIT_DIR", []string{"GIT_DIR=" + filepath.Join(repoB, ".git")}, hsTest, func(env []string) string {
			if out := plainLsOthers(t, tr.root, env); !strings.Contains(out, "src/staged.js") {
				return "plain git did not read repo B's index:\n" + out
			}
			return ""
		}},
		{"HOME", []string{"HOME=" + poison, "XDG_CONFIG_HOME=" + filepath.Join(poison, ".config")}, hsTest, hidesJS(t, tr.root)},
		{"GIT_CONFIG_COUNT", []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.excludesFile", "GIT_CONFIG_VALUE_0=" + ignore}, hsTest, hidesJS(t, tr.root)},
		{"PATH", []string{"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")}, hsTest, func(env []string) string {
			sh := exec.Command("/bin/sh", "-c", "git ls-files --others --exclude-standard")
			sh.Dir, sh.Env = tr.root, env
			sh.Run()
			if _, err := os.Stat(fakeRan); err != nil {
				return "plain git from PATH did not run the fake git"
			}
			os.Remove(fakeRan)
			return ""
		}},
		// Plain git never reads HS_TEST_HOME; the control is the hstest build, where it is live.
		{"HS_TEST_HOME", []string{"HS_TEST_HOME=" + poison}, hsProd, func(env []string) string {
			if out, _ := runHS(hsTest, tr.root, env, "check"); strings.Contains(out, "new.js") {
				return "the hstest build ignored HS_TEST_HOME:\n" + out
			}
			return ""
		}},
	}
	for _, s := range settings {
		env := append(slices.Clone(base), s.env...)
		if msg := s.control(env); msg != "" {
			t.Errorf("%s positive control: %s", s.name, msg)
			continue
		}
		if out, code := runHS(s.hs, tr.root, env, "check"); code != 1 || !strings.Contains(out, "src/new.js") {
			t.Errorf("%s: hs check exit %d, want 1 with src/new.js reported:\n%s", s.name, code, out)
		}
		if out, code := runHS(s.hs, tr.root, env, "check", "--staged"); code != 1 || !strings.Contains(out, "src/staged.js") {
			t.Errorf("%s: hs check --staged exit %d, want 1 with src/staged.js reported:\n%s", s.name, code, out)
		}
		if _, err := os.Stat(fakeRan); err == nil {
			t.Errorf("%s: hs ran the git on PATH", s.name)
			os.Remove(fakeRan)
		}
	}
}

func plainLsOthers(t *testing.T, dir string, env []string) string {
	cmd := exec.Command("git", "ls-files", "--others", "--exclude-standard")
	cmd.Dir, cmd.Env = dir, env
	out, _ := cmd.CombinedOutput()
	return string(out)
}

func hidesJS(t *testing.T, dir string) func([]string) string {
	return func(env []string) string {
		if out := plainLsOthers(t, dir, env); strings.Contains(out, "new.js") {
			return "plain git still lists the .js file:\n" + out
		}
		return ""
	}
}

func runHS(bin, dir string, env []string, args ...string) (string, int) {
	cmd := exec.Command(bin, append([]string{"--no-input"}, args...)...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode()
	}
	if err != nil {
		return err.Error(), -1
	}
	return string(out), 0
}

// --- 4. Exact environment ---

func TestGitEnvironmentIsExact(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir() // before TMPDIR is junk
	for _, kv := range []string{"HOME=/junk", "XDG_CONFIG_HOME=/junk", "XDG_DATA_HOME=/junk", "GIT_DIR=/junk", "GIT_WORK_TREE=/junk",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.pager", "GIT_CONFIG_VALUE_0=junk", "GIT_EXEC_PATH=/junk", "GIT_SSH_COMMAND=junk",
		"GIT_CONFIG_GLOBAL=/junk", "TMPDIR=/junk", "LD_PRELOAD=/junk", "DYLD_INSERT_LIBRARIES=/junk", "GIT_CEILING_DIRECTORIES=/ceil"} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	t.Setenv("HS_TEST_HOME", home)
	want := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "XDG_CONFIG_HOME=" + home + "/.config", "LC_ALL=C",
		"GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=none", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1", "GIT_INDEX_FILE=/x/.git/index", "GIT_CEILING_DIRECTORIES=/ceil"}
	// The spec's override list, written out again so a dropped or changed override fails here.
	overrides := [][2]string{
		{"core.fsmonitor", "false"}, {"core.untrackedCache", "false"}, {"core.pager", "cat"},
		{"credential.helper", ""}, {"protocol.allow", "never"}, {"core.sshCommand", ""}, {"core.askPass", ""},
		{"core.gitProxy", ""}, {"core.alternateRefsCommand", ""}, {"gc.auto", "0"}, {"maintenance.auto", "false"},
		{"log.showSignature", "false"}, {"log.mailmap", "false"}, {"status.renames", "false"}, {"diff.renameLimit", "1000"},
		{"safe.bareRepository", "explicit"}, {"diff.ignoreSubmodules", "all"}, {"submodule.recurse", "false"},
		{"status.submoduleSummary", "false"}, {"user.useConfigOnly", "true"}, {"diff.orderFile", "/dev/null"},
		{"core.hooksPath", "/dev/null"},
	}
	want = append(want, "GIT_CONFIG_COUNT="+strconv.Itoa(len(overrides)))
	for i, o := range overrides {
		want = append(want, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, o[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, o[1]))
	}
	// /usr/bin/env prints the environment exactly as the runner hands it to the process.
	out, err := gitExec("/usr/bin/env", dir, nil, []string{"env"}, gitConfig([]string{"status"}), "/x/.git/index")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("runner environment:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, kv := range gitEnviron(home, false, "", nil) {
		if strings.HasPrefix(kv, "GIT_CEILING_DIRECTORIES=") {
			t.Fatal("a build without the hstest tag passes GIT_CEILING_DIRECTORIES")
		}
	}
	for _, kv := range gitEnviron("", true, "", nil) {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			t.Fatal("an unknown home still sets HOME or XDG_CONFIG_HOME")
		}
	}
	if slices.Contains(gitConfig([]string{"rev-parse", "--git-path", "hooks"}), [2]string{"core.hooksPath", "/dev/null"}) {
		t.Fatal("rev-parse --git-path hooks must report the real hooks folder, without core.hooksPath=/dev/null")
	}
}

// --- 5. The index git commits ---

func TestPreCommitReadsTheIndexGitCommits(t *testing.T) {
	hs := hsBinary(t, true)
	tr := newTestRepo(t)
	t.Setenv("PATH", filepath.Dir(hs)+string(os.PathListSeparator)+os.Getenv("PATH"))
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("src/a.js", "const a = 1\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "hs init")
	gitDir := filepath.Join(tr.root, ".git")
	writeScript(t, filepath.Join(gitDir, "hooks", "pre-commit"), strings.TrimPrefix(preCommitScript, "#!/bin/sh\n"))

	commit := func(dir string, env []string, args ...string) (string, error) {
		cmd := exec.Command("git", append([]string{"commit"}, args...)...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	refused := func(name, dir string, env []string, args ...string) {
		t.Helper()
		out, err := commit(dir, env, args...)
		if err == nil || !strings.Contains(out, "L-001") || strings.Contains(out, "HS002") {
			t.Errorf("%s: want the commit refused by L-001 (err %v):\n%s", name, err, out)
		}
	}
	// A clean change commits: the hook does not refuse everything.
	tr.write("src/a.js", "const a = 2\n")
	if out, err := commit(tr.root, os.Environ(), "-qam", "clean"); err != nil {
		t.Fatalf("a clean commit was refused: %v\n%s", err, out)
	}

	tr.write("src/a.js", "import m from \"moment\"\n")
	refused("commit -am", tr.root, os.Environ(), "-am", "x")
	refused("commit -- <file> (next-index-*.lock)", tr.root, os.Environ(), "-m", "x", "--", "src/a.js")
	refused("commit -am from a subfolder", filepath.Join(tr.root, "src"), os.Environ(), "-am", "x")

	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt")
	tr.git("worktree", "add", "-q", wt)
	putFile(t, filepath.Join(wt, "src", "a.js"), "import m from \"moment\"\n")
	refused("commit -am in a linked worktree", wt, os.Environ(), "-am", "x")

	link := filepath.Join(tmp, "link")
	if err := os.Symlink(tr.root, link); err != nil {
		t.Fatal(err)
	}
	refused("commit -am through a linked folder", link, append(os.Environ(), "PWD="+link), "-am", "x")

	// hs check --staged by hand with an index that fails the rule.
	elsewhere := filepath.Join(tmp, "elsewhere", "index")
	idx, _ := os.ReadFile(filepath.Join(gitDir, "index"))
	putFile(t, elsewhere, string(idx))
	linkIndex := filepath.Join(gitDir, "next-index-1.lock")
	if err := os.Symlink(filepath.Join(gitDir, "index"), linkIndex); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(linkIndex)
	fifoIndex := filepath.Join(gitDir, "index.lock")
	for _, c := range []struct{ name, dir, value string }{
		{"a file outside the git dir", tr.root, elsewhere},
		{"a link to the real index", tr.root, linkIndex},
		{"a FIFO named index.lock", tr.root, fifoIndex},
		{"../.git/index from a subfolder", filepath.Join(tr.root, "src"), "../.git/index"},
	} {
		if c.value == fifoIndex {
			if err := syscall.Mkfifo(fifoIndex, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		out, code := runHS(hs, c.dir, append(os.Environ(), "GIT_INDEX_FILE="+c.value), "check", "--staged")
		if c.value == fifoIndex {
			os.Remove(fifoIndex)
		}
		if code != 3 || !strings.Contains(out, "HS002") || !strings.Contains(out, "cannot read the index git is committing") {
			t.Errorf("GIT_INDEX_FILE %s: exit %d, want HS002:\n%s", c.name, code, out)
		}
	}
	// The relative value a plain git commit sets is accepted.
	if out, code := runHS(hs, tr.root, append(os.Environ(), "GIT_INDEX_FILE=.git/index"), "check", "--staged"); code != 0 {
		t.Errorf("GIT_INDEX_FILE=.git/index: exit %d, want 0:\n%s", code, out)
	}
}

// --- 6. Refusals ---

func TestGitRefusals(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"f": "f\n"})
	out := filepath.Join(t.TempDir(), "out")
	pids := countGitStarts(t)
	for _, args := range [][]string{
		{"push"}, {"fetch"}, {"worktree", "list"}, {"checkout", "main"}, {"rev-list", "HEAD"}, {"branch"},
		{"-C", "/tmp", "status"}, {"-c", "core.pager=x", "log"},
		{"log", "-1", "--format=%s", "--output=" + out}, {"log", "-1", "--format=%s", "--output", out},
		{"diff", "--ext-diff"}, {"diff", "--textconv"}, {"diff", "--", "/etc/hosts", "/etc/shells"}, {"diff", "/etc/hosts", "/etc/shells"},
		{"log", "--format=%G?"}, {"config", "user.email", "x"}, {"config", "--unset", "x"}, {"config", "-f", "x", "--get", "y"},
		{"symbolic-ref", "HEAD", "refs/heads/x"}, {"merge-base", "--output=" + out, "HEAD"}, {"ls-tree", "--output=" + out, "HEAD"},
		{"rev-parse", "--verify", "-q", "HEAD\nx"}, {"cat-file", "--batch"},
	} {
		if _, err := runGit(dir, args...); err == nil {
			t.Errorf("runner allowed %q", args)
		}
	}
	tree := &objTree{root: dir, blobs: map[string]string{"f": "HEAD:f", "g": "abc123"}}
	for _, p := range []string{"f", "g"} {
		if _, err := tree.Read(p); err == nil || !strings.Contains(err.Error(), "not a full object id") {
			t.Errorf("batch reader sent %q: %v", tree.blobs[p], err)
		}
	}
	if len(*pids) != 0 {
		t.Fatalf("refused calls started %d git processes", len(*pids))
	}
	for _, args := range [][]string{
		{"rev-parse", "--verify", "-q", "@{u}"}, {"rev-parse", "--verify", "-q", "HEAD~1"}, {"rev-parse", "--verify", "-q", "origin/main"},
		{"rev-parse", "--verify", "-q", "a+b#c,d"}, {"status", "--porcelain", "--", "--output=x"},
		{"config", "--get-all", "remote.origin.url"}, {"config", "-z", "--get-regexp", `^filter\.`}, {"symbolic-ref", "--quiet", "HEAD"},
	} {
		if err := gitAllowed(args); err != nil {
			t.Errorf("runner refused %q: %v", args, err)
		}
	}
	// Positive controls.
	f.cmd(dir, "log", "-1", "--format=%s", "--output="+out).Run()
	if _, err := os.Stat(out); err != nil {
		t.Error("positive control: plain git log --output wrote nothing")
	}
	if diff, _ := f.cmd(dir, "diff", "--", "/etc/hosts", "/etc/shells").Output(); !strings.Contains(string(diff), "+++") {
		t.Error("positive control: plain git diff -- /etc/hosts /etc/shells printed no diff")
	}
}

// --- 7. Deadline ---

func TestGitDeadline(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"f": "f\n"})
	exclude := filepath.Join(dir, ".git", "info", "exclude")
	os.Remove(exclude)
	if err := syscall.Mkfifo(exclude, 0o644); err != nil {
		t.Fatal(err)
	}
	plain := f.cmd(dir, "ls-files", "--others", "--exclude-standard")
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- plain.Wait() }()
	select {
	case <-done:
		t.Fatal("positive control: plain git ls-files finished with a FIFO exclude file")
	case <-time.After(3 * time.Second):
	}
	plain.Process.Kill()
	<-done

	pids := countGitStarts(t)
	start := time.Now()
	if _, err := runGit(dir, "ls-files", "-z", "--others", "--exclude-standard"); err == nil {
		t.Fatal("typed mode: the call returned no error")
	}
	if d := time.Since(start); d > 11500*time.Millisecond {
		t.Fatalf("typed mode took %s", d)
	}
	setHookRun(true)
	start = time.Now()
	_, err := runGit(dir, "ls-files", "-z", "--others", "--exclude-standard")
	setHookRun(false)
	if err == nil {
		t.Fatal("hook mode: the call returned no error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("hook mode took %s", d)
	}
	for _, pid := range *pids {
		if !processGone(pid) {
			t.Errorf("git process %d is still there", pid)
		}
	}
	if lsof, err := exec.LookPath("lsof"); err == nil {
		out, _ := exec.Command(lsof, "-a", "-c", "git", "-d", "cwd", "-Fn").Output()
		real, _ := filepath.EvalSymlinks(dir)
		for _, ln := range strings.Split(string(out), "\n") {
			if p, ok := strings.CutPrefix(ln, "n"); ok && (p == real || strings.HasPrefix(p, real+"/")) {
				t.Errorf("a git process still runs in the fixture: %s", p)
			}
		}
	}

	// SIGTERM first: a git that holds index.lock removes it before the deadline kill.
	fake := filepath.Join(t.TempDir(), "bin", "git")
	writeScript(t, fake, `case "$1" in
version) echo "git version 2.54.0"; exit 0;;
rev-parse) pwd -P; echo "$(pwd -P)/.git"; exit 0;;
config) exit 1;;
esac
trap 'rm -f .git/index.lock; exit 143' TERM
touch .git/index.lock .git/started
while :; do sleep 0.1; done`)
	useGitCandidates(t, fake)
	lockRepo := t.TempDir()
	os.MkdirAll(filepath.Join(lockRepo, ".git"), 0o755)
	setHookRun(true)
	_, err = runGit(lockRepo, "ls-files", "-z", "--others", "--exclude-standard")
	setHookRun(false)
	if err == nil {
		t.Fatal("the fake git's call returned no error")
	}
	if _, err := os.Stat(filepath.Join(lockRepo, ".git", "started")); err != nil {
		t.Fatal("the fake git never ran")
	}
	if _, err := os.Stat(filepath.Join(lockRepo, ".git", "index.lock")); err == nil {
		t.Fatal("index.lock is left: git was killed without SIGTERM first")
	}
}

// --- 8. Output cap ---

func TestGitOutputCap(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	many := map[string]string{}
	for i := 0; i < 60; i++ {
		many[fmt.Sprintf("a-rather-long-file-name-%03d.txt", i)] = "x\n"
	}
	listRepo := filepath.Join(tmp, "list")
	f.repo(listRepo, many)
	blobRepo := filepath.Join(tmp, "blob")
	f.repo(blobRepo, map[string]string{"big.txt": strings.Repeat("x", 2048)})
	tree, err := indexTree(blobRepo, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()

	old := gitOutCap
	gitOutCap = 1024
	defer func() { gitOutCap = old }()
	pids := countGitStarts(t)
	if _, err := runGit(listRepo, "ls-files", "-z"); err == nil || !strings.Contains(err.Error(), "output too large") {
		t.Errorf("ls-files over the cap: %v", err)
	}
	if _, err := tree.Read("big.txt"); err == nil || !strings.Contains(err.Error(), "output too large") {
		t.Errorf("batch reader over the cap: %v", err)
	}
	if len(*pids) == 0 {
		t.Fatal("no git process started")
	}
	for _, pid := range *pids {
		if !processGone(pid) {
			t.Errorf("git process %d is still there", pid)
		}
	}
}

// --- 9. Binary ---

func TestGitBinarySearch(t *testing.T) {
	tmp := t.TempDir()
	good := writeScript(t, filepath.Join(tmp, "good", "git"), `echo "git version 2.54.0"`)
	old := writeScript(t, filepath.Join(tmp, "old", "git"), `echo "git version 2.30.9"`)
	silent := writeScript(t, filepath.Join(tmp, "silent", "git"), "exit 0")
	anyone := writeScript(t, filepath.Join(tmp, "anyone", "git"), `echo "git version 2.54.0"`)
	os.Chmod(anyone, 0o777)
	group := writeScript(t, filepath.Join(tmp, "group", "git"), `echo "git version 2.54.0"`)
	os.Chmod(filepath.Dir(group), 0o775)
	if fi, _ := os.Stat(filepath.Dir(group)); fi.Sys().(*syscall.Stat_t).Gid == 0 || fi.Sys().(*syscall.Stat_t).Gid == 80 {
		t.Skip("the temp folder's group is wheel or admin, which may write")
	}
	linkAnyone := filepath.Join(tmp, "link-anyone", "git")
	linkGood := filepath.Join(tmp, "link-good", "git")
	os.MkdirAll(filepath.Dir(linkAnyone), 0o755)
	os.MkdirAll(filepath.Dir(linkGood), 0o755)
	os.Symlink(anyone, linkAnyone)
	os.Symlink(good, linkGood)

	_, err := findGit([]string{anyone, group, linkAnyone, old, silent})
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS009" || herr.Message != "No usable git found" {
		t.Fatalf("want HS009 No usable git found, got %v", err)
	}
	for _, want := range []string{anyone + ": ", "can be changed by anyone", group + ": ", "can be changed by group", linkAnyone + ": ", old + ": version 2.30 is older than 2.31", silent + ": cannot read the version"} {
		if !strings.Contains(herr.Why, want) {
			t.Errorf("HS009 lacks %q:\n%s", want, herr.Why)
		}
	}
	if strings.Count(herr.Why, "can be changed by anyone") != 2 {
		t.Errorf("the link to a world-writable git must be refused for that file:\n%s", herr.Why)
	}

	realGood, _ := filepath.EvalSymlinks(good)
	if p, err := findGit([]string{anyone, linkGood}); err != nil || p != realGood {
		t.Fatalf("a link to a good git: got %q, %v; want %s", p, err, realGood)
	}
	useGitCandidates(t, linkGood)
	pids := countGitStarts(t)
	var ran []string
	gitStarted = func(c *exec.Cmd) { ran = append(ran, c.Path); *pids = append(*pids, c.Process.Pid) }
	if out, err := runGit(tmp, "version"); err != nil || !strings.Contains(string(out), "2.54.0") {
		t.Fatalf("version through the found git: %q %v", out, err)
	}
	if len(ran) == 0 || ran[len(ran)-1] != realGood {
		t.Fatalf("ran %v, want the resolved path %s", ran, realGood)
	}

	if runtime.GOOS == "darwin" {
		p, err := findGit(defaultGitCandidates())
		if err != nil {
			t.Fatal(err)
		}
		if p == "/usr/bin/git" {
			t.Fatal("the /usr/bin/git shim was chosen")
		}
	}
}

// --- 10. No other process starts ---

var processCalls = map[string][]string{"os/exec": {"Command", "CommandContext"}, "os": {"StartProcess"}, "syscall": {"ForkExec", "Exec"}}

var processAllowed = map[string]bool{"check.go:runCommand": true, "sync.go:sshHostName": true, "account.go:openBrowser": true}

// processStarts lists every reference to a process-starting call in the non-test .go files
// under dir, as "file:function", except the allowed ones and anything in gitx.go.
func processStarts(t *testing.T, dir string) []string {
	var bad []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		file, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		names := map[string]string{} // local import name -> path
		for _, im := range file.Imports {
			path, _ := strconv.Unquote(im.Path.Value)
			name := filepath.Base(path)
			if im.Name != nil {
				name = im.Name.Name
			}
			names[name] = path
		}
		check := func(fn string, n ast.Node) {
			ast.Inspect(n, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if x, ok := sel.X.(*ast.Ident); ok && slices.Contains(processCalls[names[x.Name]], sel.Sel.Name) {
					where := filepath.ToSlash(rel) + ":" + fn
					if rel != "gitx.go" && !processAllowed[where] {
						bad = append(bad, where+" calls "+x.Name+"."+sel.Sel.Name)
					}
				}
				return true
			})
		}
		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok {
				check(fd.Name.Name, fd)
			} else {
				check("(package level)", decl)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bad
}

func TestNoOtherProcessStarts(t *testing.T) {
	if bad := processStarts(t, "."); len(bad) > 0 {
		t.Fatalf("processes started outside the git runner and the allowed functions:\n%s", strings.Join(bad, "\n"))
	}
	// A git call planted in check.go outside runCommand is caught.
	tmp := t.TempDir()
	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(tmp, "check.go"), string(src)+"\nfunc planted() { exec.Command(\"git\", \"status\").Run() }\n")
	if bad := processStarts(t, tmp); len(bad) != 1 || !strings.Contains(bad[0], "check.go:planted") {
		t.Fatalf("the planted call was not caught: %v", bad)
	}
}
