package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buildwithme/hindsight/cli/cloud"
)

// --- managed blocks ---

func TestSpliceAppendsAndKeepsUserText(t *testing.T) {
	user := "# Project\n\nMy own rules.\n"
	out, edited, _ := splice(user, "- L-001 rule\n")
	if edited || !strings.HasPrefix(out, user) || !strings.Contains(out, "- L-001 rule\n"+endMark) {
		t.Fatalf("bad first splice:\n%s", out)
	}
	// Text after the block survives a recompile with new content.
	out += "tail text\n"
	out2, edited, _ := splice(out, "- L-002 other\n")
	if edited || !strings.HasPrefix(out2, user) || !strings.HasSuffix(out2, "tail text\n") || strings.Contains(out2, "L-001") {
		t.Fatalf("bad recompile:\n%s", out2)
	}
	// Same content is byte-identical (no churn).
	out3, _, _ := splice(out2, "- L-002 other\n")
	if out3 != out2 {
		t.Fatal("recompile with same content changed the file")
	}
}

func TestSpliceDetectsHandEdit(t *testing.T) {
	out, _, _ := splice("", "- L-001 rule\n")
	edited := strings.Replace(out, "L-001 rule", "L-001 my edit", 1)
	got, hand, _ := splice(edited, "- L-002 new\n")
	if !hand || got != edited {
		t.Fatal("hand edit inside the block was not detected or was overwritten")
	}
	forced := forceSplice(edited, "- L-002 new\n")
	if strings.Contains(forced, "my edit") || !strings.Contains(forced, "L-002 new") {
		t.Fatalf("force did not replace the block:\n%s", forced)
	}
	// A broken block (start without end) is never rewritten silently.
	broken := "<!-- hindsight:start v1 sha=000000000000 -->\nstuff\n"
	if _, hand, _ := splice(broken, "x\n"); !hand {
		t.Fatal("broken markers not treated as hand edited")
	}
	if out := forceSplice(broken, "x\n"); !strings.HasSuffix(out, endMark+"\nstuff\n") {
		t.Fatalf("--force on a broken block lost the text after it:\n%s", out)
	}
}

// --- lessons, conflicts, expiry ---

func lesson(id, rule string, checks ...Check) *Lesson {
	return &Lesson{ID: id, Rule: rule, Scope: "repo", Status: "verified", State: "verified", Checks: checks}
}

func TestConflictsAndExpiry(t *testing.T) {
	a := lesson("L-001", "Use yarn workspaces for new packages.")
	b := lesson("L-002", "Use pnpm. Never npm or yarn in this repo.")
	c := lesson("L-003", "Use dayjs, not moment.")
	c.ReviewAfter = "2020-01-01"
	ls := []*Lesson{a, b, c}
	deriveStates(ls, time.Now())
	if b.State != "conflict" || a.State != "verified" {
		t.Fatalf("want newer L-002 in conflict, got a=%s b=%s", a.State, b.State)
	}
	if c.State != "stale" {
		t.Fatalf("expired lesson state = %s", c.State)
	}
	// file-absent of a lockfile forbids its tool.
	d := lesson("L-004", "Keep lockfiles tidy.", Check{FileAbsent: []string{"package-lock.json"}})
	e := lesson("L-005", "Run npm ci in CI.")
	e.Rule = "Use npm ci for installs."
	if cs := findConflicts([]*Lesson{d, e}); len(cs) != 1 || cs[0].word != "npm" {
		t.Fatalf("lockfile conflict not found: %+v", cs)
	}
	if cs := findConflicts([]*Lesson{c, lesson("L-006", "Use pnpm.")}); len(cs) != 0 {
		t.Fatalf("unrelated lessons conflict: %+v", cs)
	}
}

