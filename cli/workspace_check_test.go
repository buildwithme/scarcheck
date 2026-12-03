package main

// Acceptance checks 5, 7, 9 (the check part), 11 (the learn part), 15, 17, 18, 19 and 20 of
// docs/specs/workspace.md: scar check and scar learn at a workspace root, --skip-unset, scar init
// --local, lesson ids that never clash, trust after a yes at the terminal, the parent walk,
// reviewer text, and the typed line run() hands the error at a root.

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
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

	"gopkg.in/yaml.v3"
)

// wsRun runs scar in process with -C dir; stdout and stderr go to one buffer, so a repo's block
// reads in order.
func wsRun(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	var b bytes.Buffer
	code := run(append([]string{"-C", dir}, args...), &b, &b)
	return b.String(), code
}

// wsJSON runs scar with --json and decodes the envelope.
func wsJSON(t *testing.T, dir string, args ...string) (map[string]any, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(append([]string{"-C", dir, "--json"}, args...), &out, &errb)
	var env map[string]any
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("scar %v --json: %v\n%s%s", args, err, out.String(), errb.String())
	}
	return env, code
}

// noAgent clears the agent markers, so only what a test sets says scar runs under an agent.
func noAgent(t *testing.T) {
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("SCAR_ALLOW", "")
}

