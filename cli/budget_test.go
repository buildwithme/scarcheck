package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Acceptance checks 1 to 6 of slice 1 (docs/specs/hands-off-p1e-budgets.md): the hook timer and
// one strike for git. The checks that time scar give it 3 s; on a loaded machine run them alone.

const (
	timerLine = "Scarcheck: this hook ran out of time (2.5 s), so it stopped before it was done."
	blockLine = "Scarcheck could not check this command in 2.5 s. Ask the user before running it."
)

// hookRepo is a Scarcheck repo with one verified lesson, set up by plain git only; fail is its
// guards.fail, "" for the default.
func hookRepo(t *testing.T, f *fixture, fail string) string {
	t.Helper()
	cfg := "version = 1\n"
	if fail != "" {
		cfg += "\n[guards]\nfail = \"" + fail + "\"\n"
	}
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{".scarcheck/config.toml": cfg, ".scarcheck/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n",
		"sub/a.txt": "a\n"})
	return dir
}

func timerInput(dir, command string) string {
	b, _ := json.Marshal(map[string]any{"session_id": "s", "cwd": dir, "hook_event_name": "PreToolUse", "tool_name": "Bash",
		"tool_input": map[string]string{"command": command}})
	return string(b)
}

// hsProc is the scartest build of scar running in its own process group. Its stdin is a pipe the test
// holds: the input is written at the start, and the pipe stays open unless closeIn.
type hsProc struct {
	cmd       *exec.Cmd
	out, errb bytes.Buffer
	start     time.Time
	done      chan struct{}
}

func startHS(t *testing.T, dir string, env []string, input string, closeIn bool, args ...string) *hsProc {
	t.Helper()
	p := &hsProc{done: make(chan struct{})}
	p.cmd = exec.Command(hsBinary(t, true), args...)
	p.cmd.Dir, p.cmd.Env = dir, env
	p.cmd.Stdout, p.cmd.Stderr = &p.out, &p.errb
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.cmd.WaitDelay = time.Second
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p.cmd.Stdin = rd
	p.start = time.Now()
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	rd.Close()
	wr.WriteString(input)
	if closeIn {
		wr.Close()
	}
	go func() { p.cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			<-p.done
		}
		wr.Close()
	})
	return p
}

// wait returns scar's exit code and how long it ran, or hung once limit passed (the group killed).
func (p *hsProc) wait(limit time.Duration) (code int, took time.Duration, hung bool) {
	select {
	case <-p.done:
	case <-time.After(limit - time.Since(p.start)):
		hung = true
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
	}
	return p.cmd.ProcessState.ExitCode(), time.Since(p.start), hung
}

