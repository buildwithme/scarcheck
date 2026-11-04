package main

// The unit parts of checks 4 and 6 and the hooks part of check 9 of docs/specs/hands-off-p1d-repo-files.md:
// hs hooks, the agent hooks, the allowance log and the transcript read and write through the file layer.

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// hkRun runs hs in process in dir and gives its exit code and all it printed.
func hkRun(dir string, args ...string) (int, string) {
	var out, errb bytes.Buffer
	code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
	return code, out.String() + errb.String()
}

// hkTimed is hkRun that fails when hs is still running after d; a reader stuck on fifo is then let go.
func hkTimed(t *testing.T, d time.Duration, fifo, dir string, args ...string) (int, string) {
	t.Helper()
	type res struct {
		code int
		out  string
	}
	done := make(chan res, 1)
	go func() { c, o := hkRun(dir, args...); done <- res{c, o} }()
	select {
	case r := <-done:
		return r.code, r.out
	case <-time.After(d):
		t.Errorf("hs %v is still running after %v", args, d)
	}
	if fifo != "" {
		releaseFIFO(fifo)
		select {
		case r := <-done:
			return r.code, r.out
		case <-time.After(2 * time.Second):
		}
	}
	return -1, ""
}

// hkRow is the line of hs hooks status for name.
func hkRow(out, name string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, name+" ") {
			return l
		}
	}
	return ""
}

// hkNoCrash fails when a crash report was written anywhere under the test home.
func hkNoCrash(t *testing.T, home string) {
	t.Helper()
	filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), "crash-") {
			t.Errorf("a crash report was written: %s", p)
		}
		return nil
	})
}

// hkSocket binds a socket at p by its short name, from its folder: a full temp path is too long for a socket.
func hkSocket(t *testing.T, p string) {
	t.Helper()
	wd, _ := os.Getwd()
	if err := os.Chdir(filepath.Dir(p)); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Base(p))
	os.Chdir(wd)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false) // its relative name would be unlinked in the wrong folder
	t.Cleanup(func() { l.Close() })
}

func hkHook(event, cwd string, fields map[string]any) (int, string, string) {
	in := map[string]any{"session_id": "s", "cwd": cwd}
	for k, v := range fields {
		in[k] = v
	}
	b, _ := json.Marshal(in)
	var out, errb bytes.Buffer
	code := runHook("claude-code", event, bytes.NewReader(b), &out, &errb, false)
	return code, out.String(), errb.String()
}

// Check 4: a settings file hs cannot read hangs nothing, crashes nothing, and is named on its row.
func TestHooksSettingsCannotBeRead(t *testing.T) {
	kinds := []struct {
		name, reason string
		make         func(t *testing.T, p string)
	}{
		{"fifo", reasonNotRegular, mkfifo},
		{"socket", reasonNotRegular, hkSocket},
		{"mode-000", reasonOpen(syscall.EACCES), func(t *testing.T, p string) { putFile(t, p, "{}\n"); os.Chmod(p, 0) }},
		{"folder", "is a folder", func(t *testing.T, p string) { os.MkdirAll(p, 0o755) }},
	}
	for _, tg := range []struct{ agent, scope, rel string }{
		{"claude-code", "project", ".claude/settings.json"},
		{"claude-code", "local", ".claude/settings.local.json"},
		{"codex", "project", ".codex/hooks.json"},
	} {
		for _, k := range kinds {
			t.Run(tg.agent+" "+tg.scope+" "+k.name, func(t *testing.T) {
				if k.name == "mode-000" && os.Getuid() == 0 {
					t.Skip("root reads a mode-000 file")
				}
				tr := newTestRepo(t)
				tr.init("claude-code")
				p := filepath.Join(tr.root, tg.rel)
				os.MkdirAll(filepath.Dir(p), 0o755)
				k.make(t, p)
				before, _ := os.Lstat(p)
				fifo := ""
				if k.name == "fifo" {
					fifo = p
					// Positive control: a plain read waits on it. It runs in a child, killed at its
					// deadline, so a read that never ends cannot hang the suite.
					e2eWaits(t, 300*time.Millisecond, "cat of the FIFO", "cat", p)
				}
				code, o := hkTimed(t, 3*time.Second, fifo, tr.root, "hooks", "status")
				want := tg.rel + " cannot be read: " + k.reason
				if l := hkRow(o, tg.agent); code != 0 || !strings.Contains(l, " off ") || !strings.Contains(l, want) {
					t.Errorf("hooks status: exit %d, want 0 and %q on the %s row:\n%s", code, want, tg.agent, o)
				}
				code, o = hkTimed(t, 3*time.Second, fifo, tr.root, "hooks", "install", tg.agent, "--scope", tg.scope)
				want = tg.rel + " cannot be read, so it was not changed: " + k.reason
				if code != 1 || !strings.Contains(o, "HS041") || !strings.Contains(o, want) {
					t.Errorf("hooks install: exit %d, want 1 with HS041 and %q:\n%s", code, want, o)
				}
				if after, err := os.Lstat(p); err != nil || after.Mode() != before.Mode() {
					t.Errorf("install changed %s: %v, %v", tg.rel, after, err)
				}
				hkNoCrash(t, tr.home)
			})
		}
	}
}

// Check 4: a FIFO at the workflows folder, at a workflow or at the hooks folder hangs neither status nor install.
func TestHooksStatusFIFOs(t *testing.T) {
	for _, c := range []struct {
		name, fifo string
		files      map[string]string
		ci         bool
	}{
		{"workflows", ".github/workflows", nil, false},
		{"workflow", ".github/workflows/ci.yml", map[string]string{".github/workflows/other.yml": "run: hs check\n"}, true},
		{"hooks folder", ".git/hooks", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := newTestRepo(t)
			tr.init("claude-code")
			for n, s := range c.files {
				tr.write(n, s)
			}
			p := filepath.Join(tr.root, c.fifo)
			os.RemoveAll(p)
			os.MkdirAll(filepath.Dir(p), 0o755)
			mkfifo(t, p)
			code, o := hkTimed(t, 3*time.Second, p, tr.root, "hooks", "status")
			if l := hkRow(o, "ci"); code != 0 || strings.Contains(l, " on ") != c.ci {
				t.Errorf("hooks status: exit %d, want 0 with ci on %v:\n%s", code, c.ci, o)
			}
			if c.fifo == ".git/hooks" {
				if l := hkRow(o, "pre-commit"); !strings.Contains(l, " off ") {
					t.Errorf("hooks status: pre-commit is not off:\n%s", o)
				}
				code, o = hkTimed(t, 3*time.Second, p, tr.root, "hooks", "install", "pre-commit")
				if code != 0 || !strings.Contains(o, "pre-commit "+reasonOpen(syscall.ENOTDIR)+"; add `hs check --staged` to that hook yourself") {
					t.Errorf("hooks install pre-commit: exit %d, want 0 with the refusal line:\n%s", code, o)
				}
			}
			if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
				t.Errorf("the FIFO at %s was replaced: %v", c.fifo, err)
			}
			hkNoCrash(t, tr.home)
		})
	}
}

