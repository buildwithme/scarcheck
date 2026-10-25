package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/buildwithme/hindsight/cli/cloud"
)

// Aligns the CLI with the server's web-4 fixes (ed34594).

// The CLI refuses what web/server/lesson.js HIDDEN refuses: format characters (soft hyphen,
// tags), line separators and variation selectors 17-256, but not plain text.
func TestWireOKFormatChars(t *testing.T) {
	for _, r := range []string{"Use\u00adpnpm", "Use pnpm\U000E0041", "Use pnpm\U000E0100", "Use\u2029pnpm", "Use\u061cpnpm", "Use\u206apnpm"} {
		if wireOK(wireLesson{Rule: r, Scope: "repo", Status: "verified"}) == nil {
			t.Errorf("accepted %q", r)
		}
	}
	if err := wireOK(wireLesson{Rule: "Use pnpm, café ✓ 日本", Scope: "repo", Status: "verified"}); err != nil {
		t.Errorf("refused plain text: %v", err)
	}
}

// RFC 8628: slow_down adds 5 s to the interval for every later poll, and polling goes on.
func TestLoginSlowDownAddsFiveSeconds(t *testing.T) {
	tr, fc := syncRepo(t)
	var slept []time.Duration
	cloud.Sleep = func(d time.Duration) { slept = append(slept, d) }
	fc.tokErr = []string{"slow_down", "authorization_pending", "slow_down", "authorization_pending"}
	tr.hs(0, "login", "--no-browser")
	want := []time.Duration{5, 10, 10, 15, 15}
	if len(slept) != len(want) {
		t.Fatalf("slept %v", slept)
	}
	for i, d := range want {
		if slept[i] != d*time.Second {
			t.Fatalf("slept %v, want %v s", slept, want)
		}
	}
}

// The CLI and the server share docs/testdata/repo-slugs.json: "" means send nothing.
func TestRepoSlugFixture(t *testing.T) {
	raw, err := os.ReadFile("../docs/testdata/repo-slugs.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Remotes []struct{ Remote, Slug string }
	}
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Remotes) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	for _, c := range f.Remotes {
		if got := hostedSlug(c.Remote); got != c.Slug {
			t.Errorf("hostedSlug(%q) = %q, want %q", c.Remote, got, c.Slug)
		}
	}
}

// 428 with remote: our rule on the server means the same lesson, so hs retries with If-Match.
func TestSync428SameRuleRetries(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.mu.Lock()
	fc.put("L-001", map[string]any{"rule": "Use pnpm, not npm", "scope": "repo", "repo": "acme/web", "status": "verified"}, 1, "sam@example.com")
	fc.mu.Unlock()
	fc.page = func(w http.ResponseWriter, since int) bool { // this pull did not return it
		json.NewEncoder(w).Encode(map[string]any{"lessons": []any{}, "deleted": []any{}, "cursor": since, "more": false})
		return true
	}
	tr.hs(0, "sync")
	if fc.lessons["L-001"]["rev"] != 2 {
		t.Fatalf("not retried with If-Match: %v", fc.lessons["L-001"])
	}
}

// scope_change in both directions: a skip with the server's detail and what to do.
func TestSyncScopeChange(t *testing.T) {
	for scope, want := range map[string]string{"personal": "Set its scope back", "repo": "Set it back to scope: personal"} {
		tr, fc := syncRepo(t)
		t.Setenv("HS_TOKEN", "hs_dev_secret")
		p := ".hindsight/lessons/L-001.md"
		tr.write(p, strings.Replace(tr.read(p), "scope: repo", "scope: "+scope, 1))
		fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
			problem(w, 409, map[string]any{"code": "scope_change", "detail": id + " can't change scope."})
			return true
		}
		_, errb := tr.hs(2, "sync")
		if !strings.Contains(errb, "can't change scope.") || !strings.Contains(errb, want) {
			t.Errorf("%s:\n%s", scope, errb)
		}
	}
}

// An API key has no user: whoami and login name the key.
func TestWhoamiAPIKey(t *testing.T) {
	tr, fc := syncRepo(t)
	fc.apiKey = true
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	if out, _ := tr.hs(0, "whoami"); !strings.Contains(out, "API key · CI deploy") {
		t.Fatalf("whoami:\n%s", out)
	}
}

// The per-token day cap: a long Retry-After is reported with the time, not slept through.
func TestSyncDayCap(t *testing.T) {
	tr, fc := syncRepo(t)
	t.Setenv("HS_TOKEN", "hs_dev_secret")
	fc.putHook = func(w http.ResponseWriter, id string, raw []byte) bool {
		w.Header().Set("Retry-After", "40000")
		problem(w, 429, map[string]any{"code": "rate_limited", "retry_after": 40000, "detail": "Slow down: at most 1500 of these per 1440 minutes."})
		return true
	}
	_, errb := tr.hs(5, "sync")
	if !strings.Contains(errb, "is limiting this token") || !strings.Contains(errb, "Try again after") || !strings.Contains(errb, "11h7m0s") || !strings.Contains(errb, "last used") {
		t.Fatalf("day cap:\n%s", errb)
	}
}
