package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctor(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "web")
	f.repo(dir, map[string]string{
		".scarcheck/config.toml":      "version = 1\nrepo = \"acme/web\"\n[compile]\ntargets = [\"claude-code\"]\n",
		".scarcheck/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n",
	})
	hs := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}

	// Never compiled, no hooks: two warnings with their fixes, and warnings alone exit 0.
	code, out, errb := hs("doctor")
	if code != 0 {
		t.Fatalf("scar doctor: exit %d\n%s%s", code, out, errb)
	}
	for _, want := range []string{"rules files are behind the lessons", "no agent or commit hook is installed", "0 problems, ", "scar compile", "scar hooks install claude-code", "more check"} {
		if !strings.Contains(out, want) {
			t.Errorf("scar doctor: want %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out+errb, "SC001") {
		t.Errorf("scar doctor still says not built:\n%s%s", out, errb)
	}

	if c, o, e := hs("compile"); c != 0 {
		t.Fatalf("scar compile: exit %d\n%s%s", c, o, e)
	}
	code, out, _ = hs("--json", "doctor")
	var env struct {
		Data struct {
			Problems int `json:"problems"`
			Findings []struct {
				Check string `json:"check"`
			} `json:"findings"`
		} `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &env) != nil {
		t.Fatalf("scar --json doctor: exit %d, not JSON:\n%s", code, out)
	}
	for _, x := range env.Data.Findings {
		if x.Check == "rules" {
			t.Errorf("scar doctor after compile: rules still flagged:\n%s", out)
		}
	}

	// A committed file the lesson's check matches: the lesson fails, a problem, exit 1.
	f.repo(dir, map[string]string{"src/a.ts": "import m from \"moment\"\n"})
	if code, out, _ = hs("doctor"); code != 1 || !strings.Contains(out, "L-001 fails its check") || !strings.Contains(out, "1 problem,") {
		t.Errorf("scar doctor with a failing lesson: exit %d, want 1 and the L-001 line:\n%s", code, out)
	}

	if code, _, errb = hs("doctor", "--report"); code != 2 || !strings.Contains(errb, "SC001") {
		t.Errorf("scar doctor --report: exit %d, want 2 and SC001 (not built yet):\n%s", code, errb)
	}

	other := filepath.Join(t.TempDir(), "other")
	f.repo(other, map[string]string{"a": "a\n"})
	var o2, e2 bytes.Buffer
	if c := run([]string{"-C", other, "--no-input", "doctor"}, &o2, &e2); c != 3 {
		t.Errorf("scar doctor outside a set-up repo: exit %d, want 3\n%s%s", c, o2.String(), e2.String())
	}
}

func TestDoctorFix(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "web")
	f.repo(dir, map[string]string{
		".scarcheck/config.toml":      "version = 1\nrepo = \"acme/web\"\n[compile]\ntargets = [\"claude-code\"]\n",
		".scarcheck/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n",
	})
	hs := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}
	lesson := readFile(t, filepath.Join(dir, ".scarcheck/lessons/L-001.md"))
	settings := filepath.Join(dir, ".claude", "settings.json")

	// No terminal, no --yes: the rules are compiled, the hooks are not installed, only named.
	code, out, errb := hs("doctor", "--fix")
	if code != 0 || strings.Contains(out, "rules files are behind") || !strings.Contains(errb, "scar hooks install claude-code") {
		t.Fatalf("scar doctor --fix: exit %d\n%s%s", code, out, errb)
	}
	rules := readFile(t, filepath.Join(dir, "CLAUDE.md"))
	if !strings.Contains(rules, "L-001") {
		t.Errorf("scar doctor --fix did not compile L-001 into CLAUDE.md:\n%s", rules)
	}
	if fileExists(settings) {
		t.Errorf("scar doctor --fix without a terminal or --yes installed hooks")
	}

	// Again: nothing left to compile, so nothing changes.
	if code, out, errb = hs("doctor", "--fix"); code != 0 || readFile(t, filepath.Join(dir, "CLAUDE.md")) != rules {
		t.Errorf("scar doctor --fix twice: exit %d, or CLAUDE.md changed\n%s%s", code, out, errb)
	}

	// --yes installs the Claude Code hooks in the project, and the hooks warning is gone.
	if code, out, errb = hs("doctor", "--fix", "--yes"); code != 0 || !fileExists(settings) || strings.Contains(out, "no agent or commit hook") {
		t.Errorf("scar doctor --fix --yes: exit %d, settings written %v\n%s%s", code, fileExists(settings), out, errb)
	}
	if readFile(t, filepath.Join(dir, ".scarcheck/lessons/L-001.md")) != lesson {
		t.Errorf("scar doctor --fix changed a lesson")
	}
	if code, _, errb = hs("doctor", "--yes"); code != 2 || !strings.Contains(errb, "SC001") {
		t.Errorf("scar doctor --yes without --fix: exit %d, want 2\n%s", code, errb)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A repo with no lessons yet: its rules files are not behind, and compile adds no empty block.
func TestDoctorNoLessons(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "web")
	f.repo(dir, map[string]string{
		".scarcheck/config.toml": "version = 1\nrepo = \"acme/web\"\n[compile]\ntargets = [\"claude-code\"]\n",
		"CLAUDE.md":              "# Web\n",
	})
	hs := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	if code, out := hs("doctor"); code != 0 || strings.Contains(out, "behind the lessons") {
		t.Errorf("scar doctor with no lessons: exit %d\n%s", code, out)
	}
	if code, out := hs("compile"); code != 0 {
		t.Fatalf("scar compile: exit %d\n%s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "CLAUDE.md")); string(b) != "# Web\n" {
		t.Errorf("compile with no lessons changed CLAUDE.md:\n%s", b)
	}
}