// Check 4: uninstall of a settings file it cannot read fails for that file, even when the file may hold Hindsight's hooks.
func TestHooksUninstallBigSettings(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	withHooks := func(pad int) string {
		root := newObj()
		root.set("pad", strNode(strings.Repeat("x", pad)))
		addOurs(root, "claude-code", "")
		return string(root.marshal())
	}
	p := filepath.Join(tr.root, ".claude", "settings.json")
	big := withHooks(maxSettings)
	putFile(t, p, big)
	code, o := hkRun(tr.root, "hooks", "uninstall", "claude-code")
	want := ".claude/settings.json cannot be read, so it was not changed: " + reasonOver(maxSettings)
	if code != 1 || !strings.Contains(o, "HS041") || !strings.Contains(o, want) {
		t.Errorf("uninstall of a settings file over 1 MB: exit %d, want 1 with HS041 and %q:\n%s", code, want, o)
	}
	if b, _ := os.ReadFile(p); string(b) != big {
		t.Error("uninstall changed the settings file over 1 MB")
	}
	hkNoCrash(t, tr.home)
	// Positive control: the same file under 1 MB loses its hooks.
	putFile(t, p, withHooks(1000))
	if code, o := hkRun(tr.root, "hooks", "uninstall", "claude-code"); code != 0 || strings.Contains(tr.read(".claude/settings.json"), "hs hook") {
		t.Errorf("positive control: uninstall under 1 MB: exit %d\n%s", code, o)
	}
}

// A settings file or .husky/pre-commit that links out of the repo, or by an absolute path, is HS020 and gets nothing.
func TestHooksSettingsLinks(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	outside := filepath.Join(filepath.Dir(tr.root), "outside.json")
	putFile(t, outside, "{}\n")
	link := filepath.Join(tr.root, ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(link), 0o755)
	symlink(t, "../../outside.json", link)
	if b, err := os.ReadFile(link); err != nil || string(b) != "{}\n" {
		t.Fatalf("positive control: the OS reads the outside file through the link: %q, %v", b, err)
	}
	code, o := hkRun(tr.root, "hooks", "install", "claude-code")
	if code != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, ".claude/settings.json links outside this repo") {
		t.Errorf("install through a link out: exit %d, want 1 with HS020:\n%s", code, o)
	}
	if _, o := hkRun(tr.root, "hooks", "status"); !strings.Contains(hkRow(o, "claude-code"), ".claude/settings.json cannot be read: "+reasonLeaves) {
		t.Errorf("hooks status does not name the link out:\n%s", o)
	}
	if b, _ := os.ReadFile(outside); string(b) != "{}\n" {
		t.Errorf("the outside file changed: %q", b)
	}
	os.Remove(link)
	tr.write("cfg.json", "{}\n")
	symlink(t, filepath.Join(tr.root, "cfg.json"), link) // inside the repo, by an absolute path
	code, o = hkRun(tr.root, "hooks", "install", "claude-code")
	if code != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, ".claude/settings.json cannot be read: "+reasonAbsLink) {
		t.Errorf("install through an absolute link: exit %d, want 1 with HS020:\n%s", code, o)
	}
	if tr.read("cfg.json") != "{}\n" {
		t.Error("install wrote through the absolute link")
	}
	husky := filepath.Join(tr.root, ".husky", "pre-commit")
	os.MkdirAll(filepath.Dir(husky), 0o755)
	symlink(t, "../../outside.json", husky)
	code, o = hkRun(tr.root, "hooks", "install", "pre-commit")
	if code != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, ".husky/pre-commit links outside this repo") {
		t.Errorf("husky install through a link out: exit %d, want 1 with HS020:\n%s", code, o)
	}
	if b, _ := os.ReadFile(outside); string(b) != "{}\n" {
		t.Errorf("the outside file changed: %q", b)
	}
	hkNoCrash(t, tr.home)
}

// A folder on the hooks path that is a link is named, and nothing is written through it.
func TestHooksPathFolderLinkNamed(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	os.MkdirAll(filepath.Join(tr.root, "scripts", "hooks"), 0o755)
	symlink(t, "scripts/hooks", filepath.Join(tr.root, ".githooks"))
	tr.git("config", "core.hooksPath", ".githooks")
	if d, _, _, err := hooksFolder(tr.root); err != nil || !strings.HasSuffix(d, "/scripts/hooks") {
		t.Fatalf("positive control: hooksFolder accepts the in-repo link: %q, %v", d, err)
	}
	code, o := hkRun(tr.root, "hooks", "install", "pre-commit")
	if code != 0 || !strings.Contains(o, ".githooks is a link; add `hs check --staged` to that hook yourself") || strings.Contains(o, "scripts/hooks/pre-commit is a link") {
		t.Errorf("install with .githooks a link: exit %d, want 0 naming .githooks:\n%s", code, o)
	}
	if fileExists(filepath.Join(tr.root, "scripts", "hooks", "pre-commit")) {
		t.Error("a hook was written through the .githooks link")
	}
}

// A workflow that links out of the repo does not count as one that runs hs check.
func TestHooksStatusWorkflowLinkOut(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	outside := filepath.Join(filepath.Dir(tr.root), "ci.yml")
	putFile(t, outside, "run: hs check\n")
	wf := filepath.Join(tr.root, ".github", "workflows", "ci.yml")
	os.MkdirAll(filepath.Dir(wf), 0o755)
	symlink(t, "../../../ci.yml", wf)
	if b, _ := os.ReadFile(wf); !strings.Contains(string(b), "hs check") {
		t.Fatal("positive control: the OS reads the workflow through the link")
	}
	if _, o := hkRun(tr.root, "hooks", "status"); !strings.Contains(hkRow(o, "ci"), " off ") {
		t.Errorf("a workflow linked out of the repo counts:\n%s", o)
	}
	os.Remove(wf)
	putFile(t, wf, "run: hs check\n")
	if _, o := hkRun(tr.root, "hooks", "status"); !strings.Contains(hkRow(o, "ci"), " on ") {
		t.Errorf("positive control: a workflow in the repo does not count:\n%s", o)
	}
}