// errOf is the error code of an envelope, "" for none.
func errOf(env map[string]any) string {
	e, _ := env["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

// fixRepo makes a set-up repo at dir whose history has a bad commit (a.js imports moment) and
// then its fix; it returns the fix's sha.
func fixRepo(t *testing.T, f *fixture, dir string, extra map[string]string) string {
	t.Helper()
	files := map[string]string{".scarcheck/config.toml": "version = 1\n", ".scarcheck/lessons/.gitkeep": ""}
	for k, v := range extra {
		files[k] = v
	}
	f.repo(dir, files)
	putFile(t, filepath.Join(dir, "a.js"), "import x from \"moment\"\n")
	f.git(dir, "add", "-A")
	f.git(dir, "commit", "-qm", "use moment")
	putFile(t, filepath.Join(dir, "a.js"), "import x from \"dayjs\"\n")
	f.git(dir, "add", "-A")
	f.git(dir, "commit", "-qm", "fix: use dayjs")
	return f.git(dir, "rev-parse", "HEAD")
}

func lessonEntries(t *testing.T, home string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(home, ".scarcheck", "lessons"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func worktreeID(t *testing.T, wt string) string {
	t.Helper()
	return filepath.Base(strings.TrimPrefix(strings.TrimSpace(fileBytes(filepath.Join(wt, ".git"))), "gitdir: "))
}

// Check 7: scar check at a root checks each set-up repo below it in its own block.
func TestWorkspaceCheckAtTheRoot(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	ws := filepath.Join(wsTemp(t), "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n", "docs/x.md": "x\n"})
	f.repo(filepath.Join(ws, "a"), setUp(nil))
	putFile(t, filepath.Join(ws, "a", "a.js"), "import x from \"moment\"\n") // untracked: a changed file
	f.repo(filepath.Join(ws, "b"), setUp(nil))
	putFile(t, filepath.Join(ws, "b", "b.js"), "import x from \"dayjs\"\n")
	f.repo(filepath.Join(ws, "c"), setUp(map[string]string{".scarcheck/lessons/L-002.md": "---\nid: [\n---\n"}))
	f.repo(filepath.Join(ws, "d"), map[string]string{"d.js": "import x from \"moment\"\n"})

	out, code := wsRun(t, ws, "check")
	if code != 1 {
		t.Fatalf("scar check at the root: exit %d, want 1\n%s", code, out)
	}
	ls := strings.Split(out, "\n")
	at := func(line string) int { return slices.Index(ls, line) }
	a, b, c := at("a"), at("b"), at("c")
	if a < 0 || b < a || c < b {
		t.Fatalf("the blocks are not a, b, c in order, each headed by its path:\n%s", out)
	}
	hit := slices.IndexFunc(ls, func(l string) bool { return strings.Contains(l, "L-001") && strings.Contains(l, "Use dayjs") })
	parse := slices.IndexFunc(ls, func(l string) bool { return strings.Contains(l, "L-002.md") || strings.Contains(l, "does not parse") })
	if hit < a || hit > b {
		t.Errorf("the repeat is not in a's block:\n%s", out)
	}
	if parse < c || !strings.Contains(out, "SC030 · exit 2") {
		t.Errorf("the parse error is not in c's block with its code:\n%s", out)
	}
	if at("d") >= 0 || strings.Contains(out, "d.js") {
		t.Errorf("a repo that is not set up is named:\n%s", out)
	}
	if last := ls[len(ls)-2]; !strings.Contains(last, "1 repeat in 1 repo · 3 repos checked · 1 repo failed") {
		t.Errorf("no summary line for all, got %q:\n%s", last, out)
	}

	env, code := wsJSON(t, ws, "check")
	data, _ := env["data"].(map[string]any)
	repos, _ := data["repos"].([]any)
	if code != 1 || len(repos) != 3 || errOf(env) != "" || data["scope"] != "changed" {
		t.Fatalf("--json: exit %d, %d repos, error %q, scope %v, want 1, 3, none, changed\n%v", code, len(repos), errOf(env), data["scope"], env)
	}
	for i, want := range []struct{ repo, err string }{{"a", ""}, {"b", ""}, {"c", "SC030"}} {
		r, _ := repos[i].(map[string]any)
		e, _ := r["error"].(map[string]any)
		if got, _ := e["code"].(string); r["repo"] != want.repo || got != want.err {
			t.Errorf("data.repos[%d] = %v, want repo %s with error %q", i, r, want.repo, want.err)
		}
	}
	if tot, _ := data["totals"].(map[string]any); tot["repeats"] != float64(1) || tot["repos"] != float64(3) {
		t.Errorf("data.totals = %v, want 1 repeat in 3 repos", tot)
	}

	// A folder with no home is scanned: a repo four levels below the root, three below docs.
	e := filepath.Join(ws, "docs", "1", "2", "e")
	f.repo(e, setUp(nil))
	out, code = wsRun(t, ws, "check", "docs")
	if code != 0 || !strings.Contains(out, "\ndocs/1/2/e\n") && !strings.HasPrefix(out, "docs/1/2/e\n") || strings.Contains(out, "\na\n") {
		t.Errorf("scar check docs: exit %d, want 0 with e's block only\n%s", code, out)
	}
	// A path with no home is skipped; nothing left to check is today's error.
	out, code = wsRun(t, ws, "check", "README.md")
	if code != 3 || !strings.Contains(out, "1 file skipped (in no set-up repo): README.md") || !strings.Contains(out, "SC003 · exit 3") {
		t.Errorf("scar check README.md at the root: exit %d, want the skip line and SC003\n%s", code, out)
	}
	// data.totals.skipped_files counts the root's own skipped files with the repos'.
	env, code = wsJSON(t, ws, "check", "README.md", "b/b.js")
	data, _ = env["data"].(map[string]any)
	sk, _ := data["skipped_files"].([]any)
	if tot, _ := data["totals"].(map[string]any); code != 0 || len(sk) != 1 || tot["skipped_files"] != float64(1) {
		t.Errorf("scar check README.md b/b.js --json: exit %d, skipped_files %v, totals %v, want 0, README.md, 1", code, sk, data["totals"])
	}

	// --staged, --ci and CI=1 work in one repo only: today's error at the root.
	for _, c := range []struct {
		name string
		args []string
		ci   string
	}{{"--staged", []string{"check", "--staged"}, ""}, {"--ci", []string{"check", "--ci"}, ""}, {"CI=1", []string{"check"}, "1"}} {
		t.Setenv("CI", c.ci)
		env, code := wsJSON(t, ws, c.args...)
		e, _ := env["error"].(map[string]any)
		if code != 3 || errOf(env) != "SC003" || e["message"] != "This repo is not set up for Scarcheck" {
			t.Errorf("%s at the root: exit %d, error %v, want today's SC003", c.name, code, e)
		}
	}
}

// --skip-unset: a repo with no home skips its checks with one line and exit 0; it goes only with --staged.
func TestWorkspaceCheckSkipUnset(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	dir := filepath.Join(wsTemp(t), "plain")
	f.repo(dir, map[string]string{"a.js": "x\n"})
	out, code := wsRun(t, dir, "check", "--staged", "--skip-unset")
	if code != 0 || out != "scarcheck: "+dir+" is not set up, lesson checks skipped\n" {
		t.Errorf("--staged --skip-unset in a repo with no home: exit %d, want 0 and the skip line\n%q", code, out)
	}
	if out, code := wsRun(t, dir, "check", "--staged"); code != 3 || !strings.Contains(out, "SC003 · exit 3") {
		t.Errorf("--staged alone: exit %d, want SC003\n%s", code, out)
	}
	if out, code := wsRun(t, dir, "check", "--skip-unset"); code != 2 || !strings.Contains(out, "--skip-unset only goes with --staged") || !strings.Contains(out, "SC001 · exit 2") {
		t.Errorf("--skip-unset alone: exit %d, want SC001\n%s", code, out)
	}
	// Any other failure keeps its exit: a set-up repo committed with a custom index.
	set := filepath.Join(wsTemp(t), "set")
	f.repo(set, setUp(nil))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(set, "other-index"))
	if out, code := wsRun(t, set, "check", "--staged", "--skip-unset"); code != 3 || !strings.Contains(out, "SC002 · exit 3") {
		t.Errorf("--skip-unset with a custom index: exit %d, want SC002\n%s", code, out)
	}
}

// Check 5: scar learn --from-commit <sha> at a root learns in the one home that holds the fix.
func TestWorkspaceCheckLearnFromTheRoot(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	tmp := wsTemp(t)
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	app := filepath.Join(ws, "app")
	fix := fixRepo(t, f, app, nil)
	odd := filepath.Join(ws, "a'$(x)'")
	f.git(ws, "clone", "-q", app, odd) // the same history, set up too
	learn := []string{"--no-input", "learn", "--from-commit", fix, "--rule", "Use dayjs.", "--check", `grep:from "moment"`, "--yes"}

	// Two repos hold it: SC070, both paths, a Fix line per repo with -C <repo>, nothing written.
	env, code := wsJSON(t, ws, learn...)
	e, _ := env["error"].(map[string]any)
	if code != 2 || errOf(env) != "SC070" || e["message"] != fix[:7]+" is in 2 repos here" ||
		!strings.Contains(e["why"].(string), "\napp") || !strings.Contains(e["why"].(string), "a'$(x)'") {
		t.Fatalf("two repos hold the fix: exit %d, %v", code, e)
	}
	fixes, _ := e["fix"].([]any)
	if len(fixes) != 2 {
		t.Fatalf("want one Fix line per repo: %v", fixes)
	}
	for _, x := range fixes {
		if s := x.(string); !strings.Contains(s, "--rule 'Use dayjs.'") || !strings.Contains(s, `--check 'grep:from "moment"'`) || strings.Count(s, " -C ") != 1 {
			t.Errorf("a Fix line does not repeat the command with -C <repo>: %s", s)
		}
	}
	if n := append(lessonEntries(t, app), lessonEntries(t, odd)...); !slices.Equal(n, []string{".gitkeep", ".gitkeep"}) {
		t.Errorf("two holders wrote %v", n)
	}
	// Pasted into sh, the odd repo's line runs scar with the folder's name, and nothing in it runs.
	bin := filepath.Join(tmp, "bin")
	writeScript(t, filepath.Join(bin, "scar"), `for a in "$@"; do echo "$a"; done > "`+tmp+`/args"`)
	writeScript(t, filepath.Join(bin, "x"), `touch "`+tmp+`/ran"`)
	line := fixes[slices.IndexFunc(fixes, func(x any) bool { return strings.Contains(x.(string), "a'") })].(string)
	sh := exec.Command("/bin/sh", "-c", line)
	sh.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
	if b, err := sh.CombinedOutput(); err != nil {
		t.Fatalf("sh -c %s: %v\n%s", line, err, b)
	}
	if args := strings.Split(fileBytes(filepath.Join(tmp, "args")), "\n"); len(args) < 2 || args[0] != "-C" || args[1] != odd {
		t.Errorf("the pasted Fix line passed %q, want -C %s", args, odd)
	}
	if _, err := os.Stat(filepath.Join(tmp, "ran")); err == nil {
		t.Error("pasting the Fix line ran $(x)")
	}

	// One repo holds it: the lesson is saved verified there, with the Found line.
	os.RemoveAll(odd)
	out, code := wsRun(t, ws, learn...)
	if code != 0 || !strings.Contains(out, "✓ Found "+fix[:7]+" in app\n") || !strings.Contains(out, "L-001 verified") {
		t.Fatalf("one repo holds the fix: exit %d\n%s", code, out)
	}
	if !strings.Contains(fileBytes(filepath.Join(app, ".scarcheck", "lessons", "L-001.md")), "status: verified") {
		t.Error("the lesson saved in app is not verified")
	}
	// A main checkout and its worktree, both below the root, are one home: found once.
	f.git(app, "worktree", "add", "-q", filepath.Join(ws, "wt"))
	out, code = wsRun(t, ws, append(learn[:len(learn):len(learn)], "--rule", "Use dayjs, always.")...)
	if code != 0 || !strings.Contains(out, "✓ Found "+fix[:7]+" in app\n") || !slices.Contains(lessonEntries(t, app), "L-002.md") {
		t.Fatalf("a main checkout and its worktree: exit %d\n%s", code, out)
	}
	// None holds it: SC012 with the typed hex.
	env, code = wsJSON(t, ws, "learn", "--from-commit", "deadbeef1234", "--rule", "X.", "--check", "grep:x", "--yes")
	if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC012" || !strings.HasPrefix(e["message"].(string), "Cannot find deadbeef1234 in any set-up repo below ") {
		t.Errorf("no repo holds it: exit %d, %v", code, env["error"])
	}
	const shortID = "At a workspace root, pass at least 12 characters of the commit's sha, or run it with -C <repo>"
	// A 7-character id is cheap to match in a clone someone else controls: SC070, nothing written.
	// 12 characters are enough.
	before := lessonEntries(t, app)
	env, code = wsJSON(t, ws, "--no-input", "learn", "--from-commit", fix[:7], "--rule", "Use dayjs, every time.", "--check", `grep:from "moment"`, "--yes")
	if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC070" || e["message"] != shortID || !slices.Equal(lessonEntries(t, app), before) {
		t.Errorf("a 7-character id at the root: exit %d, %v, lessons %v", code, env["error"], lessonEntries(t, app))
	}
	out, code = wsRun(t, ws, "--no-input", "learn", "--from-commit", fix[:12], "--rule", "Use dayjs, every time.", "--check", `grep:from "moment"`, "--yes")
	if code != 0 || !strings.Contains(out, "✓ Found "+fix[:7]+" in app\n") || !slices.Contains(lessonEntries(t, app), "L-003.md") {
		t.Errorf("a 12-character id at the root: exit %d, want the Found line and L-003 in app\n%s", code, out)
	}
	// A ref name names a commit in every repo: HEAD, and --test alone, which names HEAD.
	for _, args := range [][]string{{"learn", "--from-commit", "HEAD", "--rule", "X.", "--check", "grep:x", "--yes"}, {"learn", "--test", "true", "--rule", "X.", "--yes"}} {
		env, code = wsJSON(t, ws, args...)
		if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC070" || e["message"] != shortID {
			t.Errorf("scar %v at the root: exit %d, %v", args, code, env["error"])
		}
	}
	// --from-session keeps the root's error.
	if env, code = wsJSON(t, ws, "learn", "--from-session", "--yes"); code != 3 || errOf(env) != "SC003" {
		t.Errorf("--from-session at the root: exit %d, %v", code, env["error"])
	}
}

