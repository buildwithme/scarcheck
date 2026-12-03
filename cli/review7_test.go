package main

import (
	"bytes"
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

// R7-N5: only a glob in the state or config folder itself counts.
func TestKeyGlobFolders(t *testing.T) {
	if touchesState("ls /x/Scarcheck/*.md") || !touchesState("cat ~/.config/scarcheck/*") || !touchesState("cat .scarcheck/s*/x") {
		t.Fatal("keyGlob")
	}
	if !touchesState("cat " + filepath.Dir(allowKeyPath()) + "/*") {
		t.Fatal("config dir glob")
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
	if so := hook("stop", stop); !strings.Contains(so, "scar learn --from-commit") || !strings.Contains(so, "did not record") {
		t.Fatalf("no suggestion: %q", so)
	}
	if _, se := tr.hs(2, "learn", "--from-session", "--yes"); !strings.Contains(se, "pass --rule") {
		t.Fatal(se)
	}
}
