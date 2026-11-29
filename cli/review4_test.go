package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review 4 (verifying 38fc394).

func hookIn(tr *testRepo, tool, input string) string {
	return `{"session_id":"s1","cwd":"` + tr.root + `","hook_event_name":"PreToolUse","tool_name":"` + tool + `","tool_input":` + input + `}`
}

// R4-N2: only a line that is the subject is dropped, not every line that contains it.
func TestBodyNoSubjectsDropsOnlySubjectLines(t *testing.T) {
	l := &Lesson{Evidence: []Evidence{{Commit: "abc1234 wip"}}, Body: "Learned from abc1234: wip\n\nNever push a wip branch to main.\n\nFix: wip"}
	if got := bodyNoSubjects(l); got != "Never push a wip branch to main." {
		t.Fatalf("%q", got)
	}
}

// R3-S1: Write and Edit cannot rewrite the allow key.
func TestAgentCannotWriteKey(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	for _, in := range []string{
		hookIn(tr, "Write", `{"file_path":`+jsonStr(allowKeyPath())+`,"content":"{}"}`),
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
	tr := lessonRepo(t)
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
