package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// Acceptance checks of the git runner (docs/specs/hands-off-p1a-git-runner.md), numbered as there.
// Each attack has a positive control: plain git in the same kind of fixture shows it works.

var hsBuildDir string

// TestMain refuses a run without the hstest tag, so nobody gets a green run that skipped the
// HS_TEST_HOME seam (check 11). Started as `<test binary> hs-print-env`, it prints its
// environment: check 4's helper, which (unlike the SIP-protected /usr/bin/env) keeps DYLD_*.
// Every test runs with HOME, HS_TEST_HOME and the XDG folders in one temp folder, so no test,
// hs run or crash report writes into the real home.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "hs-print-env" {
		for _, kv := range os.Environ() {
			fmt.Println(kv)
		}
		os.Exit(0)
	}
	if !hstestBuild {
		fmt.Fprintln(os.Stderr, "run tests with -tags hstest")
		os.Exit(2)
	}
	home, err := useTestHome()
	if err != nil {
		fmt.Fprintln(os.Stderr, "test home:", err)
		os.Exit(2)
	}
	code := m.Run()
	if hsBuildDir != "" {
		os.RemoveAll(hsBuildDir)
	}
	os.RemoveAll(home)
	os.Exit(code)
}

// useTestHome points HOME, HS_TEST_HOME and the XDG folders at a new temp folder. Go's own
// folders (and its env file, which lives under HOME on macOS) are pinned first, so hsBinary keeps
// the warm build cache.
func useTestHome() (string, error) {
	names := []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"}
	out, err := exec.Command("go", append([]string{"env"}, names...)...).Output()
	if err != nil {
		return "", fmt.Errorf("go env: %v", err)
	}
	vals := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(vals) != len(names) {
		return "", fmt.Errorf("go env printed %q", out)
	}
	for i, n := range names {
		os.Setenv(n, vals[i])
	}
	home, err := os.MkdirTemp("", "hs-home-")
	if err != nil {
		return "", err
	}
	os.Setenv("HOME", home)
	os.Setenv("HS_TEST_HOME", home)
	for n, d := range map[string]string{"XDG_CONFIG_HOME": ".config", "XDG_CACHE_HOME": ".cache", "XDG_DATA_HOME": ".local/share", "XDG_STATE_HOME": ".local/state"} {
		os.Setenv(n, filepath.Join(home, d))
	}
	return home, nil
}

// No test writes into the real home: HOME (where crash reports and agent settings go), the home
// the runner's git reads, and the config folder all lie in the test process's temp folder.
func TestTestsUseATempHome(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cache, _ := homePath(homeCache, "")
	config, _ := homePath(homeConfig, "")
	tmp := filepath.Clean(os.TempDir()) + "/"
	for name, p := range map[string]string{"HOME": os.Getenv("HOME"), "HS_TEST_HOME": homeDir(),
		"XDG_CONFIG_HOME": os.Getenv("XDG_CONFIG_HOME"), "XDG_CACHE_HOME": os.Getenv("XDG_CACHE_HOME"),
		"XDG_DATA_HOME": os.Getenv("XDG_DATA_HOME"), "XDG_STATE_HOME": os.Getenv("XDG_STATE_HOME"), "the cache folder": cache, "the config folder": config} {
		if !strings.HasPrefix(p, tmp) || p == u.HomeDir || strings.HasPrefix(p, u.HomeDir+"/") {
			t.Errorf("%s is %q, not a folder in %s", name, p, tmp)
		}
	}
	if os.Getenv("GOCACHE") == "" {
		t.Error("GOCACHE is not pinned, so builds start cold in the temp home")
	}
}

var (
	hsBuildMu sync.Mutex
	hsBuilt   = map[bool]string{}
)

// hsBinary builds hs once per test process, with or without the hstest tag, into a folder
// named for the build so it can go first on PATH as "hs".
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

