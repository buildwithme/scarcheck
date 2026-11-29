package main

import (
	"bytes"
	"encoding/json"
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

// hiddenAt refuses and accepts what docs/testdata/hidden-chars.json lists.
func TestHiddenCharsFixture(t *testing.T) {
	raw, err := os.ReadFile("../docs/testdata/hidden-chars.json")
	if err != nil {
		t.Fatal(err) // a missing file is a failure, not a skip
	}
	var f struct{ Refuse, Accept []string }
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Refuse) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	for _, e := range f.Refuse {
		s := "Use " + fixtureText(t, e) + "pnpm"
		if hiddenAt(s, false, false) == "" || hiddenAt(s, true, false) == "" {
			t.Errorf("accepted %s", e)
		}
	}
	for _, e := range f.Accept {
		s := "Use " + fixtureText(t, e) + "pnpm"
		if at := hiddenAt(s, true, false); at != "" {
			t.Errorf("body refused %s: %s", e, at)
		}
		if at := hiddenAt(s, false, false); at != "" && !strings.ContainsAny(s, "\n\r") {
			t.Errorf("rule refused %s: %s", e, at)
		}
	}
}

// R5b-N7/N8: errors name the character and where it is; a run of variation selectors is
// refused at learn time, one (❤️) is not.
func TestHiddenAtNamesCodePoint(t *testing.T) {
	if got := hiddenAt("Use pnpm, not\u00adnpm", false, false); got != "U+00AD at 14" {
		t.Fatalf("%q", got)
	}
	if got := hiddenAt("x\U000E0041", false, false); got != "U+E0041 at 2" {
		t.Fatalf("%q", got)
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

// R3-S1: letter case does not get an agent's Write past the allow key or .hindsight/state.
func TestAgentCannotWriteKeyAnyCase(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, p := range []string{
		filepath.Join(filepath.Dir(filepath.Dir(allowKeyPath())), "Hindsight", "Allow.key"),
		filepath.Join(tr.root, ".Hindsight", "State", "x.jsonl"),
	} {
		var out, errb bytes.Buffer
		if code := runHook("claude-code", "pre-tool-use", strings.NewReader(hookIn(tr, "Write", `{"file_path":`+jsonStr(p)+`,"content":"{}"}`)), &out, &errb, false); code != 2 {
			t.Errorf("not blocked: %s", p)
		}
	}
	if !touchesState("cat .Hindsight/State/events.jsonl") {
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
	if err := appendJSONL(&Repo{Root: tr.root}, ".hindsight/state/trusted.jsonl", trustRecord{"x"}); err == nil {
		t.Fatal("wrote through a .hindsight link")
	}
	if _, err := os.Stat(filepath.Join(cp, "h", "state", "trusted.jsonl")); err == nil {
		t.Fatal("file created in the link target")
	}
}
