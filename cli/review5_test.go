package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Review cli-5 (e39e393, f33c928).

// fakeTomb is what the server keeps of a deleted lesson.
type fakeTomb struct {
	rev         int
	repo, scope any
}

func fakeDelete(fc *fakeCloud, id string) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.seq++
	l := fc.lessons[id]
	if l == nil { // the server has no row to delete: a tombstone here would be made up
		panic("fakeDelete: no lesson " + id)
	}
	t := fakeTomb{rev: l["rev"].(int), repo: l["repo"], scope: l["scope"]}
	if fc.tomb == nil {
		fc.tomb = map[string]fakeTomb{}
	}
	fc.tomb[id] = t // the server keeps the rev, repo and scope in the tombstone (409 deleted or id_taken)
	delete(fc.lessons, id)
	fc.deleted[id] = fc.seq
}

// R5b-M1: on a first sync the server's newer edit of the same lesson (same rule) is a
// conflict, not an overwrite; --prefer picks a side.
func TestSync428SameRuleIsConflict(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm, not npm", "scope": "repo", "repo": "acme/web", "status": "archived"}, 2, "sam@example.com")
	fc.mu.Unlock()
	_, errb := tr.hs(5, "sync")
	if !strings.Contains(errb, "HS031") || fc.lessons["L-001"]["rev"] != 2 || fc.lessons["L-001"]["status"] != "archived" {
		t.Fatalf("overwrote the server: %v\n%s", fc.lessons["L-001"], errb)
	}
	tr.hs(0, "sync", "--prefer", "local", "L-001")
	if fc.lessons["L-001"]["rev"] != 3 || fc.lessons["L-001"]["status"] != "verified" {
		t.Fatalf("--prefer local: %v", fc.lessons["L-001"])
	}
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm, not npm", "scope": "repo", "repo": "acme/web", "status": "archived"}, 4, "sam@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync", "--prefer", "remote", "L-001")
	if !strings.Contains(tr.read(".hindsight/lessons/L-001.md"), "status: archived") {
		t.Fatalf("--prefer remote:\n%s", tr.read(".hindsight/lessons/L-001.md"))
	}
}

// R5b-N10: a rule edited on the server, same evidence commit: the same lesson, so HS031.
func TestSync428SameEvidenceIsConflict(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm 9", "scope": "repo", "repo": "acme/web", "status": "verified", "learned_by": "alex@example.com",
		"evidence": []any{map[string]any{"commit": "abc1234"}}}, 2, "sam@example.com")
	fc.mu.Unlock()
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "scope: repo\n", "scope: repo\nlearned_by: alex@example.com\n", 1))
	_, errb := tr.hs(5, "sync")
	if !strings.Contains(errb, "HS031") || fc.lessons["L-001"]["rule"] != "Use pnpm 9" {
		t.Fatalf("%v\n%s", fc.lessons["L-001"], errb)
	}
}

// R5-S2: another rule and no shared commit on a fresh clone: say both choices, send no rev,
// and --prefer remote takes the server's.
func TestFreshCloneRuleEditedOnServer(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm 9", "scope": "repo", "repo": "acme/web", "status": "verified"}, 2, "sam@example.com")
	fc.mu.Unlock()
	_, errb := tr.hs(2, "sync")
	if !strings.Contains(errb, "--prefer remote L-001") || fc.lessons["L-001"]["rev"] != 2 {
		t.Fatalf("%v\n%s", fc.lessons["L-001"], errb)
	}
	tr.hs(0, "sync", "--prefer", "remote", "L-001")
	if !strings.Contains(tr.read(".hindsight/lessons/L-001.md"), "Use pnpm 9") {
		t.Fatal("not pulled")
	}
}

// Write-only keys get a 428 without remote: --prefer local uses the problem's rev.
func TestSync428NoRemotePreferLocal(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	n := len(fc.puts) // the first sync pushed already: count from here (R7-S3)
	fc.mu.Lock()
	fc.lessons["L-001"]["rule"] = "Use pnpm 9"
	fc.lessons["L-001"]["rev"] = 5
	fc.mu.Unlock()
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "Use pnpm, not npm", "Use pnpm, never npm", 1))
	fc.page = func(w http.ResponseWriter, since int) bool { // a write-only key reads nothing
		json.NewEncoder(w).Encode(map[string]any{"lessons": []any{}, "deleted": []any{}, "cursor": since, "more": false})
		return true
	}
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		if len(fc.puts) == n+1 { // no remote in the 409: only its rev
			problem(w, 409, map[string]any{"code": "conflict", "hs": "HS031", "base_rev": 1, "rev": 5, "fields": []string{"rule"}, "detail": id + ": changed on both sides."})
			return true
		}
		return false
	}
	tr.hs(0, "sync", "--prefer", "local", "L-001")
	if fc.lessons["L-001"]["rule"] != "Use pnpm, never npm" || fc.lessons["L-001"]["rev"] != 6 || len(fc.puts) != n+2 {
		t.Fatalf("%d puts: %v", len(fc.puts)-n, fc.lessons["L-001"])
	}
}