// hookEvents reads the events the runs in dir logged, and how many lines hooks.jsonl holds.
func hookEvents(t *testing.T, dir string) (events []Event, runs int) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".scarcheck", "state", "events.jsonl"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, ln := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e Event
		if ln != "" && json.Unmarshal([]byte(ln), &e) == nil {
			events = append(events, e)
		}
	}
	b, err = os.ReadFile(filepath.Join(dir, ".scarcheck", "state", "hooks.jsonl"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return events, strings.Count(string(b), "\n")
}

// 1. An agent that keeps stdin open: the timer ends the run at 2.5 s, from its own goroutine, while
// the run still waits in its read of stdin.
func TestBudgetHookTimerStdinOpen(t *testing.T) {
	f := newFixture(t)
	dir := hookRepo(t, f, "closed")
	// macOS checks a new binary on its first start; that must not count against the 3 s.
	if out, err := exec.Command(hsBinary(t, true), "--version").CombinedOutput(); err != nil {
		t.Fatalf("scar --version: %v\n%s", err, out)
	}
	p := startHS(t, dir, os.Environ(), "", false, "hook", "claude-code", "pre-tool-use")
	code, took, hung := p.wait(6 * time.Second)
	if hung || code != 0 || took > 3*time.Second || p.out.String() != "" || p.errb.String() != timerLine+"\n" {
		t.Fatalf("stdin left open: exit %d after %s (hung %v), stdout %q, stderr %q; want 0 within 3 s, nothing on stdout, the timer's line",
			code, took, hung, p.out.String(), p.errb.String())
	}
	if events, runs := hookEvents(t, dir); len(events) > 0 || runs > 0 {
		t.Errorf("a run cut before it read a config logged %v and %d hook runs; want none", events, runs)
	}
}

// 2. The run waits after it read its config: only pre-tool-use with guards.fail = "closed" blocks,
// each run logs one hook_error and no hooks.jsonl line. A run that ends in time still prints what
// it held, exits with its code and writes its one line.
func TestBudgetHookTimerFailClosed(t *testing.T) {
	f := newFixture(t)
	stall := append(os.Environ(), "SCAR_TEST_HOOK_STALL=config")
	for _, fail := range []string{"closed", ""} {
		dir := hookRepo(t, f, fail)
		ran := 0
		for _, event := range []string{"pre-tool-use", "post-tool-use"} {
			want, line := 0, timerLine
			if fail == "closed" && event == "pre-tool-use" {
				want, line = 2, blockLine
			}
			p := startHS(t, dir, stall, timerInput(dir, "ls"), true, "hook", "claude-code", event)
			code, took, hung := p.wait(6 * time.Second)
			ran++
			if hung || code != want || took > 3*time.Second || p.out.String() != "" || p.errb.String() != line+"\n" {
				t.Errorf("fail %q, %s: exit %d after %s (hung %v), stdout %q, stderr %q; want %d within 3 s with %q",
					fail, event, code, took, hung, p.out.String(), p.errb.String(), want, line)
			}
			events, runs := hookEvents(t, dir)
			timedOut := 0
			for _, e := range events {
				if e.Type == "hook_error" && e.Detail == "ran out of time (2.5 s)" && e.Source == "claude-code" {
					timedOut++
				}
			}
			if timedOut != ran || len(events) != ran || runs != 0 {
				t.Errorf("fail %q, %s: after %d runs, events %+v and %d hooks.jsonl lines; want one hook_error per run and no line",
					fail, event, ran, events, runs)
			}
		}
	}

	dir := hookRepo(t, f, "closed")
	p := startHS(t, dir, os.Environ(), timerInput(dir, "SCAR_ALLOW=L-000 git commit"), true, "hook", "claude-code", "pre-tool-use")
	code, took, hung := p.wait(6 * time.Second)
	events, runs := hookEvents(t, dir)
	if hung || code != 2 || took > 3*time.Second || !strings.Contains(p.errb.String(), "SCAR_ALLOW") || strings.Contains(p.errb.String(), "2.5 s") || runs != 1 {
		t.Errorf("a run that ends in time: exit %d after %s (hung %v), stderr %q, %d hooks.jsonl lines, events %+v; want its own block, exit 2, one line",
			code, took, hung, p.errb.String(), runs, events)
	}
	for _, e := range events {
		if e.Type == "hook_error" {
			t.Errorf("a run that ends in time logged %+v", e)
		}
	}
}

// childGits lists the git processes whose parent is pid and whose command line holds what.
func childGits(t *testing.T, pid int, what string) []int {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,command=").Output()
	if err != nil {
		t.Fatal(err)
	}
	var found []int
	for _, ln := range strings.Split(string(out), "\n") {
		f := strings.Fields(ln)
		if len(f) < 3 || f[1] != strconv.Itoa(pid) || !strings.Contains(ln, what) {
			continue
		}
		if n, err := strconv.Atoi(f[0]); err == nil {
			found = append(found, n)
		}
	}
	return found
}

// 3. The run waits with a batch reader live: once scar exits, that git is gone. scar's exit also closes
// that git's stdin, which ends it too, so the kill itself is proven in process (the next test).
func TestBudgetHookTimerKillsGit(t *testing.T) {
	f := newFixture(t)
	dir := hookRepo(t, f, "")
	p := startHS(t, dir, append(os.Environ(), "SCAR_TEST_HOOK_STALL=batch"), timerInput(dir, "ls"), true, "hook", "claude-code", "pre-tool-use")
	var batch []int
	for time.Since(p.start) < 2300*time.Millisecond && len(batch) == 0 {
		batch = childGits(t, p.cmd.Process.Pid, "cat-file --batch")
		time.Sleep(20 * time.Millisecond)
	}
	code, took, hung := p.wait(6 * time.Second)
	if len(batch) == 0 {
		t.Fatalf("positive control: no live git cat-file --batch under scar before 2.3 s (exit %d after %s, stderr %q)", code, took, p.errb.String())
	}
	if hung || code != 0 || took > 3*time.Second || p.errb.String() != timerLine+"\n" {
		t.Errorf("a run with a batch reader live: exit %d after %s (hung %v), stderr %q; want 0 within 3 s with the timer's line", code, took, hung, p.errb.String())
	}
	for _, pid := range batch {
		for end := time.Now().Add(time.Second); !processGone(pid) && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
		if !processGone(pid) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("git %d, the batch reader scar started, is still alive after scar exited", pid)
		}
	}
	if left := gitCwds(t, dir); len(left) > 0 {
		killFound(left)
		t.Errorf("a git process still runs in the repo: %v", left)
	}
}

