package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestEndToEnd drives a temp git repo through the whole local loop:
// init -> learn --from-commit -> compile -> pre-commit check -> agent session -> guard.
func TestEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	bin := filepath.Join(tmp, "bin")
	// The repo is used through a symlink, as on macOS where t.TempDir is under /var -> /private/var:
	// git reports the resolved root, agents send the unresolved cwd. Every OS runs that case now.
	repo := filepath.Join(tmp, "repo")
	for _, d := range []string{home, bin, filepath.Join(tmp, "real-repo")} {
		os.MkdirAll(d, 0o755)
	}
	if err := os.Symlink(filepath.Join(tmp, "real-repo"), repo); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-tags", "hstest", "-o", filepath.Join(bin, "hs"), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	t.Setenv("HOME", home)         // never touch the real ~/.claude or ~/.codex
	t.Setenv("HS_TEST_HOME", home) // the home hs's git reads, in place of GIT_CONFIG_GLOBAL
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config")) // the allow key on Linux; on macOS HOME isolates it (~/Library/Application Support)
	for _, k := range []string{"CI", "GITHUB_ACTIONS", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "CLAUDE_CODE_CHILD_SESSION", "CODEX_THREAD_ID", "HINDSIGHT_API", "HS_TOKEN"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	sh := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	write := func(name, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755)
		if err := os.WriteFile(filepath.Join(repo, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hs := func(want int, args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", repo, "--no-input"}, args...), &out, &errb)
		if code != want {
			t.Fatalf("hs %v: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", args, code, want, out.String(), errb.String())
		}
		return out.String() + errb.String()
	}
	hook := func(agent, event, input string) (int, string, string) {
		var out, errb bytes.Buffer
		code := runHook(agent, event, strings.NewReader(input), &out, &errb, true)
		return code, out.String(), errb.String()
	}

	sh("git", "init", "-q", "-b", "main")
	sh("git", "config", "user.email", "alex@example.com")
	sh("git", "config", "user.name", "Alex")
	write("CLAUDE.md", "# Project\n\n- Always run the tests before you push.\n")
	write("src/a.js", "import m from \"moment\"\n")
	write("package-lock.json", "{}\n")
	sh("git", "add", "-A")
	sh("git", "commit", "-qm", "start")

	// init: config, imported draft, hooks.
	out := hs(0, "init", "--yes", "--hooks", "claude-code,pre-commit")
	for _, w := range []string{"Created", "Imported     1 draft", ".claude/settings.json · added 5 hooks", ".git/hooks/pre-commit"} {
		if !strings.Contains(out, w) {
			t.Fatalf("init output lacks %q:\n%s", w, out)
		}
	}
	hs(0, "init") // idempotent
	sh("git", "add", "-A")
	sh("git", "commit", "-qm", "hs init")

	// learn from a fix commit: grep check must fail before, pass after.
	write("src/a.js", "import d from \"dayjs\"\n")
	sh("git", "commit", "-qam", "Replace moment with dayjs")
	out = hs(0, "learn", "--from-commit", "HEAD", "--rule", "Use dayjs, not moment.", "--check", `grep:from "moment"@*.js`, "--yes")
	if !strings.Contains(out, "L-002 verified") || !strings.Contains(out, "check fails, as it should") {
		t.Fatalf("learn:\n%s", out)
	}
	parent := strings.TrimSpace(sh("git", "rev-parse", "--short=7", "HEAD^"))
	if b, _ := os.ReadFile(filepath.Join(repo, ".hindsight/lessons/L-002.md")); !strings.Contains(strings.ReplaceAll(string(b), `"`, ""), "before: {commit: "+parent+", result: fail}") { // an all-digit sha is quoted
		t.Fatalf("proof.before should be the parent %s:\n%s", parent, b)
	}
	// A check that never caught the mistake stays a draft (HS010, exit 1).
	out = hs(1, "learn", "--from-commit", "HEAD", "--rule", "No lodash.", "--check", "grep:lodash", "--yes")
	if !strings.Contains(out, "HS010") {
		t.Fatalf("unverifiable lesson:\n%s", out)
	}

	// compile: verified lessons only, user text kept.
	hs(0, "compile")
	claude, _ := os.ReadFile(filepath.Join(repo, "CLAUDE.md"))
	if !strings.Contains(string(claude), "Always run the tests before you push.") || !strings.Contains(string(claude), "L-002") || strings.Contains(string(claude), "No lodash") {
		t.Fatalf("CLAUDE.md:\n%s", claude)
	}
	hs(0, "compile", "--check")

	// pre-commit: a repeat stops the commit; an allow with a reason lets it through.
	write("src/b.js", "import m from \"moment\"\n")
	sh("git", "add", "src/b.js")
	out = hs(1, "check", "--staged")
	if !strings.Contains(out, "src/b.js:1:10") {
		t.Fatalf("check:\n%s", out)
	}
	cmd := exec.Command("git", "commit", "-qm", "repeat")
	cmd.Dir = repo
	if b, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(b), "L-002") {
		t.Fatalf("pre-commit did not stop the commit: %v\n%s", err, b)
	}
	write("src/b.js", "// hs:allow L-002 parsing legacy exports\nimport m from \"moment\"\n")
	sh("git", "add", "src/b.js")
	sh("git", "commit", "-qm", "allowed repeat")

	// An agent session: correction, bad and good commands, then the fix commit.
	time.Sleep(1100 * time.Millisecond) // git log --since has second resolution
	tr := filepath.Join(home, "session.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	os.WriteFile(tr, []byte(strings.ReplaceAll(`{"type":"user","timestamp":"NOW","message":{"role":"user","content":"add zod"}}
{"type":"assistant","timestamp":"NOW","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"npm install zod"}}]}}
{"type":"user","timestamp":"NOW","message":{"role":"user","content":"no. this repo uses pnpm. never npm."}}
{"type":"assistant","timestamp":"NOW","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"pnpm add zod"}}]}}
`, "NOW", now)), 0o644)
	stop := `{"session_id":"7f3c0000","transcript_path":"` + tr + `","cwd":"` + repo + `","hook_event_name":"Stop"}`
	if code, so, _ := hook("claude-code", "stop", stop); code != 0 || so != "" {
		t.Fatalf("stop before the fix: %d %q", code, so)
	}
	preIn := `{"session_id":"7f3c0000","cwd":"` + repo + `","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"git commit -qm fix"}}`
	if code, _, se := hook("claude-code", "pre-tool-use", preIn); code != 0 {
		t.Fatalf("pre: %d %s", code, se)
	}
	sh("git", "rm", "-q", "package-lock.json")
	sh("git", "commit", "-qm", "fix: use pnpm, drop package-lock.json")
	if code, _, se := hook("claude-code", "post-tool-use", strings.Replace(preIn, "PreToolUse", "PostToolUse", 1)); code != 0 {
		t.Fatalf("post: %d %s", code, se)
	}
	code, so, _ := hook("claude-code", "stop", stop)
	if code != 0 || strings.Contains(so, "fixed it") || strings.Contains(so, "recorded") || !strings.Contains(so, "did not record") || !strings.Contains(so, "hs learn --from-commit") {
		t.Fatalf("stop after the commit: %d %q", code, so)
	}
	if _, so, _ := hook("claude-code", "stop", stop); so != "" {
		t.Fatalf("suggested twice: %q", so)
	}
	out = hs(1, "learn", "--from-session", "--yes")
	if strings.Contains(out, "verified ·") || !strings.Contains(out, "did not record") {
		t.Fatalf("learn --from-session verified from HEAD movement:\n%s", out)
	}
	// The guard under test is a lesson the person wrote. The hook did not verify one.
	write(".hindsight/lessons/L-004.md", "---\nid: L-004\nrule: Use pnpm.\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [package-lock.json]\n  - block-command: '^npm install\\b'\n    instead: \"pnpm add {args}\"\n---\nUse pnpm.\n")

	// The guard blocks the bad command (exit 2), lets the good one run, and honors a user allow once.
	pre := func(session, c string) (int, string) {
		code, _, se := hook("claude-code", "pre-tool-use", `{"session_id":"`+session+`","cwd":"`+repo+`","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"`+c+`"}}`)
		return code, se
	}
	if code, se := pre("s1", "npm install lodash"); code != 2 || !strings.Contains(se, "Lesson L-004") || !strings.Contains(se, "Instead: pnpm add lodash") {
		t.Fatalf("guard: %d\n%s", code, se)
	}
	if code, se := pre("s1", "npm install lodash"); code != 2 || !strings.Contains(se, "blocked this again") {
		t.Fatalf("repeat block: %d %s", code, se)
	}
	if code, _ := pre("s1", "pnpm add lodash"); code != 0 {
		t.Fatal("good command blocked")
	}
	hook("claude-code", "user-prompt-submit", `{"session_id":"s1","cwd":"`+repo+`","hook_event_name":"UserPromptSubmit","prompt":"hs:allow L-004 one legacy script"}`)
	if code, _ := pre("s1", "npm install lodash"); code != 0 {
		t.Fatal("user allow not honored")
	}
	if code, _ := pre("s1", "npm install lodash"); code != 2 {
		t.Fatal("allow must be used once")
	}
	// An agent cannot allow itself through the command line.
	if code, _ := pre("s2", "HS_ALLOW=L-004 npm install lodash"); code != 2 {
		t.Fatal("HS_ALLOW in an agent command must not bypass the guard")
	}

	// Codex: apply_patch that creates a forbidden file is blocked before it runs.
	patch := `{"session_id":"c1","cwd":"` + repo + `","hook_event_name":"PreToolUse","tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch\n*** Add File: package-lock.json\n+{}\n*** End Patch"}}`
	if code, _, se := hook("codex", "pre-tool-use", patch); code != 2 || !strings.Contains(se, "write package-lock.json") {
		t.Fatalf("codex apply_patch guard: %d\n%s", code, se)
	}

	// A conflicting lesson is held back from rules files.
	write(".hindsight/lessons/L-005.md", "---\nid: L-005\nrule: Use npm ci for installs.\nscope: repo\nstatus: verified\nchecks:\n  - command: \"true\"\n---\n")
	out = hs(0, "lessons", "ls")
	if !strings.Contains(out, "L-005  ⇄ conflict") {
		t.Fatalf("conflict not listed:\n%s", out)
	}
	hs(0, "compile")
	claude, _ = os.ReadFile(filepath.Join(repo, "CLAUDE.md"))
	if strings.Contains(string(claude), "npm ci") || !strings.Contains(string(claude), "L-004") {
		t.Fatalf("conflict compiled:\n%s", claude)
	}

	// Uninstall leaves no trace: install created the settings file, so uninstall deletes it.
	hs(0, "hooks", "uninstall", "claude-code")
	if settings, err := os.ReadFile(filepath.Join(repo, ".claude", "settings.json")); err == nil {
		t.Fatalf("uninstall left the file install created:\n%s", settings)
	}
	// Nothing in this flow needed the network: no sync state was written.
	if _, err := os.Stat(filepath.Join(home, ".config", "hindsight", "auth.json")); err == nil {
		t.Fatal("auth state written")
	}
}
