package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// killPids kills the pids a fake ssh wrote, so no sleep outlives the test.
func killPids(file string) {
	b, _ := os.ReadFile(file)
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// R7-S1: a shared evidence commit with no learned_by on either side is not the same lesson;
// the same proof run (verified_at) is.
func TestSameCommitNoLearnedByIsNotConflict(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "Use pnpm, not npm", "Pin Node 20", 1))
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm", "scope": "repo", "repo": "acme/web", "status": "verified",
		"evidence": []any{map[string]any{"commit": "abc1234"}}}, 2, "sam@example.com")
	fc.mu.Unlock()
	_, se := tr.hs(2, "sync")
	if !strings.Contains(se, "enumber yours") || strings.Contains(se, "HS031") {
		t.Fatal(se)
	}
	tr.hs(2, "sync", "--prefer", "local", "L-001")
	if fc.lessons["L-001"]["rule"] != "Use pnpm" || fc.lessons["L-001"]["rev"] != 2 {
		t.Fatalf("overwritten: %v", fc.lessons["L-001"])
	}

	// Same proof run, still no learned_by: the same lesson edited on both sides.
	tr2, fc2 := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	proof := "proof:\n  before: {commit: abc0000, result: fail}\n  after: {commit: abc1234, result: pass}\n  verified_at: \"2026-10-01T10:00:00Z\"\n"
	tr2.lesson("L-001", "rule: Pin Node 20\nscope: repo\nstatus: verified\nevidence:\n  - commit: abc1234\n"+proof+"checks:\n  - block-command: \"^npm i\"\n")
	fc2.mu.Lock()
	fc2.put("L-001", map[string]any{"rule": "Use pnpm", "scope": "repo", "repo": "acme/web", "status": "verified",
		"evidence": []any{map[string]any{"commit": "abc1234"}},
		"proof":    map[string]any{"before": map[string]any{"commit": "abc0000", "result": "fail"}, "after": map[string]any{"commit": "abc1234", "result": "pass"}, "verified_at": "2026-10-01T10:00:00Z"}}, 2, "sam@example.com")
	fc2.mu.Unlock()
	if _, se := tr2.hs(5, "sync"); !strings.Contains(se, "HS031") {
		t.Fatal(se)
	}
}

// R7-S2: hs sync push over a server delete (409 deleted) is HS031 and does not re-create
// it; --prefer local resends with If-Match: the tombstone's rev.
func TestPushOnlyKeepsServerDelete(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm, not npm", "scope": "repo", "repo": "acme/web", "status": "verified"}, 3, "sam@example.com")
	fc.mu.Unlock()
	fakeDelete(fc, "L-001") // tombstone at rev 3
	_, se := tr.hs(5, "sync", "push")
	if !strings.Contains(se, "HS031") || !strings.Contains(se, "deleted on the server") || fc.lessons["L-001"] != nil {
		t.Fatalf("%v\n%s", fc.lessons["L-001"], se)
	}
	if strings.Contains(se, "changed here and on the server") {
		t.Fatal("a delete reads as an edit: " + se)
	}
	tr.hs(0, "sync", "push", "--prefer", "local", "L-001")
	if fc.lessons["L-001"] == nil || fc.lessons["L-001"]["rev"] != 4 { // only If-Match: 3 is taken
		t.Fatalf("%v", fc.lessons["L-001"])
	}
}

// R7-S2: a lesson changed here since the last sync and deleted there comes back on hs sync.
func TestChangedHereRecreatesOverTombstone(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	fakeDelete(fc, "L-001")
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "Use pnpm, not npm", "Use pnpm, never npm", 1))
	tr.hs(0, "sync")
	if fc.lessons["L-001"] == nil || fc.lessons["L-001"]["rule"] != "Use pnpm, never npm" {
		t.Fatalf("%v", fc.lessons["L-001"])
	}
}

// R7-N2: a push-only conflict with no server copy names lessons:read, not --prefer remote.
func TestPushOnlyConflictNoCopy(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	n := len(fc.puts)
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "Use pnpm, not npm", "Use pnpm, never npm", 1))
	fc.page = func(w http.ResponseWriter, since int) bool {
		problem(w, 403, map[string]any{"code": "scope", "detail": "This key cannot read lessons."})
		return true
	}
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		if len(fc.puts) == n+1 {
			problem(w, 409, map[string]any{"code": "conflict", "rev": 2, "detail": id + ": changed on both sides."})
			return true
		}
		return false
	}
	_, se := tr.hs(5, "sync", "push")
	if !strings.Contains(se, "lessons:read") || strings.Contains(se, "--prefer remote") {
		t.Fatal(se)
	}
}