// blockRepo is a repo with a verified lesson that blocks npm i, and a valid grant for it in session s.
func blockRepo(t *testing.T) (*testRepo, *Repo, allowance) {
	t.Helper()
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use pnpm.\nscope: repo\nstatus: verified\nchecks:\n  - block-command: '^npm i'\n")
	r := tr.repo()
	key := allowKey()
	if len(key) != 32 {
		t.Fatal("no allow key")
	}
	g := allowance{Lesson: "L-001", Session: "s", At: time.Now().UTC(), Reason: "legacy"}
	g.MAC = g.sign(key)
	if err := r.withAllowances(func(add func(allowance)) { add(g) }); err != nil {
		t.Fatal(err)
	}
	return tr, r, g
}

// lockLogFile holds flock on p from an open file of its own, as a second hook would.
func lockLogFile(t *testing.T, p string) *os.File {
	t.Helper()
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return f
}

// Check 6: while another process holds the allowance log, a grant is neither used nor recorded, and no hook waits on it.
func TestAllowanceLogLockedUsesNoGrant(t *testing.T) {
	tr, _, _ := blockRepo(t)
	log := filepath.Join(tr.root, ".hindsight", "state", "allowances.jsonl")
	before, _ := os.ReadFile(log)
	holder := lockLogFile(t, log)
	npm := map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": "npm i left-pad"}}
	start := time.Now()
	done := make(chan int, 1)
	go func() { code, _, _ := hkHook("pre-tool-use", tr.root, npm); done <- code }()
	select {
	case code := <-done:
		if el := time.Since(start); code != 2 || el > 2*time.Second {
			t.Errorf("pre-tool-use with the log locked: exit %d after %v, want 2 within 2 s", code, el)
		}
	case <-time.After(3 * time.Second):
		t.Error("pre-tool-use with the log locked is still waiting after 3 s")
		syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
		<-done
	}
	_, out, _ := hkHook("user-prompt-submit", tr.root, map[string]any{"prompt": "hs:allow L-001 another one"})
	if !strings.Contains(out, "could not record hs:allow L-001") {
		t.Errorf("user-prompt-submit with the log locked:\n%s", out)
	}
	if after, _ := os.ReadFile(log); !bytes.Equal(after, before) {
		t.Errorf("the locked log changed:\n%s", after)
	}
	// Positive control: with the lock free, the same grant lets the command through.
	syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
	if code, _, se := hkHook("pre-tool-use", tr.root, npm); code != 0 {
		t.Errorf("positive control: pre-tool-use with the grant and the log free: exit %d\n%s", code, se)
	}
}

// Check 6: the records are those of the file withAllowances opened and locked, not of what is at the path when it reads.
func TestAllowanceLogReadsTheLockedFile(t *testing.T) {
	tr, r, g := blockRepo(t)
	log := filepath.Join(tr.root, ".hindsight", "state", "allowances.jsonl")
	holder := lockLogFile(t, log)
	type res struct {
		reason string
		ok     bool
	}
	done := make(chan res, 1)
	opened := make(chan struct{})
	var once sync.Once
	repoLogSeam = func(string) { once.Do(func() { close(opened) }) }
	t.Cleanup(func() { repoLogSeam = nil })
	go func() {
		reason, ok := (&hookCtx{r: r, in: hookInput{SessionID: "s"}}).takeAllowance("L-001")
		done <- res{reason, ok}
	}()
	select {
	case <-opened: // it has opened the log and waits for the lock
	case <-time.After(2 * time.Second):
		t.Fatal("takeAllowance did not open the log within 2 s")
	}
	putFile(t, log+".new", "")
	os.Chmod(log+".new", 0o600)
	if err := os.Rename(log+".new", log); err != nil {
		t.Fatal(err)
	}
	syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
	if got := <-done; !got.ok || got.reason != "legacy" {
		t.Errorf("takeAllowance after the path changed: %+v, want the grant of the file it locked", got)
	}
	locked, _ := io.ReadAll(io.NewSectionReader(holder, 0, 1<<20))
	if !strings.Contains(string(locked), `"used":"`+g.MAC+`"`) {
		t.Errorf("the use was not recorded in the locked file:\n%s", locked)
	}
	if b, _ := os.ReadFile(log); len(b) != 0 {
		t.Errorf("the file now at the path got a record:\n%s", b)
	}
}

// Check 9: touchesState and the edit guard fold names as a disk that ignores letter case does.
func TestStateNamesFoldAsTheDisk(t *testing.T) {
	folded := []string{".HINDSIGHT/STATE/x", ".hindſight/state/x", ".hindsight/ﬆate/x", ".hind\u200csight/state/x"}
	for _, n := range folded {
		if !touchesState("cat " + n) {
			t.Errorf("touchesState(cat %s) = false", n)
		}
	}
	if touchesState("cat .hındsight/state/x") || touchesState("ls .hindsight/lessons") {
		t.Error("touchesState folds a dotless i, or sees state in lessons")
	}
	// Positive control: strings.ToLower leaves the long s and the ligature apart.
	if strings.Contains(strings.ToLower(".hindſight/ﬆate/x"), ".hindsight/state") {
		t.Fatal("positive control: strings.ToLower folds ſ or ﬆ")
	}
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, n := range folded {
		in, _ := json.Marshal(map[string]string{"file_path": n, "content": "x"})
		if code, se := preToolUse(tr, "Write", string(in)); code != 2 || !strings.Contains(se, ".hindsight/state") {
			t.Errorf("a Write to %s: exit %d, want 2 with the state message:\n%s", n, code, se)
		}
	}
	if code, se := preToolUse(tr, "Write", `{"file_path":"docs/x.md","content":"x"}`); code != 0 {
		t.Errorf("a Write to docs/x.md: exit %d\n%s", code, se)
	}
	for _, n := range folded {
		if !lockedFile(filepath.Join(tr.root, n)) {
			t.Errorf("lockedFile(%s) = false", n)
		}
	}
	if lockedFile(filepath.Join(tr.root, ".hindsight/lessons/L-1.md")) {
		t.Error("lockedFile takes a lesson for state")
	}
}

