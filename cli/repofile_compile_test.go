package main

// The compile part of check 2 of docs/specs/hands-off-p1d-repo-files.md, at the function level:
// runCompile.

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const rulesLesson = "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n"

// rulesRepo is a repo after scar init with targets and one verified lesson.
func rulesRepo(t *testing.T, targets string) (*testRepo, *Repo) {
	t.Helper()
	tr := newTestRepo(t)
	tr.init(targets)
	tr.lesson("L-001", rulesLesson)
	return tr, tr.repo()
}

func compileIn(r *Repo, targets ...string) (string, *HSError) {
	var out bytes.Buffer
	herr := runCompile(&Global{ui: &UI{out: &out, err: &out}}, r, compileOpts{targets: targets})
	return out.String(), herr
}

// fileBytes is p's bytes, or "(missing)".
func fileBytes(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return "(missing)"
	}
	return string(b)
}

// entriesUnder lists every entry below dir by its path: a file's bytes, a link's target, a folder as "/".
func entriesUnder(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			out[rel] = "-> " + target
		case e.IsDir():
			out[rel] = "/"
		default:
			out[rel] = fileBytes(p)
		}
		return nil
	})
	return out
}

func sameTree(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func wantHS(t *testing.T, what string, herr *HSError, code, msg string) {
	t.Helper()
	if herr == nil || herr.Code != code || !strings.Contains(herr.Message, msg) {
		t.Errorf("%s: %+v, want %s with %q", what, herr, code, msg)
	}
}

// Check 2, compile: a rules file is written where its in-repo links lead, and a link out of the
// repo, into git's folder or into .scarcheck, a FIFO and a file over 1 MB are refused, nothing
// written. Each positive control shows the write lands in the link's target without scar.
func TestCompileWritesOnlyInsideTheRepo(t *testing.T) {
	cases := []struct {
		name, target, msg string
		plant             func(t *testing.T, tr *testRepo) // the link, after scar init
		keep              []string                         // repo files that keep their bytes
		lands             string                           // where os.WriteFile through the name lands
	}{
		{name: "a link into .git", target: "claude-code", msg: "CLAUDE.md links into the repo's git folder",
			plant: func(t *testing.T, tr *testRepo) { symlink(t, ".git/config", filepath.Join(tr.root, "CLAUDE.md")) },
			keep:  []string{".git/config"}, lands: ".git/config"},
		{name: "a dangling link to x/.git", target: "claude-code", msg: "CLAUDE.md links into the repo's git folder",
			plant: func(t *testing.T, tr *testRepo) {
				os.MkdirAll(filepath.Join(tr.root, "x"), 0o755)
				symlink(t, "x/.git", filepath.Join(tr.root, "CLAUDE.md"))
			},
			keep: []string{"x/.git"}, lands: "x/.git"},
		{name: "a link through lnk/.. where lnk leads into .git", target: "claude-code", msg: "CLAUDE.md links into the repo's git folder",
			plant: func(t *testing.T, tr *testRepo) {
				tr.write("config", "the top's config\n") // what a lexical .. would write
				symlink(t, ".git/hooks", filepath.Join(tr.root, "lnk"))
				symlink(t, "lnk/../config", filepath.Join(tr.root, "CLAUDE.md"))
			},
			keep: []string{".git/config", "config"}, lands: ".git/config"},
		{name: "a link into .scarcheck", target: "claude-code", msg: "CLAUDE.md links into .scarcheck",
			plant: func(t *testing.T, tr *testRepo) {
				symlink(t, ".scarcheck/config.toml", filepath.Join(tr.root, "CLAUDE.md"))
			},
			keep: []string{".scarcheck/config.toml"}, lands: ".scarcheck/config.toml"},
		{name: "an absolute link inside the repo", target: "claude-code", msg: "CLAUDE.md cannot be read: is an absolute link; make it relative",
			plant: func(t *testing.T, tr *testRepo) {
				tr.write("AGENTS.md", "# agents\n")
				symlink(t, filepath.Join(tr.root, "AGENTS.md"), filepath.Join(tr.root, "CLAUDE.md"))
			},
			keep: []string{"AGENTS.md"}, lands: "AGENTS.md"},
		{name: "a link out of the repo", target: "claude-code", msg: "CLAUDE.md links outside this repo",
			plant: func(t *testing.T, tr *testRepo) { symlink(t, "../outside.md", filepath.Join(tr.root, "CLAUDE.md")) },
			keep:  []string{"../outside.md"}, lands: "../outside.md"},
		{name: "a .clinerules link to a folder out of the repo", target: "cline", msg: ".clinerules links outside this repo",
			plant: func(t *testing.T, tr *testRepo) {
				os.MkdirAll(filepath.Join(filepath.Dir(tr.root), "rules"), 0o755)
				symlink(t, "../rules", filepath.Join(tr.root, ".clinerules"))
			},
			keep: []string{"../rules/scarcheck.md"}, lands: "../rules/scarcheck.md"},
		{name: "a file over 1 MB", target: "claude-code", msg: "CLAUDE.md cannot be read: is over 1 MB",
			plant: func(t *testing.T, tr *testRepo) { tr.write("CLAUDE.md", strings.Repeat("x", 1<<20+1)) },
			keep:  []string{"CLAUDE.md"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, r := rulesRepo(t, c.target)
			c.plant(t, tr)
			before := map[string]string{}
			for _, k := range c.keep {
				before[k] = fileBytes(filepath.Join(tr.root, k))
			}
			_, herr := compileIn(r)
			wantHS(t, "compile", herr, "SC020", c.msg)
			for _, k := range c.keep {
				if got := fileBytes(filepath.Join(tr.root, k)); got != before[k] {
					t.Errorf("%s changed: %q, was %q", k, got, before[k])
				}
			}
			if c.lands == "" {
				return
			}
			name := map[string]string{"claude-code": "CLAUDE.md", "cline": ".clinerules/scarcheck.md"}[c.target]
			if err := os.WriteFile(filepath.Join(tr.root, name), []byte("pc\n"), 0o644); err != nil {
				t.Fatalf("positive control: %v", err)
			}
			if got := fileBytes(filepath.Join(tr.root, c.lands)); got != "pc\n" {
				t.Errorf("positive control: os.WriteFile through %s left %s as %q", name, c.lands, got)
			}
		})
	}

	// In a linked worktree .git is a gitfile: a link to it is refused, and the gitfile keeps its bytes.
	t.Run("a link to a gitfile .git", func(t *testing.T) {
		tr, _ := rulesRepo(t, "claude-code")
		tr.git("add", "-A")
		tr.git("commit", "-qm", "scar init")
		wt := filepath.Join(filepath.Dir(tr.root), "wt")
		tr.git("worktree", "add", "-q", wt)
		r, herr := openRepo(wt)
		if herr != nil {
			t.Fatal(herr.Message)
		}
		gitfile := filepath.Join(wt, ".git")
		before := fileBytes(gitfile)
		if !strings.HasPrefix(before, "gitdir: ") {
			t.Fatalf("the worktree's .git is not a gitfile: %q", before)
		}
		symlink(t, ".git", filepath.Join(wt, "CLAUDE.md"))
		_, herr = compileIn(r)
		wantHS(t, "compile", herr, "SC020", "CLAUDE.md links into the repo's git folder")
		if got := fileBytes(gitfile); got != before {
			t.Errorf("the gitfile changed: %q", got)
		}
		os.WriteFile(filepath.Join(wt, "CLAUDE.md"), []byte("pc\n"), 0o644)
		if fileBytes(gitfile) != "pc\n" {
			t.Error("positive control: os.WriteFile through CLAUDE.md did not land in the gitfile")
		}
	})

	// A FIFO at a rules file, and at .clinerules, is refused at once: nothing waits, nothing is written.
	for _, c := range []struct{ target, name string }{{"claude-code", "CLAUDE.md"}, {"cline", ".clinerules"}} {
		t.Run("a FIFO at "+c.name, func(t *testing.T) {
			_, r := rulesRepo(t, c.target)
			p := filepath.Join(r.Root, c.name)
			mkfifo(t, p)
			t.Cleanup(func() { releaseFIFO(p) })
			var herr *HSError
			quick(t, "compile over a FIFO", func() { _, herr = compileIn(r) })
			wantHS(t, "compile", herr, "SC020", c.name+" cannot be read: is not a regular file")
			if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
				t.Errorf("%s is no longer the FIFO: %v %v", c.name, fi, err)
			}
		})
	}

	// In-repo links are followed: one write for two names of one file, the links stay, and a
	// dangling link makes the file it names.
	t.Run("in-repo links", func(t *testing.T) {
		tr, r := rulesRepo(t, "claude-code,codex")
		tr.write("AGENTS.md", "# agents\n")
		symlink(t, "AGENTS.md", filepath.Join(tr.root, "CLAUDE.md"))
		out, herr := compileIn(r)
		if herr != nil || !strings.Contains(out, "AGENTS.md") || !strings.Contains(out, "same file as CLAUDE.md") {
			t.Fatalf("compile through CLAUDE.md -> AGENTS.md: %+v\n%s", herr, out)
		}
		if got := tr.read("AGENTS.md"); !strings.HasPrefix(got, "# agents\n") || strings.Count(got, "scarcheck:start") != 1 || !strings.Contains(got, "L-001") {
			t.Errorf("AGENTS.md:\n%s", got)
		}
		if l, err := os.Readlink(filepath.Join(tr.root, "CLAUDE.md")); err != nil || l != "AGENTS.md" {
			t.Errorf("CLAUDE.md is no longer the link to AGENTS.md: %q %v", l, err)
		}

		tr, r = rulesRepo(t, "claude-code")
		os.MkdirAll(filepath.Join(tr.root, "docs"), 0o755)
		symlink(t, "docs/rules.md", filepath.Join(tr.root, "CLAUDE.md"))
		if _, herr := compileIn(r); herr != nil || !strings.Contains(tr.read("docs/rules.md"), "L-001") {
			t.Errorf("compile through a dangling CLAUDE.md -> docs/rules.md: %+v, docs/rules.md %q", herr, tr.read("docs/rules.md"))
		}
		if fi, err := os.Lstat(filepath.Join(tr.root, "CLAUDE.md")); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Error("CLAUDE.md is no longer a link")
		}
	})
}

