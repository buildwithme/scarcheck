package main

// Acceptance checks 1, 2 (the hook part), 4 (the hook part), 8, 9 (the hook part), 10, 11 (the stop
// part), 12, 13 and 23 of docs/specs/workspace.md, the stock script of section 7 and the local-only
// mode of installPreCommit (check 15): agent hooks judge each path by its own repo, at a workspace
// root and in worktrees.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	whLock   = "rule: Use pnpm, not npm.\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [package-lock.json]\n"
	whRepeat = "import m from \"moment\"\n"
)

func whLesson(id, body string) string { return "---\nid: " + id + "\n" + body + "---\n" }

// whRepo is a set-up repo at dir whose .scarcheck/ is committed, with lessons by id and extra files.
func whRepo(f *fixture, dir string, lessons, extra map[string]string) {
	files := map[string]string{".scarcheck/config.toml": "version = 1\n"}
	for id, body := range lessons {
		files[".scarcheck/lessons/"+id+".md"] = whLesson(id, body)
	}
	for k, v := range extra {
		files[k] = v
	}
	f.repo(dir, files)
}

// whLocal is a set-up repo at dir whose .scarcheck/ git ignores (.git/info/exclude), as
// acme-storefront's: its worktrees have no .scarcheck of their own.
func whLocal(t *testing.T, f *fixture, dir, config string, lessons map[string]string) {
	t.Helper()
	f.repo(dir, map[string]string{"README.md": "r\n"})
	putFile(t, filepath.Join(dir, ".git", "info", "exclude"), ".scarcheck/\n.claude/\n")
	putFile(t, filepath.Join(dir, ".scarcheck", "config.toml"), config)
	for id, body := range lessons {
		putFile(t, filepath.Join(dir, ".scarcheck", "lessons", id+".md"), whLesson(id, body))
	}
}

// whHook runs one hook in process, session "s" unless fields set one, and records the run.
func whHook(agent, event, cwd string, fields map[string]any) (int, string, string) {
	in := map[string]any{"session_id": "s", "cwd": cwd}
	for k, v := range fields {
		in[k] = v
	}
	b, _ := json.Marshal(in)
	var out, errb bytes.Buffer
	code := runHook(agent, event, bytes.NewReader(b), &out, &errb, true)
	return code, out.String(), errb.String()
}

func whWrite(p string) map[string]any {
	return map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": p, "content": "x"}}
}

func whBash(cmd string) map[string]any {
	return map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": cmd}}
}

func whWith(m map[string]any, k string, v any) map[string]any {
	out := map[string]any{k: v}
	for a, b := range m {
		out[a] = b
	}
	return out
}

// whEdit writes p with s, as the Write tool did, then runs post-tool-use for it at cwd.
func whEdit(t *testing.T, cwd, p, s string) (int, string) {
	t.Helper()
	putFile(t, p, s)
	code, _, errb := whHook("claude-code", "post-tool-use", cwd, whWrite(p))
	return code, errb
}

