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
	"strings"
	"syscall"
	"testing"
	"time"
)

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
					// Positive control: a plain read waits on it.
					read := make(chan struct{})
					go func() { os.ReadFile(p); close(read) }()
					select {
					case <-read:
						t.Error("positive control: os.ReadFile of the FIFO did not wait")
					case <-time.After(300 * time.Millisecond):
						releaseFIFO(p)
						<-read
					}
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
	if _, o := hkRun(tr.root, "hooks", "status"); !strings.Contains(hkRow(o, "claude-code"), ".claude/settings.json links outside this repo") {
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
	if d, err := gitHooksDir(tr.root); err != nil || !strings.HasSuffix(d, "/scripts/hooks") {
		t.Fatalf("positive control: gitHooksDir accepts the in-repo link: %q, %v", d, err)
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
	if err := r.withAllowances(func(add func(allowance), _ []allowance) { add(g) }); err != nil {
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
	go func() {
		reason, ok := (&hookCtx{r: r, in: hookInput{SessionID: "s"}}).takeAllowance("L-001")
		done <- res{reason, ok}
	}()
	time.Sleep(200 * time.Millisecond) // it has opened the log and waits for the lock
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

// The transcript is read line by line: a line over 16 MB ends the read, and the offset stays before it.
func TestTranscriptLongLineEndsTheRead(t *testing.T) {
	first := `{"type":"user","message":{"role":"user","content":"first"}}` + "\n"
	long := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", maxTranscriptLine) + `"}}` + "\n"
	last := `{"type":"user","message":{"role":"user","content":"last"}}` + "\n"
	p := writeFile(t, "s.jsonl", first+long+last)
	ch, err := parseTranscript(p, 0, 0)
	if err != nil || len(ch.turns) != 1 || ch.turns[0].Text != "first" || ch.offset != int64(len(first)) {
		t.Errorf("a transcript with a line over 16 MB: %d turns, offset %d, %v; want first only, offset %d", len(ch.turns), ch.offset, err, len(first))
	}
	// Positive control: under the limit the same transcript reads to its end.
	short := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}}` + "\n"
	p = writeFile(t, "t.jsonl", first+short+last)
	if ch, err := parseTranscript(p, 0, 0); err != nil || len(ch.turns) != 3 || ch.offset != int64(len(first+short+last)) {
		t.Errorf("positive control: a 1 MB line: %d turns, offset %d, %v", len(ch.turns), ch.offset, err)
	}
}
