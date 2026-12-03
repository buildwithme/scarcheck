package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Check 11 of docs/specs/hands-off-p1e-budgets.md: a grep check counts as skipped a file its
// paths name and it does not read (a binary file, a file in .scarcheck, a link into .scarcheck);
// a check with no paths counts none of them, and no check counts Scarcheck's own files.

const (
	pathsFix  = "Narrow the paths of the lessons that name them, or allow skips: --allow-skip"
	refuseFix = "Make them regular files inside the repo, or allow skips: --allow-skip"
)

// skipLesson writes the verified lesson L-001 that greps for grep, with paths when it has any.
func skipLesson(tr *testRepo, grep, paths string) {
	body := "rule: Say nothing bad.\nscope: repo\nstatus: verified\nchecks:\n  - grep: '" + grep + "'\n"
	if paths != "" {
		body += "    paths: " + paths + "\n"
	}
	tr.lesson("L-001", body)
}

// skipRepo is a set-up repo with skipLesson's L-001, all committed.
func skipRepo(t *testing.T, grep, paths string) *testRepo {
	tr := newTestRepo(t)
	tr.init("claude-code")
	skipLesson(tr, grep, paths)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "set up")
	return tr
}

// wantSkipCI runs scar check <form> --ci: exit 1 with SC016, line, and only the paths' Fix line;
// with --allow-skip, exit allowed with line as a warning; with --json, the skipped files want.
func wantSkipCI(t *testing.T, tr *testRepo, form, line string, allowed int, want []skippedFile) readsJSON {
	t.Helper()
	code, so, se := hsRun(tr.root, "check", form, "--ci")
	if code != 1 || !strings.Contains(se, line) || !strings.Contains(se, "SC016") || !strings.Contains(se, pathsFix) || strings.Contains(se, refuseFix) {
		t.Errorf("scar check %s --ci: exit %d, want 1 with SC016, %q and only the paths' Fix line:\n%s%s", form, code, line, so, se)
	}
	code, so, se = hsRun(tr.root, "check", form, "--ci", "--allow-skip")
	if code != allowed || !strings.Contains(se, "! "+line) || strings.Contains(se, "SC016") {
		t.Errorf("scar check %s --ci --allow-skip: exit %d, want %d with the warning %q:\n%s%s", form, code, allowed, line, so, se)
	}
	c := readsCheck(t, tr, 1, form, "--ci")
	if !slices.Equal(c.Data.SkippedFiles, want) || c.Error == nil || c.Error.Code != "SC016" {
		t.Errorf("scar check %s --ci --json: skipped_files %+v, error %+v; want %+v and SC016", form, c.Data.SkippedFiles, c.Error, want)
	}
	for _, s := range want {
		if e := (Skipped{"L-001", "grep", s.Path + " " + s.Reason + ", so it was not read"}); !slices.Contains(c.Data.Skipped, e) {
			t.Errorf("scar check %s --ci --json: skipped %+v, want %+v", form, c.Data.Skipped, e)
		}
	}
	return c
}

// wantNoSkip runs scar check <form> --ci --json: exit code, no skipped file, and repeats in the files found.
func wantNoSkip(t *testing.T, tr *testRepo, form string, code int, found ...string) {
	t.Helper()
	c := readsCheck(t, tr, code, form, "--ci")
	var got []string
	for _, r := range c.Data.Repeats {
		got = append(got, r.File)
	}
	if len(c.Data.SkippedFiles) > 0 || len(c.Data.Skipped) > 0 || !slices.Equal(got, found) {
		t.Errorf("scar check %s --ci --json: skipped_files %+v, skipped %+v, repeats in %q; want none skipped, repeats in %q",
			form, c.Data.SkippedFiles, c.Data.Skipped, got, found)
	}
}

// A run.sh with a NUL byte and a match: a lesson with paths ['*.sh'] counts it in the index and the
// work tree, and greps it in neither; the same lesson with no paths passes with no skip line.
func TestHiddenSkipsBinary(t *testing.T) {
	tr := skipRepo(t, "BAD", "['*.sh']")
	tr.write("run.sh", "BAD\x00\n")
	tr.git("add", "run.sh")
	line := "1 file skipped (a binary file): run.sh"
	want := []skippedFile{{"run.sh", reasonBinary}}
	wantSkipCI(t, tr, "--staged", line, 0, want)
	tr.git("commit", "-qm", "binary")
	wantSkipCI(t, tr, "--all", line, 0, want)

	skipLesson(tr, "BAD", "")
	wantNoSkip(t, tr, "--all", 0)
	tr.write("run.sh", "BAD\x00\nBAD\n")
	tr.git("add", "run.sh")
	wantNoSkip(t, tr, "--staged", 0)
}