// whLines are p's lines, none when it is missing.
func whLines(p string) []string {
	b, err := os.ReadFile(p)
	if err != nil || len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// whHS runs scar in process in dir.
func whHS(dir string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

// Check 1: a session at a workspace root, or in a plain folder above, has a nested repo's file
// judged by that repo's lessons, the repo named; inside the repo, as before.
func TestWorkspaceHooksRootSession(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	app := filepath.Join(ws, "app")
	whRepo(f, app, map[string]string{"L-001": mistakeLesson, "L-002": whLock}, nil)
	plain := filepath.Join(tmp, "plain")
	app2 := filepath.Join(plain, "app2")
	whRepo(f, app2, map[string]string{"L-001": mistakeLesson, "L-002": whLock}, nil)

	for _, c := range []struct{ name, cwd, repo, label string }{
		{"a git repo root", ws, app, "app"},
		{"a plain folder above", plain, app2, "app2"},
	} {
		code, errb := whEdit(t, c.cwd, filepath.Join(c.repo, "src", "b.js"), whRepeat)
		if code != 2 || !strings.Contains(errb, "this edit repeats lesson L-001 ("+c.label+")") || !strings.Contains(errb, "At: src/b.js:1") {
			t.Errorf("%s, a repeat in the nested file: exit %d, want 2 naming L-001 and %s\n%s", c.name, code, c.label, errb)
		}
		lock := filepath.Join(c.repo, "src", "new", "package-lock.json")
		code, _, errb = whHook("claude-code", "pre-tool-use", c.cwd, whWrite(lock))
		if code != 2 || !strings.Contains(errb, "Lesson L-002 ("+c.label+"):") || !strings.Contains(errb, "Blocked: write src/new/package-lock.json") {
			t.Errorf("%s, a lock file in a folder that does not exist yet: exit %d, want 2 naming L-002 and %s\n%s", c.name, code, c.label, errb)
		}
	}
	lock := filepath.Join(app, "src", "new", "package-lock.json")
	code, _, errb := whHook("claude-code", "pre-tool-use", app, whWith(whWrite(lock), "session_id", "inside"))
	if code != 2 || !strings.Contains(errb, "Lesson L-002 (verified, app):") || !strings.Contains(errb, "scar:allow L-002 <reason>") {
		t.Errorf("inside the nested repo: exit %d, want 2 as before\n%s", code, errb)
	}
}

// Check 23: a worktree nested in the checkout (acme-storefront bug 5) is judged relative to its own
// top, from its cwd and from the main checkout's; a plain folder there is part of the checkout.
func TestWorkspaceHooksNestedWorktree(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	m := filepath.Join(tmp, "main")
	envLesson := "rule: No moment in env files.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'moment'\n    paths: ['env/**']\n"
	whRepo(f, m, map[string]string{"L-001": envLesson}, map[string]string{".gitignore": ".claude/\n.scratch/\n"})
	f.git(m, "worktree", "add", "-q", ".claude/worktrees/wt")
	in := filepath.Join(m, ".claude", "worktrees", "wt")
	out := filepath.Join(tmp, "wt-out")
	f.git(m, "worktree", "add", "-q", out)
	runs := func() int { return len(whLines(filepath.Join(m, ".scarcheck", "state", "hooks.jsonl"))) }
	for _, c := range []struct{ name, cwd, file string }{
		{"cwd at the worktree", in, filepath.Join(in, "env", "x.yaml")},
		{"cwd at the main checkout", m, filepath.Join(in, "env", "y.yaml")},
		{"a worktree outside the checkout", out, filepath.Join(out, "env", "x.yaml")},
	} {
		before := runs()
		code, errb := whEdit(t, c.cwd, c.file, "a: moment\n")
		if code != 2 || !strings.Contains(errb, "this edit repeats lesson L-001") || !strings.Contains(errb, "At: env/"+filepath.Base(c.file)+":1") {
			t.Errorf("%s: exit %d, want 2 at env/%s\n%s", c.name, code, filepath.Base(c.file), errb)
		}
		if runs() != before+1 {
			t.Errorf("%s: %d runs in the main checkout's hooks.jsonl, want %d", c.name, runs(), before+1)
		}
	}
	if code, errb := whEdit(t, m, filepath.Join(m, ".scratch", "wt", "env", "x.yaml"), "a: moment\n"); code != 0 || errb != "" {
		t.Errorf("a plain folder in the checkout is judged as .scratch/wt/env/x.yaml: exit %d, want 0\n%s", code, errb)
	}
}

// Check 2, the hook part: worktree sessions use the main checkout's lessons, keep their edited files
// under state/sessions/<w>/, and their own .scarcheck replaces nothing; a worktree whose main
// checkout has no home uses its own committed one.
func TestWorkspaceHooksWorktreeSessions(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	m := filepath.Join(tmp, "main")
	srcLesson := "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n    paths: ['src/*.js']\n"
	whLocal(t, f, m, "version = 1\n", map[string]string{"L-001": srcLesson})
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	f.git(m, "worktree", "add", "-q", ".claude/worktrees/in")
	in := filepath.Join(m, ".claude", "worktrees", "in")
	for _, w := range []string{wt, in} {
		code, errb := whEdit(t, w, filepath.Join(w, "src", "b.js"), whRepeat)
		if code != 2 || !strings.Contains(errb, "this edit repeats lesson L-001") || !strings.Contains(errb, "At: src/b.js:1") {
			t.Errorf("%s: exit %d, want 2 at src/b.js\n%s", w, code, errb)
		}
		rec := filepath.Join(m, filepath.FromSlash(sessionsDir(mustHome(t, w).worktree)), "s.files.jsonl")
		if got := whLines(rec); !slices.Equal(got, []string{`"src/b.js"`}) {
			t.Errorf("%s: the edited-files record %s holds %q, want src/b.js", w, rec, got)
		}
	}
	if got := whLines(filepath.Join(m, ".scarcheck", "state", "sessions", "s.files.jsonl")); got != nil {
		t.Errorf("a worktree's edits landed in the main checkout's own record: %q", got)
	}

	// The worktree's own .scarcheck/, untracked, staged, then committed on its branch, replaces nothing.
	putFile(t, filepath.Join(wt, ".scarcheck", "config.toml"), "version = 1\n")
	putFile(t, filepath.Join(wt, ".scarcheck", "lessons", "L-001.md"), whLesson("L-001", "rule: No lodash.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'lodash'\n"))
	for _, step := range []string{"untracked", "staged", "committed"} {
		switch step {
		case "staged":
			f.git(wt, "add", "-f", ".scarcheck")
		case "committed":
			f.git(wt, "commit", "-qm", "own lessons")
		}
		if code, errb := whEdit(t, wt, filepath.Join(wt, "src", "c.js"), whRepeat); code != 2 || !strings.Contains(errb, "Use dayjs") {
			t.Errorf("%s worktree lessons: the main checkout's lesson did not run (exit %d)\n%s", step, code, errb)
		}
		if code, errb := whEdit(t, wt, filepath.Join(wt, "src", "d.js"), "import _ from \"lodash\"\n"); code != 0 {
			t.Errorf("%s worktree lessons: the worktree's own lesson ran (exit %d)\n%s", step, code, errb)
		}
	}

	// A worktree whose main checkout has no home uses its own committed .scarcheck/.
	m2 := filepath.Join(tmp, "main2")
	f.repo(m2, map[string]string{"README.md": "r\n"})
	own := filepath.Join(tmp, "own")
	f.git(m2, "worktree", "add", "-q", own)
	putFile(t, filepath.Join(own, ".scarcheck", "config.toml"), "version = 1\n")
	putFile(t, filepath.Join(own, ".scarcheck", "lessons", "L-001.md"), whLesson("L-001", srcLesson))
	f.git(own, "add", ".scarcheck")
	f.git(own, "commit", "-qm", "set up")
	if code, errb := whEdit(t, own, filepath.Join(own, "src", "b.js"), whRepeat); code != 2 || !strings.Contains(errb, "lesson L-001") {
		t.Errorf("a worktree with its own home: exit %d, want 2\n%s", code, errb)
	}
	if got := whLines(filepath.Join(own, ".scarcheck", "state", "sessions", "s.files.jsonl")); !slices.Equal(got, []string{`"src/b.js"`}) {
		t.Errorf("a worktree with its own home keeps today's session names: %q", got)
	}
}

// A worktree that borrows its main checkout's home, with no repo value in the config, is named
// by the home's folder in a block, not by the worktree's.
func TestWorkspaceHooksWorktreeLabel(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	m := filepath.Join(tmp, "main")
	whLocal(t, f, m, "version = 1\n", map[string]string{"L-002": whLock})
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	lock := filepath.Join(wt, "src", "new", "package-lock.json")
	code, _, errb := whHook("claude-code", "pre-tool-use", wt, whWrite(lock))
	if code != 2 || !strings.Contains(errb, "Lesson L-002 (verified, main):") || !strings.Contains(errb, "Blocked: write src/new/package-lock.json") {
		t.Errorf("a lock file in a worktree: exit %d, want 2 naming L-002 (verified, main)\n%s", code, errb)
	}
}

// Check 4, the hook part: a planted .git that git would not count leaves the files with the repo
// (guard); a repo made inside a set-up repo keeps the files the outer index tracks, and a real
// nested repo's files are its own.
func TestWorkspaceHooksPlantedBoundaries(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	r := filepath.Join(tmp, "r")
	whRepo(f, r, map[string]string{"L-001": mistakeLesson}, map[string]string{"inner/a.js": "a\n"})
	putFile(t, filepath.Join(r, "src", ".git"), "")
	putFile(t, filepath.Join(r, "lib", ".git"), "garbage\n")
	for _, p := range []string{"src/a.js", "lib/a.js"} {
		if code, errb := whEdit(t, r, filepath.Join(r, p), whRepeat); code != 2 || !strings.Contains(errb, "At: "+p+":1") {
			t.Errorf("%s under a planted .git: exit %d, want 2\n%s", p, code, errb)
		}
	}
	sub := filepath.Join(r, "sub")
	os.MkdirAll(sub, 0o755)
	f.git(sub, "init", "-q")
	if code, _, errb := whHook("claude-code", "pre-tool-use", sub, whBash("echo x > ../.scarcheck/state/y")); code != 2 || !strings.Contains(errb, stateMsg) {
		t.Errorf("git init sub, then a write into the outer state: exit %d, want 2\n%s", code, errb)
	}
	f.git(filepath.Join(r, "inner"), "init", "-q")
	if code, errb := whEdit(t, r, filepath.Join(r, "inner", "a.js"), whRepeat); code != 2 || !strings.Contains(errb, "At: inner/a.js:1") {
		t.Errorf("git init over files the outer index tracks: exit %d, want 2 at inner/a.js\n%s", code, errb)
	}
	real := filepath.Join(r, "real")
	f.repo(real, map[string]string{"b.js": "b\n"})
	if code, errb := whEdit(t, r, filepath.Join(real, "b.js"), whRepeat); code != 0 || errb != "" {
		t.Errorf("a real nested repo's file: exit %d, want 0 (the outer lessons do not judge it)\n%s", code, errb)
	}

	// A repo planted over tracked files that piece 1b would refuse keeps them with the outer
	// lessons, guards.fail = "closed" or not: no check and no git run in the planted tree.
	other := filepath.Join(tmp, "other")
	f.repo(other, map[string]string{"o.txt": "o\n"})
	for i, c := range []struct {
		name  string
		plant func(dir string)
	}{
		{"a gitfile naming the outer .git", func(d string) { putFile(t, filepath.Join(d, ".git"), "gitdir: ../.git\n") }},
		{"a .git link to another repo's .git", func(d string) {
			if err := os.Symlink(filepath.Join(other, ".git"), filepath.Join(d, ".git")); err != nil {
				t.Fatal(err)
			}
		}},
		{"git init with objects/info/alternates", func(d string) {
			f.git(d, "init", "-q")
			putFile(t, filepath.Join(d, ".git", "objects", "info", "alternates"), filepath.Join(other, ".git", "objects")+"\n")
		}},
	} {
		o := filepath.Join(tmp, "o"+string(rune('1'+i)))
		whRepo(f, o, map[string]string{"L-001": mistakeLesson, "L-002": whLock}, map[string]string{
			".scarcheck/config.toml":     "version = 1\n[guards]\nfail = \"closed\"\n",
			"src/a.js":                  "a\n",
			"src/new/package-lock.json": "{}\n",
		})
		os.Remove(filepath.Join(o, "src", "new", "package-lock.json")) // tracked, then deleted: the Write creates it
		c.plant(filepath.Join(o, "src"))
		if h := mustHome(t, filepath.Join(o, "src", "a.js")); h.way != outerHome || h.tree != filepath.Join(o, "src") {
			t.Fatalf("%s: step 1 gives %+v, want the outer home past the planted tree", c.name, h)
		}
		if code, errb := whEdit(t, o, filepath.Join(o, "src", "a.js"), whRepeat); code != 2 || !strings.Contains(errb, "this edit repeats lesson L-001") || !strings.Contains(errb, "At: src/a.js:1") {
			t.Errorf("%s, a repeat in a tracked file: exit %d, want 2 at src/a.js\n%s", c.name, code, errb)
		}
		lock := filepath.Join(o, "src", "new", "package-lock.json")
		if code, _, errb := whHook("claude-code", "pre-tool-use", o, whWrite(lock)); code != 2 || !strings.Contains(errb, "Lesson L-002 (verified, "+filepath.Base(o)+"):") || !strings.Contains(errb, "Blocked: write src/new/package-lock.json") {
			t.Errorf("%s, a Write of the tracked src/new/package-lock.json: exit %d, want 2 naming L-002\n%s", c.name, code, errb)
		}
	}
}

// scar hooks status keeps its report when compile.targets names a target that does not exist: the
// rules rows show no file, one warning names the error, and it exits 0.
func TestWorkspaceHooksStatusBadTarget(t *testing.T) {
	f := newFixture(t)
	r := filepath.Join(wsTemp(t), "r")
	whRepo(f, r, nil, map[string]string{".scarcheck/config.toml": "version = 1\n[compile]\ntargets = [\"cursor\", \"cursr\"]\n"})
	code, out, errb := whHS(r, "hooks", "status")
	if code != 0 || !strings.Contains(out, "not installed · scar hooks install claude-code") || !strings.Contains(out, "pre-commit") {
		t.Errorf("a target typo: exit %d, want 0 with the report\n%s%s", code, out, errb)
	}
	if !regexp.MustCompile(`(?m)^cursor +- n/a  rules file only, no tool hooks yet$`).MatchString(out) {
		t.Errorf("a target typo: no cursor row without a file\n%s", out)
	}
	if want := "! Unknown target cursr (SC001), so no rules file is named\n"; errb != want {
		t.Errorf("a target typo: stderr %q, want %q", errb, want)
	}
}

// The outer index is asked about every path of one work tree in one ls-files call.
func TestWorkspaceHooksOuterOneCall(t *testing.T) {
	f := newFixture(t)
	r := filepath.Join(wsTemp(t), "r")
	whRepo(f, r, map[string]string{"L-001": mistakeLesson}, map[string]string{"inner/a.js": "a\n", "inner/b.js": "b\n", "inner/c.js": "c\n"})
	f.git(filepath.Join(r, "inner"), "init", "-q")
	patch := "*** Begin Patch\n"
	for _, n := range []string{"a.js", "b.js", "c.js", "new.js"} {
		p := filepath.Join(r, "inner", n)
		putFile(t, p, whRepeat)
		patch += "*** Add File: " + p + "\n+" + whRepeat
	}
	patch += "*** End Patch\n"
	calls := whLsFiles(t)
	code, _, errb := whHook("codex", "post-tool-use", r, map[string]any{"tool_name": "apply_patch", "tool_input": map[string]any{"command": patch}})
	if code != 2 || !strings.Contains(errb, "this edit repeats lesson L-001") || !strings.Contains(errb, "At: inner/a.js:1") {
		t.Errorf("repeats in three tracked files and an untracked one: exit %d, want 2 at inner/a.js\n%s", code, errb)
	}
	want := []string{"ls-files", "-z", "--", "inner/a.js", "inner/b.js", "inner/c.js", "inner/new.js"}
	if len(*calls) != 1 || !slices.Equal((*calls)[0], want) {
		t.Errorf("the outer index was asked %d times: %q, want once: %q", len(*calls), *calls, want)
	}
}

// whLsFiles records the arguments of every ls-files git starts, from ls-files on.
func whLsFiles(t *testing.T) *[][]string {
	var mu sync.Mutex
	calls := &[][]string{}
	gitStarted = func(c *exec.Cmd) {
		mu.Lock()
		if i := slices.Index(c.Args, "ls-files"); i >= 0 {
			*calls = append(*calls, c.Args[i:])
		}
		mu.Unlock()
	}
	t.Cleanup(func() { gitStarted = nil })
	return calls
}

// A path named in NFD whose file the outer index tracks in NFC is judged by the outer lessons:
// git takes the argument as the index name and prints that, which the batch matches.
func TestWorkspaceHooksOuterNFD(t *testing.T) {
	for _, c := range [][2]string{
		{"inner/caf\u00e9.js", "inner/cafe\u0301.js"},
		{"\ud55c/x", "\u1112\u1161\u11ab/x"}, // a Hangul syllable, three letters in NFD
		{"a\u03af.js", "a\u03b9\u0301.js"},   // an ASCII letter before a composed Greek one
		{"\u1e69", "s\u0307\u0323"},          // two marks, named in the other order
	} {
		if formKey(c[0]) != formKey(c[1]) {
			t.Errorf("formKey(%q) = %q, formKey(%q) = %q, want the same", c[0], formKey(c[0]), c[1], formKey(c[1]))
		}
	}
	if k := formKey("e\u0301/x"); !strings.HasPrefix(k, formKey("\u00e9")+"/") || formKey("a.js") == formKey("b.js") {
		t.Errorf("formKey(%q) = %q: want it below formKey(%q), and ASCII names kept apart", "e\u0301/x", k, "\u00e9")
	}
	f := newFixture(t)
	r := filepath.Join(wsTemp(t), "r")
	nfc, nfd := "caf\u00e9.js", "cafe\u0301.js"
	whRepo(f, r, map[string]string{"L-001": mistakeLesson}, map[string]string{"inner/" + nfc: "a\n"})
	if _, err := os.Lstat(filepath.Join(r, "inner", nfd)); err != nil {
		t.Skipf("this disk keeps %q and %q apart", nfc, nfd)
	}
	f.git(filepath.Join(r, "inner"), "init", "-q")
	calls := whLsFiles(t)
	if code, errb := whEdit(t, r, filepath.Join(r, "inner", nfd), whRepeat); code != 2 || !strings.Contains(errb, "this edit repeats lesson L-001") {
		t.Errorf("a repeat in the NFD name of a file the outer index tracks in NFC: exit %d, want 2\n%s", code, errb)
	}
	if len(*calls) != 1 {
		t.Errorf("the outer index was asked %d times: %q, want once", len(*calls), *calls)
	}
}

// When the batch fails (here the output cap, for a path that names a big tracked folder), each
// path is asked in a call of its own: the folder's error is its own, the file is still judged.
func TestWorkspaceHooksOuterBatchError(t *testing.T) {
	f := newFixture(t)
	r := filepath.Join(wsTemp(t), "r")
	files := map[string]string{"inner/a.js": "a\n"}
	for i := range 100 {
		files["inner/big/"+strings.Repeat("x", 100)+strconv.Itoa(i)+".js"] = "b\n"
	}
	whRepo(f, r, map[string]string{"L-001": mistakeLesson}, files)
	f.git(filepath.Join(r, "inner"), "init", "-q")
	a := filepath.Join(r, "inner", "a.js")
	putFile(t, a, whRepeat)
	patch := "*** Begin Patch\n*** Update File: " + filepath.Join(r, "inner", "big") + "\n*** Update File: " + a + "\n+" + whRepeat + "*** End Patch\n"
	limitSeam(t, &gitOutCap, 4<<10) // the folder lists over 10 KB, a.js alone a few bytes
	calls := whLsFiles(t)
	code, _, errb := whHook("codex", "post-tool-use", r, map[string]any{"tool_name": "apply_patch", "tool_input": map[string]any{"command": patch}})
	if code != 2 || !strings.Contains(errb, "this edit repeats lesson L-001") || !strings.Contains(errb, "At: inner/a.js:1") {
		t.Errorf("a repeat in inner/a.js, named with a folder the batch cannot list: exit %d, want 2 at inner/a.js\n%s", code, errb)
	}
	want := [][]string{{"ls-files", "-z", "--", "inner/big", "inner/a.js"}, {"ls-files", "-z", "--", "inner/big"}, {"ls-files", "-z", "--", "inner/a.js"}}
	if !slices.EqualFunc(*calls, want, slices.Equal) {
		t.Errorf("the outer index was asked %q, want the batch, then each path: %q", *calls, want)
	}
}

// Check 8: the protections run before any lookup, with no git process, on every path, at any cwd.
func TestWorkspaceHooksProtections(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n", "cli/a.go": "package a\n"})
	app := filepath.Join(ws, "app")
	whRepo(f, app, map[string]string{"L-001": mistakeLesson, "L-002": whLock}, nil)
	os.MkdirAll(filepath.Join(app, ".scarcheck", "state"), 0o700)
	docs := filepath.Join(ws, "docs")
	os.MkdirAll(docs, 0o755)
	plain := filepath.Join(tmp, "plain")
	os.MkdirAll(plain, 0o755)
	key := allowKeyPath()
	allowKey() // the key exists, as after a first grant
	records := recordsDir()

	refused := func(name, agent, cwd string, fields map[string]any, msg string) {
		t.Helper()
		if code, _, errb := whHook(agent, "pre-tool-use", cwd, fields); code != 2 || !strings.Contains(errb, msg) {
			t.Errorf("%s: exit %d, want 2 with %q\n%s", name, code, msg, errb)
		}
	}
	ran := func(name, cwd string, fields map[string]any) {
		t.Helper()
		if code, _, errb := whHook("claude-code", "pre-tool-use", cwd, fields); code != 0 {
			t.Errorf("%s: exit %d, want 0\n%s", name, code, errb)
		}
	}

	pids := countGitStarts(t)
	refused("a Write to the allow key with no home anywhere", "claude-code", plain, whWrite(key), stateMsg)
	refused("cd docs, then a write into the nested state", "claude-code", docs, whBash("echo x > ../app/.scarcheck/state/y"), stateMsg)
	ran("a grep for the text in a repo that is not set up", ws, whBash("grep -rn .scarcheck/state cli/"))
	ran("env -i ls at a folder with no home", plain, whBash("env -i ls"))
	ran("a Write where no path and no cwd has a home", plain, whWrite(filepath.Join(plain, "x.txt")))
	refused("env -i git commit at a folder with no home", "claude-code", plain, whBash("env -i git commit -m x"), envMsg)
	refused("env -i sh -c 'git commit' there", "claude-code", plain, whBash("env -i sh -c 'git commit -m x'"), envMsg)
	refused("a Write to the session records", "claude-code", plain, whWrite(filepath.Join(records, "s.jsonl")), stateMsg)
	refused("echo into the session records", "claude-code", plain, whBash("echo x > '"+filepath.Join(records, "s.jsonl")+"'"), stateMsg)
	if len(*pids) != 0 {
		t.Errorf("the protections started %d git processes", len(*pids))
	}

	refused("a Write to the nested state from the root", "claude-code", ws, whWrite(filepath.Join(app, ".scarcheck", "state", "x")), stateMsg)
	refused("a Write to the nested config", "claude-code", ws, whWrite(filepath.Join(app, ".scarcheck", "config.toml")), configMsg)
	refused("an Edit of the nested local config", "claude-code", app, map[string]any{"tool_name": "Edit",
		"tool_input": map[string]any{"file_path": ".scarcheck/config.local.toml"}}, configMsg)
	refused("echo into the session records from a home", "claude-code", app, whBash("echo x > '"+filepath.Join(records, "s.jsonl")+"'"), stateMsg)
	patch := "*** Begin Patch\n"
	for i := range 8 {
		other := filepath.Join(ws, "r"+string(rune('1'+i)))
		os.MkdirAll(other, 0o755)
		f.git(other, "init", "-q")
		patch += "*** Add File: " + filepath.Join(other, "a.txt") + "\n+x\n"
	}
	patch += "*** Add File: " + filepath.Join(app, ".scarcheck", "state", "x") + "\n+x\n*** End Patch\n"
	refused("an apply_patch naming 8 other work trees, then the nested state", "codex", ws,
		map[string]any{"tool_name": "apply_patch", "tool_input": map[string]any{"command": patch}}, stateMsg)
	if b := fileBytes(filepath.Join(app, ".scarcheck", "state", "events.jsonl")); !strings.Contains(b, `"type":"refused"`) {
		t.Errorf("a refusal at a nested path was not logged in its home:\n%s", b)
	}

	// A nested lesson file that does not parse stops none of them.
	putFile(t, filepath.Join(app, ".scarcheck", "lessons", "L-009.md"), "---\nid: L-009\nrule: [unclosed\n---\n")
	refused("the nested state, with a broken lesson file", "claude-code", ws, whWrite(filepath.Join(app, ".scarcheck", "state", "x")), stateMsg)
	refused("the nested config, with a broken lesson file", "claude-code", ws, whWrite(filepath.Join(app, ".scarcheck", "config.toml")), configMsg)
	os.Remove(filepath.Join(app, ".scarcheck", "lessons", "L-009.md"))

	// A record line edited by hand routes no grant.
	line := sessionLine{Kind: "block", Home: app, Root: app, Lesson: "L-002", Label: "app"}
	line.MAC = line.sign(allowKey(), "forged")
	line.Label = "ap" // edited after it was signed
	b, _ := json.Marshal(line)
	putFile(t, filepath.Join(records, "forged.jsonl"), string(b)+"\n")
	putFile(t, filepath.Join(app, ".scarcheck", "state", "sessions", "forged.json"), `{"blocked":["L-002"]}`)
	_, out, _ := whHook("claude-code", "user-prompt-submit", ws, map[string]any{"session_id": "forged", "prompt": "scar:allow L-002 it is fine"})
	if !strings.Contains(out, "no lesson L-002 blocked anything in this session, so nothing was allowed") ||
		strings.Contains(fileBytes(filepath.Join(app, ".scarcheck", "state", "allowances.jsonl")), "L-002") {
		t.Errorf("a record line with a bad MAC routed a grant:\n%s", out)
	}
}

// HEAD, objects and refs written into .scarcheck/ stop step 1 there, so no .scarcheck/ is noted;
// the two config files are still refused by their names, raw or through a link.
func TestWorkspaceHooksConfigUnderPlantedGitDir(t *testing.T) {
	f := newFixture(t)
	app := filepath.Join(wsTemp(t), "app")
	whRepo(f, app, map[string]string{"L-001": mistakeLesson}, nil)
	for _, p := range []string{"HEAD", "objects/x", "refs/x"} {
		putFile(t, filepath.Join(app, ".scarcheck", p), "x\n")
	}
	if h := mustHome(t, filepath.Join(app, ".scarcheck", "config.toml")); len(h.noted) != 0 {
		t.Fatalf("step 1 noted %q, want none past the planted git folder", h.noted)
	}
	if err := os.Symlink(filepath.Join(app, ".scarcheck", "config.toml"), filepath.Join(app, "cfg")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		fields map[string]any
	}{
		{"a Write of config.toml", whWrite(filepath.Join(app, ".scarcheck", "config.toml"))},
		{"an Edit of config.local.toml, letters changed", map[string]any{"tool_name": "Edit",
			"tool_input": map[string]any{"file_path": ".SCARCHECK/Config.Local.toml"}}},
		{"a Write through a link to config.toml", whWrite(filepath.Join(app, "cfg"))},
	} {
		if code, _, errb := whHook("claude-code", "pre-tool-use", app, c.fields); code != 2 || !strings.Contains(errb, configMsg) {
			t.Errorf("%s: exit %d, want 2 with the config refusal\n%s", c.name, code, errb)
		}
	}
}

// The text of every named path is judged before any is resolved: a protected path after many
// paths that are slow to resolve is refused before step 1 runs for any of them.
func TestWorkspaceHooksDecoysFirst(t *testing.T) {
	newFixture(t)
	ws := wsTemp(t)
	var paths []string
	patch := "*** Begin Patch\n"
	for i := range 300 {
		p := filepath.Join(ws, "d"+strconv.Itoa(i), strings.Repeat("a/", 120)+"x.txt")
		paths = append(paths, p)
		patch += "*** Add File: " + p + "\n+x\n"
	}
	for _, c := range []struct{ last, msg string }{
		{filepath.Join(ws, "app", ".scarcheck", "state", "allowances.jsonl"), stateMsg},
		{filepath.Join(ws, "app", ".scarcheck", "config.toml"), configMsg},
		{allowKeyPath(), stateMsg},
	} {
		j := &hookJob{agent: "codex", event: "pre-tool-use", in: hookInput{Cwd: ws}, homes: map[string]homeHit{}, opened: map[string]openHit{}}
		if msg, at := j.protectFiles(append(slices.Clone(paths), c.last)); msg != c.msg || at != c.last || len(j.homes) != 0 {
			t.Errorf("300 decoys, then %s: refused %q at %s after step 1 for %d folders, want %q at once", c.last, msg, at, len(j.homes), c.msg)
		}
		in := map[string]any{"tool_name": "apply_patch", "tool_input": map[string]any{"command": patch + "*** Add File: " + c.last + "\n+x\n*** End Patch\n"}}
		if code, _, errb := whHook("codex", "pre-tool-use", ws, in); code != 2 || !strings.Contains(errb, c.msg) {
			t.Errorf("an apply_patch with 300 decoys, then %s: exit %d, want 2 with %q\n%s", c.last, code, c.msg, errb)
		}
	}
}

// Check 9, the hook part: agent_allow is the cwd home's; an untracked or borrowed config never sets
// it; a tracked one unchanged at HEAD does (guard); with no home, SCAR_ALLOW for scar or git is refused.
func TestWorkspaceHooksAgentAllow(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	allow := "version = 1\n[guards]\nagent_allow = true\n"
	tracked := filepath.Join(tmp, "tracked")
	f.repo(tracked, map[string]string{".scarcheck/config.toml": allow, ".scarcheck/lessons/L-001.md": whLesson("L-001", mistakeLesson)})
	wt := filepath.Join(tmp, "wt")
	f.git(tracked, "worktree", "add", "-q", wt)
	local := filepath.Join(tmp, "local")
	whLocal(t, f, local, allow, map[string]string{"L-001": mistakeLesson})
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	whRepo(f, filepath.Join(ws, "app"), map[string]string{"L-001": mistakeLesson}, nil)

	for _, c := range []struct {
		name, cwd, cmd string
		want           int
	}{
		{"tracked and unchanged at HEAD", tracked, "SCAR_ALLOW=L-001 npm i", 0},
		{"an untracked config (local only)", local, "SCAR_ALLOW=L-001 npm i", 2},
		{"a borrowed home", wt, "SCAR_ALLOW=L-001 npm i", 2},
		{"a root with no home, a git command", ws, "SCAR_ALLOW=L-001 git commit -m x", 2},
		{"a root with no home, a scar command", ws, "SCAR_ALLOW=L-001 scar check", 2},
		{"a root with no home, no scar or git", ws, "echo SCAR_ALLOW", 0},
	} {
		code, _, errb := whHook("claude-code", "pre-tool-use", c.cwd, whBash(c.cmd))
		if code != c.want || c.want == 2 && !strings.Contains(errb, hsAllowMsg) {
			t.Errorf("%s: exit %d, want %d\n%s", c.name, code, c.want, errb)
		}
	}
}

// Check 10: scar:allow reaches the home that blocked, through the session record and that home's
// state; a qualifier is matched as text; ambiguity writes nothing and names each form.
func TestWorkspaceHooksAllow(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	app, quasar := filepath.Join(ws, "app"), filepath.Join(ws, "quasar")
	whRepo(f, app, map[string]string{"L-001": whLock}, nil)
	whRepo(f, quasar, map[string]string{"L-001": whLock}, nil)
	docs := filepath.Join(ws, "docs")
	os.MkdirAll(docs, 0o755)
	lock := func(repo string) string { return filepath.Join(repo, "src", "package-lock.json") }
	block := func(session, cwd, repo string) (int, string) {
		code, _, errb := whHook("claude-code", "pre-tool-use", cwd, whWith(whWrite(lock(repo)), "session_id", session))
		return code, errb
	}
	allow := func(session, cwd, prompt string) string {
		_, out, _ := whHook("claude-code", "user-prompt-submit", cwd, map[string]any{"session_id": session, "prompt": prompt})
		return out
	}
	grants := func(repo string) int {
		n := 0
		for _, l := range whLines(filepath.Join(repo, ".scarcheck", "state", "allowances.jsonl")) {
			if strings.Contains(l, `"lesson":"L-001"`) {
				n++
			}
		}
		return n
	}

	// One repo: blocked from the root, allowed after cd docs; the retried write passes once.
	if code, errb := block("a", ws, app); code != 2 || !strings.Contains(errb, "Lesson L-001 (app):") || !strings.Contains(errb, "scar:allow app/L-001 <reason>") {
		t.Fatalf("a block in the nested repo from the root: exit %d\n%s", code, errb)
	}
	if out := allow("a", docs, "scar:allow L-001 the lock file is generated"); grants(app) != 1 || !strings.Contains(out, "the user allowed L-001 (../app) once") {
		t.Errorf("scar:allow L-001 after cd docs: %d grants in app\n%s", grants(app), out)
	}
	if code, errb := block("a", docs, app); code != 0 {
		t.Errorf("the retried write: exit %d, want 0\n%s", code, errb)
	}
	if code, errb := block("a", docs, app); code != 2 || !strings.Contains(errb, "blocked this again: L-001 (../app)") {
		t.Errorf("a second retry: exit %d, want 2\n%s", code, errb)
	}
	if out := allow("a", docs, "scar:allow app/L-001 typed as the block printed it"); grants(app) != 2 {
		t.Errorf("scar:allow app/L-001: %d grants in app, want 2\n%s", grants(app), out)
	}
	for _, q := range []string{"../app", "ap"} {
		if out := allow("a", docs, "scar:allow "+q+"/L-001 reason"); grants(app) != 2 || !strings.Contains(out, "names no repo where L-001 blocked") {
			t.Errorf("scar:allow %s/L-001: %d grants in app, want 2 and the reason\n%s", q, grants(app), out)
		}
	}

	// Two repos: nothing written, both forms named; the qualified form grants in that repo only.
	block("b", ws, app)
	block("b", ws, quasar)
	want := "L-001 blocked in 2 repos here. Allow one: scar:allow app/L-001 <reason> or scar:allow quasar/L-001 <reason>"
	if out := allow("b", ws, "scar:allow L-001 reason"); grants(app) != 2 || grants(quasar) != 0 || !strings.Contains(out, want) {
		t.Errorf("L-001 in two repos: grants %d and %d\n%s", grants(app), grants(quasar), out)
	}
	if out := allow("b", ws, "scar:allow quasar/L-001 reason"); grants(app) != 2 || grants(quasar) != 1 {
		t.Errorf("scar:allow quasar/L-001: grants %d and %d\n%s", grants(app), grants(quasar), out)
	}

	// Two worktrees of one home: one grant.
	m := filepath.Join(ws, "m")
	whRepo(f, m, map[string]string{"L-001": whLock}, nil)
	f.git(m, "worktree", "add", "-q", filepath.Join(ws, "w1"))
	f.git(m, "worktree", "add", "-q", filepath.Join(ws, "w2"))
	block("c", ws, filepath.Join(ws, "w1"))
	block("c", ws, filepath.Join(ws, "w2"))
	if out := allow("c", ws, "scar:allow L-001 reason"); grants(m) != 1 {
		t.Errorf("two worktrees of one home: %d grants, want 1\n%s", grants(m), out)
	}

	// The same label printed from two cwds: nothing written, both forms named.
	qa := filepath.Join(ws, "q", "app")
	whRepo(f, qa, map[string]string{"L-001": whLock}, nil)
	block("d", ws, app)
	block("d", filepath.Join(ws, "q"), qa)
	out := allow("d", ws, "scar:allow app/L-001 reason")
	if grants(app) != 2 || grants(qa) != 0 || !strings.Contains(out, "app/L-001 names 2 repos here, so nothing was allowed") || !strings.Contains(out, "scar:allow q/app/L-001 <reason>") {
		t.Errorf("one label for two repos: grants %d and %d\n%s", grants(app), grants(qa), out)
	}

	// No block at a cwd with no home: nothing written, and the hook says so.
	if out := allow("e", ws, "scar:allow L-001 reason"); !strings.Contains(out, "Scarcheck: no lesson L-001 blocked anything in this session, so nothing was allowed.") {
		t.Errorf("no block, no home:\n%s", out)
	}

	// Two parallel blocks both land in the record.
	var wg sync.WaitGroup
	for _, repo := range []string{app, quasar} {
		wg.Add(1)
		go func() { defer wg.Done(); block("p", ws, repo) }()
	}
	wg.Wait()
	n := 0
	for _, l := range readRecord("p") {
		if l.Kind == "block" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("two parallel blocks: %d block lines in the record, want 2", n)
	}
}

// Check 11, the stop part: a worktree session's candidate records its worktree; the main
// checkout's records none; a root session's stop writes nothing.
func TestWorkspaceHooksStopCandidates(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	m := filepath.Join(ws, "m")
	whRepo(f, m, map[string]string{"L-001": mistakeLesson}, nil)
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	tr := filepath.Join(tmp, "t.jsonl")
	putFile(t, tr, `{"type":"user","timestamp":"2026-11-05T10:00:00Z","message":{"role":"user","content":"add a date picker"}}
{"type":"user","timestamp":"2026-11-05T10:01:00Z","message":{"role":"user","content":"no. never use moment, use dayjs."}}
`)
	cands := func() []Candidate {
		var out []Candidate
		for _, l := range whLines(filepath.Join(m, ".scarcheck", "state", "candidates.jsonl")) {
			var c Candidate
			json.Unmarshal([]byte(l), &c)
			out = append(out, c)
		}
		return out
	}
	stop := func(cwd, session string) (int, string) {
		code, out, _ := whHook("claude-code", "stop", cwd, map[string]any{"session_id": session, "transcript_path": tr})
		return code, out
	}
	stop(wt, "w")
	stop(m, "mm")
	id := mustHome(t, wt).worktree
	got := map[string]string{}
	for _, c := range cands() {
		got[c.ID] = c.Tree
	}
	if tree, ok := got["w-2"]; !ok || tree != id || id == "" {
		t.Errorf("the worktree session's candidate: %v, want w-2 with tree %q", got, id)
	}
	if tree, ok := got["mm-2"]; !ok || tree != "" {
		t.Errorf("the main checkout's candidate: %v, want mm-2 with no tree", got)
	}
	before := len(cands())
	if code, out := stop(ws, "root"); code != 0 || out != "" || len(cands()) != before {
		t.Errorf("a root session's stop: exit %d, stdout %q, %d candidates (was %d)", code, out, len(cands()), before)
	}
	if _, err := os.Stat(filepath.Join(ws, ".scarcheck")); err == nil {
		t.Error("a root session's stop wrote a .scarcheck at the root")
	}
}

// Check 12: session start prints the digest when no rules file the agent loads holds the repo's
// block; at a git repo root, repo paths and counts only, with no git process; after a compaction
// there, the digests of the repos the session edited.
func TestWorkspaceHooksSessionStart(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	start := func(agent, cwd, source, session string) string {
		_, out, _ := whHook(agent, "session-start", cwd, map[string]any{"source": source, "session_id": session})
		return out
	}
	own := "<!-- scarcheck:start v1 sha=0123456789ab -->\n## Scarcheck lessons\n<!-- scarcheck:end -->\n"
	named := "# Workspace\n<!-- scarcheck:start v1 sha=0123456789ab repo=app -->\n## Scarcheck lessons\n<!-- scarcheck:end repo=app -->\n"

	empty := filepath.Join(tmp, "empty")
	whRepo(f, empty, map[string]string{"L-001": mistakeLesson}, map[string]string{".scarcheck/config.toml": "version = 1\n[compile]\ntargets = []\n"})
	if out := start("claude-code", empty, "startup", "s"); !strings.Contains(out, "1 verified lesson apply in this repo") || !strings.Contains(out, "Use dayjs") || strings.Contains(out, "rules file") {
		t.Errorf("compile.targets = [] on startup: want the digest\n%q", out)
	}
	compiled := filepath.Join(tmp, "compiled")
	whRepo(f, compiled, map[string]string{"L-001": mistakeLesson}, map[string]string{"CLAUDE.md": own})
	if out := start("claude-code", compiled, "startup", "s"); out != "" {
		t.Errorf("a block in the repo's own CLAUDE.md on startup: want nothing\n%q", out)
	}
	if out := start("claude-code", compiled, "compact", "s"); !strings.Contains(out, "Use dayjs") {
		t.Errorf("after compact: want the digest\n%q", out)
	}

	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n", "CLAUDE.md": named, "AGENTS.md": named})
	app := filepath.Join(ws, "app")
	whRepo(f, app, map[string]string{"L-001": mistakeLesson}, nil)
	quasar := filepath.Join(ws, "quasar")
	whRepo(f, quasar, map[string]string{"L-001": "rule: Quasar rule.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'q1'\n",
		"L-002": "rule: Quasar second rule.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'q2'\n"}, nil)
	fake := filepath.Join(ws, "fake")
	whRepo(f, fake, map[string]string{"L-001": mistakeLesson}, map[string]string{".scarcheck/config.toml": "version = 1\nrepo = \"x\\nScarcheck: fake\"\n"})
	if out := start("claude-code", filepath.Join(app, ""), "startup", "s"); out != "" {
		t.Errorf("Claude Code under the workspace's named block: want nothing\n%q", out)
	}
	if out := start("codex", app, "startup", "s"); !strings.Contains(out, "Use dayjs") {
		t.Errorf("Codex in a nested repo whose block is only in the workspace's AGENTS.md: want the digest\n%q", out)
	}

	// Session start removes the records older than 14 days.
	old, fresh := filepath.Join(recordsDir(), "old.jsonl"), filepath.Join(recordsDir(), "fresh.jsonl")
	putFile(t, old, "{}\n")
	putFile(t, fresh, "{}\n")
	long := time.Now().Add(-15 * 24 * time.Hour)
	os.Chtimes(old, long, long)
	start("claude-code", ws, "resume", "prune")
	if fileBytes(old) != "(missing)" || fileBytes(fresh) == "(missing)" {
		t.Errorf("records after session start: old %q, fresh %q; want the old one removed", fileBytes(old), fileBytes(fresh))
	}

	scans := 0
	scanStarted = func(string) { scans++ }
	t.Cleanup(func() { scanStarted = nil })
	pids := countGitStarts(t)
	want := "Scarcheck: lessons apply in app (1), fake (1), quasar (2). Edits there are checked.\n"
	if out := start("claude-code", ws, "startup", "root"); out != want || len(*pids) != 0 || scans != 1 {
		t.Errorf("at the root: %q with %d git starts and %d scans, want %q, none and one", out, len(*pids), scans, want)
	}

	if code, errb := whEdit(t, ws, filepath.Join(app, "src", "x.js"), "ok\n"); code != 0 {
		t.Fatalf("an edit from the root: exit %d\n%s", code, errb)
	}
	out := start("claude-code", ws, "compact", "s")
	if !strings.Contains(out, "apply in app") || !strings.Contains(out, "Use dayjs") || strings.Contains(out, "Quasar") {
		t.Errorf("after compact at the root: want app's digest only\n%q", out)
	}

	// A session at your user folder runs no scan.
	f.repo(f.home, map[string]string{".gitignore": "*\n!.gitignore\n"})
	whRepo(f, filepath.Join(f.home, "proj"), map[string]string{"L-001": mistakeLesson}, nil)
	scans = 0
	if out := start("claude-code", f.home, "startup", "home"); out != "" || scans != 0 {
		t.Errorf("at the user folder: %q and %d scans, want nothing and none", out, scans)
	}
}

// Check 13: hooks install and uninstall at a workspace root, and the main checkout's local file
// in a worktree.
func TestWorkspaceHooksRootInstall(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	root := func(name string, exclude bool) string {
		ws := filepath.Join(tmp, name)
		f.repo(ws, map[string]string{"README.md": "ws\n"})
		if exclude {
			putFile(t, filepath.Join(ws, ".git", "info", "exclude"), ".claude/settings.local.json\n")
		}
		whRepo(f, filepath.Join(ws, "app"), map[string]string{"L-001": mistakeLesson}, nil)
		return ws
	}
	install := []string{"hooks", "install", "claude-code", "--scope", "local"}
	uninstall := []string{"hooks", "uninstall", "claude-code", "--scope", "local"}

	ws := root("ws", true)
	settings := filepath.Join(ws, ".claude", "settings.local.json")
	orig := "{\"permissions\": {\"allow\": [\"Bash(ls)\"]}}\n"
	putFile(t, settings, orig)
	code, out, errb := whHS(ws, install...)
	if code != 0 || !strings.Contains(out, ".claude/settings.local.json · added 5 hooks") || !strings.Contains(out, `allows "echo scarcheck"`) ||
		!strings.Contains(fileBytes(settings), "scar hook claude-code pre-tool-use") {
		t.Fatalf("install at a root: exit %d\n%s%s", code, out, errb)
	}
	backup, _ := homePath(homeConfig, "hook-backups/"+sha256hex([]byte(settings))[:16]+".json")
	if _, err := os.Stat(backup); err != nil {
		t.Errorf("no backup under the config home: %v", err)
	}
	code, out, errb = whHS(ws, uninstall...)
	if code != 0 || fileBytes(settings) != orig || !strings.Contains(out, "restored the file exactly as it was before install") {
		t.Errorf("uninstall at a root: exit %d, file %q\n%s%s", code, fileBytes(settings), out, errb)
	}
	for _, p := range []string{filepath.Join(ws, "app", ".claude", "settings.local.json"), filepath.Join(f.home, ".claude", "settings.json"), filepath.Join(ws, ".claude", "settings.json")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("uninstall at a root touched %s", p)
		}
	}

	ws2 := root("ws2", false)
	if code, _, errb := whHS(ws2, install...); code != 1 || !strings.Contains(errb, "git does not ignore .claude/settings.local.json here, so Scarcheck would add a file your team sees") ||
		!strings.Contains(errb, "SC041") || fileBytes(filepath.Join(ws2, ".claude", "settings.local.json")) != "(missing)" {
		t.Errorf("a settings file git does not ignore: exit %d\n%s", code, errb)
	}
	ws3 := root("ws3", true)
	elsewhere := filepath.Join(tmp, "elsewhere")
	os.MkdirAll(elsewhere, 0o755)
	symlink(t, elsewhere, filepath.Join(ws3, ".claude"))
	if code, _, errb := whHS(ws3, install...); code == 0 || !strings.Contains(errb, ".claude is a link") || fileBytes(filepath.Join(elsewhere, "settings.local.json")) != "(missing)" {
		t.Errorf("a .claude that is a link: exit %d\n%s", code, errb)
	}
	if code, _, errb := whHS(ws, "hooks", "install", "claude-code", "--scope", "project"); code != 3 || !strings.Contains(errb, "SC003") {
		t.Errorf("--scope project at a root: exit %d, want today's SC003\n%s", code, errb)
	}

	// In a worktree, --scope local is the main checkout's file, and status reports it.
	m := filepath.Join(tmp, "m")
	whRepo(f, m, map[string]string{"L-001": mistakeLesson}, nil)
	putFile(t, filepath.Join(m, ".git", "info", "exclude"), ".claude/settings.local.json\n")
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	mainLocal := filepath.Join(m, ".claude", "settings.local.json")
	if code, out, errb := whHS(wt, install...); code != 0 || !strings.Contains(fileBytes(mainLocal), "scar hook claude-code") ||
		fileBytes(filepath.Join(wt, ".claude", "settings.local.json")) != "(missing)" {
		t.Errorf("install --scope local in a worktree: exit %d, want the main checkout's file\n%s%s", code, out, errb)
	}
	code, out, errb = whHS(wt, "hooks", "status")
	if code != 0 || !strings.Contains(out, "on   "+tilde(mainLocal)+" · 5 hooks") {
		t.Errorf("hooks status in a worktree: exit %d, want the main checkout's local file\n%s%s", code, out, errb)
	}
}

// Section 7, the script: the stock hook blocks a repo with no Scarcheck in its own hooks folder and
// skips it in a global one; install replaces an older stock script there with the right one.
func TestWorkspaceHooksPreCommitScript(t *testing.T) {
	if s := preCommitScript(false); !strings.HasSuffix(s, "\nexec scar check --staged\n") {
		t.Errorf("a repo's own hooks folder:\n%s", s)
	}
	if s := preCommitScript(true); !strings.HasSuffix(s, "\nexec scar check --staged --skip-unset\n") || !strings.Contains(s, preCommitMark) {
		t.Errorf("a global hooks folder:\n%s", s)
	}
	f := newFixture(t)
	tmp := wsTemp(t)
	dir := filepath.Join(tmp, "r")
	f.repo(dir, map[string]string{"README.md": "r\n"})
	global := filepath.Join(tmp, "global-hooks")
	putFile(t, filepath.Join(global, "pre-commit"), preCommitScript(false))
	f.git(dir, "config", "--global", "core.hooksPath", global)
	var out bytes.Buffer
	g := &Global{ui: &UI{out: &out, err: &out}}
	if herr := installPreCommit(g, &Repo{Root: dir}, false, false); herr != nil || fileBytes(filepath.Join(global, "pre-commit")) != preCommitScript(true) {
		t.Errorf("install into a global core.hooksPath: %v\n%s\n%s", herr, fileBytes(filepath.Join(global, "pre-commit")), out.String())
	}
}

// Check 15, installPreCommit's local-only part: only the untracked hooks folder git runs from;
// husky, lefthook, the pre-commit framework and a tracked core.hooksPath are skipped with one line each.
func TestWorkspaceHooksInstallPreCommitLocal(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	var out bytes.Buffer
	g := &Global{ui: &UI{out: &out, err: &out}}
	mk := func(name string, files map[string]string) string {
		dir := filepath.Join(tmp, name)
		f.repo(dir, whWithFiles(files))
		out.Reset()
		return dir
	}
	hook := func(dir string) string { return fileBytes(filepath.Join(dir, ".git", "hooks", "pre-commit")) }
	lines := func(f string) int {
		n := 0
		for _, l := range strings.Split(out.String(), "\n") {
			if strings.Contains(l, f+" · skipped:") {
				n++
			}
		}
		return n
	}

	dir := mk("plain", nil)
	if herr := installPreCommit(g, &Repo{Root: dir}, false, true); herr != nil || hook(dir) != preCommitScript(false) {
		t.Errorf("the untracked hooks folder: %v\n%s", herr, out.String())
	}

	dir = mk("managers", map[string]string{".husky/pre-commit": "npm test\n", "lefthook.yml": "pre-commit:\n", ".pre-commit-config.yaml": "repos: []\n"})
	if herr := installPreCommit(g, &Repo{Root: dir}, false, true); herr != nil {
		t.Fatal(herr.Message)
	}
	for _, m := range []string{".husky", "lefthook.yml", ".pre-commit-config.yaml"} {
		if lines(m) != 1 {
			t.Errorf("%s: %d skip lines, want 1\n%s", m, lines(m), out.String())
		}
	}
	if fileBytes(filepath.Join(dir, ".husky", "pre-commit")) != "npm test\n" || strings.Contains(out.String(), "scarcheck:") {
		t.Errorf("a hook manager's files were changed or a snippet printed:\n%s", out.String())
	}

	dir = mk("tracked", map[string]string{"hooks/README.md": "team hooks\n"})
	f.git(dir, "config", "core.hooksPath", "hooks")
	if herr := installPreCommit(g, &Repo{Root: dir}, false, true); herr != nil || lines("hooks") != 1 ||
		!strings.Contains(out.String(), "git tracks this hooks folder") || fileBytes(filepath.Join(dir, "hooks", "pre-commit")) != "(missing)" {
		t.Errorf("a tracked core.hooksPath: %v\n%s", herr, out.String())
	}
}

func whWithFiles(files map[string]string) map[string]string {
	out := map[string]string{"README.md": "r\n"}
	for k, v := range files {
		out[k] = v
	}
	return out
}

// whCommitter runs a real git commit whose stock hook reaches the scartest scar through a wrapper
// named scar, first on PATH, that records the hook's exit, which git folds into its own.
type whCommitter struct {
	f    *fixture
	env  []string
	exit string
}

func newWHCommitter(t *testing.T, f *fixture) *whCommitter {
	t.Helper()
	real := hsBinary(t, true)
	bin := filepath.Join(wsTemp(t), "bin")
	exit := filepath.Join(bin, "exit")
	writeScript(t, filepath.Join(bin, "scar"), "\""+real+"\" \"$@\"\nc=$?\necho $c > \""+exit+"\"\nexit $c")
	env := append(slices.Clone(f.env), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "SCAR_TEST_HOME="+f.home,
		"XDG_CACHE_HOME="+filepath.Join(f.home, ".cache"), "NO_COLOR=1", "CI=", "GITHUB_ACTIONS=", "SCAR_ALLOW=",
		"CLAUDE_CODE_CHILD_SESSION=", "CODEX_THREAD_ID=")
	return &whCommitter{f: f, env: env, exit: exit}
}

// git runs git in dir with extra environment, failing the test when it fails.
func (c *whCommitter) git(dir string, extra []string, args ...string) {
	c.f.t.Helper()
	cmd := c.f.cmd(dir, args...)
	cmd.Env = append(slices.Clone(c.env), extra...)
	if out, err := cmd.CombinedOutput(); err != nil {
		c.f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// commit runs git commit in dir: whether it landed, its output, and the hook's scar exit ("" when
// scar never ran).
func (c *whCommitter) commit(dir string, extra ...string) (bool, string, string) {
	os.Remove(c.exit)
	before := c.f.git(dir, "rev-parse", "HEAD")
	cmd := c.f.cmd(dir, "commit", "-qm", "change")
	cmd.Env = append(slices.Clone(c.env), extra...)
	out, _ := cmd.CombinedOutput()
	b, _ := os.ReadFile(c.exit)
	return c.f.git(dir, "rev-parse", "HEAD") != before, string(out), strings.TrimSpace(string(b))
}

// Check 6, a repo's own hooks folder, shared with a worktree: a staged repeat in the worktree
// blocks (exit 1); with .scarcheck/ moved aside the commit is blocked (exit 3, guard). The main
// checkout's .scarcheck/ is git-ignored, as acme-storefront's, so the worktree has none of its own.
func TestWorkspacePreCommitOwnHooks(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	c := newWHCommitter(t, f)
	m := filepath.Join(tmp, "m")
	whLocal(t, f, m, "version = 1\n", map[string]string{"L-001": mistakeLesson})
	hook := filepath.Join(m, ".git", "hooks", "pre-commit")
	putFile(t, hook, preCommitScript(false))
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	if _, err := os.Lstat(filepath.Join(wt, ".scarcheck")); !os.IsNotExist(err) {
		t.Fatalf("the worktree has a .scarcheck of its own (%v), so this would not test the main checkout's", err)
	}

	putFile(t, filepath.Join(wt, "src", "b.js"), whRepeat)
	f.git(wt, "add", "src/b.js")
	landed, out, code := c.commit(wt)
	if landed || code != "1" || !strings.Contains(out, "L-001") || !strings.Contains(out, "src/b.js") {
		t.Errorf("a staged repeat in the worktree: landed %v, scar exit %q, want blocked with 1 naming L-001 and src/b.js\n%s", landed, code, out)
	}

	if err := os.Rename(filepath.Join(m, ".scarcheck"), filepath.Join(m, ".scarcheck-aside")); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(m, "c.txt"), "c\n")
	f.git(m, "add", "c.txt")
	landed, out, code = c.commit(m)
	if landed || code != "3" || !strings.Contains(out, "SC003") || strings.Contains(out, "lesson checks skipped") {
		t.Errorf(".scarcheck/ moved aside: landed %v, scar exit %q, want blocked with 3 and SC003\n%s", landed, code, out)
	}
}

// Check 6, a global core.hooksPath: a repo with no Scarcheck commits with the skip line (exit 0);
// a set-up repo committed with a custom GIT_INDEX_FILE, or with objects/info/alternates, is
// blocked (exit 3).
func TestWorkspacePreCommitGlobalHooks(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	c := newWHCommitter(t, f)
	plain := filepath.Join(tmp, "plain")
	f.repo(plain, map[string]string{"README.md": "r\n"})
	set := filepath.Join(tmp, "set")
	whRepo(f, set, map[string]string{"L-001": mistakeLesson}, nil)
	alt := filepath.Join(tmp, "alt")
	whRepo(f, alt, map[string]string{"L-001": mistakeLesson}, nil)
	other := filepath.Join(tmp, "other")
	f.repo(other, map[string]string{"o.txt": "o\n"})
	// Set last: the fixture's own commits must not run the hook with whatever scar is on PATH.
	global := filepath.Join(tmp, "global-hooks")
	putFile(t, filepath.Join(global, "pre-commit"), preCommitScript(true))
	if err := os.Chmod(filepath.Join(global, "pre-commit"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.git(tmp, "config", "--global", "core.hooksPath", global)

	putFile(t, filepath.Join(plain, "b.js"), whRepeat)
	f.git(plain, "add", "b.js")
	landed, out, code := c.commit(plain)
	if !landed || code != "0" || !strings.Contains(out, "scarcheck: "+plain+" is not set up, lesson checks skipped") || strings.Contains(out, "SC003") {
		t.Errorf("a repo with no Scarcheck: landed %v, scar exit %q, want committed with 0 and the skip line\n%s", landed, code, out)
	}

	idx := "GIT_INDEX_FILE=" + filepath.Join(tmp, "other-index")
	c.git(set, []string{idx}, "read-tree", "HEAD")
	putFile(t, filepath.Join(set, "c.txt"), "c\n")
	c.git(set, []string{idx}, "add", "c.txt")
	landed, out, code = c.commit(set, idx)
	if landed || code != "3" || !strings.Contains(out, "SC002") || !strings.Contains(out, "cannot read the index git is committing") {
		t.Errorf("a custom GIT_INDEX_FILE: landed %v, scar exit %q, want blocked with 3 and SC002\n%s", landed, code, out)
	}

	putFile(t, filepath.Join(alt, ".git", "objects", "info", "alternates"), filepath.Join(other, ".git", "objects")+"\n")
	putFile(t, filepath.Join(alt, "c.txt"), "c\n")
	f.git(alt, "add", "c.txt")
	landed, out, code = c.commit(alt)
	if landed || code != "3" || !strings.Contains(out, "SC002") || !strings.Contains(out, "objects/info/alternates is there, so git would read another repo") {
		t.Errorf("objects/info/alternates: landed %v, scar exit %q, want blocked with 3 and SC002\n%s", landed, code, out)
	}
}

func whMedian(ds []time.Duration) time.Duration {
	slices.Sort(ds)
	return ds[len(ds)/2]
}

// Check 21: step 1 on a path with no home takes under 1 ms, median of 20.
func TestWorkspaceSpeedStep1(t *testing.T) {
	newFixture(t)
	plain := filepath.Join(wsTemp(t), "a", "b", "c")
	os.MkdirAll(plain, 0o755)
	p := filepath.Join(plain, "x.txt")
	var ds []time.Duration
	for range 20 {
		start := time.Now()
		h, err := findHome(p)
		ds = append(ds, time.Since(start))
		if err != nil || h.tree != "" {
			t.Fatalf("findHome on a path with no repo: tree %q, %v", h.tree, err)
		}
	}
	if m := whMedian(ds); m >= time.Millisecond {
		t.Errorf("step 1 on a path with no home takes %s, median of 20; want under 1 ms", m)
	}
}

// Check 21: runHook for a Write whose path and cwd have no home takes under 5 ms, median of 20, and
// starts no git process (guard for the git count).
func TestWorkspaceSpeedHookNoHome(t *testing.T) {
	newFixture(t)
	plain := filepath.Join(wsTemp(t), "plain")
	os.MkdirAll(plain, 0o755)
	pids := countGitStarts(t)
	var ds []time.Duration
	for range 20 {
		start := time.Now()
		code, out, errb := whHook("claude-code", "pre-tool-use", plain, whWrite(filepath.Join(plain, "x.txt")))
		ds = append(ds, time.Since(start))
		if code != 0 || out != "" || errb != "" {
			t.Fatalf("a Write with no home: exit %d, stdout %q, stderr %q; want 0 and nothing", code, out, errb)
		}
	}
	if len(*pids) != 0 {
		t.Errorf("a Write with no home started %d git processes, want none", len(*pids))
	}
	if m := whMedian(ds); m >= 5*time.Millisecond {
		t.Errorf("runHook for a Write with no home takes %s, median of 20; want under 5 ms", m)
	}
}

// Check 21: a root session's Write of a nested file starts exactly one git process.
func TestWorkspaceSpeedRootGitStarts(t *testing.T) {
	f := newFixture(t)
	ws := filepath.Join(wsTemp(t), "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	app := filepath.Join(ws, "app")
	whRepo(f, app, map[string]string{"L-001": mistakeLesson}, map[string]string{"src/a.js": "a\n"})
	pids := countGitStarts(t)
	code, out, errb := whHook("claude-code", "pre-tool-use", ws, whWrite(filepath.Join(app, "src", "b.js")))
	if code != 0 || out != "" || errb != "" {
		t.Errorf("a root session's Write of a nested file: exit %d, stdout %q, stderr %q; want 0 and nothing", code, out, errb)
	}
	if len(*pids) != 1 {
		t.Errorf("a root session's Write of a nested file started %d git processes, want exactly 1", len(*pids))
	}
}

// Check 15, end to end: scar init --local with husky present skips husky with one line and changes
// none of its files; with husky's own core.hooksPath it writes no hook there either.
func TestWorkspaceInitHusky(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	tmp := wsTemp(t)
	init := []string{"--no-input", "init", "--local", "--yes", "--no-import"}
	const huskyHook = "npm test\n"
	skip := func(out, f, why string) int {
		return strings.Count(out, f+" · skipped: "+why+", and Scarcheck is local only here\n")
	}
	mk := func(name string) string {
		dir := filepath.Join(tmp, name)
		f.repo(dir, map[string]string{".husky/pre-commit": huskyHook, "package.json": "{}\n"})
		putFile(t, filepath.Join(dir, ".git", "info", "exclude"), ".claude/settings.local.json\n")
		return dir
	}

	r := mk("r")
	out, code := wsRun(t, r, init...)
	if code != 0 || skip(out, ".husky", "your team shares its hooks") != 1 ||
		!strings.Contains(out, "Local only: git ignores .scarcheck/. Its lessons stay on this machine.") {
		t.Fatalf("scar init --local with husky: exit %d, want 0 with one husky skip line\n%s", code, out)
	}
	if got := fileBytes(filepath.Join(r, ".husky", "pre-commit")); got != huskyHook {
		t.Errorf("husky's pre-commit changed:\n%s", got)
	}
	if got := fileBytes(filepath.Join(r, ".git", "hooks", "pre-commit")); got != preCommitScript(false) {
		t.Errorf("the untracked hooks folder git runs from has no stock script:\n%s", got)
	}
	if st := f.git(r, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Errorf("git status after scar init --local with husky:\n%s", st)
	}

	h := mk("h")
	putFile(t, filepath.Join(h, ".husky", "_", ".gitignore"), "*\n")
	f.git(h, "config", "core.hooksPath", ".husky/_")
	out, code = wsRun(t, h, init...)
	if code != 0 || skip(out, ".husky", "your team shares its hooks") != 1 || skip(out, ".husky/_", "it is husky's hooks folder") != 1 {
		t.Fatalf("scar init --local with husky's core.hooksPath: exit %d, want 0 with the husky skip lines\n%s", code, out)
	}
	for _, p := range []string{filepath.Join(h, ".husky", "_", "pre-commit"), filepath.Join(h, ".git", "hooks", "pre-commit")} {
		if got := fileBytes(p); got != "(missing)" {
			t.Errorf("scar init --local wrote %s:\n%s", p, got)
		}
	}
	if got := fileBytes(filepath.Join(h, ".husky", "pre-commit")); got != huskyHook {
		t.Errorf("husky's pre-commit changed:\n%s", got)
	}
	if st := f.git(h, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Errorf("git status after scar init --local with husky's core.hooksPath:\n%s", st)
	}
}

// scar init --local --hooks pre-commit installs no Claude Code hook, so it needs no ignore rule for
// .claude/settings.local.json; the default hooks still do.
func TestInitLocalPreCommitNeedsNoIgnore(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	tmp := wsTemp(t)
	init := []string{"--no-input", "init", "--local", "--yes", "--no-import"}
	a := filepath.Join(tmp, "a")
	f.repo(a, map[string]string{"x.txt": "x\n"})
	if out, code := wsRun(t, a, append(init, "--hooks", "pre-commit")...); code != 0 {
		t.Fatalf("scar init --local --hooks pre-commit: exit %d, want 0\n%s", code, out)
	}
	b := filepath.Join(tmp, "b")
	f.repo(b, map[string]string{"x.txt": "x\n"})
	if out, code := wsRun(t, b, init...); code == 0 || !strings.Contains(out, "SC041") {
		t.Errorf("scar init --local with Claude Code hooks and no ignore rule: exit %d, want SC041\n%s", code, out)
	}
}
