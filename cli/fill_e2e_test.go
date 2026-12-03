package main

// The rest of checks 4, 10 and 14 of docs/specs/hands-off-p1c-no-checkout.md, through the real scar commands.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// e2eRepo is a repo set up for scar, a.txt bad in one commit and good in its fix, with a TMPDIR of its own.
type e2eRepo struct {
	*testRepo
	fix   string // the fix commit
	fills string // TMPDIR
	out   string // where commands and seams write: outside the repo and TMPDIR
}

// newE2ERepo commits files with the bad a.txt, then the fix; timeoutMS is check.timeout_ms.
func newE2ERepo(t *testing.T, timeoutMS int, files map[string]string) *e2eRepo {
	t.Helper()
	tr := newTestRepo(t)
	tr.init("claude-code")
	cfg := tr.read(".scarcheck/config.toml")
	if !strings.Contains(cfg, "timeout_ms = 3000") {
		t.Fatalf("the config scar init wrote has no timeout_ms = 3000:\n%s", cfg)
	}
	tr.write(".scarcheck/config.toml", strings.Replace(cfg, "timeout_ms = 3000", "timeout_ms = "+strconv.Itoa(timeoutMS), 1))
	for name, s := range files {
		tr.write(name, s)
	}
	tr.write("a.txt", "bad\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "bad a")
	tr.write("a.txt", "good\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "fix a")
	r := &e2eRepo{testRepo: tr, fix: tr.git("rev-parse", "HEAD"), fills: t.TempDir(), out: t.TempDir()}
	t.Setenv("TMPDIR", r.fills)
	return r
}

// learn is scar learn of the fix with one command check.
func (r *e2eRepo) learn(command string) []string {
	return []string{"learn", "--from-commit", r.fix, "--rule", "A is good.", "--yes", "--check", "command:" + command}
}

// trust trusts lesson id's command checks as a person does since scar learn --yes stopped recording
// them (section 10 of docs/specs/workspace.md): scar lessons verify outside an agent, the trust
// question's terminal answering yes.
func (r *e2eRepo) trust(t *testing.T, id string) {
	t.Helper()
	useTTY(t, "y\n", syscall.Getpgrp())
	defer func() { trustTTY = nil }()
	var out strings.Builder
	if code := run([]string{"-C", r.root, "lessons", "verify", id}, &out, &out); code != 0 || strings.Contains(out.String(), "not trusted on this machine") {
		t.Fatalf("scar lessons verify %s with a yes: exit %d, its command not trusted:\n%s", id, code, out.String())
	}
}

// state is every path under .scarcheck with its bytes: what a saved draft or lesson changes.
func (r *e2eRepo) state(t *testing.T) map[string]string {
	t.Helper()
	st := map[string]string{}
	err := filepath.WalkDir(filepath.Join(r.root, ".scarcheck"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			st[p] = "folder"
			return err
		}
		b, err := os.ReadFile(p)
		st[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// realFills is TMPDIR as the kernel names it, which is where fills are made.
func (r *e2eRepo) realFills(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(r.fills)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// inFill fails the test unless p, a command's pwd -P, is the wt of a fill made right in TMPDIR.
func (r *e2eRepo) inFill(t *testing.T, p string) {
	t.Helper()
	tmp := filepath.Dir(p)
	if filepath.Base(p) != "wt" || !strings.HasPrefix(filepath.Base(tmp), "scar-verify-") || filepath.Dir(tmp) != r.realFills(t) {
		t.Errorf("the command ran in %q, not in a fill in %q", p, r.realFills(t))
	}
}

// --- 10: no fill is left after a replay that ends on its own ---

// Check 10: a replay that passes, fails before or after the fix, or times out (its group gone) leaves no fill.
func TestFillEndToEndLeavesNoFill(t *testing.T) {
	for _, c := range []struct {
		name, command   string
		timeoutMS, code int
		runs            int // the replays that ran the command: before the fix, the fix, HEAD
		says            string
	}{
		{"passes", `test "$(cat a.txt)" = good`, 3000, 0, 3, "L-001 verified"},
		{"fails before the fix", "true", 3000, 1, 1, "SC010"},
		{"fails after the fix", "false", 3000, 1, 2, "SC011"},
		{"times out", "echo $$ > PGID; sleep 300", 1000, 1, 1, "ran past its 1.0s timeout"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newE2ERepo(t, c.timeoutMS, nil)
			pgid := r.out + "/pgid"
			command := "pwd -P >> '" + r.out + "/pwd'; " + strings.ReplaceAll(c.command, "PGID", "'"+pgid+"'")
			so, se := r.hs(c.code, r.learn(command)...)
			if !strings.Contains(so+se, c.says) {
				t.Errorf("scar learn does not say %q:\n%s%s", c.says, so, se)
			}
			pwds := lines(readOut(t, r.out+"/pwd"))
			if len(pwds) != c.runs {
				t.Errorf("the command ran in %q, want %d replays", pwds, c.runs)
			}
			for _, p := range pwds {
				r.inFill(t, p)
			}
			if left := fillsIn(t, r.fills); len(left) > 0 {
				t.Errorf("the replay left %v", left)
			}
			if fileExists(pgid) {
				g := waitFile(t, pgid)
				for end := time.Now().Add(5 * time.Second); groupAlive(g) && time.Now().Before(end); {
					time.Sleep(20 * time.Millisecond)
				}
				if groupAlive(g) {
					syscall.Kill(-g, syscall.SIGKILL)
					t.Error("the timed-out command's group outlived the replay")
				}
			} else if c.name == "times out" {
				t.Error("the timed-out command never ran")
			}
		})
	}
}

// --- 10: signals through scar, the test binary re-run into main as a child ---

// e2eChild is scar itself: this test binary re-run into main, with the seam that SCAR_E2E_SEAM names.
func e2eChild() {
	out := os.Getenv("SCAR_E2E_OUT")
	switch seam := os.Getenv("SCAR_E2E_SEAM"); seam {
	case "writes", "probe": // the first fill holds between its first and second file, or at its first probe step
		where, at := "writeFile", 2
		if seam == "probe" {
			where, at = "probeRepos", 1
		}
		n, held := 0, false
		fillStepSeam = func(*fill) {
			switch {
			case held: // a step after the cancel: the fill went on
				os.WriteFile(out+"/continued", []byte(where+"\n"), 0o644)
			case calledFrom(where):
				if n++; n == at {
					held = true
					e2eHold(out, where)
				}
			}
		}
	case "between": // the second fill holds before it makes anything, the first one gone
		n := 0
		fillSpace = func(d string) (uint64, uint64, uint64, error) {
			if n++; n == 2 {
				e2eHold(out, "between")
			}
			return freeSpace(d)
		}
	case "list", "read", "flag": // at commitTree's git or the reader's: Ctrl-C kills it and scar's copy comes 300 ms later, or the cancel flag is set with no signal
		hit, want := false, "ls-tree"
		if seam == "read" {
			want = "cat-file"
		}
		gitStarted = func(c *exec.Cmd) {
			if hit || c.Args[1] != want || slices.Contains(c.Args, "-l") {
				return
			}
			hit = true
			if seam == "flag" {
				cancelReg.Lock()
				cancelReg.on = true
				cancelReg.Unlock()
				go func() { // no handler runs, so scar still there after a second is scar blocked
					time.Sleep(time.Second)
					os.Exit(0)
				}()
				return
			}
			c.Process.Signal(syscall.SIGINT)
			go func() {
				time.Sleep(300 * time.Millisecond)
				syscall.Kill(os.Getpid(), syscall.SIGINT)
			}()
		}
	case "tick": // scar writes nothing while a command runs; the ticks stand for its next line, so the SIGPIPE comes mid-command
		go func() {
			for !fileExists(out + "/pgid") {
				time.Sleep(10 * time.Millisecond)
			}
			for {
				fmt.Fprintln(os.Stderr, "tick")
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("SCAR_E2E_ARGS")), &args); err != nil {
		panic(err)
	}
	os.Args = append([]string{"scar"}, args...)
	main()
}

// e2eHold tells the parent where the fill holds, then waits for the cancel its signal brings.
func e2eHold(out, where string) {
	if err := os.WriteFile(out+"/ready", []byte(where+"\n"), 0o644); err != nil {
		panic(err)
	}
	for end := time.Now().Add(2 * time.Minute); !cancelled() && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
}

// calledFrom says a function of this package named name is on the stack.
func calledFrom(name string) bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		fr, more := frames.Next()
		if strings.HasSuffix(fr.Function, "."+name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// child is scar in r with args, the seam named, and TMPDIR the repo's.
func (r *e2eRepo) child(t *testing.T, seam string, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	a, err := json.Marshal(append([]string{"-C", r.root, "--no-input"}, args...))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestFillEndToEndSignals$")
	cmd.Env = append(os.Environ(), "SCAR_E2E_CHILD=1", "SCAR_E2E_SEAM="+seam, "SCAR_E2E_OUT="+r.out, "SCAR_E2E_ARGS="+string(a))
	return cmd
}

// e2eStart starts cmd; the channel closes once it ended and was reaped.
func e2eStart(t *testing.T, cmd *exec.Cmd) <-chan struct{} {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		cmd.Wait()
		close(ended)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-ended
	})
	return ended
}

// e2eWait is the line the child wrote in p, or false once the child ended without one.
func e2eWait(p string, ended <-chan struct{}) (string, bool) {
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); {
		if b, err := os.ReadFile(p); err == nil && strings.HasSuffix(string(b), "\n") {
			return strings.TrimSpace(string(b)), true
		}
		select {
		case <-ended:
			return "", false
		case <-time.After(20 * time.Millisecond):
		}
	}
	return "", false
}

// e2eExit is the child's exit code once it ended, killed after 2 minutes.
func e2eExit(t *testing.T, cmd *exec.Cmd, ended <-chan struct{}) int {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(2 * time.Minute):
		cmd.Process.Kill()
		<-ended
		t.Error("scar did not end within 2 minutes of the signal")
	}
	return cmd.ProcessState.ExitCode()
}

// cancelledRun checks what a cancel leaves: exit 130, the command's group gone, no fill, nothing saved, and after scar's own lines only the cancel's.
func (r *e2eRepo) cancelledRun(t *testing.T, code int, output string, before map[string]string, pgid int) {
	t.Helper()
	if code != 130 {
		t.Errorf("exit %d, want 130:\n%s", code, output)
	}
	if output != "" && (!strings.HasSuffix(output, "\nCancelled. Nothing was written.\n") || strings.Contains(output, "SC0") || strings.Contains(output, "Saved")) {
		t.Errorf("want scar's own lines, then only the cancel line:\n%s", output)
	}
	if pgid != 0 {
		// the command loops for ever, so a group still there after 5 s outlived the cancel
		for end := time.Now().Add(5 * time.Second); groupAlive(pgid) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		if groupAlive(pgid) {
			syscall.Kill(-pgid, syscall.SIGKILL)
			t.Error("the command's process group outlived the cancel")
		}
	}
	if left := fillsIn(t, r.fills); len(left) > 0 {
		t.Errorf("the cancel left %v", left)
	}
	if after := r.state(t); !maps.Equal(before, after) {
		t.Errorf("the cancel saved something under .scarcheck:\nbefore %q\nafter  %q", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
}

// Check 10: signals mid-command, in the writes, in the probe and between replays: exit 130, group and fill gone, nothing saved.
func TestFillEndToEndSignals(t *testing.T) {
	if os.Getenv("SCAR_E2E_CHILD") == "1" {
		e2eChild()
		return
	}
	loop := func(r *e2eRepo) string {
		return "echo $$ > '" + r.out + "/pgid'; while :; do echo x >> f; done"
	}

	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			r := newE2ERepo(t, 600000, nil)
			before := r.state(t)
			cmd := r.child(t, "", r.learn(loop(r))...)
			var output strings.Builder
			cmd.Stdout, cmd.Stderr = &output, &output
			ended := e2eStart(t, cmd)
			got, ok := e2eWait(r.out+"/pgid", ended)
			if !ok {
				t.Fatalf("the replay's command never ran:\n%s", output.String())
			}
			pgid, _ := strconv.Atoi(got)
			killGroupAtEnd(t, pgid)
			if n := len(fillsIn(t, r.fills)); n != 1 {
				t.Fatalf("%d fills while the command runs, want 1", n)
			}
			cmd.Process.Signal(sig)
			r.cancelledRun(t, e2eExit(t, cmd, ended), output.String(), before, pgid)
		})
	}

	for _, c := range []struct{ seam, where string }{{"writes", "writeFile"}, {"probe", "probeRepos"}, {"between", "between"}} {
		t.Run("SIGINT "+c.seam, func(t *testing.T) {
			r := newE2ERepo(t, 600000, map[string]string{"b.txt": "b\n", "d/c.txt": "c\n"})
			before := r.state(t)
			cmd := r.child(t, c.seam, r.learn(`test "$(cat a.txt)" = good`)...)
			var output strings.Builder
			cmd.Stdout, cmd.Stderr = &output, &output
			ended := e2eStart(t, cmd)
			where, ok := e2eWait(r.out+"/ready", ended)
			if !ok || where != c.where {
				t.Fatalf("the fill held at %q, want %s:\n%s", where, c.where, output.String())
			}
			want := 1
			if c.seam == "between" {
				want = 0
			}
			if n := len(fillsIn(t, r.fills)); n != want {
				t.Fatalf("%d fills where the seam holds, want %d", n, want)
			}
			cmd.Process.Signal(syscall.SIGINT)
			code := e2eExit(t, cmd, ended)
			r.cancelledRun(t, code, output.String(), before, 0)
			if fileExists(r.out + "/continued") {
				t.Error("the fill took another step after the cancel")
			}
			if c.seam == "between" && !strings.Contains(output.String(), "check fails, as it should") {
				t.Errorf("the replay before the fix did not finish first:\n%s", output.String())
			}
		})
	}

	// A grep replay: the git that lists the commit, or the one that reads its files, dies of the Ctrl-C before scar's handler sets the flag, so no draft may be saved.
	for _, seam := range []string{"list", "read"} {
		t.Run("SIGINT kills the "+seam+" before scar sees it", func(t *testing.T) {
			r := newE2ERepo(t, 3000, nil)
			before := r.state(t)
			cmd := r.child(t, seam, "learn", "--from-commit", r.fix, "--rule", "No bad.", "--yes", "--check", "grep:bad")
			var output strings.Builder
			cmd.Stdout, cmd.Stderr = &output, &output
			ended := e2eStart(t, cmd)
			r.cancelledRun(t, e2eExit(t, cmd, ended), output.String(), before, 0)
		})
	}
	// A cancel that came before a failed replay's draft is saved: scar blocks there, for the handler to exit 130.
	t.Run("cancelled before the draft is saved", func(t *testing.T) {
		r := newE2ERepo(t, 3000, nil)
		before := r.state(t)
		cmd := r.child(t, "flag", "learn", "--from-commit", r.fix, "--rule", "No x.", "--yes", "--check", "grep:nowhere")
		var output strings.Builder
		cmd.Stdout, cmd.Stderr = &output, &output
		ended := e2eStart(t, cmd)
		code := e2eExit(t, cmd, ended)
		if code != 0 || !strings.Contains(output.String(), "check passes, but it must fail here") || strings.Contains(output.String(), "SC010") {
			t.Errorf("exit %d, want the replay done and scar held after it (0):\n%s", code, output.String())
		}
		if after := r.state(t); !maps.Equal(before, after) {
			t.Errorf("a draft was saved after the cancel:\nbefore %q\nafter  %q", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
		}
	})

	// A lesson whose command loops once out/loop exists, verified while it does not.
	verified := func(t *testing.T, timeoutMS int) (*e2eRepo, map[string]string) {
		r := newE2ERepo(t, timeoutMS, nil)
		r.hs(0, r.learn("if [ -e '"+r.out+"/loop' ]; then "+loop(r)+"; fi; test \"$(cat a.txt)\" = good")...)
		putFile(t, r.out+"/loop", "")
		return r, r.state(t)
	}

	t.Run("SIGPIPE while the command runs", func(t *testing.T) {
		r, before := verified(t, 600000)
		cmd := r.child(t, "tick", "lessons", "verify", "L-001")
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = pw, pw
		ended := e2eStart(t, cmd)
		pw.Close()
		// this test is head -1: it reads one line, and leaves once the command runs
		first, err := bufio.NewReader(pr).ReadString('\n')
		if !strings.Contains(first, "Fix") {
			t.Errorf("scar's first line is %q (%v)", first, err)
		}
		got, ok := e2eWait(r.out+"/pgid", ended)
		pr.Close()
		if !ok {
			t.Fatal("the replay's command never ran")
		}
		pgid, _ := strconv.Atoi(got)
		killGroupAtEnd(t, pgid)
		r.cancelledRun(t, e2eExit(t, cmd, ended), "", before, pgid)
	})

	t.Run("SIGPIPE from head -1", func(t *testing.T) {
		r, before := verified(t, 2000)
		cmd := r.child(t, "", "lessons", "verify", "L-001")
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		head := exec.Command("head", "-1")
		var first strings.Builder
		head.Stdin, head.Stdout = pr, &first
		if err := head.Start(); err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = pw, pw
		ended := e2eStart(t, cmd)
		pr.Close()
		pw.Close()
		code := e2eExit(t, cmd, ended)
		head.Wait()
		if !strings.Contains(first.String(), "Fix") || strings.Count(first.String(), "\n") != 1 {
			t.Errorf("head -1 printed %q", first.String())
		}
		pgid := 0
		if got := readOut(t, r.out+"/pgid"); got != "" { // head can leave before the command starts
			pgid, _ = strconv.Atoi(got)
		}
		r.cancelledRun(t, code, "", before, pgid)
	})
}

// --- 4: a repo around TMPDIR is found with TMPDIR typed in another letter case ---

// TMPDIR typed in another letter case than on disk, inside a repo: the walk goes by the kernel's path, so the repo is found and the replay refused before any command runs.
func TestFillEndToEndWalkFindsTheRepoInAnotherCase(t *testing.T) {
	r := newE2ERepo(t, 3000, nil)
	outer := filepath.Join(t.TempDir(), "outer")
	if err := os.MkdirAll(filepath.Join(outer, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	typed := filepath.Join(filepath.Dir(outer), "OUTER", "TMP")
	a, err1 := os.Stat(filepath.Join(outer, "tmp"))
	b, err2 := os.Stat(typed)
	if err1 != nil || err2 != nil || !os.SameFile(a, b) {
		t.Skipf("the temp disk is case-sensitive (%v, %v): %s names no folder here", err1, err2, typed)
	}
	t.Setenv("TMPDIR", typed)
	r.fills = typed
	command := "pwd -P >> '" + r.out + "/pwd'; exit 1"
	_, se := r.hs(1, r.learn(command)...)
	if ran := lines(readOut(t, r.out+"/pwd")); !strings.Contains(se, "SC011") || len(ran) != 2 {
		t.Fatalf("positive control: before outer is a repo, the command did not run before and after the fix (%q):\n%s", ran, se)
	}
	if out, err := exec.Command("git", "-C", outer, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	real, err := filepath.EvalSymlinks(outer)
	if err != nil {
		t.Fatal(err)
	}
	_, se = r.hs(1, r.learn(command)...)
	if !strings.Contains(se, "SC015") || !strings.Contains(se, "the temp folder is inside a repository: "+visible(real)) ||
		!strings.Contains(se, "Set TMPDIR to a folder outside any repository") {
		t.Errorf("TMPDIR %s inside the repo %s: want SC015 naming the repo as on disk:\n%s", typed, real, se)
	}
	if ran := lines(readOut(t, r.out+"/pwd")); len(ran) != 2 {
		t.Errorf("the command ran in %q, want only the 2 replays before outer was a repo", ran)
	}
	if left := fillsIn(t, filepath.Join(outer, "tmp")); len(left) > 0 {
		t.Errorf("the replay left %v", left)
	}
}

// --- 8 and 12 through scar: a relative TMPDIR, the deadline at each step, the size caps ---

// A relative TMPDIR: the command's GIT_CEILING_DIRECTORIES holds the fill and its parent as absolute real paths.
func TestFillEndToEndRelativeTMPDIR(t *testing.T) {
	r := newE2ERepo(t, 3000, nil)
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "rel"), 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(filepath.Join(base, "rel"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	t.Setenv("TMPDIR", "rel")
	r.fills = filepath.Join(base, "rel")
	r.hs(1, r.learn("printf '%s\\n' \"$GIT_CEILING_DIRECTORIES\" >> '"+r.out+"/ceiling'; pwd -P >> '"+r.out+"/pwd'; exit 1")...)
	ceilings, pwds := lines(readOut(t, r.out+"/ceiling")), lines(readOut(t, r.out+"/pwd"))
	if len(ceilings) != 2 || len(pwds) != 2 {
		t.Fatalf("ceilings %q in %q, want the replays before and after the fix", ceilings, pwds)
	}
	for i, c := range ceilings {
		r.inFill(t, pwds[i])
		if want := filepath.Dir(pwds[i]) + ":" + real; c != want {
			t.Errorf("GIT_CEILING_DIRECTORIES=%q, want %q", c, want)
		}
	}
	if left := fillsIn(t, r.fills); len(left) > 0 {
		t.Errorf("the replay left %v", left)
	}
}

// The deadline at any step k of a replay's fill: SC015 with its Fix, nothing done or made after k, no fill left.
func TestFillEndToEndDeadlineAtEachStep(t *testing.T) {
	r := newE2ERepo(t, 3000, map[string]string{"b.txt": "b\n", "d/c.txt": "c\n", "d/e/f.sh": "f\n", "HEAD": "ref: x\n", "config": "[x]\n"})
	r.hs(0, r.learn(`test "$(cat a.txt)" = good`)...)
	var first *fill
	steps := 0
	limitSeam(t, &fillStepSeam, func(f *fill) {
		if first == nil {
			first = f
		}
		if f == first {
			steps++
		}
	})
	r.hs(0, "lessons", "verify", "L-001")
	if steps < 12 {
		t.Fatalf("%d steps in the first fill, want at least its writes and its probe", steps)
	}
	for k := 1; k <= steps; k++ {
		n, atK, atDone := 0, -1, -1
		fillStepSeam = func(f *fill) {
			if n++; n == k {
				atK = countIn(f.dir)
				f.until = time.Now().Add(-time.Second)
				done := f.done
				f.done = func() {
					atDone = countIn(f.dir)
					done()
				}
			}
		}
		_, se := r.hs(1, "lessons", "verify", "L-001")
		if !strings.Contains(se, "The replay could not fill its files: filling the files took longer than 60 s") ||
			!strings.Contains(se, "› Use a smaller commit, or set TMPDIR to a folder on a faster disk") || !strings.Contains(se, "SC015") {
			t.Errorf("the deadline at step %d: want SC015 with its own Fix:\n%s", k, se)
		}
		if n != k || atDone != atK {
			t.Errorf("the deadline at step %d: %d steps after it, %d things made after it", k, n-k, atDone-atK)
		}
		if left := fillsIn(t, r.fills); len(left) > 0 {
			t.Errorf("the deadline at step %d left %v", k, left)
		}
	}
}

// A file over the per-file cap is skipped, listed, never read by the fill, and not in the command's files.
func TestFillEndToEndBigFileIsNotRead(t *testing.T) {
	limitSeam(t, &fillMaxFile, 1024)
	r := newE2ERepo(t, 3000, map[string]string{"big.bin": strings.Repeat("x", 2048)})
	var read []string
	limitSeam(t, &fillBlobSeam, func(p string) { read = append(read, p) })
	_, se := r.hs(0, r.learn(`test ! -e big.bin && test "$(cat a.txt)" = good`)...)
	if !slices.Contains(read, "a.txt") {
		t.Fatalf("positive control: the fills read %q, not a.txt", read)
	}
	if slices.Contains(read, "big.bin") {
		t.Errorf("a fill read big.bin, a file over the cap")
	}
	if !strings.Contains(se, "Skipped in the replay: 1 file over 50 MB · big.bin") {
		t.Errorf("big.bin is not listed after the replay's line:\n%s", se)
	}
}

// Over the size cap, SC002 comes before the temp folder: with TMPDIR a file, where not even root can make a folder, under the cap is SC015.
func TestFillEndToEndSizeCapBeforeTheTempFolder(t *testing.T) {
	r := newE2ERepo(t, 3000, map[string]string{"b.txt": strings.Repeat("b", 2048)})
	notDir := filepath.Join(r.fills, "file")
	putFile(t, notDir, "x")
	t.Setenv("TMPDIR", notDir)
	_, se := r.hs(1, r.learn(`test "$(cat a.txt)" = good`)...)
	if !strings.Contains(se, "The replay could not fill its files: the temp folder cannot be made: "+syscall.ENOTDIR.Error()) {
		t.Fatalf("positive control: under the cap, the fill does not try to make its folder:\n%s", se)
	}
	limitSeam(t, &fillMaxBytes, 1024)
	_, se = r.hs(3, "lessons", "verify", "L-001")
	if !strings.Contains(se, "Scarcheck does not replay this commit: more than 1 GB of files") || !strings.Contains(se, "SC002") {
		t.Errorf("over the cap: want SC002 before the temp folder:\n%s", se)
	}
}

// --- 14: time ---

// Check 14: times a 1 GB fill in 20 files and a 200 000 one-byte-file fill; it writes about 2.5 GB, so it is opt-in.
func TestFillTiming(t *testing.T) {
	if os.Getenv("SCAR_FILL_TIMING") != "1" {
		t.Skip("set SCAR_FILL_TIMING=1 to time the fills of check 14 (needs 3 GB free)")
	}
	tmpdir := t.TempDir()
	if free, _, _, err := freeSpace(tmpdir); err != nil || free < 3<<30 {
		t.Skipf("%d MB free under %s (%v); the timing needs 3 GB", free>>20, tmpdir, err)
	}
	t.Setenv("TMPDIR", tmpdir)
	fx := newFixture(t)
	repo := filepath.Join(t.TempDir(), "r")
	fx.repo(repo, map[string]string{"seed": "seed\n"})
	fx.git(repo, "config", "core.looseCompression", "1")
	defer os.RemoveAll(repo)
	commit := func(tree string) string {
		return fx.git(repo, "commit-tree", fx.gitStdin(repo, tree, "mktree"), "-m", "c")
	}

	var tree strings.Builder
	for i := range 20 {
		cmd := fx.cmd(repo, "hash-object", "-w", "--stdin")
		cmd.Stdin = strings.NewReader(timingText(i, fillMaxFile))
		sha, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&tree, "100644 blob %s\tf%02d.bin\n", strings.TrimSpace(string(sha)), i)
	}
	timeFill(t, repo, commit(tree.String()), "1 GB in 20 files", 20)

	tree.Reset()
	one := fx.gitStdin(repo, "x", "hash-object", "-w", "--stdin")
	for i := range fillMaxCount {
		fmt.Fprintf(&tree, "100644 blob %s\tf%06d\n", one, i)
	}
	timeFill(t, repo, commit(tree.String()), "200 000 one-byte files", fillMaxCount)
}

// timingText is n bytes from 16 letters, seeded by i: about as compressible as source code.
func timingText(i int, n int64) string {
	rng := rand.New(rand.NewPCG(uint64(i), 14))
	var b strings.Builder
	b.Grow(int(n))
	for b.Len() < int(n) {
		for v, j := rng.Uint64(), 0; j < 16 && b.Len() < int(n); j, v = j+1, v>>4 {
			b.WriteByte("abcdefghijklmnop"[v&15])
		}
	}
	return b.String()
}

// timeFill times fillTree of rev and the fill's done, and fails over 30 s for either.
func timeFill(t *testing.T, repo, rev, what string, files int) {
	t.Helper()
	start := time.Now()
	f, err := fillTree(repo, rev)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	ents, err := os.ReadDir(f.dir)
	if err != nil || len(ents) != files {
		t.Errorf("%s: %d entries in the fill (%v)", what, len(ents), err)
	}
	start = time.Now()
	f.done()
	removed := time.Since(start)
	t.Logf("check 14: %s: fill %.1f s, removal %.1f s", what, took.Seconds(), removed.Seconds())
	if took > 30*time.Second || removed > 30*time.Second {
		t.Errorf("%s: over 30 s", what)
	}
	if left := fillsIn(t, os.TempDir()); len(left) > 0 {
		t.Errorf("%s: done left %v", what, left)
	}
}
