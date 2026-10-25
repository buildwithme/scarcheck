package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R8-S1: a new lesson that only reuses a deleted id (409 deleted, never synced here) is
// told to renumber.
func TestNewLessonOnTombstoneSaysRenumber(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	tr.lesson("L-003", "rule: Pin Node 20\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [x.lock]\n")
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		if id == "L-003" {
			problem(w, 409, map[string]any{"code": "deleted", "rev": 3, "detail": id + " was deleted on the server."})
			return true
		}
		return false
	}
	_, se := tr.hs(5, "sync", "push")
	if !strings.Contains(se, "renumber") || !strings.Contains(se, "HS031") {
		t.Fatal(se)
	}
}

// R8-N1: hs sync push over a delete gives push-only steps; a device token is not told to
// get a key with lessons:read. hs sync push never pulls, so the key kinds read the same
// there (R9-N5); a write-only key stops at hs sync's pull and sends nothing.
func TestPushOnlyDeleteMessagesPerKey(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm, not npm", "scope": "repo", "repo": "acme/web", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	fakeDelete(fc, "L-001")
	_, se := tr.hs(5, "sync", "push")
	if !strings.Contains(se, "hs sync push --prefer local L-001") || strings.Contains(se, "Keep it for the team: hs sync --prefer local") {
		t.Fatal(se)
	}
	if strings.Contains(se, "use a key with lessons:read") {
		t.Fatal(se)
	}
	fc.page = func(w http.ResponseWriter, since int) bool {
		problem(w, 403, map[string]any{"code": "scope", "detail": "This key cannot read lessons."})
		return true
	}
	n := len(fc.puts)
	_, se = tr.hs(2, "sync")
	if !strings.Contains(se, "HS001") || len(fc.puts) != n {
		t.Fatalf("%d PUTs\n%s", len(fc.puts)-n, se)
	}
}

// R8-N3: the pull's next_id covers ids this checkout never saw (another repo's, or deleted
// before max_id existed); without it, max_id from pages still works (TestDeletedIDNotReused).
func TestNextIDFromPull(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.nextID = 10
	tr.hs(0, "sync")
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

// R8-N4: quoted and $VAR config paths count; a glob in a Hindsight checkout does not.
func TestCfgGlob(t *testing.T) {
	for _, c := range []string{`cat "$XDG_CONFIG_HOME"/hindsight/*`, `cat $XDG_CONFIG_HOME/hindsight/*`, `cat ${XDG_CONFIG_HOME}/hindsight/*.key`, `cat ~/Library/"Application Support"/hindsight/*`} {
		if !touchesState(c) {
			t.Fatal(c)
		}
	}
	if touchesState("ls /x/Hindsight/*.md") || touchesState("ls ~/src/hindsight/cli/*.go") {
		t.Fatal("a checkout glob")
	}
}

// R8-N5: cut at the last @, so digits or a slash in the userinfo never print.
func TestNoUserinfoLastAt(t *testing.T) {
	for in, bad := range map[string]string{"https://u:12/34@10.0.0.5/a.git": "12/34", "https://to/ken:x@git.acme.io/a/b": "to/ken", "https://u:p@ss/w@10.0.0.5/a.git": "ss/w"} {
		if got := noUserinfo(in); strings.Contains(got, bad) {
			t.Fatal(got)
		}
	}
}