// Check 2's seam, compile: .cursor/rules is swapped for a link to .git/hooks after the write's
// walk opened it. The rules file lands in the folder that was opened, never in .git/hooks.
func TestCompileWritesInTheFolderItOpened(t *testing.T) {
	tr, r := rulesRepo(t, "cursor")
	os.RemoveAll(filepath.Join(tr.root, ".cursor"))
	rules := filepath.Join(tr.root, ".cursor", "rules")
	swapped := false
	repoDirSeam = func(p string) {
		if p != ".cursor/rules" || swapped {
			return
		}
		swapped = true
		if err := os.Rename(rules, rules+"-old"); err != nil {
			t.Error(err)
		}
		symlink(t, "../.git/hooks", rules)
	}
	defer func() { repoDirSeam = nil }()
	if _, herr := compileIn(r); herr != nil {
		t.Fatalf("compile: %+v", herr)
	}
	if !strings.Contains(fileBytes(filepath.Join(rules+"-old", "scarcheck.mdc")), "L-001") {
		t.Errorf("the rules file is not in the folder the walk opened (swapped %v): %v", swapped, entriesUnder(t, filepath.Join(tr.root, ".cursor")))
	}
	if fileExists(filepath.Join(tr.root, ".git", "hooks", "scarcheck.mdc")) {
		t.Error("compile wrote into .git/hooks")
	}
	// Positive control: a write by path now goes through the link.
	os.WriteFile(filepath.Join(rules, "pc"), []byte("pc\n"), 0o644)
	if !fileExists(filepath.Join(tr.root, ".git", "hooks", "pc")) {
		t.Error("positive control: os.WriteFile into .cursor/rules did not land in .git/hooks")
	}
}

