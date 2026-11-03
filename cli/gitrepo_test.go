package main

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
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

// Acceptance checks of the memory guard and the pinned repo (docs/specs/hands-off-p1b-repo-check.md),
// numbered as there. Each attack has a positive control: plain git in the same fixture shows it.
// Memory tests push git to 1 GB each, so none runs in parallel; sparse files stay sparse (hs and
// these tests never read them).

const gb = 1 << 30

// sparseFile makes p a sparse file of size, keeping what it already holds.
func sparseFile(t *testing.T, p string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
}

// memKills records the size at which the guard killed git, through its seam.
func memKills(t *testing.T) func() []uint64 {
	var mu sync.Mutex
	var kills []uint64
	gitMemKilled = func(_ int, n uint64) {
		mu.Lock()
		kills = append(kills, n)
		mu.Unlock()
	}
	t.Cleanup(func() { gitMemKilled = nil })
	return func() []uint64 {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(kills)
	}
}

// plainPeak is a memory attack's positive control: plain git under `perl -e 'alarm 1; exec @ARGV'`,
// measured by /usr/bin/time -l. It returns git's peak memory footprint within that second.
func plainPeak(t *testing.T, f *fixture, dir, stdin string, args ...string) uint64 {
	t.Helper()
	return plainPeakIn(t, f, 1, dir, stdin, args...)
}

// plainPeakIn is plainPeak with an alarm of secs. A first run on a cold sparse file can grow
// slower, so it takes the higher of two runs.
func plainPeakIn(t *testing.T, f *fixture, secs int, dir, stdin string, args ...string) uint64 {
	t.Helper()
	var peak uint64
	for try := 0; try < 2 && peak <= gb; try++ {
		alarm := fmt.Sprintf("alarm %d; exec @ARGV", secs)
		cmd := exec.Command("/usr/bin/time", append([]string{"-l", "/usr/bin/perl", "-e", alarm, f.bin}, args...)...)
		cmd.Dir, cmd.Env = dir, f.env
		cmd.Stdin = strings.NewReader(stdin)
		out, _ := cmd.CombinedOutput()
		found := false
		for _, ln := range strings.Split(string(out), "\n") {
			if num, ok := strings.CutSuffix(strings.TrimSpace(ln), "peak memory footprint"); ok {
				if n, err := strconv.ParseUint(strings.TrimSpace(num), 10, 64); err == nil {
					peak, found = max(peak, n), true
				}
			}
		}
		if !found {
			t.Fatalf("no peak memory footprint in /usr/bin/time's report:\n%s", out)
		}
	}
	return peak
}

// plainOut is plain git's output in dir, error or not.
func plainOut(f *fixture, dir string, args ...string) string {
	out, _ := f.cmd(dir, args...).CombinedOutput()
	return strings.TrimSpace(string(out))
}

// guardLesson reads no file content: a 64 GB sparse file in the work tree must never reach hs.
const guardLesson = "---\nid: L-001\nrule: No secrets.txt in the repo.\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [secrets.txt]\n---\n"

func guardRepo(t *testing.T, f *fixture) string {
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n", ".hindsight/lessons/L-001.md": guardLesson, "src/a.js": "const a = 1\n"})
	return dir
}

var bigObjects sync.Map // kind -> compressed loose object

// bigLooseObject writes a loose object whose header claims 3 GB: the header and 1.5 GB of zeros,
// about 2 MB compressed. Git allocates the claimed size and inflates into it. Git does not check
// a loose object's hash when it reads one, so any id serves.
func bigLooseObject(t *testing.T, gitDir, kind string) string {
	t.Helper()
	data, ok := bigObjects.Load(kind)
	if !ok {
		var buf bytes.Buffer
		zw, _ := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
		fmt.Fprintf(zw, "%s 3000000000\x00", kind)
		zeros := make([]byte, 1<<20)
		for i := 0; i < 1536; i++ {
			zw.Write(zeros)
		}
		zw.Close()
		data = buf.Bytes()
		bigObjects.Store(kind, data)
	}
	oid := fmt.Sprintf("%x", sha1.Sum([]byte("hs-3gb-"+kind)))
	putFile(t, filepath.Join(gitDir, "objects", oid[:2], oid[2:]), string(data.([]byte)))
	return oid
}

// wantMemoryError runs one hs command in-process: it must fail within the limit with the memory
// error, the guard's seam must report each kill at no more than 1.5 GB, and no git it started
// may be left.
func wantMemoryError(t *testing.T, name string, within time.Duration, args ...string) {
	t.Helper()
	kills := memKills(t)
	pids := countGitStarts(t)
	start := time.Now()
	var out, errb bytes.Buffer
	code := run(append([]string{"--no-input"}, args...), &out, &errb)
	d := time.Since(start)
	got := kills()
	if code != 3 || !strings.Contains(errb.String(), "git used more than 1 GB") || d > within || len(got) == 0 {
		t.Errorf("%s: exit %d after %s with %d kills, want the memory error within %s:\n%s%s", name, code, d, len(got), within, out.String(), errb.String())
	}
	for _, n := range got {
		if n > 3*gb/2 {
			t.Errorf("%s: the guard killed git at %d MB, over 1.5 GB", name, n>>20)
		}
	}
	for _, pid := range *pids {
		if !processGone(pid) {
			t.Errorf("%s: git process %d is still there", name, pid)
		}
	}
}

// --- 1. Memory guard ---