// R5-N1: an archived draft the server has as the same lesson reaches the 428, so HS031.
func TestArchivedDraftSameLessonConflicts(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	p := ".hindsight/lessons/L-002.md"
	tr.write(p, strings.Replace(tr.read(p), "status: draft", "status: archived", 1))
	fc.mu.Lock()
	fc.put("L-002", map[string]any{"rule": "A draft stays here", "scope": "repo", "repo": "acme/web", "status": "verified"}, 3, "sam@example.com")
	fc.mu.Unlock()
	_, errb := tr.hs(5, "sync")
	if !strings.Contains(errb, "L-002 changed here and on the server") {
		t.Fatal(errb)
	}
}

// R5-S3: a personal lesson learned here is not written again to the personal folder, and
// a server delete removes its file here.
func TestPersonalLearnedHereIsNotEchoed(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.lesson("L-003", "rule: Mine\nscope: personal\nstatus: verified\nchecks:\n  - file-absent: [z.lock]\n")
	tr.hs(0, "sync")
	out, errb := tr.hs(0, "sync")
	if strings.Contains(out+errb, "Pulled") {
		t.Fatalf("echoed:\n%s%s", out, errb)
	}
	if _, err := os.Stat(filepath.Join(personalDir("acme"), "L-003.md")); err == nil {
		t.Fatal("written to the personal folder too")
	}
	fakeDelete(fc, "L-003")
	tr.hs(0, "sync")
	if _, err := os.Stat(filepath.Join(tr.root, ".hindsight/lessons/L-003.md")); err == nil {
		t.Fatal("server delete not applied")
	}
}

// R5-N7: a personal file the state lists under lessons (an older sync.json) is still deleted.
func TestPersonalDeleteWithOldState(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-950", map[string]any{"rule": "Mine only", "scope": "personal", "status": "verified"}, 1, "alex@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	pf := filepath.Join(personalDir("acme"), "L-950.md")
	if _, err := os.Stat(pf); err != nil {
		t.Fatal("not pulled to the personal folder")
	}
	sp := filepath.Join(tr.root, ".hindsight/state/sync.json")
	var st map[string]any
	raw, _ := os.ReadFile(sp)
	json.Unmarshal(raw, &st)
	st["lessons"].(map[string]any)["L-950"] = map[string]any{"rev": 1}
	delete(st, "personal")
	raw, _ = json.Marshal(st)
	os.WriteFile(sp, raw, 0o600)
	fakeDelete(fc, "L-950")
	tr.hs(0, "sync")
	if _, err := os.Stat(pf); err == nil {
		t.Fatal("personal file left behind")
	}
}

