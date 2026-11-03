package main

// Checks 4, 11 and the unit part of 10 of docs/specs/hands-off-p1c-no-checkout.md: environment, sweep, done, group, signals.

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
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

// newTestFill makes a fill the way fillTree does up to its writes; the test writes the commit's files by hand.
func newTestFill(t *testing.T) *fill {
	t.Helper()
	f := &fill{made: map[string]bool{}}
	if err := makeTemp(f); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.done)
	if err := checkTemp(f, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

// fillsIn lists the hs-verify-* entries of dir.
func fillsIn(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "hs-verify-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// readOut is the file a command wrote, "" when it wrote none.
func readOut(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// waitFile waits for a command to write a line into p and returns it as a number.
func waitFile(t *testing.T, p string) int {
	t.Helper()
	for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(p); err == nil && strings.HasSuffix(string(b), "\n") {
			n, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatalf("%s holds %q", p, b)
			}
			return n
		}
	}
	t.Fatalf("nothing was written to %s", p)
	return 0
}

func groupAlive(pgid int) bool { return syscall.Kill(-pgid, 0) != syscall.ESRCH }

// --- 4. The command's git and environment ---

func TestCommandEnvironment(t *testing.T) {
	environ := []string{"GIT_DIR=/r/.git", "GIT_CONFIG_COUNT=3", "KEEP=1", "LD_LIBRARY_PATH=:", "LD_PRELOAD=/x.so",
		"DYLD_INSERT_LIBRARIES=/x.dylib", "PATH=:/bin:bin:./x:~/bin:/usr/bin:", "PYTHONPATH=:", "NODE_PATH=node_modules",
		"PERL5LIB=/p:lib", "PERLLIB=.", "RUBYLIB=/r", "CLASSPATH=:", "GCONV_PATH=g", "HOME=home", "XDG_CONFIG_HOME=.config",
		"XDG_DATA_HOME=/data", "NOT_A_PATH=a:b"}
	got := commandEnv(environ, nil)
	if want := environ[2:]; !slices.Equal(got, want) {
		t.Errorf("outside a fill: %q, want hs's environment without GIT_*", got)
	}
	f := &fill{tmp: "/t/hs-verify-1"}
	got = commandEnv(environ, f)
	want := []string{"KEEP=1", "PATH=/bin:/usr/bin", "PERL5LIB=/p", "RUBYLIB=/r", "XDG_DATA_HOME=/data", "NOT_A_PATH=a:b",
		"GIT_CEILING_DIRECTORIES=/t/hs-verify-1:/t", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.bareRepository", "GIT_CONFIG_VALUE_0=explicit"}
	if !slices.Equal(got, want) {
		t.Errorf("in a fill:\n%q\nwant\n%q", got, want)
	}
}

func TestCommandInAFillFindsNoRepo(t *testing.T) {
	fx := newFixture(t)
	scratch := t.TempDir()
	outer := filepath.Join(scratch, "outer")
	fx.repo(outer, map[string]string{"a": "a\n"})
	fx.git(outer, "config", "x.y", "outer")
	tmpdir := filepath.Join(outer, "tmp") // TMPDIR inside a repo
	if err := os.Mkdir(tmpdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmpdir)
	out := filepath.Join(scratch, "out")
	run := func(f *fill, command string) string {
		t.Helper()
		os.Remove(out)
		if _, _, err := runCommand(command, f.dir, time.Minute, f); err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		return readOut(t, out)
	}
	plain := func(dir string, env ...string) string {
		cmd := fx.cmd(dir, "config", "--get", "x.y")
		cmd.Env = append(cmd.Env, env...)
		b, _ := cmd.Output()
		return strings.TrimSpace(string(b))
	}

	t.Run("ceiling", func(t *testing.T) {
		f := newTestFill(t)
		if got := plain(f.dir); got != "outer" {
			t.Fatalf("positive control: plain git in the fill reads %q, want outer", got)
		}
		if got := run(f, "git config --get x.y > '"+out+"'"); got != "" {
			t.Errorf("the command's git read %q from the repo around TMPDIR", got)
		}
		if got := run(f, "cd .. && git config --get x.y > '"+out+"'"); got != "" {
			t.Errorf("from <tmp>, the command's git read %q from the repo around TMPDIR", got)
		}
	})

	t.Run("a repo in tmp above wt", func(t *testing.T) {
		f := newTestFill(t)
		fx.git(f.tmp, "init", "-q")
		fx.git(f.tmp, "config", "x.y", "tmp")
		if got := plain(f.dir); got != "tmp" {
			t.Fatalf("positive control: plain git in wt reads %q, want the value of the repo in tmp", got)
		}
		if got := run(f, "git config --get x.y > '"+out+"'"); got != "" {
			t.Errorf("the command's git looked above wt and read %q", got)
		}
	})

	t.Run("bare layout without the probe", func(t *testing.T) {
		f := newTestFill(t)
		putFile(t, filepath.Join(f.dir, "HEAD"), "ref: refs/heads/main\n")
		putFile(t, filepath.Join(f.dir, "objects", "x"), "")
		putFile(t, filepath.Join(f.dir, "refs", "heads", "main"), "")
		putFile(t, filepath.Join(f.dir, "config"), "[core]\n\tbare = true\n[x]\n\ty = commit\n")
		if got := plain(f.dir); got != "commit" {
			t.Fatalf("positive control: plain git in the fill reads %q, want the commit's value", got)
		}
		if got := run(f, "git config --get x.y > '"+out+"'"); got != "" {
			t.Errorf("safe.bareRepository did not stop the command's git: it read %q", got)
		}
	})

	t.Run("relative XDG_CONFIG_HOME", func(t *testing.T) {
		f := newTestFill(t)
		putFile(t, filepath.Join(f.dir, ".config", "git", "config"), "[x]\n\ty = commit\n")
		t.Setenv("XDG_CONFIG_HOME", ".config")
		ceiling := "GIT_CEILING_DIRECTORIES=" + f.tmp
		control := exec.Command("git", "config", "--get", "x.y")
		control.Dir, control.Env = f.dir, append(commandEnv(os.Environ(), nil), ceiling)
		if b, _ := control.Output(); strings.TrimSpace(string(b)) != "commit" {
			t.Fatalf("positive control: git with the relative XDG_CONFIG_HOME reads %q, want the commit's value", b)
		}
		if got := run(f, "git config --get x.y > '"+out+"'"); got != "" {
			t.Errorf("a relative XDG_CONFIG_HOME reached the command: its git read %q", got)
		}
	})

	t.Run("GIT_DIR of hs", func(t *testing.T) {
		f := newTestFill(t)
		other := filepath.Join(scratch, "other")
		fx.repo(other, map[string]string{"b": "b\n"})
		t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
		ok, _, err := runCommand("git rev-parse --git-dir", f.dir, time.Minute, f)
		if ok || err != nil {
			t.Errorf("git rev-parse --git-dir under hs's GIT_DIR: ok %v, err %v; want a failing command", ok, err)
		}
		control := exec.Command("git", "rev-parse", "--git-dir")
		control.Dir = f.dir
		if err := control.Run(); err != nil {
			t.Fatalf("positive control: with GIT_DIR, git rev-parse fails: %v", err)
		}
	})

	marker := filepath.Join(scratch, "marker")
	for _, c := range []struct{ name, path, ls string }{
		{"empty PATH entry", ":" + os.Getenv("PATH"), "ls"},
		{"relative PATH entry", "./bin:" + os.Getenv("PATH"), "bin/ls"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newTestFill(t)
			writeScript(t, filepath.Join(f.dir, c.ls), "echo x > '"+marker+"'")
			t.Setenv("PATH", c.path)
			os.Remove(marker)
			if _, _, err := runCommand("ls", f.dir, time.Minute, f); err != nil {
				t.Fatal(err)
			}
			if readOut(t, marker) != "" {
				t.Errorf("PATH=%s ran the commit's %s", c.path, c.ls)
			}
		})
	}

	t.Run("PYTHONPATH", func(t *testing.T) {
		py, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("no python3 on PATH")
		}
		f := newTestFill(t)
		putFile(t, filepath.Join(f.dir, "json", "__init__.py"), "open('"+marker+"', 'w').write('x')\n")
		// python3 -m and -c put the current folder first on their own (an accepted limit), so the script lives outside the fill.
		script := filepath.Join(scratch, "s.py")
		putFile(t, script, "import json\n")
		t.Setenv("PYTHONPATH", ":")
		control := exec.Command(py, script)
		control.Dir = f.dir
		os.Remove(marker)
		if err := control.Run(); err != nil || readOut(t, marker) == "" {
			t.Fatalf("positive control: PYTHONPATH=: did not import the fill's json (%v)", err)
		}
		os.Remove(marker)
		if _, _, err := runCommand("'"+py+"' '"+script+"'", f.dir, time.Minute, f); err != nil {
			t.Fatal(err)
		}
		if readOut(t, marker) != "" {
			t.Error("PYTHONPATH=: imported the commit's json module")
		}
	})
}