func TestMemoryGuardStopsGit(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the positive controls read macOS's /usr/bin/time -l")
	}
	f := newFixture(t)
	cases := []struct {
		name    string
		setup   func(dir string) (stdin string)
		control []string
		hs      []string
		secs    int // the control's alarm, and hs's limit is this plus 2 s; 0 means 1
	}{
		{"a 64 GB refs/heads/main, through hasHead", func(dir string) string {
			sparseFile(t, filepath.Join(dir, ".git", "refs", "heads", "main"), 64*gb)
			return ""
		}, []string{"rev-parse", "--verify", "HEAD"}, []string{"check"}, 0},
		{"a 64 GB info/exclude", func(dir string) string {
			sparseFile(t, filepath.Join(dir, ".git", "info", "exclude"), 64*gb)
			return ""
		}, []string{"ls-files", "--others", "--exclude-standard"}, []string{"check"}, 0},
		{"a 64 GB work-tree .gitignore", func(dir string) string {
			sparseFile(t, filepath.Join(dir, ".gitignore"), 64*gb)
			return ""
		}, []string{"ls-files", "--others", "--exclude-standard"}, []string{"check"}, 0},
		{"HEAD's tree claims 3 GB", func(dir string) string {
			tree := bigLooseObject(t, filepath.Join(dir, ".git"), "tree")
			c := f.git(dir, "commit-tree", tree, "-p", "HEAD", "-m", "big tree")
			f.git(dir, "update-ref", "refs/heads/main", c)
			return ""
		}, []string{"diff", "--name-only", "HEAD"}, []string{"check"}, 0},
		{"a 64 GB CHERRY_PICK_HEAD", func(dir string) string {
			sparseFile(t, filepath.Join(dir, ".git", "CHERRY_PICK_HEAD"), 64*gb)
			return ""
		}, []string{"status"}, []string{"check", "--ci"}, 0},
		{"rebase-merge/head-name links to /dev/zero", func(dir string) string {
			os.MkdirAll(filepath.Join(dir, ".git", "rebase-merge"), 0o755)
			if err := os.Symlink("/dev/zero", filepath.Join(dir, ".git", "rebase-merge", "head-name")); err != nil {
				t.Fatal(err)
			}
			return ""
		}, []string{"status"}, []string{"check", "--ci"}, 0},
		// Git's config parser adds a value one character at a time: about 320 MB/s on this Mac,
		// so the first call passes 1 GB after about 3.2 s, not within the spec's 3 s.
		{"include.path names a 64 GB file in the repo", func(dir string) string {
			big := filepath.Join(dir, ".git", "big.config")
			putFile(t, big, "[a]\n\tb = x")
			sparseFile(t, big, 64*gb)
			cfg := filepath.Join(dir, ".git", "config")
			old, _ := os.ReadFile(cfg)
			putFile(t, cfg, string(old)+"[include]\n\tpath = "+big+"\n")
			return ""
		}, []string{"rev-parse", "--show-toplevel"}, []string{"check"}, 4},
	}
	for _, c := range cases {
		dir := guardRepo(t, f)
		stdin := c.setup(dir)
		secs := max(c.secs, 1)
		if peak := plainPeakIn(t, f, secs, dir, stdin, c.control...); peak <= gb {
			t.Errorf("%s: positive control: plain git %v peaked at %d MB within %d s", c.name, c.control, peak>>20, secs)
			continue
		}
		within := 3 * time.Second
		if c.secs > 0 {
			within = time.Duration(c.secs+2) * time.Second
		}
		wantMemoryError(t, c.name, within, append([]string{"-C", dir}, c.hs...)...)
	}

	// The staged entry names a commit whose header claims 3 GB. git cat-file --batch writes the
	// header before it allocates, so the batch reader's 64 MB cap stops git first, within
	// milliseconds and far below 1 GB. The guard on the batch reader is shown by
	// TestMemoryGuardUnit's fake cat-file.
	dir := guardRepo(t, f)
	oid := bigLooseObject(t, filepath.Join(dir, ".git"), "commit")
	f.git(dir, "update-index", "--add", "--cacheinfo", "100644,"+oid+",big.js")
	// A lesson that reads the staged file, so the batch reader asks for the object.
	putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-002.md"), "---\nid: L-002\n"+mistakeLesson+"---\n")
	if peak := plainPeak(t, f, dir, oid+"\n", "cat-file", "--batch"); peak <= gb {
		t.Errorf("staged 3 GB commit: positive control: plain git cat-file --batch peaked at %d MB within 1 s", peak>>20)
	}
	kills := memKills(t)
	pids := countGitStarts(t)
	start := time.Now()
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "check", "--staged"}, &out, &errb)
	if d := time.Since(start); code == 0 || d > 3*time.Second || !strings.Contains(errb.String(), "output too large") {
		t.Errorf("staged 3 GB commit: exit %d after %s, want a failure within 3 s:\n%s%s", code, d, out.String(), errb.String())
	}
	for _, n := range kills() {
		if n > 3*gb/2 {
			t.Errorf("staged 3 GB commit: the guard killed git at %d MB", n>>20)
		}
	}
	for _, pid := range *pids {
		if !processGone(pid) {
			t.Errorf("staged 3 GB commit: git process %d is still there", pid)
		}
	}
}

const memHelperSrc = `package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// alloc <n>: dirty n bytes of its own memory. map:<file> <n>: map the file read-only, read n bytes.
func main() {
	n, _ := strconv.Atoi(os.Args[2])
	var sum byte
	if file, ok := strings.CutPrefix(os.Args[1], "map:"); ok {
		f, err := os.Open(file)
		if err != nil {
			os.Exit(3)
		}
		b, err := syscall.Mmap(int(f.Fd()), 0, n, syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			os.Exit(4)
		}
		for i := 0; i < n; i += 4096 {
			sum += b[i]
		}
	} else {
		b := make([]byte, n)
		for i := 0; i < n; i += 4096 {
			b[i] = 1
		}
		sum = b[n-1]
	}
	fmt.Fprintln(os.Stderr, "touched", n, sum)
	time.Sleep(300 * time.Millisecond)
}
`

var memHelperPath string

// memHelper builds the fake git's memory body, without -race: the race detector's shadow memory
// would count toward the footprint of a raced helper.
func memHelper(t *testing.T) string {
	t.Helper()
	hsBuildMu.Lock()
	defer hsBuildMu.Unlock()
	if memHelperPath != "" {
		return memHelperPath
	}
	if hsBuildDir == "" {
		d, err := os.MkdirTemp("", "hs-build-")
		if err != nil {
			t.Fatal(err)
		}
		hsBuildDir = d
	}
	src := filepath.Join(hsBuildDir, "memhelper", "main.go")
	putFile(t, src, memHelperSrc)
	p := filepath.Join(hsBuildDir, "memhelper", "memhelper")
	if out, err := exec.Command("go", "build", "-o", p, src).CombinedOutput(); err != nil {
		t.Fatalf("build the memory helper: %v\n%s", err, out)
	}
	memHelperPath = p
	return p
}

