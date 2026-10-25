package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Logout partial: a credentials file from before kind was stored (no kind, no email) is an
// API key: forget it, never revoke it, and refuse --all-devices.
func TestLogoutOldKeyFileDoesNotRevoke(t *testing.T) {
	tr, fc := syncRepo(t)
	write := func() {
		os.MkdirAll(filepath.Dir(credsPath()), 0o700)
		raw, _ := json.Marshal(Creds{API: os.Getenv("HINDSIGHT_API"), Token: "hs_dev_secret", Workspace: "acme", Device: "CI deploy"})
		os.WriteFile(credsPath(), raw, 0o600)
	}
	write()
	if _, errb := tr.hs(2, "logout", "--all-devices"); !strings.Contains(errb, "API key") || fc.revoked {
		t.Fatalf("revoked=%v\n%s", fc.revoked, errb)
	}
	if _, err := os.Stat(credsPath()); err != nil {
		t.Fatal("refused --all-devices still removed the file")
	}
	tr.hs(0, "logout")
	if fc.revoked {
		t.Fatal("an old key file was revoked")
	}
	if _, err := os.Stat(credsPath()); err == nil {
		t.Fatal("credentials kept")
	}
}

// R6-S1: same evidence commit by the same person is the same lesson: HS031.
func TestSync428SameEvidenceSamePersonIsConflict(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "scope: repo\n", "scope: repo\nlearned_by: Alex@example.com\n", 1))
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm 9", "scope": "repo", "repo": "acme/web", "status": "verified", "learned_by": "alex@example.com",
		"evidence": []any{map[string]any{"commit": "abc1234"}}}, 2, "sam@example.com")
	fc.mu.Unlock()
	_, errb := tr.hs(5, "sync")
	if !strings.Contains(errb, "HS031") || !strings.Contains(errb, "Server: Use pnpm 9") || fc.lessons["L-001"]["rule"] != "Use pnpm 9" {
		t.Fatalf("%v\n%s", fc.lessons["L-001"], errb)
	}
}

// R6-S1: two people, one commit, two lessons under one id: renumber, never overwrite,
// not even with --prefer local.
func TestSameCommitTwoLessonsIsNotConflict(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(strings.Replace(tr.read(p), "Use pnpm, not npm", "Pin Node 20", 1), "scope: repo\n", "scope: repo\nlearned_by: sam@example.com\n", 1))
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm", "scope": "repo", "repo": "acme/web", "status": "verified", "learned_by": "alex@example.com",
		"evidence": []any{map[string]any{"commit": "abc1234"}}}, 2, "alex@example.com")
	fc.mu.Unlock()
	if _, errb := tr.hs(2, "sync"); !strings.Contains(errb, "enumber yours") || strings.Contains(errb, "HS031") {
		t.Fatal(errb)
	}
	tr.hs(2, "sync", "--prefer", "local", "L-001")
	if fc.lessons["L-001"]["rule"] != "Use pnpm" || fc.lessons["L-001"]["rev"] != 2 {
		t.Fatalf("overwritten: %v", fc.lessons["L-001"])
	}
}

// R6-S2: --prefer local on a 409 with no rev and no remote skips, naming lessons:read, and
// does not loop.
func TestSyncConflictNoRevPreferLocalSkips(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	n := len(fc.puts)
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "Use pnpm, not npm", "Use pnpm, never npm", 1))
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		problem(w, 409, map[string]any{"code": "conflict", "base_rev": 1, "fields": []string{"rule"}, "detail": id + ": changed on both sides."})
		return true
	}
	_, errb := tr.hs(2, "sync", "--prefer", "local", "L-001")
	if !strings.Contains(errb, "lessons:read") || len(fc.puts) != n+1 {
		t.Fatalf("%d puts\n%s", len(fc.puts)-n, errb)
	}
}