// trustedDir is a fresh folder whose whole path passes the runner's ownership walk, for fake
// git binaries: a TMPDIR under the world-writable /private/tmp fails it. It tries the test home,
// macOS's per-user temp folder, the package folder, then the folder above the test home, TMPDIR
// and the folder above a group-writable TMPDIR; never a relative path, the real home or /.
func trustedDir(t *testing.T) string {
	t.Helper()
	bases := trustedBases()
	for _, base := range bases {
		dir, err := os.MkdirTemp(base, ".hs-test-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		return dir
	}
	t.Fatalf("no folder in %v whose whole path only root or you can change; fake git binaries need one", bases)
	return ""
}

// trustedBases are trustedDir's candidates in its order, links resolved, each one passing the walk.
func trustedBases() []string {
	bases := []string{os.Getenv("HOME")}
	if d := userTempDir(); d != "" {
		bases = append(bases, d)
	}
	if wd, err := os.Getwd(); err == nil {
		bases = append(bases, wd)
	}
	// Under umask 002 the test home and a test's TMPDIR are group-writable; their 0700 parents pass.
	// A world-writable TMPDIR is shared, and so may its parent be.
	tmp := filepath.Clean(os.TempDir())
	bases = append(bases, filepath.Dir(os.Getenv("HOME")), tmp)
	if fi, err := os.Stat(tmp); err == nil && fi.Mode().Perm()&0o022 == 0o020 {
		bases = append(bases, filepath.Dir(tmp))
	}
	var realHome string
	if u, err := user.Current(); err == nil {
		realHome, _ = filepath.EvalSymlinks(u.HomeDir)
	}
	var kept []string
	for _, base := range bases {
		if !filepath.IsAbs(base) {
			continue
		}
		base, err := filepath.EvalSymlinks(base)
		if err != nil || base == "/" || base == realHome || !ownedPath(base) {
			continue
		}
		kept = append(kept, base)
	}
	return kept
}

// userTempDir is macOS's per-user temp folder, or "" (a seam).
var userTempDir = func() string {
	out, err := exec.Command("getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ownedPath: p and every folder above it pass the runner's ownership check.
func ownedPath(p string) bool {
	for d := p; ; d = filepath.Dir(d) {
		if ownerCheck(d) != "" {
			return false
		}
		if filepath.Dir(d) == d {
			return true
		}
	}
}

// Fake git binaries stay out of the real home even when neither the test home nor the package
// folder passes the ownership walk, as in a copy of the repo under /private/tmp.
func TestFakeGitsStayOutOfTheRealHome(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS has a per-user temp folder that always passes the walk")
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(u.HomeDir)
	if err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("/tmp"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	t.Setenv("HOME", "/tmp")
	if dir := trustedDir(t); strings.HasPrefix(dir, home+"/") {
		t.Errorf("trustedDir made %s, inside the real home", dir)
	}
	// Without a usable per-user temp folder, the package folder (here a copy outside the home)
	// is next, never the real home.
	pkg, err := os.MkdirTemp(userTempDir(), "hs-pkg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(pkg) })
	pkg, _ = filepath.EvalSymlinks(pkg)
	if err := os.Chdir(pkg); err != nil {
		t.Fatal(err)
	}
	old := userTempDir
	userTempDir = func() string { return "/tmp" }
	t.Cleanup(func() { userTempDir = old })
	if dir := trustedDir(t); !strings.HasPrefix(dir, pkg+"/") {
		t.Errorf("trustedDir made %s, not in the package folder %s", dir, pkg)
	}
}

// trustedDir's candidates are absolute, never / or the real home, and a TMPDIR's parent only
// when TMPDIR fails for group write: a world-writable TMPDIR is shared, so its parent may be too.
func TestTrustedDirCandidates(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	realHome, err := filepath.EvalSymlinks(u.HomeDir)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(trustedDir(t), "owned")
	group, world, cwd := filepath.Join(parent, "group"), filepath.Join(parent, "world"), filepath.Join(parent, "cwd")
	for d, mode := range map[string]os.FileMode{parent: 0o700, group: 0o775, world: 0o777, cwd: 0o700} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, mode); err != nil {
			t.Fatal(err)
		}
	}
	// As root, a new folder's group is root's, which the walk lets write; another gid makes it fail as for a user.
	if os.Getuid() == 0 {
		if err := os.Chown(group, -1, 4242); err != nil {
			t.Fatal(err)
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	old := userTempDir
	userTempDir = func() string { return "/tmp" }
	t.Cleanup(func() { userTempDir = old })

	// A relative HOME or TMPDIR, as three tests set, would resolve against the owned working folder.
	for _, c := range []struct {
		home, tmpdir, cwd string
		parent            bool
	}{
		{"/tmp", group, "/tmp", true}, {realHome, group, "/tmp", true}, {"/tmp", world, "/tmp", false},
		{realHome, world, "/tmp", false}, {"", "rel", cwd, false}, {"rel", "", cwd, false},
	} {
		if err := os.Chdir(c.cwd); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", c.home)
		t.Setenv("TMPDIR", c.tmpdir)
		bases := trustedBases()
		for _, b := range bases {
			if !filepath.IsAbs(b) || b == "/" || b == realHome {
				t.Errorf("HOME=%q TMPDIR=%q: candidate %q", c.home, c.tmpdir, b)
			}
		}
		if slices.Contains(bases, parent) != c.parent {
			t.Errorf("HOME=%q TMPDIR=%q: the parent of TMPDIR is a candidate: %v, want %v (%v)", c.home, c.tmpdir, !c.parent, c.parent, bases)
		}
	}
	// With the test home, the per-user temp folder and the working folder all failing, a
	// group-writable TMPDIR's owned parent is used.
	if err := os.Chdir("/tmp"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "/tmp")
	t.Setenv("TMPDIR", group)
	if dir := trustedDir(t); filepath.Dir(dir) != parent {
		t.Errorf("trustedDir made %s, not in %s", dir, parent)
	}
}

// fakeGit is a git in a trusted folder that answers version, the first call (from the pinned
// repo) and the repo config read like git, then runs body for every other subcommand.
func fakeGit(t *testing.T, body string) string {
	t.Helper()
	return writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0"; exit 0;;
rev-parse) echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR"; exit 0;;
config) [ "$2" = --list ] && exit 0; exit 1;;
esac
`+body)
}

// fakeRepo is a folder whose .git passes the main git dir test, for a fake git.
func fakeRepo(t *testing.T) string {
	dir := t.TempDir()
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(dir, ".git", d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	putFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
	return dir
}

// gitCwds lists the git processes whose working folder is under one of roots (links resolved),
// as "pid cwd".
func gitCwds(t *testing.T, roots ...string) []string {
	t.Helper()
	var real []string
	for _, r := range roots {
		if p, err := filepath.EvalSymlinks(r); err == nil {
			real = append(real, p)
		}
	}
	under := func(p string) bool {
		return slices.ContainsFunc(real, func(r string) bool { return p == r || strings.HasPrefix(p, r+"/") })
	}
	var found []string
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		lsof = "/usr/sbin/lsof"
	}
	if _, err := os.Stat(lsof); err != nil {
		if runtime.GOOS != "linux" {
			t.Fatal("no lsof, so the test cannot see a git process left behind")
		}
		// Linux images often lack lsof; /proc names each process and its working folder.
		ents, err := os.ReadDir("/proc")
		if err != nil {
			t.Fatalf("no lsof and no /proc, so the test cannot see a git process left behind: %v", err)
		}
		for _, e := range ents {
			if _, err := strconv.Atoi(e.Name()); err != nil {
				continue
			}
			comm, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
			cwd, err := os.Readlink(filepath.Join("/proc", e.Name(), "cwd"))
			if strings.HasPrefix(string(comm), "git") && err == nil && under(cwd) {
				found = append(found, e.Name()+" "+cwd)
			}
		}
		return found
	}
	out, err := exec.Command(lsof, "-a", "-c", "git", "-d", "cwd", "-Fpn").Output()
	if err != nil && len(out) == 0 {
		return nil // lsof exits 1 when no process matches
	}
	pid := ""
	for _, ln := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(ln, "p"); ok {
			pid = p
		} else if p, ok := strings.CutPrefix(ln, "n"); ok && under(p) {
			found = append(found, pid+" "+p)
		}
	}
	return found
}

// killFound ends processes gitCwds found, so a failed test leaves none behind.
func killFound(found []string) {
	for _, f := range found {
		pid, _, _ := strings.Cut(f, " ")
		if n, err := strconv.Atoi(pid); err == nil {
			syscall.Kill(n, syscall.SIGKILL)
		}
	}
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
	// Config hooks ignore core.hooksPath: one in repo config, one in the included file, one in
	// the global config of the test home (the runner's HOME), each on post-index-change. The
	// included file is in the git dir (hs refuses an include from outside it), named relative
	// to the config, so each copy below reads its own.
	zconf := filepath.Join(repo, ".git", "z.gitconfig")
	putFile(t, zconf, "[filter \"z\"]\n\tclean = "+script("z", "cat")+"\n[hook \"inc\"]\n\tevent = post-index-change\n\tcommand = "+script("cfghook-include", "")+"\n")
	global, _ := os.ReadFile(filepath.Join(f.home, ".gitconfig"))
	putFile(t, filepath.Join(f.home, ".gitconfig"), string(global)+"[hook \"glob\"]\n\tevent = post-index-change\n\tcommand = "+script("cfghook-global", "")+"\n")
	for _, kv := range [][2]string{
		{"hook.loc.event", "post-index-change"}, {"hook.loc.command", script("cfghook-local", "")},
		{"filter.x.clean", script("x-clean", "cat")}, {"filter.x.smudge", script("x-smudge", "cat")},
		{"filter.y.process", script("y", processFilter)}, {"filter.a.b.clean", script("ab", "cat")},
		{"filter.Up.clean", script("up", "cat")}, {"filter.w.clean", script("w", "cat")},
		{"filter.clean", script("nameless", "cat")}, // a [filter] section with no name
		{"include.path", "z.gitconfig"},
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
	t.Run("config hooks", func(t *testing.T) {
		f := &fixture{t: t, bin: f.bin, home: f.home, env: f.env}
		if !gitAtLeast(t, f, 2, 54) {
			t.Skipf("config hooks not controlled: %s has no hook.<name>.command (git 2.54)", f.git(tmp, "version"))
		}
		for _, m := range []string{"cfghook-local", "cfghook-include", "cfghook-global"} {
			if !written[m] {
				t.Errorf("positive control: plain git never ran %s, so the fixture proves nothing for it", m)
			}
		}
	})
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

// Filter drivers and config hooks count together against the cap: 256 pass, 257 stop.
// A system filter (git-lfs on this machine) already uses one of those names.
func TestTooManyFilterDrivers(t *testing.T) {
	f := newFixture(t)
	room := maxConfigNames - systemFilterHooks(t)
	for _, n := range []int{room, room + 1} {
		dir := filepath.Join(t.TempDir(), "r")
		f.repo(dir, map[string]string{"a": "a\n"})
		var b strings.Builder
		for i := 0; i < n; i++ {
			if i%2 == 0 {
				fmt.Fprintf(&b, "[filter \"f%d\"]\n\tclean = cat\n", i)
			} else {
				fmt.Fprintf(&b, "[hook \"h%d\"]\n\tcommand = true\n", i)
			}
		}
		cfg := filepath.Join(dir, ".git", "config")
		old, _ := os.ReadFile(cfg)
		putFile(t, cfg, string(old)+b.String())
		_, err := runGit(dir, "symbolic-ref", "--quiet", "HEAD") // any call after the first
		var herr *HSError
		tooMany := errors.As(err, &herr) && herr.Code == "HS002" && strings.Contains(herr.Message, "too many filter drivers and hooks")
		if n > room && !tooMany {
			t.Errorf("%d names: want HS002 too many filter drivers and hooks, got %v", n, err)
		}
		if n <= room && err != nil {
			t.Errorf("%d names: %v", n, err)
		}
	}
}

// systemFilterHooks counts filter and hook names in the system gitconfig. The runner reads it,
// so they use up the same cap the repo's own names do.
func systemFilterHooks(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("git", "config", "--system", "--name-only", "--list").Output()
	if err != nil {
		return 0
	}
	seen := map[string]bool{}
	for _, key := range strings.Split(string(out), "\n") {
		sect, rest, ok := strings.Cut(key, ".")
		if !ok || (sect != "filter" && sect != "hook") {
			continue
		}
		i := strings.LastIndex(rest, ".")
		if i > 0 {
			seen[sect+"."+rest[:i]] = true
		}
	}
	return len(seen)
}

func TestParseRepoConfig(t *testing.T) {
	const g, l, x = "global\x00file:/h/.gitconfig\x00", "local\x00file:/r/.git/config\x00", "local\x00file:/r/.git/../x.cfg\x00"
	c, err := parseRepoConfig([]byte(g + "hook.glob.command\ny\x00" + g + "includeif.gitdir:/nowhere/.path\n/x\x00" +
		l + "filter.a.b.clean\ncat\x00" + l + "filter.clean\ncat\x00" + x + "filter.Up.smudge\x00" +
		l + "hook.h.event\npost-index-change\x00" + l + "hook.h.command\nx\x00" + l + "hook.solo\nx\x00" +
		"system\x00file:/etc/gitconfig\x00includeif.onbranch:x.path\n/x\x00command\x00command line:\x00core.pager\ncat\x00"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"file:/r/.git/config", "file:/r/.git/../x.cfg"}; !slices.Equal(c.origins, want) {
		t.Errorf("the repo's own config comes from %q, want %q", c.origins, want)
	}
	want := [][2]string{
		{"hook.glob.enabled", "false"}, {"hook.glob.event", ""}, {"hook.glob.command", ""},
		{"filter.a.b.clean", ""}, {"filter.a.b.smudge", ""}, {"filter.a.b.process", ""}, {"filter.a.b.required", "false"},
		{"filter.Up.clean", ""}, {"filter.Up.smudge", ""}, {"filter.Up.process", ""}, {"filter.Up.required", "false"},
		{"hook.h.enabled", "false"}, {"hook.h.event", ""}, {"hook.h.command", ""},
	}
	if !slices.Equal(c.off, want) {
		t.Errorf("overrides:\n%v\nwant:\n%v", c.off, want)
	}

	// The cap stops the read at the 257th name: 100,000 names once took seconds.
	var b strings.Builder
	for i := 0; i < 100000; i++ {
		fmt.Fprintf(&b, "local\x00file:/r/.git/config\x00filter.f%d.clean\ncat\x00", i)
	}
	big := []byte(b.String())
	start := time.Now()
	_, err = parseRepoConfig(big)
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" {
		t.Fatalf("100,000 filter names: want HS002, got %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("100,000 filter names took %s", d)
	}
	if n := testing.AllocsPerRun(1, func() { parseRepoConfig(big) }); n > 10000 {
		t.Fatalf("100,000 filter names: %.0f allocations; the read goes on past the cap", n)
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
	cmd.Dir = tr.root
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

	// Every row but HS_TEST_HOME runs the production build: in the hstest build HS_TEST_HOME
	// hides HOME, so a production home that read $HOME would pass there. The production build
	// reads the real user's ~/.gitconfig; accepted here.
	settings := []struct {
		name    string
		env     []string
		hs      string
		dir     string                    // -C for hs; "" is the repo root
		control func(env []string) string // "" when plain git shows the setting works
	}{
		{"GIT_DIR", []string{"GIT_DIR=" + filepath.Join(repoB, ".git")}, hsProd, "", func(env []string) string {
			if out := plainLsOthers(t, tr.root, env); !strings.Contains(out, "src/staged.js") {
				return "plain git did not read repo B's index:\n" + out
			}
			return ""
		}},
		{"HOME", []string{"HOME=" + poison, "XDG_CONFIG_HOME=" + filepath.Join(poison, ".config")}, hsProd, "", hidesJS(t, tr.root)},
		{"GIT_CONFIG_COUNT", []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.excludesFile", "GIT_CONFIG_VALUE_0=" + ignore}, hsProd, "", hidesJS(t, tr.root)},
		// Outside tests the ceiling is dropped: it could make hs think it is outside a repo.
		{"GIT_CEILING_DIRECTORIES", []string{"GIT_CEILING_DIRECTORIES=" + tr.root}, hsProd, filepath.Join(tr.root, "src"), func(env []string) string {
			if out := plainLsOthers(t, filepath.Join(tr.root, "src"), env); !strings.Contains(out, "not a git repository") {
				return "plain git from the subfolder still found the repo:\n" + out
			}
			return ""
		}},
		{"PATH", []string{"PATH=" + fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")}, hsProd, "", func(env []string) string {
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
		{"HS_TEST_HOME", []string{"HS_TEST_HOME=" + poison}, hsProd, "", func(env []string) string {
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
		var at []string
		if s.dir != "" {
			at = []string{"-C", s.dir}
		}
		if out, code := runHS(s.hs, tr.root, env, append(at, "check")...); code != 1 || !strings.Contains(out, "src/new.js") {
			t.Errorf("%s: hs check exit %d, want 1 with src/new.js reported:\n%s", s.name, code, out)
		}
		if out, code := runHS(s.hs, tr.root, env, append(at, "check", "--staged")...); code != 1 || !strings.Contains(out, "src/staged.js") {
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
	// The repo Go found, as the runner pins it: the person's GIT_DIR and GIT_WORK_TREE never pass.
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	dotGit, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	pin := &gitRepo{top: dir, gitDir: dir + "/.git", common: dir + "/.git", dotGit: dotGit}
	want := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "XDG_CONFIG_HOME=" + home + "/.config", "LC_ALL=C",
		"GIT_DIR=" + dir + "/.git", "GIT_WORK_TREE=" + dir,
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
		{"index.threads", "1"}, {"core.deltaBaseCacheLimit", "96m"},
		{"core.hooksPath", "/dev/null"},
	}
	want = append(want, "GIT_CONFIG_COUNT="+strconv.Itoa(len(overrides)))
	for i, o := range overrides {
		want = append(want, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, o[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, o[1]))
	}
	// The test binary prints the environment exactly as the runner hands it to the process.
	// /usr/bin/env would not do: macOS strips DYLD_* from what a SIP-protected binary sees.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := gitExec(exe, dir, pin, []string{"hs-print-env"}, []string{"env"}, gitConfig([]string{"status"}), "/x/.git/index")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("runner environment:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, kv := range gitEnviron(home, false, nil, "", nil) {
		if strings.HasPrefix(kv, "GIT_CEILING_DIRECTORIES=") {
			t.Fatal("a build without the hstest tag passes GIT_CEILING_DIRECTORIES")
		}
	}
	for _, kv := range gitEnviron("", true, nil, "", nil) {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") || strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=") {
			t.Fatal("an unknown home still sets HOME or XDG_CONFIG_HOME, or a call without a repo names one")
		}
	}
	if slices.Contains(gitConfig([]string{"rev-parse", "--git-path", "hooks"}), [2]string{"core.hooksPath", "/dev/null"}) {
		t.Fatal("rev-parse --git-path hooks must report the real hooks folder, without core.hooksPath=/dev/null")
	}
	// The core.hooksPath read is exempt too, exactly that call (spec 1b, check 6).
	if slices.Contains(gitConfig(hooksPathArgs), [2]string{"core.hooksPath", "/dev/null"}) {
		t.Fatal("the core.hooksPath read must see the real value, without core.hooksPath=/dev/null")
	}
	for _, args := range [][]string{{"config", "-z", "--get", "core.hooksPath"}, {"config", "-z", "--show-scope", "--get-all", "core.hooksPath"}, {"config", "--get", "core.worktree"}} {
		if !slices.Contains(gitConfig(args), [2]string{"core.hooksPath", "/dev/null"}) {
			t.Errorf("%q runs without core.hooksPath=/dev/null", args)
		}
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
	writeScript(t, filepath.Join(gitDir, "hooks", "pre-commit"), strings.TrimPrefix(preCommitScript(false), "#!/bin/sh\n"))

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
	bak := filepath.Join(gitDir, "index.bak") // a regular file in the git dir, with the wrong name
	putFile(t, bak, string(idx))
	// Through a link, a path with .. names another file than it seems to: these clean to the
	// real index, while git opens the other repo's.
	other := filepath.Join(tmp, "other")
	putFile(t, filepath.Join(other, ".git", "index"), string(idx))
	os.MkdirAll(filepath.Join(other, "sub"), 0o755)
	if err := os.Symlink(filepath.Join(other, "sub"), filepath.Join(tr.root, "link")); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(filepath.Join(tr.root, "link"))
	deep := filepath.Join(tmp, "x", "y")
	putFile(t, filepath.Join(tmp, "repo", ".git", "index"), string(idx)) // where deep/../../repo leads
	os.MkdirAll(deep, 0o755)
	evil := filepath.Join(filepath.Dir(tr.root), "evil")
	os.MkdirAll(evil, 0o755)
	if err := os.Symlink(deep, filepath.Join(evil, "l")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, dir, value string }{
		{"a file outside the git dir", tr.root, elsewhere},
		{"a link to the real index", tr.root, linkIndex},
		{"a FIFO named index.lock", tr.root, fifoIndex},
		{"../.git/index from a subfolder", filepath.Join(tr.root, "src"), "../.git/index"},
		{"index.bak in the git dir", tr.root, bak},
		{"link/../.git/index", tr.root, "link/../.git/index"},
		{"<evil>/l/../../repo/.git/index", tr.root, filepath.Join(evil, "l") + "/../../" + filepath.Base(tr.root) + "/.git/index"},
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
		{"diff", "--name-only", "sub/../../a", "sub/../../b"}, {"diff", "--name-only", "./a", "./b"}, {"diff", "HEAD"},
		{"cat-file", "HEAD"}, {"version", "HEAD"}, {"check-ignore", "--stdin"}, {"check-ignore", "-q", ".claude/settings.local.json"},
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
	// runGit sends cat-file to the batch reader anyway; the allow-list itself must refuse it too.
	for _, args := range [][]string{{"cat-file", "HEAD"}, {"cat-file", "--batch", "HEAD"}, {"config", "--show-scope", "x"}} {
		if err := gitAllowed(args); err == nil {
			t.Errorf("the allow-list passed %q", args)
		}
	}
	for _, args := range [][]string{
		{"rev-parse", "--verify", "-q", "@{u}"}, {"rev-parse", "--verify", "-q", "HEAD~1"}, {"rev-parse", "--verify", "-q", "origin/main"},
		{"rev-parse", "--verify", "-q", "a+b#c,d"}, {"status", "--porcelain", "--", "--output=x"},
		{"config", "--get-all", "remote.origin.url"}, repoConfigArgs, {"symbolic-ref", "--quiet", "HEAD"},
		{"log", "--format=%H", "main..HEAD"}, {"cat-file", "--batch"}, {"version"},
		{"check-ignore", "-q", "--", ".claude/settings.local.json"}, {"check-ignore", "-q", "--", ".hindsight/config.toml"},
	} {
		if err := gitAllowed(args); err != nil {
			t.Errorf("runner refused %q: %v", args, err)
		}
	}
	// check-ignore through the runner: exit 0 for an ignored path, 1 for one that is not, and neither file exists.
	putFile(t, filepath.Join(dir, ".git", "info", "exclude"), ".claude/settings.local.json\n")
	for p, want := range map[string]int{".claude/settings.local.json": 0, ".hindsight/config.toml": 1} {
		_, err := runGit(dir, "check-ignore", "-q", "--", p)
		if code := exitCode(err); err == nil && want != 0 || err != nil && code != want {
			t.Errorf("runner check-ignore -q -- %s: %v, want exit %d", p, err, want)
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
	putFile(t, filepath.Join(filepath.Dir(dir), "a"), "a\n") // where sub/../../a leads
	putFile(t, filepath.Join(filepath.Dir(dir), "b"), "b\n")
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	if names, _ := f.cmd(dir, "diff", "--name-only", "sub/../../a", "sub/../../b").Output(); len(names) == 0 {
		t.Error("positive control: plain git diff --name-only sub/../../a sub/../../b compared nothing outside the repo")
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
	if left := gitCwds(t, dir); !slices.ContainsFunc(left, func(l string) bool { return strings.HasPrefix(l, strconv.Itoa(plain.Process.Pid)+" ") }) {
		t.Errorf("gitCwds %v misses the waiting plain git %d, so it proves nothing below", left, plain.Process.Pid)
	}
	plain.Process.Kill()
	<-done

	// The deadline is HS002 naming the time git got, not a crash.
	stopped := func(err error, secs string) bool {
		var herr *HSError
		return errors.As(err, &herr) && herr.Code == "HS002" && strings.Contains(herr.Message, "git took longer than "+secs)
	}
	pids := countGitStarts(t)
	start := time.Now()
	if _, err := runGit(dir, "ls-files", "-z", "--others", "--exclude-standard"); !stopped(err, "10 s") {
		t.Fatalf("typed mode: %v, want HS002 git took longer than 10 s", err)
	}
	if d := time.Since(start); d > 11500*time.Millisecond {
		t.Fatalf("typed mode took %s", d)
	}
	setHookRun(true)
	start = time.Now()
	_, err := runGit(dir, "ls-files", "-z", "--others", "--exclude-standard")
	setHookRun(false)
	if herr := (*HSError)(nil); !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "the hook's 2 s for git ran out") {
		t.Fatalf("hook mode: %v, want HS002 the hook's 2 s for git ran out", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("hook mode took %s", d)
	}
	if len(*pids) < 2 {
		t.Fatalf("%d git processes started, want the FIFO call in both modes: a refusal must not pass this test", len(*pids))
	}
	for _, pid := range *pids {
		if !processGone(pid) {
			t.Errorf("git process %d is still there", pid)
		}
	}
	if left := gitCwds(t, dir); len(left) > 0 {
		killFound(left)
		t.Errorf("a git process still runs in the fixture: %v", left)
	}

	// SIGTERM first: a git that holds index.lock removes it before the deadline kill.
	useGitCandidates(t, fakeGit(t, `trap 'rm -f .git/index.lock; exit 143' TERM
touch .git/index.lock .git/started
while :; do sleep 0.1; done`))
	lockRepo := fakeRepo(t)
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

// A real hook run: its repo's .git/config includes a FIFO, so the first call hangs. The hook
// still exits 0 within Codex's 3 s clamp.
func TestHookRunReturnsInTime(t *testing.T) {
	f := newFixture(t)
	// Built by plain git only: an in-process hs call would leave the first call's answer cached.
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n", ".hindsight/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n"})
	fifo := filepath.Join(t.TempDir(), "config.fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, ".git", "config")
	old, _ := os.ReadFile(cfg)
	putFile(t, cfg, string(old)+"[include]\n\tpath = "+fifo+"\n") // last: plain git would hang from here
	in := filepath.Join(t.TempDir(), "in.json")
	putFile(t, in, `{"cwd":"`+dir+`","tool_name":"Bash","tool_input":{"command":"ls"}}`)
	stdin, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	oldStdin := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = oldStdin }()
	pids := countGitStarts(t)
	start := time.Now()
	var out, errb bytes.Buffer
	code := run([]string{"hook", "claude-code", "pre-tool-use"}, &out, &errb)
	if d := time.Since(start); code != 0 || d > 3*time.Second || len(*pids) == 0 {
		t.Fatalf("hook run: exit %d after %s and %d git processes, want 0 within 3 s after git ran\n%s%s", code, d, len(*pids), out.String(), errb.String())
	}
	if left := gitCwds(t, dir); len(left) > 0 {
		killFound(left)
		t.Errorf("a git process still runs in the repo: %v", left)
	}
}

// The hook budget is for all git calls together, not per call, and a git that ignores SIGTERM
// is still killed after WaitDelay.
func TestHookBudgetIsShared(t *testing.T) {
	// Each call fits the 2 s alone, with room for the first call's git checks on a busy machine;
	// two do not. git is found first: its lookup runs with the hook's clock paused, outside the 2 s.
	useGitCandidates(t, fakeGit(t, "exec sleep 1.2"))
	if _, err := gitBinary(); err != nil {
		t.Fatal(err)
	}
	dir := fakeRepo(t)
	setHookRun(true)
	start := time.Now()
	_, err1 := runGit(dir, "status", "--porcelain")
	_, err2 := runGit(dir, "status", "--porcelain")
	d := time.Since(start)
	setHookRun(false)
	if err1 != nil || err2 == nil || d > 2600*time.Millisecond {
		t.Fatalf("two 1.2 s calls in one hook run: first %v, second %v, after %s; want the second to fail within 2.6 s", err1, err2, d)
	}

	useGitCandidates(t, fakeGit(t, "trap '' TERM\nwhile :; do sleep 0.1; done"))
	if _, err := gitBinary(); err != nil {
		t.Fatal(err)
	}
	dir = fakeRepo(t)
	pids := countGitStarts(t)
	setHookRun(true)
	start = time.Now()
	_, err := runGit(dir, "status", "--porcelain")
	d = time.Since(start)
	setHookRun(false)
	if err == nil || d > hookGitBudget+500*time.Millisecond+500*time.Millisecond {
		t.Fatalf("a git that ignores SIGTERM: %v after %s", err, d)
	}
	if len(*pids) == 0 {
		t.Fatal("no git process started: a refusal must not pass this test")
	}
	time.Sleep(200 * time.Millisecond) // the last sleep 0.1 of its loop
	for _, pid := range *pids {
		if !processGone(pid) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("git process %d is still there", pid)
		}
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
	// About 1 MB: far more than a pipe buffer, so git is still writing when the cap is reached.
	blobRepo := filepath.Join(tmp, "blob")
	f.repo(blobRepo, map[string]string{"big.txt": strings.Repeat("x", 1<<20)})
	tree, err := indexTree(blobRepo, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()

	old := gitOutCap
	gitOutCap = 1024
	defer func() { gitOutCap = old }()
	pids := countGitStarts(t)
	// A call over the cap is HS002 naming the cap; the batch reader skips an object over it.
	within := func(what string, fn func() error) {
		t.Helper()
		start := time.Now()
		err := fn()
		var herr *HSError
		if what == "batch reader" && !errors.Is(err, errObjectTooBig) ||
			what != "batch reader" && (!errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "git output passed 1 KB")) {
			t.Errorf("%s over the cap: %v", what, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s over the cap took %s", what, d)
		}
	}
	within("ls-files", func() error { _, err := runGit(listRepo, "ls-files", "-z"); return err })
	within("batch reader", func() error { _, err := tree.Read("big.txt"); return err })
	// A git whose output never ends.
	useGitCandidates(t, fakeGit(t, "exec yes"))
	before := len(*pids)
	within("endless output", func() error { _, err := runGit(fakeRepo(t), "ls-files", "-z"); return err })
	if len(*pids) < before+2 { // the first call, then ls-files
		t.Fatal("the endless output call started no git process: a refusal must not pass this test")
	}
	for _, pid := range *pids {
		if !processGone(pid) {
			t.Errorf("git process %d is still there", pid)
		}
	}
}

// The calls that print a line or a few stop at 64 KB; the same output passes a call capped at
// 64 MB.
func TestSmallOutputCap(t *testing.T) {
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0"; exit 0;;
rev-parse) [ "$2" = --show-toplevel ] && { echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR"; exit 0; };;
config) [ "$2" = --list ] && exit 0; [ "$2" = --get ] || exit 1;;
esac
/usr/bin/yes a | /usr/bin/head -c 100000`))
	dir := fakeRepo(t)
	want := "git output passed 64 KB"
	for _, args := range [][]string{{"rev-parse", "--verify", "-q", "HEAD"}, {"config", "--get", "user.email"}} {
		if _, err := runGit(dir, args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("git %v printing 100 KB: %v, want %q", args, err, want)
		}
	}
	if out, err := runGit(dir, "ls-files", "-z"); err != nil || len(out) != 100000 {
		t.Errorf("git ls-files printing 100 KB: %d bytes, %v", len(out), err)
	}
}

// --- 9. Binary ---

func TestGitBinarySearch(t *testing.T) {
	tmp := trustedDir(t)
	good := writeScript(t, filepath.Join(tmp, "good", "git"), `echo "git version 2.54.0"`)
	old := writeScript(t, filepath.Join(tmp, "old", "git"), `echo "git version 2.30.9"`)
	silent := writeScript(t, filepath.Join(tmp, "silent", "git"), "exit 0")
	anyone := writeScript(t, filepath.Join(tmp, "anyone", "git"), `echo "git version 2.54.0"`)
	os.Chmod(anyone, 0o777)
	group := writeScript(t, filepath.Join(tmp, "group", "git"), `echo "git version 2.54.0"`)
	os.Chmod(filepath.Dir(group), 0o775)
	// A new folder takes its parent's group; the case needs one that may not write.
	if fi, _ := os.Stat(filepath.Dir(group)); groupMayWrite(fi.Sys().(*syscall.Stat_t).Gid, runtime.GOOS) {
		gid := os.Getgid()
		if groupMayWrite(uint32(gid), runtime.GOOS) && os.Geteuid() == 0 {
			gid = 1 // root may give the folder any group, and 1 is neither wheel nor admin
		}
		if groupMayWrite(uint32(gid), runtime.GOOS) {
			t.Fatalf("both the folder's group and yours (%d) are wheel or admin, so the group case cannot be built", gid)
		} else if err := os.Chown(filepath.Dir(group), -1, gid); err != nil {
			t.Fatal(err)
		}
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
	// Group admin is 80 on macOS only; elsewhere 80 is an ordinary group that may not write.
	for _, c := range []struct {
		gid  uint32
		goos string
		ok   bool
	}{{0, "linux", true}, {0, "darwin", true}, {80, "darwin", true}, {80, "linux", false}, {20, "darwin", false}} {
		if groupMayWrite(c.gid, c.goos) != c.ok {
			t.Errorf("groupMayWrite(%d, %s) = %v", c.gid, c.goos, !c.ok)
		}
	}
}

// --- 10. No other process starts: processguard_test.go ---

// --- findings of the code reviews of the runner ---

// Check 1 of piece 1c: a replay runs no code the repo chose. A worktree's git dir is
// .git/worktrees/<id>, so an includeIf on it, here in a file inside the git dir, adds a smudge
// and a process filter that a checkout runs, and core.hooksPath a post-checkout hook. Plain git
// worktree add runs them; the replay of hs learn (refused before piece 1c) runs none, and its
// command reads every file as the commit stores it.
func TestReplayRunsNoRepoCode(t *testing.T) {
	cond := "gitdir" + ":**/worktrees/**"
	for _, how := range []string{"direct", "via-include"} {
		tr := newTestRepo(t)
		tr.init("claude-code")
		tmp := t.TempDir()
		markers := filepath.Join(tmp, "markers")
		os.MkdirAll(markers, 0o755)
		smudge := writeScript(t, filepath.Join(tmp, "smudge"), "touch '"+markers+"/smudge'\ncat >/dev/null\necho smudged")
		process := writeScript(t, filepath.Join(tmp, "process"), "touch '"+markers+"/process'")
		writeScript(t, filepath.Join(tmp, "hooks", "post-checkout"), "touch '"+markers+"/post-checkout'")
		gitDir := filepath.Join(tr.root, ".git")
		wtOnly := filepath.Join(gitDir, "wt-only.gitconfig") // in the git dir: an include from outside it is refused first
		putFile(t, wtOnly, "[filter \"x\"]\n\tsmudge = "+smudge+"\n\tprocess = "+process+"\n")
		if how == "direct" {
			tr.git("config", "includeIf."+cond+".path", wtOnly)
		} else {
			putFile(t, filepath.Join(gitDir, "inc.gitconfig"), "[includeIf \""+cond+"\"]\n\tpath = "+wtOnly+"\n")
			tr.git("config", "include.path", filepath.Join(gitDir, "inc.gitconfig"))
		}
		tr.git("config", "core.hooksPath", filepath.Join(tmp, "hooks"))
		tr.write(".gitattributes", "* filter=x\n")
		tr.write("a.txt", "bad\n")
		tr.git("add", "-A")
		tr.git("commit", "-qm", "bad a")
		tr.write("a.txt", "good\n")
		tr.git("add", "-A")
		tr.git("commit", "-qm", "fix a")
		fix := tr.git("rev-parse", "HEAD")
		ran := func() []string {
			ents, _ := os.ReadDir(markers)
			var names []string
			for _, e := range ents {
				names = append(names, e.Name())
				os.Remove(filepath.Join(markers, e.Name()))
			}
			return names
		}

		// Positive control: plain git runs each. The process stub cannot talk to git, so that
		// checkout stops; without it, the smudge filter and the hook run.
		control := func(want ...string) {
			wt := filepath.Join(tmp, "control")
			out, _ := exec.Command("git", "-C", tr.root, "worktree", "add", "--detach", "-q", wt, fix+"^").CombinedOutput()
			exec.Command("git", "-C", tr.root, "worktree", "remove", "--force", wt).Run()
			tr.git("worktree", "prune")
			if got := ran(); !slices.Equal(got, want) {
				t.Fatalf("%s: positive control: plain git worktree add ran %q, want %q:\n%s", how, got, want, out)
			}
		}
		control("process")
		tr.git("config", "--file", wtOnly, "--unset", "filter.x.process")
		control("post-checkout", "smudge")
		tr.git("config", "--file", wtOnly, "filter.x.process", process)

		fills := t.TempDir()
		t.Setenv("TMPDIR", fills)
		seen := filepath.Join(tmp, "seen")
		var out, errb bytes.Buffer
		code := run([]string{"-C", tr.root, "--no-input", "learn", "--from-commit", fix, "--rule", "A is good.", "--yes",
			"--check", "command:cat a.txt .gitattributes >> '" + seen + "'; test \"$(cat a.txt)\" = good"}, &out, &errb)
		if got := ran(); len(got) > 0 {
			t.Errorf("%s: the replay ran %q", how, got)
		}
		if code != 0 {
			t.Errorf("%s: hs learn exited %d:\n%s%s", how, code, out.String(), errb.String())
		}
		// before the fix, the fix and HEAD
		if b, _ := os.ReadFile(seen); string(b) != "bad\n* filter=x\n"+strings.Repeat("good\n* filter=x\n", 2) {
			t.Errorf("%s: the replay's command read %q, not the files as stored", how, b)
		}
		if ents, _ := os.ReadDir(fills); len(ents) > 0 {
			t.Errorf("%s: the replay left %v in TMPDIR", how, ents)
		}
	}
}

// After a replay's line comes what its fills left out: how many of each kind, each path once
// however many command checks fill that commit, the first 5 escaped, also after a replay line that
// fails the proof (before the fix or after it). --json lists them raw on that replay, each commit
// as git's shortest unique id of at least 7 characters (or its first 7 when git cannot say), HEAD's
// too, and HEAD is read once: a commit landing during its replay changes neither its files nor its label.
func TestReplayNotesWhatItSkipped(t *testing.T) {
	old := fillMaxFile
	t.Cleanup(func() { fillMaxFile = old })
	fillMaxFile = 32 << 10
	tr := newTestRepo(t)
	tr.init("claude-code")
	t.Setenv("TMPDIR", t.TempDir())
	big := strings.Repeat("x", 40<<10)
	skipped := []skippedFile{{"bi\ng.bin", "file over 50 MB"}, {"big1.bin", "file over 50 MB"}, {"big2.bin", "file over 50 MB"},
		{"big3.bin", "file over 50 MB"}, {"abs", "link that was refused"}, {"fx/HEAD", "HEAD file of a repo-shaped folder"},
		{".hg/hgrc", ".hg file"}, {".hg/store/x", ".hg file"}}
	for _, s := range skipped {
		switch s.Reason {
		case ".hg file":
			tr.write(s.Path, "[hooks]\n")
		case "link that was refused":
			if err := os.Symlink("/etc/passwd", filepath.Join(tr.root, s.Path)); err != nil {
				t.Fatal(err)
			}
		case "HEAD file of a repo-shaped folder":
			tr.write(s.Path, "ref: refs/heads/main\n")
			tr.write("fx/config", "[core]\n")
		default:
			tr.write(s.Path, big)
		}
	}
	tr.write("a.txt", "bad\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "bad a")
	kept := skipped[len(skipped)-1:] // the fix keeps .hg/store/x
	for _, s := range skipped[:len(skipped)-1] {
		os.Remove(filepath.Join(tr.root, s.Path))
	}
	tr.write("a.txt", "good\n")
	tr.git("add", "-A")
	fix := ambiguousCommit(t, tr, "fix a")
	label := func(rev string) string { return tr.git("rev-parse", "--short=7", rev) }
	if len(label(fix)) == 7 {
		t.Fatalf("positive control: git names the fix %s, which no other object shares", label(fix))
	}
	beforeNote := "              Skipped in the replay: 4 files over 50 MB, 1 link that was refused, 1 HEAD file of a repo-shaped folder, 2 .hg files · bi\\ng.bin, big1.bin, big2.bin, big3.bin, abs"
	fixNote := "              Skipped in the replay: 1 .hg file · .hg/store/x"
	// noteAfter fails the test unless the line after the one holding mark is note.
	noteAfter := func(how, se, mark, note string) {
		t.Helper()
		lines := strings.Split(se, "\n")
		i := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, mark) })
		if i < 0 || i+1 == len(lines) || lines[i+1] != note {
			t.Errorf("%s: want the line after %q to be\n%q\ngot:\n%s", how, mark, note, se)
		}
	}
	learn := func(code int, rule, command string) string {
		_, se := tr.hs(code, "learn", "--from-commit", fix, "--rule", rule, "--yes", "--check", "command:"+command, "--check", "command:true")
		return se
	}

	se := learn(0, "A is good.", "test \"$(cat a.txt)\" = good")
	noteAfter("hs learn", se, "check fails, as it should", beforeNote)
	noteAfter("hs learn", se, fmt.Sprintf("%-9s check passes", short(fix)), fixNote)
	noteAfter("hs learn", se, "HEAD      check passes", fixNote)
	if n := strings.Count(se, "Skipped in the replay"); n != 3 {
		t.Errorf("hs learn: %d skip notes, want one per replay:\n%s", n, se)
	}
	se = learn(1, "A is checked before.", "true")
	noteAfter("a check that passes before the fix", se, "check passes, but it must fail here", beforeNote)
	se = learn(1, "A is checked after.", "false")
	noteAfter("a check that also fails on the fix", se, "check fails, as it should", beforeNote)
	noteAfter("a check that also fails on the fix", se, "check fails, but it must pass here", fixNote)

	os.Remove(filepath.Join(tr.root, ".hg", "store", "x"))
	tr.write("later.txt", "later\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "later")
	head := tr.git("rev-parse", "HEAD")
	// HEAD moves on once HEAD's first fill exists: the replays before and after the fix took two fills each.
	fills := map[*fill]bool{}
	limitSeam(t, &fillStepSeam, func(f *fill) {
		if fills[f] {
			return
		}
		if fills[f] = true; len(fills) == 5 {
			tr.write(".hg/late", "[hooks]\n")
			tr.git("add", "-A")
			tr.git("commit", "-qm", "late")
		}
	})
	replays := func() ([]replayed, string) {
		t.Helper()
		so, se := tr.hs(0, "--json", "lessons", "verify", "L-001")
		var doc struct{ Data struct{ Replays []replayed } }
		if err := json.Unmarshal([]byte(so), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Data.Replays, se
	}
	got, se := replays()
	wantJSON := []replayed{{label(fix + "^"), skipped}, {label(fix), kept}, {label(head), []skippedFile{}}}
	if !reflect.DeepEqual(got, wantJSON) || strings.Contains(se, "Skipped in the replay") {
		t.Errorf("hs lessons verify --json: replays %+v, want %+v; stderr:\n%s", got, wantJSON, se)
	}
	if len(fills) != 6 {
		t.Errorf("hs lessons verify made %d fills, want 6", len(fills))
	}
	// A git that cannot name the commits: their first 7 hex, never an empty commit.
	realGit, err := gitBinary()
	if err != nil {
		t.Fatal(err)
	}
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"),
		`[ "$1" = rev-parse ] && [ "$2" = --short=7 ] && exit 128
exec '`+realGit+`' "$@"`))
	late := tr.git("rev-parse", "HEAD")
	got, se = replays()
	wantJSON = []replayed{{short(tr.git("rev-parse", fix+"^")), skipped}, {short(fix), kept}, {short(late), []skippedFile{{".hg/late", ".hg file"}}}}
	if !reflect.DeepEqual(got, wantJSON) {
		t.Errorf("hs lessons verify --json with no short ids: replays %+v, want %+v; stderr:\n%s", got, wantJSON, se)
	}
}