// Check 2 over two targets: compile writes its targets in their order, so one it cannot write
// leaves the targets after it alone, and the error names the files written before it.
func TestCompileWritesTargetsInOrder(t *testing.T) {
	// CLAUDE.md -> nd/.git/x with no nd/ is refused before the first write: AGENTS.md keeps its
	// bytes and nd/ is not made.
	t.Run("a link through a missing folder into .git", func(t *testing.T) {
		tr, r := rulesRepo(t, "claude-code,codex")
		tr.write("AGENTS.md", "# agents\n")
		symlink(t, "nd/.git/x", filepath.Join(tr.root, "CLAUDE.md"))
		_, herr := compileIn(r)
		wantHS(t, "compile", herr, "SC020", "CLAUDE.md links into the repo's git folder")
		if got := tr.read("AGENTS.md"); got != "# agents\n" {
			t.Errorf("AGENTS.md changed: %q", got)
		}
		if _, err := os.Lstat(filepath.Join(tr.root, "nd")); err == nil {
			t.Error("compile made nd/")
		}
	})

	// A write the read pass cannot foresee fails: CLAUDE.md -> ro/rules.md in a read-only ro/.
	t.Run("a read-only folder", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes in a read-only folder")
		}
		tr, r := rulesRepo(t, "claude-code,codex")
		tr.write("AGENTS.md", "# agents\n")
		ro := filepath.Join(tr.root, "ro")
		os.MkdirAll(ro, 0o755)
		symlink(t, "ro/rules.md", filepath.Join(tr.root, "CLAUDE.md"))
		os.Chmod(ro, 0o555)
		t.Cleanup(func() { os.Chmod(ro, 0o755) })
		// CLAUDE.md comes first, so AGENTS.md is never written; in map order it would be, in about
		// one run in eight.
		for i := 0; i < 100; i++ {
			_, herr := compileIn(r)
			wantHS(t, "compile", herr, "SC020", "CLAUDE.md cannot be")
			if herr != nil && strings.Contains(herr.Why, "Written before it") {
				t.Fatalf("run %d names files written before CLAUDE.md: %q", i, herr.Why)
			}
			if got := tr.read("AGENTS.md"); got != "# agents\n" {
				t.Fatalf("run %d wrote AGENTS.md before CLAUDE.md: %q", i, got)
			}
		}
		// AGENTS.md first: it is written, and the error for CLAUDE.md says so.
		_, herr := compileIn(r, "codex", "claude-code")
		wantHS(t, "compile codex,claude-code", herr, "SC020", "CLAUDE.md cannot be")
		if herr == nil || !strings.HasSuffix(herr.Why, "Written before it: AGENTS.md.") {
			t.Errorf("the error does not name AGENTS.md as written: %+v", herr)
		}
		if got := tr.read("AGENTS.md"); !strings.HasPrefix(got, "# agents\n") || !strings.Contains(got, "L-001") {
			t.Errorf("AGENTS.md:\n%s", got)
		}
		if _, err := os.Lstat(filepath.Join(ro, "rules.md")); err == nil {
			t.Error("ro/rules.md was written")
		}
	})
}