// A root inside a set-up repo whose index does not track it: step 1 finds the outer candidate,
// step 2 rejects it, so the folder has no home and scar check and scar learn take the root path.
func TestWorkspaceCheckRootBelowAnOuterRepo(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	o := filepath.Join(wsTemp(t), "o")
	f.repo(o, setUp(nil)) // committed before ws exists: o's index does not track ws
	ws := filepath.Join(o, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	app := filepath.Join(ws, "app")
	fix := fixRepo(t, f, app, map[string]string{".scarcheck/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n"})
	if h, err := findHome(ws); err != nil || h.way != outerHome || h.home != o {
		t.Fatalf("control: step 1 at ws = %+v, %v, want the outer candidate o", h, err)
	}

	putFile(t, filepath.Join(app, "b.js"), "import x from \"moment\"\n")
	out, code := wsRun(t, ws, "check")
	if code != 1 || !strings.HasPrefix(out, "app\n") || !strings.Contains(out, "1 repeat in 1 repo · 1 repo checked") {
		t.Errorf("scar check at a root below an outer repo: exit %d, want 1 with app's block\n%s", code, out)
	}
	os.Remove(filepath.Join(app, "b.js"))

	out, code = wsRun(t, ws, "--no-input", "learn", "--from-commit", fix, "--rule", "Use dayjs.", "--check", `grep:from "moment"`, "--yes")
	if code != 0 || !strings.Contains(out, "✓ Found "+fix[:7]+" in app\n") || !slices.Contains(lessonEntries(t, app), "L-002.md") {
		t.Errorf("scar learn at a root below an outer repo: exit %d, want the Found line and L-002 in app\n%s", code, out)
	}
}

// Check 11, the learn part: a candidate is learned in the work tree it came from.
func TestWorkspaceCheckCandidatesPerWorktree(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	tmp := wsTemp(t)
	m := filepath.Join(tmp, "main")
	f.repo(m, map[string]string{".scarcheck/config.toml": "version = 1\n", ".scarcheck/lessons/.gitkeep": "", "a.js": "import x from \"moment\"\n"})
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	id := worktreeID(t, wt)
	time.Sleep(1100 * time.Millisecond) // the fix is the first commit after the correction, to the second
	at := time.Now().UTC()
	var b strings.Builder
	for _, c := range []Candidate{
		{ID: "main-1", Agent: "claude-code", Session: "mainsession", Turn: 1, Text: "no, use dayjs instead of moment", At: at},
		{ID: "wt-1", Agent: "claude-code", Session: "wtsession", Turn: 1, Text: "no, use dayjs instead of moment", At: at, Tree: id},
	} {
		j, _ := json.Marshal(c)
		b.Write(append(j, '\n'))
	}
	putFile(t, filepath.Join(m, ".scarcheck", "state", "candidates.jsonl"), b.String())
	for _, d := range []string{m, wt} {
		putFile(t, filepath.Join(d, "a.js"), "import x from \"dayjs\"\n")
		f.git(d, "commit", "-qam", "fix: use dayjs")
	}
	learn := []string{"--no-input", "learn", "--from-session", "--check", `grep:from "moment"`, "--yes"}

	env, code := wsJSON(t, m, append(learn[1:], "wt-1")...)
	if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC070" || e["message"] != "This candidate came from worktree "+id+"; run scar learn --from-session there" {
		t.Errorf("the worktree's candidate in the main checkout: exit %d, %v", code, env["error"])
	}
	out, code := wsRun(t, m, learn...)
	if code != 1 || !strings.Contains(out, "mainsess, turn 1") || !strings.Contains(out, "did not record") || strings.Contains(out, "L-001 verified") {
		t.Errorf("no id in the main checkout does not verify from HEAD movement: exit %d\n%s", code, out)
	}
	out, code = wsRun(t, wt, learn...)
	if code != 1 || !strings.Contains(out, "wtsessio, turn 1") || !strings.Contains(out, "did not record") || slices.Contains(lessonEntries(t, m), "L-002.md") {
		t.Errorf("no id in the worktree does not verify from HEAD movement: exit %d\n%s", code, out)
	}

	// A Fix line quotes what a candidate holds, so pasting it runs nothing in it; text visible
	// would escape gets no runnable line. m-2's correction has no fix commit after it yet.
	cands, err := os.OpenFile(filepath.Join(m, ".scarcheck", "state", "candidates.jsonl"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []Candidate{
		{ID: "wt-2; echo x", Agent: "claude-code", Session: "wtsession", Turn: 2, Text: "no, use dayjs", At: at, Tree: id},
		{ID: "wt-3\u200b", Agent: "claude-code", Session: "wtsession", Turn: 3, Text: "no, use dayjs", At: at, Tree: id},
		{ID: "m-2", Agent: "claude-code", Session: "s;echo x", Turn: 1, Text: "no, use dayjs", At: time.Now().Add(time.Hour).UTC()},
	} {
		j, _ := json.Marshal(c)
		cands.Write(append(j, '\n'))
	}
	cands.Close()
	for _, c := range []struct{ id, code, fix string }{
		{"wt-2; echo x", "SC070", "cd to that work tree, then scar learn --from-session 'wt-2; echo x'"},
		{"wt-3\u200b", "SC070", `cd to that work tree, then scar learn --from-session <id>, where <id> is wt-3\u200b`},
		{"m-2", "SC014", "Commit the fix, then name it: scar learn --from-commit <sha> --rule \"<text>\""},
	} {
		env, _ := wsJSON(t, m, append(learn[1:], c.id)...)
		e, _ := env["error"].(map[string]any)
		if fix, _ := e["fix"].([]any); errOf(env) != c.code || len(fix) != 1 || fix[0] != c.fix {
			t.Errorf("candidate %q: %v, want %s with the Fix line %s", c.id, e, c.code, c.fix)
		}
	}
}

// Check 15: scar init --local, outside and inside a workspace, its refusals, and in worktrees.
func TestWorkspaceCheckInitLocal(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	tmp := wsTemp(t)
	exclude := func(dir string) {
		p := filepath.Join(f.git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir"), "info", "exclude")
		putFile(t, p, ".claude/settings.local.json\n")
	}
	init := []string{"--no-input", "init", "--local", "--yes", "--no-import"}

	// Outside a workspace: everything ignored, no rules files, local Claude hooks, no Codex hooks.
	solo := filepath.Join(tmp, "solo")
	f.repo(solo, map[string]string{"CLAUDE.md": "# solo\n", "AGENTS.md": "# solo\n"})
	exclude(solo)
	out, code := wsRun(t, solo, init...)
	if code != 0 || !strings.Contains(out, "Local only: git ignores .scarcheck/. Its lessons stay on this machine.") ||
		!strings.Contains(out, "Installed no Codex hooks") {
		t.Fatalf("scar init --local: exit %d\n%s", code, out)
	}
	if got := fileBytes(filepath.Join(solo, ".scarcheck", ".gitignore")); got != "*\n" {
		t.Errorf(".scarcheck/.gitignore = %q, want *", got)
	}
	if st := f.git(solo, "status", "--porcelain", "--untracked-files=all"); st != "" {
		t.Errorf("git status after scar init --local:\n%s", st)
	}
	if cfg := fileBytes(filepath.Join(solo, ".scarcheck", "config.toml")); !strings.Contains(cfg, "targets = []\n") {
		t.Errorf("outside a workspace compile.targets is not []:\n%s", cfg)
	}
	if s := fileBytes(filepath.Join(solo, ".claude", "settings.local.json")); !strings.Contains(s, "scar hook claude-code") {
		t.Errorf("no local Claude Code hooks:\n%s", s)
	}
	if _, err := os.Stat(filepath.Join(solo, ".claude", "settings.json")); err == nil {
		t.Error("scar init --local wrote .claude/settings.json")
	}
	// No agent detected: the fallback targets hold Codex, but no line says its hooks were left out.
	none := filepath.Join(tmp, "none")
	f.repo(none, map[string]string{"README.md": "x\n"})
	exclude(none)
	if _, names := detectAgents(none); len(names) != 0 {
		t.Fatalf("control: detectAgents finds %v in a repo with no agent files", names)
	}
	out, code = wsRun(t, none, init...)
	if code != 0 || !strings.Contains(out, "none found, using Claude Code and Codex") || strings.Contains(out, "Codex hooks") ||
		!strings.Contains(fileBytes(filepath.Join(none, ".claude", "settings.local.json")), "scar hook claude-code") {
		t.Errorf("scar init --local with no agent detected: exit %d, want the local Claude Code hooks and no Codex line\n%s", code, out)
	}

	// Inside a workspace: the detected targets, which name the workspace's files.
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	app := filepath.Join(ws, "app")
	f.repo(app, map[string]string{"CLAUDE.md": "# app\n"})
	exclude(app)
	if out, code := wsRun(t, app, init...); code != 0 || !strings.Contains(fileBytes(filepath.Join(app, ".scarcheck", "config.toml")), "targets = [\"claude-code\"]\n") {
		t.Errorf("scar init --local in a workspace: exit %d, config:\n%s\n%s", code, fileBytes(filepath.Join(app, ".scarcheck", "config.toml")), out)
	}

	// A tracked .scarcheck/ file, or a settings file git does not ignore: nothing is written.
	shared := filepath.Join(tmp, "shared")
	f.repo(shared, map[string]string{".scarcheck/notes.md": "x\n"})
	exclude(shared)
	seen := f.git(shared, "status", "--porcelain", "--untracked-files=all", "--ignored")
	env, code := wsJSON(t, shared, init[1:]...)
	if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC001" || e["message"] != "This repo shares .scarcheck/ through git, so it cannot be local only" {
		t.Errorf("a tracked .scarcheck file: exit %d, %v", code, env["error"])
	}
	open := filepath.Join(tmp, "open")
	f.repo(open, map[string]string{"README.md": "x\n"})
	env, code = wsJSON(t, open, init[1:]...)
	// The same error as scar hooks install claude-code --scope local gives there.
	if e, _ := env["error"].(map[string]any); code != 1 || errOf(env) != "SC041" ||
		e["message"] != "git does not ignore .claude/settings.local.json here, so Scarcheck would add a file your team sees" ||
		!slices.Equal(e["fix"].([]any), []any{"Add .claude/settings.local.json to .git/info/exclude, then run this again"}) {
		t.Errorf("a settings file git does not ignore: exit %d, %v", code, env["error"])
	}
	if st := f.git(open, "status", "--porcelain", "--untracked-files=all", "--ignored"); st != "" || f.git(shared, "status", "--porcelain", "--untracked-files=all", "--ignored") != seen {
		t.Errorf("a refused scar init --local wrote files:\n%s", st)
	}

	// A worktree that borrows says so; in a worktree with no home --local sets up the main checkout.
	m := filepath.Join(tmp, "m")
	f.repo(m, setUp(nil))
	wt := filepath.Join(tmp, "m-wt")
	f.git(m, "worktree", "add", "-q", wt)
	before := entriesUnder(t, wt)
	for _, args := range [][]string{init, {"--no-input", "init", "--yes"}} {
		if out, code := wsRun(t, wt, args...); code != 0 || !strings.Contains(out, "✓ Already set up: "+m+" (this worktree uses it)") {
			t.Errorf("scar %v in a borrowing worktree: exit %d\n%s", args, code, out)
		}
	}
	if after := entriesUnder(t, wt); !maps.Equal(after, before) {
		t.Errorf("init in a borrowing worktree wrote in it:\n%v", after)
	}
	bare := filepath.Join(tmp, "n")
	f.repo(bare, map[string]string{"README.md": "x\n"})
	exclude(bare)
	nwt := filepath.Join(tmp, "n-wt")
	f.git(bare, "worktree", "add", "-q", nwt)
	if out, code := wsRun(t, nwt, init...); code != 0 {
		t.Fatalf("scar init --local in a worktree with no home: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(bare, ".scarcheck", "config.toml")); err != nil {
		t.Errorf("--local in a worktree did not set up the main checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nwt, ".scarcheck")); err == nil {
		t.Error("--local in a worktree set up the worktree itself")
	}
}

// Check 15: a file tracked as .SCARCHECK/x is under .scarcheck/ on a disk that ignores case, though
// git's literal pathspec .scarcheck does not match it: scar init --local is SC001 and writes nothing.
func TestWorkspaceCheckInitLocalTrackedOtherCase(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	dir := filepath.Join(wsTemp(t), "shared")
	f.repo(dir, map[string]string{".SCARCHECK/x": "x\n"})
	if _, err := os.Stat(filepath.Join(dir, ".scarcheck", "x")); err != nil {
		t.Skipf("the temp disk is case-sensitive (%v): .scarcheck/ names no folder here", err)
	}
	putFile(t, filepath.Join(dir, ".git", "info", "exclude"), ".claude/settings.local.json\n")
	if ls, err := git(dir, "ls-files", "-z", "--", ".scarcheck"); ls != "" || err != nil {
		t.Fatalf("positive control: the literal pathspec .scarcheck lists %q, %v", ls, err)
	}
	seen := f.git(dir, "status", "--porcelain", "--untracked-files=all", "--ignored")
	before := entriesUnder(t, filepath.Join(dir, ".SCARCHECK"))
	env, code := wsJSON(t, dir, "init", "--local", "--yes", "--no-import")
	if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC001" ||
		e["message"] != "This repo shares .scarcheck/ through git, so it cannot be local only" || e["why"] != "git tracks .SCARCHECK/x." {
		t.Errorf("a tracked .SCARCHECK/x: exit %d, %v", code, env["error"])
	}
	if st := f.git(dir, "status", "--porcelain", "--untracked-files=all", "--ignored"); st != seen {
		t.Errorf("a refused scar init --local wrote files:\n%s", st)
	}
	if after := entriesUnder(t, filepath.Join(dir, ".SCARCHECK")); !maps.Equal(after, before) {
		t.Errorf("a refused scar init --local wrote in .SCARCHECK/:\n%v", after)
	}
}

// Check 17: a new lesson file never replaces one a parallel run saved meanwhile.
func TestWorkspaceCheckLessonIDsNeverClash(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	dir := filepath.Join(wsTemp(t), "app")
	fix := fixRepo(t, f, dir, nil)
	learn := []string{"--no-input", "learn", "--from-commit", fix, "--rule", "Use dayjs.", "--check", `grep:from "moment"`, "--yes"}
	other := "---\nid: L-001\nrule: Saved by the other run.\nscope: repo\nstatus: draft\n---\n"
	t.Cleanup(func() { repoLinkSeam = nil })
	repoLinkSeam = func(rel string) error {
		if rel == ".scarcheck/lessons/L-001.md" {
			repoLinkSeam = nil
			putFile(t, filepath.Join(dir, rel), other) // the second scar learn saves L-001 between the number and the link
		}
		return nil
	}
	out, code := wsRun(t, dir, learn...)
	if code != 0 || !strings.Contains(out, "L-002 verified · .scarcheck/lessons/L-002.md · saved as L-002 (L-001 was taken meanwhile)") {
		t.Fatalf("a parallel save of L-001: exit %d\n%s", code, out)
	}
	if got := fileBytes(filepath.Join(dir, ".scarcheck", "lessons", "L-001.md")); got != other {
		t.Errorf("L-001 was replaced:\n%s", got)
	}
	if got := fileBytes(filepath.Join(dir, ".scarcheck", "lessons", "L-002.md")); !strings.Contains(got, "id: L-002\n") || !strings.Contains(got, "status: verified") {
		t.Errorf("L-002 is not the new lesson rendered with its id:\n%s", got)
	}

	// A disk that refuses a second name: SC015, and no temp file is left.
	before := lessonEntries(t, dir)
	repoLinkSeam = func(string) error { return syscall.EPERM }
	out, code = wsRun(t, dir, learn...)
	if code != 1 || !strings.Contains(out, "This disk cannot create a lesson file without replacing one") || !strings.Contains(out, "SC015 · exit 1") {
		t.Errorf("linkat refused with EPERM: exit %d\n%s", code, out)
	}
	if got := lessonEntries(t, dir); !slices.Equal(got, before) {
		t.Errorf("the refused create left %v, had %v", got, before)
	}
}

// fakeTTY is the trust question's terminal in a test: what it reads, and what scar wrote to it.
type fakeTTY struct {
	in  io.Reader
	out *bytes.Buffer
}

func (f fakeTTY) Read(p []byte) (int, error)  { return f.in.Read(p) }
func (f fakeTTY) Write(p []byte) (int, error) { return f.out.Write(p) }

// useTTY makes the trust question's terminal answer ans, with foreground as its foreground group.
func useTTY(t *testing.T, ans string, foreground int) *bytes.Buffer {
	t.Helper()
	asked := &bytes.Buffer{}
	trustTTY = func() (io.ReadWriter, int, bool) { return fakeTTY{strings.NewReader(ans), asked}, foreground, true }
	t.Cleanup(func() { trustTTY = nil })
	return asked
}

// Check 18: trust is recorded only after a yes from a person at the terminal, outside an agent.
func TestWorkspaceCheckTrustNeedsAPerson(t *testing.T) {
	r := newE2ERepo(t, 3000, nil)
	noAgent(t)
	t.Setenv("SCAR_ASCII", "")
	t.Setenv("LC_ALL", "en_US.UTF-8")
	t.Cleanup(func() { agentParentSeam = nil })
	command := `test "$(cat a.txt)" = good`
	trusted := filepath.Join(r.root, ".scarcheck", "state", "trusted.jsonl")
	records := func() int { b, _ := os.ReadFile(trusted); return len(lines(string(b))) }
	trustLine := "L-001 has a command check that is not trusted on this machine: " + command
	how := "A person trusts it by running scar lessons verify L-001 in a terminal outside the agent app."
	verify := func(what string) string {
		t.Helper()
		out, code := wsRun(t, r.root, "lessons", "verify", "L-001")
		if code != 0 || !strings.Contains(out, "L-001 verified") {
			t.Fatalf("%s: scar lessons verify: exit %d\n%s", what, code, out)
		}
		return out
	}

	// The seam's default, no terminal: scar learn --yes replays the command and records nothing.
	out, code := wsRun(t, r.root, "learn", "--from-commit", r.fix, "--rule", "A is good.", "--yes", "--check", "command:"+command)
	if code != 0 || !strings.Contains(out, "L-001 verified") || !strings.Contains(out, trustLine) || !strings.Contains(out, how) || records() != 0 {
		t.Fatalf("scar learn --yes: exit %d, %d trust records\n%s", code, records(), out)
	}
	if out := verify("no terminal"); !strings.Contains(out, trustLine) || records() != 0 {
		t.Errorf("no terminal: %d trust records\n%s", records(), out)
	}
	// The agent markers, and an agent among the parents, each stop a yes.
	useTTY(t, "y\n", syscall.Getpgrp())
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "1")
	if out := verify("agent markers"); !strings.Contains(out, trustLine) || records() != 0 {
		t.Errorf("with the agent markers and a yes: %d trust records\n%s", records(), out)
	}
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "")
	agentParentSeam = func() (string, bool) { return "claude", true }
	if out := verify("agent parent"); !strings.Contains(out, trustLine) || records() != 0 {
		t.Errorf("with an agent parent and a yes: %d trust records\n%s", records(), out)
	}
	agentParentSeam = func() (string, bool) { return "", false }
	// A terminal whose foreground group is not scar's: no question.
	asked := useTTY(t, "y\n", syscall.Getpgrp()+1)
	if out := verify("background"); asked.Len() != 0 || records() != 0 || !strings.Contains(out, trustLine) {
		t.Errorf("scar in the background: asked %q, %d trust records\n%s", asked.String(), records(), out)
	}
	// No agent, no markers, scar in the foreground and a yes: one record, after the command is shown.
	asked = useTTY(t, "y\n", syscall.Getpgrp())
	out = verify("a person")
	if records() != 1 || asked.String() != "? Trust this command on this machine? "+command+" [y/N] " || strings.Contains(out, trustLine) {
		t.Errorf("a person's yes: asked %q, %d trust records\n%s", asked.String(), records(), out)
	}
	if shown, replay := strings.Index(out, "command "+command), strings.Index(out, "Verifying without touching"); shown < 0 || shown > replay {
		t.Errorf("scar lessons verify does not print the command before its replay:\n%s", out)
	}
}

// Check 19: scar check --ci in a worktree that borrows counts its home's lessons as unreviewed.
func TestWorkspaceCheckCIInAWorktree(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	tmp := wsTemp(t)
	marker := filepath.Join(tmp, "ran")
	m := filepath.Join(tmp, "main")
	f.repo(m, map[string]string{".scarcheck/config.toml": "version = 1\n",
		".scarcheck/lessons/L-001.md": "---\nid: L-001\nrule: Touch it.\nscope: repo\nstatus: verified\nchecks:\n  - command: \"touch '" + marker + "'\"\n---\n"})
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	// The control: in the main checkout the lesson is reviewed at HEAD, so --ci runs its command.
	if out, code := wsRun(t, m, "check", "--ci", "--all"); code != 0 || !fileExists(marker) {
		t.Fatalf("control, --ci in the main checkout: exit %d, ran %v\n%s", code, fileExists(marker), out)
	}
	os.Remove(marker)
	out, code := wsRun(t, wt, "check", "--ci", "--all")
	if code != 0 || fileExists(marker) || !strings.Contains(out, "L-001 has a command check this machine has not run before, so it was skipped") {
		t.Errorf("--ci in a borrowing worktree: exit %d, ran %v\n%s", code, fileExists(marker), out)
	}
}

// Check 20: --finding and --verified-by are body lines, checked for their form.
func TestWorkspaceCheckReviewText(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	dir := filepath.Join(wsTemp(t), "app")
	fix := fixRepo(t, f, dir, nil)
	learn := []string{"--no-input", "learn", "--from-commit", fix, "--check", `grep:from "moment"`, "--yes"}
	out, code := wsRun(t, dir, append(learn, "--finding", "moment is still imported in a.js", "--verified-by", "TestNoMoment")...)
	if code != 0 || !strings.Contains(out, "L-001 verified") {
		t.Fatalf("scar learn with reviewer text: exit %d\n%s", code, out)
	}
	raw := fileBytes(filepath.Join(dir, ".scarcheck", "lessons", "L-001.md"))
	front, body, _ := strings.Cut(strings.TrimPrefix(raw, "---\n"), "\n---\n")
	if !strings.Contains(body, "\nFound in review: moment is still imported in a.js\nVerified by: TestNoMoment\n") {
		t.Errorf("the body has no review lines:\n%s", raw)
	}
	var keys map[string]any
	if err := yaml.Unmarshal([]byte(front), &keys); err != nil || keys["rule"] != "Moment is still imported in a.js." {
		t.Errorf("the rule is not the finding: %v %v", err, keys["rule"])
	}
	// The front matter has only the keys the base's reader knows, and the strict reader reads it.
	known := []string{"id", "rule", "scope", "trigger", "status", "evidence", "checks", "proposed_checks", "proof", "learned_by", "review_after", "archived_reason", "conflicts_with"}
	for k := range keys {
		if !slices.Contains(known, k) {
			t.Errorf("a new front matter key %q", k)
		}
	}
	if ls, err := (&Repo{Root: dir}).loadLessons(); err != nil || len(ls) != 1 {
		t.Errorf("the lesson does not load: %v", err)
	}

	for _, c := range []struct{ name, flag, value, msg string }{
		{"201 runes", "--finding", strings.Repeat("é", 201), "--finding is 201 characters; it takes at most 200"},
		{"two lines", "--verified-by", "TestA\nTestB", "--verified-by must be one line"},
		{"a zero-width character", "--finding", "moment\u200b is back", "--finding has a hidden character, U+200B at 7"},
	} {
		env, code := wsJSON(t, dir, append(learn[1:], c.flag, c.value)...)
		if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC001" || e["message"] != c.msg {
			t.Errorf("%s: exit %d, %v, want SC001 %q", c.name, code, env["error"], c.msg)
		}
	}
	env, code := wsJSON(t, dir, "learn", "--test", "true", "--finding", "x", "--yes")
	if e, _ := env["error"].(map[string]any); code != 2 || errOf(env) != "SC001" || e["message"] != "--finding needs --from-commit" {
		t.Errorf("--finding without --from-commit: exit %d, %v", code, env["error"])
	}
	if got := lessonEntries(t, dir); !slices.Equal(got, []string{".gitkeep", "L-001.md"}) {
		t.Errorf("a refused run wrote %v", got)
	}
}

// Check 9, the check part: agent_allow in an untracked config or a borrowed home is false.
func TestWorkspaceCheckAgentAllow(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	tmp := wsTemp(t)
	cfg := "version = 1\n[guards]\nagent_allow = true\n"
	ignored := "It is ignored: SCAR_ALLOW is ignored in an agent's shell"
	check := func(name, dir string, want int, wantIgnored bool) {
		t.Helper()
		t.Setenv("CLAUDE_CODE_CHILD_SESSION", "1")
		t.Setenv("SCAR_ALLOW", "L-001")
		out, code := wsRun(t, dir, "check")
		t.Setenv("CLAUDE_CODE_CHILD_SESSION", "")
		t.Setenv("SCAR_ALLOW", "")
		if code != want || strings.Contains(out, "SCAR_ALLOW is ignored in an agent's shell") != wantIgnored {
			t.Errorf("%s: exit %d, want %d; %s %v\n%s", name, code, want, ignored, wantIgnored, out)
		}
	}
	// Local only: config.toml ignored by git.
	local := filepath.Join(tmp, "local")
	f.repo(local, map[string]string{"README.md": "x\n"})
	for name, s := range setUp(map[string]string{".scarcheck/config.toml": cfg, ".scarcheck/.gitignore": "*\n"}) {
		putFile(t, filepath.Join(local, name), s)
	}
	putFile(t, filepath.Join(local, "a.js"), "import x from \"moment\"\n")
	check("an untracked config", local, 1, true)
	// Committed in the main checkout: honored there (guard), not in its worktree.
	m := filepath.Join(tmp, "main")
	f.repo(m, setUp(map[string]string{".scarcheck/config.toml": cfg}))
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	for _, d := range []string{m, wt} {
		putFile(t, filepath.Join(d, "a.js"), "import x from \"moment\"\n")
	}
	check("a borrowed home", wt, 1, true)
	check("committed and unchanged at HEAD", m, 0, false)
}

// The parent walk of section 10 reads real processes: a short name, an executable path and an
// argument each make a step an agent, and the walk goes up through a parent. Each process is this
// test binary under another name (a hard link: macOS kills a copy of a system binary), running
// TestWorkspaceCheckParentWalkSleeper.
func TestWorkspaceCheckParentWalk(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the parent walk reads processes on macOS and Linux only")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tmp := wsTemp(t)
	as := func(dst string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(exe, dst); err != nil {
			t.Skip("no hard link to the test binary:", err)
		}
		return dst
	}
	sleeper := []string{"-test.run=^TestWorkspaceCheckParentWalkSleeper$"}
	ready := filepath.Join(tmp, "ready")
	// waitReady waits until the process pid sleeps: its TestMain is done, so it writes nothing more.
	waitReady := func(pid int) {
		t.Helper()
		for i := 0; i < 1000; i++ {
			if _, err := os.Stat(filepath.Join(ready, strconv.Itoa(pid))); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("process %d did not start sleeping", pid)
	}
	startCmd := func(c *exec.Cmd, env []string) int {
		t.Helper()
		// Its test home goes in the test's folder, which is removed once every process is gone.
		c.Env = append(os.Environ(), append(env, "SCAR_WALK_SLEEP=1", "SCAR_WALK_READY="+ready, "TMPDIR="+tmp)...)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		waitReady(c.Process.Pid)
		return c.Process.Pid
	}
	start := func(bin string, env []string, args ...string) int {
		t.Helper()
		return startCmd(exec.Command(bin, append(sleeper, args...)...), env)
	}
	walk := func(name string, pid int, want string) {
		t.Helper()
		who, ok := agentParent(pid)
		if !ok || who != want {
			t.Errorf("%s: agentParent = %q, %v, want %q", name, who, ok, want)
		}
	}
	walk("a short name", start(as(filepath.Join(tmp, "a", "claude")), nil), "claude")
	walk("the native installer's folder", start(as(filepath.Join(tmp, "claude", "versions", "9.9.999")), nil), "9.9.999")
	walk("a Claude.app path", start(as(filepath.Join(tmp, "Claude.app", "Contents", "MacOS", "helper")), nil), "helper")
	walk("an argument", start(as(filepath.Join(tmp, "b", "node")), nil, "/x/@anthropic-ai/claude-code/cli.js"), "node")
	// The native install as it is started: through the link ~/.local/bin/claude to its version.
	// macOS names the process by the link's target and gives the link's path; Linux gives the
	// target's path and names it by the link. Either way the walk stops at this step, not at an
	// agent further up.
	link := filepath.Join(tmp, ".local", "bin", "claude")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(as(filepath.Join(tmp, ".local", "share", "claude", "versions", "9.9.998")), link); err != nil {
		t.Fatal(err)
	}
	want := "9.9.998"
	if runtime.GOOS == "linux" {
		want = "claude"
	}
	walk("the native installer's link", start(link, nil), want)
	// argv[0] alone: a process started by the name claude.
	c := exec.Command(as(filepath.Join(tmp, "d", "9.9.997")), sleeper...)
	c.Args[0] = "claude"
	walk("argv[0]", startCmd(c, nil), "9.9.997")
	// Up through a parent: a plain process whose parent's path names Claude.app.
	pidFile := filepath.Join(tmp, "pid")
	start(as(filepath.Join(tmp, "Claude.app", "plantparent")), []string{"SCAR_WALK_CHILD=" + as(filepath.Join(tmp, "c", "plainchild")), "SCAR_WALK_PID=" + pidFile})
	child := 0
	for i := 0; i < 500 && child == 0; i++ {
		time.Sleep(20 * time.Millisecond)
		if b, err := os.ReadFile(pidFile); err == nil && strings.HasSuffix(string(b), "\n") {
			child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
	}
	if child == 0 {
		t.Fatal("the plain child did not start")
	}
	t.Cleanup(func() {
		syscall.Kill(child, syscall.SIGKILL)
		for i := 0; i < 200 && syscall.Kill(child, 0) == nil; i++ { // not scar's child: gone once init reaps it
			time.Sleep(10 * time.Millisecond)
		}
	})
	waitReady(child)
	walk("a parent", child, "plantparent")
	if agentProcess("sleep", "/bin/sleep", []string{"sleep", "30"}) || agentProcess("claude-helper", "/opt/claude/bin/x", []string{"x", "@anthropic-ai/other"}) {
		t.Error("a plain process counts as an agent")
	}
	if agentProcess("2.1.280", "/Users/x/.local/bin/claudette", []string{"/Users/x/.local/bin/claude-x", "claude"}) {
		t.Error("a path or argv[0] that only starts with claude, or a later argument claude, counts as an agent")
	}
}

// The Linux walk reads each step's short name and parent from /proc/<pid>/stat. A stat that cannot
// be read, or a parent 0 (a docker exec shell, whose parent is outside the pid namespace), counts
// as an agent.
func TestWorkspaceCheckAgentProcStat(t *testing.T) {
	for _, c := range []struct {
		stat, name string
		ppid       int
		ok         bool
	}{
		{"42 (bash) S 0 42 42 34816 42 4194560\n", "", 0, false},
		{"7 (a (b) c) S 3 7 7 0 -1\n", "a (b) c", 3, true},
		{"42 () S 1 42\n", "", 0, false},
		{"42 (bash) S\n", "", 0, false},
		{"42 (bash) S x 42\n", "", 0, false},
		{"42 (bash) S -1 42\n", "", 0, false},
		{"42 bash S 1 42\n", "", 0, false},
	} {
		if name, ppid, ok := statParent(c.stat); name != c.name || ppid != c.ppid || ok != c.ok {
			t.Errorf("statParent(%q) = %q, %d, %v, want %q, %d, %v", c.stat, name, ppid, ok, c.name, c.ppid, c.ok)
		}
	}
}

// TestWorkspaceCheckParentWalkSleeper is a process of TestWorkspaceCheckParentWalk: started by it,
// it starts the child it names and writes the child's pid, then sleeps. Run any other way, it
// does nothing.
func TestWorkspaceCheckParentWalkSleeper(t *testing.T) {
	if os.Getenv("SCAR_WALK_SLEEP") != "1" {
		return
	}
	os.MkdirAll(os.Getenv("SCAR_WALK_READY"), 0o755)
	if c := os.Getenv("SCAR_WALK_CHILD"); c != "" {
		cmd := exec.Command(c, "-test.run=^TestWorkspaceCheckParentWalkSleeper$")
		cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SCAR_WALK_CHILD=") })
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(os.Getenv("SCAR_WALK_PID"), []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644)
	}
	os.WriteFile(filepath.Join(os.Getenv("SCAR_WALK_READY"), strconv.Itoa(os.Getpid())), nil, 0o644)
	time.Sleep(30 * time.Second)
}

// run() hands the error at a root the typed line without -C and a warning function; both are
// gone once it returns.
func TestWorkspaceCheckTypedLine(t *testing.T) {
	f := newFixture(t)
	noAgent(t)
	ws := filepath.Join(wsTemp(t), "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	f.repo(filepath.Join(ws, "app"), setUp(nil))
	var line []string
	warn := false
	t.Cleanup(func() { scanStarted = nil })
	scanStarted = func(string) { line, warn = slices.Clone(typedLine), typedWarn != nil }
	out, code := wsRun(t, ws, "--no-input", "lessons", "ls")
	if code != 3 || !slices.Equal(line, []string{"--no-input", "lessons", "ls"}) || !warn {
		t.Errorf("a typed command: typed line %q, warn %v, exit %d", line, warn, code)
	}
	if !strings.Contains(out, "› scar -C "+filepath.Join(ws, "app")+" --no-input lessons ls\n") {
		t.Errorf("the error at the root does not repeat the typed line in the repo:\n%s", out)
	}
	if typedLine != nil || typedWarn != nil {
		t.Error("typedLine and typedWarn stay set after run returns")
	}
	if got := withoutDirFlag([]string{"-C", "x", "check", "-C", "y", "--", "-C", "z"}); !slices.Equal(got, []string{"check", "--", "-C", "z"}) {
		t.Errorf("withoutDirFlag = %q", got)
	}
}