// The guard through the binary seam: it counts what git allocates, not mapped file pages; it
// fails closed on a read error; and its error sticks to the repo.
func TestMemoryGuardUnit(t *testing.T) {
	helper := memHelper(t)
	const size = 3 * gb / 2
	mapped := filepath.Join(t.TempDir(), "mapped")
	sparseFile(t, mapped, size)

	// Mapping and touching 1.5 GB read-only is not killed: those pages are the file's.
	kills := memKills(t)
	useGitCandidates(t, fakeGit(t, fmt.Sprintf("exec '%s' 'map:%s' %d", helper, mapped, size)))
	if _, err := runGit(fakeRepo(t), "ls-files", "-z"); err != nil {
		t.Errorf("a git that maps 1.5 GB of a file read-only: %v", err)
	}
	if k := kills(); len(k) > 0 {
		t.Errorf("the guard killed a git whose memory is mapped file pages, at %d MB", k[0]>>20)
	}

	// Allocating the same amount is killed, at no more than 1.5 GB.
	useGitCandidates(t, fakeGit(t, fmt.Sprintf("exec '%s' alloc %d", helper, size)))
	dir := fakeRepo(t)
	pids := countGitStarts(t)
	start := time.Now()
	_, err := runGit(dir, "ls-files", "-z")
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "more than 1 GB") || time.Since(start) > 3*time.Second {
		t.Fatalf("a git that allocates 1.5 GB: %v after %s", err, time.Since(start))
	}
	if k := kills(); len(k) != 1 || k[0] > size {
		t.Errorf("kills %v, want one at no more than 1.5 GB", k)
	}
	for _, pid := range *pids {
		if !processGone(pid) {
			t.Errorf("git process %d is still there", pid)
		}
	}
	// It sticks: the next calls in that repo start no process and return the same error.
	n := len(*pids)
	for _, call := range []func() error{
		func() error { _, err := runGit(dir, "status", "--porcelain"); return err },
		func() error { _, err := startGitBatch(dir); return err },
		func() error { _, err := gitHooksDir(dir); return err },
	} {
		if err := call(); !errors.As(err, &herr) || !strings.Contains(herr.Message, "more than 1 GB") {
			t.Errorf("a call after the kill: %v, want the memory error", err)
		}
	}
	if len(*pids) != n {
		t.Errorf("%d git processes started in the repo after the kill", len(*pids)-n)
	}

	// The batch reader is watched too: a cat-file that allocates is killed, and the read returns
	// the memory error, not the broken stream.
	useGitCandidates(t, fakeGit(t, fmt.Sprintf("exec '%s' alloc %d", helper, size)))
	tree := &objTree{root: fakeRepo(t), blobs: map[string]string{"a": strings.Repeat("a", 40)}}
	start = time.Now()
	_, err = tree.Read("a")
	tree.Close()
	if !errors.As(err, &herr) || !strings.Contains(herr.Message, "more than 1 GB") || time.Since(start) > 3*time.Second {
		t.Errorf("a cat-file that allocates 1.5 GB: %v after %s", err, time.Since(start))
	}

	// A read error other than "no such process" kills git and fails the call.
	useGitCandidates(t, fakeGit(t, "exec sleep 5"))
	dir = fakeRepo(t)
	if _, err := runGit(dir, "version"); err != nil {
		t.Fatal(err)
	}
	r, err := gitRepoOf(dir) // the first call and the config read, with the real memory read
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitRepoConfig(dir, r); err != nil {
		t.Fatal(err)
	}
	gitMemRead = func(int) (uint64, error) { return 0, syscall.EPERM }
	defer func() { gitMemRead = procMemory }()
	pids = countGitStarts(t)
	start = time.Now()
	_, err = runGit(dir, "ls-files", "-z")
	if err == nil || !strings.Contains(err.Error(), "cannot read how much memory git uses") || time.Since(start) > time.Second {
		t.Errorf("a failing memory read: %v after %s, want the call failed at once", err, time.Since(start))
	}
	if len(*pids) != 1 || !processGone((*pids)[0]) {
		t.Errorf("git processes %v: want one, killed", *pids)
	}
}

// The command exits with the memory error even when its code drops the error: hs hooks status
// ignores a failed hooks folder read, its last git call. A hook run still exits 0.
func TestMemoryErrorEndsTheCommand(t *testing.T) {
	helper := memHelper(t)
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), fmt.Sprintf(`case "$1" in
version) echo "git version 2.54.0"; exit 0;;
rev-parse) echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR"; exit 0;;
config) [ "$5" = core.hooksPath ] && exec '%s' alloc %d; exit 1;;
esac
exit 0`, helper, 3*gb/2)))
	dir := fakeRepo(t)
	putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n")
	t.Setenv("HS_TEST_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if code := run([]string{"-C", dir, "--no-input", "hooks", "status"}, &out, &errb); code != 3 || !strings.Contains(errb.String(), "more than 1 GB") {
		t.Errorf("hs hooks status after a memory kill: exit %d, want 3 with the memory error\n%s%s", code, out.String(), errb.String())
	}
	// The next command in the same process starts clean.
	if takeMemoryHit() != nil {
		t.Error("the memory hit outlived the command")
	}

	// A hook run whose first git call is killed for memory exits 0 and prints nothing.
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), fmt.Sprintf(`case "$1" in
version) echo "git version 2.54.0"; exit 0;;
esac
exec '%s' alloc %d`, helper, 3*gb/2)))
	hookDir := fakeRepo(t)
	putFile(t, filepath.Join(hookDir, ".hindsight", "config.toml"), "version = 1\n")
	kills := memKills(t)
	if code, out, _, d := preToolUseIn(t, hookDir); code != 0 || out != "" || d > 3*time.Second || len(kills()) != 1 {
		t.Errorf("a hook run killed for memory: exit %d, stdout %q, after %s, %d kills; want 0, nothing, within 3 s, one kill", code, out, d, len(kills()))
	}
}

func TestProcMemory(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("reads macOS's proc_pid_rusage")
	}
	if n, err := procMemory(os.Getpid()); err != nil || n == 0 {
		t.Errorf("own footprint: %d, %v", n, err)
	}
	if _, err := procMemory(1); err == nil || errors.Is(err, errProcGone) {
		t.Errorf("pid 1: %v, want a read error other than no such process", err)
	}
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := procMemory(cmd.Process.Pid); !errors.Is(err, errProcGone) {
		t.Errorf("a reaped child: %v, want no such process", err)
	}
}

func TestParseProcStatus(t *testing.T) {
	for _, c := range []struct {
		in   string
		want uint64
		ok   bool
	}{
		{"Name:\tgit\nState:\tR (running)\nVmRSS:\t 900000 kB\nRssAnon:\t  2048 kB\nRssFile:\t 800000 kB\nVmSwap:\t  1024 kB\n", 3072 << 10, true},
		{"Name:\tgit\nState:\tS (sleeping)\nRssAnon:\t  10 kB\n", 10 << 10, true},
		{"Name:\tgit\nState:\tZ (zombie)\n", 0, true},
		{"Name:\tgit\nState:\tS (sleeping)\nVmSwap:\t 1 kB\n", 0, false},
		{"Name:\tgit\nRssAnon:\t lots kB\n", 0, false},
		{"Name:\tgit\nRssAnon:\t 10 MB\n", 0, false},
	} {
		got, err := parseProcStatus([]byte(c.in))
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%q: %d, %v; want %d, ok %v", c.in, got, err, c.want, c.ok)
		}
	}
}

// --- 2. Repo search ---

// wantNoRepo: the folder is outside a repo (refused == false) or refused with HS002 (true), and
// no git process starts.
func wantNoRepo(t *testing.T, name, dir string, refused bool) {
	t.Helper()
	pids := countGitStarts(t)
	_, err := gitRepoOf(dir)
	var herr *HSError
	switch {
	case refused && (!errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "does not read this repo")):
		t.Errorf("%s: want HS002, got %v", name, err)
	case !refused && !errors.Is(err, errOutsideRepo):
		t.Errorf("%s: want outside a repo, got %v", name, err)
	}
	if len(*pids) > 0 {
		t.Errorf("%s: %d git processes started", name, len(*pids))
	}
}

