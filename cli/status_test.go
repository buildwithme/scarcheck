package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestStatus(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "web")
	f.repo(dir, map[string]string{
		".scarcheck/config.toml":      "version = 1\nrepo = \"acme/web\"\n[compile]\ntargets = [\"claude-code\"]\n",
		".scarcheck/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n",
		".scarcheck/lessons/L-002.md": "---\nid: L-002\nrule: Run the linter before you push.\nscope: repo\nstatus: draft\n---\n",
	})
	hs := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}

	code, out, errb := hs("status")
	if code != 0 {
		t.Fatalf("scar status: exit %d\n%s%s", code, out, errb)
	}
	for _, want := range []string{"acme/web · 2 lessons", "2 apply here", "1 verified", "1 draft", "caught   0 repeats here", "claude-code"} {
		if !strings.Contains(out, want) {
			t.Errorf("scar status: want %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "is not built") || strings.Contains(errb, "SC001") {
		t.Errorf("scar status still says not built:\n%s%s", out, errb)
	}

	// The rules files were never compiled: that needs you, and -q prints only that.
	code, out, _ = hs("-q", "status")
	if code != 0 || !strings.Contains(out, "needs you: rules files are out of date · scar compile") || strings.Contains(out, "lessons ") {
		t.Errorf("scar -q status: exit %d, want only the needs-you line:\n%s", code, out)
	}
	if c, o, e := hs("compile"); c != 0 {
		t.Fatalf("scar compile: exit %d\n%s%s", c, o, e)
	}
	code, out, _ = hs("-q", "status")
	if code != 0 || out != "" {
		t.Errorf("scar -q status after compile: exit %d, want no output:\n%q", code, out)
	}
	_, out, _ = hs("status")
	if !strings.Contains(out, "up to date") {
		t.Errorf("scar status after compile: want rules up to date:\n%s", out)
	}

	code, out, _ = hs("--json", "status")
	var env struct {
		Data struct {
			Repo     string         `json:"repo"`
			Apply    int            `json:"apply"`
			Rules    string         `json:"rules"`
			Lessons  map[string]int `json:"lessons"`
			NeedsYou []string       `json:"needs_you"`
		} `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &env) != nil {
		t.Fatalf("scar --json status: exit %d, not JSON:\n%s", code, out)
	}
	got := env.Data
	if got.Repo != "acme/web" || got.Apply != 2 || got.Rules != "ok" || got.Lessons["draft"] != 1 || got.NeedsYou == nil || len(got.NeedsYou) != 0 {
		t.Errorf("scar --json status: got %+v", got)
	}

	// Not set up: exit 3, as the help says.
	other := filepath.Join(t.TempDir(), "other")
	f.repo(other, map[string]string{"a": "a\n"})
	var o2, e2 bytes.Buffer
	if c := run([]string{"-C", other, "--no-input", "status"}, &o2, &e2); c != 3 {
		t.Errorf("scar status outside a set-up repo: exit %d, want 3\n%s%s", c, o2.String(), e2.String())
	}
}