// 3. In process: the kill ends a batch reader that waits on its stdin within 100 ms, and after it
// no git starts, a version check neither.
func TestBudgetStopGitKillsAndStartsNone(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	f.repo(dir, map[string]string{"a.txt": "a\n"})
	tree, err := indexTree(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tree.object("a.txt"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		gitLive.Lock()
		gitLive.stopped = false
		gitLive.Unlock()
		tree.Close()
	})
	proc := tree.batch.cmd.Process
	exited := make(chan *os.ProcessState, 1)
	go func() { ps, _ := proc.Wait(); exited <- ps }()
	pids := countGitStarts(t)
	killed := time.Now()
	stopGit()
	select {
	case ps := <-exited:
		ws, _ := ps.Sys().(syscall.WaitStatus)
		if d := time.Since(killed); d > 100*time.Millisecond || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
			t.Errorf("the batch reader ended %s after the kill, %v; want SIGKILL within 100 ms", d, ps)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the batch reader is still alive 5 s after the kill")
	}
	if _, err := runGit(dir, "rev-parse", "--show-toplevel"); !errors.Is(err, errHookOver) {
		t.Errorf("a call after the kill: %v, want the timer's stop", err)
	}
	if _, err := runGit(dir, "version"); !errors.Is(err, errHookOver) {
		t.Errorf("git version after the kill: %v, want the timer's stop", err)
	}
	if b, err := startGitBatchUntil(dir, time.Time{}); !errors.Is(err, errHookOver) {
		if b != nil {
			b.close()
		}
		t.Errorf("a batch reader after the kill: %v, want the timer's stop", err)
	}
	if len(*pids) > 0 {
		t.Errorf("%d git processes started after the kill, want none", len(*pids))
	}
}

// The timer's end of writes: it waits for the write in flight, 200 ms at most, and after it no
// write starts.
func TestBudgetTimerStopsWrites(t *testing.T) {
	f := newFixture(t)
	r, herr := openRepo(hookRepo(t, f, ""))
	if herr != nil {
		t.Fatal(herr)
	}
	t.Cleanup(func() { writesOff.Store(false) })
	writeMu.Lock() // a write in flight that ends after 100 ms
	go func() { time.Sleep(100 * time.Millisecond); writeMu.Unlock() }()
	start := time.Now()
	stopWrites(start.Add(200 * time.Millisecond))
	if d := time.Since(start); d < 90*time.Millisecond || d > time.Second || writeMu.TryLock() {
		t.Errorf("stopWrites returned after %s, writeMu free; want it to wait the 100 ms write out and hold writeMu", d)
	}
	writeMu.Unlock()
	if err := appendJSONL(r, ".scarcheck/state/events.jsonl", Event{Type: "caught"}); !errors.Is(err, errHookOver) {
		t.Errorf("an append after the stop: %v, want the timer's stop", err)
	}
	if events, _ := hookEvents(t, r.Root); len(events) > 0 {
		t.Errorf("an append after the stop wrote %v", events)
	}
	writeMu.Lock() // a write that does not end
	start = time.Now()
	stopWrites(start.Add(200 * time.Millisecond))
	if d := time.Since(start); d < 190*time.Millisecond || d > time.Second {
		t.Errorf("stopWrites behind a write that does not end returned after %s, want 200 ms", d)
	}
	writeMu.Unlock()
}

