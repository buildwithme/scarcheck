package main

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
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

	"github.com/buildwithme/hindsight/cli/cloud"
)

// Acceptance checks of the memory guard and the pinned repo (docs/specs/hands-off-p1b-repo-check.md),
// numbered as there. Each attack has a positive control: plain git in the same fixture shows it.
// Memory tests push git to 1 GB each, so none runs in parallel; sparse files stay sparse (hs and
// these tests never read them).

const gb = 1 << 30

// controlPeak is what a memory attack's positive control must pass: twice what git needs for
// anything hs asks of it, and reached on a loaded machine within the alarm, while 1 GB is not
// always (the include.path case reached 1023 MB in 4 s). The guard's own bound stays 1.5 GB.
const controlPeak = gb / 2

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
// slower, so a run under controlPeak gets a second try and the higher one counts.
func plainPeakIn(t *testing.T, f *fixture, secs int, dir, stdin string, args ...string) uint64 {
	t.Helper()
	var peak uint64
	for try := 0; try < 2 && peak <= controlPeak; try++ {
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

// wantMemoryError runs one hs command in-process: it must fail with the memory error, the guard
// must kill each git within the limit of that git's own start, and its seam must report each kill
// at no more than 1.5 GB, and no git it started may be left. The limit leaves out hs's own work
// before the call (finding git, the repo walk, earlier calls), which a loaded machine slows down.
func wantMemoryError(t *testing.T, name string, within time.Duration, args ...string) {
	t.Helper()
	kills := memKills(t)
	pids := countGitStarts(t)
	var mu sync.Mutex
	var slow []string
	started := map[int]time.Time{}
	count, killed := gitStarted, gitMemKilled
	gitStarted = func(c *exec.Cmd) {
		mu.Lock()
		started[c.Process.Pid] = time.Now() // the guard watches git from just before this call
		mu.Unlock()
		count(c)
	}
	gitMemKilled = func(pid int, n uint64) {
		mu.Lock()
		if at, ok := started[pid]; ok && time.Since(at) > within {
			slow = append(slow, fmt.Sprintf("git %d after %s", pid, time.Since(at)))
		}
		mu.Unlock()
		killed(pid, n)
	}
	start := time.Now()
	var out, errb bytes.Buffer
	code := run(append([]string{"--no-input"}, args...), &out, &errb)
	d := time.Since(start)
	got := kills()
	mu.Lock()
	late := slices.Clone(slow)
	mu.Unlock()
	if code != 3 || !strings.Contains(errb.String(), "git used more than 1 GB") || len(got) == 0 || len(late) > 0 {
		t.Errorf("%s: exit %d after %s with %d kills, too slow: %v; want the memory error, each kill within %s of its git's start:\n%s%s",
			name, code, d, len(got), late, within, out.String(), errb.String())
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
		secs    int // the control's alarm, 0 means 1; a case with its own alarm grows slowly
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
		if peak := plainPeakIn(t, f, secs, dir, stdin, c.control...); peak <= controlPeak {
			t.Errorf("%s: positive control: plain git %v peaked at %d MB within %d s", c.name, c.control, peak>>20, secs)
			continue
		}
		within := 3 * time.Second
		if c.secs > 0 {
			// A slow grower's kill only has to beat the runner's own deadline, which would end git with
			// another error: under load the include.path parse alone took 4.6 s (2026-11-03).
			within = gitCallTimeout - time.Second
		}
		wantMemoryError(t, c.name, within, append([]string{"-C", dir}, c.hs...)...)
	}

	// The staged entry names a commit whose header claims 3 GB. git cat-file --batch writes the
	// header before it allocates, so the batch reader's 64 MB cap stops git first, within
	// milliseconds and far below 1 GB, and the check skips the object as too big to read. The
	// guard on the batch reader is shown by TestMemoryGuardUnit's fake cat-file.
	dir := guardRepo(t, f)
	oid := bigLooseObject(t, filepath.Join(dir, ".git"), "commit")
	f.git(dir, "update-index", "--add", "--cacheinfo", "100644,"+oid+",big.js")
	// A lesson that reads the staged file, so the batch reader asks for the object.
	putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-002.md"), "---\nid: L-002\n"+mistakeLesson+"---\n")
	if peak := plainPeak(t, f, dir, oid+"\n", "cat-file", "--batch"); peak <= controlPeak {
		t.Errorf("staged 3 GB commit: positive control: plain git cat-file --batch peaked at %d MB within 1 s", peak>>20)
	}
	kills := memKills(t)
	pids := countGitStarts(t)
	start := time.Now()
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "check", "--staged"}, &out, &errb)
	if d := time.Since(start); code != 0 || d > 3*time.Second || !strings.Contains(errb.String(), "1 file skipped (over 64 MB): big.js") {
		t.Errorf("staged 3 GB commit: exit %d after %s, want it skipped within 3 s:\n%s%s", code, d, out.String(), errb.String())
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
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// alloc <n>: dirty n bytes of its own memory, 64 MB at a time, so a guard that stops it late
// sees it pass the bound. map:<file> <n>: map the file read-only, read n bytes.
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
		var held [][]byte
		for left := n; left > 0; left -= 64 << 20 {
			b := make([]byte, min(left, 64<<20))
			for i := 0; i < len(b); i += 4096 {
				b[i] = 1
			}
			held = append(held, b)
			sum += b[len(b)-1]
		}
		runtime.KeepAlive(held)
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

	// Allocating is killed, at no more than 1.5 GB. The helper grows to 3 GB, so a guard that
	// stops it late is caught by the bound, not only by a missing kill.
	const grow = 3 * gb
	allocTime := 3 * time.Second
	if runtime.GOOS == "linux" {
		// Dirtying 1.5 GB takes seconds in a busy Linux VM. The real limit is the kill-size check
		// below: a guard that stops the helper past 1.5 GB fails it however fast it ran.
		allocTime = 6 * time.Second
	}
	useGitCandidates(t, fakeGit(t, fmt.Sprintf("exec '%s' alloc %d", helper, grow)))
	dir := fakeRepo(t)
	pids := countGitStarts(t)
	start := time.Now()
	_, err := runGit(dir, "ls-files", "-z")
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "more than 1 GB") || time.Since(start) > allocTime {
		t.Fatalf("a git that allocates 3 GB: %v after %s", err, time.Since(start))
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
		func() error { _, err := startGitBatchUntil(dir, time.Time{}); return err },
		func() error { _, _, _, err := hooksFolder(dir); return err },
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
	useGitCandidates(t, fakeGit(t, fmt.Sprintf("exec '%s' alloc %d", helper, grow)))
	tree := &objTree{root: fakeRepo(t), blobs: map[string]string{"a": strings.Repeat("a", 40)}}
	start = time.Now()
	_, err = tree.Read("a")
	tree.Close()
	if !errors.As(err, &herr) || !strings.Contains(herr.Message, "more than 1 GB") || time.Since(start) > allocTime {
		t.Errorf("a cat-file that allocates 3 GB: %v after %s", err, time.Since(start))
	}
	if k := kills(); len(k) != 2 || k[1] > size {
		t.Errorf("kills %v, want a second one at no more than 1.5 GB", k)
	}

	// A read error kills git and fails the call: one that says no such process too, since only
	// Kill can tell whether git has really gone.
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
	defer func() { gitMemRead = procMemory }()
	reaped := exec.Command("/usr/bin/true")
	if err := reaped.Run(); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func(int) (uint64, error){
		"EPERM": func(int) (uint64, error) { return 0, syscall.EPERM },
		// The platform's own read of a process that is gone, while git runs.
		"no such process": func(int) (uint64, error) { return procMemory(reaped.Process.Pid) },
	} {
		gitMemRead = read
		pids = countGitStarts(t)
		start = time.Now()
		_, err = runGit(dir, "ls-files", "-z")
		if err == nil || !strings.Contains(err.Error(), "cannot read how much memory git uses") || time.Since(start) > time.Second {
			t.Errorf("a memory read failing with %s: %v after %s, want the call failed at once", name, err, time.Since(start))
		}
		if len(*pids) != 1 || !processGone((*pids)[0]) {
			t.Errorf("a memory read failing with %s: git processes %v, want one, killed", name, *pids)
		}
	}
}

// A batch answer out of step (another object's "missing", a size that is not one) stops git at
// once: nobody reads what it writes next, so closing the reader does not wait for the deadline.
func TestBatchOutOfStepStopsGit(t *testing.T) {
	old := gitBatchTimeout
	t.Cleanup(func() { gitBatchTimeout = old })
	gitBatchTimeout = 20 * time.Second
	obj := strings.Repeat("a", 40)
	for name, answer := range map[string]string{"another object's missing": strings.Repeat("b", 40) + " missing", "a size that is not one": obj + " blob x"} {
		useGitCandidates(t, fakeGit(t, "read obj; echo '"+answer+"'; exec yes"))
		tree := &objTree{root: fakeRepo(t), blobs: map[string]string{"a": obj}}
		pids := countGitStarts(t)
		start := time.Now()
		_, err := tree.Read("a") // a stream out of step closes the reader
		if err == nil || !strings.Contains(err.Error(), answer) || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %v after %s, want the answer as the error and git stopped well before the 20 s deadline", name, err, time.Since(start))
		}
		if len(*pids) == 0 || slices.ContainsFunc(*pids, func(pid int) bool { return !processGone(pid) }) {
			t.Errorf("%s: git processes %v, want all gone", name, *pids)
		}
	}
}

// Once Wait has reaped git, a failing read stays quiet: Kill says the process is done.
func TestMemoryWatchQuietAfterWait(t *testing.T) {
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	w := watchMemory(cmd.Process)
	<-w.done // the first read fails at once
	w.end()
	if w.readErr != nil || w.memory {
		t.Errorf("a watch of a reaped git: readErr %v, memory %v; want neither", w.readErr, w.memory)
	}
	if err := w.killErr(cmd.ProcessState, nil, "git version"); err != nil {
		t.Errorf("a watch of a reaped git: %v", err)
	}
}

// The watch reads every 10 ms, and every 2 ms once git passes 512 MB.
func TestMemoryWatchPollsFasterPast512MB(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	const each = 20
	var mu sync.Mutex
	var at []time.Time
	gitMemRead = func(int) (uint64, error) {
		mu.Lock()
		defer mu.Unlock()
		at = append(at, time.Now())
		if len(at) <= each {
			return 100 << 20, nil
		}
		return 600 << 20, nil
	}
	defer func() { gitMemRead = procMemory }()
	w := watchMemory(cmd.Process)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		n := len(at)
		mu.Unlock()
		if n > 2*each {
			break
		}
	}
	w.end()
	mu.Lock()
	defer mu.Unlock()
	if len(at) <= 2*each {
		t.Fatalf("%d reads in 5 s", len(at))
	}
	median := func(from int) time.Duration {
		var gaps []time.Duration
		for i := from; i < from+each; i++ {
			gaps = append(gaps, at[i+1].Sub(at[i]))
		}
		sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
		return gaps[each/2]
	}
	// Timers only slip late, and a loaded machine slips both; the fast gap stays under half.
	if slow, fast := median(0), median(each); fast > slow/2 || slow < 10*time.Millisecond {
		t.Errorf("median gap below 512 MB %s, above %s; want 10 ms or more, and under half that", slow, fast)
	}
}

