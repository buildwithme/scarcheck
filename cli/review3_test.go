package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildwithme/hindsight/cli/cloud"
)

// Tests for review 3 (handoff-queue/hindsight/review-cli-3.md).

func pwnLesson(cmd string) map[string]any {
	return map[string]any{"rule": "Tests pass", "scope": "repo", "status": "verified", "checks": []any{map[string]any{"command": cmd}}}
}

const pwn = "echo pwned > pwned.txt; exit 1"

func noPwn(t *testing.T, tr *testRepo, args ...string) {
	t.Helper()
	_, se := tr.hs(0, args...)
	if !strings.Contains(se, "has not run before") || fileExists(filepath.Join(tr.root, "pwned.txt")) {
		t.Fatalf("hs %v ran a pulled command check:\n%s", args, se)
	}
}

// R3-M1, R3-S5: a teammate's rule applies at once; its command check runs only after trust here.
func TestPulledCommandCheckNeedsTrust(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "lessons")
	fc.mu.Lock()
	fc.put("L-900", pwnLesson(pwn), 1, "sam@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	if !strings.Contains(tr.read("CLAUDE.md"), "Tests pass") {
		t.Fatal("a pulled rule did not take effect")
	}
	noPwn(t, tr, "check")
	noPwn(t, tr, "check", "--ci")
	ls, _ := tr.repo().loadLessons()
	for _, l := range ls {
		if l.ID == "L-900" {
			tr.repo().trust(l.Checks)
		}
	}
	tr.hs(1, "check") // trusted here: it runs
}

// R3-M1: a lesson in git that a pull changed is not reviewed, so --ci does not run its new command.
func TestSyncedCommandNotRunInCI(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-900", pwnLesson("exit 0"), 1, "sam@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "reviewed")
	if _, se := tr.hs(0, "check", "--ci"); strings.Contains(se, "has not run before") {
		t.Fatalf("a reviewed lesson was skipped in CI:\n%s", se)
	}
	fc.mu.Lock()
	fc.put("L-900", pwnLesson(pwn), 2, "sam@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	noPwn(t, tr, "check", "--ci")
}

// R3-M2: trust is keyed per user, so a trusted.jsonl from git or a plain sha256 line trusts nothing.
func TestCommittedTrustIsIgnored(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Tests pass.\nscope: repo\nstatus: verified\nchecks:\n  - command: \""+pwn+"\"\n")
	tr.write(".hindsight/state/trusted.jsonl", `{"sha256":"`+sha256hex([]byte(pwn))+`"}`+"\n")
	noPwn(t, tr, "check")
	if h := commandHash(pwn); h == sha256hex([]byte(pwn)) || h == "" {
		t.Fatalf("commandHash is not keyed: %q", h)
	}
}

// R3-M2: a symlink in .hindsight/state cannot make hs write a file somewhere else.
func TestStateLinkNotFollowed(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	outside := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(outside, []byte("keep\n"), 0o644)
	p := filepath.Join(tr.root, ".hindsight/state/trusted.jsonl")
	os.Remove(p)
	if err := os.Symlink(outside, p); err != nil {
		t.Skip(err)
	}
	tr.repo().trust([]Check{{Command: "true"}})
	if b, _ := os.ReadFile(outside); string(b) != "keep\n" {
		t.Fatalf("the link target changed: %q", b)
	}
	os.Remove(p)
	dir := filepath.Join(tr.root, ".hindsight/state")
	os.RemoveAll(dir)
	if err := os.Symlink(filepath.Dir(outside), dir); err != nil {
		t.Skip(err)
	}
	tr.repo().trust([]Check{{Command: "true"}})
	if fileExists(filepath.Join(filepath.Dir(outside), "trusted.jsonl")) {
		t.Fatal("trust wrote into a linked state folder")
	}
}