// The hook timer's end is 500 ms after the run's time for git, and stands still while git is
// looked up; once the run is over the timer stops waiting.
func TestBudgetHookClock(t *testing.T) {
	t.Cleanup(func() { setHookRun(false) })
	ended := func() chan bool {
		ch := make(chan bool, 1)
		go func() { ch <- waitHookEnd() }()
		return ch
	}
	setHookRun(true)
	gitModeMu.Lock()
	hookDeadline = time.Now().Add(-400 * time.Millisecond) // the run's end is 100 ms away
	gitModeMu.Unlock()
	start := time.Now()
	if !<-ended() || time.Since(start) < 90*time.Millisecond {
		t.Errorf("the timer ended after %s, want 100 ms: 500 ms after git's end", time.Since(start))
	}
	resume := pauseHookClock()
	ch := ended()
	select {
	case <-ch:
		t.Fatal("the timer ended while git was looked up")
	case <-time.After(300 * time.Millisecond):
	}
	resume()
	if !<-ch {
		t.Error("the timer did not end once the clock went on")
	}
	setHookRun(true)
	ch = ended()
	setHookRun(false)
	if <-ch {
		t.Error("the timer ended a run that is over")
	}
}

// A run that ends after the timer claimed the end writes nothing more, its hooks.jsonl line
// neither, and never returns: the timer exits for it.
func TestBudgetRunAfterTheTimerWritesNothing(t *testing.T) {
	f := newFixture(t)
	dir := hookRepo(t, f, "")
	timer := &hookTimer{}
	if !timer.claim() || timer.claim() {
		t.Fatal("the first claim must win, the second lose")
	}
	hookTimerNow = timer
	t.Cleanup(func() { hookTimerNow = nil })
	returned := make(chan int, 1)
	go func() {
		var out, errb bytes.Buffer
		returned <- runHook("claude-code", "pre-tool-use", strings.NewReader(timerInput(dir, "ls")), &out, &errb, true)
	}()
	var r *Repo
	for end := time.Now().Add(10 * time.Second); r == nil && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		timer.mu.Lock()
		r = timer.repo
		timer.mu.Unlock()
	}
	if r == nil || r.Cfg.Guards.Fail != "open" {
		t.Fatalf("the run handed the timer %+v, want its repo with the config read", r)
	}
	select {
	case code := <-returned:
		t.Fatalf("the run returned %d after the timer claimed the end", code)
	case <-time.After(time.Second):
	}
	if events, runs := hookEvents(t, dir); len(events) > 0 || runs > 0 {
		t.Errorf("the run wrote %v and %d hooks.jsonl lines after the timer claimed the end", events, runs)
	}
}

// 4. In process the timer never starts: a test's run, and the self-test of scar hooks install, wait
// out the seam's 4 s and return.
func TestBudgetNoTimerInProcess(t *testing.T) {
	f := newFixture(t)
	dir := hookRepo(t, f, "closed")
	t.Setenv("SCAR_TEST_HOOK_STALL", "config")
	in := filepath.Join(t.TempDir(), "in.json")
	putFile(t, in, timerInput(dir, "ls"))
	stdin, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	old := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = old }()
	var out, errb bytes.Buffer
	start := time.Now()
	code := run([]string{"hook", "claude-code", "pre-tool-use"}, &out, &errb)
	if d := time.Since(start); code != 0 || d < 4*time.Second || strings.Contains(errb.String(), "2.5 s") {
		t.Errorf("scar hook in process: exit %d after %s, stderr %q; want 0 after the seam's 4 s, no timer line", code, d, errb.String())
	}
	out.Reset()
	errb.Reset()
	start = time.Now()
	code = run([]string{"-C", dir, "--no-input", "hooks", "install", "claude-code", "--scope", "project"}, &out, &errb)
	if d := time.Since(start); code != 0 || d < 8*time.Second || !strings.Contains(out.String()+errb.String(), "Self-test") {
		t.Errorf("scar hooks install: exit %d after %s, want 0 after its two self-test runs waited 4 s each:\n%s%s", code, d, out.String(), errb.String())
	}
}