func TestLessonRoundTrip(t *testing.T) {
	l := lesson("L-007", "Use dayjs, not moment.", Check{Grep: `from "moment"`, Paths: []string{"*.ts"}}, Check{BlockCommand: `^npm i\b`, Instead: "pnpm add {args}"})
	l.Body = "Why it matters.\n\nFix: use dayjs"
	data := l.Marshal()
	got, err := parseLesson("L-007.md", data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Rule != l.Rule || len(got.Checks) != 2 || got.Checks[1].Instead != "pnpm add {args}" || got.Fix() != "use dayjs" {
		t.Fatalf("round trip lost data: %+v", got)
	}
	if _, err := parseLesson("bad.md", []byte("no front matter")); err == nil {
		t.Fatal("bad lesson parsed")
	}
}

func TestGlob(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"*.js", "a.js", true}, {"*.js", "src/deep/a.js", true}, {"src/**/*.ts", "src/a/b/c.ts", true},
		{"src/**/*.ts", "lib/a.ts", false}, {"package-lock.json", "apps/web/package-lock.json", true},
		{"src/*.ts", "src/a/b.ts", false},
	}
	for _, c := range cases {
		if got := globMatch(c.pat, c.path); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v", c.pat, c.path, got)
		}
	}
}

// --- checks ---

func TestGrepCheckAndAllow(t *testing.T) {
	l := lesson("L-010", "Use dayjs.", Check{Grep: `moment\(`})
	files := map[string]string{
		"a.ts": "x\nconst d = moment()\n",
		"b.ts": "// hs:allow L-010 legacy date parsing\nconst d = moment()\n",
		"c.ts": "const d = moment() // hs:allow L-010\n",
	}
	dir := t.TempDir()
	var names []string
	for n, s := range files {
		os.WriteFile(filepath.Join(dir, n), []byte(s), 0o644)
		names = append(names, n)
	}
	cr := &checkRun{tree: workTree{root: dir, files: names}, files: names}
	fs, err := evalCheck(l.Checks[0], l, cr)
	if err != nil {
		t.Fatal(err)
	}
	byFile := map[string]Finding{}
	for _, f := range fs {
		byFile[f.File] = f
	}
	if f, ok := byFile["a.ts"]; !ok || f.Line != 2 || f.Column != 11 {
		t.Fatalf("a.ts finding wrong: %+v", fs)
	}
	if _, ok := byFile["b.ts"]; ok {
		t.Fatal("allowed line was reported")
	}
	if f, ok := byFile["c.ts"]; !ok || !strings.Contains(f.Message, "needs a reason") {
		t.Fatalf("allow without a reason must be reported: %+v", fs)
	}
	if len(cr.allowed) != 1 {
		t.Fatalf("allowed = %+v", cr.allowed)
	}
}

func TestFileAbsentAndCommandChecks(t *testing.T) {
	l := lesson("L-011", "Use pnpm.", Check{FileAbsent: []string{"package-lock.json"}})
	cr := &checkRun{files: []string{"apps/web/package-lock.json", "src/a.ts"}}
	fs, _ := evalCheck(l.Checks[0], l, cr)
	if len(fs) != 1 || fs[0].File != "apps/web/package-lock.json" {
		t.Fatalf("file-absent: %+v", fs)
	}
	dir := t.TempDir()
	cr = &checkRun{dir: dir, timeout: 2 * time.Second, commands: true}
	if fs, err := evalCheck(Check{Command: "exit 0"}, l, cr); err != nil || len(fs) != 0 {
		t.Fatalf("passing command: %v %+v", err, fs)
	}
	if fs, err := evalCheck(Check{Command: "echo boom; exit 3"}, l, cr); err != nil || len(fs) != 1 {
		t.Fatalf("failing command: %v %+v", err, fs)
	}
	cr.timeout = 100 * time.Millisecond
	if _, err := evalCheck(Check{Command: "sleep 2"}, l, cr); err == nil {
		t.Fatal("timeout must be an error (cannot run), not a pass")
	}
}

