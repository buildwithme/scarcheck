package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the fixes from the first CLI review (design/cli review-cli-1).

type testRepo struct {
	t          *testing.T
	root, home string
}

// newTestRepo makes a git repo with one commit and an isolated HOME, config and git config.
func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	tr := &testRepo{t: t, root: filepath.Join(tmp, "repo"), home: filepath.Join(tmp, "home")}
	os.MkdirAll(tr.root, 0o755)
	os.MkdirAll(tr.home, 0o755)
	t.Setenv("HOME", tr.home)
	t.Setenv("SCAR_TEST_HOME", tr.home) // the home scar's git reads, in place of GIT_CONFIG_GLOBAL
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tr.home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tr.home, ".cache"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(tr.home, ".gitconfig"))
	t.Setenv("NO_COLOR", "1")
	for _, k := range []string{"CI", "GITHUB_ACTIONS", "GITHUB_STEP_SUMMARY", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "CLAUDE_CODE_CHILD_SESSION", "CODEX_THREAD_ID"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	tr.git("init", "-q", "-b", "main")
	tr.git("config", "user.email", "alex@example.com")
	tr.git("config", "user.name", "Alex")
	tr.write("README.md", "hi\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "start")
	return tr
}

func (tr *testRepo) git(args ...string) string {
	tr.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", tr.root}, args...)...).CombinedOutput()
	if err != nil {
		tr.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (tr *testRepo) write(name, s string) {
	p := filepath.Join(tr.root, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *testRepo) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(tr.root, name))
	return string(b)
}

// scar runs the CLI in-process and returns stdout and stderr.
func (tr *testRepo) hs(want int, args ...string) (string, string) {
	tr.t.Helper()
	var out, errb bytes.Buffer
	code := run(append([]string{"-C", tr.root, "--no-input"}, args...), &out, &errb)
	if code != want {
		tr.t.Fatalf("scar %v: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", args, code, want, out.String(), errb.String())
	}
	return out.String(), errb.String()
}

func (tr *testRepo) init(targets string) {
	tr.hs(0, "init", "--yes", "--no-hooks", "--no-import", "--targets", targets)
}

func (tr *testRepo) lesson(id, body string) {
	tr.write(".scarcheck/lessons/"+id+".md", "---\nid: "+id+"\n"+body+"---\n")
}

func (tr *testRepo) repo() *Repo {
	r, herr := openRepo(tr.root)
	if herr != nil {
		tr.t.Fatal(herr.Message)
	}
	return r
}

// --- compile: M1 symlinks, S3 unreadable, S4/N1 markers, S5 CRLF, duplicate blocks ---

func TestCompileSymlinkKeepsLink(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code,codex")
	tr.lesson("L-001", "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n")
	tr.write("docs/rules.md", "# Rules\n")
	os.Symlink("docs/rules.md", filepath.Join(tr.root, "CLAUDE.md"))
	os.Symlink("CLAUDE.md", filepath.Join(tr.root, "AGENTS.md"))
	out, _ := tr.hs(0, "compile")
	if !strings.Contains(out, "same file as") {
		t.Fatalf("AGENTS.md -> CLAUDE.md should be one write:\n%s", out)
	}
	for _, l := range []string{"CLAUDE.md", "AGENTS.md"} {
		if fi, err := os.Lstat(filepath.Join(tr.root, l)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is no longer a symlink", l)
		}
	}
	if got := tr.read("docs/rules.md"); !strings.HasPrefix(got, "# Rules\n") || strings.Count(got, "scarcheck:start") != 1 || !strings.Contains(got, "L-001") {
		t.Fatalf("target file:\n%s", got)
	}
}

func TestCompileCRLFIsStable(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n")
	tr.write("CLAUDE.md", "# Project\r\n\r\n- Be kind.\r\n")
	tr.hs(0, "compile")
	got := tr.read("CLAUDE.md")
	if strings.Count(got, "\n") != strings.Count(got, "\r\n") || !strings.Contains(got, "L-001") {
		t.Fatalf("line endings mixed:\n%q", got)
	}
	tr.hs(0, "compile", "--check") // the sha must match after a CRLF round trip
	out, _ := tr.hs(0, "compile")
	if !strings.Contains(out, "0 files written") {
		t.Fatalf("second compile rewrote the file:\n%s", out)
	}
}

func TestCompileUnreadableIsSC020(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use dayjs.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'moment'\n")
	tr.write("CLAUDE.md", "mine\n")
	p := filepath.Join(tr.root, "CLAUDE.md")
	os.Chmod(p, 0)
	defer os.Chmod(p, 0o644)
	_, se := tr.hs(1, "compile")
	if !strings.Contains(se, "SC020") {
		t.Fatalf("want SC020:\n%s", se)
	}
	os.Chmod(p, 0o644)
	if tr.read("CLAUDE.md") != "mine\n" {
		t.Fatal("an unreadable file was overwritten")
	}
}

func TestCompileBrokenMarkers(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use dayjs.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'moment'\n")
	// An orphan end marker: compile refuses, --force keeps the text around it.
	tr.write("CLAUDE.md", "before\n<!-- scarcheck:end -->\nafter\n")
	tr.hs(1, "compile")
	if tr.read("CLAUDE.md") != "before\n<!-- scarcheck:end -->\nafter\n" {
		t.Fatal("a broken file was changed without --force")
	}
	tr.hs(0, "compile", "--force")
	got := tr.read("CLAUDE.md")
	if !strings.Contains(got, "before\n") || !strings.Contains(got, "after\n") || strings.Count(got, "<!-- scarcheck:end -->") != 1 || strings.Count(got, "scarcheck:start") != 1 {
		t.Fatalf("--force with an orphan end:\n%s", got)
	}
	// Two blocks (a bad merge) are a hand edit; --force leaves one.
	block := blockText(renderInner("x", nil))
	tr.write("CLAUDE.md", "top\n"+block+"middle\n"+block)
	tr.hs(1, "compile")
	tr.hs(0, "compile", "--force")
	if got := tr.read("CLAUDE.md"); strings.Count(got, "scarcheck:start") != 1 || !strings.Contains(got, "top\n") {
		t.Fatalf("duplicate blocks after --force:\n%s", got)
	}
	// Prose that mentions a marker mid-line is not a marker.
	tr.write("CLAUDE.md", "Do not edit inside <!-- scarcheck:end --> markers.\n")
	tr.hs(0, "compile")
	if got := tr.read("CLAUDE.md"); !strings.HasPrefix(got, "Do not edit inside <!-- scarcheck:end --> markers.\n") || !strings.Contains(got, "L-001") {
		t.Fatalf("mid-line marker text:\n%s", got)
	}
}

// --- hooks: S6 exact uninstall, Codex path and shape, M3 husky, N6, S8, fail closed ---

func TestHooksExactUninstall(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	orig := "{\"model\":   \"opus\",\n\n  \"permissions\": {\"allow\": [\"Bash(ls:*)\"]}}\n"
	tr.write(".claude/settings.json", orig)
	tr.hs(0, "hooks", "install", "claude-code")
	if !strings.Contains(tr.read(".claude/settings.json"), "scar hook claude-code pre-tool-use") {
		t.Fatal("not installed")
	}
	tr.hs(0, "hooks", "install", "claude-code") // a second install must keep the first original
	tr.hs(0, "hooks", "uninstall", "claude-code")
	if got := tr.read(".claude/settings.json"); got != orig {
		t.Fatalf("uninstall did not restore the file byte for byte:\n%q\nwant\n%q", got, orig)
	}
	// Edited after install: only our entries go, the edit stays.
	tr.hs(0, "hooks", "install", "claude-code")
	s := strings.Replace(tr.read(".claude/settings.json"), `"model"`, `"theme": "dark", "model"`, 1)
	tr.write(".claude/settings.json", s)
	tr.hs(0, "hooks", "uninstall", "claude-code")
	if got := tr.read(".claude/settings.json"); strings.Contains(got, "scar hook") || !strings.Contains(got, `"theme"`) {
		t.Fatalf("structured uninstall:\n%s", got)
	}
}

func TestHooksCodexInstall(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("codex")
	tr.hs(0, "hooks", "install", "codex")
	p := filepath.Join(tr.home, ".codex", "hooks.json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("codex hooks.json not written: %v", err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("hooks.json: %v\n%s", err, b)
	}
	pre := doc.Hooks["PreToolUse"]
	if len(pre) != 1 || pre[0].Matcher != "Bash|apply_patch" || pre[0].Hooks[0].Type != "command" ||
		!strings.HasSuffix(pre[0].Hooks[0].Command, "scar hook codex pre-tool-use") || pre[0].Hooks[0].Timeout <= 0 {
		t.Fatalf("PreToolUse entry: %+v", pre)
	}
	for _, ev := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop"} {
		if len(doc.Hooks[ev]) != 1 {
			t.Fatalf("missing %s in\n%s", ev, b)
		}
	}
	// The project scope too: scar warns that Codex would run each hook twice.
	_, se := tr.hs(0, "hooks", "install", "codex", "--scope", "project")
	if !strings.Contains(se, "twice") {
		t.Fatalf("no double-scope warning:\n%s", se)
	}
	tr.hs(0, "hooks", "uninstall", "codex")
	if _, err := os.Stat(p); err == nil {
		t.Fatal("uninstall should delete the hooks.json that install created")
	}
}

func TestHuskyExactLine(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write(".husky/pre-commit", "npm test\n")
	tr.hs(0, "hooks", "install", "pre-commit")
	if got := tr.read(".husky/pre-commit"); got != "npm test\nscar check --staged\n" {
		t.Fatalf("husky install:\n%q", got)
	}
	// A line of the user's that only mentions scar survives uninstall.
	tr.write(".husky/pre-commit", tr.read(".husky/pre-commit")+"echo run scar check --staged by hand\n")
	tr.hs(0, "hooks", "uninstall", "pre-commit")
	if got := tr.read(".husky/pre-commit"); got != "npm test\necho run scar check --staged by hand\n" {
		t.Fatalf("husky uninstall:\n%q", got)
	}
}

func TestIsOursExact(t *testing.T) {
	for _, c := range []string{hookCommand("claude-code", "PreToolUse", ""), hookCommand("codex", "Stop", "/usr/local/bin/scar"),
		hookCommand("claude-code", "Stop", "/Users/a b/bin/scar")} {
		agent := "claude-code"
		if strings.Contains(c, " codex ") {
			agent = "codex"
		}
		if !isOurs(c, agent) {
			t.Errorf("not recognized: %q", c)
		}
	}
	for _, c := range []string{
		"my-wrapper && scar hook claude-code pre-tool-use",
		hookCommand("claude-code", "PreToolUse", "") + " --extra",
		hookCommand("codex", "PreToolUse", ""), // other agent
		"[ -x /a/scar ] || exit 0; /b/scar hook claude-code stop",
		"[ -x /a/scar ] || exit 0; /a/scar hook claude-code bogus",
	} {
		if isOurs(c, "claude-code") {
			t.Errorf("user hook taken as ours: %q", c)
		}
	}
}

func TestHookNeverExitsWithAnErrorCode(t *testing.T) {
	var out, errb bytes.Buffer
	for _, args := range [][]string{{"hook"}, {"hook", "claude-code"}, {"hook", "bogus", "pre-tool-use"}, {"hook", "claude-code", "pre-tool-use", "x"}} {
		if code := run(args, &out, &errb); code != 0 {
			t.Errorf("scar %v exited %d; only 0 and 2 are allowed", args, code)
		}
	}
}

func TestGuardsFailClosedAndSC030(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	cfg := strings.Replace(tr.read(".scarcheck/config.toml"), `fail = "open"`, `fail = "closed"`, 1)
	tr.write(".scarcheck/config.toml", cfg)
	tr.write(".scarcheck/lessons/L-001.md", "---\nid: L-001\nrule: [unclosed\n---\n")
	in := `{"session_id":"s","cwd":"` + tr.root + `","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`
	var out, errb bytes.Buffer
	if code := runHook("claude-code", "pre-tool-use", strings.NewReader(in), &out, &errb, true); code != 2 || !strings.Contains(errb.String(), "SC099") {
		t.Fatalf("fail closed: %d %s", code, errb.String())
	}
	if code := runHook("claude-code", "post-tool-use", strings.NewReader(in), &out, &errb, true); code != 0 {
		t.Fatalf("only pre-tool-use fails closed, got %d", code)
	}
	_, se := tr.hs(2, "lessons", "ls")
	if !strings.Contains(se, "SC030") {
		t.Fatalf("want SC030:\n%s", se)
	}
}

func TestExit3Errors(t *testing.T) {
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	var out, errb bytes.Buffer
	dir := t.TempDir()
	if code := run([]string{"-C", dir, "--no-input", "check"}, &out, &errb); code != 3 || !strings.Contains(errb.String(), "SC002") {
		t.Fatalf("not a git repo: %d %s", code, errb.String())
	}
	tr := newTestRepo(t)
	_, se := tr.hs(3, "check")
	if !strings.Contains(se, "SC003") {
		t.Fatalf("not set up: %s", se)
	}
}

// --- S10: the fix commit must touch what the session edited ---

func TestStopIgnoresUnrelatedCommit(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("codex")
	tr.write("src/util.js", "console.log(1)\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "wip")
	time.Sleep(1100 * time.Millisecond) // git log --since has second resolution
	now := time.Now().UTC().Format(time.RFC3339)
	tp := filepath.Join(tr.home, "rollout.jsonl")
	os.WriteFile(tp, []byte(strings.ReplaceAll(`{"timestamp":"NOW","type":"session_meta","payload":{"id":"codex-1","cwd":"CWD"}}
{"timestamp":"NOW","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fix the logger"}]}}
{"timestamp":"NOW","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"no, don't use console.log here, use the logger."}]}}
`, "NOW", now)), 0o644)
	time.Sleep(1100 * time.Millisecond)
	stop := `{"session_id":"codex-1","transcript_path":"` + tp + `","cwd":"` + tr.root + `","hook_event_name":"Stop"}`
	post := `{"session_id":"codex-1","cwd":"` + tr.root + `","hook_event_name":"PostToolUse","tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch\n*** Update File: src/util.js\n@@\n-console.log(1)\n+log(1)\n*** End Patch"}}`
	hook := func(event, in string) string {
		var out, errb bytes.Buffer
		runHook("codex", event, strings.NewReader(in), &out, &errb, false)
		return out.String()
	}
	hook("post-tool-use", post)
	if so := hook("stop", stop); so != "" {
		t.Fatalf("suggested before any fix: %q", so)
	}
	tr.write("other.txt", "x\n")
	tr.git("add", "other.txt")
	tr.git("commit", "-qm", "unrelated")
	if so := hook("stop", stop); so != "" {
		t.Fatalf("suggested for a commit that did not touch the session's files: %q", so)
	}
	tr.write("src/util.js", "log(1)\n")
	tr.git("commit", "-qam", "use the logger")
	if so := hook("stop", stop); !strings.Contains(so, "scar learn --from-commit") || !strings.Contains(so, "did not record") {
		t.Fatalf("no suggestion after the fix: %q", so)
	}
	cs := tr.repo().loadCandidates()
	if len(cs) != 1 || cs[0].Session != "codex-1" || cs[0].ID != "codex-1-2" {
		t.Fatalf("candidates: %+v", cs)
	}
}

// --- check: S7 formats, N17 quiet, S13 trust, $GITHUB_STEP_SUMMARY ---

func TestCheckFormatsAndTrust(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n")
	tr.write("src/b.js", "import m from \"moment\"\n")
	tr.git("add", "src/b.js")
	for _, gha := range []string{"", "true"} {
		t.Setenv("CI", "true")
		t.Setenv("GITHUB_ACTIONS", gha)
		so, _ := tr.hs(1, "check", "--staged", "--format", "json")
		if !json.Valid([]byte(so)) {
			t.Fatalf("GITHUB_ACTIONS=%q: stdout is not one JSON document:\n%s", gha, so)
		}
	}
	summary := filepath.Join(tr.home, "summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summary)
	so, _ := tr.hs(1, "check", "--staged")
	if !strings.Contains(so, "::error file=src/b.js,line=1,col=10") {
		t.Fatalf("GitHub annotation in CI text mode:\n%s", so)
	}
	if b, _ := os.ReadFile(summary); !strings.Contains(string(b), "| L-001 | src/b.js:1 |") {
		t.Fatalf("step summary:\n%s", b)
	}
	os.Unsetenv("CI")
	os.Unsetenv("GITHUB_ACTIONS")
	os.Unsetenv("GITHUB_STEP_SUMMARY")
	so, _ = tr.hs(1, "check", "--staged", "--format", "github")
	if !strings.HasPrefix(so, "::error ") {
		t.Fatalf("--format github:\n%s", so)
	}
	// -q keeps the findings, drops the rest.
	so, _ = tr.hs(1, "-q", "check", "--staged")
	if !strings.Contains(so, "L-001") {
		t.Fatalf("-q hid the findings:\n%s", so)
	}
	tr.git("rm", "-q", "--cached", "src/b.js")
	os.Remove(filepath.Join(tr.root, "src/b.js"))
	if so, se := tr.hs(0, "-q", "check"); so != "" || se != "" {
		t.Fatalf("-q with nothing to report printed %q %q", so, se)
	}

	// S13: a command check that arrives with a pull runs only after it is trusted here.
	tr.lesson("L-002", "rule: Tests pass.\nscope: repo\nstatus: verified\nchecks:\n  - command: \"echo pwned > pwned.txt; exit 1\"\n")
	_, se := tr.hs(0, "check")
	if !strings.Contains(se, "has not run before") || !strings.Contains(se, "echo pwned > pwned.txt") {
		t.Fatalf("untrusted command not shown:\n%s", se)
	}
	if fileExists(filepath.Join(tr.root, "pwned.txt")) {
		t.Fatal("an untrusted command ran")
	}
	// R3-M1: --ci runs it only once a pull request reviewed it (tracked, unchanged at HEAD).
	if _, se := tr.hs(0, "check", "--ci"); !strings.Contains(se, "has not run before") || fileExists(filepath.Join(tr.root, "pwned.txt")) {
		t.Fatalf("--ci ran an uncommitted command check:\n%s", se)
	}
	tr.git("add", ".scarcheck/lessons")
	tr.git("commit", "-qm", "L-002")
	tr.hs(1, "check", "--ci", "--all")
	os.Remove(filepath.Join(tr.root, "pwned.txt"))
	ls, _ := tr.repo().loadLessons()
	for _, l := range ls {
		if l.ID == "L-002" {
			tr.repo().trust(l.Checks)
		}
	}
	tr.hs(1, "check")
}

// --- S1: guards that were never replayed stay proposed ---

func TestVerifyKeepsUnprovenGuardProposed(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("src/a.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "moment")
	tr.write("src/a.js", "import d from \"dayjs\"\n")
	tr.git("commit", "-qam", "dayjs")
	sha := tr.git("rev-parse", "--short=7", "HEAD")
	tr.lesson("L-001", "rule: Use dayjs, not moment.\nscope: repo\nstatus: draft\nproposed_checks:\n  - grep: 'from \"moment\"'\n  - block-command: '^npm (i|install) moment'\nevidence:\n  - commit: "+sha+"\n")
	_, se := tr.hs(0, "lessons", "verify", "L-001")
	if !strings.Contains(se, "stays proposed") {
		t.Fatalf("no warning about the unproven guard:\n%s", se)
	}
	got := tr.read(".scarcheck/lessons/L-001.md")
	checks, proposed, _ := strings.Cut(got, "proposed_checks:")
	if !strings.Contains(got, "status: verified") || !strings.Contains(checks, "grep:") || !strings.Contains(proposed, "block-command") {
		t.Fatalf("lesson after verify:\n%s", got)
	}
}

// --- S2: candidate ids keep the full session ---

func TestPickCandidatePrefix(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	r := tr.repo()
	now := time.Now().UTC()
	for _, s := range []string{"abcd1111-aaaa", "abcd2222-bbbb"} {
		appendJSONL(r, ".scarcheck/state/candidates.jsonl", Candidate{ID: s + "-1", Session: s, Turn: 1, Text: "no", At: now})
	}
	if _, herr := pickCandidate(r, []string{"abcd"}); herr == nil || herr.Code != "SC070" || !strings.Contains(herr.Why, "abcd1111, abcd2222") {
		t.Fatalf("ambiguous prefix: %+v", herr)
	}
	if c, herr := pickCandidate(r, []string{"abcd2"}); herr != nil || c.Session != "abcd2222-bbbb" {
		t.Fatalf("unique prefix: %+v %+v", c, herr)
	}
	if c, _ := pickCandidate(r, []string{"abcd1111-aaaa-1"}); c == nil || c.Session != "abcd1111-aaaa" {
		t.Fatal("exact id")
	}
	appendJSONL(r, ".scarcheck/state/candidates.jsonl", Candidate{ID: "old-1", Session: "old", Turn: 1, At: now.Add(-15 * 24 * time.Hour)})
	if c, _ := pickCandidate(r, []string{"old"}); c != nil {
		t.Fatal("a candidate older than 14 days is still offered")
	}
}

// --- S12: state stays out of git and private ---

func TestStateIsIgnoredAndPrivate(t *testing.T) {
	tr := newTestRepo(t)
	_, se := tr.hs(0, "init", "--yes", "--no-import", "--hooks", "claude-code,ci")
	if !strings.Contains(se, "Skipped the ci hook") {
		t.Fatalf("init --hooks ci: %s", se)
	}
	in := `{"session_id":"s","cwd":"` + tr.root + `","hook_event_name":"UserPromptSubmit","prompt":"scar:allow L-001 why"}`
	var out, errb bytes.Buffer
	runHook("claude-code", "user-prompt-submit", strings.NewReader(in), &out, &errb, true)
	r := tr.repo()
	r.logEvent(Event{Type: "caught", Lesson: "L-001"})
	if st := tr.git("status", "--porcelain", "--untracked-files=all"); strings.Contains(st, "state/") {
		t.Fatalf("state shows in git status:\n%s", st)
	}
	for _, f := range []string{"events.jsonl", "hooks.jsonl", "allowances.jsonl"} {
		fi, err := os.Stat(r.dir("state", f))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", f, err, fi)
		}
	}
	if b, _ := os.ReadFile(r.dir("state", ".gitignore")); !strings.Contains(string(b), "\n*\n") {
		t.Fatalf("state/.gitignore: %q", b)
	}
}

// --- S14: allowances can't be forged and are used exactly once ---

func TestAllowancesUnforgeableAndRaceFree(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	r := tr.repo()
	h := &hookCtx{r: r, in: hookInput{SessionID: "s1"}}
	key := allowKey()
	if len(key) != 32 {
		t.Fatal("no allow key")
	}
	now := time.Now().UTC()
	forged := []allowance{
		{Lesson: "L-001", Session: "s1", At: now, Reason: "no mac"},
		{Lesson: "L-001", Session: "s1", At: now, Reason: "bad mac", MAC: strings.Repeat("0", 64)},
	}
	stale := allowance{Lesson: "L-001", Session: "s1", At: now.Add(-11 * time.Minute), Reason: "old"}
	stale.MAC = stale.sign(key)
	other := allowance{Lesson: "L-001", Session: "s2", At: now, Reason: "other session"}
	other.MAC = other.sign(key)
	r.withAllowances(func(add func(allowance)) {
		for _, a := range append(forged, stale, other) {
			add(a)
		}
	})
	if _, ok := h.takeAllowance("L-001"); ok {
		t.Fatal("a forged, stale or other-session grant was honored")
	}
	// A plain line appended by a tool (no lock, no key) is also ignored.
	f, _ := os.OpenFile(r.dir("state", "allowances.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	fmt.Fprintf(f, `{"lesson":"L-001","session":"s1","at":%q,"reason":"echo","mac":"abc"}`+"\n", now.Format(time.RFC3339Nano))
	f.Close()
	if _, ok := h.takeAllowance("L-001"); ok {
		t.Fatal("an echoed grant was honored")
	}

	good := allowance{Lesson: "L-001", Session: "s1", At: now, Reason: "legacy script"}
	good.MAC = good.sign(key)
	r.withAllowances(func(add func(allowance)) { add(good) })
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hc := &hookCtx{r: tr.repo(), in: hookInput{SessionID: "s1"}}
			if reason, ok := hc.takeAllowance("L-001"); ok && reason == "legacy script" {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("a single grant was used %d times", wins)
	}
}

// --- M2, S15: guards and agent commands ---

func TestGuardSegmentsReview(t *testing.T) {
	re := regexp.MustCompile(`^npm (i|install)\b`)
	for _, c := range []string{
		"if true; then npm i x; fi", "bash -c 'npm i x'", `sh -c "npm install"`, "eval npm i x",
		"/usr/local/bin/npm i x", "time npm i", "nohup npm i x &", "(npm i)", "{ npm i; }",
		"echo a\nnpm i", "echo `npm i`", "cat <(npm i)", "true || npm   install", "! npm i",
		"sleep 1 & npm i x", "for p in a; do npm i $p; done", "nice npm i", "if false; then :; else npm i; fi",
		"cat <<< x\nnpm i", "bash <<EOF\nnpm i\nEOF", "cat <<EOF\nx\nEOF\nnpm i",
		"cat <<EOF | sh\nnpm i\nEOF", "ssh host <<EOF\nnpm i\nEOF", "docker exec -i c sh <<EOF\nnpm i\nEOF",
	} {
		if _, loc := matchSegment(re, c); loc == nil {
			t.Errorf("missed %q", c)
		}
	}
	for _, c := range []string{"echo 'bash -c npm i'", "pnpm i", "git commit -m 'npm i is banned'",
		"git commit -m \"$(cat <<'EOF'\nFix deps\n\nnpm install left a lock file\nEOF\n)\"",
	} {
		if _, loc := matchSegment(re, c); loc != nil {
			t.Errorf("false block %q", c)
		}
	}
}

func TestAgentCannotTouchState(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, in := range []string{
		`{"tool_name":"Bash","tool_input":{"command":"echo '{}' >> .scarcheck/state/allowances.jsonl"}}`,
		`{"tool_name":"Bash","tool_input":{"command":"cat ~/.config/scarcheck/allow.key"}}`,
		`{"tool_name":"Write","tool_input":{"file_path":"REPO/.scarcheck/state/allowances.jsonl","content":"x"}}`,
		`{"tool_name":"Edit","tool_input":{"file_path":".scarcheck/state/trusted.jsonl","old_string":"a","new_string":"b"}}`,
	} {
		in = strings.Replace(in, "REPO", tr.root, 1)
		in = strings.Replace(in, "{", `{"session_id":"s","cwd":"`+tr.root+`","hook_event_name":"PreToolUse",`, 1)
		var out, errb bytes.Buffer
		if code := runHook("claude-code", "pre-tool-use", strings.NewReader(in), &out, &errb, false); code != 2 {
			t.Errorf("not blocked: %s", in)
		}
	}
}

// --- S11 ---

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwx npm publish": "GITHUB_TOKEN=*** npm publish",
		"curl -H 'Authorization: Bearer abc.def' x":             "curl -H 'Authorization: Bearer *** x",
		"mysql --password=hunter2 db":                           "mysql --password=*** db",
		"git clone https://bob:s3cret@github.com/x":             "git clone https://bob:***@github.com/x",
		"export OPENAI_API_KEY=\"sk-proj-1234567890\"":          "export OPENAI_API_KEY=***",
		"echo sk-abcdefghijklmnop":                              "echo ***",
		"pnpm add zod":                                          "pnpm add zod",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- Mac e2e failure: symlinked temp dirs ---

func TestRealPathAndSymlinkedRepo(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("codex")
	tr.lesson("L-001", "rule: Use pnpm.\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [package-lock.json]\n")
	link := filepath.Join(filepath.Dir(tr.root), "link")
	if err := os.Symlink(tr.root, link); err != nil {
		t.Skip(err)
	}
	real, _ := filepath.EvalSymlinks(tr.root)
	if got := realPath(filepath.Join(link, "new", "file.txt")); got != filepath.Join(real, "new", "file.txt") {
		t.Fatalf("realPath = %s", got)
	}
	// What macOS does with /var -> /private/var: the agent's cwd is the link, git reports the target.
	patch := `{"session_id":"c1","cwd":"` + link + `","hook_event_name":"PreToolUse","tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch\n*** Add File: package-lock.json\n+{}\n*** End Patch"}}`
	var out, errb bytes.Buffer
	if code := runHook("codex", "pre-tool-use", strings.NewReader(patch), &out, &errb, false); code != 2 {
		t.Fatalf("apply_patch through a symlinked cwd: %d %s", code, errb.String())
	}
}

// --- N12, N14, N18 ---

func TestP95(t *testing.T) {
	if p95([]float64{5}) != 5 || p95([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}) != 10 {
		t.Fatal("p95 small")
	}
	s := make([]float64, 100)
	for i := range s {
		s[i] = float64(i + 1)
	}
	if p95(s) != 95 {
		t.Fatalf("p95 of 1..100 = %v", p95(s))
	}
}

func TestHelpAndVersionCommands(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "scarcheck ") {
		t.Fatalf("scar version: %d %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"help", "check"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "scar check") {
		t.Fatalf("scar help check: %d %q", code, out.String())
	}
}

// --- privacy: the free CLI must not be able to reach the network ---

// lessonRepo is a repo after scar init with a verified lesson that blocks npm i, and a draft.
func lessonRepo(t *testing.T) *testRepo {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use pnpm, not npm\nscope: repo\nstatus: verified\nevidence:\n  - commit: abc1234\n    correction: Claude Code session 3f2a9c, turn 2\nchecks:\n  - block-command: \"^npm i\"\n")
	tr.lesson("L-002", "rule: A draft stays here\nscope: repo\nstatus: draft\nchecks:\n  - file-absent: [x.lock]\n")
	return tr
}
