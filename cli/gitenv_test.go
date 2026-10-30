package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A repo's own .git/config can name a promisor remote with an ext:: URL. Reading a
// missing object then makes git fetch, which runs the URL's command.
func TestGitNeverLazyFetches(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	for _, a := range [][]string{
		{"init", "-q"},
		{"symbolic-ref", "HEAD", "refs/heads/main"},
		{"config", "protocol.ext.allow", "always"},
		{"config", "remote.origin.url", "ext::sh -c touch% " + marker},
		{"config", "remote.origin.promisor", "true"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
	}
	// HEAD names a commit that is not in the repo.
	refs := filepath.Join(dir, ".git", "refs", "heads")
	if err := os.MkdirAll(refs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refs, "main"), []byte(strings.Repeat("1", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	plain := exec.Command("git", "-C", dir, "rev-list", "HEAD")
	plain.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=0")
	plain.Run()
	if _, err := os.Stat(marker); err != nil {
		t.Skip("this git does not lazily fetch here, so the fixture proves nothing")
	}
	os.Remove(marker)

	git(dir, "rev-list", "HEAD")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a repo's promisor remote ran a command through hs's git")
	}
}