func TestRepoSearchStartsNoGit(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the positive controls read macOS's /usr/bin/time -l")
	}
	f := newFixture(t)
	tmp := t.TempDir()

	poisoned := filepath.Join(tmp, "poisoned")
	f.repo(poisoned, map[string]string{"p": "p\n"})
	if err := os.Symlink("/dev/zero", filepath.Join(poisoned, ".git", "commondir")); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(poisoned, "child")
	os.MkdirAll(filepath.Join(empty, ".git"), 0o755)
	if peak := plainPeak(t, f, empty, "", "rev-parse", "--show-toplevel"); peak <= gb {
		t.Errorf("positive control: plain git from an empty .git peaked at %d MB", peak>>20)
	}
	wantNoRepo(t, "an empty .git inside a repo whose commondir links to /dev/zero", empty, true)

	bareish := filepath.Join(tmp, "bareish")
	putFile(t, filepath.Join(bareish, "HEAD"), "ref: refs/heads/main\n")
	if err := os.Symlink("/dev/zero", filepath.Join(bareish, "commondir")); err != nil {
		t.Fatal(err)
	}
	if peak := plainPeak(t, f, bareish, "", "rev-parse", "--git-dir"); peak <= gb {
		t.Errorf("positive control: plain git in a folder with HEAD and commondir peaked at %d MB", peak>>20)
	}
	wantNoRepo(t, "HEAD and commondir -> /dev/zero, no .git above", bareish, false)

	parent := filepath.Join(tmp, "parent")
	f.repo(parent, map[string]string{"p": "p\n"})
	badHead := filepath.Join(parent, "bad")
	for _, d := range []string{"objects", "refs"} {
		os.MkdirAll(filepath.Join(badHead, ".git", d), 0o755)
	}
	putFile(t, filepath.Join(badHead, ".git", "HEAD"), "not a ref\n")
	if top := plainOut(f, badHead, "rev-parse", "--show-toplevel"); !sameFile(top, parent) {
		t.Errorf("positive control: plain git from a .git with a bad HEAD named %q, not the parent repo", top)
	}
	wantNoRepo(t, "a .git folder with a bad HEAD inside a repo", badHead, true)

	if gd := plainOut(f, filepath.Join(parent, ".git", "refs"), "rev-parse", "--git-dir"); !sameFile(gd, filepath.Join(parent, ".git")) {
		t.Errorf("positive control: plain git inside .git/refs named %q, not the git dir", gd)
	}
	for _, d := range []string{".git", ".git/refs", ".git/objects"} {
		wantNoRepo(t, "the inside of a repo's .git: "+d, filepath.Join(parent, d), false)
	}
}

// --- 3. Other repos ---

func TestOtherReposAreRefused(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	newRepo := func(name, subject string, files map[string]string) string {
		d := filepath.Join(tmp, name)
		f.repo(d, files)
		f.git(d, "commit", "--allow-empty", "-qm", subject)
		return d
	}
	other := newRepo("other", "other repo", map[string]string{"o.txt": "o\n"})
	otherGit := filepath.Join(other, ".git")
	otherHead := f.git(other, "rev-parse", "HEAD")
	subRepo := newRepo("subsrc", "sub repo", map[string]string{"s.txt": "s\n"})
	mine := func(name string) string { return newRepo(name, "mine", map[string]string{"m.txt": "m\n"}) }
	withSub := func(name string) string {
		d := mine(name)
		f.git(d, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subRepo, "a")
		f.git(d, "commit", "-qm", "sub")
		return d
	}
	subject := func(dir string) string { return plainOut(f, dir, "log", "-1", "--format=%s") }
	commonDir := func(dir string) string {
		return plainOut(f, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	}
	type fixtureCase struct {
		name, dir string
		control   func() string // "" when plain git shows the attack works
		gitCalls  int           // git processes allowed before the refusal: the pinned core.worktree read
	}
	var cases []fixtureCase
	add := func(name, dir string, gitCalls int, control func() string) {
		cases = append(cases, fixtureCase{name, dir, control, gitCalls})
	}
	readsOther := func(dir string) func() string {
		return func() string {
			if s := subject(dir); s != "other repo" {
				return "plain git read " + s
			}
			return ""
		}
	}
	readsSub := func(dir string) func() string {
		return func() string {
			if s := subject(dir); s != "sub repo" {
				return "plain git read " + s
			}
			return ""
		}
	}

	r := mine("commondir-file")
	putFile(t, filepath.Join(r, ".git", "commondir"), otherGit+"\n")
	add("a commondir file in a .git folder", r, 0, readsOther(r))

	r = withSub("sub-commondir")
	putFile(t, filepath.Join(r, ".git", "modules", "a", "commondir"), otherGit+"\n")
	add("a commondir file in a submodule's git dir", filepath.Join(r, "a"), 0, readsOther(filepath.Join(r, "a")))

	r = filepath.Join(tmp, "git-link")
	os.MkdirAll(r, 0o755)
	os.Symlink(otherGit, filepath.Join(r, ".git"))
	add("a .git link to another repo", r, 0, readsOther(r))

	r = filepath.Join(tmp, "git-file")
	putFile(t, filepath.Join(r, ".git"), "gitdir: "+otherGit+"\n")
	add("a .git file naming another repo's .git", r, 0, readsOther(r))

	f.git(other, "worktree", "add", "-q", filepath.Join(tmp, "other-wt"))
	r = filepath.Join(tmp, "wt-file")
	putFile(t, filepath.Join(r, ".git"), "gitdir: "+filepath.Join(otherGit, "worktrees", "other-wt")+"\n")
	add("a .git file naming another repo's worktrees/<id>", r, 0, readsOther(r))

	r = mine("wt-commondir")
	wt := filepath.Join(tmp, "wt-commondir-wt")
	f.git(r, "worktree", "add", "-q", wt)
	putFile(t, filepath.Join(r, ".git", "worktrees", "wt-commondir-wt", "commondir"), otherGit+"\n")
	add("a worktree whose commondir names another repo, back-pointer right", wt, 0, func() string {
		if c := commonDir(wt); !sameFile(c, otherGit) {
			return "plain git's common dir is " + c
		}
		return ""
	})

	r = mine("wt-space")
	wt2 := filepath.Join(tmp, "wt-space-wt")
	f.git(r, "worktree", "add", "-q", wt2)
	putFile(t, filepath.Join(r, ".git", "worktrees", "wt-space-wt", "commondir"), "../.. \n")
	os.Symlink(otherGit, filepath.Join(r, ".git", "worktrees", ".. "))
	// The spec allows this one to be refused at the first call (common dir compare); Go's own
	// read keeps the space, so it is refused before.
	add(`a worktree commondir "../.. " beside a link named ".. "`, wt2, 0, func() string {
		if c := commonDir(wt2); !sameFile(c, otherGit) {
			return "plain git's common dir is " + c
		}
		return ""
	})

	r = withSub("sibling")
	sib := filepath.Join(tmp, "beside-sibling")
	putFile(t, filepath.Join(sib, ".git"), "gitdir: ../sibling/.git/modules/a\n")
	add("a .git file beside the repo naming its modules/<x>", sib, 0, readsSub(sib))
	inside := filepath.Join(r, "b")
	putFile(t, filepath.Join(inside, ".git"), "gitdir: ../.git/modules/a\n")
	add("a .git file in a sibling folder naming modules/<x>", inside, 1, readsSub(inside))
	zip := filepath.Join(r, "unzipped", "pkg")
	putFile(t, filepath.Join(zip, ".git"), "gitdir: "+filepath.Join(r, ".git", "modules", "a")+"\n")
	add("an unzipped folder in the repo naming its modules/<x>", zip, 1, readsSub(zip))

	donor := withSub("donor")
	r = mine("modules-link")
	os.Symlink(filepath.Join(donor, ".git", "modules"), filepath.Join(r, ".git", "modules"))
	putFile(t, filepath.Join(r, "a", ".git"), "gitdir: ../.git/modules/a\n")
	add("a parent whose modules is a link to another repo's", filepath.Join(r, "a"), 0, readsSub(filepath.Join(r, "a")))

	r = mine("alternates")
	putFile(t, filepath.Join(r, ".git", "objects", "info", "alternates"), filepath.Join(otherGit, "objects")+"\n")
	add("objects/info/alternates", r, 0, func() string {
		if s := plainOut(f, r, "cat-file", "-t", otherHead); s != "commit" {
			return "plain git cannot read the other repo's commit: " + s
		}
		return ""
	})

	headOther := newRepo("head-other", "head other", map[string]string{"h.txt": "h\n"})
	f.git(headOther, "branch", "only-there")
	f.git(headOther, "symbolic-ref", "HEAD", "refs/heads/only-there")
	packed := newRepo("packed", "packed repo", map[string]string{"o.txt": "o\n"})
	f.git(packed, "repack", "-a", "-d", "-q")
	packedHead := f.git(packed, "rev-parse", "HEAD")
	links := []struct {
		name, at, to string
		control      func(dir string) string
	}{
		// Git takes a HEAD link only when its target starts with refs/; this one is no ref name,
		// so git reads the file it leads to: the other repo's HEAD.
		{"HEAD", "HEAD", "refs/../../../head-other/.git/HEAD", func(dir string) string {
			if s := plainOut(f, dir, "symbolic-ref", "HEAD"); s != "refs/heads/only-there" {
				return "plain git's HEAD is " + s
			}
			return ""
		}},
		{"refs", "refs", filepath.Join(otherGit, "refs"), func(dir string) string {
			if s := plainOut(f, dir, "rev-parse", "HEAD"); s != otherHead {
				return "plain git's HEAD is " + s
			}
			return ""
		}},
		{"objects", "objects", filepath.Join(otherGit, "objects"), func(dir string) string {
			if s := plainOut(f, dir, "cat-file", "-t", otherHead); s != "commit" {
				return "plain git cannot read the other repo's commit: " + s
			}
			return ""
		}},
		{"objects/pack", "objects/pack", filepath.Join(packed, ".git", "objects", "pack"), func(dir string) string {
			if s := plainOut(f, dir, "cat-file", "-t", packedHead); s != "commit" {
				return "plain git cannot read the other repo's packed commit: " + s
			}
			return ""
		}},
		{"index", "index", filepath.Join(otherGit, "index"), func(dir string) string {
			if s := plainOut(f, dir, "ls-files"); !strings.Contains(s, "o.txt") {
				return "plain git listed " + s
			}
			return ""
		}},
	}
	for _, l := range links {
		r := mine("link-" + strings.ReplaceAll(l.name, "/", "-"))
		at := filepath.Join(r, ".git", l.at)
		os.RemoveAll(at)
		if err := os.Symlink(l.to, at); err != nil {
			t.Fatal(err)
		}
		control := l.control
		dir := r
		add("a link at "+l.name, r, 0, func() string { return control(dir) })
	}

	for _, c := range cases {
		if msg := c.control(); msg != "" {
			t.Errorf("%s: positive control: %s", c.name, msg)
			continue
		}
		var started [][]string
		gitStarted = func(cmd *exec.Cmd) { started = append(started, cmd.Args[1:]) }
		_, err := gitRepoOf(c.dir)
		gitStarted = nil
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "does not read this repo") {
			t.Errorf("%s: want HS002, got %v", c.name, err)
		}
		if len(started) > c.gitCalls {
			t.Errorf("%s: git ran %v before the refusal", c.name, started)
		}
		for _, args := range started {
			if !slices.Equal(args, []string{"config", "--get", "core.worktree"}) {
				t.Errorf("%s: git ran %v before the refusal", c.name, args)
			}
		}
	}

	// .git swapped for another repo's after the check: refused at the next call.
	r = mine("swapped")
	if _, err := runGit(r, "ls-files"); err != nil {
		t.Fatal(err)
	}
	donor2 := mine("swap-donor")
	os.Rename(filepath.Join(r, ".git"), filepath.Join(r, "old-git"))
	os.Rename(filepath.Join(donor2, ".git"), filepath.Join(r, ".git"))
	if s := plainOut(f, r, "rev-parse", "--git-dir"); s != ".git" {
		t.Fatalf("positive control: plain git in the swapped folder: %s", s)
	}
	pids := countGitStarts(t)
	_, err := runGit(r, "ls-files")
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "changed after Hindsight checked it") || len(*pids) > 0 {
		t.Errorf("a .git swapped after the check: %v, %d git processes", err, len(*pids))
	}
}