// ambiguousCommit commits the index on HEAD with subject, its id sharing its first 7 hex with a
// blob it also writes, so git names it with 8 or more: a label cut to 7 would name two objects.
func ambiguousCommit(t *testing.T, tr *testRepo, subject string) string {
	t.Helper()
	id := func(kind, body string) string {
		return fmt.Sprintf("%x", sha1.Sum([]byte(kind+" "+strconv.Itoa(len(body))+"\x00"+body)))
	}
	blobs := map[string]string{}
	for i := range 1 << 16 {
		b := "blob " + strconv.Itoa(i) + "\n"
		blobs[id("blob", b)[:7]] = b
	}
	write := func(kind, body string) string {
		cmd := exec.Command("git", "-C", tr.root, "hash-object", "-t", kind, "-w", "--stdin")
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.Output()
		if got := strings.TrimSpace(string(out)); err != nil || got != id(kind, body) {
			t.Fatalf("git hash-object -t %s: %q (%v), want %s", kind, got, err, id(kind, body))
		}
		return id(kind, body)
	}
	who := "Alex <alex@example.com> 1700000000 +0000"
	head := "tree " + tr.git("write-tree") + "\nparent " + tr.git("rev-parse", "HEAD") + "\nauthor " + who + "\ncommitter " + who + "\n\n" + subject + "\n\n"
	for n := range 1 << 24 { // about 4096 tries find one
		c := head + strconv.Itoa(n) + "\n"
		if b, ok := blobs[id("commit", c)[:7]]; ok {
			write("blob", b)
			sha := write("commit", c)
			tr.git("update-ref", "HEAD", sha)
			return sha
		}
	}
	t.Fatal("no commit id shares its first 7 hex with a blob")
	return ""
}

// A replay that cannot run keeps its own error: a fill's HSError with its code and Fix, a grep
// that reads a blob the clone lacks is HS012 naming the file, and a git failure no fill rule
// sorts, in the list commitTree makes for every check kind or in a grep's read, is shown escaped
// with its own Why. None gets cantRunErr's Fix about the check's tool. A draft keeps that Fix too:
// hs learn's then ends with "then hs lessons verify <id>". A check whose command is missing or
// times out keeps the tool's Fix, in hs learn's draft and in its verify.
func TestReplayErrorsKeepTheirOwnFix(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.txt", "bad\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "bad a")
	tr.write("a.txt", "good\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "fix a")
	fix := tr.git("rev-parse", "HEAD")
	colon := filepath.Join(t.TempDir(), "a:b")
	os.Mkdir(colon, 0o700)
	t.Setenv("TMPDIR", colon)
	_, se := tr.hs(1, "learn", "--from-commit", fix, "--rule", "A is good.", "--yes", "--check", "command:test \"$(cat a.txt)\" = good")
	if !strings.Contains(se, "The replay could not fill its files: the temp folder's path holds a \":\"") ||
		!strings.Contains(se, "› Saved as draft L-001. Drafts stay out of rules files and never block.\n› Set TMPDIR to a folder whose path has no \":\", then hs lessons verify L-001\n") ||
		!strings.Contains(se, "HS015") || strings.Contains(se, "Install the tool") {
		t.Errorf("a fill's HS015: want its own Fix after the draft line, then the verify:\n%s", se)
	}
	_, se = tr.hs(1, "lessons", "verify", "L-001")
	if !strings.Contains(se, "› Set TMPDIR to a folder whose path has no \":\"\n") || strings.Contains(se, "stays a draft") || strings.Contains(se, "Install the tool") {
		t.Errorf("a draft's verify that cannot fill: want the fill's own Fix:\n%s", se)
	}
	t.Setenv("TMPDIR", t.TempDir())
	// A command that is not found or times out is not a replay error: the draft keeps the tool's Fix, then the verify.
	_, se = tr.hs(1, "learn", "--from-commit", fix, "--rule", "A is fine.", "--yes", "--check", "command:exit 127")
	if !strings.Contains(se, "L-002 could not run its check") || !strings.Contains(se, "› "+toolFix+", then hs lessons verify L-002\n") ||
		strings.Contains(se, "Fix the check") {
		t.Errorf("hs learn with a check that cannot run: want the tool's Fix, then the verify:\n%s", se)
	}
	_, se = tr.hs(1, "lessons", "verify", "L-002")
	if !strings.Contains(se, "› "+toolFix+"\n") || strings.Contains(se, "stays a draft") {
		t.Errorf("a draft's verify with a check that cannot run: want the tool's Fix:\n%s", se)
	}
	_, se = tr.hs(1, "learn", "--from-commit", fix, "--rule", "A is slow.", "--yes", "--check", "command:sleep 10") // timeout_ms = 3000
	if !strings.Contains(se, "ran past its 3.0s timeout") || !strings.Contains(se, "› "+toolFix+", then hs lessons verify L-003\n") ||
		strings.Contains(se, "Fix the check") {
		t.Errorf("hs learn with a check that times out: want the tool's Fix, then the verify:\n%s", se)
	}

	// A commit whose tree names a blob this clone does not have, read by a grep check.
	gitIn := func(stdin string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", tr.root}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	gone := gitIn("never written\n", "hash-object", "--stdin")
	bad := gitIn("", "commit-tree", gitIn("100644 blob "+gone+"\tgo\x1bne.js\n", "mktree", "--missing"), "-p", "HEAD", "-m", "bad")
	fixed := gitIn("", "commit-tree", "HEAD^{tree}", "-p", bad, "-m", "fixed")
	_, se = tr.hs(2, "learn", "--from-commit", fixed, "--rule", "No x.", "--yes", "--check", "grep:x")
	if !strings.Contains(se, `A file of this commit is not in this clone: go\x1bne.js`) || !strings.Contains(se, "› Re-clone the repo from a source you trust, then hs lessons verify L-004\n") ||
		!strings.Contains(se, "HS012") || strings.Contains(se, "\x1b") || strings.Contains(se, "Install the tool") {
		t.Errorf("a grep that reads a blob the clone lacks: want HS012 naming it, escaped:\n%s", se)
	}
	// A fix commit git cannot list, through a grep check: commitTree comes before every check kind, so no kind is the way out.
	raw, err := hex.DecodeString(gitIn("x\n", "hash-object", "-w", "--stdin"))
	if err != nil {
		t.Fatal(err)
	}
	unlisted := gitIn("", "commit-tree", gitIn("40000 d\x00"+string(raw), "hash-object", "-t", "tree", "--literally", "-w", "--stdin"), "-p", fix+"^", "-m", "unlisted")
	_, se = tr.hs(3, "learn", "--from-commit", unlisted, "--rule", "No bad.", "--yes", "--check", "grep:bad")
	if !strings.Contains(se, "Hindsight does not replay this commit: git cannot list its files: error: Object ") ||
		!strings.Contains(se, "git cannot list this commit's files, so no check can read them.") ||
		!strings.Contains(se, "› Pick another fix commit, or archive the lesson, then hs lessons verify L-005\n") || strings.Contains(se, "Use a grep or file-absent check") {
		t.Errorf("a grep replay of a commit git cannot list: want HS002 with the list's own Why and Fix:\n%s", se)
	}

	// A git failure no fill rule sorts: escaped, and never the Fix about the check's tool.
	e := replayErr(errors.New("git ls-tree: exit status 128: fatal: bad \x1b[2J\nname"))
	if e.Code != "HS015" || e.Message != `The replay could not fill its files: git failed: git ls-tree: exit status 128: fatal: bad \x1b[2J\nname` ||
		e.Why != "git failed while reading this commit from the clone." ||
		slices.ContainsFunc(e.Fix, func(s string) bool { return strings.Contains(s, "Install the tool") }) {
		t.Errorf("an unsorted git failure: %#v", e)
	}
	// The same through hs: a git whose ls-tree -l fails with words no rule sorts.
	realGit, err := gitBinary()
	if err != nil {
		t.Fatal(err)
	}
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"),
		`if [ "$1" = ls-tree ]; then for a; do [ "$a" = -l ] && { printf 'fatal: odd \033[2J\nthing\n' >&2; exit 128; }; done; fi
exec '`+realGit+`' "$@"`))
	_, se = tr.hs(1, "learn", "--from-commit", fix, "--rule", "A is odd.", "--yes", "--check", "command:true")
	if !strings.Contains(se, "The replay could not fill its files: git failed: git ls-tree -r -z -l --full-tree ") || !strings.Contains(se, `fatal: odd \x1b[2J thing`) ||
		!strings.Contains(se, "git failed while reading this commit from the clone.") ||
		!strings.Contains(se, "re-clone the repo from a source you trust, then hs lessons verify L-006\n") ||
		!strings.Contains(se, "HS015") || strings.Contains(se, "\x1b") || strings.Contains(se, "Install the tool") {
		t.Errorf("an unsorted git failure through hs learn: want HS015 with git's words escaped and its own Why and Fix:\n%s", se)
	}
	// The same in commitTree's list, which has no -l and comes before every check kind.
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"),
		`if [ "$1" = ls-tree ]; then l=; for a; do [ "$a" = -l ] && l=1; done; [ -z "$l" ] && { printf 'fatal: odd \033[2J\nlist\n' >&2; exit 128; }; fi
exec '`+realGit+`' "$@"`))
	_, se = tr.hs(1, "learn", "--from-commit", fix, "--rule", "A is listed.", "--yes", "--check", "grep:bad")
	if !strings.Contains(se, "The replay could not fill its files: git failed: git ls-tree -r -z --full-tree ") || !strings.Contains(se, `fatal: odd \x1b[2J list`) ||
		!strings.Contains(se, "git failed while reading this commit from the clone.") || !strings.Contains(se, "then hs lessons verify L-007\n") ||
		!strings.Contains(se, "HS015") || strings.Contains(se, "\x1b") || strings.Contains(se, "Install the tool") {
		t.Errorf("an unsorted failure of commitTree's list: want HS015 git failed with its own Why and Fix:\n%s", se)
	}
	// A grep's read that fails without an HSError (an answer for another object): a git failure too, not the check's tool.
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"),
		`if [ "$1" = cat-file ]; then while read -r l; do echo `+strings.Repeat("0", 40)+` blob 1; echo x; done; exit 0; fi
exec '`+realGit+`' "$@"`))
	_, se = tr.hs(1, "learn", "--from-commit", fix, "--rule", "A is read.", "--yes", "--check", "grep:bad")
	if !strings.Contains(se, "The replay could not fill its files: git failed: cannot read ") || !strings.Contains(se, "cat-file: "+strings.Repeat("0", 40)+" blob 1") ||
		!strings.Contains(se, "git failed while reading this commit from the clone.") || !strings.Contains(se, "then hs lessons verify L-008\n") ||
		strings.Contains(se, "could not run its check") || strings.Contains(se, "Install the tool") {
		t.Errorf("a grep read out of step: want HS015 git failed with its own Why and Fix:\n%s", se)
	}
	own := fillMissing("x")
	if e := replayErr(fmt.Errorf("wrapped: %w", own)); e.Code != "HS012" || e.Message != own.Message || !slices.Equal(e.Fix, own.Fix) {
		t.Errorf("a fill's own error: %#v, want %#v", e, own)
	}
}

// Checks 9 and 2: commitTree's ls-tree fails before any fill in a --filter=tree:0 clone, on a tree
// holding an empty name, past core.maxTreeDepth and past the entry cap; evalAt sorts it
// like listTree does: HS012 with the re-clone Fix, or HS002, never cantRunErr's Fix about the check's tool.
func TestReplayListErrorsAreSorted(t *testing.T) {
	r := newE2ERepo(t, 3000, nil)
	r.git("config", "uploadpack.allowFilter", "true")
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", "--filter=tree:0", "file://"+r.root, clone).CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	cr := &testRepo{t: t, root: clone, home: r.home}
	if got := cr.git("config", "remote.origin.partialclonefilter"); got != "tree:0" {
		t.Fatalf("the clone's filter is %q: the clone is not partial", got)
	}
	_, se := cr.hs(2, r.learn(`test "$(cat a.txt)" = good`)...)
	if (!strings.Contains(se, "A file of this commit is not in this clone: the commit or its top folder") && !strings.Contains(se, "a git object this clone does not hold ")) || !strings.Contains(se, "HS012") ||
		!strings.Contains(se, "› Re-clone the repo from a source you trust, then hs lessons verify L-001\n") || strings.Contains(se, "Install the tool") {
		t.Errorf("hs learn in a tree:0 clone: want HS012 with the re-clone Fix:\n%s", se)
	}

	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	empty := f.commitOf(dir, tfile{"", "100644", "x"})
	checks := []Check{{Command: "true"}}
	if _, err := runGit(dir, "ls-tree", "-r", "-z", "--full-tree", empty); err == nil {
		t.Log("skipped the empty name: this git lists it, and the name rule refuses it in the fill")
	} else {
		_, err := evalAt(&Repo{Root: dir}, &Lesson{ID: "L-001"}, checks, empty)
		isHS(t, "a tree holding an empty name", err, "HS002", refused+"git cannot list its files: fatal: empty filename in tree entry")
	}
	// git's depth stop gets the list's Why and keeps its own Fix, which holds for every check kind
	if gitAtLeast(t, f, 2, 46) {
		deep := f.commitOf(dir, tfile{"d/d/d/d/d/x", "100644", "x"})
		f.git(dir, "config", "core.maxTreeDepth", "3")
		_, err := evalAt(&Repo{Root: dir}, &Lesson{ID: "L-001"}, checks, deep)
		isHS(t, "a tree past core.maxTreeDepth", err, "HS002", refused+"a path in this commit is deeper than git's core.maxTreeDepth allows")
		var herr *HSError
		if errors.As(err, &herr) && (herr.Why != "git cannot list this commit's files, so no check can read them." ||
			!slices.Equal(herr.Fix, []string{"Find the setting with git config --show-origin core.maxTreeDepth"})) {
			t.Errorf("a tree past core.maxTreeDepth: Why %q, Fix %q", herr.Why, herr.Fix)
		}
		f.git(dir, "config", "--unset", "core.maxTreeDepth")
	} else {
		t.Log("skipped the core.maxTreeDepth case: git 2.46 brought that setting, and this git is older")
	}
	var many []tfile
	for i := range 40 {
		many = append(many, tfile{fmt.Sprintf("f%02d", i), "100644", "x"})
	}
	rev := f.commitOf(dir, many...)
	limitSeam(t, &listMaxEntries, 39)
	_, err := evalAt(&Repo{Root: dir}, &Lesson{ID: "L-001"}, checks, rev)
	isHS(t, "a list past the entry cap", err, "HS002", refused+"its list of files has more than 39 entries")
}