// Paths with one binary content: each is counted, also where the check takes an earlier read's
// result (one blob in the index, one inode through the link in the work tree).
func TestHiddenSkipsBinaryShared(t *testing.T) {
	tr := skipRepo(t, "BAD", "['*.sh']")
	tr.write("run.sh", "BAD\x00\n")
	tr.write("copy.sh", "BAD\x00\n")
	symlink(t, "run.sh", filepath.Join(tr.root, "link.sh"))
	tr.git("add", "run.sh", "copy.sh", "link.sh")
	line := "3 files skipped (a binary file): copy.sh, link.sh, run.sh"
	want := []skippedFile{{"copy.sh", reasonBinary}, {"link.sh", reasonBinary}, {"run.sh", reasonBinary}}
	for _, form := range []string{"--staged", "--all"} {
		wantSkipCI(t, tr, form, line, 0, want)
	}
}

// A file in .scarcheck that is not Scarcheck's own and a link to it, both staged: a lesson whose
// paths name them counts each, from the index and the work tree, and neither reads the file nor
// counts it in the read cap; with no paths both are silent. ok.sh is the positive control.
func TestHiddenSkipsScarcheck(t *testing.T) {
	tr := skipRepo(t, "BAD", "['*.sh']")
	tr.write(".scarcheck/run.sh", strings.Repeat("BAD\n", 512))
	tr.write("ok.sh", "BAD here\n")
	os.MkdirAll(filepath.Join(tr.root, "src"), 0o755)
	symlink(t, "../.scarcheck/run.sh", filepath.Join(tr.root, "src", "x.sh"))
	tr.git("add", ".scarcheck/run.sh", "ok.sh", "src/x.sh")
	if out := tr.git("ls-files", "-s", "src/x.sh"); !strings.HasPrefix(out, "120000 ") {
		t.Fatalf("positive control: src/x.sh is not staged as a link: %q", out)
	}
	hsObj, okObj := tr.git("rev-parse", ":.scarcheck/run.sh"), tr.git("rev-parse", ":ok.sh")
	limitSeam(t, &checkReadCap, 1<<10) // .scarcheck/run.sh is 2 KB: counted, it would stop the check
	reads := countBatchReads(t)
	opens := map[string]int{}
	limitSeam(t, &repoFileSeam, func(rel string) { opens[rel]++ })

	line := "2 files skipped (in .scarcheck, a link into .scarcheck): .scarcheck/run.sh, src/x.sh"
	want := []skippedFile{{".scarcheck/run.sh", reasonInHS}, {"src/x.sh", reasonHS}}
	for _, form := range []string{"--staged", "--all"} {
		c := wantSkipCI(t, tr, form, line, 1, want)
		if len(c.Data.Repeats) != 1 || c.Data.Repeats[0].File != "ok.sh" {
			t.Errorf("scar check %s: repeats %+v, want ok.sh only", form, c.Data.Repeats)
		}
	}
	if reads[hsObj] > 0 || opens[".scarcheck/run.sh"] > 0 || opens["src/x.sh"] > 0 {
		t.Errorf("read .scarcheck/run.sh: %d batch reads, %d opens, %d opens through src/x.sh", reads[hsObj], opens[".scarcheck/run.sh"], opens["src/x.sh"])
	}
	if reads[okObj] == 0 || opens["ok.sh"] == 0 {
		t.Errorf("positive control: ok.sh read %d times by the batch reader, opened %d times", reads[okObj], opens["ok.sh"])
	}

	tr.git("commit", "-qm", "links")
	wantSkipCI(t, tr, "--all", line, 1, want)

	skipLesson(tr, "BAD", "['*.js']")
	wantNoSkip(t, tr, "--all", 0)
	skipLesson(tr, "BAD", "")
	wantNoSkip(t, tr, "--all", 1, "ok.sh")
	tr.write(".scarcheck/run.sh", "BAD\nBAD\n")
	symlink(t, "../.scarcheck/run.sh", filepath.Join(tr.root, "src", "y.sh"))
	tr.git("add", ".scarcheck/run.sh", "src/y.sh")
	wantNoSkip(t, tr, "--staged", 0)
}