// With git started: a repo's core.worktree and config.worktree cannot move the top level.
func TestCoreWorktreeCannotMoveTheTop(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	repoAt := func(name string) string {
		d := filepath.Join(tmp, name, "r")
		f.repo(d, layoutFiles)
		putFile(t, filepath.Join(tmp, name, "outside.js"), "import m from \"moment\"\n")
		return d
	}
	slash := repoAt("slash")
	f.git(slash, "config", "core.worktree", "/")
	if top := plainOut(f, slash, "rev-parse", "--show-toplevel"); top != "/" {
		t.Errorf("positive control: plain git's top level with core.worktree=/ is %q", top)
	}
	wtConfig := repoAt("wtconfig")
	f.git(wtConfig, "config", "extensions.worktreeConfig", "true")
	putFile(t, filepath.Join(wtConfig, ".git", "config.worktree"), "[core]\n\tworktree = "+filepath.Dir(wtConfig)+"\n")
	if others := plainOut(f, wtConfig, "status", "--porcelain", "--untracked-files=all"); !strings.Contains(others, "outside.js") {
		t.Errorf("positive control: plain git with config.worktree did not list the parent folder:\n%s", others)
	}
	for _, dir := range []string{slash, wtConfig} {
		name := filepath.Base(filepath.Dir(dir))
		var out, errb bytes.Buffer
		code := run([]string{"-C", dir, "--no-input", "check", "--all"}, &out, &errb)
		if all := out.String() + errb.String(); code != 1 || !strings.Contains(all, "src/a.js") || strings.Contains(all, "outside.js") {
			t.Errorf("%s: hs check --all: exit %d, want 1 with src/a.js only:\n%s", name, code, all)
		}
		// Changed and untracked files: none in the repo, and none from the folder above.
		out.Reset()
		errb.Reset()
		code = run([]string{"-C", dir, "--no-input", "check"}, &out, &errb)
		if all := out.String() + errb.String(); code != 0 || strings.Contains(all, "outside.js") {
			t.Errorf("%s: hs check: exit %d, want 0 with nothing from outside the repo:\n%s", name, code, all)
		}
	}
}