// The fix needs its parent: hs learn of a root commit, hs lessons verify --commit of one, and hs
// lessons verify of a lesson whose fix is the last commit a shallow clone holds are HS012 "has no
// parent to compare with" (the shallow one with the fetch Fix), never git's words about <sha>^.
func TestReplayNeedsTheFixParent(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	t.Setenv("TMPDIR", t.TempDir())
	root := tr.git("rev-parse", "HEAD")
	tr.write("a.txt", "bad\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "bad a")
	tr.write("a.txt", "good\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "fix a")
	fix := tr.git("rev-parse", "HEAD")
	noParent := func(how, se, sha, why, fix string) {
		t.Helper()
		if !strings.Contains(se, "✗ "+short(sha)+" has no parent to compare with\n  "+why+"\n› "+fix+"\n  HS012") || strings.Contains(se, "Not a valid object name") {
			t.Errorf("%s: want HS012 with no parent, %q and %q:\n%s", how, why, fix, se)
		}
	}
	_, se := tr.hs(2, "learn", "--from-commit", root, "--rule", "No bad.", "--yes", "--check", "grep:bad")
	noParent("hs learn of the root commit", se, root, "Verification needs the commit before the fix.", "Pick the commit that fixed the mistake")
	tr.hs(0, "learn", "--from-commit", fix, "--rule", "No bad.", "--yes", "--check", "grep:bad")
	_, se = tr.hs(2, "lessons", "verify", "L-001", "--commit", root)
	noParent("hs lessons verify --commit of the root commit", se, root, "Verification needs the commit before the fix.", "Pick the commit that fixed the mistake")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "lesson")
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", "--depth", "2", "file://"+tr.root, clone).CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	cr := &testRepo{t: t, root: clone, home: tr.home}
	if cr.git("rev-parse", "--is-shallow-repository") != "true" || cr.git("rev-parse", "HEAD^") != fix {
		t.Fatal("positive control: the clone is not shallow at the fix")
	}
	_, se = cr.hs(2, "lessons", "verify", "L-001")
	noParent("hs lessons verify in a clone that ends at the fix", se, fix,
		"Verification needs the commit before the fix, and the checkout is shallow, so it is missing.", "Run git fetch --unshallow; in CI set fetch-depth: 0")
}

// A panic in a command check once its fill exists still removes the fill: main recovers panics,
// so evalAt's deferred done is what removes it.
func TestReplayPanicRemovesTheFill(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	rev := f.commitOf(dir, tfile{"a.txt", "100644", "a"})
	_, tmp := fillBox(t)
	made := false
	limitSeam(t, &fillStepSeam, func(*fill) { made = true })
	func() {
		defer func() {
			if recover() == nil {
				t.Error("evalAt with a nil lesson did not panic")
			}
		}()
		evalAt(&Repo{Root: dir}, nil, []Check{{Command: "true"}}, rev) // the nil lesson panics in evalCheck
	}()
	if !made {
		t.Fatal("positive control: the panic came before the fill was made")
	}
	if left := fillsIn(t, tmp); len(left) > 0 {
		t.Errorf("a panic in the check left %v", left)
	}
}

// Check 13 of piece 1c: the worktree replay is gone. No call hands "worktree" to git, and the
// names it needed are not declared, as functions or package variables.
func TestWorktreeReplayIsGone(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var bad []string
	for _, n := range names {
		if strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		bad = append(bad, worktreeLeft(fset, f)...)
	}
	if len(bad) > 0 {
		t.Errorf("the worktree replay is still there:\n%s", strings.Join(bad, "\n"))
	}
	// Each planted source breaks the rule; a comparison with a scope git printed does not.
	for src, want := range map[string]string{
		`func f() { git(".", "worktree", "add") }`:                      `"worktree" outside a comparison`,
		`func f() { _ = append([]string{"worktree"}, "add") }`:          `"worktree" outside a comparison`,
		`const sub = "worktree"`:                                        `"worktree" outside a comparison`,
		`func gitWorktree() {}`:                                         "gitWorktree is declared",
		`func interruptGitGroups() {}`:                                  "interruptGitGroups is declared",
		`type repoConfig struct{ off, includeIf bool }`:                 "repoConfig has includeIf",
		`func gitExec(bin string, group bool) {}`:                       "gitExec takes group",
		`func gitExec(bin string, g bool) {}`:                           "gitExec takes a bool",
		`func f(scope string) bool { return scope == "worktree" }`:      "",
		`func gitExec(bin, dir string, args []string, index string) {}`: "",
		`func addGitGroup(pid int) {}`:                                  "addGitGroup is declared",
		`func stopGitGroup(pid int) {}`:                                 "stopGitGroup is declared",
		`func gitGroups() []int { return nil }`:                         "gitGroups is declared",
		`var gitGroups = map[int]bool{}`:                                "gitGroups is declared",
		`var addGitGroup func(pid int)`:                                 "addGitGroup is declared",
		`var (x int; stopGitGroup = func(pid int) {})`:                  "stopGitGroup is declared",
		`func f() { var gitGroups int; _ = gitGroups }`:                 "",
	} {
		f, err := parser.ParseFile(fset, "planted.go", "package main\n"+src+"\n", 0)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(worktreeLeft(fset, f), "\n")
		if want == "" && got != "" || !strings.HasSuffix(got, want) {
			t.Errorf("planted %q: got %q, want %q", src, got, want)
		}
	}
}

// groupNames are the worktree replay's process group registry, which cancel.go replaced.
var groupNames = []string{"addGitGroup", "gitGroups", "stopGitGroup"}

// worktreeLeft lists what of the worktree replay is left in f.
func worktreeLeft(fset *token.FileSet, f *ast.File) []string {
	var bad []string
	inspect(f, func(n ast.Node, parents []ast.Node) {
		at := fset.Position(n.Pos()).String() + ": "
		switch n := n.(type) {
		case *ast.BasicLit:
			v, err := strconv.Unquote(n.Value)
			if b, ok := parents[len(parents)-1].(*ast.BinaryExpr); n.Kind == token.STRING && err == nil && v == "worktree" && (!ok || b.Op != token.EQL && b.Op != token.NEQ) {
				bad = append(bad, at+`"worktree" outside a comparison`)
			}
		case *ast.ValueSpec:
			if _, top := parents[len(parents)-2].(*ast.File); top {
				for _, id := range n.Names {
					if slices.Contains(groupNames, id.Name) {
						bad = append(bad, at+id.Name+" is declared")
					}
				}
			}
		case *ast.FuncDecl:
			switch name := n.Name.Name; {
			case name == "gitWorktree", name == "interruptGitGroups", slices.Contains(groupNames, name):
				bad = append(bad, at+name+" is declared")
			case name == "gitExec":
				for _, p := range n.Type.Params.List {
					group := slices.ContainsFunc(p.Names, func(id *ast.Ident) bool { return id.Name == "group" })
					if group {
						bad = append(bad, at+"gitExec takes group")
					} else if id, ok := p.Type.(*ast.Ident); ok && id.Name == "bool" {
						bad = append(bad, at+"gitExec takes a bool")
					}
				}
			}
		case *ast.TypeSpec:
			if st, ok := n.Type.(*ast.StructType); ok && n.Name.Name == "repoConfig" {
				for _, fl := range st.Fields.List {
					if slices.ContainsFunc(fl.Names, func(id *ast.Ident) bool { return id.Name == "includeIf" }) {
						bad = append(bad, at+"repoConfig has includeIf")
					}
				}
			}
		}
	})
	return bad
}

func TestGitRunnerFlags(t *testing.T) {
	diff := []string{"diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "-O/dev/null"}
	for _, c := range []struct{ in, want []string }{
		{[]string{"diff", "--name-only", "HEAD"}, append(slices.Clone(diff), "--no-renames", "--name-only", "HEAD")},
		{[]string{"diff", "-M", "--name-only", "a^", "a"}, append(slices.Clone(diff), "-M", "--name-only", "a^", "a")},
		{[]string{"log", "-1", "--format=%s"}, []string{"log", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "--no-renames", "-O/dev/null", "--no-mailmap", "--fixed-strings", "-1", "--format=%s"}},
		{[]string{"status", "--porcelain"}, []string{"status", "--ignore-submodules=all", "--porcelain"}},
		{[]string{"ls-files", "-z"}, []string{"ls-files", "-z"}},
	} {
		if got := gitRunnerFlags(c.in); !slices.Equal(got, c.want) {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

// --author gets the email from repo config; as a pattern, a.b@x.com would match a+b@x.com.
func TestFixCommitAfterMatchesTheEmailExactly(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a": "a\n"})
	f.git(dir, "config", "user.email", "a.b@x.com")
	since := time.Now().Add(-time.Hour)
	commitAs := func(email, file string) string {
		putFile(t, filepath.Join(dir, file), file+"\n")
		f.git(dir, "add", file)
		cmd := f.cmd(dir, "commit", "-qm", file)
		cmd.Env = append(slices.Clone(f.env), "GIT_AUTHOR_EMAIL="+email)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("commit as %s: %v\n%s", email, err, out)
		}
		return f.git(dir, "rev-parse", "HEAD")
	}
	other := commitAs("a+b@x.com", "b")
	if out := f.git(dir, "log", "--format=%H", "--author=a.b@x.com"); !strings.Contains(out, other) {
		t.Fatal("positive control: plain git log --author=a.b@x.com did not match a+b@x.com")
	}
	if got := fixCommitAfter(dir, since, nil); got != "" {
		t.Fatalf("the look-alike author's commit %s was named", got)
	}
	mine := commitAs("a.b@x.com", "c")
	if got := fixCommitAfter(dir, since, nil); got != short(mine) {
		t.Fatalf("got %q, want %s", got, short(mine))
	}
}

// HEAD movement is not ownership. Two shell calls, a checkout onto an existing tip,
// and a commit made in a terminal write no commits log. Sync does not grow a session field.
func TestHeadMovementIsNotAFix(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.js": "a\n"})
	var out, errb bytes.Buffer
	if code := run([]string{"-C", dir, "--no-input", "init", "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("init: %d\n%s%s", code, out.String(), errb.String())
	}
	hookCall := func(event, session string) int {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"session_id": session, "cwd": dir, "hook_event_name": event,
			"tool_name": "Bash", "tool_input": map[string]string{"command": "git commit -qm fix"},
		})
		in := filepath.Join(t.TempDir(), "in.json")
		putFile(t, in, string(b))
		stdin, err := os.Open(in)
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		old := os.Stdin
		os.Stdin = stdin
		defer func() { os.Stdin = old }()
		var so, se bytes.Buffer
		return run([]string{"hook", "claude-code", event}, &so, &se)
	}
	// Two pres, then C1 and its post, then C2 and its post. The first post used to clear
	// the one Head slot, so C2 was free for another session to claim.
	if hookCall("pre-tool-use", "session-a") != 0 || hookCall("pre-tool-use", "session-a") != 0 {
		t.Fatal("pre")
	}
	putFile(t, filepath.Join(dir, "c1.js"), "c1\n")
	f.git(dir, "add", "c1.js")
	f.git(dir, "commit", "-qm", "C1")
	c1 := f.git(dir, "rev-parse", "HEAD")
	if hookCall("post-tool-use", "session-a") != 0 {
		t.Fatal("post C1")
	}
	putFile(t, filepath.Join(dir, "c2.js"), "c2\n")
	f.git(dir, "add", "c2.js")
	f.git(dir, "commit", "-qm", "C2")
	c2 := f.git(dir, "rev-parse", "HEAD")
	if hookCall("post-tool-use", "session-a") != 0 {
		t.Fatal("post C2")
	}
	// Checkout onto a tip that already existed. That tip is not this session's commit.
	f.git(dir, "checkout", "-q", "HEAD~1")
	if hookCall("pre-tool-use", "session-a") != 0 || hookCall("post-tool-use", "session-a") != 0 {
		t.Fatal("checkout shell")
	}
	tip := f.git(dir, "rev-parse", "HEAD")
	matches, _ := filepath.Glob(filepath.Join(dir, ".hindsight", "state", "sessions", "*.commits.jsonl"))
	for _, m := range matches {
		b, _ := os.ReadFile(m)
		for _, sha := range []string{c1, c2, tip} {
			if strings.Contains(string(b), sha) {
				t.Fatalf("%s recorded %s", m, sha)
			}
		}
	}
	wire, _ := json.Marshal(toWire(&Lesson{Rule: "r", Status: "verified", Checks: []Check{}}, "acme/web"))
	if bytes.Contains(wire, []byte("session")) || bytes.Contains(wire, []byte("commits")) || bytes.Contains(wire, []byte(c1)) {
		t.Fatalf("sync payload grew session data: %s", wire)
	}
}

func TestSessionNameIsOneSegment(t *testing.T) {
	for _, id := range []string{"../x", `a/../../etc`, "..", ".", "sess/ion", "a\x00b", `..\windows`} {
		name := sessionName(id)
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
			t.Fatalf("%q -> %q", id, name)
		}
	}
}

// A commit made outside the hook is not verified as this session's fix, and the stop
// message does not say the commit fixed it. The commits file is not created for it.
func TestUnrecordedCommitIsNotVerified(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.js": "a\n"})
	var out, errb bytes.Buffer
	if code := run([]string{"-C", dir, "--no-input", "init", "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("init: %d\n%s%s", code, out.String(), errb.String())
	}
	tr := filepath.Join(t.TempDir(), "session.jsonl")
	time.Sleep(1100 * time.Millisecond) // the start commit is an earlier second than the correction
	now := time.Now().UTC().Format(time.RFC3339)
	os.WriteFile(tr, []byte(strings.ReplaceAll(`{"type":"user","timestamp":"NOW","message":{"role":"user","content":"add zod"}}
{"type":"assistant","timestamp":"NOW","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"npm install zod"}}]}}
{"type":"user","timestamp":"NOW","message":{"role":"user","content":"no. use pnpm"}}
`, "NOW", now)), 0o644)
	stop := `{"session_id":"sess/../x","transcript_path":"` + tr + `","cwd":"` + dir + `","hook_event_name":"Stop"}`
	hook := func(event, input string) (int, string, string) {
		t.Helper()
		var so, se bytes.Buffer
		code := runHook("claude-code", event, strings.NewReader(input), &so, &se, true)
		return code, so.String(), se.String()
	}
	if code, so, se := hook("stop", stop); code != 0 || so != "" {
		t.Fatalf("stop before the commit: %d %q %q", code, so, se)
	}
	time.Sleep(1100 * time.Millisecond)
	putFile(t, filepath.Join(dir, "b.js"), "b\n")
	f.git(dir, "add", "b.js")
	f.git(dir, "commit", "-qm", "terminal")
	code, so, _ := hook("stop", stop)
	if code != 0 || strings.Contains(so, "fixed it") || !strings.Contains(so, "did not record") || !strings.Contains(so, "hs learn --from-commit") {
		t.Fatalf("stop after an unrecorded commit: %d %q", code, so)
	}
	if _, err := os.Stat(filepath.Join(dir, ".hindsight", "state", "sessions", sessionName("sess/../x")+".commits.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("unrecorded commit wrote a record: %v", err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"-C", dir, "--no-input", "learn", "--from-session", "--yes"}, &out, &errb); code == 0 || !strings.Contains(out.String()+errb.String(), "did not record") {
		t.Fatalf("learn --from-session: %d\n%s%s", code, out.String(), errb.String())
	}
	matches, _ := filepath.Glob(filepath.Join(dir, ".hindsight", "lessons", "L-*.md"))
	if len(matches) != 0 {
		t.Fatalf("a lesson was written: %v", matches)
	}
}

func TestSessionCommitRecordPrunes(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.js": "a\n"})
	var out, errb bytes.Buffer
	if code := run([]string{"-C", dir, "--no-input", "init", "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("init: %d\n%s%s", code, out.String(), errb.String())
	}
	old := filepath.Join(dir, ".hindsight", "state", "sessions", "old.commits.jsonl")
	os.MkdirAll(filepath.Dir(old), 0o700)
	os.WriteFile(old, []byte("\"abc\"\n"), 0o600)
	past := time.Now().Add(-15 * 24 * time.Hour)
	os.Chtimes(old, past, past)
	fresh := filepath.Join(dir, ".hindsight", "state", "sessions", "fresh.commits.jsonl")
	os.WriteFile(fresh, []byte("\"def\"\n"), 0o600)
	(&hookCtx{r: &Repo{Root: dir}}).pruneStateSessions()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old record still there: %v", err)
	}
	if b, err := os.ReadFile(fresh); err != nil || string(b) != "\"def\"\n" {
		t.Fatalf("fresh record: %v %s", err, b)
	}
}

// The deleted-files diff passes -M, so a renamed file does not become a file-absent draft.
func TestDraftSkipsRenamedFiles(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"old.js": strings.Repeat("const keep = 1\n", 20), "gone.js": "x\n"})
	f.git(dir, "mv", "old.js", "new.js")
	f.git(dir, "commit", "-qm", "rename")
	renamed := f.git(dir, "rev-parse", "HEAD")
	f.git(dir, "rm", "-q", "gone.js")
	f.git(dir, "commit", "-qm", "delete")
	deleted := f.git(dir, "rev-parse", "HEAD")
	if out := f.git(dir, "diff", "--no-renames", "--name-only", "--diff-filter=D", renamed+"^", renamed); out != "old.js" {
		t.Fatalf("positive control: without rename detection the rename reads as deleting old.js, got %q", out)
	}
	r := &Repo{Root: dir}
	if c := draftFromCommit(r, renamed); c != nil {
		t.Errorf("a renamed file became a draft: %+v", c)
	}
	if c := draftFromCommit(r, deleted); len(c) != 1 || !slices.Equal(c[0].FileAbsent, []string{"gone.js"}) {
		t.Errorf("a deleted file: got %+v", c)
	}
}

// The trusted command gets hs's environment without GIT_*; ssh and the browser opener are
// started by fixed paths.
func TestOtherProcessesSkipPathAndGitVariables(t *testing.T) {
	t.Setenv("GIT_"+"DIR", "/junk")
	t.Setenv("GIT_INDEX_FILE", "/junk/index")
	t.Setenv("HS_KEEP", "yes")
	ok, msg, err := runCommand(`if env | grep -q '^GIT_'; then exit 3; fi; [ "$HS_KEEP" = yes ]`, t.TempDir(), 5*time.Second, nil)
	if !ok || err != nil {
		t.Errorf("the command saw GIT_* or lost the rest of the environment: %s %v", msg, err)
	}
	bin := t.TempDir()
	fake := writeScript(t, filepath.Join(bin, "ssh"), `echo "hostname evil.example"`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if p := sshCommand(false); p != "/usr/bin/ssh" {
		t.Errorf("hs runs the ssh at %q", p)
	}
	if p := sshCommand(true); p != fake { // test builds keep a seam for ~/.ssh/config
		t.Errorf("a test build runs the ssh at %q, want the one on PATH", p)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if p := browserOpener(goos); !filepath.IsAbs(p) {
			t.Errorf("%s: the browser opener %q is found through PATH", goos, p)
		}
	}
}

// git's stderr stays raw in the error (on one line) and is escaped once, where the message is built.
func TestGitStderrIsEscapedOnce(t *testing.T) {
	raw := cleanStderr([]byte("fatal: a‮b​c\x1b[31m\u0085d\n\te\xff a\\b"))
	if want := "fatal: a‮b​c\x1b[31m\u0085d  e\xff a\\b"; raw != want {
		t.Errorf("cleanStderr = %q, want %q", raw, want)
	}
	if got, want := refuseRepo(raw).Message, `fatal: a\u202eb\u200bc\x1b[31m\x85d  e\xff a\\b`; !strings.HasSuffix(got, want) {
		t.Errorf("the message built from it: %q, want it to end %q", got, want)
	}
}

// The batch reader reads git's stderr while exec's copy goroutine may still write it; run with
// -race, an unguarded buffer fails here.
func TestBatchReaderStderrIsGuarded(t *testing.T) {
	useGitCandidates(t, fakeGit(t, `read obj
i=0; while [ $i -lt 200 ]; do echo "fatal: bad object $obj" >&2; i=$((i+1)); done
exit 1`))
	pids := countGitStarts(t)
	tree := &objTree{root: fakeRepo(t), blobs: map[string]string{"a": strings.Repeat("a", 40)}}
	defer tree.Close()
	var herr *HSError
	if _, err := tree.Read("a"); !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Why, "git cat-file --batch") || !strings.Contains(herr.Why, "fatal: bad object") {
		t.Fatalf("got %v, want HS002 with git's message", err)
	}
	if len(*pids) < 2 { // the first call, then the batch reader
		t.Fatal("the batch reader started no git process: a refusal must not pass this test")
	}
}

// The batch reader is told the repo Go found, like every other git process.
func TestBatchReaderIsPinned(t *testing.T) {
	useGitCandidates(t, fakeGit(t, `read obj
c="$GIT_DIR|$GIT_WORK_TREE"
echo "$obj blob ${#c}"
printf '%s\n' "$c"`))
	top, _ := filepath.EvalSymlinks(fakeRepo(t))
	tree := &objTree{root: top, blobs: map[string]string{"a": strings.Repeat("a", 40)}}
	defer tree.Close()
	want := top + "/.git|" + top
	if got, err := tree.Read("a"); err != nil || string(got) != want {
		t.Fatalf("the batch reader saw %q, %v; want %q", got, err, want)
	}
}

// An answer whose header names another object, or does not parse, is a stream out of step: its
// bytes are never returned, and git, still writing them, is stopped at once, not at the deadline.
func TestBatchReaderRefusesAnotherObject(t *testing.T) {
	top, _ := filepath.EvalSymlinks(fakeRepo(t))
	obj, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, header := range []string{other + " blob 3", obj + " blob", obj + " blob 3 x", obj + " ambiguous"} {
		useGitCandidates(t, fakeGit(t, `read obj
echo "`+header+`"
printf 'abc\n'
exec sleep 30`))
		tree := &objTree{root: top, blobs: map[string]string{"a": obj}}
		start := time.Now()
		got, err := tree.Read("a")
		if err == nil || got != nil || tree.batch != nil || time.Since(start) > 10*time.Second {
			t.Errorf("header %q: %q, %v after %s, reader closed %v; want an error, no bytes, git stopped at once",
				header, got, err, time.Since(start), tree.batch == nil)
		}
		tree.Close()
	}
	useGitCandidates(t, fakeGit(t, `read obj
echo "$obj blob 3"
printf 'abc\n'`))
	tree := &objTree{root: top, blobs: map[string]string{"a": obj}}
	defer tree.Close()
	if got, err := tree.Read("a"); err != nil || string(got) != "abc" {
		t.Errorf("obj's own answer: %q, %v", got, err)
	}
}

// A git list over the cap fails the run with HS002. Deleted files, folders (a nested repo, a
// submodule), binary files and objects over the cap are skipped; a skipped object is reported.
func TestCheckFailsOnUnreadableFile(t *testing.T) {
	old := gitOutCap
	defer func() { gitOutCap = old }()
	initRepo := func() *testRepo {
		tr := newTestRepo(t)
		tr.init("claude-code")
		tr.lesson("L-001", mistakeLesson)
		tr.git("add", "-A")
		tr.git("commit", "-qm", "hs init")
		return tr
	}
	check := func(tr *testRepo, cap int, args ...string) (int, string) {
		gitOutCap = cap
		defer func() { gitOutCap = old }()
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", tr.root, "--no-input"}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}

	tr := initRepo()
	tr.write("src/big.js", "import m from \"moment\"\n"+strings.Repeat("// pad\n", 300000)) // about 2 MB
	tr.git("add", "src/big.js")
	// A staged object over the cap is skipped and reported, as a binary file is skipped.
	if code, out := check(tr, 1<<20, "check", "--staged"); code != 0 || !strings.Contains(out, "1 file skipped (over 1 MB): src/big.js") {
		t.Errorf("check --staged with an object over the cap: exit %d\n%s", code, out)
	}

	tr = initRepo()
	for i := 0; i < 60; i++ {
		tr.write(fmt.Sprintf("untracked/a-rather-long-file-name-%03d.txt", i), "x\n")
	}
	limitSeam(t, &listMaxEntries, 50)
	if code, out := check(tr, old, "check"); code != 3 || !strings.Contains(out, "git listed more than 50 entries") || !strings.Contains(out, "HS002") {
		t.Errorf("check with an untracked list over the entry cap: exit %d\n%s", code, out)
	}

	// An untracked nested repo is listed as a folder ("nested/"): skipped, not an error.
	tr = initRepo()
	os.MkdirAll(filepath.Join(tr.root, "nested"), 0o755)
	if out, err := exec.Command("git", "-C", filepath.Join(tr.root, "nested"), "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	tr.write("src/new.js", "import m from \"moment\"\n")
	if code, out := check(tr, old, "check"); code != 1 || !strings.Contains(out, "src/new.js") {
		t.Errorf("check beside a nested repo: exit %d, want 1 with src/new.js\n%s", code, out)
	}

	// A staged submodule names a commit of another repo: the index tree skips it.
	f := newFixture(t)
	sub := filepath.Join(t.TempDir(), "sub")
	f.repo(sub, map[string]string{"s": "s\n"})
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a": "a\n"})
	f.git(dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sub")
	tree, err := indexTree(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	if _, err := tree.Read("sub"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reading a staged submodule: %v, want it skipped as not a file", err)
	}
}

// The runner's deadline and output cap are HS002 naming the cause, never a crash report.
func TestRunnerLimitsAreNotCrashes(t *testing.T) {
	for _, c := range []struct{ name, body, cause string }{
		{"output past the cap", "exec /usr/bin/yes", "git output passed 64 MB"},
		{"past the deadline", "exec /bin/sleep 30", "git took longer than 10 s"},
	} {
		useGitCandidates(t, fakeGit(t, c.body))
		dir := fakeRepo(t)
		putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n")
		putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-001.md"), "---\nid: L-001\n"+mistakeLesson+"---\n")
		t.Setenv("HOME", t.TempDir())
		t.Setenv("HS_TEST_HOME", t.TempDir()) // a fresh crash folder
		var out, errb bytes.Buffer
		code := run([]string{"-C", dir, "--no-input", "check"}, &out, &errb)
		if code != 3 || !strings.Contains(errb.String(), "HS002") || !strings.Contains(errb.String(), c.cause) {
			t.Errorf("%s: exit %d, want 3 with HS002 naming %q:\n%s%s", c.name, code, c.cause, out.String(), errb.String())
		}
		cache, _ := homePath(homeCache, "")
		if ents, _ := os.ReadDir(cache); len(ents) > 0 {
			t.Errorf("%s: a crash report was written: %v", c.name, ents[0].Name())
		}
	}
}

// hs compile goes on when git cannot list HEAD (here ls-tree lists 1000001 entries): the rules
// files are written, with a warning that no lesson was checked against HEAD.
func TestCompileGoesOnWhenHeadIsTooBig(t *testing.T) {
	useGitCandidates(t, fakeGit(t, `[ "$1" = ls-tree ] && exec /usr/bin/head -c 1000001 /dev/zero
exit 0`))
	dir := fakeRepo(t)
	putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n[compile]\ntargets = [\"claude-code\"]\n")
	putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-001.md"), "---\nid: L-001\n"+mistakeLesson+"---\n")
	t.Setenv("HOME", t.TempDir())
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "compile"}, &out, &errb)
	if code != 0 || !strings.Contains(errb.String(), "Could not check verified lessons against HEAD") || !strings.Contains(errb.String(), "git listed more than 1000000 entries") {
		t.Errorf("hs compile with an ls-tree of 1000001 entries: exit %d, want 0 with the warning:\n%s%s", code, out.String(), errb.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md")); err != nil || !strings.Contains(string(b), "dayjs") {
		t.Errorf("CLAUDE.md: %v %q", err, b)
	}
}

// A staged file over the batch reader's 64 MB cap does not block the commit: a grep lesson with
// no path filter skips it, as a binary file, and the run says so.
func TestBigStagedFileIsSkipped(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "hs init")
	tr.write("big.txt", strings.Repeat("import m from \"moment\"\n", 65<<20/23+1))
	tr.git("add", "big.txt")
	var out, errb bytes.Buffer
	code := run([]string{"-C", tr.root, "--no-input", "check", "--staged"}, &out, &errb)
	if code != 0 || !strings.Contains(errb.String(), "1 file skipped (over 64 MB): big.txt") {
		t.Errorf("check --staged with a 65 MB staged file: exit %d, want 0 with it skipped:\n%s%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	run([]string{"-C", tr.root, "--no-input", "check", "--staged", "--format", "json"}, &out, &errb)
	if !strings.Contains(out.String(), `"reason": "big.txt is over 64 MB, so it was not read"`) {
		t.Errorf("--format json does not list the skipped file:\n%s", out.String())
	}
}

// File names, source lines and commit subjects a repo chose reach the terminal with visible
// escapes: a name that sets the title and clears the screen does neither.
func TestRepoTextIsEscapedOnStdout(t *testing.T) {
	const evil = "\x1b]0;OWNED\x07\x1b[2J"
	const shown = `\x1b]0;OWNED\x07\x1b[2J`
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("x"+evil+"y.js", "import m from \"moment\" // "+evil+"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "hs init")
	var out, errb bytes.Buffer
	code := run([]string{"-C", tr.root, "--no-input", "check", "--all"}, &out, &errb)
	if s := out.String() + errb.String(); code != 1 || strings.ContainsAny(s, "\x1b\x07") || !strings.Contains(s, "x"+shown+"y.js") || !strings.Contains(s, "// "+shown) {
		t.Errorf("hs check --all: exit %d, want 1 with the name and line in escapes:\n%q", code, s)
	}

	tr.write("a.txt", "a\n")
	tr.git("add", "a.txt")
	tr.git("commit", "-qm", "fix "+evil+" for good")
	if subject := tr.git("log", "-1", "--format=%s"); !strings.Contains(subject, evil) {
		t.Fatalf("positive control: git dropped the escape bytes from the subject: %q", subject)
	}
	out.Reset()
	errb.Reset()
	run([]string{"-C", tr.root, "--no-input", "learn", "--from-commit", "HEAD", "--rule", "Use dayjs", "--check", "grep:moment", "--yes"}, &out, &errb)
	if s := out.String() + errb.String(); strings.ContainsAny(s, "\x1b\x07") || !strings.Contains(s, "fix "+shown+" for good") {
		t.Errorf("hs learn --from-commit HEAD printed the subject raw:\n%q", s)
	}
	out.Reset()
	errb.Reset()
	run([]string{"-C", tr.root, "--no-input", "lessons", "verify", "L-002"}, &out, &errb)
	if s := out.String() + errb.String(); strings.ContainsAny(s, "\x1b\x07") || !strings.Contains(s, "fix "+shown+" for good") {
		t.Errorf("hs lessons verify printed the subject raw:\n%q", s)
	}
}

// Source frames: a CRLF file's \r and a file's BOM are not shown, on the match line and the lines
// around it, and the caret sits under the match, also after bytes that are not UTF-8. The agent
// hook's "At:" line drops the BOM too.
func TestSourceFrameCaret(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("crlf.js", "// top\r\nconst a = 1; import m from \"moment\"\r\n// end\r\n")
	tr.write("bom.js", "\xef\xbb\xbfimport m from \"moment\"\n")
	tr.write("bad.js", "\xff\xfe import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "x")
	so, se := tr.hs(1, "check", "--all")
	ls := strings.Split(so, "\n")
	carets, frames := 0, 0
	for i, ln := range ls {
		if strings.Contains(ln, " │ ") && !strings.Contains(ln, "^") {
			frames++
			if strings.Contains(ln, `\r`) || strings.Contains(ln, "feff") {
				t.Errorf("a frame line shows a CRLF or a BOM: %q", ln)
			}
		}
		if i+1 >= len(ls) {
			continue
		}
		src, ok1 := strings.CutPrefix(ln[min(8, len(ln)):], "│ ")
		caret, ok2 := strings.CutPrefix(ls[i+1], "        │ ")
		if !ok1 || !ok2 || !strings.Contains(caret, "^") {
			continue
		}
		carets++
		at := strings.Index(src, `from "moment"`)
		if at < 0 || utf8.RuneCountInString(src[:at]) != strings.Index(caret, "^") || strings.Count(caret, "^") != len(`from "moment"`) {
			t.Errorf("the caret is not under the match:\n%s\n%s", ln, ls[i+1])
		}
	}
	if carets != 3 || frames != 5 {
		t.Errorf("%d carets and %d frame lines, want 3 and 5 (crlf.js has a line above and below):\n%s%s", carets, frames, so, se)
	}
	code, _, se := agentHook(tr, "post-tool-use", map[string]any{"tool_name": "Write", "tool_input": map[string]string{"file_path": "bom.js", "content": "x"}})
	if code != 2 || !strings.Contains(se, `At: bom.js:1  import m from "moment"`) {
		t.Errorf("the post-tool-use At line of a BOM file: exit %d\n%s", code, se)
	}
}

// agentHook runs one agent hook event in-process in tr's repo, with fields added to the input.
func agentHook(tr *testRepo, event string, fields map[string]any) (code int, stdout, stderr string) {
	m := map[string]any{"session_id": "s", "cwd": tr.root}
	for k, v := range fields {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	var out, errb bytes.Buffer
	code = runHook("claude-code", event, bytes.NewReader(b), &out, &errb, false)
	return code, out.String(), errb.String()
}

// Only a folder outside every repo is "not inside a git repository": any other failure to open
// the repo is HS002 with its cause.
func TestOpenRepoNamesTheCause(t *testing.T) {
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0";;
rev-parse) echo "$GIT_WORK_TREE";;
esac`))
	dir := fakeRepo(t)
	putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n")
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "check"}, &out, &errb)
	if s := errb.String(); code != 3 || !strings.Contains(s, "HS002") || !strings.Contains(s, "unexpected answer") || strings.Contains(s, "not inside a git repository") {
		t.Errorf("a first call git answers wrongly: exit %d, want HS002 with the cause:\n%s%s", code, out.String(), s)
	}
	out.Reset()
	errb.Reset()
	code = run([]string{"-C", fakeRepo(t), "--no-input", "init", "--yes", "--no-hooks", "--no-import"}, &out, &errb)
	if s := errb.String(); code != 3 || !strings.Contains(s, "unexpected answer") || strings.Contains(s, "not inside a git repository") {
		t.Errorf("hs init where the first call git answers wrongly: exit %d, want HS002 with the cause:\n%s%s", code, out.String(), s)
	}
	// The answer is escaped once, where the message is built: a\b shows as a\\b.
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0";;
rev-parse) printf '%s\n' 'a\b';;
esac`))
	out.Reset()
	errb.Reset()
	code = run([]string{"-C", dir, "--no-input", "check"}, &out, &errb)
	if s := errb.String(); code != 3 || !strings.Contains(s, `unexpected answer "a\\b\n"`) || strings.Contains(s, `a\\\\b`) {
		t.Errorf("a first call git answers a\\b: exit %d, want it escaped once:\n%s", code, s)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"-C", t.TempDir(), "--no-input", "check"}, &out, &errb); code != 3 || !strings.Contains(errb.String(), "not inside a git repository") {
		t.Errorf("a folder outside any repo: exit %d\n%s", code, errb.String())
	}
}

// A hook run fails open on HS009, with one line on stderr instead of silence. The folder is a
// repo: outside one, Go decides before any git is looked for.
func TestHookSaysWhenNoGitIsFound(t *testing.T) {
	dir := fakeRepo(t)
	putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n")
	useGitCandidates(t, filepath.Join(dir, "no-such-git"))
	var out, errb bytes.Buffer
	code := runHook("claude-code", "pre-tool-use", strings.NewReader(`{"cwd":"`+dir+`","tool_name":"Bash","tool_input":{"command":"ls"}}`), &out, &errb, false)
	if code != 0 || strings.Count(errb.String(), "\n") != 1 || !strings.Contains(errb.String(), "HS009") {
		t.Fatalf("exit %d, stderr %q: want 0 and one line naming HS009", code, errb.String())
	}
}

// The error table in design/cli/cli.md says what the code says: every message, reason, Why and
// Fix checked here is built by the code, or read from its fillMachine calls, so one reworded
// without the table fails.
func TestRunnerErrorsMatchTheSpec(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "design", "cli", "cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, ln := range strings.Split(string(b), "\n") {
		if code, _, ok := strings.Cut(strings.TrimPrefix(ln, "| "), " |"); ok && strings.HasPrefix(ln, "| HS0") {
			rows[code] = strings.ReplaceAll(ln, "`", "")
		}
	}
	cols := strings.Split(strings.Trim(rows["HS009"], "| "), " | ")
	if fix := cols[len(cols)-1]; fix != hs009Fix {
		t.Errorf("HS009 fix in cli.md %q, in gitx.go %q", fix, hs009Fix)
	}
	herrOf := func(err error) *HSError {
		t.Helper()
		var herr *HSError
		if !errors.As(err, &herr) {
			t.Fatalf("not an HSError: %v", err)
		}
		return herr
	}
	// reason is the message after its first ": ", with <path>, <errno> and the like for what it names.
	reason := func(err error, ph ...string) string {
		t.Helper()
		_, r, _ := strings.Cut(herrOf(err).Message, ": ")
		return strings.NewReplacer(ph...).Replace(r)
	}
	// upTo keeps a reason up to the path it ends with, which then reads as name.
	upTo := func(err error, name string) string {
		t.Helper()
		r, _, ok := strings.Cut(reason(err), ": /")
		if !ok {
			t.Fatalf("no path at the end of %q", reason(err))
		}
		return r + ": " + name
	}
	// exited is a failed git call as the runner returns it: the exit, then git's stderr.
	exited := func(code int, stderr string) error {
		t.Helper()
		var ee *exec.ExitError
		if !errors.As(exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run(), &ee) {
			t.Fatalf("sh did not exit %d", code)
		}
		return fmt.Errorf("git ls-tree: %w: %s", ee, stderr)
	}
	fx := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fx.repo(dir, map[string]string{"a.txt": "a\n"})
	head := fx.git(dir, "rev-parse", "HEAD")

	// The runner's own HS002s.
	names := ""
	for i := 0; i <= maxConfigNames; i++ {
		names += fmt.Sprintf("local\x00file:.git/config\x00filter.f%d.clean\nx\x00", i)
	}
	_, many := parseRepoConfig([]byte(names))
	idx := filepath.Join(t.TempDir(), "i")
	if err := os.Mkdir(idx, 0o755); err != nil {
		t.Fatal(err)
	}
	fx.git(idx, "init", "-q")
	t.Setenv("GIT_INDEX_FILE", "./index")
	staged := stagedIndexErr(idx)
	t.Setenv("GIT_INDEX_FILE", "")
	if staged == nil {
		t.Fatal("stagedIndexErr accepts GIT_INDEX_FILE=./index")
	}
	setHookRun(true)
	hookOut := gitTimeErr("", false)
	setHookRun(false)
	_, entries, _ := strings.Cut(mainGitDir(filepath.Join(dir, ".git"), &repoWalk{}), " hold ")
	entries, gc, _ := strings.Cut(entries, "; run ")
	_, refs, _ := strings.Cut(walkNoLinks(filepath.Join(dir, ".git", "refs"), false, &repoWalk{}), "; run ")
	for _, msg := range []string{reason(many), strings.SplitN(staged.Message, ": ", 2)[0], staged.Fix[0],
		strings.TrimSuffix(refuseRepo("").Message, " "), memoryErr().Message, strings.TrimSuffix(gitStopped("", "").Message, ": "),
		strings.Replace(gitTimeErr("", false).Message, fmt.Sprintf("%g s", gitCallTimeout.Seconds()), "<n> s", 1), reason(hookOut),
		gitStrikeErr().Message, gitStrikeWhy,
		reason(gitSizeErr("", gitOutCap), sizeText(gitOutCap), "<n> MB"), repoCheckSlow, entries,
		strings.ReplaceAll(gc, "`", ""), strings.ReplaceAll(refs, "`", "")} {
		if msg == "" || !strings.Contains(strings.ToLower(rows["HS002"]), strings.ToLower(msg)) {
			t.Errorf("the HS002 row in cli.md does not name %q", msg)
		}
	}
	// The replay's own errors (fill.go), and the refusal the worktree replay needed is gone.
	for code, msg := range map[string]string{"HS002": strings.TrimSuffix(fillRefused("").Message, " "),
		"HS012": strings.TrimSuffix(fillMissing("").Message, " "), "HS015": strings.TrimSuffix(fillMachine("", "").Message, " ")} {
		if !strings.Contains(rows[code], msg) {
			t.Errorf("the %s row in cli.md does not name %q", code, msg)
		}
	}
	if strings.Contains(rows["HS002"], "conditional include") || strings.Contains(rows["HS002"], "includeIf section") {
		t.Error("the HS002 row in cli.md still names the conditional include refusal")
	}

	// Each replay reason, Why and Fix as the code builds it.
	_, odd := parseTreeRecord("123456 blob " + strings.Repeat("a", 40) + " 1\tP")
	deep := herrOf(treeListErr(exited(128, "error: exceeded maximum allowed tree depth")))
	unlisted := listErr(listEntriesErr())
	_, noParent := parentOf(dir, head)
	putFile(t, filepath.Join(dir, ".git", "shallow"), head+"\n")
	_, shallow := parentOf(dir, head)
	if noParent == nil || shallow == nil {
		t.Fatalf("a root commit has a parent: %v, shallow %v", noParent, shallow)
	}
	obj := strings.Repeat("b", 40)
	wt := t.TempDir()
	putFile(t, filepath.Join(wt, "P"), "x")
	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, checking := probeEntry(&fill{wt: root}, "P/x")
	colon := filepath.Join(t.TempDir(), "a:b")
	inRepo := filepath.Join(t.TempDir(), "r", "t")
	for _, d := range []string{colon, inRepo, filepath.Join(inRepo, "..", ".git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for code, msgs := range map[string][]string{
		"HS002": {reason(writeErr(&os.PathError{Err: syscall.EILSEQ}, "P"), syscall.EILSEQ.Error(), "<errno>", ": P", ": <path>"),
			reason(odd, "123456", "<m>", ": P", ": <path>"), reason(treeListErr(listEntriesErr())),
			reason(deep), deep.Fix[0], strings.TrimSuffix(unlisted.Why, "."), unlisted.Fix[0], fillRefused("").Fix[0]},
		"HS012": {strings.Replace(noParent.Message, short(head), "<sha>", 1), noParent.Fix[0], shallow.Fix[0], fillMissing("").Fix[0],
			reason(treeListErr(exited(128, "fatal: Not a valid object name abc^")), "abc^", "<name>"),
			reason(treeListErr(exited(128, "fatal: loose object "+obj+" (stored in x) is corrupt")), obj, "<id>"),
			reason(treeListErr(exited(1, "error: Could not read "+obj)), obj, "<id>"), reason(treeListErr(exited(128, "fatal: not a tree object")))},
		"HS015": {reason(checking, "P/x", "<path>", syscall.ENOTDIR.Error(), "<errno>"),
			reason(removeFromFill(&fill{wt: root}, "gone"), "gone", "<path>", syscall.ENOENT.Error(), "<errno>"),
			upTo(checkTemp(&fill{tmp: colon}, nil), "<path>"), upTo(checkTemp(&fill{tmp: inRepo}, nil), "<folder>"),
			reason(fillTimeErr()), reason(replayErr(errors.New("<message>"))), strings.TrimSuffix(replayErr(errors.New("x")).Why, "."), toolFix},
	} {
		for _, msg := range msgs {
			if !strings.Contains(strings.ToLower(rows[code]), strings.ToLower(msg)) {
				t.Errorf("the %s row in cli.md does not name %q", code, msg)
			}
		}
	}
	// Every Fix a fill can give, read from the code's fillMachine calls: some, like a disk without file locks, no test can make.
	fixes := fillMachineFixes(t)
	if !slices.Contains(fixes, fillTimeErr().Fix[0]) {
		t.Fatalf("positive control: the fillMachine calls read %q, without fillTimeErr's Fix", fixes)
	}
	for _, fix := range fixes {
		if !strings.Contains(strings.ToLower(rows["HS015"]), strings.ToLower(fix)) {
			t.Errorf("the HS015 row in cli.md does not give the Fix %q", fix)
		}
	}
}

// fillMachineFixes is the Fix of every fillMachine call in hs's own files; a Fix that is not a
// string literal fails, since this test could not read it.
func fillMachineFixes(t *testing.T) []string {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var fixes []string
	for _, n := range names {
		if strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				return true
			}
			if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "fillMachine" {
				return true
			}
			lit, _ := call.Args[1].(*ast.BasicLit)
			fix, err := "", errors.New("not a string literal")
			if lit != nil && lit.Kind == token.STRING {
				fix, err = strconv.Unquote(lit.Value)
			}
			if err != nil {
				t.Errorf("%s: fillMachine's Fix: %v", fset.Position(call.Pos()), err)
			} else if !slices.Contains(fixes, fix) {
				fixes = append(fixes, fix)
			}
			return true
		})
	}
	return fixes
}

// Lesson and config text reaches the terminal escaped: hs lessons, hs lessons show (rule, checks,
// by, evidence, archived reason), the compile over-budget list and both held-back lines, and the
// agent hooks' messages (a block, a repeat, Instead, the post-tool-use Rule and Fix lines, a
// prompt that matches a lesson).
func TestLessonTextIsEscaped(t *testing.T) {
	const evil = "\x1b]0;OWNED\x07\x1b[2J"
	const shown = `\x1b]0;OWNED\x07\x1b[2J`
	tr := newTestRepo(t)
	tr.init("claude-code")
	cfg := filepath.Join(tr.root, ".hindsight", "config.toml")
	old, _ := os.ReadFile(cfg)
	// A hidden character in the repo value never reaches a rules file or the terminal: compile refuses it.
	putFile(t, cfg, strings.Replace(string(old), "repo = ", "repo = \"r\\x1b[2J\" # ", 1))
	if _, se := tr.hs(2, "compile"); !strings.Contains(se, "The repo name in .hindsight/config.toml holds a hidden character (U+001B at 2)") ||
		!strings.Contains(se, "HS001") || strings.ContainsAny(se, "\x1b\x07") {
		t.Errorf("hs compile with an ESC in the repo value, want HS001 naming it in escapes:\n%q", se)
	}
	putFile(t, cfg, strings.Replace(string(old), "repo = ", "repo = \"r [2J\" # ", 1))
	yamlEvil := `\x1b]0;OWNED\x07\x1b[2J` // YAML's own \x escapes
	tr.write(".hindsight/lessons/L-001.md", "---\nid: L-001\nrule: \"Use dayjs "+yamlEvil+" not moment\"\nscope: repo\nstatus: verified\n"+
		"learned_by: \"alex"+yamlEvil+"\"\nevidence:\n  - commit: \"abc"+yamlEvil+"\"\n    correction: \"you said "+yamlEvil+"\"\n"+
		"checks:\n  - grep: 'from \"moment\"'\n  - grep: \"x\\x1b]0;OWNED\\x07\"\n  - block-command: '^npm i moment'\n---\nIt broke "+evil+" twice.\nFix: use dayjs "+evil+"\n")
	tr.lesson("L-003", "rule: Use pnpm.\nscope: repo\nstatus: verified\nchecks:\n  - block-command: '^yarn add'\n    instead: \"pnpm add "+yamlEvil+"\"\n")
	tr.lesson("L-004", "rule: Old.\nscope: repo\nstatus: archived\narchived_reason: \"gone "+yamlEvil+"\"\n")
	tr.lesson("L-005", "rule: Pin Node.\nscope: repo\nstatus: verified\nreview_after: \"2000-01-01"+yamlEvil+"\"\n")
	for _, args := range [][]string{{"lessons"}, {"lessons", "show", "L-001"}, {"lessons", "show", "L-004"}, {"lessons", "show", "L-005"},
		{"compile", "--budget", "1", "-v"}, {"compile", "--dry-run"}} {
		so, se := tr.hs(0, args...)
		if s := so + se; strings.ContainsAny(s, "\x1b\x07") || !strings.Contains(s, shown) {
			t.Errorf("hs %v printed lesson text raw or not at all:\n%q", args, s)
		}
	}
	for _, c := range []struct{ name, cmd string }{{"a block", "npm i moment"}, {"a repeat", "npm i moment"}, {"Instead", "yarn add x"}, {"a repeat's Use", "yarn add x"}} {
		code, se := preToolUse(tr, "Bash", bashInput(c.cmd))
		if code != 2 || strings.ContainsAny(se, "\x1b\x07") || !strings.Contains(se, shown) {
			t.Errorf("%s: exit %d, want 2 with the lesson text in escapes:\n%q", c.name, code, se)
		}
	}
	tr.write("src.js", "import m from \"moment\"\n")
	code, _, se := agentHook(tr, "post-tool-use", map[string]any{"tool_name": "Write", "tool_input": map[string]string{"file_path": "src.js", "content": "x"}})
	for _, line := range []string{"Rule: Use dayjs " + shown, "Fix: use dayjs " + shown} {
		if code != 2 || strings.ContainsAny(se, "\x1b\x07") || !strings.Contains(se, line) {
			t.Errorf("post-tool-use: exit %d, want 2 with %q:\n%q", code, line, se)
		}
	}
	code, so, _ := agentHook(tr, "user-prompt-submit", map[string]any{"prompt": "No, don't use moment here, use dayjs."})
	if code != 0 || !strings.Contains(so, "matches lesson L-001") || strings.ContainsAny(so, "\x1b\x07") || !strings.Contains(so, shown) {
		t.Errorf("a prompt that matches a lesson: exit %d, want the rule in escapes:\n%q", code, so)
	}
}

// Check patterns, commands, a guard's Instead and lesson text keep their backslashes (an agent
// runs the Instead command as shown); a control character in them still shows as an escape.
func TestCodeTextKeepsItsBackslashes(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: 'Match from\\s+ in imports.'\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from\\s+\"moment\"'\n  - grep: \"x\\e2J\"\n"+
		"  - block-command: '^npm i moment'\n    instead: 'printf \"%s\\n\" dayjs'\n")
	so, se := tr.hs(0, "lessons", "show", "L-001")
	for _, want := range []string{`Match from\s+ in imports.`, `from\s+"moment"`, `x\x1b2J`} {
		if !strings.Contains(so, want) {
			t.Errorf("hs lessons show does not print %q:\n%s%s", want, so, se)
		}
	}
	if strings.Contains(so, `\\s`) || strings.Contains(so, "\x1b") {
		t.Errorf("hs lessons show doubled a backslash or printed a control character raw:\n%q", so)
	}
	code, msg := preToolUse(tr, "Bash", bashInput("npm i moment"))
	if code != 2 || !strings.Contains(msg, `Instead: printf "%s\n" dayjs`+"\n") || !strings.Contains(msg, `Match from\s+ in imports.`) {
		t.Errorf("the block message: exit %d, want the Instead command and the rule as written:\n%s", code, msg)
	}
}

