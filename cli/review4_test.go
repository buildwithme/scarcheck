package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review 4 (verifying 38fc394).

func hookIn(tr *testRepo, tool, input string) string {
	return `{"session_id":"s1","cwd":"` + tr.root + `","hook_event_name":"PreToolUse","tool_name":"` + tool + `","tool_input":` + input + `}`
}

// R3-S4: another repo's L-001 (the pull, filtered by repo, never sent it) is not ours to
// overwrite, even with --prefer local and a lesson tracked in git.
func TestSecondRepoFirstSyncDoesNotOverwrite(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "lessons")
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Api's own lesson", "scope": "repo", "repo": "acme/api", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	fc.page = func(w http.ResponseWriter, since int) bool { // repo=acme/web: acme/api's L-001 is not in it
		json.NewEncoder(w).Encode(map[string]any{"lessons": []any{}, "deleted": []any{}, "cursor": since, "more": false})
		return true
	}
	_, errb := tr.hs(2, "sync", "--prefer", "local", "L-001")
	if fc.lessons["L-001"]["rule"] != "Api's own lesson" || fc.lessons["L-001"]["rev"] != 1 || !strings.Contains(errb, "enumber yours") {
		t.Fatalf("another repo's lesson was overwritten: %v\n%s", fc.lessons["L-001"], errb)
	}
}

// W3-M3: the server's 409 id_taken is an id clash: renumber, never overwrite or retry.
func TestSyncIdTakenIsAClash(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		problem(w, 409, map[string]any{"code": "id_taken", "detail": id + " belongs to another repo."})
		return true
	}
	out, errb := tr.hs(2, "sync")
	if len(fc.puts) != 1 || !strings.Contains(errb, "belongs to another repo") || !strings.Contains(errb, "enumber yours") || strings.Contains(out, "Up to date") {
		t.Fatalf("id_taken: %d puts\n%s%s", len(fc.puts), out, errb)
	}
}

// Web-3 d: a read-only key is HS004, a redirect is never a skip, and a skip is never a success.
func TestSyncPushRefusals(t *testing.T) {
	for _, c := range []struct {
		status int
		answer map[string]any
		exit   int
		want   string
	}{
		{403, map[string]any{"code": "scope", "detail": "An API key never writes personal lessons."}, 2, "An API key never writes personal lessons."},
		{403, map[string]any{"code": "role", "detail": "Members cannot."}, 2, "Members cannot."},
		{403, map[string]any{"code": "wrong_workspace", "detail": "Not this workspace."}, 4, "HS004"},
		{302, map[string]any{}, 5, "redirect"},
	} {
		tr, fc := syncRepo(t)
		t.Setenv("HS_TOKEN", "hs_dev_secret")
		fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
			problem(w, c.status, c.answer)
			return true
		}
		out, errb := tr.hs(c.exit, "sync")
		if !strings.Contains(errb, c.want) || strings.Contains(out, "Up to date") {
			t.Errorf("%d %v:\n%s%s", c.status, c.answer, out, errb)
		}
	}
}

// Web-3 c: archiving a draft is not approving it.
func TestArchivedDraftNeverSyncs(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "lessons", "archive", "L-002", "--reason", "not needed")
	out, _ := tr.hs(0, "sync", "--dry-run")
	tr.hs(0, "sync")
	for _, b := range append(fc.puts, out) {
		if strings.Contains(b, "A draft stays here") {
			t.Fatalf("an archived draft was sent: %s", b)
		}
	}
	if len(fc.puts) != 1 {
		t.Fatalf("puts: %v", fc.puts)
	}
}

// R4-S1: a git-ignored lesson file is not reviewed, so --ci does not run its command.
func TestIgnoredLessonNeedsTrustInCI(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.write(".gitignore", ".hindsight/lessons/\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "lessons stay out of git")
	fc.mu.Lock()
	fc.put("L-900", pwnLesson(pwn), 1, "sam@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync", "pull")
	noPwn(t, tr, "check", "--ci", "--all")
}

// R4-S2: pulled personal lessons keep their ids; a new lesson does not take one.
func TestNewLessonSkipsPersonalId(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-003", map[string]any{"rule": "Mine only", "scope": "personal", "status": "verified"}, 1, "alex@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	if n, err := nextLessonNumber(tr.repo()); err != nil || n != 4 {
		t.Fatalf("next lesson number %d, %v, want 4", n, err)
	}
	// A local L-003 made before that (or by hand) is not sent with the personal lesson's rev.
	tr.lesson("L-003", "rule: Repo lesson\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [y.lock]\n")
	_, errb := tr.hs(2, "sync")
	if fc.lessons["L-003"]["rule"] != "Mine only" || !strings.Contains(errb, "enumber yours") {
		t.Fatalf("the personal lesson was overwritten: %v\n%s", fc.lessons["L-003"], errb)
	}
}

// R4-N3: a personal lesson already on disk is not pulled and reported again while a change is held.
func TestHeldSyncDoesNotRepullPersonal(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	fc.mu.Lock()
	fc.put("L-950", map[string]any{"rule": "Mine only", "scope": "personal", "status": "verified"}, 1, "alex@example.com")
	fc.put("L-001", map[string]any{"rule": "Use pnpm, theirs", "scope": "repo", "status": "verified"}, 2, "sam@example.com")
	fc.mu.Unlock()
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "Use pnpm, not npm", "Use pnpm, ours", 1))
	out, _ := tr.hs(5, "sync") // HS031: held
	if !strings.Contains(out, "L-950") {
		t.Fatalf("first pull: %s", out)
	}
	out, _ = tr.hs(5, "sync")
	if strings.Contains(out, "L-950") {
		t.Fatalf("pulled again: %s", out)
	}
}