// Scarcheck's own files are never counted: paths ['**/*.md'] name the managed files and the
// lesson files, which hold a match, and --ci passes. Another .md in .scarcheck is counted.
func TestHiddenSkipsOwnFiles(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	skipLesson(tr, "NEVER_SAY", "['**/*.md']")
	tr.write("CLAUDE.md", tr.read("CLAUDE.md")+"NEVER_SAY\n")
	tr.write("AGENTS.md", "NEVER_SAY\n")
	tr.write(".scarcheck/cache/notes.md", "NEVER_SAY\n")
	tr.write(".scarcheck/state/notes.md", "NEVER_SAY\n")
	tr.git("add", "-A")
	tr.git("add", "-f", ".scarcheck/cache/notes.md", ".scarcheck/state/notes.md")
	tr.git("commit", "-qm", "own files")
	for _, f := range []string{"CLAUDE.md", "AGENTS.md", ".scarcheck/lessons/L-001.md", ".scarcheck/cache/notes.md", ".scarcheck/state/notes.md"} {
		if tr.git("ls-files", f) != f {
			t.Fatalf("positive control: %s is not tracked", f)
		}
	}
	code, so, se := hsRun(tr.root, "check", "--all", "--ci")
	if code != 0 || strings.Contains(se, "skipped") {
		t.Errorf("scar check --all --ci: exit %d, want 0 with no skip line:\n%s%s", code, so, se)
	}
	tr.write(".scarcheck/notes.md", "NEVER_SAY\n")
	tr.git("add", ".scarcheck/notes.md")
	wantSkipCI(t, tr, "--all", "1 file skipped (in .scarcheck): .scarcheck/notes.md", 0, []skippedFile{{".scarcheck/notes.md", reasonInHS}})
}

// The own files by name, and paths close to them that are not.
func TestHiddenSkipsOwnFileNames(t *testing.T) {
	for _, p := range []string{"CLAUDE.md", "AGENTS.md", ".cursor/rules/scarcheck.mdc", ".clinerules", ".clinerules/scarcheck.md",
		".github/copilot-instructions.md", ".scarcheck/.gitignore", ".scarcheck/config.toml", ".scarcheck/config.local.toml",
		".scarcheck/lessons/L-001.md", ".scarcheck/lessons/L-1.md", ".scarcheck/lessons/.gitkeep", ".scarcheck/state/events.jsonl",
		".scarcheck/state/sessions/a.md", ".scarcheck/cache/a/b.md"} {
		if !ownFile(p) {
			t.Errorf("ownFile(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"README.md", "docs/CLAUDE.md", "src/.scarcheck/config.toml", ".scarcheck/run.sh", ".scarcheck/notes.md",
		".scarcheck/lessons/notes.md", ".scarcheck/lessons/L-001.md.bak", ".scarcheck/lessons/sub/L-001.md", ".scarcheck/config.toml.bak",
		".scarcheck/state", ".scarcheck/cache", ".scarcheck/statefile"} {
		if ownFile(p) {
			t.Errorf("ownFile(%q) = true, want false", p)
		}
	}
}

// SC016's Fix: today's line for today's reasons, the paths' line for the three new ones, both for both.
func TestHiddenSkipsFix(t *testing.T) {
	for _, c := range []struct {
		skips []skippedFile
		want  []string
	}{
		{[]skippedFile{{"a", reasonNotRegular}, {"b", reasonOver(64 << 20)}}, []string{refuseFix}},
		{[]skippedFile{{"a", reasonBinary}, {"b", reasonInHS}, {"c", reasonHS}}, []string{pathsFix}},
		{[]skippedFile{{"a", reasonBinary}, {"b", reasonLeaves}}, []string{refuseFix, pathsFix}},
	} {
		if got := skipFix(c.skips); !slices.Equal(got, c.want) {
			t.Errorf("skipFix(%+v) = %q, want %q", c.skips, got, c.want)
		}
	}
}

// scar lessons verify of a lesson with paths ['*.sh'] whose fix commit holds a binary run.sh and a
// .scarcheck/x.sh: each is shown once. The binary was binary before, so it does not block.
// .scarcheck/x.sh still holds the bytes the check matched, so the replay is not proof.
func TestHiddenSkipsReplay(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	skipLesson(tr, "BAD", "['*.sh']")
	tr.write("a.sh", "BAD\n")
	tr.write("run.sh", "BAD\x00\n")
	tr.write(".scarcheck/x.sh", "BAD\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "bad")
	tr.write("a.sh", "GOOD\n")
	tr.git("commit", "-qam", "fix")
	so, se := tr.hs(1, "lessons", "verify", "L-001", "--commit", tr.git("rev-parse", "HEAD"))
	got := so + se
	for _, w := range []string{
		"run.sh was not checked: it is a binary file\n  Scarcheck checks text files only; this one holds a NUL byte, and the lesson's paths name it.\n",
		".scarcheck/x.sh was not checked: it is in .scarcheck\n  Scarcheck does not check files in .scarcheck; the lesson's paths name this one.\n",
	} {
		if strings.Count(se, w) != 1 {
			t.Errorf("scar lessons verify: want %q once:\n%s", w, se)
		}
	}
	if strings.Contains(got, "verified ·") || !strings.Contains(got, "Not verified") || !strings.Contains(got, ".scarcheck/x.sh was not read") {
		t.Fatalf("the matched bytes stayed in .scarcheck/x.sh:\n%s", got)
	}
}
