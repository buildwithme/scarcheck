package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R6-S3: an emoji (ZWJ) in a commit subject does not block scar learn when --rule is given;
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
	// exit 1: the check does not verify (SC010), so it is saved as a draft; it got past the
	// hidden-character check, which exits 2
	out, errb := tr.hs(1, "learn", "--from-commit", "HEAD", "--rule", "Use pnpm", "--check", "file-absent:x.lock", "--yes")
	if strings.Contains(out+errb, "hidden character") || !strings.Contains(errb, "SC010") {
		t.Fatal(errb)
	}
}

// R6-N2/N3: a glob deeper than scarcheck/ is fine; a hard link to the allow key is the key.
func TestKeyGlobAndKeyLink(t *testing.T) {
	if touchesState("ls /x/Scarcheck/cli/*.go") || !touchesState("cat ~/.config/scarcheck/*") {
		t.Fatal("keyGlob")
	}
	tr := newTestRepo(t)
	tr.init("claude-code")
	os.MkdirAll(filepath.Dir(allowKeyPath()), 0o700)
	os.WriteFile(allowKeyPath(), make([]byte, 32), 0o600)
	link := filepath.Join(filepath.Dir(filepath.Dir(allowKeyPath())), "notes.json")
	if err := os.Link(allowKeyPath(), link); err != nil {
		t.Skip(err)
	}
	var out, errb bytes.Buffer
	if code := runHook("claude-code", "pre-tool-use", strings.NewReader(hookIn(tr, "Write", `{"file_path":`+jsonStr(link)+`,"content":"{}"}`)), &out, &errb, false); code != 2 {
		t.Fatal("a Write through a hard link to the allow key was allowed")
	}
}