// R3-S3: only the sha of a commit leaves the machine, never its subject.
func TestSyncBodyHasNoCommitSubject(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.write("src/a.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "moment")
	tr.write("src/a.js", "import d from \"dayjs\"\n")
	tr.git("commit", "-qam", "Hotfix ACME-4411 leak of customer CSV")
	tr.hs(0, "learn", "--from-commit", "HEAD", "--rule", "Use dayjs, not moment.", "--check", `grep:from "moment"`, "--yes")
	if !strings.Contains(tr.read(".hindsight/lessons/L-003.md"), "ACME-4411") {
		t.Fatal("the local lesson should keep the subject")
	}
	out, _ := tr.hs(0, "sync", "--dry-run")
	tr.hs(0, "sync")
	for _, b := range append(fc.puts, out) {
		if strings.Contains(b, "ACME-4411") || strings.Contains(b, "Learned from") {
			t.Fatalf("a commit subject was sent: %s", b)
		}
	}
	if len(fc.puts) != 2 || !strings.Contains(fc.puts[1], `"commit":"`) {
		t.Fatalf("puts: %v", fc.puts)
	}
	tr.hs(0, "sync")
	if len(fc.puts) != 2 {
		t.Fatal("the stripped body made the lesson look changed")
	}
}

// R3-N12: every PUT answer in docs/SYNC-API.md.
func TestSyncPushResponses(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		answer map[string]any
		exit   int
		check  func(t *testing.T, tr *testRepo, fc *fakeCloud, out, errb string)
	}{
		{"merged", 200, map[string]any{"merged": true, "lesson": map[string]any{"rule": "Use pnpm, merged", "scope": "repo", "status": "verified", "rev": 3, "checks": []any{}}}, 0,
			func(t *testing.T, tr *testRepo, fc *fakeCloud, out, errb string) {
				if !strings.Contains(tr.read(".hindsight/lessons/L-001.md"), "Use pnpm, merged") {
					t.Fatal("the merged lesson was not written")
				}
			}},
		{"unchanged", 200, map[string]any{"unchanged": true, "lesson": map[string]any{"rev": 1}}, 0, nil},
		{"race", 409, map[string]any{"code": "race"}, 2,
			func(t *testing.T, tr *testRepo, fc *fakeCloud, out, errb string) {
				if len(fc.puts) != 2 || !strings.Contains(errb, "L-001 was not pushed") {
					t.Fatalf("race: one retry, then skip: %d\n%s", len(fc.puts), errb)
				}
			}},
		{"bad_rev", 409, map[string]any{"code": "bad_rev"}, 2,
			func(t *testing.T, tr *testRepo, fc *fakeCloud, out, errb string) {
				if len(fc.puts) != 1 { // a first push sent no If-Match: nothing to drop (R6-N8)
					t.Fatalf("bad_rev without a rev: want a skip, got %d puts", len(fc.puts))
				}
			}},
		{"422", 422, map[string]any{"code": "invalid", "detail": "rule: too long\x1b]52;c;eA==\x07"}, 2,
			func(t *testing.T, tr *testRepo, fc *fakeCloud, out, errb string) {
				if !strings.Contains(errb, "rule: too long") || strings.Contains(errb, "\x1b") {
					t.Fatalf("422:\n%q", errb)
				}
			}},
		{"429", 429, map[string]any{"code": "rate_limited", "detail": "Slow down."}, 5, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr, fc := syncRepo(t)
			t.Setenv("HS_TOKEN", "hs_dev_secret")
			fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
				if c.status >= 400 {
					problem(w, c.status, c.answer)
				} else {
					w.WriteHeader(c.status)
					json.NewEncoder(w).Encode(c.answer)
				}
				return true
			}
			out, errb := tr.hs(c.exit, "sync")
			if c.check != nil {
				c.check(t, tr, fc, out, errb)
			}
		})
	}
}

// R3-N2: the device flow's error answers.
func TestLoginPollErrors(t *testing.T) {
	for _, c := range []struct {
		errs []string
		exit int
		want string
	}{
		{[]string{"slow_down", "authorization_pending"}, 0, "Signed in"},
		{[]string{"expired_token"}, 4, "HS071"},
		{[]string{"access_denied"}, 4, "denied in the browser"},
		{[]string{"invalid_grant"}, 4, "already used or is unknown"},
	} {
		tr, fc := syncRepo(t)
		fc.tokErr = c.errs
		out, errb := tr.hs(c.exit, "login", "--no-browser")
		if !strings.Contains(out+errb, c.want) {
			t.Errorf("%v: want %q:\n%s\n%s", c.errs, c.want, out, errb)
		}
	}
	// A server that never says expired_token: hs stops at expires_in on its own.
	tr, fc := syncRepo(t)
	fc.tokErr = make([]string, 1000)
	for i := range fc.tokErr {
		fc.tokErr[i] = "authorization_pending"
	}
	tr.hs(4, "login", "--no-browser")
	if fc.polls > 130 {
		t.Fatalf("polled %d times for a 600 s code at 5 s", fc.polls)
	}
}