// --- transcripts ---

func writeFile(t *testing.T, name, s string) string {
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const claudeFixture = `{"type":"user","sessionId":"7f3c","timestamp":"2026-10-21T10:00:00Z","message":{"role":"user","content":"add zod"}}
{"type":"assistant","timestamp":"2026-10-21T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"ok"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"npm install zod"}}]}}
{"type":"user","timestamp":"2026-10-21T10:00:06Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"added 1 package"}]}}
{"type":"user","isMeta":true,"timestamp":"2026-10-21T10:00:07Z","message":{"role":"user","content":"<command-name>/clear</command-name>"}}
{"type":"user","isSidechain":true,"timestamp":"2026-10-21T10:00:07Z","message":{"role":"user","content":"subagent prompt, not human"}}
{"type":"user","timestamp":"2026-10-21T10:01:00Z","message":{"role":"user","content":[{"type":"text","text":"no. this repo uses pnpm. never npm."}]}}
{"type":"assistant","timestamp":"2026-10-21T10:01:05Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"pnpm add zod"}}]}}
`

func TestParseClaudeTranscript(t *testing.T) {
	p := writeFile(t, "s.jsonl", claudeFixture+`{"type":"user","message":{"role":"user","content":"partial`)
	ch, err := parseTranscript(p, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.turns) != 2 || ch.turns[1].Text != "no. this repo uses pnpm. never npm." || ch.turns[1].N != 2 {
		t.Fatalf("turns = %+v", ch.turns)
	}
	if len(ch.calls) != 2 || ch.calls[0].Command != "npm install zod" || ch.calls[1].AfterTurn != 2 {
		t.Fatalf("calls = %+v", ch.calls)
	}
	if ch.offset != int64(len(claudeFixture)) {
		t.Fatalf("offset %d should stop before the partial line (%d)", ch.offset, len(claudeFixture))
	}
	// Reading on from the offset sees only new lines and keeps counting turns.
	os.WriteFile(p, []byte(claudeFixture+`{"type":"user","message":{"role":"user","content":"thanks"}}`+"\n"), 0o644)
	ch2, _ := parseTranscript(p, ch.offset, 2)
	if len(ch2.turns) != 1 || ch2.turns[0].N != 3 {
		t.Fatalf("incremental read: %+v", ch2.turns)
	}
}

func TestParseCodexTranscript(t *testing.T) {
	fix := `{"timestamp":"2026-10-21T10:00:00Z","type":"session_meta","payload":{"id":"019a"}}
{"timestamp":"2026-10-21T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd</environment_context>"}]}}
{"timestamp":"2026-10-21T10:00:02Z","type":"event_msg","payload":{"type":"user_message","message":"install deps"}}
{"timestamp":"2026-10-21T10:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"install deps"}]}}
{"timestamp":"2026-10-21T10:00:03Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"npm install\"]}"}}
{"timestamp":"2026-10-21T10:00:04Z","type":"event_msg","payload":{"type":"user_message","message":"don't use npm here, always use pnpm"}}
{"timestamp":"2026-10-21T10:00:05Z","type":"response_item","payload":{"type":"local_shell_call","action":{"type":"exec","command":["pnpm","install"]}}}
{"timestamp":"2026-10-21T10:00:06Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"pnpm test\"}"}}
`
	ch, err := parseTranscript(writeFile(t, "r.jsonl", fix), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.turns) != 2 || ch.turns[0].Text != "install deps" || ch.turns[1].N != 2 {
		t.Fatalf("turns = %+v", ch.turns)
	}
	var cmds []string
	for _, c := range ch.calls {
		cmds = append(cmds, c.Command)
	}
	if strings.Join(cmds, "|") != "npm install|pnpm install|pnpm test" {
		t.Fatalf("calls = %v", cmds)
	}
}

func TestIsCorrection(t *testing.T) {
	yes := []string{"no. this repo uses pnpm. never npm.", "don't hand-roll retries, use p-retry", "Stop using moment, we use dayjs"}
	no := []string{"add zod to the project", "thanks, looks good", "no worries", "can you explain this function?", strings.Repeat("no, use x. ", 80)}
	for _, s := range yes {
		if !isCorrection(s) {
			t.Errorf("missed correction %q", s)
		}
	}
	for _, s := range no {
		if isCorrection(s) {
			t.Errorf("false correction %q", s[:min(len(s), 40)])
		}
	}
}

// --- settings files ---

func TestSettingsMergeKeepsUserHooks(t *testing.T) {
	src := `{
  "model": "opus",
  "hooks": {
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "my-guard.sh"}]}]
  },
  "permissions": {"allow": ["Bash(ls:*)"]}
}`
	root, err := parseJSON([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	before := string(root.marshal())
	if n := addOurs(root, "claude-code", ""); n != 5 {
		t.Fatalf("added %d", n)
	}
	out := string(root.marshal())
	if !strings.Contains(out, "my-guard.sh") || !strings.Contains(out, "hs hook claude-code pre-tool-use") || strings.Contains(out, `\u003e`) {
		t.Fatalf("merge broke settings:\n%s", out)
	}
	if strings.Index(out, `"model"`) > strings.Index(out, `"hooks"`) {
		t.Fatal("key order not kept")
	}
	removed, kept := removeOurs(root, "claude-code")
	if removed != 5 || kept != 1 {
		t.Fatalf("removed %d kept %d", removed, kept)
	}
	if string(root.marshal()) != before {
		t.Fatalf("uninstall did not restore the file:\n%s\nwant\n%s", root.marshal(), before)
	}
	if _, err := parseJSON([]byte(`{"hooks": [}`)); err == nil || !strings.Contains(err.Error(), "Line 1") {
		t.Fatalf("parse error without position: %v", err)
	}
}

func TestGuardSegments(t *testing.T) {
	re := regexp.MustCompile(`^npm (i|install)\b`)
	for _, c := range []string{"npm i zod", "cd web && npm install", "FOO=1 HS_ALLOW=L-1 npm i x", "true; sudo npm install -g x", "echo $(npm i)"} {
		if _, loc := matchSegment(re, c); loc == nil {
			t.Errorf("missed %q", c)
		}
	}
	for _, c := range []string{"pnpm add zod", "echo npm install", "npmx i"} {
		if _, loc := matchSegment(re, c); loc != nil {
			t.Errorf("false block %q", c)
		}
	}
}

func TestPreCommitKeepsUserHooks(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	g := &Global{ui: &UI{out: io.Discard, err: io.Discard}}
	r := &Repo{Root: root}
	p := filepath.Join(root, ".git", "hooks", "pre-commit")
	mine := "#!/bin/sh\nnpm test\nhs check --staged\n"
	os.WriteFile(p, []byte(mine), 0o755)
	if err := installPreCommit(g, r, false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != mine {
		t.Fatalf("a hook that already runs hs was rewritten:\n%s", b)
	}
	os.WriteFile(p, []byte("#!/bin/sh\nnpm test\n"), 0o755)
	os.WriteFile(p+".local", []byte("older"), 0o755)
	if err := installPreCommit(g, r, false); err == nil {
		t.Fatal("must refuse to overwrite pre-commit.local")
	}
	if b, _ := os.ReadFile(p + ".local"); string(b) != "older" {
		t.Fatal("pre-commit.local was overwritten")
	}
}

// visible tells a typed escape from the character (a backslash is shown as \\), shows the blank
// characters hiddenRune lets through, and is applied once: PrintError and Warn do not escape a
// backslash again. visibleSource keeps tabs and backslashes.
func TestVisibleEscapes(t *testing.T) {
	typed := `a\u200bb`
	if got, want := visible(typed), `a\\u200bb`; got != want {
		t.Errorf("visible(%q) = %q, want %q", typed, got, want)
	}
	for _, r := range []rune{0x200b, 0x115f, 0x1160, 0x3164, 0xffa0, 0x2800, 0x034f, 0x180b, 0x17b4, 0xe0001} {
		want := fmt.Sprintf(`\u%04x`, r)
		if r > 0xffff {
			want = fmt.Sprintf(`\U%08x`, r)
		}
		if got := visible(string(r)); got != want {
			t.Errorf("visible(U+%04X) = %q, want %q", r, got, want)
		}
	}
	if got := visible("\tz é"); got != `\tz é` {
		t.Errorf("visible(tab) = %q", got)
	}
	if got := visibleSource("\tx\\y\x1b"); got != "\tx\\y\\x1b" {
		t.Errorf("visibleSource = %q, want a tab and a backslash kept", got)
	}
	var errb strings.Builder
	u := &UI{out: io.Discard, err: &errb}
	name := `a\b` + "\x1b"
	u.PrintError(&HSError{Message: visible(name) + " failed", Why: "It names " + visible(name) + "."})
	u.Warn(visible(name)+" skipped", "Because of "+visible(name)+".")
	if s := errb.String(); strings.Contains(s, `\\\\`) || strings.Count(s, `a\\b\x1b`) != 4 {
		t.Errorf("printers escaped the escapes again:\n%s", s)
	}
}

// Server text in a message is escaped once where the message is built: a problem title or a
// network error (a TLS error can carry the certificate's names) cannot add a line or drive the
// terminal. A title is prose, so its backslash stays one.
func TestServerTextEscaped(t *testing.T) {
	tr := newTestRepo(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		problem(w, 403, map[string]any{"title": `Forbidden C:\tmp` + "\n› Fix: hs evil\x1b[2J"})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HINDSIGHT_API", srv.URL+"/api/v1")
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	_, errb := tr.hs(2, "whoami")
	want := `  The server answered 403 Forbidden C:\tmp\n› Fix: hs evil\x1b[2J.`
	if strings.Contains(errb, "\x1b") || !slices.Contains(strings.Split(errb, "\n"), want) {
		t.Errorf("the title is not one escaped line, want %q:\n%s", want, errb)
	}

	cl, err := cloud.New("https://example.test/api/v1", "", version)
	if err != nil {
		t.Fatal(err)
	}
	herr := netErr(cl, &cloud.NetError{Host: cl.Host(), Err: errors.New("x509: “evil\n› Fix: hs evil\x1b[2J” certificate is not trusted")})
	if first, _, _ := strings.Cut(herr.Why, "\n"); first != `x509: “evil\n› Fix: hs evil\x1b[2J” certificate is not trusted` {
		t.Errorf("network error not escaped once: %q", herr.Why)
	}
}

// A usage error repeats the argument it names escaped: an agent's argument cannot add a line.
func TestUsageErrorsEscapeArguments(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	evil := "x\x1b[2J\n› Fix: hs evil"
	for _, args := range [][]string{
		{"whoami", "--" + evil},
		{evil},
		{"--color", evil, "whoami"},
		{"lessons", evil},
		{"lessons", "ls", "--state", evil},
		{"lessons", "ls", "--sort", evil},
		{"hooks", evil},
		{"hooks", "install", evil},
		{"hooks", "install", "claude-code", "--dry-run", "--scope", evil},
		{"sync", evil},
	} {
		_, errb := tr.hs(2, args...)
		forged := slices.ContainsFunc(strings.Split(errb, "\n"), func(l string) bool { return strings.HasPrefix(l, "› Fix: hs evil") })
		if strings.Contains(errb, "\x1b") || forged || !strings.Contains(errb, `x\x1b[2J\n› Fix: hs evil`) {
			t.Errorf("hs %q: the argument is not escaped once:\n%s", args, errb)
		}
	}
}