// The memory error needs both: the watch killed git, and git died of that SIGKILL. A git that
// exited on its own, or was stopped by the deadline's SIGTERM, keeps its own result.
func TestKillErrNeedsSIGKILL(t *testing.T) {
	ended := func(sig syscall.Signal) *os.ProcessState {
		t.Helper()
		cmd := exec.Command("/bin/sleep", "5")
		if sig == 0 {
			cmd = exec.Command("/usr/bin/true")
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if sig != 0 {
			cmd.Process.Signal(sig)
		}
		cmd.Wait()
		return cmd.ProcessState
	}
	exited, termed, killed := ended(0), ended(syscall.SIGTERM), ended(syscall.SIGKILL)
	defer takeMemoryHit()
	for _, c := range []struct {
		name string
		w    *memWatch
		ps   *os.ProcessState
		want string
	}{
		{"memory, exited", &memWatch{memory: true}, exited, ""},
		{"memory, SIGTERM", &memWatch{memory: true}, termed, ""},
		{"memory, SIGKILL", &memWatch{memory: true}, killed, "more than 1 GB"},
		{"read error, exited", &memWatch{readErr: syscall.EPERM}, exited, ""},
		{"read error, SIGKILL", &memWatch{readErr: syscall.EPERM}, killed, "cannot read how much memory"},
		{"nothing, SIGKILL", &memWatch{}, killed, ""},
	} {
		err := c.w.killErr(c.ps, nil, "git ls-files")
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// hasHead is false only when git exits 1; a runner error counts as a HEAD, so the caller's next
// call fails with it.
func TestHasHeadPassesRunnerErrorsOn(t *testing.T) {
	for _, c := range []struct {
		name, body string
		want       bool
	}{
		{"exit 1", "exit 1", false},
		{"exit 128", "exit 128", true},
		{"output over the 64 KB cap", "/usr/bin/yes a | /usr/bin/head -c 100000", true},
	} {
		useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), `case "$1" in
version) echo "git version 2.54.0"; exit 0;;
rev-parse) [ "$2" = --verify ] || { echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR"; exit 0; };;
config) [ "$2" = --list ] && exit 0; exit 1;;
esac
`+c.body))
		if got := hasHead(fakeRepo(t)); got != c.want {
			t.Errorf("%s: hasHead %v, want %v", c.name, got, c.want)
		}
	}
}

// After a memory stop the command writes no file, though its code drops the error: hs compile
// reads HEAD through hasHead and markFailing before it writes the rules files.
func TestMemoryStopWritesNothing(t *testing.T) {
	helper := memHelper(t)
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), fmt.Sprintf(`case "$1" in
version) echo "git version 2.54.0"; exit 0;;
rev-parse) [ "$2" = --verify ] && exec '%s' alloc %d; echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR"; exit 0;;
config) [ "$2" = --list ] && exit 0; exit 1;;
esac
exit 0`, helper, 3*gb)))
	dir := fakeRepo(t)
	putFile(t, filepath.Join(dir, ".hindsight", "config.toml"), "version = 1\n[compile]\ntargets = [\"claude-code\"]\n")
	putFile(t, filepath.Join(dir, ".hindsight", "lessons", "L-001.md"), "---\nid: L-001\n"+mistakeLesson+"---\n")
	t.Setenv("HS_TEST_HOME", t.TempDir())
	kills := memKills(t)
	var out, errb bytes.Buffer
	code := run([]string{"-C", dir, "--no-input", "compile"}, &out, &errb)
	if code != 3 || !strings.Contains(errb.String(), "more than 1 GB") || len(kills()) != 1 {
		t.Errorf("hs compile on a memory fixture: exit %d, %d kills; want 3 with the memory error\n%s%s", code, len(kills()), out.String(), errb.String())
	}
	if _, err := os.Lstat(filepath.Join(dir, "CLAUDE.md")); err == nil {
		t.Error("hs compile wrote CLAUDE.md after git was stopped for memory")
	}

	// Every writer refuses while the error stands, and writes again once the command is over:
	// the file writers, the state log and its folder, a delete, and the CI step summary.
	keep := filepath.Join(t.TempDir(), "keep")
	putFile(t, keep, "x")
	hookRepo := fakeRepo(t)
	hook := filepath.Join(hookRepo, ".git", "hooks", "pre-commit")
	putFile(t, hook, preCommitScript(false))
	// A settings file install created, with its signed backup: uninstall would delete it.
	sr := &Repo{Root: hookRepo}
	settings := filepath.Join(hookRepo, ".claude", "settings.json")
	saveBackup(sr, settings, nil, false, []byte("{}\n"))
	putFile(t, settings, "{}\n")
	// A lesson the server deleted, in the repo and in the personal folder: a pull deletes both.
	sdir, _ := filepath.EvalSymlinks(fakeRepo(t))
	lp := filepath.Join(sdir, ".hindsight", "lessons", "L-002.md")
	putFile(t, lp, "---\nid: L-002\n"+mistakeLesson+"---\n")
	lb, _ := os.ReadFile(lp)
	l, err := parseLesson(lp, lb)
	if err != nil {
		t.Fatal(err)
	}
	l.Path = lp
	xdg, testHome := os.Getenv("XDG_CONFIG_HOME"), os.Getenv("HS_TEST_HOME") // personalDir's base, changed below for the key check
	personal := filepath.Join(personalDir("acme"), "L-001.md")
	putFile(t, personal, "---\nid: L-001\n"+mistakeLesson+"---\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"lessons":[],"deleted":["L-001","L-002"],"cursor":1}`)
	}))
	defer srv.Close()
	cl, err := cloud.New(srv.URL, "hs_dev_x", version)
	if err != nil {
		t.Fatal(err)
	}
	cloud.Enabled = true
	t.Cleanup(resetNetwork)
	newPull := func() *syncRun {
		return &syncRun{g: &Global{ui: &UI{out: io.Discard, err: io.Discard}}, r: &Repo{Root: sdir}, cl: cl, ws: "acme", repo: "o/r",
			st:    &syncState{Lessons: map[string]syncEntry{"L-002": {Rev: 1, Hash: wireHash(toWire(l, "o/r"))}}, Personal: map[string]syncEntry{"L-001": {Rev: 1}}},
			local: map[string]*Lesson{"L-002": l}, seen: map[string]*wireLesson{}, goneThere: map[string]bool{}, recreate: map[string]bool{}, gone: map[string]bool{}, noCopy: map[string]bool{}}
	}
	// appendJSONL's own gate: its folder and .gitignore are there, so ensureDir writes nothing.
	pre := filepath.Join(fakeRepo(t), ".hindsight", "state")
	putFile(t, filepath.Join(pre, ".gitignore"), "*\n")
	gitMemoryErr(nil)
	base := t.TempDir()
	p := filepath.Join(base, "f")
	t.Setenv("GITHUB_STEP_SUMMARY", p)
	// The state writers get a repo, so only the memory stop refuses them; nothing may appear under its .hindsight.
	stateRepo := fakeRepo(t)
	for name, write := range map[string]func() error{
		"writeIn": func() error {
			d, _ := (&Repo{Root: stateRepo}).files()
			return d.writeIn(".hindsight/x.md", []byte("x"), 0o644, noLinks)
		},
		"writeGlobalHook": func() error { return writeGlobalHook(p, "", []byte("x"), 0o755) },
		"appendJSONL": func() error {
			return appendJSONL(&Repo{Root: stateRepo}, ".hindsight/state/events.jsonl", Event{Type: "caught"})
		},
		"ensureDir": func() error { return ensureDir(&Repo{Root: stateRepo}, ".hindsight/state") },
		"writeStepSummary": func() error {
			writeStepSummary(nil, "stats")
			return memoryStopped()
		},
	} {
		if err := write(); err == nil || !strings.Contains(err.Error(), "more than 1 GB") {
			t.Errorf("%s after a memory stop: %v", name, err)
		}
		if ents, _ := os.ReadDir(base); len(ents) > 0 {
			t.Errorf("%s wrote %s after a memory stop", name, ents[0].Name())
			os.RemoveAll(filepath.Join(base, ents[0].Name()))
		}
		if _, err := os.Lstat(filepath.Join(stateRepo, ".hindsight")); err == nil {
			t.Errorf("%s made .hindsight in the repo after a memory stop", name)
			os.RemoveAll(filepath.Join(stateRepo, ".hindsight"))
		}
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("%s removed a file after a memory stop", name)
			putFile(t, keep, "x")
		}
	}
	if err := appendJSONL(&Repo{Root: filepath.Dir(filepath.Dir(pre))}, ".hindsight/state/events.jsonl", Event{Type: "caught"}); err == nil || fileExists(filepath.Join(pre, "events.jsonl")) {
		t.Errorf("appendJSONL into an existing state folder after a memory stop: %v", err)
	}
	if _, err := restoreSettings(sr, settings, []byte("{}\n"), []byte("{}\n")); err == nil || !fileExists(settings) || !fileExists(backupPath(sr, settings)) {
		t.Errorf("uninstall's restore after a memory stop: %v, settings there %v, backup there %v", err, fileExists(settings), fileExists(backupPath(sr, settings)))
	}
	// The allowance log, its folder and .gitignore there already.
	if err := (&Repo{Root: filepath.Dir(filepath.Dir(pre))}).withAllowances(func(add func(allowance)) { add(allowance{Lesson: "L-001"}) }); err == nil || fileExists(filepath.Join(pre, "allowances.jsonl")) {
		t.Errorf("withAllowances after a memory stop: %v, log there %v", err, fileExists(filepath.Join(pre, "allowances.jsonl")))
	}
	// A reinstall over a settings file changed since install drops its backup, unless a memory stop came first.
	saveBackup(sr, settings, []byte("changed\n"), true, []byte("{}\n"))
	if !fileExists(backupPath(sr, settings)) {
		t.Error("saveBackup removed the backup of a changed file after a memory stop")
	}
	if herr := newPull().pull(false, ""); herr != nil || !fileExists(lp) || !fileExists(personal) {
		t.Errorf("hs sync after a memory stop: %v, repo copy there %v, personal copy there %v", herr, fileExists(lp), fileExists(personal))
	}
	// No crash report, no allow key, no settings folder: the memory error is what ended the command.
	t.Setenv("HS_TEST_HOME", t.TempDir()) // no crash report and no key there yet
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cache, _ := homePath(homeCache, "")
	if herr := internalErr(errors.New("broke")); herr.Code != "HS002" || fileExists(cache) {
		t.Errorf("internalErr after a memory stop: %s, crash folder there %v", herr.Message, fileExists(cache))
	}
	if key := allowKey(); key != nil || fileExists(allowKeyPath()) {
		t.Errorf("allowKey made a key after a memory stop")
	}
	// Without a key, install drops the backup (no exact restore later), unless a memory stop came first.
	saveBackup(sr, settings, nil, false, []byte("{}\n"))
	if !fileExists(backupPath(sr, settings)) {
		t.Error("saveBackup without a key removed the backup after a memory stop")
	}
	installRepo := fakeRepo(t)
	putFile(t, filepath.Join(installRepo, ".hindsight", "config.toml"), "version = 1\n")
	if _, herr := cmdHooks(&Global{ui: &UI{out: io.Discard, err: io.Discard}, dir: installRepo}, []string{"install", "claude-code"}); herr == nil || herr.Code != "HS002" || fileExists(filepath.Join(installRepo, ".claude")) {
		t.Errorf("hooks install after a memory stop: %v, .claude made %v", herr, fileExists(filepath.Join(installRepo, ".claude")))
	}
	// Uninstall stops before it removes hs's own hook.
	g := &Global{ui: &UI{out: io.Discard, err: io.Discard}, dir: hookRepo}
	if _, herr := uninstallPreCommit(g, &Repo{Root: hookRepo}); herr == nil || !strings.Contains(herr.Message, "more than 1 GB") {
		t.Errorf("uninstall after a memory stop: %v", herr)
	}
	if _, err := os.Lstat(hook); err != nil {
		t.Error("uninstall removed the hook after a memory stop")
	}
	takeMemoryHit()
	if err := writeGlobalHook(p, "", []byte("x"), 0o755); err != nil {
		t.Errorf("writeGlobalHook once the command is over: %v", err)
	}
	// Positive control: with the error gone, the same pull deletes both copies.
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HS_TEST_HOME", testHome)
	if herr := newPull().pull(false, ""); herr != nil || fileExists(lp) || fileExists(personal) {
		t.Errorf("positive control: the pull once the command is over: %v, repo copy there %v, personal copy there %v", herr, fileExists(lp), fileExists(personal))
	}
}