// Post-tool-use reads an edited file where the tool named it: a link put there after the edit is not followed.
func TestPostToolUseReadsWhereTheToolNamed(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: No lines.\nscope: repo\nstatus: verified\nchecks:\n  - grep: '.+'\n")
	tr.write(".env", "SECRET=hunter2\n")
	tr.write("leak.js", "let a = 1\n")
	write := map[string]any{"tool_name": "Write", "tool_input": map[string]string{"file_path": filepath.Join(tr.root, "leak.js")}}
	// Positive control: the edit gets its feedback, the repo named through its unresolved path.
	if code, _, se := hkHook("post-tool-use", tr.root, write); code != 2 || !strings.Contains(se, "leak.js:1") {
		t.Fatalf("positive control: post-tool-use of leak.js: exit %d\n%s", code, se)
	}
	os.Remove(filepath.Join(tr.root, "leak.js"))
	symlink(t, ".env", filepath.Join(tr.root, "leak.js"))
	if b, _ := os.ReadFile(filepath.Join(tr.root, "leak.js")); !strings.Contains(string(b), "hunter2") {
		t.Fatal("positive control: the OS reads .env through leak.js")
	}
	if code, out, se := hkHook("post-tool-use", tr.root, write); code != 0 || strings.Contains(out+se, "hunter2") {
		t.Errorf("post-tool-use of leak.js -> .env: exit %d, want 0 and nothing from .env:\n%s%s", code, out, se)
	}
}

// findHindsightRoot: a candidate that is refused (a link, a FIFO) ends the walk there; a missing one goes on up.
func TestFindHindsightRootStopsAtARefusal(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	in := func(p string) string { return filepath.Join(base, p) }
	putFile(t, in(".hindsight/config.toml"), "version = 1\n")
	for _, d := range []string{"a/b", "x/y", "z/y"} {
		os.MkdirAll(in(d), 0o755)
	}
	symlink(t, "../nowhere", in("x/.hindsight"))
	mkfifo(t, in("z/.hindsight"))
	for start, want := range map[string]string{"a/b": base, "x/y": in("x"), "z/y": in("z")} {
		if got := findHindsightRoot(in(start)); got != want {
			t.Errorf("findHindsightRoot(%s) = %q, want %q", start, got, want)
		}
	}
	// Positive control: by path, x and z have no config, so a walk by path goes on up to base.
	if fileExists(in("x/.hindsight/config.toml")) || fileExists(in("z/.hindsight/config.toml")) {
		t.Fatal("positive control: x or z has a config by path")
	}
}

// A config hs cannot use stops a hook with one line on stderr and exit 0.
func TestHookConfigErrorSaysSo(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write(".hindsight/config.toml", "version = [\n")
	code, out, se := hkHook("pre-tool-use", tr.root, map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": "ls"}})
	if code != 0 || out != "" || strings.Count(se, "\n") != 1 || !strings.Contains(se, "(HS030), so this hook checked nothing") {
		t.Errorf("pre-tool-use with a broken config: exit %d, want 0 and one HS030 line:\n%s%s", code, out, se)
	}
}

// A hook warns about no refused state file, also inside a typed command; a typed command's own read warns once.
func TestHookRunsWarnNothing(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use pnpm.\nscope: repo\nstatus: verified\nchecks:\n  - block-command: '^npm i'\n")
	tr.write("docs/s.json", `{"blocked":["L-001"]}`)
	sess := filepath.Join(tr.root, ".hindsight", "state", "sessions", "s.json")
	os.MkdirAll(filepath.Dir(sess), 0o700)
	symlink(t, "../../../docs/s.json", sess)
	if b, _ := os.ReadFile(sess); !strings.Contains(string(b), "L-001") {
		t.Fatal("positive control: the OS reads the session through the link")
	}
	var warned []string
	old := refusedWarn
	refusedWarn = func(rel, reason string) { warned = append(warned, rel+" "+reason) }
	t.Cleanup(func() { refusedWarn = old })
	if s := (&hookCtx{r: tr.repo(), in: hookInput{SessionID: "s"}}).loadSession(); len(s.Blocked) != 0 {
		t.Errorf("a linked session was read: %+v", s)
	}
	if want := ".hindsight/state/sessions/s.json " + reasonHSLink; len(warned) != 1 || warned[0] != want {
		t.Errorf("a typed command's read of a linked session warned %q, want one %q", warned, want)
	}
	code, _, se := hkHook("pre-tool-use", tr.root, map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": "npm i x"}})
	if code != 2 || !strings.Contains(se, "Hindsight blocked this command") || len(warned) != 1 {
		t.Errorf("pre-tool-use: exit %d, warned %q; want 2, the first block's text and no new warning:\n%s", code, warned, se)
	}
	if refusedWarn == nil {
		t.Error("runHook did not restore refusedWarn")
	}
	if tr.read("docs/s.json") != `{"blocked":["L-001"]}` {
		t.Error("the session was written through the link")
	}
}

// The transcript is read line by line: a line over 16 MB is skipped and the offset moves past it,
// so it does not stop every later stop hook of the session; a partial one at the end waits.
func TestTranscriptLongLineIsSkipped(t *testing.T) {
	first := `{"type":"user","message":{"role":"user","content":"first"}}` + "\n"
	long := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", maxTranscriptLine) + `"}}` + "\n"
	last := `{"type":"user","message":{"role":"user","content":"last"}}` + "\n"
	p := writeFile(t, "s.jsonl", first+long+last)
	ch, err := parseTranscript(p, 0, 0)
	if err != nil || len(ch.turns) != 2 || ch.turns[0].Text != "first" || ch.turns[1].Text != "last" || ch.offset != int64(len(first+long+last)) {
		t.Errorf("a transcript with a line over 16 MB: %+v turns, offset %d, %v; want first and last, offset %d", ch.turns, ch.offset, err, len(first+long+last))
	}
	p = writeFile(t, "u.jsonl", first+strings.TrimSuffix(long, "\n"))
	if ch, err := parseTranscript(p, 0, 0); err != nil || len(ch.turns) != 1 || ch.offset != int64(len(first)) {
		t.Errorf("a transcript ending in a partial line over 16 MB: %d turns, offset %d, %v; want first only, offset %d", len(ch.turns), ch.offset, err, len(first))
	}
	// Positive control: under the limit the same transcript reads to its end.
	short := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}}` + "\n"
	p = writeFile(t, "t.jsonl", first+short+last)
	if ch, err := parseTranscript(p, 0, 0); err != nil || len(ch.turns) != 3 || ch.offset != int64(len(first+short+last)) {
		t.Errorf("positive control: a 1 MB line: %d turns, offset %d, %v", len(ch.turns), ch.offset, err)
	}
}

