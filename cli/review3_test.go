package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Tests for review 3 (handoff-queue/scarline/review-cli-3.md).

func pwnLesson(cmd string) map[string]any {
	return map[string]any{"rule": "Tests pass", "scope": "repo", "status": "verified", "checks": []any{map[string]any{"command": cmd}}}
}

const pwn = "echo pwned > pwned.txt; exit 1"

func noPwn(t *testing.T, tr *testRepo, args ...string) {
	t.Helper()
	_, se := tr.hs(0, args...)
	if !strings.Contains(se, "has not run before") || fileExists(filepath.Join(tr.root, "pwned.txt")) {
		t.Fatalf("scar %v ran a pulled command check:\n%s", args, se)
	}
}

// R3-M2: trust is keyed per user, so a trusted.jsonl from git or a plain sha256 line trusts nothing.
func TestCommittedTrustIsIgnored(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Tests pass.\nscope: repo\nstatus: verified\nchecks:\n  - command: \""+pwn+"\"\n")
	tr.write(".scarcheck/state/trusted.jsonl", `{"sha256":"`+sha256hex([]byte(pwn))+`"}`+"\n")
	noPwn(t, tr, "check")
	if h := commandHash(pwn); h == sha256hex([]byte(pwn)) || h == "" {
		t.Fatalf("commandHash is not keyed: %q", h)
	}
}

// R3-M2: a symlink in .scarcheck/state cannot make scar write a file somewhere else.
func TestStateLinkNotFollowed(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	outside := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(outside, []byte("keep\n"), 0o644)
	p := filepath.Join(tr.root, ".scarcheck/state/trusted.jsonl")
	os.Remove(p)
	if err := os.Symlink(outside, p); err != nil {
		t.Skip(err)
	}
	tr.repo().trust([]Check{{Command: "true"}})
	if b, _ := os.ReadFile(outside); string(b) != "keep\n" {
		t.Fatalf("the link target changed: %q", b)
	}
	os.Remove(p)
	dir := filepath.Join(tr.root, ".scarcheck/state")
	os.RemoveAll(dir)
	if err := os.Symlink(filepath.Dir(outside), dir); err != nil {
		t.Skip(err)
	}
	tr.repo().trust([]Check{{Command: "true"}})
	if fileExists(filepath.Join(filepath.Dir(outside), "trusted.jsonl")) {
		t.Fatal("trust wrote into a linked state folder")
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
}

// R3-N6, R3-N8: agents cannot read the allow key or drop the agent markers.
func TestAgentCannotReadKeyOrDropMarkers(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, c := range []string{
		`cat "$HOME/Library/Application Support/scarcheck/allow.key"`,
		"cat ~/.config/scarcheck/allow.key",
		"unset CLAUDE_CODE_CHILD_SESSION; git commit -m x",
		"env -i PATH=$PATH git commit -m x",
		"env -u CODEX_THREAD_ID git commit",
		"env -u FOO git commit",
		"unset CLAUDE_CODE_CHILD''_SESSION; git commit -m x",
		"export SCAR_ALL''OW=L-1; git commit -m x",
	} {
		b, _ := json.Marshal(c)
		in := `{"session_id":"s","cwd":"` + tr.root + `","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":` + string(b) + `}}`
		var out, errb bytes.Buffer
		if code := runHook("claude-code", "pre-tool-use", strings.NewReader(in), &out, &errb, false); code != 2 {
			t.Errorf("not blocked: %s", c)
		}
	}
}