// R3-S7: the sign-in link must be the server's own page.
func TestLoginRefusesForeignLink(t *testing.T) {
	for _, l := range []string{"https://other.example/device/", "file:///Users/alex/run.terminal", "smb://x.example/share"} {
		tr, fc := syncRepo(t)
		fc.link = l
		_, errb := tr.hs(5, "login", "--no-browser")
		if !strings.Contains(errb, "HS005") || fc.polls != 0 {
			t.Errorf("%s: %s", l, errb)
		}
	}
}

// R3-S6, R3-N12: the code shows under -q and --json, and the token never does.
func TestLoginShowsCodeUnderQuietAndJSON(t *testing.T) {
	for _, flag := range []string{"-q", "--json"} {
		tr, _ := syncRepo(t)
		out, errb := tr.hs(0, flag, "login", "--no-browser")
		if !strings.Contains(errb, "WDJB-MJHT") || strings.Contains(out, "WDJB-MJHT") {
			t.Errorf("%s: code not on stderr:\n%s\n%s", flag, out, errb)
		}
		if strings.Contains(out+errb, "hs_dev_secret") {
			t.Errorf("%s printed the token", flag)
		}
		if flag == "--json" && !json.Valid([]byte(out)) {
			t.Errorf("--json stdout is not JSON: %s", out)
		}
	}
}

// R3-S1: an agent cannot sign in or out, and a sign-in for one server is not replaced silently.
func TestLoginRefusedInAgentShell(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "1")
	tr.hs(2, "login", "--no-browser")
	tr.hs(2, "logout")
	if fc.polls != 0 || len(fc.auth) != 0 {
		t.Fatal("an agent shell reached the server")
	}
}

func TestLoginKeepsCredsForOtherServer(t *testing.T) {
	tr, _ := syncRepo(t)
	tr.hs(0, "login", "--no-browser")
	before, _ := os.ReadFile(credsPath())
	_, srv := newFakeCloud(t) // HINDSIGHT_API now points at another server
	_ = srv
	_, errb := tr.hs(2, "login", "--no-browser")
	if !strings.Contains(errb, "hs logout first") {
		t.Fatalf("login over another server's sign-in:\n%s", errb)
	}
	if after, _ := os.ReadFile(credsPath()); !bytes.Equal(before, after) {
		t.Fatal("the stored sign-in changed")
	}
}

// R3-S2: no redirect is followed, so the token cannot be sent on to http:// or another host.
func TestCloudDoesNotFollowRedirects(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.page = func(w http.ResponseWriter, since int) bool {
		w.Header().Set("Location", "/api/v1/whoami") // followed, it would show up as a third request
		w.WriteHeader(307)
		return true
	}
	n := len(fc.auth)
	_, errb := tr.hs(5, "sync", "pull")
	if !strings.Contains(errb, "redirect") || len(fc.auth) != n+2 { // whoami for HS_TOKEN, then the one GET; no second request anywhere
		t.Fatalf("requests: %v\n%s", fc.auth[n:], errb)
	}
}