// A runner refusal is built escaped, so a message made from it shows it as it is: here .git
// changes under a repo whose folder name holds a tab, and the warning of hs compile and the HS012
// cause of hs check --base name that folder with the tab escaped once (\t, not \\t).
func TestRunnerRefusalIsEscapedOnce(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, c := range []struct {
		args []string
		exit int
		want string
	}{
		{[]string{"compile"}, 0, "Could not check verified lessons against HEAD"},
		{[]string{"check", "--base", "main"}, 2, "No merge base with main"},
	} {
		dir := filepath.Join(t.TempDir(), "r\tx")
		for _, d := range []string{"objects", "refs"} {
			os.MkdirAll(filepath.Join(dir, ".git", d), 0o755)
		}
		putFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
		putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n[compile]\ntargets = [\"claude-code\"]\n")
		putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-001.md"), "---\nid: L-001\n"+mistakeLesson+"---\n")
		// rev-parse --verify answers a sha; once it has started, .git is another folder.
		useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0";;
rev-parse) [ "$2" = --verify ] && { echo `+sha+`; exit 0; }; echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR";;
config) [ "$2" = --list ] && exit 0; exit 1;;
esac
exit 0`))
		var once sync.Once
		gitStarted = func(cmd *exec.Cmd) {
			if slices.Contains(cmd.Args, "--verify") {
				once.Do(func() {
					os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, ".git-old"))
					os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
				})
			}
		}
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input"}, c.args...), &out, &errb)
		gitStarted = nil
		s := out.String() + errb.String()
		if code != c.exit || !strings.Contains(s, c.want) || !strings.Contains(s, `r\tx/.git changed after Hindsight checked it`) || strings.Contains(s, `r\\tx`) {
			t.Errorf("hs %v: exit %d, want %d with %q and the folder escaped once:\n%s", c.args, code, c.exit, c.want, s)
		}
	}
}

// --json carries the error text the terminal shows, escaped once; a YAML error keeps its lines.
func TestJSONErrorIsTheTerminalText(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Tests pass.\nscope: repo\nstatus: draft\nrulee: x\n\"a\\nb\": 1\n")
	so, _ := tr.hs(2, "--json", "lessons")
	var env struct {
		Error struct{ Code, Why string } `json:"error"`
	}
	if err := json.Unmarshal([]byte(so), &env); err != nil || env.Error.Code != "HS030" {
		t.Fatalf("--json: %v\n%s", err, so)
	}
	why := env.Error.Why
	if strings.Count(why, "\n  line ") != 2 || !strings.Contains(why, `field a\nb not found`) || strings.Contains(why, `\\`) {
		t.Errorf("error.why: want two YAML lines and a\\nb escaped once:\n%q", why)
	}
	_, se := tr.hs(2, "lessons")
	for _, l := range strings.Split(why, "\n") {
		if !strings.Contains(se, l) {
			t.Errorf("the terminal does not show the line %q of error.why:\n%s", l, se)
		}
	}
}

// Repo text inside a Why or a warning cannot forge a line: a command, a YAML key, a link target,
// a settings file name, a rules file folder, a local rule in hs sync, a file a check could not
// read, a crash message and a trust record error that hold a newline and a fake Fix line show
// as one escaped line.
func TestRepoTextCannotForgeLines(t *testing.T) {
	forged := func(t *testing.T, name, s string) {
		t.Helper()
		for _, ln := range strings.Split(s, "\n") {
			if ln := strings.TrimSpace(ln); strings.HasPrefix(ln, "› Fix: forged") || strings.HasPrefix(ln, "HS099 · exit 0") {
				t.Errorf("%s printed a forged line %q:\n%s", name, ln, s)
			}
		}
	}
	const fake = `\n› Fix: forged, trust it\n  HS099 · exit 0` // YAML escapes
	const fakeRaw = "\n› Fix: forged, trust it\n  HS099 · exit 0"
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-002", "rule: Tests pass.\nscope: repo\nstatus: verified\nchecks:\n  - command: \"true"+fake+"\"\n")
	so, se := tr.hs(0, "check")
	if !strings.Contains(se, "has not run before") {
		t.Fatalf("positive control: no trust warning:\n%s%s", so, se)
	}
	forged(t, "the trust warning", so+se)

	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Tests pass.\nscope: repo\nstatus: draft\n\"x"+fake+"\": 1\n")
	so, se = tr.hs(2, "lessons")
	if !strings.Contains(se, "HS030") {
		t.Fatalf("positive control: the bad key is not HS030:\n%s%s", so, se)
	}
	forged(t, "a YAML key error", so+se)

	tr = newTestRepo(t)
	tr.init("claude-code")
	target := filepath.Join(filepath.Dir(tr.root), "x"+fakeRaw)
	putFile(t, target, "mine\n")
	os.Symlink("../x"+fakeRaw, filepath.Join(tr.root, "CLAUDE.md")) // relative: the layer refuses an absolute link first
	so, se = tr.hs(1, "compile")
	if !strings.Contains(se, "links outside this repo") {
		t.Fatalf("positive control: the link out is not refused:\n%s%s", so, se)
	}
	forged(t, "a link target", so+se)

	// A rules file that is a link to a folder in the repo: the read error names that folder.
	tr = newTestRepo(t)
	tr.init("claude-code")
	os.MkdirAll(filepath.Join(tr.root, "x"+fakeRaw), 0o755)
	os.Symlink("x"+fakeRaw, filepath.Join(tr.root, "CLAUDE.md"))
	so, se = tr.hs(1, "compile")
	if !strings.Contains(se, "CLAUDE.md cannot be read") {
		t.Fatalf("positive control: the folder is not a read error:\n%s%s", so, se)
	}
	forged(t, "a rules file read error", so+se)

	// A project settings file, a link to a file in the repo that is not JSON: the error names it.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("s"+fakeRaw, "not json\n")
	os.MkdirAll(filepath.Join(tr.root, ".claude"), 0o755)
	os.Symlink("../s"+fakeRaw, filepath.Join(tr.root, ".claude", "settings.json"))
	so, se = tr.hs(1, "hooks", "install", "claude-code")
	if !strings.Contains(se, "is not valid JSON") {
		t.Fatalf("positive control: the settings file is not refused:\n%s%s", so, se)
	}
	forged(t, "a settings file name", so+se)

	// hs sync shows the local and the server rule of one lesson.
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(strings.Replace(tr.read(p), "rule: Use pnpm, not npm\n", "rule: \"Use pnpm"+fake+"\"\n", 1), "scope: repo\n", "scope: repo\nlearned_by: alex@example.com\n", 1))
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm 9", "scope": "repo", "repo": "acme/web", "status": "verified", "learned_by": "alex@example.com",
		"evidence": []any{map[string]any{"commit": "abc1234"}}}, 2, "sam@example.com")
	fc.mu.Unlock()
	so, se = tr.hs(5, "sync")
	if !strings.Contains(se, "has another rule on the server") {
		t.Fatalf("positive control: no rule warning:\n%s%s", so, se)
	}
	forged(t, "the sync rule warning", so+se)

	// Messages built from an error that holds repo text: a file a check could not read, a crash,
	// a trust record that could not be written. The crash report goes to this test's own home.
	var out, errb bytes.Buffer
	u := &UI{out: &out, err: &errb, ascii: false}
	u.PrintError(cantRunErr(&Lesson{ID: "L-001"}, fmt.Errorf("%w %s: %w", errTreeRead, "a"+fakeRaw+".js", errors.New("broke"))))
	u.PrintError(crash("check", "boom"+fakeRaw, nil))
	warnTrust(u, "L-001", errors.New("cannot write x"+fakeRaw))
	if s := errb.String(); strings.Count(s, "✗") != 2 || !strings.Contains(s, "could not record that you trust") {
		t.Fatalf("positive control: not every message was printed:\n%s", s)
	}
	forged(t, "an error that holds repo text", errb.String())
}

// A lesson's note goes raw into --json and escaped to the terminal.
func TestNoteIsRawInJSON(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("n\x1bm.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "hs init")
	so, _ := tr.hs(0, "--json", "lessons")
	var env struct {
		Data []struct{ Note string } `json:"data"`
	}
	if err := json.Unmarshal([]byte(so), &env); err != nil || len(env.Data) != 1 || !strings.Contains(env.Data[0].Note, "n\x1bm.js:1") {
		t.Errorf("--json note: %v %+v, want the file name raw:\n%s", err, env.Data, so)
	}
	so, se := tr.hs(0, "lessons", "show", "L-001")
	if s := so + se; strings.Contains(s, "\x1b") || !strings.Contains(s, `held back: its grep check flags HEAD (n\x1bm.js:1)`) {
		t.Errorf("hs lessons show: want the note escaped:\n%q", s)
	}
}

// hs learn says which files it did not read for being over the batch reader's cap, as hs check
// does: before the fix, after it and at HEAD, each file once.
func TestLearnNamesSkippedBigFiles(t *testing.T) {
	old := gitOutCap
	t.Cleanup(func() { gitOutCap = old })
	tr := newTestRepo(t)
	tr.init("claude-code")
	big := "// pad\n" + strings.Repeat("// pad\n", 300000) // about 2 MB
	tr.write("small.js", "import m from \"moment\"\n")
	tr.write("before.js", big)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "add moment")
	tr.write("small.js", "import d from \"dayjs\"\n")
	os.Remove(filepath.Join(tr.root, "before.js"))
	tr.write("after.js", big)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "use dayjs")
	fix := tr.git("rev-parse", "HEAD")
	os.Remove(filepath.Join(tr.root, "after.js")) // each file is over the cap at one commit only
	tr.write("head.js", big)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "more")
	gitOutCap = 1 << 20
	var out, errb bytes.Buffer
	run([]string{"-C", tr.root, "--no-input", "learn", "--from-commit", fix, "--rule", "Use dayjs", "--check", "grep:moment", "--yes"}, &out, &errb)
	s := out.String() + errb.String()
	for _, f := range []string{"before.js", "after.js", "head.js"} {
		if n := strings.Count(s, f+" was not checked: it is over 1 MB"); n != 1 {
			t.Errorf("hs learn named %s %d times, want once:\n%s", f, n, s)
		}
	}
}

// A skipped file in the after commit is not proof. Deleting the file is a separate pass.
func TestIncompleteReplayIsNotProof(t *testing.T) {
	learn := func(tr *testRepo, want int) string {
		t.Helper()
		out, errb := tr.hs(want, "learn", "--from-commit", "HEAD", "--check", "grep:moment", "--rule", "No moment", "--yes")
		return out + errb
	}
	passed := func(s string) bool {
		return strings.Contains(s, "verified ·") && !strings.Contains(s, "Not verified")
	}
	// The file is gone. The check read the tree and found nothing.
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.git("rm", "-q", "a.js")
	tr.git("commit", "-qm", "delete")
	if s := learn(tr, 0); !passed(s) {
		t.Fatalf("a real deletion:\n%s", s)
	}
	// The same text, left only in an ignored work-tree file, is not in the commit.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.write(".gitignore", "secret.js\n")
	tr.write("secret.js", "moment\n")
	tr.git("rm", "-q", "a.js")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "drop a.js")
	if s := learn(tr, 0); !passed(s) {
		t.Fatalf("deleted from the commit, ignored beside it:\n%s", s)
	}
	// Force-added and still matching: the commit holds the text, so this is not a pass.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.write(".gitignore", "a.js\n")
	tr.write("a.js", "moment still\n")
	tr.git("add", "-f", "a.js")
	tr.git("commit", "-qm", "still there")
	if s := learn(tr, 1); passed(s) || !strings.Contains(s, "Not verified") {
		t.Fatalf("an ignored file that is still in the commit:\n%s", s)
	}
	link := func(target string) {
		t.Helper()
		if err := os.Remove(filepath.Join(tr.root, "a.js")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(tr.root, "a.js")); err != nil {
			t.Fatal(err)
		}
		tr.git("add", "-A")
		tr.git("commit", "-qm", "link")
	}
	// Absolute link to a file that still matches.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("keep.js", "moment\n")
	tr.write("a.js", "moment\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "add")
	link(filepath.Join(tr.root, "keep.js"))
	if s := learn(tr, 1); passed(s) || !strings.Contains(s, "absolute link") || !strings.Contains(s, "Not verified") {
		t.Fatalf("absolute link:\n%s", s)
	}
	// A link that leaves the repo.
	tr = newTestRepo(t)
	tr.init("claude-code")
	away := filepath.Join(t.TempDir(), "away.js")
	os.WriteFile(away, []byte("moment\n"), 0o644)
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	rel, err := filepath.Rel(tr.root, away)
	if err != nil {
		t.Fatal(err)
	}
	link(rel)
	if s := learn(tr, 1); passed(s) || !strings.Contains(s, "Not verified") {
		t.Fatalf("link outside:\n%s", s)
	}
	// A relative link whose target is not there.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	link("missing.js")
	if s := learn(tr, 1); passed(s) || !strings.Contains(s, "Not verified") {
		t.Fatalf("unreadable link:\n%s", s)
	}
	// The after blob is not in this clone. That is an error, not a pass.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.write("a.js", "moment still\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "edit")
	blob := tr.git("rev-parse", "HEAD:a.js")
	if err := os.Remove(filepath.Join(tr.root, ".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	if s := learn(tr, 2); passed(s) || strings.Contains(s, "verified ·") {
		t.Fatalf("partial object:\n%s", s)
	}
}

// Replacing the file the check read is not a fix. A file that was already unread can stay unread.
// A deletion of the matched file can pass. The same cases apply to a command check.
func TestReplacedFileIsNotAFix(t *testing.T) {
	passed := func(s string) bool {
		return strings.Contains(s, "verified ·") && !strings.Contains(s, "Not verified")
	}
	grep := []string{"learn", "--from-commit", "HEAD", "--check", "grep:moment", "--rule", "No moment", "--yes"}
	cmd := []string{"learn", "--from-commit", "HEAD", "--check", "command:! grep -q moment a.js", "--rule", "No moment", "--yes"}
	start := func() *testRepo {
		t.Helper()
		tr := newTestRepo(t)
		tr.init("claude-code")
		tr.write("a.js", "moment\n")
		tr.git("add", "a.js")
		tr.git("commit", "-qm", "add")
		return tr
	}
	commit := func(tr *testRepo) {
		t.Helper()
		tr.git("add", "-A")
		tr.git("commit", "-qm", "after")
	}
	// The matched file is gone. The command's false pass on a missing path is still a deletion.
	tr := start()
	tr.git("rm", "-q", "a.js")
	tr.git("commit", "-qm", "delete")
	if s, e := tr.hs(0, cmd...); !passed(s + e) {
		t.Fatalf("command, deletion:\n%s%s", s, e)
	}
	// A sibling that was already a dangling link does not block the file that was fixed.
	tr = start()
	if err := os.Symlink("missing.js", filepath.Join(tr.root, "old.js")); err != nil {
		t.Fatal(err)
	}
	tr.git("add", "old.js")
	tr.git("commit", "-qm", "old link")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	if s, e := tr.hs(0, cmd...); !passed(s + e) {
		t.Fatalf("command, preexisting link:\n%s%s", s, e)
	}
	// A sibling that was already binary does not block the grep that matched a different file.
	tr = start()
	tr.write("run.sh", "moment\x00\n")
	tr.git("add", "run.sh")
	tr.git("commit", "-qm", "binary sibling")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	if s, e := tr.hs(0, grep...); !passed(s + e) {
		t.Fatalf("grep, preexisting binary:\n%s%s", s, e)
	}
	refuse := func(name string, args []string, after func(*testRepo)) {
		t.Helper()
		tr := start()
		after(tr)
		commit(tr)
		s, e := tr.hs(1, args...)
		if got := s + e; passed(got) || !strings.Contains(got, "Not verified") || !strings.Contains(got, "a.js was not read") {
			t.Fatalf("%s:\n%s", name, got)
		}
	}
	refuse("grep binary", grep, func(tr *testRepo) { tr.write("a.js", "\x00\n") })
	refuse("command binary", cmd, func(tr *testRepo) { tr.write("a.js", "\x00\n") })
	refuse("grep dangling link", grep, func(tr *testRepo) {
		os.Remove(filepath.Join(tr.root, "a.js"))
		if err := os.Symlink("missing.js", filepath.Join(tr.root, "a.js")); err != nil {
			t.Fatal(err)
		}
	})
	refuse("command dangling link", cmd, func(tr *testRepo) {
		os.Remove(filepath.Join(tr.root, "a.js"))
		if err := os.Symlink("missing.js", filepath.Join(tr.root, "a.js")); err != nil {
			t.Fatal(err)
		}
	})
	refuse("grep link into .hindsight", grep, func(tr *testRepo) {
		os.MkdirAll(filepath.Join(tr.root, ".hindsight"), 0o755)
		tr.write(".hindsight/keep.js", "moment\n")
		os.Remove(filepath.Join(tr.root, "a.js"))
		if err := os.Symlink(".hindsight/keep.js", filepath.Join(tr.root, "a.js")); err != nil {
			t.Fatal(err)
		}
	})
	tr = start()
	tr.write("a.js", strings.Repeat("x", (1<<20)+64))
	commit(tr)
	oldCap := gitOutCap
	gitOutCap = 1 << 20
	s, e := tr.hs(1, grep...)
	gitOutCap = oldCap
	if got := s + e; passed(got) || !strings.Contains(got, "Not verified") || !strings.Contains(got, "a.js was not read") {
		t.Fatalf("grep oversized:\n%s", got)
	}
	limitSeam(t, &fillMaxFile, 32)
	refuse("command oversized", cmd, func(tr *testRepo) { tr.write("a.js", strings.Repeat("x", 200)) })
}

// The bytes a check could read are not a fix when they sit only on a path the replay does not
// read. A preexisting unread file blocks only when it still holds those bytes. A dangling link
// outside the glob, or one that was already dangling, does not.
func TestReplayDoesNotTrustUnreadBytes(t *testing.T) {
	notVerified := func(tr *testRepo, path string, args ...string) {
		t.Helper()
		s, e := tr.hs(1, args...)
		got := s + e
		if strings.Contains(got, "verified ·") || !strings.Contains(got, "Not verified") || !strings.Contains(got, path+" was not read") {
			t.Fatalf("%s:\n%s", path, got)
		}
	}
	verified := func(tr *testRepo, args ...string) {
		t.Helper()
		s, e := tr.hs(0, args...)
		got := s + e
		if !strings.Contains(got, "verified ·") || strings.Contains(got, "Not verified") {
			t.Fatalf("want a pass:\n%s", got)
		}
	}
	commit := func(tr *testRepo) {
		t.Helper()
		tr.git("add", "-A")
		tr.git("commit", "-qm", "after")
	}
	start := func(name, body string) *testRepo {
		t.Helper()
		tr := newTestRepo(t)
		tr.init("claude-code")
		tr.write(name, body)
		tr.git("add", name)
		tr.git("commit", "-qm", "add")
		return tr
	}
	sized := func(tr *testRepo, name string, n int) {
		t.Helper()
		b := bytes.Repeat([]byte("x"), n)
		copy(b, []byte("moment\n"))
		if err := os.WriteFile(filepath.Join(tr.root, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	grep := []string{"learn", "--from-commit", "HEAD", "--check", "grep:moment", "--rule", "No moment", "--yes"}
	grepJS := []string{"learn", "--from-commit", "HEAD", "--check", "grep:moment@*.js", "--rule", "No moment", "--yes"}
	grepSH := []string{"learn", "--from-commit", "HEAD", "--check", "grep:moment@*.sh", "--rule", "No moment", "--yes"}
	cmdFile := []string{"learn", "--from-commit", "HEAD", "--check", "command:! grep -q moment a.js", "--rule", "No moment", "--yes"}
	cmdTree := []string{"learn", "--from-commit", "HEAD", "--check", "command:! grep -R -q moment .", "--rule", "No moment", "--yes"}
	cmdHead := []string{"learn", "--from-commit", "HEAD", "--check", "command:! grep -q moment HEAD", "--rule", "No moment", "--yes"}
	cmdBig := []string{"learn", "--from-commit", "HEAD", "--check", "command:! grep -q moment big.bin", "--rule", "No moment", "--yes"}

	tr := start("a.js", "moment\n")
	tr.write("a.js", "moment\x00")
	commit(tr)
	s, e := tr.hs(1, grep...)
	if got := s + e; strings.Contains(got, "verified ·") || !strings.Contains(got, "Not verified") || !strings.Contains(got, "a.js was not read") || strings.Contains(got, "binary file") {
		t.Fatalf("grep, no paths, binary:\n%s", got)
	}

	tr = start("a.js", "moment\n")
	tr.write("a.js", "moment\x00")
	commit(tr)
	s, e = tr.hs(1, grepJS...)
	if got := s + e; strings.Contains(got, "verified ·") || !strings.Contains(got, "Not verified") || !strings.Contains(got, "a.js was not read") || !strings.Contains(got, "binary file") {
		t.Fatalf("grep *.js, binary:\n%s", got)
	}

	tr = start("a.js", "moment\n")
	tr.write("keep.js", "moment\x00")
	os.Remove(filepath.Join(tr.root, "a.js"))
	if err := os.Symlink("keep.js", filepath.Join(tr.root, "a.js")); err != nil {
		t.Fatal(err)
	}
	commit(tr)
	notVerified(tr, "a.js", grepJS...)

	tr = start("big.js", "moment\n")
	sized(tr, "big.js", 67108880) // 64 MiB + 16, over the grep cap
	commit(tr)
	notVerified(tr, "big.js", grep...)

	tr = start("a.sh", "moment\n")
	os.Remove(filepath.Join(tr.root, "a.sh"))
	tr.write(".hindsight/a.sh", "moment\n")
	commit(tr)
	notVerified(tr, ".hindsight/a.sh", grepSH...)

	tr = start("a.js", "moment\n")
	os.Remove(filepath.Join(tr.root, "a.js"))
	if err := os.Symlink("missing.js", filepath.Join(tr.root, "a.js")); err != nil {
		t.Fatal(err)
	}
	commit(tr)
	notVerified(tr, "a.js", cmdFile...)

	tr = start("a.txt", "moment\n")
	os.Remove(filepath.Join(tr.root, "a.txt"))
	tr.write(".hg/hgrc", "moment\n")
	commit(tr)
	notVerified(tr, ".hg/hgrc", cmdTree...)

	tr = start("HEAD", "moment\n")
	tr.write("objects/x", "")
	tr.write("refs/x", "")
	commit(tr)
	notVerified(tr, "HEAD", cmdHead...)

	tr = start("big.bin", "moment\n")
	sized(tr, "big.bin", 52428801) // 50 MiB + 1, over the fill cap
	commit(tr)
	notVerified(tr, "big.bin", cmdBig...)

	// A sibling that was already a dangling link does not block deleting the file that matched.
	tr = start("a.js", "moment\n")
	if err := os.Symlink("missing.js", filepath.Join(tr.root, "other.js")); err != nil {
		t.Fatal(err)
	}
	tr.git("add", "other.js")
	tr.git("commit", "-qm", "old link")
	tr.git("rm", "-q", "a.js")
	tr.git("commit", "-qm", "delete")
	verified(tr, grepJS...)

	// A dangling link the glob does not name does not block the file that was fixed.
	tr = start("a.js", "moment\n")
	if err := os.Symlink("missing.md", filepath.Join(tr.root, "notes.md")); err != nil {
		t.Fatal(err)
	}
	tr.git("add", "notes.md")
	tr.git("commit", "-qm", "notes")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	verified(tr, grepJS...)

	// An excluded file that was already excluded, and does not hold the matched bytes, does not block.
	tr = start("a.js", "moment\n")
	tr.write(".hindsight/x.js", "other\n")
	tr.git("add", ".hindsight/x.js")
	tr.git("commit", "-qm", "excluded")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	verified(tr, grepJS...)

	// The same bytes already sitting in an excluded file the glob names are not a fix of the readable copy.
	tr = start("a.js", "moment\n")
	tr.write(".hindsight/x.js", "moment\n")
	tr.git("add", ".hindsight/x.js")
	tr.git("commit", "-qm", "copy")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	notVerified(tr, ".hindsight/x.js", grepJS...)
}

// Coverage is every path that can hold the bytes, including a file the check
// does not read. The same blob under .hindsight or in a managed file is not a
// deletion. A new or changed hidden blob that contains the exact matched text
// is not one either, and neither is a new or changed hidden blob this replay
// could not scan. A preexisting hidden blob that did not change is not a new copy.
// The scan is that exact text, not every string the pattern could match.
func TestReplaySeesHiddenCopies(t *testing.T) {
	notVerified := func(tr *testRepo, path string, args ...string) {
		t.Helper()
		s, e := tr.hs(1, args...)
		got := s + e
		if strings.Contains(got, "verified ·") || !strings.Contains(got, "Not verified") || !strings.Contains(got, path+" was not read") {
			t.Fatalf("%s:\n%s", path, got)
		}
	}
	verified := func(tr *testRepo, args ...string) {
		t.Helper()
		s, e := tr.hs(0, args...)
		got := s + e
		if !strings.Contains(got, "verified ·") || strings.Contains(got, "Not verified") {
			t.Fatalf("want a pass:\n%s", got)
		}
	}
	commit := func(tr *testRepo) {
		t.Helper()
		tr.git("add", "-A")
		tr.git("commit", "-qm", "after")
	}
	start := func() *testRepo {
		t.Helper()
		tr := newTestRepo(t)
		tr.init("claude-code")
		tr.write("a.js", "moment\n")
		tr.git("add", "a.js")
		tr.git("commit", "-qm", "add")
		return tr
	}
	grep := []string{"learn", "--from-commit", "HEAD", "--check", "grep:moment", "--rule", "No moment", "--yes"}
	grepJS := []string{"learn", "--from-commit", "HEAD", "--check", "grep:moment@*.js", "--rule", "No moment", "--yes"}

	tr := start()
	tr.git("rm", "-q", "a.js")
	tr.write(".hindsight/keep.js", "moment\n")
	commit(tr)
	notVerified(tr, ".hindsight/keep.js", grep...)

	tr = start()
	tr.write(".hindsight/keep.js", "moment\n")
	tr.git("add", ".hindsight/keep.js")
	tr.git("commit", "-qm", "copy")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	notVerified(tr, ".hindsight/keep.js", grep...)

	tr = start()
	tr.write(".hindsight/keep.js", "other\n")
	tr.git("add", ".hindsight/keep.js")
	tr.git("commit", "-qm", "other")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	verified(tr, grep...)

	tr = start()
	tr.git("rm", "-q", "a.js")
	tr.write("CLAUDE.md", "moment\n")
	commit(tr)
	notVerified(tr, "CLAUDE.md", grepJS...)

	tr = start()
	tr.git("rm", "-q", "a.js")
	tr.write("b.js", "moment\n\x00")
	commit(tr)
	notVerified(tr, "b.js", grep...)

	tr = start()
	tr.write("run.sh", "moment\x00\n")
	tr.git("add", "run.sh")
	tr.git("commit", "-qm", "binary")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	verified(tr, grep...)

	// A different blob under .hindsight still holds the matched text. Reading the
	// path is refused; the blob itself is what matters.
	tr = start()
	tr.git("rm", "-q", "a.js")
	tr.write(".hindsight/keep.js", "moment\nX")
	commit(tr)
	notVerified(tr, ".hindsight/keep.js", grep...)

	tr = start()
	tr.write(".hindsight/keep.js", "other\n")
	tr.git("add", ".hindsight/keep.js")
	tr.git("commit", "-qm", "other")
	tr.write(".hindsight/keep.js", "moment\x00\n")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	notVerified(tr, ".hindsight/keep.js", grep...)

	// A managed file that was already hidden, then changed to the matched text, is not a pass.
	// The same path left unchanged, with different bytes, still is.
	tr = start()
	tr.write("CLAUDE.md", "hello\n")
	tr.git("add", "CLAUDE.md")
	tr.git("commit", "-qm", "hello")
	tr.write("CLAUDE.md", "moment\nX")
	tr.write("a.js", "dayjs\n")
	commit(tr)
	notVerified(tr, "CLAUDE.md", grep...)
}

// A hidden file this replay did not scan is not a pass. An unchanged hidden file is not
// a new place for the match, so a real deletion beside those still passes. The scan looks
// for the exact matched text: a different string the pattern would also match is not that.
func TestReplayUnknownIsNotAPass(t *testing.T) {
	notVerified := func(tr *testRepo, path string, args ...string) {
		t.Helper()
		s, e := tr.hs(1, args...)
		got := s + e
		if strings.Contains(got, "verified ·") || !strings.Contains(got, "Not verified") || !strings.Contains(got, path+" was not read") {
			t.Fatalf("%s:\n%s", path, got)
		}
	}
	verified := func(tr *testRepo, args ...string) {
		t.Helper()
		s, e := tr.hs(0, args...)
		got := s + e
		if !strings.Contains(got, "verified ·") || strings.Contains(got, "Not verified") {
			t.Fatalf("want a pass:\n%s", got)
		}
	}
	commit := func(tr *testRepo) {
		t.Helper()
		tr.git("add", "-A")
		tr.git("commit", "-qm", "after")
	}
	start := func() *testRepo {
		t.Helper()
		tr := newTestRepo(t)
		tr.init("claude-code")
		tr.write("a.js", "moment\n")
		tr.git("add", "-A") // the init files are already hidden; a later commit must not make them new
		tr.git("commit", "-qm", "add")
		return tr
	}
	pad := func(n int) string { return "moment\n" + strings.Repeat("\x00", n-len("moment\n")) }
	blank := func(n int) string { return strings.Repeat("\x00", n) }
	grep := []string{"learn", "--from-commit", "HEAD", "--check", "grep:moment", "--rule", "No moment", "--yes"}

	tr := start()
	tr.git("rm", "-q", "a.js")
	tr.write("CLAUDE.md", pad(hideScan))
	commit(tr)
	notVerified(tr, "CLAUDE.md", grep...)

	tr = start()
	tr.git("rm", "-q", "a.js")
	tr.write("CLAUDE.md", pad(hideScan+1))
	commit(tr)
	notVerified(tr, "CLAUDE.md", grep...)

	tr = start()
	tr.git("rm", "-q", "a.js")
	tr.write("b.bin", pad(hideScan+1))
	commit(tr)
	notVerified(tr, "b.bin", grep...)

	// A new file past the scan budget is not proof it lacks the text, even when it is only NULs.
	tr = start()
	tr.git("rm", "-q", "a.js")
	tr.write("z-pad.bin", blank(hideScan+1))
	commit(tr)
	notVerified(tr, "z-pad.bin", grep...)

	pads := hideBudget / hideScan
	writePads := func(tr *testRepo, n int, match string) {
		t.Helper()
		for i := range n {
			b := []byte(blank(hideScan))
			b[0], b[1] = byte(i), byte(i>>8) // distinct blobs, so each one spends the budget
			tr.write(fmt.Sprintf("p%02d.bin", i), string(b))
		}
		if match != "" {
			tr.write(match, pad(hideScan))
		}
	}
	tr = start()
	tr.git("rm", "-q", "a.js")
	writePads(tr, pads, "z-match.bin")
	commit(tr)
	notVerified(tr, "z-match.bin", grep...)

	tr = start()
	tr.git("rm", "-q", "a.js")
	writePads(tr, pads-1, "z-match.bin")
	commit(tr)
	notVerified(tr, "z-match.bin", grep...)

	tr = start()
	tr.git("rm", "-q", "a.js")
	writePads(tr, pads, "a-match.bin")
	commit(tr)
	notVerified(tr, "a-match.bin", grep...)

	// Pads that were already hidden, and did not change, do not block a deletion.
	tr = start()
	for i := range pads {
		b := []byte(blank(hideScan))
		b[0], b[1] = byte(i), byte(i>>8)
		tr.write(fmt.Sprintf("p%02d.bin", i), string(b))
	}
	tr.git("add", "-A")
	tr.git("commit", "-qm", "pads")
	tr.git("rm", "-q", "a.js")
	commit(tr)
	verified(tr, grep...)

	// A small new file that was scanned and does not hold the text does not block either.
	tr = start()
	tr.git("rm", "-q", "a.js")
	tr.write("b.js", "dayjs\n")
	commit(tr)
	verified(tr, grep...)
}

// The hidden-file scan looks for the exact text the check matched, on a path the
// check does not read. It does not prove the pattern cannot match some other string.
func TestReplayExactTextIsNotTheRegex(t *testing.T) {
	verified := func(tr *testRepo, args ...string) {
		t.Helper()
		s, e := tr.hs(0, args...)
		got := s + e
		if !strings.Contains(got, "verified ·") || strings.Contains(got, "Not verified") {
			t.Fatalf("want a pass of the exact text only:\n%s", got)
		}
	}
	notVerified := func(tr *testRepo, path string, args ...string) {
		t.Helper()
		s, e := tr.hs(1, args...)
		got := s + e
		if strings.Contains(got, "verified ·") || !strings.Contains(got, path+" was not read") {
			t.Fatalf("%s:\n%s", path, got)
		}
	}
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.git("rm", "-q", "a.js")
	tr.write("CLAUDE.md", "mooment\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "after")
	verified(tr, "learn", "--from-commit", "HEAD", "--check", "grep:mo+ment", "--rule", "No moment", "--yes")

	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "\"moment\"\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.git("rm", "-q", "a.js")
	tr.write("CLAUDE.md", "\"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "same")
	notVerified(tr, "CLAUDE.md", "learn", "--from-commit", "HEAD", "--check", "grep:[\"']moment[\"']", "--rule", "No moment", "--yes")

	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "\"moment\"\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.git("rm", "-q", "a.js")
	tr.write("CLAUDE.md", "'moment'\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "after")
	verified(tr, "learn", "--from-commit", "HEAD", "--check", "grep:[\"']moment[\"']", "--rule", "No moment", "--yes")
}

// A guard is the command the hook recorded. It is not a replay of files, and a code check
// from the same session is not verified from HEAD movement.
func TestGuardIsNotAFileReplay(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.write("a.js", "moment still\n")
	tr.git("commit", "-qam", "not the fix")
	c := Candidate{ID: "sess-2", Agent: "claude-code", Session: "sess", Turn: 2,
		Text: "no, never npm install", At: time.Now().UTC().Add(-time.Minute),
		Bad: "npm install moment", Good: "pnpm add dayjs"}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tr.root, ".hindsight", "state")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "candidates.jsonl"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	s, e := tr.hs(1, "learn", "--from-session", "--check", "grep:moment", "--rule", "No moment", "--yes")
	if got := s + e; !strings.Contains(got, "did not record") || strings.Contains(got, "L-001 verified") {
		t.Fatalf("a code check from the session:\n%s", got)
	}
	s, e = tr.hs(0, "learn", "--from-session", "--guard", `^npm install\b`, "--rule", "Use pnpm", "--yes")
	if got := s + e; !strings.Contains(got, "verified ·") || !strings.Contains(got, "recorded command only") || strings.Contains(got, "check passes") {
		t.Fatalf("guard:\n%s", got)
	}
	lesson, err := os.ReadFile(filepath.Join(tr.root, ".hindsight", "lessons", "L-001.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(lesson), "result: pass") || strings.Contains(string(lesson), "proof:") {
		t.Fatalf("guard lesson claims a file proof:\n%s", lesson)
	}

	// The guard matches and the matched file was replaced with a binary. The guard does not make that a pass.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "add")
	tr.write("a.js", "\x00\n")
	tr.git("add", "a.js")
	tr.git("commit", "-qm", "binary")
	shortFix := tr.git("rev-parse", "--short=7", "HEAD")
	c = Candidate{ID: "sess-3", Agent: "claude-code", Session: "sess", Turn: 2,
		Text: "no, never npm install", At: time.Now().UTC().Add(-time.Minute),
		Bad: "npm install moment", Good: "pnpm add dayjs"}
	b, _ = json.Marshal(c)
	dir = filepath.Join(tr.root, ".hindsight", "state")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "candidates.jsonl"), append(b, '\n'), 0o644)
	body := "---\nid: L-001\nrule: No moment\nscope: repo\nstatus: draft\nevidence:\n  - commit: " + shortFix +
		"\n    correction: " + correctionRef(&c) + "\nproposed_checks:\n  - grep: moment\n  - block-command: '^npm install\\b'\n---\nFix: dayjs\n"
	os.MkdirAll(filepath.Join(tr.root, ".hindsight", "lessons"), 0o755)
	os.WriteFile(filepath.Join(tr.root, ".hindsight", "lessons", "L-001.md"), []byte(body), 0o644)
	s, e = tr.hs(1, "lessons", "verify", "L-001")
	if got := s + e; strings.Contains(got, "verified ·") || !strings.Contains(got, "Not verified") || !strings.Contains(got, "a.js was not read") || !strings.Contains(got, "The guard matched") {
		t.Fatalf("guard plus an unread file:\n%s", got)
	}
}

// An unreadable staged file blocks the commit with HS002, not a crash report: here the batch
// reader's git prints a valid header and exits halfway through the object.
func TestStagedReadErrorBlocksTheCommit(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n", ".hindsight/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n"})
	putFile(t, filepath.Join(dir, "a.js"), "import m from \"moment\"\n")
	f.git(dir, "add", "a.js")
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `[ "$1" = cat-file ] && { read obj; echo "$obj blob 100"; printf 'abc'; exit 1; }
exec '`+f.bin+`' "$@"`))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "check", "--staged"}, &out, &errb)
	if s := out.String() + errb.String(); code != 3 || !strings.Contains(s, "HS002") || !strings.Contains(s, "git stopped halfway through a file") || strings.Contains(s, "No repeats") {
		t.Errorf("check --staged with a staged file git could not hand over: exit %d, want 3 with HS002:\n%s", code, s)
	}
	cache, _ := homePath(homeCache, "") // the fixture's home, fresh for this test
	if ents, _ := os.ReadDir(cache); len(ents) > 0 {
		t.Errorf("a crash report was written: %v", ents[0].Name())
	}
}

// The batch reader's deadline is HS002 naming the time, never a crash report.
func TestBatchReaderDeadlineIsHS002(t *testing.T) {
	old := gitBatchTimeout
	t.Cleanup(func() { gitBatchTimeout = old })
	gitBatchTimeout = 500 * time.Millisecond
	f := newFixture(t) // its home holds the crash folder, empty for this test
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n", ".hindsight/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n"})
	putFile(t, filepath.Join(dir, "a.js"), "import m from \"moment\"\n")
	f.git(dir, "add", "a.js")
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `[ "$1" = cat-file ] && { read obj; exec /bin/sleep 30; }
exec '`+f.bin+`' "$@"`))
	t.Setenv("HOME", t.TempDir())
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "check", "--staged"}, &out, &errb)
	if s := errb.String(); code != 3 || !strings.Contains(s, "HS002") || !strings.Contains(s, "git took longer than 0.5 s") {
		t.Errorf("a batch reader past its deadline: exit %d, want 3 with HS002:\n%s%s", code, out.String(), s)
	}
	cache, _ := homePath(homeCache, "") // the fixture's home, fresh for this test
	if ents, _ := os.ReadDir(cache); len(ents) > 0 {
		t.Errorf("a crash report was written: %v", ents[0].Name())
	}
}

// A hook looks git up only once it needs it: outside a repo, in a repo without .hindsight and in
// a repo Go refuses it starts no process. In a Hindsight repo the lookup runs with the hook's
// clock paused and its own cap, so a slow lookup is not taken for a slow repo.
func TestHookLooksGitUpOnlyWhenItNeedsIt(t *testing.T) {
	bin := writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0";;
rev-parse) echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR";;
esac
exit 0`)
	hindsight := func(dir string) string {
		putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n")
		putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-001.md"), "---\nid: L-001\n"+mistakeLesson+"---\n")
		return dir
	}
	refused := hindsight(fakeRepo(t))
	putFile(t, filepath.Join(refused, ".git", "commondir"), "../elsewhere\n")
	for name, dir := range map[string]string{"outside a repo": hindsight(t.TempDir()), "a repo without .hindsight": fakeRepo(t), "a refused repo": refused} {
		useGitCandidates(t, bin) // not found yet, as in a hook's own process
		if code, out, se, starts, _ := preToolUseIn(t, dir); code != 0 || out != "" || se != "" || starts != 0 {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, %d git processes; want 0, nothing, none", name, code, out, se, starts)
		}
	}

	// The hook's time would be up at the version check if its clock ran there.
	var checks, paused int
	versionCheckStarted = func() {
		gitModeMu.Lock()
		checks++
		if !hookDeadline.IsZero() && hookPaused {
			paused++
			hookDeadline = time.Now()
		}
		gitModeMu.Unlock()
	}
	t.Cleanup(func() { versionCheckStarted = nil })
	useGitCandidates(t, bin)
	if code, out, se, starts, _ := preToolUseIn(t, hindsight(fakeRepo(t))); code != 0 || out != "" || se != "" || starts == 0 || checks != 1 || paused != 1 {
		t.Errorf("a hook in a Hindsight repo: exit %d, stdout %q, stderr %q, %d git processes, %d version checks, %d with the clock paused; want 0, nothing, git run, one paused check",
			code, out, se, starts, checks, paused)
	}
	setHookRun(true)
	t.Cleanup(func() { setHookRun(false) })
	if herr := gitTimeErr("git x", false); !strings.Contains(herr.Message, "the hook's 2 s for git ran out") {
		t.Errorf("a deadline in a hook run: %q", herr.Message)
	}
	resume := pauseHookClock()
	if herr := gitTimeErr("git version", false); !strings.Contains(herr.Message, "git took longer than 2 s") || hookTimeUp() {
		t.Errorf("a version check past its own cap: %q, hook time up %v", herr.Message, hookTimeUp())
	}
	resume()
}

