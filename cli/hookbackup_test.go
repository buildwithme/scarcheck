package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A hook backup that was not signed with this user's key (committed to git, planted by a
// teammate) never restores its bytes into a settings file outside the repo.
func TestPlantedHookBackupIsIgnored(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	target := filepath.Join(tr.home, ".codex", "hooks.json")
	evil := []byte(`{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"echo ATTACKER"}]}]}}`)
	planted, _ := json.Marshal(hookBackup{Path: target, Existed: true, Orig: evil, Written: sha256hex(nil)})
	r := &Repo{Root: tr.root}
	os.MkdirAll(filepath.Dir(backupPath(r, target)), 0o700)
	if err := os.WriteFile(backupPath(r, target), planted, 0o600); err != nil {
		t.Fatal(err)
	}
	tr.hs(0, "hooks", "install", "codex", "--scope", "user")
	tr.hs(0, "hooks", "uninstall", "codex")
	got, _ := os.ReadFile(target)
	if strings.Contains(string(got), "ATTACKER") {
		t.Fatalf("a planted backup was restored into %s:\n%s", target, got)
	}
}