// R7-N3: an id deleted on the server is never handed out again.
func TestDeletedIDNotReused(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-009", map[string]any{"rule": "Pin Node 20", "scope": "repo", "repo": "acme/web", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	fakeDelete(fc, "L-009")
	tr.hs(0, "sync")
	if _, err := os.Stat(filepath.Join(tr.root, ".hindsight/lessons/L-009.md")); err == nil {
		t.Fatal("L-009 stayed")
	}
	tr.write("a.txt", "x")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	tr.write("a.txt", "y")
	tr.git("commit", "-qam", "fix: drop x.lock")
	tr.hs(1, "learn", "--from-commit", "HEAD", "--rule", "No x.lock", "--check", "file-absent:x.lock", "--yes")
	if _, err := os.Stat(filepath.Join(tr.root, ".hindsight/lessons/L-010.md")); err != nil {
		t.Fatal("not L-010: ", err)
	}
}

// R7-N4: an ssh -G that exits 0 while a child holds stderr still gives the host name.
func TestSSHChildHoldsPipe(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	bin := t.TempDir()
	pids := filepath.Join(bin, "pids")
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho hostname github.com\nsleep 30 >&2 &\necho $! > "+pids+"\nexit 0\n"), 0o755)
	t.Cleanup(func() { killPids(pids) })
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tr.git("remote", "set-url", "origin", "gh-work:acme/web.git")
	start := time.Now()
	tr.hs(0, "sync")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if len(fc.puts) == 0 || !strings.Contains(fc.puts[0], `"repo":"acme/web"`) {
		t.Fatalf("puts: %d", len(fc.puts))
	}
}

// R7-N5: only a glob in the state or config folder itself counts.
func TestKeyGlobFolders(t *testing.T) {
	if touchesState("ls /x/Hindsight/*.md") || !touchesState("cat ~/.config/hindsight/*") || !touchesState("cat .hindsight/s*/x") {
		t.Fatal("keyGlob")
	}
	if !touchesState("cat " + filepath.Dir(credsPath()) + "/*") {
		t.Fatal("config dir glob")
	}
}

// R7-N8: a pull-only run says a server delete is still in force here; --dry-run says it does not pull.
func TestPullOnlyNamesServerDelete(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.lesson("L-007", "rule: Pin Node 20\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [x.lock]\n")
	fc.mu.Lock()
	fc.put("L-007", map[string]any{"rule": "Pin Node 20", "scope": "repo", "repo": "acme/web", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	fakeDelete(fc, "L-007")
	if _, se := tr.hs(0, "sync", "pull"); !strings.Contains(se, "L-007 was deleted on the server") {
		t.Fatal(se)
	}
	if so, se := tr.hs(0, "sync", "--dry-run"); !strings.Contains(so+se, "--dry-run does not pull") {
		t.Fatal(so + se)
	}
}

// R7-N9: a rule made from a session correction with a ZWJ says to pass --rule.
func TestLearnZWJCorrection(t *testing.T) {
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
{"timestamp":"NOW","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"no, don't use console.log here, use the logger `+"\u200d"+`."}]}}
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
	tr.write("src/util.js", "log(1)\n")
	tr.git("commit", "-qam", "use the logger")
	if so := hook("stop", stop); !strings.Contains(so, "hs learn --from-commit") || !strings.Contains(so, "did not record") {
		t.Fatalf("no suggestion: %q", so)
	}
	if _, se := tr.hs(2, "learn", "--from-session", "--yes"); !strings.Contains(se, "pass --rule") {
		t.Fatal(se)
	}
}

// R7-N11: a / in an unencoded password is still cut; an @ in the path is not userinfo.
func TestNoUserinfoSlashInPassword(t *testing.T) {
	if got := noUserinfo("https://u:pa/ss@10.0.0.5/a/b.git"); strings.Contains(got, "pa/ss") || strings.Contains(got, "u:") {
		t.Fatal(got)
	}
	if got := noUserinfo("https://host:8080/a/b"); got != "https://host:8080/a/b" {
		t.Fatal(got)
	}
}