// R6-S2: a write-only key on a fresh clone gets a 428 with no remote: skip, naming lessons:read.
func TestWriteOnlyKey428(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.page = func(w http.ResponseWriter, since int) bool {
		problem(w, 403, map[string]any{"code": "scope", "detail": "This key cannot read lessons."})
		return true
	}
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		problem(w, 428, map[string]any{"code": "if_match_required", "rev": 2})
		return true
	}
	_, errb := tr.hs(2, "sync", "push")
	if !strings.Contains(errb, "lessons:read") || len(fc.puts) != 1 {
		t.Fatalf("%d puts\n%s", len(fc.puts), errb)
	}
}

// R6-S3: an emoji (ZWJ) in a commit subject does not block hs learn when --rule is given;
// a rule made from such a subject says to pass --rule.
func TestLearnZWJSubject(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.txt", "x")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	tr.write("a.txt", "y")
	tr.git("commit", "-qam", "\U0001F9D1\u200d\U0001F4BB better dx")
	_, errb := tr.hs(2, "learn", "--from-commit", "HEAD", "--yes")
	if !strings.Contains(errb, "pass --rule") {
		t.Fatal(errb)
	}
	// exit 1: the check does not verify (HS010), so it is saved as a draft; it got past the
	// hidden-character check, which exits 2
	out, errb := tr.hs(1, "learn", "--from-commit", "HEAD", "--rule", "Use pnpm", "--check", "file-absent:x.lock", "--yes")
	if strings.Contains(out+errb, "hidden character") || !strings.Contains(errb, "HS010") {
		t.Fatal(errb)
	}
}

// R6-S4: a lesson deleted on the server before this clone's first sync is HS031, not a
// silent re-create; --prefer remote deletes it here, --prefer local re-creates it.
func TestFreshCloneKeepsServerDelete(t *testing.T) {
	for _, side := range []string{"remote", "local"} {
		tr, fc := syncRepo(t)
		t.Setenv("HS_TOKEN", "hs_dev_secret")
		fc.mu.Lock()
		fc.put("L-001", map[string]any{"rule": "Use pnpm, not npm", "scope": "repo", "repo": "acme/web", "status": "verified"}, 1, "sam@example.com")
		fc.mu.Unlock()
		fakeDelete(fc, "L-001")
		_, errb := tr.hs(5, "sync")
		if !strings.Contains(errb, "HS031") || !strings.Contains(errb, "L-001 was deleted on the server") {
			t.Fatal(errb)
		}
		for _, b := range fc.puts {
			if strings.Contains(b, "Use pnpm, not npm") {
				t.Fatal("re-created without asking")
			}
		}
		tr.hs(0, "sync", "--prefer", side, "L-001")
		_, err := os.Stat(filepath.Join(tr.root, ".hindsight/lessons/L-001.md"))
		if side == "remote" && err == nil {
			t.Fatal("--prefer remote kept the file")
		}
		// rev 2: the tombstone kept rev 1, --prefer local resent with If-Match: 1 (409 deleted).
		if side == "local" && (err != nil || fc.lessons["L-001"] == nil || fc.lessons["L-001"]["rev"] != 2) {
			t.Fatalf("--prefer local: %v %v", err, fc.lessons["L-001"])
		}
	}
}