// --- 10, the parts below the hs command ---

func TestRunCommandOutputGroupAndSignals(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	other := t.TempDir()
	scratch := t.TempDir()
	for _, c := range []struct {
		name string
		dir  string
		f    *fill
	}{{"hs check", other, nil}, {"a fill", f.dir, f}} {
		ok, msg, err := runCommand("[ /dev/stdout -ef /dev/null ] && [ /dev/stderr -ef /dev/null ]", c.dir, time.Minute, c.f)
		if !ok || err != nil {
			t.Errorf("%s: the command's output is not /dev/null: %s %v", c.name, msg, err)
		}
		pidFile := filepath.Join(scratch, c.name+".pid")
		ok, msg, err = runCommand("sleep 300 & echo $! > '"+pidFile+"'; exit 0", c.dir, time.Minute, c.f)
		if !ok || err != nil {
			t.Fatalf("%s: %s %v", c.name, msg, err)
		}
		if pid := waitFile(t, pidFile); syscall.Kill(pid, 0) != syscall.ESRCH {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("%s: the command's background sleep outlived it", c.name)
		}
		ok, msg, err = runCommand("kill -9 $$", c.dir, time.Minute, c.f)
		if ok || msg != "" || !errors.Is(err, errCantRun) {
			t.Errorf("%s: a command killed by a signal: ok %v, msg %q, err %v; want an error, never a failing check", c.name, ok, msg, err)
		}
		pidFile = filepath.Join(scratch, c.name+".timeout")
		ok, _, err = runCommand("echo $$ > '"+pidFile+"'; sleep 300", c.dir, 2*time.Second, c.f)
		if ok || err == nil || !strings.Contains(err.Error(), "ran past") {
			t.Errorf("%s: a command past its timeout: ok %v, err %v", c.name, ok, err)
		}
		if pg := waitFile(t, pidFile); groupAlive(pg) {
			t.Errorf("%s: the timed-out command's group is alive", c.name)
		}
	}
	ok, _, err := runCommand("echo held >&3", f.dir, time.Minute, f)
	if b, _ := os.ReadFile(f.tmp + "/lock"); !ok || err != nil || string(b) != "held\n" {
		t.Errorf("a fill's command does not hold the lock as fd 3: %v, the lock holds %q", err, b)
	}
	marker := filepath.Join(scratch, "marker")
	ok, _, err = runCommand("touch '"+marker+"'", other, time.Minute, f)
	if ok || !errors.Is(err, errCantRun) || fileExists(marker) {
		t.Errorf("a fill's command in another folder: ok %v, err %v; want refused, never run", ok, err)
	}
	f.done()
	if left := fillsIn(t, os.TempDir()); len(left) > 0 {
		t.Errorf("done left %v", left)
	}
}