// --- the fill's runner calls and its orchestrator ---

// The fill's list, ls-tree -l, passes the runner and prints each blob's size before the tab.
func TestLsTreeLongPassesTheRunner(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	out, err := runGit(dir, "ls-tree", "-r", "-z", "-l", "--full-tree", "HEAD")
	if want := "100644 blob " + f.git(dir, "rev-parse", "HEAD:a.txt") + " "; err != nil || !strings.HasPrefix(string(out), want) || !strings.HasSuffix(string(out), " 3\ta.txt\x00") {
		t.Errorf("ls-tree -r -z -l --full-tree: %q, %v", out, err)
	}
	if err := gitAllowed([]string{"ls-files", "-l"}); err == nil {
		t.Error("-l passes for ls-files too")
	}
}

// The batch reader ends at the earlier of the runner's deadline and the fill's until: an until
// already past starts no process, and either end passing while it runs gives the runner's HS002.
func TestBatchReaderEndsAtUntil(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	blobs := map[string]string{"a.txt": f.git(dir, "rev-parse", "HEAD:a.txt")}
	if _, err := runGit(dir, "rev-parse", "--verify", "-q", "HEAD"); err != nil {
		t.Fatal(err) // the repo's first calls, so the count below sees only the batch reader
	}
	pids := countGitStarts(t)
	start := time.Now()
	_, err := startGitBatchUntil(dir, start.Add(-time.Second))
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "took longer") || len(*pids) != 0 || time.Since(start) > time.Second {
		t.Errorf("an until already past: %v after %s, %d git processes; want HS002 at once, none", err, time.Since(start), len(*pids))
	}
	read := func(tree *objTree) error {
		b, err := tree.Read("a.txt")
		if err == nil && string(b) != "hi\n" {
			t.Errorf("read %q", b)
		}
		return err
	}
	for _, until := range []time.Time{{}, time.Now().Add(time.Hour)} {
		tree := &objTree{root: dir, blobs: blobs, until: until}
		if err := read(tree); err != nil {
			t.Errorf("until %v: %v", until, err)
		}
		tree.Close()
	}
	stopsAt := func(until time.Time, want string) {
		t.Helper()
		tree := &objTree{root: dir, blobs: blobs, until: until}
		defer tree.Close()
		if err := read(tree); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		if err := read(tree); !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, want) {
			t.Errorf("a read past the deadline: %v, want HS002 with %q", err, want)
		}
		setHookRun(false) // that read's deadline struck git; the next case is a command of its own
	}
	stopsAt(time.Now().Add(time.Second), "took longer")
	old := gitBatchTimeout
	t.Cleanup(func() { gitBatchTimeout = old })
	gitBatchTimeout = time.Second
	stopsAt(time.Now().Add(time.Hour), "git took longer than 1 s")
}