// R6-N1: an ssh -G that hangs (a Match exec child holding the pipe) cannot hang hs sync.
func TestSSHHangTimesOut(t *testing.T) {
	tr, _ := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	bin := t.TempDir()
	pids := filepath.Join(bin, "pids")
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nsleep 30 &\necho $! $$ > "+pids+"\nexec sleep 30\n"), 0o755)
	t.Cleanup(func() { killPids(pids) })
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tr.git("remote", "set-url", "origin", "gh-work:acme/web.git")
	start := time.Now()
	tr.hs(2, "sync")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

// R6-N2/N3: a glob deeper than hindsight/ is fine; a hard link to the token is the token.
func TestKeyGlobAndTokenLink(t *testing.T) {
	if touchesState("ls /x/Hindsight/cli/*.go") || !touchesState("cat ~/.config/hindsight/*") {
		t.Fatal("keyGlob")
	}
	tr := newTestRepo(t)
	tr.init("claude-code")
	os.MkdirAll(filepath.Dir(credsPath()), 0o700)
	os.WriteFile(credsPath(), []byte("{}"), 0o600)
	link := filepath.Join(filepath.Dir(filepath.Dir(credsPath())), "notes.json")
	if err := os.Link(credsPath(), link); err != nil {
		t.Skip(err)
	}
	var out, errb bytes.Buffer
	if code := runHook("claude-code", "pre-tool-use", strings.NewReader(hookIn(tr, "Write", `{"file_path":`+jsonStr(link)+`,"content":"{}"}`)), &out, &errb, false); code != 2 {
		t.Fatal("a Write through a hard link to the token was allowed")
	}
}

// R6-N4/N5: clean drops hidden characters; a password with a space is not printed.
func TestCleanAndNoUserinfo(t *testing.T) {
	if got := clean("a\u202eb\u200bc"); got != "abc" {
		t.Fatalf("%q", got)
	}
	if got := noUserinfo("https://u:p ss@10.0.0.5/a/b.git"); strings.Contains(got, "p ss") || got != "https://10.0.0.5/a/b.git" {
		t.Fatal(got)
	}
}

// R6-N6: a 404 without no_workspace is a wrong HINDSIGHT_API, not a sign-in; a device-code
// 429 has no runaway-job hint.
func TestLoginWrongAPI(t *testing.T) {
	tr, _ := syncRepo(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer srv.Close()
	t.Setenv("HINDSIGHT_API", srv.URL)
	if _, errb := tr.hs(5, "login", "--no-browser"); !strings.Contains(errb, "HINDSIGHT_API") || !strings.Contains(errb, "HS005") {
		t.Fatal(errb)
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		problem(w, 429, map[string]any{"code": "rate_limited", "detail": "Slow down."})
	}))
	defer srv2.Close()
	t.Setenv("HINDSIGHT_API", srv2.URL+"/api/v1")
	if _, errb := tr.hs(5, "login", "--no-browser"); strings.Contains(errb, "runaway") || !strings.Contains(errb, "HS005") {
		t.Fatal(errb)
	}
}

// R6-N7: an archived draft that only shares an evidence commit with the server's lesson is
// not sent (only the same rule is).
func TestArchivedDraftSharedCommitNotPushed(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	p := ".hindsight/lessons/L-002.md"
	tr.write(p, strings.Replace(tr.read(p), "status: draft\n", "status: archived\nlearned_by: alex@example.com\nevidence:\n  - commit: def5678\n", 1))
	fc.mu.Lock()
	fc.put("L-002", map[string]any{"rule": "Another rule", "scope": "repo", "repo": "acme/web", "status": "verified", "learned_by": "alex@example.com",
		"evidence": []any{map[string]any{"commit": "def5678"}}}, 3, "alex@example.com")
	fc.mu.Unlock()
	tr.hs(0, "sync")
	for _, b := range fc.puts {
		if strings.Contains(b, "A draft stays here") {
			t.Fatalf("archived draft sent: %s", b)
		}
	}
}

// R6-N8: bad_rev drops the If-Match without using up the retry, so --prefer local still
// lands after the 428 that follows.
func TestBadRevThen428PreferLocal(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.hs(0, "sync")
	p := ".hindsight/lessons/L-001.md"
	tr.write(p, strings.Replace(tr.read(p), "Use pnpm, not npm", "Use pnpm, never npm", 1))
	n := len(fc.puts)
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		if len(fc.puts) == n+1 {
			problem(w, 409, map[string]any{"code": "bad_rev", "detail": "No such rev."})
			return true
		}
		return false
	}
	tr.hs(0, "sync", "--prefer", "local", "L-001")
	if fc.lessons["L-001"]["rule"] != "Use pnpm, never npm" || fc.lessons["L-001"]["rev"] != 2 || len(fc.puts) != n+3 {
		t.Fatalf("%d puts, %v", len(fc.puts)-n, fc.lessons["L-001"])
	}
}