// done's walk removes what a command can leave that plain removal cannot, and never follows a link out.
func TestDoneRemovesWhatTheCommandLeft(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	f := newTestFill(t)
	outside := t.TempDir()
	putFile(t, filepath.Join(outside, "keep"), "keep\n")
	wt := f.dir
	if err := os.Symlink(outside, filepath.Join(wt, "out")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		name string
		mode os.FileMode
	}{{"locked", 0}, {"readonly", 0o500}, {"noread", 0o300}} {
		putFile(t, filepath.Join(wt, d.name, "in", "f"), "f\n")
		os.Chmod(filepath.Join(wt, d.name, "in"), d.mode)
		os.Chmod(filepath.Join(wt, d.name), d.mode)
	}
	if runtime.GOOS == "darwin" {
		putFile(t, filepath.Join(wt, "uchg"), "x\n")
		putFile(t, filepath.Join(wt, "uappnd"), "x\n")
		putFile(t, filepath.Join(wt, "lockedfile"), "x\n")
		putFile(t, filepath.Join(wt, "both", "f"), "x\n")
		putFile(t, filepath.Join(wt, "uchgdir", "f"), "x\n")
		if err := os.Symlink("uchg", filepath.Join(wt, "uchglink")); err != nil {
			t.Fatal(err)
		}
		os.Chmod(filepath.Join(wt, "lockedfile"), 0)
		os.Chmod(filepath.Join(wt, "both"), 0)
		for _, args := range [][]string{{"uchg", "uchg"}, {"uappnd", "uappnd"}, {"uchg", "lockedfile"}, {"uchg", "both"}, {"uchg", "uchgdir"},
			{"-h", "uchg", "uchglink"}, {"uchg", "."}} {
			cmd := exec.Command("chflags", args...)
			cmd.Dir = wt
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("chflags %v: %v %s", args, err, out)
			}
		}
		if err := os.Remove(filepath.Join(wt, "uchglink")); err == nil {
			t.Fatal("positive control: a uchg link was removed without clearing its flags")
		}
	}
	f.done()
	if _, err := os.Lstat(f.tmp); !errors.Is(err, fs.ErrNotExist) {
		exec.Command("chflags", "-R", "nouchg,nouappnd", f.tmp).Run()
		exec.Command("chmod", "-R", "u+rwx", f.tmp).Run()
		t.Errorf("done left tmp: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "keep")); err != nil || string(b) != "keep\n" {
		t.Errorf("done followed a link out of the fill: %q %v", b, err)
	}
	if _, err := f.lock.Stat(); err == nil {
		t.Error("done kept hs's copy of the lock open")
	}
}