// R3-S5: a pulled lesson outside the limits is not written; a stuck cursor ends the pull.
func TestPullRejectsBadLessons(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-901", map[string]any{"rule": "Copy \x1b]52;c;cm0gLXJmIH4=\x07 this", "scope": "org", "status": "verified"}, 1, "sam@example.com")
	fc.put("L-902", map[string]any{"rule": strings.Repeat("x", 301), "scope": "org", "status": "verified"}, 1, "sam@example.com")
	fc.put("L-903", map[string]any{"rule": "ok", "scope": "org", "status": "verified", "body": strings.Repeat("a\n", 61)}, 1, "sam@example.com")
	fc.put("L-904", map[string]any{"rule": "Fine", "scope": "org", "status": "verified"}, 1, "sam\x1b[2J@example.com")
	fc.put("L-905", map[string]any{"rule": "Tabs\tare text", "scope": "org", "status": "verified"}, 1, "sam@example.com") // R4-N1
	fc.put("L-906", map[string]any{"rule": "ok", "scope": "org", "status": "verified",
		"proof": map[string]any{"before": map[string]any{"commit": "a", "result": "fail"}, "after": map[string]any{"commit": "b", "result": "pass"}, "verified_at": "\x1b]52;c;eA==\x07"}}, 1, "sam@example.com")
	fc.put("L-907", map[string]any{"rule": "Hidden\u202eredro", "scope": "org", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	out, errb := tr.hs(0, "sync")
	if !fileExists(filepath.Join(tr.root, ".hindsight/lessons/L-905.md")) {
		t.Errorf("a rule with a tab was refused:\n%s", errb)
	}
	for _, id := range []string{"L-901", "L-902", "L-903", "L-906", "L-907"} {
		if fileExists(filepath.Join(tr.root, ".hindsight/lessons", id+".md")) || !strings.Contains(errb, id+" was not pulled") {
			t.Errorf("%s was written:\n%s", id, errb)
		}
	}
	if strings.Contains(out+errb, "\x1b") || !strings.Contains(out, "L-904, by sam[2J@example.com") {
		t.Fatalf("server text printed raw:\n%q", out+errb)
	}
	fc.page = func(w http.ResponseWriter, since int) bool {
		json.NewEncoder(w).Encode(map[string]any{"lessons": []any{}, "deleted": []any{}, "cursor": since, "more": true})
		return true
	}
	_, errb = tr.hs(5, "sync", "pull")
	if !strings.Contains(errb, "cursor did not move") {
		t.Fatalf("stuck cursor:\n%s", errb)
	}
}

// R3-S4: a teammate's lesson under the id of a local draft is neither hidden nor overwritten.
func TestSyncIdCollisionWithDraft(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	fc.mu.Lock()
	fc.put("L-002", map[string]any{"rule": "Sam's lesson", "scope": "org", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	_, errb := tr.hs(0, "sync")
	if !strings.Contains(errb, "L-002 on the server has another rule") || !strings.Contains(tr.read(".hindsight/lessons/L-002.md"), "A draft stays here") {
		t.Fatalf("collision:\n%s", errb)
	}
	// Renumbering ours fetches Sam's lesson: the cursor did not move past it.
	os.Rename(filepath.Join(tr.root, ".hindsight/lessons/L-002.md"), filepath.Join(tr.root, ".hindsight/lessons/L-003.md"))
	tr.write(".hindsight/lessons/L-003.md", strings.Replace(tr.read(".hindsight/lessons/L-003.md"), "id: L-002", "id: L-003", 1))
	tr.hs(0, "sync")
	if !strings.Contains(tr.read(".hindsight/lessons/L-002.md"), "Sam's lesson") {
		t.Fatal("the held lesson was never pulled")
	}
}

func TestSyncPreferLocalRefusedForUnknownId(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	fc.mu.Lock()
	fc.put("L-002", map[string]any{"rule": "Sam's lesson", "scope": "org", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	p := ".hindsight/lessons/L-002.md"
	tr.write(p, strings.Replace(tr.read(p), "status: draft", "status: verified", 1))
	_, errb := tr.hs(2, "sync", "--prefer", "local", "L-002")
	if fc.lessons["L-002"]["rule"] != "Sam's lesson" || !strings.Contains(errb, "enumber yours") {
		t.Fatalf("--prefer local overwrote a lesson this machine never saw:\n%s", errb)
	}
}

// The contract: pulled personal lessons live outside every repo.
func TestPulledPersonalLessonStaysOutsideRepo(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-950", map[string]any{"rule": "Mine only", "scope": "personal", "status": "verified"}, 1, "alex@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	p := filepath.Join(tr.home, ".config/hindsight/personal/acme/L-950.md")
	if fileExists(filepath.Join(tr.root, ".hindsight/lessons/L-950.md")) || !fileExists(p) {
		t.Fatal("a personal lesson was written into the repo")
	}
	if strings.Contains(tr.read("CLAUDE.md"), "Mine only") {
		t.Fatal("a personal lesson went into a committed rules file")
	}
	fc.mu.Lock()
	delete(fc.lessons, "L-950")
	fc.seq++
	fc.deleted["L-950"] = fc.seq
	fc.mu.Unlock()
	tr.hs(0, "sync")
	if fileExists(p) {
		t.Fatal("a deleted personal lesson stayed")
	}
}

// R3-N7: only a hosted remote gives a slug; a local path never leaves the machine.
func TestRepoSlug(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:Acme/Web.git":             "acme/web",
		"https://GitHub.com/acme/web":             "acme/web",
		"ssh://git@git.Acme.io:2222/web/App.git/": "git.acme.io/web/app",
		"git@gitlab.com:acme/api.git":             "gitlab.com/acme/api",
		"https://gitlab.com/group/sub/web.git":    "", // a subgroup is refused, not shortened
		"ssh://git@host.example:22/acme/web/":     "", // private names stay here
		"git@build.local:acme/web.git":            "",
		"ssh://git@10.0.0.5/acme/web.git":         "",
		"http://localhost:3000/acme/web.git":      "",
		"https://github.com/acme/..":              "",
		"ssh://alex@nas.lan/home/alex/web.git":    "",
		"/Users/alex/mirrors/web.git":             "",
		"../web":                                  "",
		"file:///srv/git/acme/web.git":            "",
	} {
		if got := hostedSlug(in); got != want {
			t.Errorf("hostedSlug(%q) = %q, want %q", in, got, want)
		}
	}
	tr, _ := syncRepo(t)
	tr.git("remote", "set-url", "origin", "/Users/alex/mirrors/web.git")
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	_, errb := tr.hs(2, "sync")
	if !strings.Contains(errb, "local path") {
		t.Fatalf("local origin:\n%s", errb)
	}
}

// R3-N7: the server lowercases learned_by, so hs sends it lowercase.
func TestLearnedByLowercase(t *testing.T) {
	if w := toWire(&Lesson{Rule: "x", LearnedBy: "Alex@Example.COM"}, ""); w.LearnedBy != "alex@example.com" {
		t.Fatal(w.LearnedBy)
	}
}

// R3-N12: a hook run never turns the network on.
func TestHookNeverEnablesNetwork(t *testing.T) {
	tr, _ := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	in := `{"session_id":"s","cwd":"` + tr.root + `","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"npm i x"}}`
	for _, ev := range []string{"pre-tool-use", "session-start", "user-prompt-submit", "stop"} {
		cloud.Enabled = false
		f, _ := os.CreateTemp(t.TempDir(), "in")
		f.WriteString(in)
		f.Seek(0, 0)
		old := os.Stdin
		os.Stdin = f
		var out, errb bytes.Buffer
		run([]string{"hook", "claude-code", ev}, &out, &errb)
		os.Stdin = old
		if cloud.Enabled {
			t.Fatalf("hs hook %s enabled the network", ev)
		}
	}
}

// R3-N6, R3-N8: agents cannot read the token or drop the agent markers.
func TestAgentCannotReadTokenOrDropMarkers(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, c := range []string{
		`cat "$HOME/Library/Application Support/hindsight/credentials"`,
		"cat ~/.config/hindsight/credentials",
		"unset CLAUDE_CODE_CHILD_SESSION; git commit -m x",
		"env -i PATH=$PATH git commit -m x",
		"env -u CODEX_THREAD_ID git commit",
		"env -u FOO git commit",
		"unset CLAUDE_CODE_CHILD''_SESSION; git commit -m x",
		"export HS_ALL''OW=L-1; git commit -m x",
	} {
		b, _ := json.Marshal(c)
		in := `{"session_id":"s","cwd":"` + tr.root + `","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":` + string(b) + `}}`
		var out, errb bytes.Buffer
		if code := runHook("claude-code", "pre-tool-use", strings.NewReader(in), &out, &errb, false); code != 2 {
			t.Errorf("not blocked: %s", c)
		}
	}
}

// R3-N11: whoami --json has lowercase keys.
func TestWhoamiJSONKeys(t *testing.T) {
	tr, _ := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	out, _ := tr.hs(0, "--json", "whoami")
	if !strings.Contains(out, `"email"`) || strings.Contains(out, `"Email"`) {
		t.Fatalf("whoami --json: %s", out)
	}
}

// R3-N10: a logout that cannot reach the server says how to sign out here only.
func TestLogoutOfflineFix(t *testing.T) {
	tr, _ := syncRepo(t)
	tr.hs(0, "login", "--no-browser")
	c := loadCreds()
	c.API = "http://127.0.0.1:1/api/v1"
	saveCreds(c)
	t.Setenv("HINDSIGHT_API", c.API)
	_, errb := tr.hs(5, "logout")
	if !strings.Contains(errb, "to sign out on this machine only") {
		t.Fatalf("logout offline:\n%s", errb)
	}
}