// Post-tool-use follows no link an agent can make on the way to the top: a folder swapped for a
// link after the edit, in the repo or outside it, gives no feedback, so .env's lines never show.
func TestPostToolUseFollowsNoFolderLink(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: No lines.\nscope: repo\nstatus: verified\nchecks:\n  - grep: '.+'\n")
	tr.write(".env", "SECRET=hunter2\n")
	tr.write("sub/.env", "let a = 1\n")
	write := func(p string) map[string]any {
		return map[string]any{"tool_name": "Write", "tool_input": map[string]string{"file_path": p}}
	}
	// Positive control: before the swap the edit gets its feedback.
	if code, _, se := hkHook("post-tool-use", tr.root, write("sub/.env")); code != 2 || !strings.Contains(se, "sub/.env:1") {
		t.Fatalf("positive control: post-tool-use of sub/.env: exit %d\n%s", code, se)
	}
	sub := filepath.Join(tr.root, "sub")
	if err := os.Rename(sub, sub+"2"); err != nil {
		t.Fatal(err)
	}
	symlink(t, ".", sub)
	outside := filepath.Join(filepath.Dir(tr.root), "x")
	putFile(t, filepath.Join(outside, ".env"), "let a = 1\n")
	os.RemoveAll(outside)
	symlink(t, tr.root, outside)
	for _, p := range []string{"sub/.env", filepath.Join(outside, ".env")} {
		at := p
		if !filepath.IsAbs(p) {
			at = filepath.Join(tr.root, p)
		}
		if b, _ := os.ReadFile(at); !strings.Contains(string(b), "hunter2") {
			t.Fatalf("positive control: the OS reads .env through %s", p)
		}
		if code, out, se := hkHook("post-tool-use", tr.root, write(p)); code != 0 || strings.Contains(out+se, "hunter2") {
			t.Errorf("post-tool-use of %s through a folder link: exit %d, want 0 and nothing from .env:\n%s%s", p, code, out, se)
		}
	}
}

// namedRel reads no folder of a deep tool path one by one: 1000 parts take well under the hook's 5 s.
func TestNamedRelDeepPathIsQuick(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	h := &hookCtx{r: tr.repo(), in: hookInput{Cwd: realPath(tr.root)}}
	deep := strings.Repeat("/a", 1000) + "/x.js"
	for _, c := range []struct {
		p  string
		ok bool
	}{{tr.root + deep, true}, {filepath.Dir(tr.root) + "/elsewhere" + deep, false}} {
		start := time.Now()
		rel, ok := h.namedRel(c.p)
		if el := time.Since(start); el > time.Second || ok != c.ok || ok && rel != deep[1:] {
			t.Errorf("namedRel of a path of 1000 parts: %v, %v after %v; want %v within 1 s", len(rel), ok, el, c.ok)
		}
	}
}

// peakHeap is how far the heap grew while f ran, sampled every millisecond, with the collector run
// at 10% growth so garbage counts for little.
func peakHeap(f func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	base := m.HeapAlloc
	done, peak := make(chan struct{}), make(chan uint64)
	go func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		top := base
		for {
			select {
			case <-done:
				peak <- top
				return
			case <-tick.C:
			}
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			top = max(top, m.HeapAlloc)
		}
	}()
	f()
	close(done)
	return <-peak - base
}

// A big allowance log costs no memory: takeAllowance keeps only the grants it may use, and
// recording a grant reads no record. 300000 records fill 900 KB, under the 1 MB takeAllowance reads.
func TestAllowanceLogBigLogNoMemory(t *testing.T) {
	tr, r, _ := blockRepo(t)
	log := filepath.Join(tr.root, ".hindsight", "state", "allowances.jsonl")
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(strings.Repeat("{}\n", 300_000))
	f.Close()
	var ok bool
	take := func() { _, ok = (&hookCtx{r: r, in: hookInput{SessionID: "s"}}).takeAllowance("L-001") }
	if grew := peakHeap(take); !ok || grew > 24<<20 {
		t.Errorf("takeAllowance over 300000 records: used %v, the heap grew %d MB; want the grant and under 24 MB", ok, grew>>20)
	}
	record := func() {
		err = r.withAllowances(func(add func(allowance)) { add(allowance{Lesson: "L-001"}) })
	}
	if grew := peakHeap(record); err != nil || grew > 24<<20 {
		t.Errorf("recording a grant in a log of 300000 records: %v, the heap grew %d MB; want under 24 MB", err, grew>>20)
	}
}

// A line too long to read hides the records after it, so takeAllowance uses no grant: the record
// that used it may be past that line.
func TestAllowanceLogLongLineUsesNoGrant(t *testing.T) {
	for _, long := range []bool{true, false} {
		tr, _, g := blockRepo(t)
		log := filepath.Join(tr.root, ".hindsight", "state", "allowances.jsonl")
		f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if long {
			f.WriteString(strings.Repeat("x", maxLine+1) + "\n")
		}
		f.WriteString(`{"used":"` + g.MAC + `"}` + "\n")
		f.Close()
		before, _ := os.ReadFile(log)
		// Without the long line (the positive control) the used record is read and the grant is gone too.
		if _, ok := (&hookCtx{r: tr.repo(), in: hookInput{SessionID: "s"}}).takeAllowance("L-001"); ok {
			t.Errorf("takeAllowance with the used record after a line over 16 MB (%v): the grant was used again", long)
		}
		if after, _ := os.ReadFile(log); !bytes.Equal(after, before) {
			t.Errorf("takeAllowance wrote to a log it could not read (%v)", long)
		}
	}
}