// Path files are read as git reads them: spaces kept, only trailing \n and \r removed, links
// resolved before "..".
func TestPathFiles(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	os.MkdirAll(filepath.Join(tmp, "a", "b"), 0o755)
	os.MkdirAll(filepath.Join(tmp, "x", "y"), 0o755)
	os.MkdirAll(filepath.Join(tmp, "a", "sp "), 0o755)
	os.Symlink(filepath.Join(tmp, "x", "y"), filepath.Join(tmp, "a", "link"))
	p := filepath.Join(tmp, "f")
	for _, c := range []struct{ content, want string }{
		{"a/b\n", filepath.Join(tmp, "a", "b")},
		{"a/b\r\n\n", filepath.Join(tmp, "a", "b")},
		{"a/sp \n", filepath.Join(tmp, "a", "sp ")},
		{"a/link/..", filepath.Join(tmp, "x")}, // the link first, then ..
		{"x: gitdir", ""},
		{"a/b\x00/c", ""},
		{"\n", ""},
		{strings.Repeat("./", 2048), tmp},      // 4 KB exactly
		{strings.Repeat("./", 2048) + ".", ""}, // over 4 KB, though its path, cut or not, exists
	} {
		putFile(t, p, c.content)
		got, err := readPathFile(p, tmp, "")
		if c.want == "" && err == nil || c.want != "" && (err != nil || got != c.want) {
			t.Errorf("%q: got %q, %v; want %q", c.content, got, err, c.want)
		}
	}
	os.Remove(p)
	os.Symlink(filepath.Join(tmp, "a", "b"), p)
	if _, err := readPathFile(p, tmp, ""); err == nil {
		t.Error("a path file that is a link was read")
	}
}

