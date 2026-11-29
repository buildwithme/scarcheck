package main

// Checks 4, 11 and the unit part of 10 of docs/specs/hands-off-p1c-no-checkout.md: environment, sweep, done, group, signals.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// fillsIn lists the scar-verify-* entries of dir.
func fillsIn(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "scar-verify-") {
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

// killGroupAtEnd kills pgid's group once the test ends, however it ends: these commands loop for ever, and on macOS outlive a killed scar.
func killGroupAtEnd(t *testing.T, pgid int) {
	t.Cleanup(func() {
		if pgid > 1 && groupAlive(pgid) { // kill(0) and kill(-1) would reach the test's own group or every process
			syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})
}

// addDone registers fn for the signal handler as makeTemp registers a fill's done.
func addDone(fn func()) {
	cancelReg.Lock()
	cancelReg.dones = append(cancelReg.dones, fn)
	cancelReg.Unlock()
}

// --- 4. The command's git and environment ---

func TestCommandEnvironment(t *testing.T) {
	environ := []string{"GIT_DIR=/r/.git", "GIT_CONFIG_COUNT=3", "KEEP=1", "LD_LIBRARY_PATH=:", "LD_PRELOAD=/x.so",
		"DYLD_INSERT_LIBRARIES=/x.dylib", "PATH=:/bin:bin:./x:~/bin:/usr/bin:", "PYTHONPATH=:", "NODE_PATH=node_modules",
		"PERL5LIB=/p:lib", "PERLLIB=.", "RUBYLIB=/r:lib", "LD_AUDIT=x", "DYLD_LIBRARY_PATH=/x", "CLASSPATH=:", "GCONV_PATH=g", "HOME=home", "XDG_CONFIG_HOME=.config",
		"XDG_DATA_HOME=/data", "NOT_A_PATH=a:b", "BASH_ENV=env.sh", "ENV=.shrc", "ZDOTDIR=.", "PYTHONUSERBASE=py", "PYTHONSTARTUP=",
		"TMPDIR=tmp", "GEM_HOME=~/gems", "GEM_PATH=/g:gems:", "BUNDLE_GEMFILE=Gemfile"}
	got := commandEnv(environ, nil)
	if want := environ[2:]; !slices.Equal(got, want) {
		t.Errorf("outside a fill: %q, want scar's environment without GIT_*", got)
	}
	f := &fill{tmp: "/t/scar-verify-1"}
	got = commandEnv(environ, f)
	want := []string{"KEEP=1", "PATH=/bin:/usr/bin", "PERL5LIB=/p", "RUBYLIB=/r", "XDG_DATA_HOME=/data", "NOT_A_PATH=a:b", "GEM_PATH=/g",
		"GIT_CEILING_DIRECTORIES=/t/scar-verify-1:/t", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.bareRepository", "GIT_CONFIG_VALUE_0=explicit"}
	if !slices.Equal(got, want) {
		t.Errorf("in a fill:\n%q\nwant\n%q", got, want)
	}
	// XDG_*_DIRS are lists, judged entry by entry; with no PATH left, sh would use its own default, which can end in ".".
	environ = []string{"PATH=bin:.", "XDG_CONFIG_DIRS=/etc/xdg:.config:", "XDG_DATA_DIRS=share", "HOME=/h", "BASH_ENV=/b", "TMPDIR=/tmp/x"}
	want = []string{"XDG_CONFIG_DIRS=/etc/xdg", "HOME=/h", "BASH_ENV=/b", "TMPDIR=/tmp/x", "PATH=/usr/bin:/bin",
		"GIT_CEILING_DIRECTORIES=/t/scar-verify-1:/t", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.bareRepository", "GIT_CONFIG_VALUE_0=explicit"}
	if got = commandEnv(environ, f); !slices.Equal(got, want) {
		t.Errorf("list variables in a fill:\n%q\nwant\n%q", got, want)
	}
	if got = commandEnv([]string{"KEEP=1"}, f); !slices.Contains(got, "PATH=/usr/bin:/bin") {
		t.Errorf("no PATH at all: %q, want PATH=/usr/bin:/bin", got)
	}
	// Any variable: one whose value or a ":" entry starts with "." or "~" goes whole, since cutting a value that is no list changes it; a flag that names a path is not one.
	environ = []string{"PATH=/bin", "CURL_HOME=.", "PYTHONHOME=../x", "KUBECONFIG=~/k", "SSL_CERT_DIR=/c:certs", "LUA_PATH=lua/?.lua",
		"NODE_OPTIONS=--require ./x", "ANY_HOME=..", "ANY_DIRS=/a:./b:e", "ANY_RC=./rc", "ANY_TILDE=~", "DOTS=..x", "EMPTY=",
		"CURL_RC=.curlrc", "VENV=.venv/bin", "CFG=/a:.config/x", "RUBYOPT=-I/opt/lib:./lib -rbundler/setup", "JAVA_TOOL_OPTIONS=-cp /a.jar:./b.jar -Dx=1",
		"RSYNC_DEST=host:./x", "BORG_REPO=user@host:~/backup", "NO_PROXY=.example.com", "no_proxy=.example.com,.corp", "DISPLAY=:0",
		"TZ=:Europe/Bucharest", "ANY_FILE=settings.ini"}
	want = []string{"PATH=/bin", "SSL_CERT_DIR=/c", "NODE_OPTIONS=--require ./x", "EMPTY=", "NO_PROXY=.example.com", "no_proxy=.example.com,.corp",
		"DISPLAY=:0", "TZ=:Europe/Bucharest", "ANY_FILE=settings.ini",
		"GIT_CEILING_DIRECTORIES=/t/scar-verify-1:/t", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.bareRepository", "GIT_CONFIG_VALUE_0=explicit"}
	if got = commandEnv(environ, f); !slices.Equal(got, want) {
		t.Errorf("relative values in a fill:\n%q\nwant\n%q", got, want)
	}
	// Lua's ";" lists and make's blank-split MAKEFILES lose their relative entries; Lua's ";;" (its default path) stays where it was.
	for v, want := range map[string]string{
		"LUA_PATH=/a/?.lua;./?.lua;;":         "LUA_PATH=/a/?.lua;;",
		"LUA_PATH=./?.lua;;":                  "LUA_PATH=;;",
		"LUA_PATH=;;/a/?.lua;?.lua":           "LUA_PATH=;;/a/?.lua",
		"LUA_CPATH=./?.so;/b/?.so":            "LUA_CPATH=/b/?.so",
		"LUA_PATH_5_4=/a/?.lua;lua/?.lua":     "LUA_PATH_5_4=/a/?.lua",
		"LUA_CPATH_5_1=?.so":                  "",
		"MAKEFILES=/a.mk\t./b.mk c.mk  /d.mk": "MAKEFILES=/a.mk /d.mk",
		"MAKEFILES=./b.mk":                    "",
	} {
		k, _, _ := strings.Cut(v, "=")
		got = commandEnv([]string{"PATH=/bin", v}, f)
		i := slices.IndexFunc(got, func(kv string) bool { return strings.HasPrefix(kv, k+"=") })
		if i < 0 && want != "" || i >= 0 && got[i] != want {
			t.Errorf("%s in a fill: %q, want %q", v, got, want)
		}
	}
	if got = commandEnv(environ, nil); !slices.Equal(got, environ) {
		t.Errorf("relative values outside a fill: %q, want them all", got)
	}
	// Each listed name is judged by its list, also for a relative value that starts at no "." or "~".
	for _, k := range []string{"CURL_HOME", "PHPRC", "AWS_CONFIG_FILE", "PIP_CONFIG_FILE", "SSL_CERT_FILE", "TERMINFO", "MAKEFILES", "JAVA_HOME", "CARGO_HOME", "LUA_PATH", "LUA_CPATH"} {
		if got = commandEnv([]string{"PATH=/bin", k + "=rel"}, f); slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(kv, k+"=") }) {
			t.Errorf("%s=rel reached the command: %q", k, got)
		}
	}
	for _, k := range []string{"PYTHONHOME", "KUBECONFIG", "SSL_CERT_DIR", "TERMINFO_DIRS", "LOCPATH", "NLSPATH"} {
		if got = commandEnv([]string{"PATH=/bin", k + "=/a:rel"}, f); !slices.Contains(got, k+"=/a") || slices.Contains(got, k+"=/a:rel") {
			t.Errorf("%s=/a:rel: %q, want %s=/a", k, got, k)
		}
	}
}

func TestCommandInAFillFindsNoRepo(t *testing.T) {
	fx := newFixture(t)
	scratch := t.TempDir()
	outer := filepath.Join(scratch, "outer")
	tmpdir := filepath.Join(outer, "tmp") // outer becomes a repo only once a fill passed checkTemp, which refuses one around TMPDIR
	if err := os.MkdirAll(tmpdir, 0o755); err != nil {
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
		fx.git(outer, "init", "-q")
		defer os.RemoveAll(filepath.Join(outer, ".git"))
		fx.git(outer, "config", "x.y", "outer")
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

	// git compares the ceiling with its working folder in the disk's letter case, so the ceiling must hold the kernel's path, not TMPDIR as typed.
	t.Run("ceiling with TMPDIR typed in another case", func(t *testing.T) {
		typed := filepath.Join(scratch, "OUTER", "TMP")
		a, err1 := os.Stat(tmpdir)
		b, err2 := os.Stat(typed)
		if err1 != nil || err2 != nil || !os.SameFile(a, b) {
			t.Skipf("the temp disk is case-sensitive (%v, %v): %s names no folder here", err1, err2, typed)
		}
		t.Setenv("TMPDIR", typed)
		f := newTestFill(t)
		fx.git(outer, "init", "-q")
		defer os.RemoveAll(filepath.Join(outer, ".git"))
		fx.git(outer, "config", "x.y", "outer")
		made := filepath.Join(typed, filepath.Base(f.tmp))
		if got := plain(f.dir, "GIT_CEILING_DIRECTORIES="+made+":"+typed); got != "outer" {
			t.Fatalf("positive control: with the ceiling on the typed path %s, plain git in the fill reads %q, want outer", made, got)
		}
		if got := run(f, "git config --get x.y > '"+out+"'"); got != "" {
			t.Errorf("TMPDIR typed as %s: the command's git read %q from the repo around it", typed, got)
		}
		if got := run(f, "cd .. && git config --get x.y > '"+out+"'"); got != "" {
			t.Errorf("TMPDIR typed as %s: from <tmp>, the command's git read %q from the repo around it", typed, got)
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

	t.Run("GIT_DIR of scar", func(t *testing.T) {
		f := newTestFill(t)
		other := filepath.Join(scratch, "other")
		fx.repo(other, map[string]string{"b": "b\n"})
		t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
		ok, _, err := runCommand("git rev-parse --git-dir", f.dir, time.Minute, f)
		if ok || err != nil {
			t.Errorf("git rev-parse --git-dir under scar's GIT_DIR: ok %v, err %v; want a failing command", ok, err)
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

	t.Run("LD_LIBRARY_PATH", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("glibc's loader reads an empty LD_LIBRARY_PATH entry as the current folder; Linux only")
		}
		cc, err := exec.LookPath("cc")
		if err != nil {
			t.Skip("no C compiler (cc) on PATH to build the library")
		}
		f := newTestFill(t)
		good, src := t.TempDir(), t.TempDir()
		build := func(args ...string) {
			t.Helper()
			if out, err := exec.Command(cc, args...).CombinedOutput(); err != nil {
				t.Fatalf("cc %v: %v %s", args, err, out)
			}
		}
		putFile(t, filepath.Join(src, "lib.c"), "int hs_f(void) { return 0; }\n")
		putFile(t, filepath.Join(src, "mark.c"), "#include <stdio.h>\n__attribute__((constructor)) static void mark(void) { FILE *f = fopen(\""+marker+"\", \"w\"); if (f) fclose(f); }\nint hs_f(void) { return 0; }\n")
		putFile(t, filepath.Join(src, "prog.c"), "int hs_f(void);\nint main(void) { return hs_f(); }\n")
		build("-shared", "-fPIC", "-o", filepath.Join(good, "libhsx.so"), filepath.Join(src, "lib.c"))
		build("-shared", "-fPIC", "-o", filepath.Join(f.dir, "libhsx.so"), filepath.Join(src, "mark.c")) // the commit's copy
		prog := filepath.Join(src, "prog")
		build("-o", prog, filepath.Join(src, "prog.c"), "-L"+good, "-lhsx") // no rpath: only LD_LIBRARY_PATH finds the library
		t.Setenv("LD_LIBRARY_PATH", ":"+good)
		control := exec.Command(prog)
		control.Dir = f.dir
		os.Remove(marker)
		if err := control.Run(); err != nil || !fileExists(marker) {
			t.Fatalf("positive control: LD_LIBRARY_PATH=:%s did not load the fill's library (%v)", good, err)
		}
		os.Remove(marker)
		runCommand("'"+prog+"'", f.dir, time.Minute, f)
		if fileExists(marker) {
			t.Error("LD_LIBRARY_PATH=: loaded the commit's library into the command")
		}
	})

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

// --- 10, the parts below the scar command ---

func TestRunCommandOutputGroupAndSignals(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	other := t.TempDir()
	scratch := t.TempDir()
	for _, c := range []struct {
		name string
		dir  string
		f    *fill
	}{{"scar check", other, nil}, {"a fill", f.dir, f}} {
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
		ok, msg, err = runCommand("hs-no-such-cmd-x", c.dir, time.Minute, c.f)
		if ok || msg != "" || !errors.Is(err, errCantRun) || !strings.Contains(err.Error(), "command not found") {
			t.Errorf("%s: a command not found: ok %v, msg %q, err %v; want an error, never a failing check", c.name, ok, msg, err)
		}
		for _, k := range []struct {
			name string
			sig  syscall.Signal
		}{{"KILL", syscall.SIGKILL}, {"TERM", syscall.SIGTERM}, {"HUP", syscall.SIGHUP}, {"INT", syscall.SIGINT}, {"QUIT", syscall.SIGQUIT},
			{"PIPE", syscall.SIGPIPE}, {"USR1", syscall.SIGUSR1}} { // from outside: an OOM kill, earlyoom, a terminal, a kill
			if signal.Ignored(k.sig) {
				t.Logf("%s: SIG%s is ignored here, as under nohup, so sh cannot die of it: row skipped", c.name, k.name)
				continue
			}
			ok, msg, err = runCommand("ulimit -c 0; kill -"+k.name+" $$", c.dir, time.Minute, c.f)
			if ok || msg != "" || !errors.Is(err, errCantRun) || !strings.Contains(err.Error(), "was stopped by a signal ("+k.sig.String()+")") {
				t.Errorf("%s: a command killed by SIG%s: ok %v, msg %q, err %v; want an error, never a failing check", c.name, k.name, ok, msg, err)
			}
		}
		for _, k := range []struct {
			name string
			sig  syscall.Signal
		}{{"SEGV", syscall.SIGSEGV}, {"BUS", syscall.SIGBUS}, {"ILL", syscall.SIGILL}, {"FPE", syscall.SIGFPE}, {"TRAP", syscall.SIGTRAP},
			{"SYS", syscall.SIGSYS}, {"ABRT", syscall.SIGABRT}} { // sh dies of what kills the command it execs last
			crash := "ulimit -c 0; kill -" + k.name + " $$"
			ok, msg, err = runCommand(crash, c.dir, time.Minute, c.f)
			if want := fmt.Sprintf("%s was killed by %s", crash, k.sig); ok || msg != want || err != nil {
				t.Errorf("%s: a command that crashed: ok %v, msg %q, err %v; want the failing check %q", c.name, ok, msg, err, want)
			}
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
	for _, dir := range []string{"", "wt"} { // "" runs in scar's own folder
		g := *f
		g.dir = dir
		ok, _, err = runCommand("touch '"+marker+"'", dir, time.Minute, &g)
		if ok || !errors.Is(err, errCantRun) || fileExists(marker) {
			t.Errorf("a fill whose folder is %q: ok %v, err %v; want refused, never run", dir, ok, err)
		}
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
	}{{"locked", 0}, {"readonly", 0o500}, {"noread", 0o300}, {"nosearch", 0o600}, {"readonlynosearch", 0o400}} {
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
		putFile(t, filepath.Join(wt, "ro", "f"), "x\n") // 0500 and uchg: its flags must go before its mode
		// read but no search, and a flag: its flags are cleared on the open folder, where a lookup of "." fails
		putFile(t, filepath.Join(wt, "nosearchuchg", "f"), "x\n")
		putFile(t, filepath.Join(wt, "readonlynosearchuchg", "f"), "x\n")
		putFile(t, filepath.Join(wt, "nosearchuappnd", "f"), "x\n")
		if err := os.Symlink("uchg", filepath.Join(wt, "uchglink")); err != nil {
			t.Fatal(err)
		}
		// A socket refuses every open; bound by a relative name, since a socket's path holds at most 104 bytes.
		t.Chdir(wt)
		sock, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err == nil {
			err = syscall.Bind(sock, &syscall.SockaddrUnix{Name: "uchgsock"})
			syscall.Close(sock)
		}
		if err != nil {
			t.Fatal(err)
		}
		os.Chmod(filepath.Join(wt, "lockedfile"), 0)
		os.Chmod(filepath.Join(wt, "both"), 0)
		os.Chmod(filepath.Join(wt, "ro"), 0o500)
		os.Chmod(filepath.Join(wt, "nosearchuchg"), 0o600)
		os.Chmod(filepath.Join(wt, "readonlynosearchuchg"), 0o400)
		os.Chmod(filepath.Join(wt, "nosearchuappnd"), 0o600)
		for _, args := range [][]string{{"uchg", "uchg"}, {"uappnd", "uappnd"}, {"uchg", "lockedfile"}, {"uchg", "both"}, {"uchg", "uchgdir"}, {"uchg", "ro"},
			{"-h", "uchg", "uchglink"}, {"uchg", "uchgsock"}, {"uchg", "nosearchuchg"}, {"uchg", "readonlynosearchuchg"}, {"uappnd", "nosearchuappnd"},
			{"uchg", "."}} {
			cmd := exec.Command("chflags", args...)
			cmd.Dir = wt
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("chflags %v: %v %s", args, err, out)
			}
		}
		for _, n := range []string{"uchglink", "uchgsock"} {
			if err := os.Remove(filepath.Join(wt, n)); err == nil {
				t.Fatalf("positive control: %s was removed without clearing its flags", n)
			}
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
		t.Error("done kept scar's copy of the lock open")
	}
}

// --- 11. Sweep ---

func TestSweepRemovesOnlyFillsNothingHolds(t *testing.T) {
	base := t.TempDir()
	tmpdir := filepath.Join(base, "t[1]") // the glob of TMPDIR/scar-verify-* matches base/t1/scar-verify-x
	trap := filepath.Join(base, "t1", "scar-verify-x")
	putFile(t, filepath.Join(trap, "f"), "f\n")
	if err := os.Mkdir(tmpdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmpdir)
	in := func(n string) string { return filepath.Join(tmpdir, n) }
	putFile(t, in("scar-verify-nolock/wt/f"), "f\n")
	putFile(t, in("scar-verify-free/lock"), "")
	putFile(t, in("scar-verify-free/wt/f"), "f\n")
	putFile(t, in("scar-verify-held/lock"), "")
	putFile(t, in("scar-verify-file"), "")
	// A link to a free lock beside it: only O_NOFOLLOW keeps the sweep from taking that lock through the link.
	putFile(t, in("scar-verify-lnlock/wt/f"), "f\n")
	putFile(t, in("scar-verify-lnlock/free"), "")
	if err := os.Symlink("free", in("scar-verify-lnlock/lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(in("scar-verify-dirlock/lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(in("scar-verify-fifo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(in("scar-verify-fifo/lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	putFile(t, in("plain/f"), "f\n") // an old unlocked folder inside TMPDIR, reached through a link
	if err := os.Symlink("plain", in("scar-verify-inlink")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "target")
	putFile(t, filepath.Join(target, "f"), "f\n")
	if err := os.Symlink(target, in("scar-verify-link")); err != nil {
		t.Fatal(err)
	}
	// A helper process holds the lock, as a command left running after scar died does: shared, as scar and the command take it.
	lock, err := os.OpenFile(in("scar-verify-held/lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	helper := exec.Command("sleep", "300")
	helper.ExtraFiles = []*os.File{lock}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	t.Cleanup(func() { helper.Process.Kill(); helper.Wait() })

	all := []string{"scar-verify-dirlock", "scar-verify-fifo", "scar-verify-file", "scar-verify-free", "scar-verify-held", "scar-verify-inlink", "scar-verify-link", "scar-verify-lnlock", "scar-verify-nolock"}
	old := fillAge
	var passed []string // fills that passed every sweep rule
	t.Cleanup(func() { fillAge = old; sweepSeam = nil })
	sweepSeam = func(name string) { passed = append(passed, name) }
	fillAge = time.Hour
	sweepWithin(t, in("scar-verify-fifo/lock"))
	if got := fillsIn(t, tmpdir); !slices.Equal(got, all) {
		t.Errorf("a sweep of fills younger than the age left %v, want all of %v", got, all)
	}
	fillAge = 0
	sweepWithin(t, in("scar-verify-fifo/lock"))
	if got, want := fillsIn(t, tmpdir), []string{"scar-verify-dirlock", "scar-verify-fifo", "scar-verify-file", "scar-verify-held", "scar-verify-inlink", "scar-verify-link", "scar-verify-lnlock"}; !slices.Equal(got, want) {
		t.Errorf("after the sweep: %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(target, "f")); err != nil {
		t.Errorf("the sweep went through the link scar-verify-link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(trap, "f")); err != nil {
		t.Errorf("the sweep removed a folder outside TMPDIR that a glob would match: %v", err)
	}
	helper.Process.Kill()
	helper.Wait()
	sweepWithin(t, in("scar-verify-fifo/lock"))
	if got, want := fillsIn(t, tmpdir), []string{"scar-verify-dirlock", "scar-verify-fifo", "scar-verify-file", "scar-verify-inlink", "scar-verify-link", "scar-verify-lnlock"}; !slices.Equal(got, want) {
		t.Errorf("after the helper ended: %v, want %v", got, want)
	}
	if !fileExists(in("plain/f")) {
		t.Error("the sweep followed scar-verify-inlink into the folder it names")
	}
	if slices.Contains(passed, "scar-verify-inlink") || slices.Contains(passed, "scar-verify-link") {
		t.Errorf("a link passed the sweep's rules: %v", passed)
	}
	if !slices.Contains(passed, "scar-verify-free") {
		t.Errorf("positive control: scar-verify-free did not pass the sweep's rules: %v", passed)
	}
}

// A dead fill whose command took rights away from its lock (chmod 400, chflags uchg or uappnd) or
// from the fill's own folder (chmod 000 .., chmod 600 ..) is still swept.
func TestSweepRemovesFillsTheCommandTookRightsFrom(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores the modes this test sets")
	}
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	in := func(n string) string { return filepath.Join(tmpdir, n) }
	locks := map[string]func(p string) error{"scar-verify-lock400": func(p string) error { return os.Chmod(p, 0o400) }}
	if runtime.GOOS == "darwin" {
		for _, fl := range []string{"uchg", "uappnd"} {
			locks["scar-verify-lock"+fl] = func(p string) error { return exec.Command("chflags", fl, p).Run() }
		}
	}
	for name, set := range locks {
		putFile(t, in(name+"/wt/f"), "f\n")
		putFile(t, in(name+"/lock"), "")
		if err := set(in(name + "/lock")); err != nil {
			t.Fatal(err)
		}
	}
	tops := map[string]os.FileMode{"scar-verify-top000": 0, "scar-verify-top600": 0o600}
	for name, mode := range tops {
		putFile(t, in(name+"/wt/f"), "f\n")
		putFile(t, in(name+"/lock"), "")
		if err := os.Chmod(in(name), mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		exec.Command("chflags", "-R", "nouchg,nouappnd", tmpdir).Run()
		exec.Command("chmod", "-R", "u+rwx", tmpdir).Run()
	})
	old := fillAge
	t.Cleanup(func() { fillAge = old })
	fillAge = 0
	sweepFills()
	if left := fillsIn(t, tmpdir); len(left) > 0 {
		t.Errorf("the sweep left %v", left)
	}
}

// sweepWithin runs a sweep that must not block on the FIFO at fifo; on a hang it opens the FIFO's other end to free the sweep.
func sweepWithin(t *testing.T, fifo string) {
	t.Helper()
	done := make(chan bool)
	go func() { sweepFills(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		<-done
		t.Fatal("the sweep blocked on a FIFO")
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
	// A command can set the modification time back, not the change time.
	fillAge = 10 * time.Minute
	fresh := t.TempDir()
	back := time.Now().Add(-time.Hour)
	if err := os.Chtimes(fresh, back, back); err != nil {
		t.Fatal(err)
	}
	if ffi, err := os.Lstat(fresh); err != nil || sweepable(ffi, time.Now()) {
		t.Errorf("a folder made now with its modification time an hour back is sweepable (%v)", err)
	}
}

// --- 10, signals: the test binary re-run as a child, as scar ---

// fillChild is the child side; each mode is named for the case its parent subtest checks.
func fillChild(t *testing.T, mode string) {
	out := os.Getenv("SCAR_FILL_OUT")
	switch mode {
	case "cancelled":
		childCancelled(out)
		return
	case "gitkilled", "batchkilled", "gitpending", "treekilled", "readkilled", "runpending", "nohupfill":
		childGitDied(t, mode)
		return
	case "unlock3": // a command that drops the lock it got as fd 3
		if syscall.Flock(3, syscall.LOCK_UN) != nil {
			os.Exit(4)
		}
		os.Exit(0)
	case "held": // the registry's mutex held, as makeTemp holds it across a disk call that hangs
		handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, false)
		cancelReg.Lock()
		os.WriteFile(out+"/ready", []byte("1\n"), 0o644)
		select {}
	case "errorafter": // a command that fails because of the cancel, while the handler is still busy
		commands["scar-test-cancel"] = func(g *Global, args []string) (any, *HSError) {
			addDone(func() { time.Sleep(300 * time.Millisecond) })
			syscall.Kill(os.Getpid(), syscall.SIGINT)
			for !cancelled() {
				time.Sleep(time.Millisecond)
			}
			return nil, fillMachine("the temp folder cannot be opened: an error", "Set TMPDIR to a folder you can write to")
		}
		os.Exit(run([]string{"scar-test-cancel"}, os.Stdout, os.Stderr))
	case "groupgone": // a registered cleanup must start only once the command's group is gone
		handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, false)
		lead := exec.Command("sleep", "300")
		lead.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := startCommand(lead); err != nil {
			panic(err)
		}
		member := exec.Command("sleep", "300")
		member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: lead.Process.Pid}
		if err := member.Start(); err != nil {
			panic(err)
		}
		pgid := lead.Process.Pid
		go lead.Wait()
		go func() { // the killed member stays in the group until this process reaps it
			for !cancelled() {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(300 * time.Millisecond)
			member.Wait()
		}()
		addDone(func() { os.WriteFile(out+"/alive", []byte(fmt.Sprintln(groupAlive(pgid))), 0o644) })
		syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {}
	case "lateexit": // run returns after a cancel that its own output raised, while the handler is still busy
		commands["scar-test-late"] = func(g *Global, args []string) (any, *HSError) {
			addDone(func() {
				if os.Getenv("SCAR_FILL_LATE") == "slow" { // a cleanup only a second signal ends
					os.WriteFile(out+"/ready", []byte("1\n"), 0o644)
					time.Sleep(10 * time.Minute)
				}
				time.Sleep(300 * time.Millisecond)
			})
			for !stdioBroken() {
				time.Sleep(time.Millisecond)
			}
			return map[string]string{"x": "y"}, nil
		}
		code := run([]string{"--json", "scar-test-late"}, os.Stdout, os.Stderr)
		afterCancel() // as main does
		os.Exit(code)
	case "registering": // a second signal while startCommand registers a group, the first signal's pass held up
		handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, false)
		writeMu.Lock() // the handler takes it before its kill pass
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		cancelReg.Lock() // as startCommand holds it across the start and the registration
		lead := exec.Command("sleep", "300")
		lead.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := lead.Start(); err != nil {
			panic(err)
		}
		os.WriteFile(out+"/pgid", []byte(fmt.Sprintln(lead.Process.Pid)), 0o644)
		<-term
		time.Sleep(50 * time.Millisecond) // the second signal's pass tries the mutex meanwhile
		cancelReg.groups[lead.Process.Pid] = true
		cancelReg.Unlock()
		select {}
	case "latewrite": // a write that starts while the handler waits for a writer that never stops
		handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, false)
		setWriting(true)
		os.WriteFile(out+"/ready", []byte("1\n"), 0o644)
		for !cancelled() {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		writeGlobalHook(out+"/late", "", []byte("x\n"), 0o644)
		select {}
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
	handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, os.Getenv("SCAR_FILL_HOOK") == "1")
	if mode == "pipe" {
		addDone(func() { time.Sleep(300 * time.Millisecond) }) // runs before the fill's done, so a pass cut short leaves the fill
	}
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
		w := os.Stdout
		if os.Getenv("SCAR_FILL_PIPE") == "stderr" {
			w = os.Stderr
		}
		go func() {
			for {
				fmt.Fprintln(w, "tick") // after the cancel, each write to the closed pipe raises another SIGPIPE
				time.Sleep(2 * time.Millisecond)
			}
		}()
	case "slowdone":
		addDone(func() { time.Sleep(10 * time.Minute) })
	case "orphan":
		command = "echo $$ > '" + out + "/pgid'; sleep 300 & echo $! > '" + out + "/pid'; wait"
	}
	runCommand(command, f.dir, 10*time.Minute, f)
	os.Exit(3) // the cancel must never let runCommand return
}

// childGitDied: git dies of a cancelling signal before the handler sets the flag, and fillTree
// waits for the cancel instead of returning, without run's own wait. gitkilled: the terminal's
// SIGINT (SIGQUIT with SCAR_FILL_SIG=QUIT) reaches ls-tree a moment before scar; batchkilled: the same for the batch reader.
// gitpending: scar has the SIGINT, its handler is held up, and the batch reader dies under the
// fill. treekilled, readkilled and runpending: the same outside a fill, where run waits for the
// handler: the replay's ls-tree, a grep check's batch reader, and a command that fails while the
// handler is held up. nohupfill: under nohup, a SIGHUP to the group in the reads, which scar and
// git ignore.
func childGitDied(t *testing.T, mode string) {
	fx := newFixture(t)
	dir := filepath.Join(t.TempDir(), "r")
	fx.repo(dir, map[string]string{"a": "a\n", "b": "b\n"})
	rev := fx.git(dir, "rev-parse", "HEAD")
	var batch *exec.Cmd
	sig := syscall.SIGINT
	if os.Getenv("SCAR_FILL_SIG") == "QUIT" { // the terminal's Ctrl-\ instead
		sig = syscall.SIGQUIT
	}
	gitStarted = func(c *exec.Cmd) {
		tree, read := slices.Contains(c.Args, "ls-tree"), slices.Contains(c.Args, "cat-file")
		switch {
		case tree && (mode == "gitkilled" || mode == "treekilled"), read && (mode == "batchkilled" || mode == "readkilled"):
			c.Process.Signal(sig)
			go func() {
				time.Sleep(300 * time.Millisecond)
				syscall.Kill(os.Getpid(), sig)
			}()
		case read:
			batch = c
		}
	}
	fillBlobSeam = func(path string) {
		switch {
		case mode == "gitpending" && path == "b":
			writeMu.Lock() // the handler takes it before it sets the flag
			syscall.Kill(os.Getpid(), syscall.SIGINT)
			time.Sleep(200 * time.Millisecond)
			batch.Process.Kill()
			go func() {
				time.Sleep(500 * time.Millisecond)
				writeMu.Unlock()
			}()
		case mode == "nohupfill" && path == "b": // the batch reader runs since a's read
			syscall.Kill(0, syscall.SIGHUP)
			time.Sleep(300 * time.Millisecond)
		}
	}
	if mode != "treekilled" && mode != "readkilled" && mode != "runpending" {
		handleInterrupt(&UI{out: os.Stdout, err: os.Stderr}, false)
		f, err := fillTree(dir, rev)
		if err != nil {
			fmt.Println("fillTree returned:", visible(err.Error()))
			os.Exit(3)
		}
		f.done()
		os.Exit(0)
	}
	commands["scar-test-git"] = func(g *Global, args []string) (any, *HSError) {
		var err error
		if mode == "runpending" {
			writeMu.Lock()
			go func() {
				time.Sleep(500 * time.Millisecond)
				writeMu.Unlock()
			}()
			syscall.Kill(os.Getpid(), syscall.SIGINT)
			time.Sleep(100 * time.Millisecond) // the signal reaches scar's channels
			err = errors.New("failed by the cancel")
		} else if tree, terr := commitTree(dir, rev); terr != nil {
			err = terr
		} else {
			_, err = tree.Read("a")
			tree.Close()
		}
		if err != nil {
			return nil, &HSError{Code: "SC002", Exit: 3, Message: visible(err.Error())}
		}
		return nil, nil
	}
	code := run([]string{"scar-test-git"}, os.Stdout, os.Stderr)
	afterCancel() // as main does
	os.Exit(code)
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
	dones, wait := cancelAll()
	wait()
	if waited := time.Since(start); waited < 300*time.Millisecond {
		report(fmt.Sprintf("cancelAll waited %v, not for the writer", waited))
	}
	if len(dones) != 1 || !cancelled() {
		report(fmt.Sprintf("after the cancel: %d dones, cancelled %v", len(dones), cancelled()))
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
	if ents, _ := filepath.Glob(filepath.Join(os.TempDir(), "scar-verify-*")); len(ents) != 1 {
		report(fmt.Sprintf("fills after the cancel: %v, want only the one made before it", ents))
	}
	setWriting(true) // a writer that never says it stopped
	_, wait = cancelAll()
	start = time.Now()
	waited := make(chan time.Duration, 1)
	go func() { wait(); waited <- time.Since(start) }()
	select {
	case d := <-waited:
		if d < 900*time.Millisecond || d > 10*time.Second {
			report(fmt.Sprintf("the wait for a writer that never stopped took %v, want about 1 s", d))
		}
	case <-time.After(30 * time.Second):
		report("the wait for a writer that never stopped did not end")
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
	cmd.Env = append(os.Environ(), "SCAR_FILL_CHILD="+mode, "SCAR_FILL_OUT="+out, "TMPDIR="+tmpdir)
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

// sigpipeRun closes the child's stdout or stderr while it writes there: the cancel kills the group, removes the fill, exits 130.
func sigpipeRun(t *testing.T, which string) {
	cmd, tmpdir, out := startChild(t, "pipe", "SCAR_FILL_PIPE="+which)
	var other strings.Builder
	var pipe io.ReadCloser
	var err error
	if which == "stderr" {
		cmd.Stdout = &other
		pipe, err = cmd.StderrPipe()
	} else {
		cmd.Stderr = &other
		pipe, err = cmd.StdoutPipe()
	}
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
	killGroupAtEnd(t, pgid)
	pipe.Close()
	if code := childExit(t, cmd); code != 130 {
		t.Errorf("a write to a closed %s: exit %d, want 130:\n%s", which, code, other.String())
	}
	if groupAlive(pgid) {
		syscall.Kill(-pgid, syscall.SIGKILL)
		t.Error("the command's group outlived the closed pipe")
	}
	if left := fillsIn(t, tmpdir); len(left) > 0 {
		t.Errorf("the closed pipe left %v", left)
	}
}

func TestSignalsCancelTheFill(t *testing.T) {
	if mode := os.Getenv("SCAR_FILL_CHILD"); mode != "" {
		fillChild(t, mode)
		return
	}
	cancelledRun := func(t *testing.T, sig syscall.Signal, hook bool, nohup bool) (string, int) {
		var extra []string
		if hook {
			extra = append(extra, "SCAR_FILL_HOOK=1")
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
		killGroupAtEnd(t, pgid)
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
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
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
		killGroupAtEnd(t, pgid)
		cmd.Process.Signal(syscall.SIGPIPE)
		time.Sleep(time.Second)
		if syscall.Kill(cmd.Process.Pid, 0) != nil || !groupAlive(pgid) || len(fillsIn(t, tmpdir)) != 1 {
			t.Errorf("a SIGPIPE while scar's output is open cancelled the run:\n%s", output.String())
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
			t.Errorf("a failed write to a dead git's stdin cancelled scar (%v):\n%s", err, b)
		}
	})

	for _, which := range []string{"stdout", "stderr"} {
		t.Run("SIGPIPE on "+which, func(t *testing.T) {
			sigpipeRun(t, which)
		})
	}

	t.Run("cleanup after the group is gone", func(t *testing.T) {
		cmd, _, out := startChild(t, "groupgone")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if code := childExit(t, cmd); code != 130 {
			t.Errorf("exit %d, want 130", code)
		}
		if got := readOut(t, out+"/alive"); got != "false" {
			t.Errorf("a registered cleanup started while the command's group was alive (%q)", got)
		}
	})

	t.Run("second signal", func(t *testing.T) {
		cmd, _, out := startChild(t, "slowdone")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := waitFile(t, out+"/pgid")
		killGroupAtEnd(t, pgid)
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

	// The second signal's channel is there before the first comes, so one sent right after it is never lost.
	t.Run("second signal right after the first", func(t *testing.T) {
		for range 3 {
			cmd, _, out := startChild(t, "slowdone")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pgid := waitFile(t, out+"/pgid")
			killGroupAtEnd(t, pgid)
			start := time.Now()
			cmd.Process.Signal(syscall.SIGINT)
			cmd.Process.Signal(syscall.SIGTERM)
			timer := time.AfterFunc(30*time.Second, func() { cmd.Process.Kill() })
			code := childExit(t, cmd)
			timer.Stop()
			if groupAlive(pgid) {
				syscall.Kill(-pgid, syscall.SIGKILL)
			}
			if code != 130 {
				t.Fatalf("SIGINT then SIGTERM at once, during a slow cleanup: exit %d after %v, want 130 at once", code, time.Since(start))
			}
		}
	})

	t.Run("second signal while the registry is held", func(t *testing.T) {
		cmd, _, out := startChild(t, "held")
		var output strings.Builder
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFile(t, out+"/ready")
		cmd.Process.Signal(syscall.SIGINT)
		time.Sleep(500 * time.Millisecond)
		cmd.Process.Signal(syscall.SIGTERM)
		if code := childExit(t, cmd); code != 130 {
			t.Errorf("a second signal while the registry's mutex is held: exit %d, want 130:\n%s", code, output.String())
		}
	})

	t.Run("an error after the cancel", func(t *testing.T) {
		cmd, _, _ := startChild(t, "errorafter")
		b, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != 130 || string(b) != "Cancelled. Nothing was written.\n" {
			t.Errorf("a command that failed after the cancel: exit %d, want 130 with only the cancel line:\n%s", code, b)
		}
	})

	t.Run("second signal while a group is registered", func(t *testing.T) {
		cmd, _, out := startChild(t, "registering")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := waitFile(t, out+"/pgid")
		t.Cleanup(func() { syscall.Kill(-pgid, syscall.SIGKILL) })
		cmd.Process.Signal(syscall.SIGINT)
		time.Sleep(500 * time.Millisecond)
		cmd.Process.Signal(syscall.SIGTERM)
		if code := childExit(t, cmd); code != 130 {
			t.Errorf("exit %d, want 130", code)
		}
		for end := time.Now().Add(10 * time.Second); groupAlive(pgid) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		if groupAlive(pgid) {
			t.Error("a second signal missed the group startCommand was registering")
		}
	})

	// After run returned, its stopSig has stopped and closed the handler's channel: the cancel still ends with 130.
	for _, c := range []struct {
		name, late string
		closeErr   bool
		want       string
	}{
		{"run returns after the cancel", "", false, "Cancelled. Nothing was written.\n"},
		{"run returns after the cancel, both outputs closed", "", true, ""},
		{"second signal after run returned", "slow", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd, _, out := startChild(t, "lateexit", "SCAR_FILL_LATE="+c.late)
			var stderr strings.Builder
			var errPipe io.ReadCloser
			var err error
			if c.closeErr {
				errPipe, err = cmd.StderrPipe()
			} else {
				cmd.Stderr = &stderr
			}
			if err != nil {
				t.Fatal(err)
			}
			pipe, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pipe.Close() // the JSON result then raises SIGPIPE after the command returned
			if errPipe != nil {
				errPipe.Close() // the cancel line then raises one too
			}
			if c.late == "slow" {
				waitFile(t, out+"/ready")
				cmd.Process.Signal(syscall.SIGTERM)
			}
			start := time.Now()
			if code := childExit(t, cmd); code != 130 || stderr.String() != c.want || time.Since(start) > time.Minute {
				t.Errorf("exit %d after %v, want 130 with %q:\n%s", code, time.Since(start), c.want, stderr.String())
			}
		})
	}

	t.Run("a write after the cancel", func(t *testing.T) {
		cmd, _, out := startChild(t, "latewrite")
		var output strings.Builder
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFile(t, out+"/ready")
		cmd.Process.Signal(syscall.SIGINT)
		if code := childExit(t, cmd); code != 130 || output.String() != "Cancelled. Nothing was written.\n" {
			t.Errorf("exit %d, want 130 with nothing written:\n%s", code, output.String())
		}
		if fileExists(out + "/late") {
			t.Error("a write that started during the handler's waits went through")
		}
	})

	t.Run("lock outlives a killed scar", func(t *testing.T) {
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
				t.Error("Linux: the command's own process outlived scar (no Pdeathsig)")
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

	for _, c := range []struct{ how, mode, sig string }{
		{"git killed by the terminal's SIGINT before scar", "gitkilled", ""},
		{"git killed by the terminal's SIGQUIT before scar", "gitkilled", "QUIT"},
		{"the batch reader killed by the terminal's SIGINT before scar", "batchkilled", ""},
		{"the batch reader dead while the handler is held up", "gitpending", ""},
		{"outside a fill, ls-tree killed by the terminal's SIGINT before scar", "treekilled", ""},
		{"outside a fill, ls-tree killed by the terminal's SIGQUIT before scar", "treekilled", "QUIT"},
		{"outside a fill, the batch reader killed by the terminal's SIGINT before scar", "readkilled", ""},
		{"outside a fill, a command failed while the handler is held up", "runpending", ""},
	} {
		t.Run(c.how, func(t *testing.T) {
			cmd, tmpdir, _ := startChild(t, c.mode, "SCAR_FILL_SIG="+c.sig)
			var output strings.Builder
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if code := childExit(t, cmd); code != 130 || output.String() != "Cancelled. Nothing was written.\n" {
				t.Errorf("exit %d, want 130 with only the cancel line:\n%s", code, output.String())
			}
			if left := fillsIn(t, tmpdir); len(left) > 0 {
				t.Errorf("the cancel left %v", left)
			}
		})
	}

	// Under nohup a SIGHUP to the whole group stays ignored by scar and by the git it started during a fill.
	t.Run("nohup, SIGHUP in the reads", func(t *testing.T) {
		p, err := exec.LookPath("nohup")
		if err != nil {
			t.Skip("no nohup")
		}
		cmd, tmpdir, _ := startChild(t, "nohupfill")
		cmd.Args = append([]string{p}, cmd.Args...)
		cmd.Path = p
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // the SIGHUP goes to the child's group only
		var output strings.Builder
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if code := childExit(t, cmd); code != 0 || output.String() != "" {
			t.Errorf("exit %d, want the fill to pass:\n%s", code, output.String())
		}
		if left := fillsIn(t, tmpdir); len(left) > 0 {
			t.Errorf("the fill left %v", left)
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

// --- the walk and the lock, against what a command can leave ---

func TestDoneLeavesAFIFOPutInPlaceOfAFolder(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	putFile(t, filepath.Join(f.dir, "sub", "f"), "f\n")
	sub, moved := filepath.Join(f.dir, "sub"), filepath.Join(t.TempDir(), "moved")
	t.Cleanup(func() { walkSeam = nil; os.RemoveAll(f.tmp) })
	// A writer waits on the FIFO: only an open of it by the walk lets the writer's own open return.
	opened := make(chan bool, 1)
	walkSeam = func(name string) {
		if name == "sub" { // after the walk's Lstat saw a folder, before it opens it
			walkSeam = nil
			os.Rename(sub, moved)
			syscall.Mkfifo(sub, 0o600)
			go func() {
				w, err := os.OpenFile(sub, os.O_WRONLY, 0)
				if err == nil {
					w.Close()
				}
				opened <- err == nil
			}()
			time.Sleep(200 * time.Millisecond) // the writer waits in its open
		}
	}
	returned := make(chan bool)
	go func() { f.done(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(time.Minute):
		if w, err := os.OpenFile(sub, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		<-returned
		t.Fatal("done blocked on a FIFO put in place of a folder")
	}
	select {
	case <-opened:
		t.Error("the walk opened the FIFO put in place of a folder")
	case <-time.After(500 * time.Millisecond):
		if r, err := os.OpenFile(sub, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil { // frees the writer
			<-opened
			r.Close()
		}
	}
	if fi, err := os.Lstat(sub); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
		t.Errorf("done did not leave the FIFO (%v)", err)
	}
}

// The walk judges a folder's search right by the folder it opened, not by its look before the open.
func TestDoneTakesTheModeOfTheOpenFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores the mode this test sets")
	}
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	d := filepath.Join(f.dir, "d")
	putFile(t, filepath.Join(d, "f"), "f\n")
	t.Cleanup(func() { walkSeam = nil; os.Chmod(d, 0o700); os.RemoveAll(f.tmp) })
	walkSeam = func(name string) {
		if name == "d" { // after the walk's Lstat saw 0755
			os.Chmod(d, 0o600)
		}
	}
	f.done()
	if _, err := os.Lstat(f.tmp); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("done left a folder made 0600 between its look and its open: %v", err)
	}
}

// fakeMount makes the folder at path and everything in it read as on another device, as a mount there would.
func fakeMount(t *testing.T, path string) {
	t.Helper()
	var under []fs.FileInfo
	err := filepath.Walk(path, func(p string, fi fs.FileInfo, err error) error {
		under = append(under, fi)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	real := statDev
	t.Cleanup(func() { statDev = real })
	statDev = func(fi fs.FileInfo) uint64 {
		for _, u := range under {
			if os.SameFile(fi, u) {
				return real(fi) + 1
			}
		}
		return real(fi)
	}
}

func TestCleanupLeavesMountsAndFoldersItDidNotMake(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	t.Run("done, a mount at the top", func(t *testing.T) {
		f := newTestFill(t)
		t.Cleanup(func() { os.RemoveAll(f.tmp) })
		fakeMount(t, f.tmp)
		f.done()
		if _, err := os.Lstat(f.dir); err != nil {
			t.Errorf("done crossed a mount at the top of the fill: %v", err)
		}
	})
	t.Run("done, a mount inside", func(t *testing.T) {
		f := newTestFill(t)
		t.Cleanup(func() { os.RemoveAll(f.tmp) })
		putFile(t, filepath.Join(f.dir, "mnt", "f"), "f\n")
		putFile(t, filepath.Join(f.dir, "other"), "o\n")
		fakeMount(t, filepath.Join(f.dir, "mnt"))
		f.done()
		if !fileExists(filepath.Join(f.dir, "mnt", "f")) || fileExists(filepath.Join(f.dir, "other")) {
			t.Error("done crossed a mount inside the fill, or left the rest")
		}
	})
	t.Run("sweep, a mount at the top", func(t *testing.T) {
		old := fillAge
		t.Cleanup(func() { fillAge = old })
		fillAge = 0
		top := filepath.Join(tmpdir, "scar-verify-mnt")
		putFile(t, filepath.Join(top, "wt", "f"), "f\n")
		t.Cleanup(func() { os.RemoveAll(top) })
		fakeMount(t, top)
		sweepFills()
		if !fileExists(filepath.Join(top, "wt", "f")) {
			t.Error("the sweep crossed a mount at the top of a fill")
		}
	})
	t.Run("done, a folder put in place of the one made", func(t *testing.T) {
		f := newTestFill(t)
		t.Cleanup(func() { os.RemoveAll(f.tmp); os.RemoveAll(f.tmp + ".moved") })
		if err := os.Rename(f.tmp, f.tmp+".moved"); err != nil {
			t.Fatal(err)
		}
		putFile(t, filepath.Join(f.tmp, "keep"), "keep\n")
		f.done()
		if !fileExists(filepath.Join(f.tmp, "keep")) {
			t.Error("done removed a folder that took the place of the one it made")
		}
	})
}

func TestSweepRemovesOnlyTheFolderItVetted(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	old := fillAge
	t.Cleanup(func() { fillAge = old; sweepSeam = nil })
	fillAge = 0
	top := filepath.Join(tmpdir, "scar-verify-x")
	putFile(t, filepath.Join(top, "wt", "f"), "f\n")
	moved := filepath.Join(t.TempDir(), "moved")
	sweepSeam = func(name string) {
		os.Rename(top, moved)
		putFile(t, filepath.Join(top, "keep"), "keep\n")
	}
	sweepFills()
	if !fileExists(filepath.Join(top, "keep")) {
		t.Error("the sweep removed a folder put in place of the one it vetted")
	}
}

func TestChmodDirNeverFollows(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	ofile := filepath.Join(outside, "f")
	putFile(t, ofile, "")
	os.Chmod(ofile, 0o640)
	os.Chmod(outside, 0o750)
	x := filepath.Join(dir, "x")
	putFile(t, filepath.Join(x, "f"), "")
	fi, err := os.Lstat(x)
	if err != nil {
		t.Fatal(err)
	}
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	mode := func(p string) os.FileMode {
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode().Perm()
	}
	os.Rename(x, filepath.Join(dir, "gone"))
	if err := os.Symlink(outside, x); err != nil {
		t.Fatal(err)
	}
	chmodDir(int(d.Fd()), "x", fi, 0o700)
	if m := mode(outside); m != 0o750 {
		t.Errorf("chmodDir followed a link to an outside folder: its mode is %v", m)
	}
	os.Remove(x)
	if err := os.Link(ofile, x); err != nil {
		t.Fatal(err)
	}
	chmodDir(int(d.Fd()), "x", fi, 0o700)
	if m := mode(ofile); m != 0o640 {
		t.Errorf("chmodDir changed an outside file through a hard link: its mode is %v", m)
	}
	os.Remove(x)
	os.Rename(filepath.Join(dir, "gone"), x)
	os.Chmod(x, 0)
	if err := chmodDir(int(d.Fd()), "x", fi, 0o700); err != nil || mode(x) != 0o700 {
		t.Errorf("positive control: chmodDir of the folder itself: %v, mode %v", err, mode(x))
	}
}

func TestClearFlagsKeepsOtherFlagsAndOutsideFiles(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS lets a user set uchg")
	}
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	outside := filepath.Join(t.TempDir(), "o")
	putFile(t, outside, "o\n")
	t.Cleanup(func() { exec.Command("chflags", "nouchg", outside).Run(); os.RemoveAll(f.tmp) })
	if err := os.Link(outside, filepath.Join(f.dir, "h")); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(f.dir, "kept"), "")
	for _, args := range [][]string{{"uchg,nodump", filepath.Join(f.dir, "kept")}, {"uchg", outside}} {
		if out, err := exec.Command("chflags", args...).CombinedOutput(); err != nil {
			t.Fatalf("chflags %v: %v %s", args, err, out)
		}
	}
	d, err := os.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := clearFlags(int(d.Fd()), "kept"); err != nil || fileFlags(t, filepath.Join(f.dir, "kept")) != 0x1 {
		t.Errorf("clearFlags of uchg,nodump: %v, flags %#x, want only nodump (0x1)", err, fileFlags(t, filepath.Join(f.dir, "kept")))
	}
	f.done()
	if fileFlags(t, outside)&0x2 == 0 {
		t.Error("done cleared uchg on a file outside the fill through a hard link")
	}
}

// fileFlags is the entry's own st_flags, a link's included.
func fileFlags(t *testing.T, p string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return reflect.ValueOf(st).FieldByName("Flags").Uint() // st_flags: only macOS's Stat_t has it
}

// A flag or mode change acts on the entry it checked, not on one a live process put in its place in between.
func TestFlagsAndModeChangeTheEntryChecked(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS clears flags, and its by-name fallback is what attrSeam sits in")
	}
	dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "o")
	chflags := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("chflags", args...).CombinedOutput(); err != nil {
			t.Fatalf("chflags %v: %v %s", args, err, out)
		}
	}
	t.Cleanup(func() { attrSeam = nil; exec.Command("chflags", "-R", "nouchg", dir, outside).Run() })
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// Between the check and the change: f moves, and f becomes a hard link of an outside file (the check saw one link).
	f, checked := filepath.Join(dir, "f"), filepath.Join(dir, "f.checked")
	putFile(t, f, "")
	putFile(t, outside, "")
	chflags("uchg", f)
	attrSeam = func(string) {
		attrSeam = nil
		chflags("nouchg", f)
		if err := os.Rename(f, checked); err != nil {
			t.Error(err)
		}
		chflags("uchg", checked)
		if err := os.Link(outside, f); err != nil {
			t.Error(err)
		}
		chflags("uchg", outside)
	}
	if err := clearFlags(int(d.Fd()), "f"); err != nil {
		t.Errorf("clearFlags: %v", err)
	}
	if fileFlags(t, outside)&0x2 == 0 {
		t.Error("clearFlags cleared uchg on an outside file put in place of the entry it checked")
	}
	if fileFlags(t, checked)&0x2 != 0 {
		t.Error("positive control: clearFlags left uchg on the entry it checked")
	}

	x, xchecked := filepath.Join(dir, "x"), filepath.Join(dir, "x.checked")
	if err := os.Mkdir(x, 0o500); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(x)
	if err != nil {
		t.Fatal(err)
	}
	attrSeam = func(string) {
		attrSeam = nil
		if err := os.Rename(x, xchecked); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(x, 0o500); err != nil {
			t.Error(err)
		}
	}
	if err := chmodDir(int(d.Fd()), "x", fi, 0o700); err != nil {
		t.Errorf("chmodDir: %v", err)
	}
	if m, err := os.Lstat(x); err != nil || m.Mode().Perm() != 0o500 {
		t.Errorf("chmodDir changed a folder put in place of the one it checked (%v)", err)
	}
	if m, err := os.Lstat(xchecked); err != nil || m.Mode().Perm() != 0o700 {
		t.Errorf("positive control: chmodDir did not change the folder it checked (%v)", err)
	}
}

// Every open of the lock is read-write: an NFSv4 client refuses a shared lock on a write-only file and an exclusive one on a read-only file.
func TestLockOpensReadWrite(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	rw := func(what string, fd int) {
		t.Helper()
		if _, err := syscall.Read(fd, make([]byte, 1)); err != nil {
			t.Errorf("%s: the lock is not open for reading: %v", what, err)
		}
		if _, err := syscall.Write(fd, nil); err != nil {
			t.Errorf("%s: the lock is not open for writing: %v", what, err)
		}
	}
	f := newTestFill(t)
	rw("makeTemp", int(f.lock.Fd()))
	l, err := commandLock(f)
	if err != nil {
		t.Fatal(err)
	}
	rw("commandLock", int(l.Fd()))
	l.Close()
	f.done()

	old := fillAge
	t.Cleanup(func() { fillAge = old; sweepSeam = nil })
	fillAge = 0
	lock := filepath.Join(tmpdir, "scar-verify-old", "lock")
	putFile(t, lock, "")
	var want syscall.Stat_t
	if err := syscall.Stat(lock, &want); err != nil {
		t.Fatal(err)
	}
	found := false
	sweepSeam = func(string) { // the sweep holds its own open of the lock here
		for fd := 3; fd < 4096; fd++ {
			var st syscall.Stat_t
			if syscall.Fstat(fd, &st) == nil && st.Dev == want.Dev && st.Ino == want.Ino {
				found = true
				rw("the sweep", fd)
			}
		}
	}
	sweepFills()
	if !found {
		t.Error("the sweep's open of the lock was not found")
	}
}

// The walk's root is the folder it opened, not a new lookup by name: a folder put in its place after the open keeps its files.
func TestDoneWalksTheFolderItOpened(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	sub, moved := filepath.Join(f.dir, "sub"), filepath.Join(f.dir, "moved")
	putFile(t, filepath.Join(sub, "f"), "f\n")
	t.Cleanup(func() { rootSeam = nil; os.RemoveAll(f.tmp) })
	rootSeam = func(name string) {
		if name == "sub" {
			rootSeam = nil
			if err := os.Rename(sub, moved); err != nil {
				t.Error(err)
			}
			putFile(t, filepath.Join(sub, "f"), "keep\n")
		}
	}
	f.done()
	if b, err := os.ReadFile(filepath.Join(sub, "f")); err != nil || string(b) != "keep\n" {
		t.Errorf("done removed the files of a folder put in place of the one it opened: %q %v", b, err)
	}
	if fileExists(filepath.Join(moved, "f")) {
		t.Error("positive control: done did not empty the folder it opened")
	}
}

func TestCommandHoldsItsOwnLock(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ok, msg, err := runCommand("SCAR_FILL_CHILD=unlock3 '"+exe+"' -test.run='^TestSignalsCancelTheFill$'", f.dir, time.Minute, f)
	if !ok || err != nil {
		t.Fatalf("the command that drops fd 3's lock: %s %v", msg, err)
	}
	l, err := os.Open(f.tmp + "/lock")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if syscall.Flock(int(l.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Error("the command dropped scar's own lock: a sweep could take the live fill")
	}
}

// A lock that cannot be passed on is the fill's SC015, never the Fix about a missing tool.
func TestCommandLockErrorIsTheFills(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	if err := os.Remove(f.tmp + "/lock"); err != nil {
		t.Fatal(err)
	}
	_, _, err := runCommand("true", f.dir, time.Minute, f)
	got := cantRunErr(&Lesson{ID: "L-001"}, err)
	want := &HSError{Code: "SC015", Exit: 1, Message: "The replay could not fill its files: the temp folder's lock cannot be passed to the command: no such file or directory",
		Why: "A replay writes the commit's files into a temp folder on this machine.", Fix: []string{"Set TMPDIR to a folder you can write to"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("a lock that cannot be passed on:\n%#v\nwant\n%#v", got, want)
	}
}

func TestEndCommandWaitsForTheGroup(t *testing.T) {
	lead := exec.Command("sleep", "300")
	lead.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := startCommand(lead); err != nil {
		t.Fatal(err)
	}
	member := exec.Command("sleep", "300")
	member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: lead.Process.Pid}
	if err := member.Start(); err != nil {
		endCommand(lead)
		lead.Wait()
		t.Fatal(err)
	}
	lead.Process.Kill()
	lead.Wait() // as runCommand's Wait: the leader is gone, its group is not
	// The member is this test's child, so once killed it stays in the group until the test reaps it.
	go func() { time.Sleep(200 * time.Millisecond); member.Wait() }()
	endCommand(lead)
	if groupAlive(lead.Process.Pid) {
		t.Error("endCommand returned while the command's group still had a process")
	}
}

func TestSignalRelayAndWait(t *testing.T) {
	ch := make(chan os.Signal, 1)
	notifyCancel(ch, nil)
	defer signal.Stop(ch)
	syscall.Kill(os.Getpid(), syscall.SIGWINCH)
	select {
	case s := <-ch:
		t.Errorf("an empty signal list relayed %v", s)
	case <-time.After(500 * time.Millisecond):
	}
	wait := make(chan os.Signal, 2)
	wait <- syscall.SIGPIPE
	wait <- syscall.SIGTERM
	if s := waitCancel(wait, false); s != syscall.SIGTERM || len(wait) != 0 {
		t.Errorf("the second pass returned %v, want it to skip a SIGPIPE and stop at SIGTERM", s)
	}
	close(wait)
	if s := waitCancel(wait, true); s != nil {
		t.Errorf("a closed channel reads as a cancel by %v", s)
	}
}

func TestDoneRunsOnce(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	f := newTestFill(t)
	var mu sync.Mutex
	opens := 0
	t.Cleanup(func() { walkSeam = nil })
	walkSeam = func(name string) {
		if strings.HasPrefix(name, "scar-verify-") {
			mu.Lock()
			opens++
			mu.Unlock()
			time.Sleep(200 * time.Millisecond) // the other call comes while this one walks
		}
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); f.done() }()
	}
	wg.Wait()
	if opens != 1 {
		t.Errorf("two calls of done at once walked the fill %d times, want 1", opens)
	}
	if _, err := os.Lstat(f.tmp); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("done left the fill: %v", err)
	}
}

func TestDoneNeverChangesTMPDIR(t *testing.T) {
	tmpdir := t.TempDir()
	t.Setenv("TMPDIR", tmpdir)
	f := newTestFill(t)
	if err := os.Chmod(tmpdir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(tmpdir, 0o755); os.RemoveAll(f.tmp) })
	f.done()
	fi, err := os.Stat(tmpdir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o555 {
		t.Errorf("done changed TMPDIR itself to %v", fi.Mode().Perm())
	}
}

// --- 10 through scar: SIGPIPE from head -1, and a command that crashes ---

// A closed output pipe cancels every time, never killing scar by SIGPIPE while its handler starts: scar lessons verify | head -1,
// 20 times, each exits 130 with the command's group and the fill gone and nothing saved.
func TestSIGPIPEFromHeadAlwaysCancels(t *testing.T) {
	r := newE2ERepo(t, 1000, nil)
	loop := "echo $$ > '" + r.out + "/pgid'; while :; do echo x >> f; done"
	r.hs(0, r.learn("if [ -e '"+r.out+"/loop' ]; then "+loop+"; fi; test \"$(cat a.txt)\" = good")...)
	putFile(t, r.out+"/loop", "")
	before := r.state(t)
	for i := range 20 {
		os.Remove(r.out + "/pgid")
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
		pgid := 0
		if got := readOut(t, r.out+"/pgid"); got != "" { // head can leave before the command starts
			pgid, _ = strconv.Atoi(got)
			killGroupAtEnd(t, pgid)
		}
		r.cancelledRun(t, code, "", before, pgid)
		if t.Failed() {
			t.Fatalf("run %d of 20, head -1 printed %q", i+1, first.String())
		}
	}
}

// A command that crashes is a failing check, not one that could not run: the lesson whose check
// crashes on the bad commit is verified, and scar check finds the repeat with the signal named.
func TestCrashingCommandFailsItsCheck(t *testing.T) {
	r := newE2ERepo(t, 3000, nil)
	_, se := r.hs(0, r.learn(`ulimit -c 0; test "$(cat a.txt)" = good || kill -SEGV $$`)...)
	if strings.Contains(se, "SC015") || strings.Contains(se, "draft") {
		t.Errorf("scar learn read the crash as a command that could not run:\n%s", se)
	}
	r.trust(t, "L-001")
	r.write("a.txt", "bad\n")
	out, se := r.hs(1, "check", "--all")
	if all := out + se; !strings.Contains(all, "was killed by "+syscall.SIGSEGV.String()) || strings.Contains(all, "No repeats") {
		t.Errorf("scar check of the bad a.txt did not report the crash as a finding:\n%s", all)
	}
}