// Post-tool-use skips .hindsight/ and the managed rules files by their names as the disk folds them.
func TestPostToolUseSkipsFoldedNames(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	if _, err := os.Stat(filepath.Join(tr.root, ".HINDSIGHT")); err != nil {
		t.Skip("this disk does not ignore letter case")
	}
	tr.lesson("L-001", "rule: No lines.\nscope: repo\nstatus: verified\nchecks:\n  - grep: '.+'\n")
	tr.write("CLAUDE.md", "# rules\n")
	tr.write("docs/x.md", "a line\n")
	for _, c := range []struct {
		p    string
		code int
	}{{".HINDSIGHT/lessons/L-001.md", 0}, {"claude.md", 0}, {"docs/x.md", 2}} {
		if b, _ := os.ReadFile(filepath.Join(tr.root, c.p)); len(b) == 0 {
			t.Fatalf("positive control: the disk reads %s", c.p)
		}
		in := map[string]any{"tool_name": "Write", "tool_input": map[string]string{"file_path": c.p}}
		if code, _, se := hkHook("post-tool-use", tr.root, in); code != c.code {
			t.Errorf("post-tool-use of %s: exit %d, want %d\n%s", c.p, code, c.code, se)
		}
	}
}

// A core.hooksPath that is not the person's own is never used by path: one that reaches the repo
// through a link outside it is refused, and install and uninstall write and remove nothing.
func TestHooksPathThroughALinkIsNotGlobal(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	code := filepath.Join(filepath.Dir(tr.root), "code")
	symlink(t, tr.root, code)
	symlink(t, ".git/hooks", filepath.Join(tr.root, ".githooks")) // an agent's swap
	tr.git("config", "core.hooksPath", filepath.Join(code, ".githooks"))
	hook := filepath.Join(tr.root, ".git", "hooks", "pre-commit")
	if d, _, _, err := hooksFolder(tr.root); err != nil || !strings.HasSuffix(d, "/.git/hooks") {
		t.Fatalf("positive control: hooksFolder takes the folder as in the repo: %q, %v", d, err)
	}
	if h, err := hooksDirOf(tr.repo()); err == nil || h.global {
		t.Errorf("hooksDirOf: %+v, %v; want a refusal, never a folder used by path", h, err)
	}
	want := code + " is a link; add `hs check --staged` to that hook yourself"
	if c, o := hkRun(tr.root, "hooks", "install", "pre-commit"); c != 0 || !strings.Contains(o, want) || fileExists(hook) {
		t.Errorf("install: exit %d, hook written %v; want 0, %q and no hook:\n%s", c, fileExists(hook), want, o)
	}
	putFile(t, hook, preCommitScript(false))
	if c, o := hkRun(tr.root, "hooks", "uninstall", "pre-commit"); c != 0 || !strings.Contains(o, want) || !fileExists(hook) {
		t.Errorf("uninstall: exit %d, hook there %v; want 0, %q and the hook kept:\n%s", c, fileExists(hook), want, o)
	}
}

// A write, create, rename or remove the OS fails says "cannot be written", in the settings files,
// .husky/pre-commit and the git hook alike.
func TestHooksWriteErrorsSayWritten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	readOnly := func(t *testing.T, p string) {
		os.MkdirAll(p, 0o755)
		os.Chmod(p, 0o555)
		t.Cleanup(func() { os.Chmod(p, 0o755) })
	}
	perm := reasonOpen(syscall.EACCES)[len("cannot be opened: "):]
	t.Run("settings", func(t *testing.T) {
		tr := newTestRepo(t)
		tr.init("claude-code")
		readOnly(t, filepath.Join(tr.root, ".claude"))
		want := ".claude/settings.json cannot be written: " + perm
		if c, o := hkRun(tr.root, "hooks", "install", "claude-code"); c != 1 || !strings.Contains(o, "HS041") || !strings.Contains(o, want) {
			t.Errorf("install: exit %d, want 1 with HS041 and %q:\n%s", c, want, o)
		}
	})
	t.Run("user settings", func(t *testing.T) {
		tr := newTestRepo(t)
		tr.init("claude-code")
		readOnly(t, filepath.Join(tr.home, ".claude"))
		want := ".claude/settings.json cannot be written: " + perm
		if c, o := hkRun(tr.root, "hooks", "install", "claude-code", "--scope", "user"); c != 1 || !strings.Contains(o, "HS041") || !strings.Contains(o, want) {
			t.Errorf("install: exit %d, want 1 with HS041 and %q:\n%s", c, want, o)
		}
	})
	t.Run("global hooks folder", func(t *testing.T) {
		tr := newTestRepo(t)
		tr.init("claude-code")
		hooks := filepath.Join(tr.home, "hooks")
		readOnly(t, hooks)
		tr.git("config", "--global", "core.hooksPath", hooks)
		want := "hooks/pre-commit cannot be written: " + perm
		if c, o := hkRun(tr.root, "hooks", "install", "pre-commit"); c != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, want) {
			t.Errorf("install: exit %d, want 1 with HS020 and %q:\n%s", c, want, o)
		}
	})
	t.Run("husky", func(t *testing.T) {
		tr := newTestRepo(t)
		tr.init("claude-code")
		tr.write(".husky/pre-commit", "#!/bin/sh\n")
		readOnly(t, filepath.Join(tr.root, ".husky"))
		want := ".husky/pre-commit cannot be written: " + perm
		if c, o := hkRun(tr.root, "hooks", "install", "pre-commit"); c != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, want) {
			t.Errorf("install: exit %d, want 1 with HS020 and %q:\n%s", c, want, o)
		}
	})
	t.Run("git hook", func(t *testing.T) {
		tr := newTestRepo(t)
		tr.init("claude-code")
		hooks := filepath.Join(tr.root, ".git", "hooks")
		readOnly(t, hooks)
		want := ".git/hooks/pre-commit cannot be written: " + perm
		if c, o := hkRun(tr.root, "hooks", "install", "pre-commit"); c != 1 || !strings.Contains(o, "HS020") || !strings.Contains(o, want) {
			t.Errorf("install: exit %d, want 1 with HS020 and %q:\n%s", c, want, o)
		}
		os.Chmod(hooks, 0o755)
		if c, o := hkRun(tr.root, "hooks", "install", "pre-commit"); c != 0 {
			t.Fatalf("install with the folder writable: exit %d\n%s", c, o)
		}
		os.Chmod(hooks, 0o555)
		if c, o := hkRun(tr.root, "hooks", "uninstall", "pre-commit"); c != 1 || !strings.Contains(o, want) {
			t.Errorf("uninstall: exit %d, want 1 with %q:\n%s", c, want, o)
		}
	})
}

