package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Scarline was renamed Scarcheck: a repo set up before keeps its lessons. The first run moves
// .scarline to .scarcheck in one rename.
func TestLegacyFolderMoves(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", rulesLesson)
	if err := os.Rename(filepath.Join(tr.root, ".scarcheck"), filepath.Join(tr.root, ".scarline")); err != nil {
		t.Fatal(err)
	}
	r, herr := openRepo(tr.root)
	if herr != nil {
		t.Fatalf("open: %+v", herr)
	}
	if !fileExists(filepath.Join(tr.root, ".scarcheck", "lessons", "L-001.md")) {
		t.Errorf("L-001 is not in .scarcheck: %v", entriesUnder(t, tr.root))
	}
	if _, err := os.Lstat(filepath.Join(tr.root, ".scarline")); err == nil {
		t.Error(".scarline is still there")
	}
	if _, herr := compileIn(r); herr != nil {
		t.Fatalf("compile: %+v", herr)
	}
	if !strings.Contains(tr.read("CLAUDE.md"), "L-001") {
		t.Error("CLAUDE.md lost L-001 after the move")
	}

	// Both folders: .scarcheck is used and .scarline is left alone.
	os.MkdirAll(filepath.Join(tr.root, ".scarline", "lessons"), 0o755)
	os.WriteFile(filepath.Join(tr.root, ".scarline", "config.toml"), []byte("x"), 0o644)
	if _, herr := openRepo(tr.root); herr != nil {
		t.Fatalf("open with both folders: %+v", herr)
	}
	if fileBytes(filepath.Join(tr.root, ".scarline", "config.toml")) != "x" {
		t.Error("the old folder was touched while .scarcheck exists")
	}
}

// Rules files written before the rename: old markers are read as ours (one block, not two), and
// the Cursor and Cline files move to their new names.
func TestLegacyRulesFiles(t *testing.T) {
	tr, r := rulesRepo(t, "claude-code,cursor,cline")
	if _, herr := compileIn(r); herr != nil {
		t.Fatalf("compile: %+v", herr)
	}
	old := func(s string) string {
		s = strings.ReplaceAll(s, "<!-- scarcheck:", "<!-- scarline:")
		return strings.Replace(s, "description: Scarcheck lessons", "description: Scarline lessons", 1)
	}
	tr.write("CLAUDE.md", "# mine\n\n"+old(tr.read("CLAUDE.md")))
	for _, f := range []string{".cursor/rules/scarcheck.mdc", ".clinerules/scarcheck.md"} {
		b := old(tr.read(f))
		os.Remove(filepath.Join(tr.root, f))
		tr.write(strings.Replace(f, "scarcheck", "scarline", 1), b)
	}
	if out, herr := compileIn(r); herr != nil {
		t.Fatalf("compile over the old files: %+v\n%s", herr, out)
	}
	c := tr.read("CLAUDE.md")
	if strings.Contains(c, "scarline:") || strings.Count(c, "<!-- scarcheck:start") != 1 || !strings.HasPrefix(c, "# mine\n") {
		t.Errorf("CLAUDE.md:\n%s", c)
	}
	for _, f := range []string{".cursor/rules/scarcheck.mdc", ".clinerules/scarcheck.md"} {
		if b := tr.read(f); !strings.Contains(b, "L-001") || strings.Contains(b, "scarline") || strings.Contains(b, "Scarline") {
			t.Errorf("%s:\n%s", f, b)
		}
		if fileExists(filepath.Join(tr.root, strings.Replace(f, "scarcheck", "scarline", 1))) {
			t.Errorf("the old %s is still there", f)
		}
	}
}

// The user folder from before the rename stays in use while it is the only one.
func TestLegacyConfigFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SCAR_TEST_HOME", home)
	parent := filepath.Join(home, ".config")
	if runtime.GOOS == "darwin" {
		parent = filepath.Join(home, "Library", "Application Support")
	}
	if p, _ := homePath(homeConfig, ""); p != filepath.Join(parent, "scarcheck") {
		t.Errorf("no folder yet: %s", p)
	}
	os.MkdirAll(filepath.Join(parent, "scarline"), 0o700)
	if p, _ := homePath(homeConfig, "allow.key"); p != filepath.Join(parent, "scarline", "allow.key") {
		t.Errorf("only the old folder: %s", p)
	}
	os.MkdirAll(filepath.Join(parent, "scarcheck"), 0o700)
	if p, _ := homePath(homeConfig, ""); p != filepath.Join(parent, "scarcheck") {
		t.Errorf("both folders: %s", p)
	}
}