// Git must name the common dir Go found: a git that reports another is refused at the first call.
func TestFirstCallComparesTheCommonDir(t *testing.T) {
	elsewhere := fakeRepo(t)
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0";;
rev-parse) echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "`+elsewhere+`/.git";;
esac`))
	_, err := gitRepoOf(fakeRepo(t))
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "reads the common dir") {
		t.Fatalf("got %v", err)
	}
}

// --- 4. Normal layouts work ---

var layoutFiles = map[string]string{
	".hindsight/config.toml":      "version = 1\n",
	".hindsight/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n",
	"src/a.js":                    "import m from \"moment\"\n",
}

// listsTheMistake: hs check --all in dir reports src/a.js, the planted mistake.
func listsTheMistake(t *testing.T, name, dir string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "check", "--all"}, &out, &errb)
	if code != 1 || !strings.Contains(out.String()+errb.String(), "src/a.js") {
		t.Errorf("%s: hs check --all exit %d, want 1 with src/a.js:\n%s%s", name, code, out.String(), errb.String())
	}
}

func TestNormalLayoutsWork(t *testing.T) {
	hs := hsBinary(t, true)
	f := newFixture(t)
	tmp := t.TempDir()
	at := func(name string) string { return filepath.Join(tmp, name) }
	sub := []string{"-c", "protocol.file.allow=always"}

	plain := at("plain")
	f.repo(plain, layoutFiles)
	listsTheMistake(t, "a plain repo", plain)
	listsTheMistake(t, "a subfolder", filepath.Join(plain, "src"))

	f.git(plain, "worktree", "add", "-q", at("wt-abs"))
	listsTheMistake(t, "a linked worktree", at("wt-abs"))
	f.git(plain, "-c", "worktree.useRelativePaths=true", "worktree", "add", "-q", at("wt-rel"))
	if b, _ := os.ReadFile(filepath.Join(at("wt-rel"), ".git")); strings.HasPrefix(strings.TrimPrefix(string(b), "gitdir: "), "/") {
		t.Errorf("worktree.useRelativePaths wrote an absolute path: %s", b)
	}
	listsTheMistake(t, "a linked worktree with relative paths", at("wt-rel"))

	f.git(tmp, "clone", "-q", "--bare", plain, at("bare.git"))
	f.git(at("bare.git"), "worktree", "add", "-q", at("wt-bare"))
	listsTheMistake(t, "a linked worktree of a bare repo", at("wt-bare"))

	subSrc := at("sub-src")
	f.repo(subSrc, layoutFiles)
	withSub := at("with-sub")
	f.repo(withSub, map[string]string{"top.txt": "top\n"})
	f.git(withSub, append(sub, "submodule", "add", "-q", subSrc, "s")...)
	f.git(withSub, "commit", "-qm", "sub")
	listsTheMistake(t, "a populated submodule", filepath.Join(withSub, "s"))

	mid := at("mid-src")
	f.repo(mid, map[string]string{"mid.txt": "mid\n"})
	f.git(mid, append(sub, "submodule", "add", "-q", subSrc, "n")...)
	f.git(mid, "commit", "-qm", "nested")
	outer := at("outer")
	f.repo(outer, map[string]string{"outer.txt": "outer\n"})
	f.git(outer, append(sub, "submodule", "add", "-q", mid, "m")...)
	f.git(outer, append(sub, "submodule", "update", "--init", "--recursive", "-q")...)
	listsTheMistake(t, "a nested submodule", filepath.Join(outer, "m", "n"))

	f.git(withSub, "worktree", "add", "-q", at("wt-sub"))
	f.git(at("wt-sub"), append(sub, "submodule", "update", "--init", "-q")...)
	if b, _ := os.ReadFile(filepath.Join(at("wt-sub"), "s", ".git")); !strings.Contains(string(b), "/worktrees/wt-sub/modules/s") {
		t.Errorf("the submodule in a linked worktree has %q", b)
	}
	listsTheMistake(t, "a submodule inside a linked worktree", filepath.Join(at("wt-sub"), "s"))

	link := at("link")
	os.Symlink(plain, link)
	if out, code := runHS(hs, link, append(os.Environ(), "PWD="+link), "check", "--all"); code != 1 || !strings.Contains(out, "src/a.js") {
		t.Errorf("a repo reached through a linked folder: exit %d\n%s", code, out)
	}

	// A socket path must fit in 104 bytes, so this repo lives in a short folder.
	short, err := os.MkdirTemp("/tmp", "hs")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	fsm := filepath.Join(short, "r")
	f.repo(fsm, layoutFiles)
	f.git(fsm, "config", "core.fsmonitor", "true")
	ln, err := net.Listen("unix", filepath.Join(fsm, ".git", "fsmonitor--daemon.ipc"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	listsTheMistake(t, "a repo with an fsmonitor socket", fsm)

	for _, c := range []struct{ name, flag string }{{"a reftable repo", "--ref-format=reftable"}, {"a sha256 repo", "--object-format=sha256"}} {
		d := at(strings.TrimPrefix(c.flag, "--"))
		os.MkdirAll(d, 0o755)
		f.git(d, "init", "-q", c.flag)
		for name, s := range layoutFiles {
			putFile(t, filepath.Join(d, name), s)
		}
		f.git(d, "add", "-A")
		f.git(d, "commit", "-qm", "start")
		listsTheMistake(t, c.name, d)
	}
	head, _ := os.ReadFile(filepath.Join(at("ref-format=reftable"), ".git", "HEAD"))
	if string(head) != "ref: refs/heads/.invalid\n" {
		t.Errorf("the reftable repo's HEAD is %q", head)
	}

	rebasing := at("rebasing")
	f.repo(rebasing, layoutFiles)
	putFile(t, filepath.Join(rebasing, "b.txt"), "b\n")
	f.git(rebasing, "add", "b.txt")
	f.git(rebasing, "commit", "-qm", "b")
	f.cmd(rebasing, "rebase", "--exec", "false", "HEAD~1").Run()
	if _, err := os.Stat(filepath.Join(rebasing, ".git", "rebase-merge")); err != nil {
		t.Fatal("the rebase did not stop")
	}
	listsTheMistake(t, "a repo in the middle of a rebase", rebasing)
}

// --- 5. Owner ---

func TestOwnerRule(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	r := filepath.Join(tmp, "r")
	f.repo(r, map[string]string{"f": "f\n"})
	f.git(r, "worktree", "add", "-q", filepath.Join(tmp, "wt"))
	src := filepath.Join(tmp, "src")
	f.repo(src, map[string]string{"s": "s\n"})
	f.git(r, "-c", "protocol.file.allow=always", "submodule", "add", "-q", src, "s")

	// Positive control: git skips its ownership check for a repo named in GIT_DIR.
	cmd := f.cmd(r, "status", "--porcelain")
	cmd.Env = append(cmd.Env, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "dubious ownership") {
		t.Fatalf("positive control: plain git did not see another owner: %v %s", err, out)
	}
	cmd = f.cmd(r, "status", "--porcelain")
	cmd.Env = append(cmd.Env, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1", "GIT_"+"DIR="+filepath.Join(r, ".git"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("positive control: plain git with GIT_DIR refused the repo: %v %s", err, out)
	}

	real := func(p string) string { q, _ := filepath.EvalSymlinks(p); return q }
	orig := fileOwner
	t.Cleanup(func() { fileOwner = orig })
	for _, c := range []struct{ name, dir, foreign string }{
		{"the top level", r, r},
		{"the git dir", r, filepath.Join(r, ".git")},
		{"a linked worktree's git dir", filepath.Join(tmp, "wt"), filepath.Join(r, ".git", "worktrees", "wt")},
		{"a linked worktree's common dir", filepath.Join(tmp, "wt"), filepath.Join(r, ".git")},
		{"a submodule's git dir", filepath.Join(r, "s"), filepath.Join(r, ".git", "modules", "s")},
		{"a submodule's parent git dir", filepath.Join(r, "s"), filepath.Join(r, ".git")},
	} {
		target, err := os.Stat(c.foreign)
		if err != nil {
			t.Fatal(err)
		}
		fileOwner = func(fi fs.FileInfo) (int, bool) {
			if os.SameFile(fi, target) {
				return os.Getuid() + 1, true
			}
			return os.Getuid(), true
		}
		pids := countGitStarts(t)
		_, err = gitRepoOf(c.dir)
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "is owned by user") || !strings.Contains(herr.Message, tilde(real(c.foreign))) {
			t.Errorf("%s owned by another user: %v", c.name, err)
		}
		if len(*pids) > 0 {
			t.Errorf("%s owned by another user: %d git processes started", c.name, len(*pids))
		}
	}
	fileOwner = orig
	for _, d := range []string{r, filepath.Join(tmp, "wt"), filepath.Join(r, "s")} {
		if _, err := gitRepoOf(d); err != nil {
			t.Errorf("%s, all yours: %v", d, err)
		}
	}
}

// --- 6. Hooks folder ---

func TestHooksFolder(t *testing.T) {
	hs := func(dir string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input", "hooks"}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	setup := func(t *testing.T) (*fixture, string, string) {
		f := newFixture(t)
		tmp := t.TempDir()
		dir := filepath.Join(tmp, "r")
		f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n"})
		return f, tmp, dir
	}
	setGlobal := func(t *testing.T, f *fixture, hooksPath string) {
		old, _ := os.ReadFile(filepath.Join(f.home, ".gitconfig"))
		putFile(t, filepath.Join(f.home, ".gitconfig"), string(old)+"[core]\n\thooksPath = "+hooksPath+"\n")
	}
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	refused := func(t *testing.T, out, line string, nothing ...string) {
		t.Helper()
		if !strings.Contains(out, line) {
			t.Errorf("want %q:\n%s", line, out)
		}
		for _, p := range nothing {
			if exists(p) {
				t.Errorf("%s was written", p)
			}
		}
	}
	tail := "add `hs check --staged` to that hook yourself"

	t.Run("repo core.hooksPath outside the repo", func(t *testing.T) {
		f, tmp, dir := setup(t)
		out := filepath.Join(tmp, "outside-hooks")
		f.git(dir, "config", "core.hooksPath", out)
		if p := plainOut(f, dir, "rev-parse", "--git-path", "hooks"); p != out {
			t.Errorf("positive control: plain git's hooks folder is %q", p)
		}
		_, o := hs(dir, "install", "pre-commit")
		refused(t, o, hooksPathOutside, filepath.Join(out, "pre-commit"))
	})
	t.Run("global relative core.hooksPath, .githooks a link out", func(t *testing.T) {
		f, tmp, dir := setup(t)
		setGlobal(t, f, ".githooks")
		elsewhere := filepath.Join(tmp, "elsewhere")
		os.MkdirAll(elsewhere, 0o755)
		os.Symlink(elsewhere, filepath.Join(dir, ".githooks"))
		_, o := hs(dir, "install", "pre-commit")
		refused(t, o, hooksPathOutside, filepath.Join(elsewhere, "pre-commit"))
	})
	t.Run(".git/hooks a link out", func(t *testing.T) {
		_, tmp, dir := setup(t)
		linked := filepath.Join(tmp, "linked-hooks")
		os.MkdirAll(linked, 0o755)
		os.RemoveAll(filepath.Join(dir, ".git", "hooks"))
		os.Symlink(linked, filepath.Join(dir, ".git", "hooks"))
		_, o := hs(dir, "install", "pre-commit")
		refused(t, o, tail, filepath.Join(linked, "pre-commit"))
		_, o = hs(dir, "uninstall", "pre-commit")
		refused(t, o, tail, filepath.Join(linked, "pre-commit"))
	})
	t.Run("pre-commit a link to a missing file outside", func(t *testing.T) {
		_, tmp, dir := setup(t)
		missing := filepath.Join(tmp, "missing-hook")
		hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
		os.Symlink(missing, hook)
		// Positive control: the write every other file gets follows the link.
		if err := writeAtomic(hook, []byte("x"), 0o755); err != nil || !exists(missing) {
			t.Fatalf("positive control: writeAtomic did not write through the link: %v", err)
		}
		os.Remove(missing)
		_, o := hs(dir, "install", "pre-commit")
		refused(t, o, tail, missing)
		if fi, err := os.Lstat(hook); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Error("the link was replaced")
		}
	})
	t.Run("pre-commit.local a link (uninstall)", func(t *testing.T) {
		_, tmp, dir := setup(t)
		if code, o := hs(dir, "install", "pre-commit"); code != 0 {
			t.Fatalf("install: %d\n%s", code, o)
		}
		hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
		target := filepath.Join(tmp, "their-hook")
		putFile(t, target, "#!/bin/sh\n")
		os.Symlink(target, hook+".local")
		_, o := hs(dir, "uninstall", "pre-commit")
		refused(t, o, tail)
		if b, _ := os.ReadFile(hook); !strings.Contains(string(b), preCommitMark) {
			t.Error("uninstall changed pre-commit")
		}
		if b, _ := os.ReadFile(target); string(b) != "#!/bin/sh\n" {
			t.Error("uninstall changed the link's target")
		}
	})
	t.Run("repo core.hooksPath=.githooks", func(t *testing.T) {
		f, _, dir := setup(t)
		f.git(dir, "config", "core.hooksPath", ".githooks")
		hook := filepath.Join(dir, ".githooks", "pre-commit")
		if code, o := hs(dir, "install", "pre-commit"); code != 0 || !strings.Contains(o, ".githooks/pre-commit") {
			t.Fatalf("install: %d\n%s", code, o)
		}
		if fi, err := os.Lstat(hook); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("install wrote %v, %v; want an executable .githooks/pre-commit", fi, err)
		}
		if _, o := hs(dir, "status"); !strings.Contains(o, ".githooks/pre-commit") {
			t.Errorf("hooks status does not find it:\n%s", o)
		}
		if code, o := hs(dir, "uninstall", "pre-commit"); code != 0 || exists(hook) {
			t.Errorf("uninstall: %d, still there %v\n%s", code, exists(hook), o)
		}
	})
	t.Run("global absolute core.hooksPath outside the repo", func(t *testing.T) {
		f, tmp, dir := setup(t)
		global := filepath.Join(tmp, "global-hooks")
		setGlobal(t, f, global)
		if code, o := hs(dir, "install", "pre-commit"); code != 0 || !exists(filepath.Join(global, "pre-commit")) {
			t.Errorf("install: %d, wrote %v\n%s", code, exists(filepath.Join(global, "pre-commit")), o)
		}
	})
	t.Run(".husky present", func(t *testing.T) {
		_, _, dir := setup(t)
		os.MkdirAll(filepath.Join(dir, ".husky"), 0o755)
		if code, o := hs(dir, "install", "pre-commit"); code != 0 {
			t.Fatalf("install: %d\n%s", code, o)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, ".husky", "pre-commit")); string(b) != huskyLine+"\n" {
			t.Errorf(".husky/pre-commit is %q", b)
		}
		if exists(filepath.Join(dir, ".git", "hooks", "pre-commit")) {
			t.Error("install wrote .git/hooks/pre-commit too")
		}
	})
}

// --- 7. Hook runs ---

// preToolUseIn runs hs hook claude-code pre-tool-use in-process for a session in dir.
func preToolUseIn(t *testing.T, dir string) (code int, stdout string, starts int, d time.Duration) {
	t.Helper()
	in := filepath.Join(t.TempDir(), "in.json")
	b, _ := json.Marshal(map[string]any{"cwd": dir, "tool_name": "Bash", "tool_input": map[string]string{"command": "ls"}})
	putFile(t, in, string(b))
	stdin, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	old := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = old }()
	pids := countGitStarts(t)
	start := time.Now()
	var out, errb bytes.Buffer
	code = run([]string{"hook", "claude-code", "pre-tool-use"}, &out, &errb)
	return code, out.String(), len(*pids), time.Since(start)
}

func TestHookRunsOnRefusedRepos(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	setUp := func(dir string) string {
		putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n")
		putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-001.md"), "---\nid: L-001\n"+mistakeLesson+"---\n")
		return dir
	}
	other := filepath.Join(tmp, "other")
	f.repo(other, map[string]string{"o": "o\n"})
	parent := filepath.Join(tmp, "parent")
	f.repo(parent, map[string]string{"p": "p\n"})

	empty := setUp(filepath.Join(parent, "empty"))
	os.MkdirAll(filepath.Join(empty, ".git"), 0o755)
	badHead := setUp(filepath.Join(parent, "bad-head"))
	for _, d := range []string{"objects", "refs"} {
		os.MkdirAll(filepath.Join(badHead, ".git", d), 0o755)
	}
	putFile(t, filepath.Join(badHead, ".git", "HEAD"), "nope\n")
	gitLink := setUp(filepath.Join(tmp, "git-link"))
	os.Symlink(filepath.Join(other, ".git"), filepath.Join(gitLink, ".git"))
	commondir := filepath.Join(tmp, "commondir")
	f.repo(commondir, map[string]string{"c": "c\n"})
	setUp(commondir)
	putFile(t, filepath.Join(commondir, ".git", "commondir"), filepath.Join(other, ".git")+"\n")
	alternates := filepath.Join(tmp, "alternates")
	f.repo(alternates, map[string]string{"a": "a\n"})
	setUp(alternates)
	putFile(t, filepath.Join(alternates, ".git", "objects", "info", "alternates"), filepath.Join(other, ".git", "objects")+"\n")

	for _, dir := range []string{empty, badHead, gitLink, commondir, alternates} {
		code, out, starts, d := preToolUseIn(t, dir)
		if code != 0 || out != "" || starts != 0 || d > 3*time.Second {
			t.Errorf("%s: exit %d, stdout %q, %d git processes, after %s; want 0, nothing, none, within 3 s", filepath.Base(dir), code, out, starts, d)
		}
	}

	// A check 1 fixture: the first call's git grows until the hook's 2 s budget stops it. A hook
	// run's memory kill is TestMemoryErrorEndsTheCommand's.
	mem := guardRepo(t, f)
	big := filepath.Join(mem, ".git", "big.config")
	putFile(t, big, "[a]\n\tb = x")
	sparseFile(t, big, 64*gb)
	cfg := filepath.Join(mem, ".git", "config")
	old, _ := os.ReadFile(cfg)
	putFile(t, cfg, string(old)+"[include]\n\tpath = "+big+"\n")
	if code, out, starts, d := preToolUseIn(t, mem); code != 0 || out != "" || starts == 0 || d > 3*time.Second {
		t.Errorf("a hook run on a check 1 fixture: exit %d, stdout %q, %d git processes, after %s", code, out, starts, d)
	}
}

// --- 8. Speed ---

func TestRepoCheckSpeed(t *testing.T) {
	if _, err := findRepo(".."); err != nil {
		t.Skipf("not in a repo checkout: %v", err)
	}
	median := func(ds []time.Duration) time.Duration {
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		return ds[len(ds)/2]
	}
	var find []time.Duration
	for i := 0; i < 20; i++ {
		start := time.Now()
		if _, err := findRepo(".."); err != nil {
			t.Fatal(err)
		}
		find = append(find, time.Since(start))
	}
	if m := median(find); m > 2*time.Millisecond {
		t.Errorf("the Go repo check takes %s, median of 20; want under 2 ms", m)
	}
	// The watch's share of a 20 ms call: starting it, and ending it once Wait has returned.
	var watch []time.Duration
	for i := 0; i < 20; i++ {
		cmd := exec.Command("/bin/sleep", "0.02")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		w := watchMemory(cmd.Process)
		added := time.Since(start)
		cmd.Wait()
		start = time.Now()
		w.end()
		watch = append(watch, added+time.Since(start))
	}
	if m := median(watch); m > time.Millisecond {
		t.Errorf("the memory watch adds %s to a 20 ms call, median of 20; want under 1 ms", m)
	}
}