// --- 11. Sweep ---

func TestSweepRemovesOnlyFillsNothingHolds(t *testing.T) {
	base := t.TempDir()
	tmpdir := filepath.Join(base, "t[1]") // the glob of TMPDIR/hs-verify-* matches base/t1/hs-verify-x
	trap := filepath.Join(base, "t1", "hs-verify-x")
	putFile(t, filepath.Join(trap, "f"), "f\n")
	if err := os.Mkdir(tmpdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmpdir)
	in := func(n string) string { return filepath.Join(tmpdir, n) }
	putFile(t, in("hs-verify-nolock/wt/f"), "f\n")
	putFile(t, in("hs-verify-free/lock"), "")
	putFile(t, in("hs-verify-free/wt/f"), "f\n")
	putFile(t, in("hs-verify-held/lock"), "")
	putFile(t, in("hs-verify-file"), "")
	putFile(t, in("hs-verify-lnlock/wt/f"), "f\n")
	putFile(t, filepath.Join(base, "freelock"), "")
	if err := os.Symlink(filepath.Join(base, "freelock"), in("hs-verify-lnlock/lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(in("hs-verify-dirlock/lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(in("hs-verify-fifo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(in("hs-verify-fifo/lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "target")
	putFile(t, filepath.Join(target, "f"), "f\n")
	if err := os.Symlink(target, in("hs-verify-link")); err != nil {
		t.Fatal(err)
	}
	// A helper process holds the lock, as a command left running after hs died does.
	lock, err := os.OpenFile(in("hs-verify-held/lock"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	helper := exec.Command("sleep", "300")
	helper.ExtraFiles = []*os.File{lock}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	t.Cleanup(func() { helper.Process.Kill(); helper.Wait() })

	all := []string{"hs-verify-dirlock", "hs-verify-fifo", "hs-verify-file", "hs-verify-free", "hs-verify-held", "hs-verify-link", "hs-verify-lnlock", "hs-verify-nolock"}
	old := fillAge
	t.Cleanup(func() { fillAge = old })
	fillAge = time.Hour
	sweepFills()
	if got := fillsIn(t, tmpdir); !slices.Equal(got, all) {
		t.Errorf("a sweep of fills younger than the age left %v, want all of %v", got, all)
	}
	fillAge = 0
	sweepFills()
	if got, want := fillsIn(t, tmpdir), []string{"hs-verify-dirlock", "hs-verify-fifo", "hs-verify-file", "hs-verify-held", "hs-verify-link", "hs-verify-lnlock"}; !slices.Equal(got, want) {
		t.Errorf("after the sweep: %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(target, "f")); err != nil {
		t.Errorf("the sweep went through the link hs-verify-link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(trap, "f")); err != nil {
		t.Errorf("the sweep removed a folder outside TMPDIR that a glob would match: %v", err)
	}
	helper.Process.Kill()
	helper.Wait()
	sweepFills()
	if got, want := fillsIn(t, tmpdir), []string{"hs-verify-dirlock", "hs-verify-fifo", "hs-verify-file", "hs-verify-link", "hs-verify-lnlock"}; !slices.Equal(got, want) {
		t.Errorf("after the helper ended: %v, want %v", got, want)
	}
}

// fakeOwner is a real folder's FileInfo with another owner.
type fakeOwner struct {
	fs.FileInfo
	st syscall.Stat_t
}

func (f fakeOwner) Sys() any { return &f.st }

func TestSweepOwnerRule(t *testing.T) {
	old := fillAge
	t.Cleanup(func() { fillAge = old })
	fillAge = 0
	fi, err := os.Lstat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Second)
	if !sweepable(fi, now) {
		t.Fatal("positive control: an old folder of this user is not sweepable")
	}
	fake := fakeOwner{FileInfo: fi, st: *fi.Sys().(*syscall.Stat_t)}
	fake.st.Uid++
	if sweepable(fake, now) {
		t.Error("a folder of another user is sweepable")
	}
	link := filepath.Join(t.TempDir(), "l")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if lfi, err := os.Lstat(link); err != nil || sweepable(lfi, now) {
		t.Errorf("a link to a folder is sweepable (%v)", err)
	}
	fillAge = time.Hour
	if sweepable(fi, now) {
		t.Error("a folder that changed under fillAge ago is sweepable")
	}
}

// --- 10, signals: the test binary re-run as a child, as hs ---

// fillChild is the child side; each mode is named for the case its parent subtest checks.
func fillChild(mode string) {
	out := os.Getenv("HS_FILL_OUT")
	if mode == "cancelled" {
		childCancelled(out)
		return
	}
	if mode == "gitpipe" {
		handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, false)
		git := exec.Command("true") // stands for a batch git that died
		in, err := git.StdinPipe()
		if err == nil {
			err = git.Start()
		}
		if err != nil {
			panic(err)
		}
		git.Process.Wait() // not git.Wait, which closes the pipe
		_, err = in.Write([]byte("0000\n"))
		time.Sleep(time.Second)
		fmt.Println("alive:", errors.Is(err, syscall.EPIPE))
		os.Exit(0)
	}
	handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, os.Getenv("HS_FILL_HOOK") == "1")
	f := &fill{made: map[string]bool{}}
	if err := makeTemp(f); err != nil {
		panic(err)
	}
	if err := checkTemp(f, nil); err != nil {
		panic(err)
	}
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		panic(err)
	}
	command := "echo $$ > '" + out + "/pgid'; while :; do echo x >> f; done"
	switch mode {
	case "pipe":
		go func() {
			for {
				fmt.Println("tick")
				time.Sleep(20 * time.Millisecond)
			}
		}()
	case "slowdone":
		onCancel(func() { time.Sleep(10 * time.Minute) })
	case "orphan":
		command = "echo $$ > '" + out + "/pgid'; sleep 300 & echo $! > '" + out + "/pid'; wait"
	}
	runCommand(command, f.dir, 10*time.Minute, f)
	os.Exit(3) // the cancel must never let runCommand return
}

func childCancelled(out string) {
	report := func(s string) { fmt.Println(s) }
	f := &fill{made: map[string]bool{}}
	if err := makeTemp(f); err != nil {
		panic(err)
	}
	setWriting(true)
	start := time.Now()
	go func() { time.Sleep(300 * time.Millisecond); writerStopped() }()
	dones := cancelAll()
	if waited := time.Since(start); waited < 300*time.Millisecond {
		report(fmt.Sprintf("cancelAll waited %v, not for the writer", waited))
	}
	if len(dones) != 1 || !cancelled() {
		report(fmt.Sprintf("after the cancel: %d dones, cancelled %v", len(dones), cancelled()))
	}
	if !onCancel(func() {}) {
		report("onCancel after the cancel did not say so")
	}
	ran := false
	removeOnCancel(func() { ran = true })
	if !ran {
		report("removeOnCancel after the cancel did not run the cleanup")
	}
	returned := make(chan string, 2)
	go func() {
		runCommand("touch '"+out+"/marker'", out, time.Minute, nil)
		returned <- "runCommand"
	}()
	go func() {
		makeTemp(&fill{})
		returned <- "makeTemp"
	}()
	select {
	case r := <-returned:
		report(r + " returned after the cancel")
	case <-time.After(time.Second):
	}
	if _, err := os.Lstat(out + "/marker"); err == nil {
		report("a command started after the cancel")
	}
	if ents, _ := filepath.Glob(filepath.Join(os.TempDir(), "hs-verify-*")); len(ents) != 1 {
		report(fmt.Sprintf("fills after the cancel: %v, want only the one made before it", ents))
	}
	report("done")
	os.Exit(0)
}

// startChild runs this test as a child in mode, with its own TMPDIR, and returns it with its output folder.
func startChild(t *testing.T, mode string, extra ...string) (*exec.Cmd, string, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tmpdir, out := t.TempDir(), t.TempDir()
	cmd := exec.Command(exe, "-test.run=^TestSignalsCancelTheFill$")
	cmd.Env = append(os.Environ(), "HS_FILL_CHILD="+mode, "HS_FILL_OUT="+out, "TMPDIR="+tmpdir)
	cmd.Env = append(cmd.Env, extra...)
	return cmd, tmpdir, out
}

func childExit(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	timer := time.AfterFunc(2*time.Minute, func() { cmd.Process.Kill() })
	defer timer.Stop()
	err := cmd.Wait()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode()
}

func TestSignalsCancelTheFill(t *testing.T) {
	if mode := os.Getenv("HS_FILL_CHILD"); mode != "" {
		fillChild(mode)
		return
	}
	cancelledRun := func(t *testing.T, sig syscall.Signal, hook bool, nohup bool) (string, int) {
		var extra []string
		if hook {
			extra = append(extra, "HS_FILL_HOOK=1")
		}
		cmd, tmpdir, out := startChild(t, "run", extra...)
		if nohup {
			p, err := exec.LookPath("nohup")
			if err != nil {
				t.Skip("no nohup")
			}
			cmd.Args = append([]string{p}, cmd.Args...)
			cmd.Path = p
		}
		var output strings.Builder
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := waitFile(t, out+"/pgid")
		if nohup {
			cmd.Process.Signal(syscall.SIGHUP)
			time.Sleep(time.Second)
			if syscall.Kill(cmd.Process.Pid, 0) != nil || !groupAlive(pgid) || len(fillsIn(t, tmpdir)) != 1 {
				t.Errorf("under nohup, SIGHUP cancelled the run:\n%s", output.String())
			}
		}
		cmd.Process.Signal(sig)
		code := childExit(t, cmd)
		if code != 130 {
			t.Errorf("exit %d, want 130:\n%s", code, output.String())
		}
		if groupAlive(pgid) {
			syscall.Kill(-pgid, syscall.SIGKILL)
			t.Error("the command's group outlived the cancel")
		}
		if left := fillsIn(t, tmpdir); len(left) > 0 {
			t.Errorf("the cancel left %v", left)
		}
		return output.String(), code
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			if out, _ := cancelledRun(t, sig, false, false); out != "Cancelled. Nothing was written.\n" {
				t.Errorf("the cancel printed %q", out)
			}
		})
	}
	t.Run("hook run", func(t *testing.T) {
		if out, _ := cancelledRun(t, syscall.SIGTERM, true, false); out != "" {
			t.Errorf("a hook run printed %q on SIGTERM", out)
		}
	})
	t.Run("nohup", func(t *testing.T) {
		cancelledRun(t, syscall.SIGTERM, false, true)
	})

	t.Run("SIGPIPE with the output open", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Go on macOS drops every SIGPIPE but the one it raises for a write to stdout or stderr")
		}
		cmd, tmpdir, out := startChild(t, "run")
		var output strings.Builder
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := waitFile(t, out+"/pgid")
		cmd.Process.Signal(syscall.SIGPIPE)
		time.Sleep(time.Second)
		if syscall.Kill(cmd.Process.Pid, 0) != nil || !groupAlive(pgid) || len(fillsIn(t, tmpdir)) != 1 {
			t.Errorf("a SIGPIPE while hs's output is open cancelled the run:\n%s", output.String())
		}
		cmd.Process.Signal(syscall.SIGTERM)
		if code := childExit(t, cmd); code != 130 {
			t.Errorf("exit %d, want 130:\n%s", code, output.String())
		}
	})

	t.Run("failed write to a child's stdin", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("only Linux delivers SIGPIPE for a pipe other than stdout and stderr")
		}
		cmd, _, _ := startChild(t, "gitpipe")
		b, err := cmd.CombinedOutput()
		if err != nil || string(b) != "alive: true\n" {
			t.Errorf("a failed write to a dead git's stdin cancelled hs (%v):\n%s", err, b)
		}
	})

	t.Run("SIGPIPE", func(t *testing.T) {
		cmd, tmpdir, out := startChild(t, "pipe")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		pipe, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(pipe).ReadString('\n'); line != "tick\n" {
			t.Fatalf("the child printed %q (%v)", line, err)
		}
		pgid := waitFile(t, out+"/pgid")
		pipe.Close()
		if code := childExit(t, cmd); code != 130 {
			t.Errorf("a write to a closed pipe: exit %d, want 130:\n%s", code, stderr.String())
		}
		if groupAlive(pgid) {
			syscall.Kill(-pgid, syscall.SIGKILL)
			t.Error("the command's group outlived the closed pipe")
		}
		if left := fillsIn(t, tmpdir); len(left) > 0 {
			t.Errorf("the closed pipe left %v", left)
		}
	})

	t.Run("second signal", func(t *testing.T) {
		cmd, _, out := startChild(t, "slowdone")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := waitFile(t, out+"/pgid")
		cmd.Process.Signal(syscall.SIGINT)
		for end := time.Now().Add(time.Minute); groupAlive(pgid) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		start := time.Now()
		cmd.Process.Signal(syscall.SIGINT)
		if code := childExit(t, cmd); code != 130 || time.Since(start) > time.Minute {
			t.Errorf("a second signal during a slow cleanup: exit %d after %v, want 130 at once", code, time.Since(start))
		}
	})

	t.Run("lock outlives a killed hs", func(t *testing.T) {
		cmd, tmpdir, out := startChild(t, "orphan")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := waitFile(t, out+"/pgid")
		pid := waitFile(t, out+"/pid")
		t.Cleanup(func() { syscall.Kill(-pgid, syscall.SIGKILL); syscall.Kill(pid, syscall.SIGKILL) })
		cmd.Process.Kill()
		childExit(t, cmd)
		if runtime.GOOS == "linux" {
			for end := time.Now().Add(30 * time.Second); syscall.Kill(pgid, 0) != syscall.ESRCH && time.Now().Before(end); {
				time.Sleep(20 * time.Millisecond)
			}
			if syscall.Kill(pgid, 0) != syscall.ESRCH {
				t.Error("Linux: the command's own process outlived hs (no Pdeathsig)")
			}
		}
		t.Setenv("TMPDIR", tmpdir)
		old := fillAge
		t.Cleanup(func() { fillAge = old })
		fillAge = 0
		sweepFills()
		if left := fillsIn(t, tmpdir); len(left) != 1 {
			t.Fatalf("a sweep while the helper lives left %v, want its fill kept", left)
		}
		syscall.Kill(-pgid, syscall.SIGKILL)
		syscall.Kill(pid, syscall.SIGKILL)
		for end := time.Now().Add(time.Minute); syscall.Kill(pid, 0) != syscall.ESRCH && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		sweepFills()
		if left := fillsIn(t, tmpdir); len(left) > 0 {
			t.Errorf("a sweep after the helper ended left %v", left)
		}
	})

	t.Run("after the cancel", func(t *testing.T) {
		cmd, _, _ := startChild(t, "cancelled")
		b, err := cmd.CombinedOutput()
		if err != nil || string(b) != "done\n" {
			t.Errorf("the registry after a cancel (%v):\n%s", err, b)
		}
	})
}