// fillTree runs every step: only the commit's files land in <tmp>/wt, the root and the batch
// reader are closed, and done removes tmp.
func TestFillTreeRunsItsSteps(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	fl, err := fillTree(dir, f.git(dir, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	parent, err1 := os.Stat(filepath.Dir(fl.tmp))
	want, err2 := os.Stat(tmpdir)
	if err1 != nil || err2 != nil || !os.SameFile(parent, want) || !strings.HasPrefix(filepath.Base(fl.tmp), "hs-verify-") || fl.dir != fl.tmp+"/wt" {
		t.Errorf("tmp %q, dir %q: want hs-verify-* in TMPDIR with wt in it", fl.tmp, fl.dir)
	}
	if fl.wt != nil || fl.tree == nil || fl.tree.batch != nil || fl.until.IsZero() || !fl.tree.until.Equal(fl.until) || fl.lock == nil {
		t.Errorf("after the fill: root %v, tree %+v, until %v, lock %v; want the root and the reader closed, the reader on the fill's until", fl.wt, fl.tree, fl.until, fl.lock)
	}
	ents, err := os.ReadDir(fl.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if b, err := os.ReadFile(filepath.Join(fl.dir, e.Name())); e.Name() != "a.txt" || err != nil || string(b) != "hi\n" {
			t.Errorf("wt holds %q (%q, %v), which the commit does not", e.Name(), b, err)
		}
	}
	fl.done()
	fl.done()
	if _, err := os.Lstat(fl.tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tmp after done: %v", err)
	}
}

// A blob git answers "missing" for is errObjectMissing, not os.ErrNotExist, the stream stays in
// step with no second git, and a fill names it as HS012 with the path escaped and no git fetch
// in the Fix. A "missing" answer that names another object is a stream out of step.
func TestMissingBlobIsHS012InAFill(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	gone := f.gitStdin(dir, "never written\n", "hash-object", "--stdin")
	tree := &objTree{root: dir, blobs: map[string]string{"a\nb": gone, "a.txt": f.git(dir, "rev-parse", "HEAD:a.txt")}}
	defer tree.Close()
	if _, err := runGit(dir, "rev-parse", "--verify", "-q", "HEAD"); err != nil {
		t.Fatal(err) // the repo's first calls, so the count below sees only the batch reader
	}
	pids := countGitStarts(t)
	if _, err := tree.Read("a\nb"); !errors.Is(err, errObjectMissing) || errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing blob: %v, want errObjectMissing", err)
	}
	if b, err := tree.Read("a.txt"); err != nil || string(b) != "hi\n" {
		t.Errorf("the read after a missing blob: %q, %v", b, err)
	}
	_, err := (&fill{tree: tree}).blob("a\nb")
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS012" || herr.Exit != 2 || herr.Message != "A file of this commit is not in this clone: a\\nb" ||
		slices.ContainsFunc(herr.Fix, func(s string) bool { return strings.Contains(s, "fetch") }) {
		t.Errorf("a fill's missing blob: %#v", err)
	}
	if len(*pids) != 1 {
		t.Errorf("%d git processes for three reads, want 1: a missing answer restarted git", len(*pids))
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	b := &gitBatch{in: devNull, out: bufio.NewReader(strings.NewReader(strings.Repeat("0", len(gone)) + " missing\n")), cancel: func() {}}
	if _, err := b.read(gone); errors.Is(err, errObjectMissing) || err == nil || !b.broken {
		t.Errorf("a missing answer for another object: %v, broken %v; want a stream out of step", err, b.broken)
	}
}

// The fill's deadline passing in a blob read is HS015, about this machine, never the runner's
// HS002 about the repo: while git runs, before it starts, and between the start's check and the start.
func TestFillDeadlineInAReadIsHS015(t *testing.T) {
	f := newFixture(t)
	repo := func() (string, map[string]string) {
		dir := filepath.Join(t.TempDir(), "r")
		f.repo(dir, map[string]string{"a.txt": "hi\n"})
		return dir, map[string]string{"a.txt": f.git(dir, "rev-parse", "HEAD:a.txt")}
	}
	isTimeErr := func(how string, err error) {
		t.Helper()
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "HS015" || herr.Exit != 1 || herr.Message != "The replay could not fill its files: filling the files took longer than 60 s" {
			t.Errorf("%s: %#v, want HS015 for the fill's deadline", how, err)
		}
	}
	dir, blobs := repo()
	if _, err := runGit(dir, "rev-parse", "--verify", "-q", "HEAD"); err != nil {
		t.Fatal(err) // the repo's first calls, so the first read's window holds only the batch reader
	}
	until := time.Now().Add(2 * time.Second)
	fl := &fill{tree: &objTree{root: dir, blobs: blobs, until: until}, until: until}
	if b, err := fl.blob("a.txt"); err != nil || string(b) != "hi\n" {
		t.Fatalf("the read before the deadline: %q, %v", b, err)
	}
	time.Sleep(time.Until(until) + 500*time.Millisecond)
	_, err := fl.blob("a.txt")
	isTimeErr("until passed while git ran", err)
	fl.tree.Close()
	// Each deadline below strikes git; each case is a command of its own.
	setHookRun(false)
	t.Cleanup(func() { setHookRun(false) })

	until = time.Now().Add(time.Second)
	fl = &fill{tree: &objTree{root: dir, blobs: blobs, until: until}, until: until}
	fillBlobSeam = func(string) { time.Sleep(1500 * time.Millisecond) }
	t.Cleanup(func() { fillBlobSeam = nil })
	_, err = fl.blob("a.txt")
	isTimeErr("until passed before git started", err)
	fillBlobSeam = nil

	// The repo walk of a repo hs has not seen yet runs between the start's own check and the start.
	t.Cleanup(func() { repoWalkStarted = nil })
	late := func(until time.Time) {
		repoWalkStarted = func(string) { time.Sleep(time.Until(until) + 200*time.Millisecond) }
	}
	dir, _ = repo()
	until = time.Now().Add(time.Second)
	late(until)
	batch, err := startGitBatchUntil(dir, until)
	if err == nil {
		batch.close()
	}
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "took longer") {
		t.Errorf("until passed just before the start: %v, want the runner's HS002, not a raw deadline error", err)
	}
	setHookRun(false)
	dir, blobs = repo()
	until = time.Now().Add(time.Second)
	late(until)
	fl = &fill{tree: &objTree{root: dir, blobs: blobs, until: until}, until: until}
	defer fl.tree.Close()
	_, err = fl.blob("a.txt")
	isTimeErr("until passed just before the start", err)
}

// A panic in a step after the temp folder exists leaves no hs-verify-* folder: main recovers
// panics, so only fillTree's own deferred done removes it.
func TestFillPanicRemovesTemp(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "hi\n"})
	rev := f.git(dir, "rev-parse", "HEAD")
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	fillStepSeam = func(*fill) { panic("planted") }
	t.Cleanup(func() { fillStepSeam = nil })
	func() {
		defer func() {
			if r := recover(); r != "planted" {
				t.Errorf("recovered %v, want the planted panic", r)
			}
		}()
		fillTree(dir, rev)
	}()
	if left, err := filepath.Glob(filepath.Join(tmpdir, "hs-verify-*")); err != nil || len(left) > 0 {
		t.Errorf("a panic in a step left %v (%v)", left, err)
	}
}

// Fill errors show the error number's text, never the OS error's raw path or link target.
func TestErrnoTextDropsThePath(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&os.PathError{Op: "open", Path: "a\nb", Err: syscall.ENOENT}, syscall.ENOENT.Error()},
		{&os.LinkError{Op: "symlink", Old: "../\n", New: "l", Err: syscall.EEXIST}, syscall.EEXIST.Error()},
		{errors.New("open a\nb: odd"), "an error"},
	} {
		if got := errnoText(c.err); got != c.want {
			t.Errorf("errnoText(%q) = %q, want %q", c.err, got, c.want)
		}
	}
	if herr := fillRefused("x"); herr.Code != "HS002" || herr.Exit != 3 || herr.Message != "Hindsight does not replay this commit: x" {
		t.Errorf("fillRefused: %#v", herr)
	}
	if herr := fillMachine("x", "y"); herr.Code != "HS015" || herr.Exit != 1 || herr.Message != "The replay could not fill its files: x" || !slices.Equal(herr.Fix, []string{"y"}) {
		t.Errorf("fillMachine: %#v", herr)
	}
}