// 5. One strike: once a git call on a repo is stopped at its deadline, every later git call on a
// repo fails at once and starts no process, until the next run. A version check neither sets nor
// meets it.
func TestBudgetOneStrike(t *testing.T) {
	f := newFixture(t)
	tmp := t.TempDir()
	dir, other := filepath.Join(tmp, "r"), filepath.Join(tmp, "other")
	f.repo(dir, map[string]string{"sub/a.txt": "a\n"})
	f.repo(other, map[string]string{"a.txt": "a\n"})
	if err := syscall.Mkfifo(filepath.Join(dir, "sub", ".gitignore"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { setHookRun(false) })
	if _, err := runGit(dir, "rev-parse", "--show-toplevel"); err != nil { // the repo's first call and config read, at the full deadline
		t.Fatal(err)
	}
	old := gitCallTimeout
	gitCallTimeout = 500 * time.Millisecond
	t.Cleanup(func() { gitCallTimeout = old })

	// A version check past its deadline: the next candidate is still checked, and no strike.
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"), "exec sleep 30"), f.bin)
	if bin, err := gitBinary(); err != nil || struck() {
		t.Fatalf("after a slow candidate: %q, %v, strike %v; want the next candidate and no strike", bin, err, struck())
	}

	pids := countGitStarts(t)
	_, err := runGit(dir, "ls-files", "-z", "--others", "--exclude-standard")
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "SC002" || !strings.Contains(herr.Message, "git took longer than 0.5 s") ||
		!strings.HasSuffix(herr.Why, "\nScarcheck runs no more git in this repo until the command ends.") || len(*pids) != 1 {
		t.Fatalf("the FIFO call: %#v after %d git processes; want SC002 git took longer than 0.5 s, its Why naming the strike, one process", err, len(*pids))
	}
	strike := func(what string, err error) {
		t.Helper()
		var herr *HSError
		if !errors.As(err, &herr) || herr.Code != "SC002" || herr.Message != "Scarcheck stopped git on this repo: an earlier git call ran out of time" ||
			herr.Why != "Scarcheck runs no more git in this repo until the command ends." {
			t.Errorf("%s after the strike: %#v, want its SC002", what, err)
		}
	}
	start := time.Now()
	_, err = runGit(dir, "rev-parse", "--show-toplevel")
	strike("rev-parse", err)
	_, err = runGit(other, "rev-parse", "--show-toplevel")
	strike("a call on another repo", err)
	b, err := startGitBatchUntil(dir, time.Time{})
	if b != nil {
		b.close()
	}
	strike("the batch reader", err)
	if d := time.Since(start); len(*pids) != 1 || d > time.Second {
		t.Errorf("after the strike: %d git processes in all after %s, want no new one, at once", len(*pids), d)
	}
	if _, err := runGit(dir, "version"); err != nil || len(*pids) != 2 {
		t.Errorf("git version after the strike: %v, %d git processes; want it run", err, len(*pids))
	}
	setHookRun(false)
	if _, err := runGit(dir, "rev-parse", "--show-toplevel"); err != nil || len(*pids) != 3 {
		t.Errorf("after setHookRun: %v, %d git processes; want the strike gone", err, len(*pids))
	}
	if left := gitCwds(t, dir); len(left) > 0 {
		killFound(left)
		t.Errorf("a git process still runs in the repo: %v", left)
	}
}

// 6. A FIFO at a work-tree .gitignore makes git wait. scar check stops at its first call's 10 s with
// SC002 and runs no more git; a hook run ends within 3 s; neither leaves a git behind.
func TestBudgetFIFOGitignore(t *testing.T) {
	f := newFixture(t)
	dir := hookRepo(t, f, "")
	if err := syscall.Mkfifo(filepath.Join(dir, "sub", ".gitignore"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := f.cmd(dir, "status", "--porcelain")
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- plain.Wait() }()
	select {
	case <-done:
		t.Fatal("positive control: plain git status finished with a FIFO .gitignore")
	case <-time.After(3 * time.Second):
	}
	plain.Process.Kill()
	<-done

	p := startHS(t, dir, os.Environ(), "", true, "--no-input", "check")
	code, took, hung := p.wait(20 * time.Second)
	if hung || code != 3 || took > 12*time.Second || !strings.Contains(p.errb.String(), "SC002") {
		t.Errorf("scar check: exit %d after %s (hung %v); want 3 with SC002 within 12 s\n%s%s", code, took, hung, p.out.String(), p.errb.String())
	}
	if left := gitCwds(t, dir); len(left) > 0 {
		killFound(left)
		t.Errorf("scar check left a git process: %v", left)
	}
	p = startHS(t, dir, os.Environ(), timerInput(dir, "ls"), true, "hook", "claude-code", "pre-tool-use")
	code, took, hung = p.wait(6 * time.Second)
	if hung || code != 0 || took > 3*time.Second {
		t.Errorf("scar hook: exit %d after %s (hung %v); want 0 within 3 s\n%s", code, took, hung, p.errb.String())
	}
	if left := gitCwds(t, dir); len(left) > 0 {
		killFound(left)
		t.Errorf("scar hook left a git process: %v", left)
	}
}