// R5-S1: an SSH host alias resolves with ssh -G; one that does not stays unsyncable.
func TestSSHAliasSlug(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n[ \"$1\" = -G ] || exit 9\nif [ \"$2\" = github-work ]; then echo 'user git'; echo 'hostname github.com'; else echo \"hostname $2\"; fi\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tr.git("remote", "set-url", "origin", "git@github-work:acme/web.git")
	tr.hs(0, "sync")
	if len(fc.puts) == 0 || !strings.Contains(fc.puts[0], `"repo":"acme/web"`) {
		t.Fatalf("puts: %v", fc.puts)
	}
	tr.git("remote", "set-url", "origin", "git@nas-box:acme/web.git")
	_, errb := tr.hs(2, "sync")
	if !strings.Contains(errb, "git@nas-box:acme/web.git") || !strings.Contains(errb, "ssh -G") {
		t.Fatal(errb)
	}
	tr.git("remote", "set-url", "origin", "https://alex:hs_secret_pat@10.0.0.5/acme/web.git")
	if _, errb := tr.hs(2, "sync"); strings.Contains(errb, "hs_secret_pat") {
		t.Fatal("printed the remote's password")
	}
}

// R5-N2 / R5b-N2/N3: ssh.github.com is github.com; .GIT is dropped.
func TestSlugHostAliases(t *testing.T) {
	for in, want := range map[string]string{
		"ssh://git@ssh.github.com:443/acme/web.git": "acme/web",
		"https://gitlab.com/a/b.GIT":                "gitlab.com/a/b",
		"git@nas.tail1a2b.ts.net:alex/web.git":      "",
		"git@diskstation.fritz.box:alex/web.git":    "",
		"git@alex-pc.localdomain:alex/web.git":      "",
	} {
		if got := hostedSlug(in); got != want {
			t.Errorf("hostedSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

// R5b-N1: every accept slug comes back unchanged from its https remote; no refuse slug is
// ever produced.
func TestRepoSlugFixtureAcceptRefuse(t *testing.T) {
	raw, err := os.ReadFile("../docs/testdata/repo-slugs.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Accept, Refuse []string
		Remotes        []struct{ Remote, Slug string }
	}
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Accept) == 0 || len(f.Refuse) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	refused := map[string]bool{}
	for _, s := range f.Refuse {
		refused[s] = true
	}
	remote := func(s string) string {
		if strings.Count(s, "/") == 1 {
			return "https://github.com/" + s
		}
		return "https://" + s
	}
	for _, s := range f.Accept {
		if got := hostedSlug(remote(s)); got != s {
			t.Errorf("accept %q: got %q", s, got)
		}
	}
	for _, s := range f.Refuse {
		if got := hostedSlug(remote(s)); got != "" && refused[got] {
			t.Errorf("refuse %q: produced %q", s, got)
		}
	}
	for _, c := range f.Remotes {
		if got := hostedSlug(c.Remote); got != "" && refused[got] {
			t.Errorf("%q produced refused %q", c.Remote, got)
		}
	}
}

func fixtureText(t *testing.T, e string) string {
	var b strings.Builder
	for _, cp := range strings.Fields(e) {
		n, err := strconv.ParseUint(strings.TrimPrefix(cp, "U+"), 16, 32)
		if err != nil {
			t.Fatalf("fixture %q", e)
		}
		b.WriteRune(rune(n))
	}
	return b.String()
}

// The CLI and the server share docs/testdata/hidden-chars.json.
func TestHiddenCharsFixture(t *testing.T) {
	raw, err := os.ReadFile("../docs/testdata/hidden-chars.json")
	if err != nil {
		t.Fatal(err) // shared with the server: a missing file is a failure, not a skip
	}
	var f struct{ Refuse, Accept []string }
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Refuse) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	ok := func(rule, body string) error {
		return wireOK(wireLesson{Rule: rule, Body: body, Scope: "repo", Status: "verified"})
	}
	for _, e := range f.Refuse {
		s := "Use " + fixtureText(t, e) + "pnpm"
		if ok(s, "") == nil || ok("Use pnpm", s) == nil {
			t.Errorf("accepted %s", e)
		}
	}
	for _, e := range f.Accept {
		s := "Use " + fixtureText(t, e) + "pnpm"
		if err := ok("Use pnpm", s); err != nil {
			t.Errorf("body refused %s: %v", e, err)
		}
		if err := ok(s, ""); err != nil && !strings.ContainsAny(s, "\n\r") {
			t.Errorf("rule refused %s: %v", e, err)
		}
	}
}

// R5b-N7/N8: errors name the character and where it is; a run of variation selectors is
// refused at learn time, one (❤️) is not.
func TestHiddenAtNamesCodePoint(t *testing.T) {
	if got := hiddenAt("Use pnpm, not\u00adnpm", false, false); got != "U+00AD at 14" {
		t.Fatalf("%q", got)
	}
	err := wireOK(wireLesson{Rule: "x\U000E0041", Scope: "repo", Status: "verified"})
	if err == nil || !strings.Contains(err.Error(), "U+E0041 at 2") {
		t.Fatalf("%v", err)
	}
	if hiddenAt("I \u2764\ufe0f pnpm", false, true) != "" || hiddenAt("x\ufe0f\ufe0e", false, true) == "" || hiddenAt("x\ufe0f\ufe0e", false, false) != "" {
		t.Fatal("variation selectors")
	}
}

func TestLearnRefusesHiddenRule(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.txt", "x")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	tr.write("a.txt", "y")
	tr.git("commit", "-qam", "fix it")
	_, errb := tr.hs(2, "learn", "--from-commit", "HEAD", "--rule", "Use\u00adpnpm")
	if !strings.Contains(errb, "U+00AD at 4") {
		t.Fatal(errb)
	}
}

// R5-N3: limits count characters, not bytes.
func TestWireBodyCountsCharacters(t *testing.T) {
	if err := wireOK(wireLesson{Rule: "Use pnpm", Body: strings.Repeat("ж", 2500), Scope: "repo", Status: "verified"}); err != nil {
		t.Fatal(err)
	}
}

// R5-N4: a 429 while polling for the token slows down and keeps polling.
func TestLogin429KeepsPolling(t *testing.T) {
	tr, fc := syncRepo(t)
	fc.tok429 = 4 // more than cloud.Do's three waits: the poll loop itself keeps going
	if out, _ := tr.hs(0, "login", "--no-browser"); !strings.Contains(out, "Signed in") {
		t.Fatal(out)
	}
}

// R5-N5: a 404 (workspace gone) stops the run with HS004 after one request.
func TestSync404IsSignIn(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.page = func(w http.ResponseWriter, since int) bool {
		problem(w, 404, map[string]any{"code": "no_workspace", "detail": "No such workspace."})
		return true
	}
	_, errb := tr.hs(4, "sync")
	if !strings.Contains(errb, "HS004") || len(fc.puts) != 0 {
		t.Fatal(errb)
	}
	fc.page = nil
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		problem(w, 404, map[string]any{"code": "no_workspace", "detail": "No such workspace."})
		return true
	}
	if _, errb := tr.hs(4, "sync"); !strings.Contains(errb, "HS004") || len(fc.puts) != 1 {
		t.Fatalf("%d puts\n%s", len(fc.puts), errb)
	}
}

// R5b-N6: whoami for a key prints no stand-in role, the label once, and user null in --json.
func TestWhoamiAPIKeyNoRole(t *testing.T) {
	tr, fc := syncRepo(t)
	fc.apiKey = true
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	out, _ := tr.hs(0, "whoami")
	if strings.Contains(out, "member") || strings.Count(out, "CI deploy") != 1 {
		t.Fatal(out)
	}
	out, _ = tr.hs(0, "--json", "whoami")
	if !strings.Contains(out, `"user":null`) && !strings.Contains(out, `"user": null`) {
		t.Fatal(out)
	}
}

// hs logout after --token-stdin with an API key forgets it here and does not revoke it.
func TestLogoutAPIKeyDoesNotRevoke(t *testing.T) {
	tr, fc := syncRepo(t)
	fc.apiKey = true
	f, _ := os.CreateTemp(t.TempDir(), "tok")
	f.WriteString("hs_dev_secret\n")
	f.Seek(0, 0)
	old := os.Stdin
	os.Stdin = f
	tr.hs(0, "login", "--token-stdin")
	os.Stdin = old
	out, _ := tr.hs(0, "logout")
	if fc.revoked || !strings.Contains(out, "Forgot API key CI deploy") {
		t.Fatalf("revoked=%v\n%s", fc.revoked, out)
	}
	if _, err := os.Stat(credsPath()); err == nil {
		t.Fatal("credentials kept")
	}
}

// R3-S1: letter case does not get an agent's Write past the token or .hindsight/state.
func TestAgentCannotWriteTokenOrKeyAnyCase(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, p := range []string{
		filepath.Join(filepath.Dir(filepath.Dir(credsPath())), "Hindsight", "Credentials"),
		filepath.Join(tr.root, ".Hindsight", "State", "x.jsonl"),
	} {
		var out, errb bytes.Buffer
		if code := runHook("claude-code", "pre-tool-use", strings.NewReader(hookIn(tr, "Write", `{"file_path":`+jsonStr(p)+`,"content":"{}"}`)), &out, &errb, false); code != 2 {
			t.Errorf("not blocked: %s", p)
		}
	}
	if !touchesState("cat .Hindsight/State/sync.json") {
		t.Error("shell spelling with capitals")
	}
}

// R5-N6: a link at .hindsight itself counts as a link in the state path.
func TestStateLinkAtHindsightDir(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	cp := t.TempDir()
	os.Rename(filepath.Join(tr.root, ".hindsight"), filepath.Join(cp, "h"))
	os.Symlink(filepath.Join(cp, "h"), filepath.Join(tr.root, ".hindsight"))
	if err := appendJSONL(filepath.Join(tr.root, ".hindsight", "state", "trusted.jsonl"), trustRecord{"x"}); err == nil {
		t.Fatal("wrote through a .hindsight link")
	}
	if _, err := os.Stat(filepath.Join(cp, "h", "state", "trusted.jsonl")); err == nil {
		t.Fatal("file created in the link target")
	}
}