// R4-N2: only a line that is the subject is dropped, not every line that contains it.
func TestWireBodyDropsOnlySubjectLines(t *testing.T) {
	l := &Lesson{Evidence: []Evidence{{Commit: "abc1234 wip"}}, Body: "Learned from abc1234: wip\n\nNever push a wip branch to main.\n\nFix: wip"}
	if got := wireBody(l); got != "Never push a wip branch to main." {
		t.Fatalf("%q", got)
	}
}

// R3-S1: Write and Edit cannot rewrite the sign-in token or the allow key.
func TestAgentCannotWriteTokenOrKey(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, in := range []string{
		hookIn(tr, "Write", `{"file_path":`+jsonStr(credsPath())+`,"content":"{}"}`),
		hookIn(tr, "Edit", `{"file_path":`+jsonStr(allowKeyPath())+`,"old_string":"a","new_string":"b"}`),
		hookIn(tr, "apply_patch", `{"command":`+jsonStr("*** Begin Patch\n*** Add File: "+allowKeyPath()+"\n+x\n*** End Patch")+`}`),
	} {
		var out, errb bytes.Buffer
		if code := runHook("claude-code", "pre-tool-use", strings.NewReader(in), &out, &errb, false); code != 2 {
			t.Errorf("not blocked: %s", in)
		}
	}
	var out, errb bytes.Buffer
	if code := runHook("claude-code", "pre-tool-use", strings.NewReader(hookIn(tr, "Write", `{"file_path":"src/hindsight/allow-list.md","content":"x"}`)), &out, &errb, false); code != 0 {
		t.Errorf("a repo file was refused: %s", errb.String())
	}
}

func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }

// R3-M2: a link at a folder inside .hindsight/state is not followed.
func TestStateSubfolderLinkNotFollowed(t *testing.T) {
	tr, _ := syncRepo(t)
	elsewhere := t.TempDir()
	state := filepath.Join(tr.root, ".hindsight/state")
	os.MkdirAll(state, 0o700)
	os.RemoveAll(filepath.Join(state, "sessions"))
	os.RemoveAll(filepath.Join(state, "hook-backups"))
	os.Symlink(elsewhere, filepath.Join(state, "sessions"))
	os.Symlink(elsewhere, filepath.Join(state, "hook-backups"))
	var out, errb bytes.Buffer
	if code := runHook("claude-code", "pre-tool-use", strings.NewReader(hookIn(tr, "Bash", `{"command":"npm i x"}`)), &out, &errb, false); code != 2 {
		t.Fatalf("not blocked: %s", errb.String())
	}
	post := strings.Replace(hookIn(tr, "Write", `{"file_path":"src/a.js","content":"x"}`), "PreToolUse", "PostToolUse", 1)
	tr.write("src/a.js", "x")
	runHook("claude-code", "post-tool-use", strings.NewReader(post), &out, &errb, false)
	tr.hs(0, "hooks", "install", "claude-code") // installs; the backup is not written through the link
	if ents, _ := os.ReadDir(elsewhere); len(ents) > 0 {
		t.Fatalf("wrote through a linked state folder: %v", ents)
	}
}

// R4-N4: a linked sync.json is HS020 with a fix, not a crash report.
func TestSyncStateLinkIsHS020(t *testing.T) {
	tr, _ := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	os.MkdirAll(filepath.Join(tr.root, ".hindsight/state"), 0o700)
	os.Symlink(filepath.Join(t.TempDir(), "x.json"), filepath.Join(tr.root, ".hindsight/state/sync.json"))
	if _, errb := tr.hs(1, "sync"); !strings.Contains(errb, "HS020") || !strings.Contains(errb, "Delete the link") {
		t.Fatalf("linked sync.json:\n%s", errb)
	}
}

// Web-3: commits on the wire are shas only; a hand-written ref is dropped, not sent to be refused.
func TestWireCommitsAreShas(t *testing.T) {
	l := &Lesson{Rule: "x", Evidence: []Evidence{{Commit: "ABC1234 fix the build"}, {Commit: "HEAD~1"}, {Correction: "Codex session 3f2a, turn 2"}},
		Proof: &Proof{Before: ProofStep{Commit: "abc1234", Result: "fail"}, After: ProofStep{Commit: "main", Result: "pass"}}}
	w := toWire(l, "acme/web")
	if len(w.Evidence) != 2 || w.Evidence[0].Commit != "abc1234" || w.Evidence[1].Commit != "" || w.Evidence[1].Agent != "Codex" || w.Proof != nil {
		t.Fatalf("%+v proof %+v", w.Evidence, w.Proof)
	}
	l.Proof.After.Commit = "DEF5678"
	if w := toWire(l, "acme/web"); w.Proof == nil || w.Proof.After.Commit != "def5678" || l.Proof.After.Commit != "DEF5678" {
		t.Fatalf("proof %+v", w.Proof)
	}
}

// Web-3: a GitLab remote syncs as host/owner/name.
func TestSyncSendsHostSlug(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.git("remote", "set-url", "origin", "git@gitlab.com:Acme/Web.git")
	tr.hs(0, "sync")
	if len(fc.puts) != 1 || !strings.Contains(fc.puts[0], `"repo":"gitlab.com/acme/web"`) {
		t.Fatalf("puts: %v", fc.puts)
	}
}