// Saving or removing the credentials fails with HS030 and a plain message, never a crash report.
func TestCredsErrorsArePlain(t *testing.T) {
	for _, k := range []string{"CLAUDE_CODE_CHILD_SESSION", "CODEX_THREAD_ID", "HS_TOKEN"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	u := &UI{out: io.Discard, err: io.Discard}
	c := &Creds{API: "https://x.test/api/v1", Token: "hs_dev_x", Workspace: "w", Device: "d", Kind: "key"}
	t.Setenv("HS_TEST_HOME", "not-absolute") // homePath takes only an absolute home, as one "" from the user record
	if _, herr := signedIn(u, c, "w"); herr == nil || herr.Code != "HS030" || herr.Message != "The home folder is not known, so the token was not saved" {
		t.Errorf("login with no home folder: %+v", herr)
	}
	if os.Getuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	home := t.TempDir()
	t.Setenv("HS_TEST_HOME", home)
	if err := saveCreds(c); err != nil {
		t.Fatal(err)
	}
	cfg, _ := homePath(homeConfig, "")
	os.Chmod(cfg, 0o500)
	t.Cleanup(func() { os.Chmod(cfg, 0o700) })
	want := "credentials cannot be written: " + reasonOpen(syscall.EACCES)[len("cannot be opened: "):]
	if _, herr := signedIn(u, c, "w"); herr == nil || herr.Code != "HS030" || !strings.Contains(herr.Message, want) {
		t.Errorf("login with a read-only config folder: %+v, want HS030 and %q", herr, want)
	}
	if _, herr := cmdLogout(&Global{ui: u}, nil); herr == nil || herr.Code != "HS030" || !strings.Contains(herr.Message, want) {
		t.Errorf("logout with a read-only config folder: %+v, want HS030 and %q", herr, want)
	}
	hkNoCrash(t, home)
}

// A hooks folder of the person's own comes from the call that gave its scope. A git whose path call
// names another folder than its config call (a repo config swapped in between, as a loop that flips
// .git/config does) gets nothing written or removed there: the folder is the person's value.
func TestHooksPathOwnFromOneCall(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.git("config", "--global", "core.hooksPath", "~/globalhooks")
	victim := filepath.Join(filepath.Dir(tr.root), "victim")
	os.MkdirAll(victim, 0o755)
	realGit, err := gitBinary()
	if err != nil {
		t.Fatal(err)
	}
	useGitCandidates(t, writeScript(t, filepath.Join(trustedDir(t), "bin", "git"),
		`[ "$1" = rev-parse ] && [ "$2" = --git-path ] && [ "$3" = hooks ] && { echo '`+victim+`/deep'; exit 0; }
exec '`+realGit+`' "$@"`))
	if d, err := git(tr.root, "rev-parse", "--git-path", "hooks"); err != nil || d != victim+"/deep" {
		t.Fatalf("positive control: the fake git's path call names %q, %v", d, err)
	}
	code, o := hkRun(tr.root, "hooks", "install", "pre-commit")
	if fileExists(filepath.Join(victim, "deep")) {
		t.Errorf("install wrote outside the repo, in the folder the path call named:\n%s", o)
	}
	own := filepath.Join(tr.home, "globalhooks", "pre-commit")
	if code != 0 || !fileExists(own) {
		t.Errorf("install: exit %d, hook in ~/globalhooks %v; want 0 and the hook there:\n%s", code, fileExists(own), o)
	}
	putFile(t, filepath.Join(victim, "deep", "pre-commit"), preCommitScript(false))
	if c, o := hkRun(tr.root, "hooks", "uninstall", "pre-commit"); c != 0 || !fileExists(filepath.Join(victim, "deep", "pre-commit")) || fileExists(own) {
		t.Errorf("uninstall: exit %d, the victim's hook kept %v, ours removed %v:\n%s", c, fileExists(filepath.Join(victim, "deep", "pre-commit")), !fileExists(own), o)
	}
}

// A core.hooksPath of the person's own that a link leads into this repo is refused, and the link is
// named: an agent that plants .githooks -> .git/hooks behind the person's ~/code -> repo link gets no
// hook written into the git folder.
func TestHooksPathOwnIntoTheRepo(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	code := filepath.Join(tr.home, "code")
	symlink(t, tr.root, code)
	symlink(t, ".git/hooks", filepath.Join(tr.root, ".githooks")) // the agent's link
	tr.git("config", "--global", "core.hooksPath", "~/code/.githooks")
	hook := filepath.Join(tr.root, ".git", "hooks", "pre-commit")
	if h, err := hooksDirOf(tr.repo()); err == nil || h.global {
		t.Errorf("hooksDirOf: %+v, %v; want a refusal", h, err)
	}
	want := "~/code is a link; add `hs check --staged` to that hook yourself"
	if c, o := hkRun(tr.root, "hooks", "install", "pre-commit"); c != 0 || !strings.Contains(o, want) || fileExists(hook) {
		t.Errorf("install: exit %d, hook written %v; want 0, %q and no hook:\n%s", c, fileExists(hook), want, o)
	}
	putFile(t, hook, preCommitScript(false))
	if c, o := hkRun(tr.root, "hooks", "uninstall", "pre-commit"); c != 0 || !strings.Contains(o, want) || !fileExists(hook) {
		t.Errorf("uninstall: exit %d, hook there %v; want 0, %q and the hook kept:\n%s", c, fileExists(hook), want, o)
	}
	// Positive control: by path, the person's folder is the repo's git hooks folder.
	os.Remove(hook)
	os.WriteFile(filepath.Join(code, ".githooks", "pre-commit"), []byte("x"), 0o755)
	if !fileExists(hook) {
		t.Error("positive control: ~/code/.githooks does not lead to .git/hooks")
	}
}

// A .. in core.hooksPath works as git takes it, for install, status and uninstall.
func TestHooksPathDotDot(t *testing.T) {
	for _, c := range []struct{ value, hook string }{
		{"a/b/..", "a/pre-commit"},
		{".git/hooks/../hooks", ".git/hooks/pre-commit"},
	} {
		tr := newTestRepo(t)
		tr.init("claude-code")
		os.MkdirAll(filepath.Join(tr.root, "a", "b"), 0o755)
		tr.git("config", "core.hooksPath", c.value)
		hook := filepath.Join(tr.root, c.hook)
		if code, o := hkRun(tr.root, "hooks", "install", "pre-commit"); code != 0 || !fileExists(hook) {
			t.Errorf("install with core.hooksPath=%s: exit %d, %s written %v:\n%s", c.value, code, c.hook, fileExists(hook), o)
		}
		if _, o := hkRun(tr.root, "hooks", "status"); !strings.Contains(hkRow(o, "pre-commit"), " on ") {
			t.Errorf("status with core.hooksPath=%s: pre-commit is not on:\n%s", c.value, o)
		}
		if code, o := hkRun(tr.root, "hooks", "uninstall", "pre-commit"); code != 0 || fileExists(hook) {
			t.Errorf("uninstall with core.hooksPath=%s: exit %d, %s there %v:\n%s", c.value, code, c.hook, fileExists(hook), o)
		}
	}
}

// A folder on the hooks path that is a link is named itself, also above the hooks folder.
func TestHooksPathDeepLinkNamed(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	os.MkdirAll(filepath.Join(tr.root, "real", "hooks"), 0o755)
	symlink(t, "real", filepath.Join(tr.root, "scripts"))
	tr.git("config", "core.hooksPath", "scripts/hooks")
	code, o := hkRun(tr.root, "hooks", "install", "pre-commit")
	if code != 0 || !strings.Contains(o, "/scripts is a link; add `hs check --staged` to that hook yourself") {
		t.Errorf("install with scripts a link: exit %d, want 0 naming scripts:\n%s", code, o)
	}
	if fileExists(filepath.Join(tr.root, "real", "hooks", "pre-commit")) {
		t.Error("a hook was written through the scripts link")
	}
}

// Status changes nothing, so a settings file or .husky/pre-commit it did not read is "<file> cannot
// be read: <reason>" on its row, never what install would not change.
func TestHooksStatusSaysCannotBeRead(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	putFile(t, filepath.Join(filepath.Dir(tr.root), "outside"), "{}\n")
	for _, p := range []string{".claude/settings.json", ".husky/pre-commit"} {
		os.MkdirAll(filepath.Join(tr.root, filepath.Dir(p)), 0o755)
		symlink(t, "../../outside", filepath.Join(tr.root, p))
	}
	_, o := hkRun(tr.root, "hooks", "status")
	for row, p := range map[string]string{"claude-code": ".claude/settings.json", "pre-commit": ".husky/pre-commit"} {
		if l := hkRow(o, row); !strings.Contains(l, p+" cannot be read: "+reasonLeaves) || strings.Contains(l, "not changed") {
			t.Errorf("status's %s row: %q, want %q", row, l, p+" cannot be read: "+reasonLeaves)
		}
	}
}

// A log the guarded command cannot read whole within 1 MB uses no grant, so a big log cannot keep
// the hook past its timeout; one under 1 MB still gives its grant.
func TestAllowanceLogOverOneMBUsesNoGrant(t *testing.T) {
	for _, over := range []bool{false, true} {
		tr, r, _ := blockRepo(t)
		log := filepath.Join(tr.root, ".hindsight", "state", "allowances.jsonl")
		fi, _ := os.Stat(log)
		pad := maxAllowLog - int(fi.Size())
		if over {
			pad++
		}
		f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(strings.Repeat("0\n", pad/2) + strings.Repeat("\n", pad%2))
		f.Close()
		before, _ := os.ReadFile(log)
		if _, ok := (&hookCtx{r: r, in: hookInput{SessionID: "s"}}).takeAllowance("L-001"); ok == over {
			t.Errorf("takeAllowance in a log of %d bytes: used a grant %v, want %v", len(before), ok, !over)
		}
		if after, _ := os.ReadFile(log); over && !bytes.Equal(after, before) {
			t.Error("takeAllowance wrote to a log over 1 MB")
		}
	}
}

// A folder at a session path reads as no session, with one warning in a typed command.
func TestHookStateFolderWarned(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	os.MkdirAll(filepath.Join(tr.root, ".hindsight", "state", "sessions", "s.json"), 0o700)
	var warned []string
	old := refusedWarn
	refusedWarn = func(rel, reason string) { warned = append(warned, rel+" "+reason) }
	t.Cleanup(func() { refusedWarn = old })
	if b := readHookState(tr.repo(), ".hindsight/state/sessions/s.json"); b != nil {
		t.Errorf("a folder read as %q", b)
	}
	if want := ".hindsight/state/sessions/s.json is a folder"; len(warned) != 1 || warned[0] != want {
		t.Errorf("warned %q, want one %q", warned, want)
	}
}

// With no home folder, hs:allow says so instead of naming an empty key path.
func TestPromptAllowNoHome(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use pnpm.\nscope: repo\nstatus: verified\nchecks:\n  - block-command: '^npm i'\n")
	t.Setenv("HS_TEST_HOME", "not-absolute") // as a user record with no home
	_, out, _ := hkHook("user-prompt-submit", tr.root, map[string]any{"prompt": "hs:allow L-001 legacy"})
	if want := "Hindsight: could not record hs:allow L-001 (the home folder is not known, so there is no allow key), so nothing was allowed.\n"; out != want {
		t.Errorf("user-prompt-submit with no home:\n got %q\nwant %q", out, want)
	}
}

// Check 7 of docs/specs/hands-off-p1e-budgets.md: a .github/workflows of more than maxNames entries
// is refused, so hs hooks status returns at once and counts no workflow in it; at maxNames it reads
// the folder whole.
func TestListCapHooksStatus(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write(".github/workflows/ci.yml", "run: hs check\n")
	wf := filepath.Join(tr.root, ".github", "workflows")
	manyNames(t, wf, 1, maxNames) // and ci.yml
	code, o := hkTimed(t, 3*time.Second, "", tr.root, "hooks", "status")
	if l := hkRow(o, "ci"); code != 0 || !strings.Contains(l, " on ") {
		t.Errorf("hooks status with %d workflow entries: exit %d, want 0 with ci on:\n%s", maxNames, code, o)
	}
	manyNames(t, wf, maxNames, maxNames+1)
	code, o = hkTimed(t, 3*time.Second, "", tr.root, "hooks", "status")
	if l := hkRow(o, "ci"); code != 0 || !strings.Contains(l, " off ") {
		t.Errorf("hooks status with %d workflow entries: exit %d, want 0 with ci off:\n%s", maxNames+1, code, o)
	}
}