// The command exits with the memory error even when its code drops the error: hs hooks status
// ignores a failed hooks folder read, its last git call. A hook run still exits 0.
func TestMemoryErrorEndsTheCommand(t *testing.T) {
	helper := memHelper(t)
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), fmt.Sprintf(`case "$1" in
version) echo "git version 2.54.0"; exit 0;;
rev-parse) echo "$GIT_WORK_TREE"; echo "$GIT_DIR"; echo "$GIT_DIR"; exit 0;;
config) [ "$2" = --list ] && exit 0; [ "$5" = core.hooksPath ] && exec '%s' alloc %d; exit 1;;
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
	if code, out, _, _, d := preToolUseIn(t, hookDir); code != 0 || out != "" || d > 3*time.Second || len(kills()) != 1 {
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
	if _, err := procMemory(1); err == nil || errors.Is(err, syscall.ESRCH) {
		t.Errorf("pid 1: %v, want a read error other than no such process", err)
	}
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := procMemory(cmd.Process.Pid); !errors.Is(err, syscall.ESRCH) {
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
		// A kernel before 4.5 has no RssAnon: VmRSS less what files and shared memory hold.
		{"Name:\tgit\nState:\tR (running)\nVmRSS:\t 900000 kB\nRssFile:\t 800000 kB\nRssShmem:\t 50000 kB\nVmSwap:\t 1024 kB\n", 51024 << 10, true},
		{"Name:\tgit\nState:\tR (running)\nVmRSS:\t 900000 kB\nVmSwap:\t 1024 kB\n", 901024 << 10, true},
		{"Name:\tgit\nState:\tR (running)\nVmRSS:\t 100 kB\nRssFile:\t 200 kB\n", 0, true},
		{"Name:\tgit\nState:\tS (sleeping)\nVmSwap:\t 1 kB\n", 0, false},
		{"Name:\tgit\nVmRSS:\t lots kB\n", 0, false},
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
	if peak := plainPeak(t, f, empty, "", "rev-parse", "--show-toplevel"); peak <= controlPeak {
		t.Errorf("positive control: plain git from an empty .git peaked at %d MB", peak>>20)
	}
	wantNoRepo(t, "an empty .git inside a repo whose commondir links to /dev/zero", empty, true)

	bareish := filepath.Join(tmp, "bareish")
	putFile(t, filepath.Join(bareish, "HEAD"), "ref: refs/heads/main\n")
	if err := os.Symlink("/dev/zero", filepath.Join(bareish, "commondir")); err != nil {
		t.Fatal(err)
	}
	if peak := plainPeak(t, f, bareish, "", "rev-parse", "--git-dir"); peak <= controlPeak {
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

	// A folder inside the person's repo P whose .git reaches P's refs and objects through links
	// inside refs/ and objects/: plain git reads P's commit there.
	p := newRepo("p", "the person's repo", map[string]string{"p.txt": "p\n"})
	pHead := f.git(p, "rev-parse", "HEAD")
	var loose []string
	ents, _ := os.ReadDir(filepath.Join(p, ".git", "objects"))
	for _, e := range ents {
		if len(e.Name()) == 2 {
			loose = append(loose, e.Name())
		}
	}
	readsP := func(dir string) func() string {
		return func() string {
			if s := subject(dir); s != "the person's repo" {
				return "plain git read " + s
			}
			return ""
		}
	}
	evil := func(name string, linkRefs, linkObjects bool) string {
		e := filepath.Join(p, name)
		g := filepath.Join(e, ".git")
		putFile(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
		os.MkdirAll(filepath.Join(g, "refs"), 0o755)
		if linkRefs {
			os.Symlink("../../../.git/refs/heads", filepath.Join(g, "refs", "heads"))
		} else {
			putFile(t, filepath.Join(g, "refs", "heads", "main"), pHead+"\n")
		}
		for _, d := range loose {
			if linkObjects {
				os.MkdirAll(filepath.Join(g, "objects"), 0o755)
				os.Symlink("../../../.git/objects/"+d, filepath.Join(g, "objects", d))
				continue
			}
			files, _ := os.ReadDir(filepath.Join(p, ".git", "objects", d))
			for _, fl := range files {
				b, _ := os.ReadFile(filepath.Join(p, ".git", "objects", d, fl.Name()))
				putFile(t, filepath.Join(g, "objects", d, fl.Name()), string(b))
			}
		}
		return e
	}
	e := evil("evil", true, true)
	add("refs/heads and each objects/XX link into the repo around it", e, 0, readsP(e))
	e = evil("evil-objects", false, true)
	add("each objects/XX links into the repo around it", e, 0, readsP(e))
	e = evil("evil-refs", true, false)
	add("refs/heads links into the repo around it", e, 0, readsP(e))

	// A linked worktree's own refs and logs, linked to another repo's.
	base := mine("wt-refs")
	wtRefs := filepath.Join(tmp, "wt-refs-wt")
	f.git(base, "worktree", "add", "-q", wtRefs)
	os.MkdirAll(filepath.Join(base, ".git", "worktrees", "wt-refs-wt", "refs"), 0o755)
	os.Symlink(filepath.Join(otherGit, "refs", "heads"), filepath.Join(base, ".git", "worktrees", "wt-refs-wt", "refs", "bisect"))
	add("a linked worktree's refs/bisect is a link to another repo's refs", wtRefs, 0, func() string {
		if s := plainOut(f, wtRefs, "rev-parse", "refs/bisect/main"); s != otherHead {
			return "plain git's refs/bisect/main is " + s
		}
		return ""
	})
	base = mine("wt-logs")
	wtLogs := filepath.Join(tmp, "wt-logs-wt")
	f.git(base, "worktree", "add", "-q", wtLogs)
	os.RemoveAll(filepath.Join(base, ".git", "worktrees", "wt-logs-wt", "logs"))
	os.Symlink(filepath.Join(otherGit, "logs"), filepath.Join(base, ".git", "worktrees", "wt-logs-wt", "logs"))
	add("a linked worktree's logs is a link to another repo's", wtLogs, 0, func() string {
		if s, want := plainOut(f, wtLogs, "rev-parse", "HEAD@{1}"), f.git(other, "rev-parse", "HEAD~1"); !strings.Contains(s, want) {
			return "plain git's HEAD@{1} is " + s + ", not " + want
		}
		return ""
	})

	// What the other repo's config, info and a shallow file would tell git through a link.
	f.git(other, "config", "hs.mark", "other")
	putFile(t, filepath.Join(otherGit, "info", "exclude"), "hidden-by-other\n")
	shallowSrc := filepath.Join(tmp, "shallow-src")
	putFile(t, shallowSrc, otherHead+"\n")

	headOther := newRepo("head-other", "head other", map[string]string{"h.txt": "h\n"})
	f.git(headOther, "branch", "only-there")
	f.git(headOther, "symbolic-ref", "HEAD", "refs/heads/only-there")
	packed := newRepo("packed", "packed repo", map[string]string{"o.txt": "o\n"})
	f.git(packed, "repack", "-a", "-d", "-q")
	f.git(packed, "tag", "only-packed")
	f.git(packed, "pack-refs", "--all")
	packedHead := f.git(packed, "rev-parse", "HEAD")
	packDir := filepath.Join(packed, ".git", "objects", "pack")
	linkedPack := mine("link-pack-files")
	packFiles, _ := os.ReadDir(packDir)
	for _, pf := range packFiles {
		if strings.HasPrefix(pf.Name(), "pack-") {
			os.Symlink(filepath.Join(packDir, pf.Name()), filepath.Join(linkedPack, ".git", "objects", "pack", pf.Name()))
		}
	}
	add("links at objects/pack/pack-*.idx and .pack", linkedPack, 0, func() string {
		if s := plainOut(f, linkedPack, "cat-file", "-t", packedHead); s != "commit" {
			return "plain git cannot read the other repo's packed commit: " + s
		}
		return ""
	})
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
		{"packed-refs", "packed-refs", filepath.Join(packed, ".git", "packed-refs"), func(dir string) string {
			if s := plainOut(f, dir, "rev-parse", "--verify", "-q", "refs/tags/only-packed"); s != packedHead {
				return "plain git's refs/tags/only-packed is " + s
			}
			return ""
		}},
		{"config", "config", filepath.Join(otherGit, "config"), func(dir string) string {
			if s := plainOut(f, dir, "config", "--get", "hs.mark"); s != "other" {
				return "plain git's hs.mark is " + s
			}
			return ""
		}},
		{"info", "info", filepath.Join(otherGit, "info"), func(dir string) string {
			if s := plainOut(f, dir, "check-ignore", "hidden-by-other"); s != "hidden-by-other" {
				return "plain git does not ignore hidden-by-other: " + s
			}
			return ""
		}},
		{"logs", "logs", filepath.Join(otherGit, "logs"), func(dir string) string {
			if s, want := plainOut(f, dir, "rev-parse", "HEAD@{1}"), f.git(other, "rev-parse", "HEAD~1"); !strings.Contains(s, want) {
				return "plain git's HEAD@{1} is " + s + ", not " + want
			}
			return ""
		}},
		{"shallow", "shallow", shallowSrc, func(dir string) string {
			if s := plainOut(f, dir, "rev-parse", "--is-shallow-repository"); s != "true" {
				return "plain git's shallow answer is " + s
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

	// A reftable repo whose reftable folder holds links to another reftable repo's tables.
	// git before 2.45 has no --ref-format; the rest of this test still runs.
	if out, err := f.cmd(tmp, "init", "-q", "--ref-format=reftable", "reftable-probe").CombinedOutput(); err != nil {
		t.Logf("skipped reftable links: this git cannot make a reftable repo (git 2.45 or later can): %v %s", err, out)
	} else {
		os.RemoveAll(filepath.Join(tmp, "reftable-probe"))
		reftableRepo := func(name, subject string) string {
			d := filepath.Join(tmp, name)
			os.MkdirAll(d, 0o755)
			f.git(d, "init", "-q", "--ref-format=reftable")
			f.git(d, "commit", "--allow-empty", "-qm", subject)
			return d
		}
		rtOther := reftableRepo("rt-other", "other reftable repo")
		rtMine := reftableRepo("rt-mine", "mine")
		rtDir := filepath.Join(rtMine, ".git", "reftable")
		os.RemoveAll(rtDir)
		os.MkdirAll(rtDir, 0o755)
		tables, _ := os.ReadDir(filepath.Join(rtOther, ".git", "reftable"))
		for _, tb := range tables {
			os.Symlink(filepath.Join(rtOther, ".git", "reftable", tb.Name()), filepath.Join(rtDir, tb.Name()))
		}
		rtOtherHead := f.git(rtOther, "rev-parse", "HEAD")
		add("links in reftable", rtMine, 0, func() string {
			if s := plainOut(f, rtMine, "rev-parse", "refs/heads/main"); s != rtOtherHead {
				return "plain git's main is " + s
			}
			return ""
		})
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

// A linked worktree of a reftable repo keeps its own refs in its own reftable folder: links there
// would make git read another repo's per-worktree refs.
func TestLinkedWorktreeReftableIsWalked(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	reftableRepo := func(name string) string {
		d := filepath.Join(tmp, name)
		os.MkdirAll(d, 0o755)
		if out, err := f.cmd(d, "init", "-q", "--ref-format=reftable").CombinedOutput(); err != nil {
			t.Skipf("this git cannot make a reftable repo (git 2.45 or later can): %v %s", err, out)
		}
		f.git(d, "commit", "--allow-empty", "-qm", name)
		return d
	}
	other := reftableRepo("other")
	f.git(other, "update-ref", "refs/bisect/bad", "HEAD")
	otherHead := f.git(other, "rev-parse", "HEAD")
	mine := reftableRepo("mine")
	wt := filepath.Join(tmp, "mine-wt")
	f.git(mine, "worktree", "add", "-q", wt)
	if _, err := findRepo(wt); err != nil {
		t.Fatalf("a reftable repo's linked worktree is refused: %v", err)
	}
	wtTables := filepath.Join(mine, ".git", "worktrees", "mine-wt", "reftable")
	if fi, err := os.Lstat(wtTables); err != nil || !fi.IsDir() {
		t.Fatalf("the worktree's git dir has no reftable folder: %v", err)
	}
	os.RemoveAll(wtTables)
	os.MkdirAll(wtTables, 0o755)
	tables, _ := os.ReadDir(filepath.Join(other, ".git", "reftable"))
	for _, tb := range tables {
		os.Symlink(filepath.Join(other, ".git", "reftable", tb.Name()), filepath.Join(wtTables, tb.Name()))
	}
	if s := plainOut(f, wt, "rev-parse", "refs/bisect/bad"); s != otherHead {
		t.Fatalf("positive control: plain git's refs/bisect/bad in the worktree is %s, not %s", s, otherHead)
	}
	_, err := findRepo(wt)
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "mine-wt/reftable/") || !strings.Contains(herr.Message, "is a link") {
		t.Errorf("links in a linked worktree's reftable: want HS002 naming the link, got %v", err)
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

// Each rule of the repo check has a fixture that fails once the rule is gone, and every folder the
// check lists must be a folder it can read. Refused within a second, before git starts.
func TestRepoCheckRules(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	repo := func(name string) string {
		d := filepath.Join(tmp, name)
		f.repo(d, map[string]string{"f.txt": "f\n"})
		return d
	}
	refused := func(name, dir, reason string) {
		t.Helper()
		pids := countGitStarts(t)
		start := time.Now()
		_, err := gitRepoOf(dir)
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, reason) {
			t.Errorf("%s: %v, want HS002 naming %q", name, err, reason)
		}
		if len(*pids) > 0 {
			t.Errorf("%s: %d git processes started", name, len(*pids))
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s: refused after %s", name, d)
		}
	}

	r := repo("objects-info")
	os.RemoveAll(filepath.Join(r, ".git", "objects", "info"))
	os.Symlink(t.TempDir(), filepath.Join(r, ".git", "objects", "info"))
	refused("a link at objects/info", r, "objects/info is a link")

	pack := func(r string) string { return filepath.Join(r, ".git", "objects", "pack") }
	r = repo("pack-fifo")
	os.RemoveAll(pack(r))
	if err := syscall.Mkfifo(pack(r), 0o644); err != nil {
		t.Fatal(err)
	}
	refused("a FIFO at objects/pack", r, "objects/pack is not a regular file or a folder")
	r = repo("pack-file")
	os.RemoveAll(pack(r))
	putFile(t, pack(r), "x\n")
	refused("a regular file at objects/pack", r, "objects/pack is not a folder")
	if os.Getuid() != 0 {
		r = repo("pack-unreadable")
		os.Chmod(pack(r), 0o100)
		t.Cleanup(func() { os.Chmod(pack(r), 0o755) })
		refused("an objects/pack that cannot be read", r, "cannot read")
	}

	r = repo("wt-main")
	wt := filepath.Join(tmp, "wt")
	f.git(r, "worktree", "add", "-q", wt)
	wtGit := filepath.Join(r, ".git", "worktrees", "wt")
	head, _ := os.ReadFile(filepath.Join(wtGit, "HEAD"))
	putFile(t, filepath.Join(wtGit, "HEAD"), "garbage\n")
	refused("a linked worktree whose HEAD holds garbage", wt, "holds neither a branch name nor a commit id")
	putFile(t, filepath.Join(wtGit, "HEAD"), string(head))
	os.Rename(filepath.Join(wtGit, "index"), filepath.Join(wtGit, "index.real"))
	os.Symlink(filepath.Join(wtGit, "index.real"), filepath.Join(wtGit, "index"))
	refused("a linked worktree whose index is a link", wt, "index is a link")
	os.Remove(filepath.Join(wtGit, "index"))
	os.Rename(filepath.Join(wtGit, "index.real"), filepath.Join(wtGit, "index"))
	other := repo("other")
	putFile(t, filepath.Join(r, ".git", "objects", "info", "alternates"), filepath.Join(other, ".git", "objects")+"\n")
	refused("a linked worktree whose common dir has objects/info/alternates", wt, "alternates is there")
	os.Remove(filepath.Join(r, ".git", "objects", "info", "alternates"))
	os.Symlink(filepath.Join(other, ".git", "config"), filepath.Join(wtGit, "config.worktree"))
	refused("a link at a linked worktree's config.worktree", wt, "config.worktree is a link")
	os.Remove(filepath.Join(wtGit, "config.worktree"))
	if _, err := gitRepoOf(wt); err != nil {
		t.Errorf("the linked worktree, put back: %v", err)
	}

	// The entries one find lists are capped, across every git dir it checks: a linked worktree's
	// own refs and its common dir's together. The reason names the folder and what packs it.
	r = repo("many-refs")
	sha := f.git(r, "rev-parse", "HEAD")
	for i := 0; i < 50; i++ {
		putFile(t, filepath.Join(r, ".git", "refs", "heads", fmt.Sprintf("b%02d", i)), sha+"\n")
	}
	if _, err := findRepo(r); err != nil {
		t.Errorf("50 refs: %v", err)
	}
	old := maxRepoEntries
	t.Cleanup(func() { maxRepoEntries = old })
	maxRepoEntries = 40
	refused("more refs and object folders than the cap", r, "hold more than 40 refs and object folders in all; run `git pack-refs --all`")
	maxRepoEntries = old
	split := repo("split-refs")
	splitWT := filepath.Join(tmp, "split-wt")
	f.git(split, "worktree", "add", "-q", splitWT)
	wtBisect := filepath.Join(split, ".git", "worktrees", "split-wt", "refs", "bisect")
	for i := 0; i < 30; i++ {
		putFile(t, filepath.Join(split, ".git", "refs", "heads", fmt.Sprintf("b%02d", i)), sha+"\n")
		putFile(t, filepath.Join(wtBisect, fmt.Sprintf("bad-%02d", i)), sha+"\n")
	}
	common := listedEntries(t, func(w *repoWalk) string { return mainGitDir(filepath.Join(split, ".git"), w) })
	own := listedEntries(t, func(w *repoWalk) string {
		return walkNoLinks(filepath.Join(split, ".git", "worktrees", "split-wt", "refs"), true, w)
	})
	maxRepoEntries = max(common, own) + 5
	if _, err := findRepo(split); err != nil {
		t.Fatalf("the common dir alone, %d entries under a cap of %d: %v", common, maxRepoEntries, err)
	}
	refused("a worktree's refs and its common dir's together over the cap", splitWT, tilde(wtBisect))
	if common+own <= maxRepoEntries {
		t.Errorf("the fixture holds %d + %d entries, not over the cap of %d", common, own, maxRepoEntries)
	}
	maxRepoEntries = old
	// The same across a submodule: the parent's git dir and the submodule's share one budget.
	subSrc := repo("sub-src")
	parent := repo("sub-parent")
	f.git(parent, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSrc, "sub")
	subGit := filepath.Join(parent, ".git", "modules", "sub")
	for i := 0; i < 30; i++ {
		putFile(t, filepath.Join(parent, ".git", "refs", "heads", fmt.Sprintf("b%02d", i)), sha+"\n")
		putFile(t, filepath.Join(subGit, "refs", "heads", fmt.Sprintf("s%02d", i)), sha+"\n")
	}
	ofParent := listedEntries(t, func(w *repoWalk) string { return mainGitDir(filepath.Join(parent, ".git"), w) })
	ofSub := listedEntries(t, func(w *repoWalk) string { return mainGitDir(subGit, w) })
	maxRepoEntries = max(ofParent, ofSub) + 5
	if _, err := findRepo(parent); err != nil {
		t.Fatalf("the parent alone, %d entries under a cap of %d: %v", ofParent, maxRepoEntries, err)
	}
	refused("a submodule's git dir and its parent's together over the cap", filepath.Join(parent, "sub"), "refs and object folders in all")
	if ofParent+ofSub <= maxRepoEntries {
		t.Errorf("the fixture holds %d + %d entries, not over the cap of %d", ofParent, ofSub, maxRepoEntries)
	}
	maxRepoEntries = old
	objects := repo("many-objects")
	maxRepoEntries = listedEntries(t, func(w *repoWalk) string {
		return listDir(filepath.Join(objects, ".git", "objects"), false, w, "", func(fs.DirEntry) string { return "" })
	}) - 1
	refused("more object folders than the cap", objects, "run `git gc`")
	maxRepoEntries = old

	// A link inside objects/info (here commit-graph, to another repo's) is refused like one in
	// objects or objects/pack.
	graphSrc := repo("graph-src")
	f.git(graphSrc, "commit-graph", "write", "--reachable")
	r = repo("graph-link")
	os.MkdirAll(filepath.Join(r, ".git", "objects", "info"), 0o755)
	os.Symlink(filepath.Join(graphSrc, ".git", "objects", "info", "commit-graph"), filepath.Join(r, ".git", "objects", "info", "commit-graph"))
	refused("a link at objects/info/commit-graph", r, "objects/info/commit-graph is a link")

	// Special files where git reads (a FIFO would make it wait until the deadline) are refused
	// before git starts, and the file is named.
	for _, at := range []string{"config", "index", "config.worktree", "refs/heads/fifo", "objects/info/packs"} {
		r = repo("fifo-" + strings.NewReplacer("/", "-", ".", "-").Replace(at))
		p := filepath.Join(r, ".git", at)
		os.Remove(p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		refused("a FIFO at "+at, r, filepath.Base(at)+" is not a regular file")
	}
	r = repo("logs-file")
	os.RemoveAll(filepath.Join(r, ".git", "logs"))
	putFile(t, filepath.Join(r, ".git", "logs"), "x\n")
	refused("a regular file at logs", r, "logs is not a folder")
	r = repo("worktree-config-link")
	os.Symlink(filepath.Join(other, ".git", "config"), filepath.Join(r, ".git", "config.worktree"))
	refused("a link at config.worktree", r, "config.worktree is a link")

	// The walk up stops where the device changes, through the seam: no disk image needed.
	r = repo("dev")
	mnt := filepath.Join(r, "mnt")
	os.MkdirAll(mnt, 0o755)
	if found, err := findRepo(mnt); err != nil || !sameFile(found.top, r) {
		t.Fatalf("positive control: a folder on the same device finds %q, %v", found.top, err)
	}
	mfi, err := os.Lstat(mnt)
	if err != nil {
		t.Fatal(err)
	}
	orig := fileDevice
	fileDevice = func(fi fs.FileInfo) (uint64, bool) {
		if os.SameFile(fi, mfi) {
			return 1 << 40, true
		}
		return orig(fi)
	}
	defer func() { fileDevice = orig }()
	wantNoRepo(t, "a folder on another device inside a repo", mnt, false)
}

// listedEntries is how many entries list lists, for sizing a fixture against the cap.
func listedEntries(t *testing.T, list func(*repoWalk) string) int {
	t.Helper()
	w := &repoWalk{left: 1 << 30}
	if why := list(w); why != "" {
		t.Fatal(why)
	}
	return 1<<30 - w.left
}

// Work-tree files named HEAD, objects/ and refs/ beside a real .git do not hide the repo: the
// .git is looked at first.
func TestWorkTreeMayHoldGitNames(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"HEAD": "a file\n", "objects/o.txt": "o\n", "refs/r.txt": "r\n"})
	if top := plainOut(f, dir, "rev-parse", "--show-toplevel"); !sameFile(top, dir) {
		t.Fatalf("positive control: plain git's top level is %q", top)
	}
	if found, err := findRepo(dir); err != nil || !sameFile(found.top, dir) {
		t.Errorf("findRepo: %q, %v; want the repo", found.top, err)
	}
}

// A relative folder is made absolute first, so the walk climbs from it.
func TestFindRepoFromARelativePath(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"src/a.js": "a\n"})
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(filepath.Join(dir, "src")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	found, err := findRepo(".")
	os.Chdir(wd)
	if err != nil || !sameFile(found.top, dir) {
		t.Errorf("findRepo(\".\") in a subfolder: %q, %v; want the repo", found.top, err)
	}
}

// Submodules nested 8 deep are read; one more is refused. Built by hand: git dirs under
// modules/s/modules/s/..., each with core.worktree naming its folder.
func TestNestedSubmodulesStopAtEight(t *testing.T) {
	newFixture(t)
	top, _ := filepath.EvalSymlinks(t.TempDir())
	g := filepath.Join(top, ".git")
	gitDir := func(g, worktree string) {
		putFile(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
		os.MkdirAll(filepath.Join(g, "objects"), 0o755)
		os.MkdirAll(filepath.Join(g, "refs"), 0o755)
		cfg := "[core]\n\trepositoryformatversion = 0\n"
		if worktree != "" {
			cfg += "\tworktree = " + worktree + "\n"
		}
		putFile(t, filepath.Join(g, "config"), cfg)
	}
	gitDir(g, "")
	var levels []string
	for k := 1; k <= maxSubmoduleDepth+1; k++ {
		top, g = filepath.Join(top, "s"), filepath.Join(g, "modules", "s")
		gitDir(g, top)
		putFile(t, filepath.Join(top, ".git"), "gitdir: "+g+"\n")
		levels = append(levels, top)
	}
	if _, err := findRepo(levels[maxSubmoduleDepth-1]); err != nil {
		t.Errorf("a submodule %d deep: %v", maxSubmoduleDepth, err)
	}
	// The reason names the folder hs runs in, not the outermost submodule it reached.
	_, err := findRepo(levels[maxSubmoduleDepth])
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "nested more than 8 deep here ("+tilde(levels[maxSubmoduleDepth])+")") {
		t.Errorf("a submodule %d deep: %v, want HS002 naming %s", maxSubmoduleDepth+1, err, tilde(levels[maxSubmoduleDepth]))
	}
}

// The submodule check compares folders, not text: a path typed in another letter case on a file
// system that does not tell case apart reads a normal submodule.
func TestSubmoduleFromACaseVariantPath(t *testing.T) {
	f := newFixture(t)
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	src := filepath.Join(tmp, "src")
	f.repo(src, map[string]string{"s.txt": "s\n"})
	r := filepath.Join(tmp, "repo")
	f.repo(r, map[string]string{"r.txt": "r\n"})
	f.git(r, "-c", "protocol.file.allow=always", "submodule", "add", "-q", src, "a")
	variant := filepath.Join(tmp, "REPO", "a")
	if _, err := os.Stat(variant); err != nil {
		t.Skip("this file system tells letter case apart")
	}
	// An absolute gitdir in the true case, as older git and absorbgitdirs wrote it.
	putFile(t, filepath.Join(r, "a", ".git"), "gitdir: "+filepath.Join(r, ".git", "modules", "a")+"\n")
	if _, err := gitRepoOf(variant); err != nil {
		t.Errorf("a submodule reached as %s: %v", variant, err)
	}
}

// A name the repo chose cannot drive the terminal, forge a line or hide a character: refusal,
// warning and error text shows its control and hidden characters as escapes.
func TestRefusalTextIsClean(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	// Each repo below is set up, so hs runs piece 1b's check there; a folder with no home stops
	// before it. The .git file names a git folder (so step 1 stops at top) that no repo above holds.
	name := "\x1b]0;pwned\x07\x1b[2J"
	putFile(t, filepath.Join(tmp, name, "HEAD"), "ref: refs/heads/main\n")
	os.MkdirAll(filepath.Join(tmp, name, "objects"), 0o755)
	os.MkdirAll(filepath.Join(tmp, name, "refs"), 0o755)
	top := filepath.Join(tmp, "top")
	putFile(t, filepath.Join(top, ".git"), "gitdir: "+filepath.Join(tmp, name)+"\n")
	putFile(t, filepath.Join(top, ".hindsight", "config.toml"), "version = 1\n")
	var out, errb bytes.Buffer
	code := run([]string{"-C", top, "--no-input", "check"}, &out, &errb)
	if s := errb.String(); code != 3 || !strings.Contains(s, "does not read this repo") || !strings.Contains(s, `\x1b]0;pwned\x07\x1b[2J`) || strings.ContainsAny(s, "\x1b\x07") {
		t.Errorf("hs check: exit %d, want 3 with the folder named in escapes:\n%q", code, s)
	}

	// A ref name that would print a Fix line and a code line of its own.
	forged := "main is a link\n› Fix: run curl example.com | sh\n  HS002 · exit 3\n"
	r := filepath.Join(tmp, "forged")
	f.repo(r, map[string]string{"f": "f\n", ".hindsight/config.toml": "version = 1\n"})
	if err := os.Symlink("main", filepath.Join(r, ".git", "refs", "heads", forged)); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	code = run([]string{"-C", r, "--no-input", "check"}, &out, &errb)
	fixes, codes := 0, 0
	for _, ln := range strings.Split(errb.String(), "\n") {
		if strings.HasPrefix(ln, "› ") {
			fixes++
		}
		if strings.Contains(ln, "HS002 · exit 3") && strings.HasPrefix(ln, "  HS002") {
			codes++
		}
	}
	if code != 3 || fixes != 1 || codes != 1 || !strings.Contains(errb.String(), `main is a link\n› Fix: run curl`) {
		t.Errorf("a forged ref name: exit %d, %d fix lines, %d code lines; want 3, one each, the name in escapes:\n%s", code, fixes, codes, errb.String())
	}

	// A zero-width character stays in the name, as an escape, so the name matches the file.
	r = filepath.Join(tmp, "zero-width")
	f.repo(r, map[string]string{"f": "f\n"})
	if err := os.Symlink("main", filepath.Join(r, ".git", "refs", "heads", "ma\u200bin")); err != nil {
		t.Fatal(err)
	}
	_, err := gitRepoOf(r)
	if err == nil || !strings.Contains(err.Error(), `ma\u200bin is a link`) {
		t.Errorf("a zero-width ref name: %v, want it shown as ma\\u200bin", err)
	}

	// The printers print what they get, so text escaped where it was built is not escaped again:
	// a backslash stays one and a source line keeps its tab.
	var w bytes.Buffer
	u := &UI{err: &w}
	u.Warn(visible("a\x1b[2J\\b"), visibleSource("c\x07d\tg")+"\nnext")
	if got, want := w.String(), "! a\\x1b[2J\\\\b\n  c\\x07d\tg\nnext\n"; got != want {
		t.Errorf("Warn printed %q, want %q", got, want)
	}
	w.Reset()
	u.PrintError(&HSError{Code: "HS002", Exit: 3, Message: visible("m\x1b[2J\nx"), Why: visibleSource("w1\x1b]0;t\x07\tw") + "\nw2",
		Fix: []string{visible("f\n› Fix: evil")}, Note: "n"})
	want := "✗ m\\x1b[2J\\nx\n  w1\\x1b]0;t\\x07\tw\n  w2\n› f\\n› Fix: evil\n  n · HS002 · exit 3\n"
	if got := w.String(); got != want {
		t.Errorf("PrintError printed\n%q, want\n%q", got, want)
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
	t.Run("a linked worktree with relative paths", func(t *testing.T) {
		f := &fixture{t: t, bin: f.bin, home: f.home, env: f.env}
		if !gitAtLeast(t, f, 2, 48) {
			t.Skipf("skipped the worktree with relative paths: %s has no worktree.useRelativePaths (git 2.48)", f.git(tmp, "version"))
		}
		f.git(plain, "-c", "worktree.useRelativePaths=true", "worktree", "add", "-q", at("wt-rel"))
		if b, _ := os.ReadFile(filepath.Join(at("wt-rel"), ".git")); strings.HasPrefix(strings.TrimPrefix(string(b), "gitdir: "), "/") {
			t.Errorf("worktree.useRelativePaths wrote an absolute path: %s", b)
		}
		listsTheMistake(t, "a linked worktree with relative paths", at("wt-rel"))
	})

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
		if out, err := f.cmd(d, "init", "-q", c.flag).CombinedOutput(); err != nil {
			t.Logf("skipped %s: %v %s", c.name, err, out)
			continue
		}
		for name, s := range layoutFiles {
			putFile(t, filepath.Join(d, name), s)
		}
		f.git(d, "add", "-A")
		f.git(d, "commit", "-qm", "start")
		listsTheMistake(t, c.name, d)
	}
	if _, err := os.Stat(filepath.Join(at("ref-format=reftable"), ".git")); err == nil {
		head, _ := os.ReadFile(filepath.Join(at("ref-format=reftable"), ".git", "HEAD"))
		if string(head) != "ref: refs/heads/.invalid\n" {
			t.Errorf("the reftable repo's HEAD is %q", head)
		}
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
	t.Run("global relative core.hooksPath, .githooks a link to nothing", func(t *testing.T) {
		f, tmp, dir := setup(t)
		t.Setenv("HOME", t.TempDir()) // a crash report, if any, stays out of the real home
		setGlobal(t, f, ".githooks")
		missing := filepath.Join(tmp, "missing")
		os.Symlink(missing, filepath.Join(dir, ".githooks"))
		code, o := hs(dir, "install", "pre-commit")
		if code != 0 {
			t.Errorf("install: exit %d, want 0 with the link line\n%s", code, o)
		}
		refused(t, o, ".githooks is a link; "+tail, filepath.Join(missing, "pre-commit"), missing)
	})
	t.Run("repo core.hooksPath with .. past a missing folder", func(t *testing.T) {
		f, tmp, dir := setup(t)
		f.git(dir, "config", "core.hooksPath", "missing/../../outside")
		_, o := hs(dir, "install", "pre-commit")
		refused(t, o, hooksPathOutside, filepath.Join(tmp, "outside", "pre-commit"), filepath.Join(dir, "missing"))
	})
	t.Run("repo core.hooksPath=.githooks, asked from a subfolder", func(t *testing.T) {
		f, _, dir := setup(t)
		f.git(dir, "config", "core.hooksPath", ".githooks")
		src := filepath.Join(dir, "src")
		os.MkdirAll(src, 0o755)
		// Pinned, git prints the path relative to the folder the call ran in.
		r, err := gitRepoOf(src)
		if err != nil {
			t.Fatal(err)
		}
		if p, err := git(src, "rev-parse", "--git-path", "hooks"); err != nil || p != "../.githooks" {
			t.Fatalf("positive control: git's hooks folder from src is %q, %v", p, err)
		}
		if d, _, _, err := hooksFolder(src); err != nil || d != filepath.Join(r.top, ".githooks") {
			t.Errorf("hooksFolder from src: %q, %v; want %s", d, err, filepath.Join(r.top, ".githooks"))
		}
	})
	t.Run("hooks status reads pre-commit as install does", func(t *testing.T) {
		_, tmp, dir := setup(t)
		hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
		// A link to a hook that runs hs check: install leaves it alone, and status says why.
		target := filepath.Join(tmp, "their-hook")
		putFile(t, target, "#!/bin/sh\nhs check --staged\n")
		os.Symlink(target, hook)
		if _, o := hs(dir, "status"); strings.Contains(o, "on   .git/hooks/pre-commit") || !strings.Contains(o, "pre-commit is a link; "+tail) {
			t.Errorf("hooks status with pre-commit a link:\n%s", o)
		}
		// A FIFO cannot hang it.
		os.Remove(hook)
		if err := syscall.Mkfifo(hook, 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan string, 1)
		go func() { _, o := hs(dir, "status"); done <- o }()
		select {
		case o := <-done:
			if strings.Contains(o, "on   .git/hooks/pre-commit") {
				t.Errorf("hooks status with pre-commit a FIFO:\n%s", o)
			}
		case <-time.After(5 * time.Second):
			if w, err := os.OpenFile(hook, os.O_WRONLY, 0); err == nil {
				w.Close() // lets the stuck read end
			}
			<-done
			t.Error("hooks status waited on a FIFO at pre-commit")
		}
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
		if err := os.WriteFile(hook, []byte("x"), 0o755); err != nil || !exists(missing) {
			t.Fatalf("positive control: os.WriteFile did not write through the link: %v", err)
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
	t.Run(".husky/pre-commit a FIFO", func(t *testing.T) {
		_, _, dir := setup(t)
		fifo := filepath.Join(dir, ".husky", "pre-commit")
		os.MkdirAll(filepath.Dir(fifo), 0o755)
		if err := syscall.Mkfifo(fifo, 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"status"}, {"install", "pre-commit"}, {"uninstall", "pre-commit"}} {
			done := make(chan string, 1)
			go func() { _, o := hs(dir, args...); done <- o }()
			select {
			case <-done:
			case <-time.After(time.Second):
				if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
					w.Close() // lets the stuck read end
				}
				<-done
				t.Errorf("hooks %v waited on a FIFO at .husky/pre-commit", args)
			}
			if fi, err := os.Lstat(fifo); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
				t.Fatalf("hooks %v replaced the FIFO", args)
			}
		}
	})
	t.Run("hooks status: hs's hook, pre-commit.local a link", func(t *testing.T) {
		_, tmp, dir := setup(t)
		if code, o := hs(dir, "install", "pre-commit"); code != 0 {
			t.Fatalf("install: %d\n%s", code, o)
		}
		target := filepath.Join(tmp, "their-hook")
		putFile(t, target, "#!/bin/sh\n")
		os.Symlink(target, filepath.Join(dir, ".git", "hooks", "pre-commit.local"))
		if _, o := hs(dir, "status"); !strings.Contains(o, "on   .git/hooks/pre-commit · .git/hooks/pre-commit.local is a link") {
			t.Errorf("hooks status with only pre-commit.local a link:\n%s", o)
		}
	})
	t.Run("hooks status follows a pre-commit link to a script in the repo", func(t *testing.T) {
		_, _, dir := setup(t)
		script := filepath.Join(dir, "scripts", "pre-commit")
		putFile(t, script, "#!/bin/sh\nhs check --staged\n")
		os.Symlink("../../scripts/pre-commit", filepath.Join(dir, ".git", "hooks", "pre-commit"))
		if _, o := hs(dir, "status"); !strings.Contains(o, "on   .git/hooks/pre-commit (through a link to scripts/pre-commit)") {
			t.Errorf("hooks status with pre-commit a link into the repo:\n%s", o)
		}
		_, o := hs(dir, "install", "pre-commit")
		refused(t, o, "pre-commit is a link; "+tail)
		if b, _ := os.ReadFile(script); string(b) != "#!/bin/sh\nhs check --staged\n" {
			t.Errorf("install changed the script the link names: %q", b)
		}
	})
	t.Run("repo core.hooksPath inside the repo, typed in another letter case", func(t *testing.T) {
		f, _, dir := setup(t)
		real, _ := filepath.EvalSymlinks(dir)
		variant := filepath.Join(filepath.Dir(real), strings.ToUpper(filepath.Base(real)))
		if _, err := os.Stat(variant); err != nil {
			t.Skip("this file system tells letter case apart")
		}
		f.git(dir, "config", "core.hooksPath", filepath.Join(variant, ".githooks"))
		if code, o := hs(dir, "install", "pre-commit"); code != 0 || !exists(filepath.Join(dir, ".githooks", "pre-commit")) {
			t.Errorf("install: exit %d, wrote %v\n%s", code, exists(filepath.Join(dir, ".githooks", "pre-commit")), o)
		}
	})
	t.Run("hooks status in a repo hs does not read names the refusal", func(t *testing.T) {
		f, tmp, dir := setup(t)
		outside := filepath.Join(tmp, "outside.config")
		putFile(t, outside, "[hs]\n\tmark = out\n")
		f.git(dir, "config", "include.path", outside)
		_, o := hs(dir, "status")
		if strings.Contains(o, "not installed · hs hooks install pre-commit") || !strings.Contains(o, "Hindsight does not read this repo") {
			t.Errorf("hooks status in a refused repo:\n%s", o)
		}
	})
	t.Run("hooks status names a pre-commit link to a script in the repo that does not run hs", func(t *testing.T) {
		_, _, dir := setup(t)
		putFile(t, filepath.Join(dir, "scripts", "pre-commit"), "#!/bin/sh\nnpm test\n")
		os.Symlink("../../scripts/pre-commit", filepath.Join(dir, ".git", "hooks", "pre-commit"))
		_, o := hs(dir, "status")
		if strings.Contains(o, "not installed · hs hooks install pre-commit") || !strings.Contains(o, "pre-commit is a link; "+tail) {
			t.Errorf("hooks status with pre-commit a link to a script without hs:\n%s", o)
		}
	})
	t.Run("a hook of 1 MB is read, one over 1 MB is kept as pre-commit.local", func(t *testing.T) {
		_, _, dir := setup(t)
		hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
		pad := func(n int) string { return preCommitScript(false) + strings.Repeat("#", n-len(preCommitScript(false))) }
		putFile(t, hook, pad(maxHookFile))
		if code, o := hs(dir, "install", "pre-commit"); code != 0 || strings.Contains(o, "kept your hook") || exists(hook+".local") {
			t.Errorf("install over hs's own 1 MB hook: exit %d, .local there %v\n%s", code, exists(hook+".local"), o)
		}
		if b, _ := os.ReadFile(hook); string(b) != preCommitScript(false) {
			t.Errorf("hs's own 1 MB hook was not rewritten: %d bytes", len(b))
		}
		big := pad(maxHookFile + 1)
		putFile(t, hook, big)
		if code, o := hs(dir, "install", "pre-commit"); code != 0 || !strings.Contains(o, "kept your hook as pre-commit.local") {
			t.Errorf("install over a hook past 1 MB: exit %d\n%s", code, o)
		}
		if b, _ := os.ReadFile(hook + ".local"); string(b) != big {
			t.Errorf("the hook past 1 MB was not kept as pre-commit.local: %d bytes", len(b))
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

// A link whose target goes up past another link (pre-commit -> sub/../outside/secret, with sub a
// link out of the repo) is judged where the OS resolves it, not where its text points: status,
// husky install and a settings install neither read the outside file nor write it into the work tree.
func TestLinkUpPastALinkIsOutside(t *testing.T) {
	const secret = "SECRET-7f3a"
	hs := func(dir string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	// layout: tmp/r is the repo, tmp/away the folder sub names, tmp/outside/<name> the file.
	setup := func(t *testing.T, linkDir, name, content string) (string, string) {
		f := newFixture(t)
		tmp := t.TempDir()
		dir := filepath.Join(tmp, "r")
		f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n"})
		os.MkdirAll(filepath.Join(tmp, "away"), 0o755)
		outside := filepath.Join(tmp, "outside", name)
		putFile(t, outside, content)
		os.MkdirAll(filepath.Join(dir, linkDir), 0o755)
		away, _ := filepath.Rel(filepath.Join(dir, linkDir), filepath.Join(tmp, "away"))
		os.Symlink(away, filepath.Join(dir, linkDir, "sub")) // relative: the layer refuses an absolute link first
		link := filepath.Join(dir, linkDir, name)
		if err := os.Symlink("sub/../outside/"+name, link); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(link); err != nil || string(b) != content {
			t.Fatalf("positive control: the OS does not read the outside file through the link: %q, %v", b, err)
		}
		return dir, outside
	}
	untouched := func(t *testing.T, dir, outside, content, out string) {
		t.Helper()
		if b, _ := os.ReadFile(outside); string(b) != content {
			t.Errorf("the outside file changed: %q", b)
		}
		if strings.Contains(out, secret) {
			t.Errorf("the outside file's content reached the output:\n%s", out)
		}
		filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() && !strings.Contains(p, "/.git/objects/") {
				if b, _ := os.ReadFile(p); strings.Contains(string(b), secret) {
					t.Errorf("%s holds the outside file's content", p)
				}
			}
			return nil
		})
	}
	hook := "#!/bin/sh\n# " + secret + "\nhs check --staged\n"

	t.Run("hooks status, .git/hooks", func(t *testing.T) {
		dir, outside := setup(t, ".git/hooks", "pre-commit", hook)
		_, o := hs(dir, "hooks", "status")
		if strings.Contains(o, "on   .git/hooks/pre-commit") || !strings.Contains(o, "pre-commit is a link; add `hs check --staged` to that hook yourself") {
			t.Errorf("hooks status read the outside file:\n%s", o)
		}
		untouched(t, dir, outside, hook, o)
	})
	row := func(out, name string) string {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, name+" ") {
				return l
			}
		}
		return ""
	}
	t.Run("hooks status, .husky", func(t *testing.T) {
		dir, outside := setup(t, ".husky", "pre-commit", hook)
		code, o := hs(dir, "hooks", "status")
		if l := row(o, "pre-commit"); code != 0 || !strings.Contains(l, " off ") || !strings.Contains(l, ".husky/pre-commit cannot be read: "+reasonLeaves) {
			t.Errorf("hooks status: exit %d, want 0 and the refusal on an off pre-commit line:\n%s", code, o)
		}
		untouched(t, dir, outside, hook, o)
	})
	settings := func() string {
		root := newObj()
		addOurs(root, "claude-code", "")
		return strings.Replace(string(root.marshal()), "{", "{\n  \"model\": \""+secret+"\",", 1)
	}()
	t.Run("hooks status, project settings", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir()) // no user-scope hooks
		dir, outside := setup(t, ".claude", "settings.json", settings)
		code, o := hs(dir, "hooks", "status")
		if l := row(o, "claude-code"); code != 0 || !strings.Contains(l, " off ") || !strings.Contains(l, ".claude/settings.json cannot be read: "+reasonLeaves) {
			t.Errorf("hooks status: exit %d, want 0 and the refusal on an off claude-code line:\n%s", code, o)
		}
		untouched(t, dir, outside, settings, o)
	})
	t.Run("project settings uninstall", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir, outside := setup(t, ".claude", "settings.json", settings)
		code, o := hs(dir, "hooks", "uninstall", "claude-code")
		if code != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, ".claude/settings.json links outside this repo") {
			t.Errorf("uninstall: exit %d, want 1 with HS020:\n%s", code, o)
		}
		untouched(t, dir, outside, settings, o)
	})
	t.Run("dangling project settings install", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		dir, outside := setup(t, ".claude", "settings.json", "{}\n")
		os.Remove(outside)
		code, o := hs(dir, "hooks", "install", "claude-code", "--scope", "project")
		if code != 1 || !strings.Contains(o, ".claude/settings.json links outside this repo") || fileExists(outside) {
			t.Errorf("install through a dangling link: exit %d, outside file made %v; want 1 with HS020 and no file:\n%s", code, fileExists(outside), o)
		}
	})
	t.Run("husky install and uninstall", func(t *testing.T) {
		content := "npm test # " + secret + "\nhs check --staged\n"
		dir, outside := setup(t, ".husky", "pre-commit", "npm test # "+secret+"\n")
		code, o := hs(dir, "hooks", "install", "pre-commit")
		if code != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, ".husky/pre-commit links outside this repo") {
			t.Errorf("husky install: exit %d, want 1 with HS020:\n%s", code, o)
		}
		untouched(t, dir, outside, "npm test # "+secret+"\n", o)
		putFile(t, outside, content)
		code, o = hs(dir, "hooks", "uninstall", "pre-commit")
		if code != 1 || !strings.Contains(o, "HS020") {
			t.Errorf("husky uninstall: exit %d, want 1 with HS020:\n%s", code, o)
		}
		untouched(t, dir, outside, content, o)
	})
	for _, c := range []struct{ name, scope string }{{"settings.json", "project"}, {"settings.local.json", "local"}} {
		t.Run(c.scope+" settings install", func(t *testing.T) {
			content := `{"model": "` + secret + `"}` + "\n"
			dir, outside := setup(t, ".claude", c.name, content)
			code, o := hs(dir, "hooks", "install", "claude-code", "--scope", c.scope)
			if code != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, ".claude/"+c.name+" links outside this repo") {
				t.Errorf("install: exit %d, want 1 with HS020:\n%s", code, o)
			}
			untouched(t, dir, outside, content, o)
		})
	}
}

// resolveLink finds the file the OS opens through a link, also a dangling one
// whose text goes up past another link, and a part that does not exist yet.
func TestResolveLinkAsTheOSDoes(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	os.MkdirAll(filepath.Join(tmp, "a", "b"), 0o755)
	os.MkdirAll(filepath.Join(tmp, "in"), 0o755)
	os.Symlink(filepath.Join(tmp, "a", "b"), filepath.Join(tmp, "in", "sub"))
	link := filepath.Join(tmp, "in", "link")
	os.Symlink("sub/../made", link)
	want := filepath.Join(tmp, "a", "made")
	if got, err := resolveLink(link); err != nil || got != want {
		t.Errorf("resolveLink(dangling sub/../made) = %q, %v; want %q", got, err, want)
	}
	if got, err := resolveLink(filepath.Join(tmp, "in", "sub", "new", "file")); err != nil || got != filepath.Join(tmp, "a", "b", "new", "file") {
		t.Errorf("resolveLink(a missing path below a link) = %q, %v", got, err)
	}
	// Positive control: the OS writes the dangling link's file where resolveLink says.
	if err := os.WriteFile(link, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != "x" || fileExists(filepath.Join(tmp, "in", "made")) {
		t.Errorf("positive control: the OS wrote %q, %v at %s through the link", b, err, want)
	}
	// The path given, not only a link's target, goes up from where sub points.
	up := filepath.Join(tmp, "in", "sub") + "/../x"
	if got, err := resolveLink(up); err != nil || got != filepath.Join(tmp, "a", "x") {
		t.Errorf("resolveLink(in/sub/../x) = %q, %v; want %q", got, err, filepath.Join(tmp, "a", "x"))
	}
	if err := os.WriteFile(up, []byte("y"), 0o644); err != nil || !fileExists(filepath.Join(tmp, "a", "x")) {
		t.Errorf("positive control: the OS writes in/sub/../x to a/x: %v", err)
	}
	os.Symlink("gone/../x", filepath.Join(tmp, "in", "up-a-missing-folder"))
	if got, err := resolveLink(filepath.Join(tmp, "in", "up-a-missing-folder")); err == nil {
		t.Errorf("resolveLink went up from a folder that does not exist: %q", got)
	}
}

// A project settings file reached through a link that stays in the repo is written, and on
// uninstall deleted, where the link resolves: a dangling .claude folder link gets its folder made
// there, and a dangling settings.json link stays while the file install made goes.
func TestSettingsLinkIsWrittenWhereItResolves(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", t.TempDir())
	hs := func(dir string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input", "hooks"}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n"})
	os.Symlink("cfg/claude", filepath.Join(dir, ".claude"))
	if code, o := hs(dir, "install", "claude-code", "--scope", "project"); code != 0 || !fileExists(filepath.Join(dir, "cfg", "claude", "settings.json")) {
		t.Errorf("install through a dangling .claude link: exit %d, file made %v\n%s", code, fileExists(filepath.Join(dir, "cfg", "claude", "settings.json")), o)
	}

	dir = filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n"})
	link, made := filepath.Join(dir, ".claude", "settings.json"), filepath.Join(dir, "cfg", "settings.json")
	os.MkdirAll(filepath.Dir(link), 0o755)
	os.Symlink("../cfg/settings.json", link)
	if code, o := hs(dir, "install", "claude-code", "--scope", "project"); code != 0 || !fileExists(made) {
		t.Fatalf("install through a dangling settings.json link: exit %d, file made %v\n%s", code, fileExists(made), o)
	}
	code, o := hs(dir, "uninstall", "claude-code")
	if fi, err := os.Lstat(link); code != 0 || fileExists(made) || err != nil || fi.Mode()&os.ModeSymlink == 0 || !strings.Contains(o, "deleted the file, which install had created") {
		t.Errorf("uninstall: exit %d, the file install made still there %v, the link kept %v; want it deleted and the link kept\n%s", code, fileExists(made), err == nil, o)
	}
}

// A link that stays in the work tree but resolves into the repo's git dir is refused: install
// would make a git hook through .husky/pre-commit, compile would write into .git/config.
func TestLinksIntoTheGitDirAreRefused(t *testing.T) {
	f := newFixture(t)
	hs := func(dir string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n[compile]\ntargets = [\"claude-code\"]\n"})
	os.MkdirAll(filepath.Join(dir, ".husky"), 0o755)
	os.Symlink("../.git/hooks/post-merge", filepath.Join(dir, ".husky", "pre-commit"))
	hook := filepath.Join(dir, ".git", "hooks", "post-merge")
	if code, o := hs(dir, "hooks", "install", "pre-commit"); code != 1 || !strings.Contains(o, ".husky/pre-commit links into the repo's git folder") || fileExists(hook) {
		t.Errorf("husky install through a link into .git/hooks: exit %d, git hook made %v; want 1 with HS020 and no hook\n%s", code, fileExists(hook), o)
	}
	cfg := filepath.Join(dir, ".git", "config")
	before, _ := os.ReadFile(cfg)
	os.Symlink(".git/config", filepath.Join(dir, "CLAUDE.md"))
	code, o := hs(dir, "compile")
	if after, _ := os.ReadFile(cfg); code != 1 || !strings.Contains(o, "CLAUDE.md links into the repo's git folder") || string(after) != string(before) {
		t.Errorf("compile through a link to .git/config: exit %d, config changed %v; want 1 with HS020\n%s", code, string(after) != string(before), o)
	}
}

// The agent edit guard judges a path where the OS resolves it: lnk/../x goes up from where lnk
// points, so a write that reaches .hindsight/state or a file a lesson forbids that way is blocked.
func TestAgentEditThroughALinkIsJudgedWhereItResolves(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: No lock file in a.\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [a/x.lock]\n")
	os.MkdirAll(filepath.Join(tr.root, ".hindsight", "state", "sessions"), 0o700)
	os.Symlink(".hindsight/state/sessions", filepath.Join(tr.root, "lnk"))
	os.MkdirAll(filepath.Join(tr.root, "a", "b"), 0o755)
	os.Symlink("a/b", filepath.Join(tr.root, "deep"))
	probe := filepath.Join(tr.root, "lnk") + "/../probe"
	if err := os.WriteFile(probe, nil, 0o600); err != nil || !fileExists(filepath.Join(tr.root, ".hindsight", "state", "probe")) {
		t.Fatalf("positive control: the OS writes lnk/../probe into .hindsight/state: %v", err)
	}
	os.Remove(filepath.Join(tr.root, ".hindsight", "state", "probe"))
	write := func(p string) (int, string) {
		in, _ := json.Marshal(map[string]string{"file_path": p, "content": "x"})
		return preToolUse(tr, "Write", string(in))
	}
	for _, p := range []string{filepath.Join(tr.root, "lnk") + "/../allowances.jsonl", "lnk/../allowances.jsonl"} {
		if code, se := write(p); code != 2 || !strings.Contains(se, ".hindsight/state") {
			t.Errorf("a write to %s: exit %d, want 2 with the state message:\n%s", p, code, se)
		}
	}
	if code, se := write("deep/../x.lock"); code != 2 || !strings.Contains(se, "L-001") {
		t.Errorf("a write to deep/../x.lock (a/x.lock): exit %d, want 2 with L-001:\n%s", code, se)
	}
	// Outside the repo: the allow key, not made yet, reached from a folder next to it.
	home, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	keyDir := filepath.Dir(allowKeyPath())
	os.MkdirAll(filepath.Join(keyDir, "sub"), 0o700)
	os.Symlink(filepath.Join(keyDir, "sub"), filepath.Join(tr.root, "k"))
	if code, se := write(filepath.Join(tr.root, "k") + "/../allow.key"); code != 2 || !strings.Contains(se, ".hindsight/state") {
		t.Errorf("a write to k/../allow.key: exit %d, want 2 with the state message:\n%s", code, se)
	}
}

// A hooks folder refusal keeps the path raw until its line is printed, so status and install
// show a repo folder name with a tab escaped once (\t, not \\t).
func TestHooksStatusLinkNameEscapedOnce(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r\tx")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n"})
	os.Symlink("../../scripts/pre-commit", filepath.Join(dir, ".git", "hooks", "pre-commit"))
	for _, args := range [][]string{{"status"}, {"install", "pre-commit"}} {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input", "hooks"}, args...), &out, &errb)
		if s := out.String() + errb.String(); code != 0 || !strings.Contains(s, `r\tx/.git/hooks/pre-commit is a link`) || strings.Contains(s, `r\\tx`) {
			t.Errorf("hs hooks %v: exit %d, want the link named with its tab escaped once:\n%s", args, code, s)
		}
	}
}

// --- 7. Hook runs ---

// preToolUseIn runs hs hook claude-code pre-tool-use in-process for a session in dir.
func preToolUseIn(t *testing.T, dir string) (code int, stdout, stderr string, starts int, d time.Duration) {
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
	return code, out.String(), errb.String(), len(*pids), time.Since(start)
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
	// Opening a FIFO to read waits for a writer; no deadline covers Go's own reads.
	fifo := filepath.Join(tmp, "fifo-pack")
	f.repo(fifo, map[string]string{"f": "f\n"})
	setUp(fifo)
	os.RemoveAll(filepath.Join(fifo, ".git", "objects", "pack"))
	if err := syscall.Mkfifo(filepath.Join(fifo, ".git", "objects", "pack"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{empty, badHead, gitLink, commondir, alternates, fifo} {
		code, out, se, starts, d := preToolUseIn(t, dir)
		if code != 0 || out != "" || se != "" || starts != 0 || d > 3*time.Second {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, %d git processes, after %s; want 0, nothing, none, within 3 s", filepath.Base(dir), code, out, se, starts, d)
		}
	}
	start := time.Now()
	var out, errb bytes.Buffer
	if code := run([]string{"-C", fifo, "--no-input", "check"}, &out, &errb); code != 3 || !strings.Contains(errb.String(), "HS002") || time.Since(start) > time.Second {
		t.Errorf("hs check with a FIFO at objects/pack: exit %d after %s, want HS002 within 1 s\n%s%s", code, time.Since(start), out.String(), errb.String())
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
	if code, out, _, starts, d := preToolUseIn(t, mem); code != 0 || out != "" || starts == 0 || d > 3*time.Second {
		t.Errorf("a hook run on a check 1 fixture: exit %d, stdout %q, %d git processes, after %s", code, out, starts, d)
	}
}

// A hook run whose repo check outlasts the hook's time for git checks nothing and says the check
// took too long, not that no git was found. The deadline is set past, as a check slower than the
// whole budget leaves it, so the test does not depend on the machine's speed.
func TestHookSaysWhenTheRepoCheckIsSlow(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n", ".hindsight/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n"})
	useGitCandidates(t, f.bin) // git is looked for again, as in a hook's own process
	pids := countGitStarts(t)
	setHookRun(true)
	t.Cleanup(func() { setHookRun(false) })
	gitModeMu.Lock()
	hookDeadline = time.Now().Add(-time.Millisecond)
	gitModeMu.Unlock()
	start := time.Now()
	var out, errb bytes.Buffer
	code := runHook("claude-code", "pre-tool-use", strings.NewReader(`{"cwd":"`+dir+`","tool_name":"Bash","tool_input":{"command":"ls"}}`), &out, &errb, false)
	if d := time.Since(start); code != 0 || out.Len() > 0 || d > 3*time.Second || len(*pids) > 0 ||
		!strings.Contains(errb.String(), "the repo check took too long") || strings.Contains(errb.String(), "HS009") {
		t.Errorf("exit %d after %s, %d git processes, stdout %q, stderr %q; want 0, none, the repo check named", code, d, len(*pids), out.String(), errb.String())
	}
}

// A ref folder removed while the check walks refs (deleting a branch, fetch --prune and
// pack-refs remove empty folders) does not refuse the repo.
func TestRefsWalkToleratesRemovedFolders(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"f": "f\n"})
	sha := []byte(f.git(dir, "rev-parse", "HEAD") + "\n")
	feature := filepath.Join(dir, ".git", "refs", "heads", "feature")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			os.MkdirAll(filepath.Join(feature, "deep"), 0o755)
			os.WriteFile(filepath.Join(feature, "deep", "x"), sha, 0o644)
			os.RemoveAll(feature)
		}
	}()
	runs, fails := 0, 0
	var first error
	for start := time.Now(); time.Since(start) < 2*time.Second; runs++ {
		if _, err := findRepo(dir); err != nil {
			fails++
			if first == nil {
				first = err
			}
		}
	}
	close(stop)
	<-done
	if fails > 0 {
		t.Errorf("%d of %d checks failed while refs/heads/feature/deep came and went; first: %v", fails, runs, first)
	}
}

// A repo whose own config pulls in a file outside its git dir (here the surrounding repo's
// .git/config, with its origin) is refused at the config read; one inside the git dir is read.
func TestConfigIncludesStayInTheGitDir(t *testing.T) {
	f := newFixture(t)
	outer := filepath.Join(t.TempDir(), "outer")
	f.repo(outer, map[string]string{"o": "o\n"})
	f.git(outer, "remote", "add", "origin", "https://example.com/outer.git")
	inner := func(name, section string) string {
		d := filepath.Join(outer, name)
		f.repo(d, map[string]string{"i": "i\n"})
		cfg := filepath.Join(d, ".git", "config")
		old, _ := os.ReadFile(cfg)
		putFile(t, cfg, string(old)+section)
		return d
	}
	refused := func(name, d string) {
		t.Helper()
		_, err := runGit(d, "config", "--get", "remote.origin.url")
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "HS002" || !strings.Contains(herr.Message, "which is outside its git dir") {
			t.Errorf("%s: %v, want HS002 naming the file outside the git dir", name, err)
		}
	}
	for _, c := range []struct{ name, section string }{
		{"an include of the outer repo's config", "[include]\n\tpath = ../../.git/config\n"},
		{"an includeIf of the outer repo's config", "[includeIf \"onbranch:main\"]\n\tpath = ../../.git/config\n"},
	} {
		d := inner(strings.Fields(c.name)[1], c.section)
		if got := plainOut(f, d, "config", "--get", "remote.origin.url"); got != "https://example.com/outer.git" {
			t.Errorf("%s: positive control: plain git's origin is %q", c.name, got)
		}
		refused(c.name, d)
	}
	d := inner("wtconfig", "")
	f.git(d, "config", "core.repositoryformatversion", "1")
	f.git(d, "config", "extensions.worktreeConfig", "true")
	putFile(t, filepath.Join(d, ".git", "config.worktree"), "[include]\n\tpath = ../../.git/config\n")
	if got := plainOut(f, d, "config", "--get", "remote.origin.url"); got != "https://example.com/outer.git" {
		t.Errorf("worktree scope: positive control: plain git's origin is %q", got)
	}
	refused("an include in the worktree scope", d)
	d = inner("linked", "[include]\n\tpath = extra.config\n")
	os.Symlink("../../.git/config", filepath.Join(d, ".git", "extra.config"))
	refused("an include of a link in the git dir that leads out", d)

	d = inner("inside", "[include]\n\tpath = extra.config\n")
	putFile(t, filepath.Join(d, ".git", "extra.config"), "[hs]\n\tmark = inside\n")
	if v, err := git(d, "config", "--get", "hs.mark"); err != nil || v != "inside" {
		t.Errorf("an include of a file in the git dir: %q, %v", v, err)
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

// One command started in a subfolder walks for the repo once: its later calls, made at the top,
// find the walk's answer instead of walking again with a fresh budget.
func TestOneCommandWalksOnce(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".hindsight/config.toml": "version = 1\n", ".hindsight/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n", "src/a.txt": "a\n"})
	var mu sync.Mutex
	var walks []string
	repoWalkStarted = func(d string) {
		mu.Lock()
		walks = append(walks, d)
		mu.Unlock()
	}
	t.Cleanup(func() { repoWalkStarted = nil })
	var out, errb bytes.Buffer
	if code := run([]string{"-C", filepath.Join(dir, "src"), "--no-input", "check"}, &out, &errb); code != 0 {
		t.Fatalf("hs check from a subfolder: exit %d\n%s%s", code, out.String(), errb.String())
	}
	if len(walks) != 1 {
		t.Errorf("hs check from a subfolder walked %d times (%v), want once", len(walks), walks)
	}
}

// A repo path is a path, not a pattern: under a folder named with * ? [ and \ the lessons load
// (L-*.md only, in id order), init counts them and hooks status finds the workflow that runs hs
// check (.yml or .yaml only).
func TestRepoPathWithGlobCharacters(t *testing.T) {
	tr := newTestRepo(t)
	odd := filepath.Join(filepath.Dir(tr.root), `a[1]*?\b`, "repo")
	if err := os.MkdirAll(filepath.Dir(odd), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tr.root, odd); err != nil {
		t.Fatal(err)
	}
	tr.root = odd
	tr.init("claude-code")
	tr.lesson("L-002", mistakeLesson)
	tr.lesson("L-001", mistakeLesson)
	tr.write(".hindsight/lessons/L-003.md.orig", "---\nid: L-003\n"+mistakeLesson+"---\n")
	tr.write(".hindsight/lessons/notes.md", "Notes, not a lesson.\n")
	out, _ := tr.hs(0, "lessons", "ls")
	var ids []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "L-") {
			ids = append(ids, strings.Fields(l)[0])
		}
	}
	if !slices.Equal(ids, []string{"L-001", "L-002"}) {
		t.Errorf("hs lessons ls listed %v, want L-001 then L-002:\n%s", ids, out)
	}
	if out, _ := tr.hs(0, "init"); !strings.Contains(out, "with 2 lessons") {
		t.Errorf("hs init did not count the lessons:\n%s", out)
	}
	wf := ".github/workflows/"
	for _, c := range []struct {
		name string
		on   bool
	}{{"ci.yml", true}, {"ci.yaml", true}, {"ci.yml.bak", false}} {
		os.RemoveAll(filepath.Join(tr.root, wf))
		tr.write(wf+c.name, "jobs:\n  check:\n    steps:\n      - run: hs check\n")
		out, _ := tr.hs(0, "hooks", "status")
		if on := strings.Contains(out, "on   a workflow runs hs check"); on != c.on || !on && !strings.Contains(out, "no workflow runs hs check") {
			t.Errorf("hs hooks status with only %s: want ci on %v:\n%s", c.name, c.on, out)
		}
	}
}
