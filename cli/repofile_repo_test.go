package main

// Checks 7, 8, 11 and the init and lessons parts of 5 of docs/specs/hands-off-p1d-repo-files.md:
// the check trees, the lessons folder, the home paths and the readers and writers outside the repo.

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// doneWithin runs f and fails if it is still running after d.
func doneWithin(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		f()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Errorf("%s is still waiting after %s", what, d)
	}
}

// crashReports lists the crash folder of the current test home.
func crashReports(t *testing.T) []string {
	t.Helper()
	dir, ok := homePath(homeCache, "")
	if !ok {
		t.Fatal("no crash folder")
	}
	ents, _ := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// hsRun runs hs in-process in dir and returns its exit code, stdout and stderr.
func hsRun(dir string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(append([]string{"-C", dir, "--no-input"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

// craftIndex renames the index entries placed under each placeholder to the name git itself
// refuses to stage, of the same length, and seals the index again.
func craftIndex(t *testing.T, root string, names map[string]string) {
	t.Helper()
	p := filepath.Join(root, ".git", "index")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	body := b[:len(b)-sha1.Size]
	for from, to := range names {
		if len(from) != len(to) || !bytes.Contains(body, []byte(from)) {
			t.Fatalf("craftIndex: %q is not in the index, or not as long as %q", from, to)
		}
		body = bytes.ReplaceAll(body, []byte(from), []byte(to))
	}
	sum := sha1.Sum(body)
	if err := os.WriteFile(p, append(body, sum[:]...), 0o644); err != nil {
		t.Fatal(err)
	}
}

type checkJSON struct {
	Data struct {
		Repeats []struct {
			File string `json:"file"`
		} `json:"repeats"`
		SkippedFiles []skippedFile `json:"skipped_files"`
	} `json:"data"`
	Error *struct {
		Code string `json:"code"`
	} `json:"error"`
}

func parseCheck(t *testing.T, what, out string) checkJSON {
	t.Helper()
	var c checkJSON
	if err := json.Unmarshal([]byte(out), &c); err != nil {
		t.Fatalf("%s: --json: %v\n%s", what, err, out)
	}
	return c
}

func (c checkJSON) found(f string) bool {
	for _, r := range c.Data.Repeats {
		if r.File == f {
			return true
		}
	}
	return false
}

// Check 7: the work tree and the index follow links the same way, and count the same skips.
func TestCheckTreesAgree(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n    paths: ['*.js']\n")
	tr.lesson("L-002", "rule: No left-pad.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'left-pad'\n    paths: ['*.js']\n")
	tr.write("lib/c.js", "import m from \"moment\"\n")
	tr.write(".hindsight/notes.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	base := tr.git("rev-parse", "HEAD")

	// Staged, not committed: a link out, an in-repo link to a new file with a match, a file one
	// byte over 64 MB, a link to a committed file with a match, a dangling link, a link to a submodule,
	// a link into .hindsight, which is skipped without a count.
	link := func(target, name string) { symlink(t, target, filepath.Join(tr.root, name)) }
	link("/dev/zero", "a.js")
	tr.write("lib/b.js", "import m from \"moment\"\n")
	link("lib/b.js", "b.js")
	tr.write("big.js", strings.Repeat("x", 64<<20+1))
	link("lib/c.js", "c.js")
	link("nothere.js", "d.js")
	os.MkdirAll(filepath.Join(tr.root, "sub"), 0o755)
	link("sub", "s.js")
	link(".hindsight/notes.js", "h.js")
	tr.git("add", "a.js", "b.js", "lib/b.js", "big.js", "c.js", "d.js", "s.js", "h.js")
	tr.git("update-index", "--add", "--cacheinfo", "160000,"+base+",sub")
	if out := tr.git("ls-files", "-s", "a.js"); !strings.HasPrefix(out, "120000 ") {
		t.Fatalf("positive control: a.js is not staged as a link: %q", out)
	}

	for _, form := range [][]string{{"--all"}, {"--staged"}} {
		what := "hs check " + form[0]
		code, so, se := hsRun(tr.root, append([]string{"check", "--lesson", "L-001"}, form...)...)
		if code != 1 || !strings.Contains(se, "! 2 files skipped (an absolute link, over 64 MB): a.js, big.js\n") {
			t.Errorf("%s: exit %d, want 1 with the skip line naming a.js and big.js:\n%s%s", what, code, so, se)
		}
		for _, f := range []string{"b.js:1", "c.js:1"} {
			if !strings.Contains(so, "\n  "+f) {
				t.Errorf("%s: no match through %s:\n%s", what, f, so)
			}
		}
		_, so, _ = hsRun(tr.root, append([]string{"check", "--lesson", "L-001", "--json"}, form...)...)
		c := parseCheck(t, what, so)
		want := []skippedFile{{"a.js", reasonAbsLink}, {"big.js", reasonOver(64 << 20)}}
		if len(c.Data.SkippedFiles) != 2 || c.Data.SkippedFiles[0] != want[0] || c.Data.SkippedFiles[1] != want[1] {
			t.Errorf("%s --json: skipped_files %+v, want %+v (the dangling link and the submodule not counted)", what, c.Data.SkippedFiles, want)
		}
		if !c.found("b.js") || !c.found("c.js") || c.found("h.js") {
			t.Errorf("%s --json: repeats %+v, want b.js and c.js, and nothing read through h.js", what, c.Data.Repeats)
		}
	}

	// In CI a counted skip fails the check with its own code; --allow-skip lets it pass.
	ci := []string{"check", "--ci", "--base", base, "--lesson", "L-002"}
	code, so, se := hsRun(tr.root, ci...)
	if code != 1 || !strings.Contains(se, "2 files could not be checked") || !strings.Contains(se, "HS016") ||
		!strings.Contains(se, "2 files skipped (an absolute link, over 64 MB): a.js, big.js") || !strings.Contains(se, "--allow-skip") {
		t.Errorf("hs check --ci --base: exit %d, want 1 with HS016:\n%s%s", code, so, se)
	}
	code, so, se = hsRun(tr.root, append(ci, "--allow-skip")...)
	if code != 0 || !strings.Contains(se, "2 files skipped") || strings.Contains(se, "HS016") {
		t.Errorf("hs check --ci --base --allow-skip: exit %d, want 0 with the skip line:\n%s%s", code, so, se)
	}
}

// The skip line names its causes once each and at most 5 files, then how many more.
func TestSkipLine(t *testing.T) {
	var skips []skippedFile
	for _, f := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		skips = append(skips, skippedFile{f + ".js", reasonLeaves})
	}
	skips[6].Reason = reasonOver(64 << 20)
	if got, want := skipLine(skips), "7 files skipped (a link out of the repo, over 64 MB): a.js, b.js, c.js, d.js, e.js and 2 more"; got != want {
		t.Errorf("skipLine:\n got %q\nwant %q", got, want)
	}
	if got, want := skipLine(skips[:1]), "1 file skipped (a link out of the repo): a.js"; got != want {
		t.Errorf("skipLine of one:\n got %q\nwant %q", got, want)
	}
}

// A typed command warns once per refused file, however often a reader meets it.
func TestWarnOnce(t *testing.T) {
	var errb bytes.Buffer
	warn := warnOnce(&UI{out: io.Discard, err: &errb})
	warn(".hindsight/state/events.jsonl", reasonHSLink)
	warn(".hindsight/state/events.jsonl", reasonHSLink)
	warn("CLAUDE.md", reasonLeaves)
	if n := strings.Count(errb.String(), "events.jsonl was not read"); n != 1 || !strings.Contains(errb.String(), "CLAUDE.md was not read") {
		t.Errorf("warnOnce: %d warnings for events.jsonl, want 1, and one for CLAUDE.md:\n%s", n, errb.String())
	}
}

// Check 7, the crafted index: a path into the git folder is skipped and counted in both forms, and
// a path into .hindsight by another spelling of it is not read from the disk.
func TestCheckCraftedIndex(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	folds := false
	if _, err := os.Stat(filepath.Join(tr.root, ".hindſight", "config.toml")); err == nil {
		folds = true
	}
	empty := tr.git("hash-object", "-w", "--stdin")
	tr.git("update-index", "--add", "--cacheinfo", "100644,"+empty+",-git/config")
	names := map[string]string{"-git/config": ".git/config"}
	if folds {
		tr.write(".hindsight/state/x", "import m from \"moment\"\n")
		tr.git("update-index", "--add", "--cacheinfo", "100644,"+empty+",.hindzzight/state/x")
		names[".hindzzight/state/x"] = ".hindſight/state/x"
	} else {
		t.Log("this disk does not fold ſ into s: the .hindſight part is not run")
	}
	craftIndex(t, tr.root, names)
	if out := tr.git("ls-files"); !strings.Contains(out, ".git/config") {
		t.Fatalf("positive control: the crafted index does not list .git/config:\n%s", out)
	}
	for _, form := range []string{"--all", "--staged"} {
		_, so, _ := hsRun(tr.root, "check", form, "--json")
		c := parseCheck(t, form, so)
		if len(c.Data.SkippedFiles) != 1 || c.Data.SkippedFiles[0] != (skippedFile{".git/config", reasonGit}) {
			t.Errorf("hs check %s: skipped_files %+v, want .git/config counted", form, c.Data.SkippedFiles)
		}
		if len(c.Data.Repeats) > 0 {
			t.Errorf("hs check %s read a file it must not: %+v", form, c.Data.Repeats)
		}
	}
}

// Check 8: a file at .hindsight/lessons stops hs check with HS020; it does not turn every check off.
func TestLessonFolderIsAFile(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	os.Remove(filepath.Join(tr.root, ".hindsight", "lessons", ".gitkeep"))
	os.Remove(filepath.Join(tr.root, ".hindsight", "lessons"))
	tr.write(".hindsight/lessons", "not a folder\n")
	code, so, se := hsRun(tr.root, "check")
	if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, ".hindsight/lessons cannot be read") || strings.Contains(so+se, "0 lessons") {
		t.Errorf("hs check with a file at .hindsight/lessons: exit %d, want 1 with HS020:\n%s%s", code, so, se)
	}
}

// Check 3, hs check's part: a FIFO at the config and a lesson linked to /dev/zero stop it at once.
func TestCheckStopsOnBadRepoFiles(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	cfg := filepath.Join(tr.root, ".hindsight", "config.toml")
	os.Remove(cfg)
	mkfifo(t, cfg)
	doneWithin(t, 3*time.Second, "hs check with a FIFO at the config", func() {
		if code, so, se := hsRun(tr.root, "check"); code != 2 || !strings.Contains(se, "HS030") || !strings.Contains(se, "config.toml cannot be read: is not a regular file") {
			t.Errorf("hs check with a FIFO at the config: exit %d, want 2 with HS030:\n%s%s", code, so, se)
		}
	})
	releaseFIFO(cfg)

	tr = newTestRepo(t)
	tr.init("claude-code")
	symlink(t, "/dev/zero", filepath.Join(tr.root, ".hindsight", "lessons", "L-001.md"))
	doneWithin(t, 3*time.Second, "hs check with a lesson linked to /dev/zero", func() {
		if code, so, se := hsRun(tr.root, "check"); code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, "L-001.md cannot be read") {
			t.Errorf("hs check with a lesson linked to /dev/zero: exit %d, want 1 with HS020:\n%s%s", code, so, se)
		}
	})
}

// Check 5, the lessons part: hs learn with .hindsight/lessons a link stops before it writes anything.
func TestLearnStaysInTheRepo(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "add moment")
	tr.write("a.js", "import d from \"dayjs\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "use dayjs")
	tr.write("docs/readme.md", "docs\n")
	lessons := filepath.Join(tr.root, ".hindsight", "lessons")
	os.RemoveAll(lessons)
	symlink(t, "../docs", lessons)
	code, so, se := hsRun(tr.root, "learn", "--from-commit", "HEAD", "--rule", "Use dayjs", "--check", "grep:moment", "--yes")
	if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, ".hindsight/lessons cannot be read") {
		t.Errorf("hs learn with .hindsight/lessons a link: exit %d, want 1 with HS020:\n%s%s", code, so, se)
	}
	if ents, _ := os.ReadDir(filepath.Join(tr.root, "docs")); len(ents) != 1 || tr.read("docs/readme.md") != "docs\n" {
		t.Errorf("hs learn wrote into docs/: %v", ents)
	}
	if r := crashReports(t); len(r) > 0 {
		t.Errorf("hs learn wrote a crash report: %v", r)
	}
	// Positive control: a plain write through the link lands in docs/.
	os.WriteFile(filepath.Join(lessons, "L-001.md"), []byte("x"), 0o644)
	if tr.read("docs/L-001.md") != "x" {
		t.Error("positive control: a write through the link does not land in docs/")
	}
}

// A sync.json the layer refuses stops hs learn before it saves: the next lesson number could be one
// the server already gave out.
func TestLearnStopsOnARefusedSyncState(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "add moment")
	tr.write("docs/sync.json", "{\"max_id\": 900}\n")
	os.MkdirAll(filepath.Join(tr.root, ".hindsight", "state"), 0o700)
	symlink(t, "../../docs/sync.json", filepath.Join(tr.root, ".hindsight", "state", "sync.json"))
	code, so, se := hsRun(tr.root, "learn", "--from-commit", "HEAD", "--rule", "Use dayjs", "--draft", "--yes")
	if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, ".hindsight/state/sync.json cannot be read") {
		t.Errorf("hs learn with sync.json a link: exit %d, want 1 with HS020:\n%s%s", code, so, se)
	}
	if files, _ := tr.repo().lessonFiles(); len(files) > 0 {
		t.Errorf("hs learn saved a lesson: %v", files)
	}
	// Positive control: a plain read through the link finds the server's ids.
	if b, _ := os.ReadFile(filepath.Join(tr.root, ".hindsight", "state", "sync.json")); !strings.Contains(string(b), "900") {
		t.Error("positive control: a read through the link does not reach docs/sync.json")
	}
}

// Check 5, the init part: a link at .hindsight/.gitignore stops hs init before its first write.
func TestInitStaysInTheRepo(t *testing.T) {
	tr := newTestRepo(t)
	tr.write(".gitignore", "node_modules/\n")
	os.MkdirAll(filepath.Join(tr.root, ".hindsight"), 0o755)
	link := filepath.Join(tr.root, ".hindsight", ".gitignore")
	symlink(t, "../.gitignore", link)
	code, so, se := hsRun(tr.root, "init", "--yes", "--no-hooks", "--no-import", "--targets", "claude-code")
	if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, ".hindsight/.gitignore cannot be read") {
		t.Errorf("hs init with a link at .hindsight/.gitignore: exit %d, want 1 with HS020:\n%s%s", code, so, se)
	}
	if tr.read(".gitignore") != "node_modules/\n" {
		t.Errorf("hs init changed the repo's .gitignore: %q", tr.read(".gitignore"))
	}
	for _, p := range []string{"config.toml", "lessons", "state"} {
		if _, err := os.Lstat(filepath.Join(tr.root, ".hindsight", p)); err == nil {
			t.Errorf("hs init made .hindsight/%s before it refused", p)
		}
	}
	if r := crashReports(t); len(r) > 0 {
		t.Errorf("hs init wrote a crash report: %v", r)
	}
	// Positive control: a plain write through the link lands in the repo's .gitignore.
	os.WriteFile(link, []byte("state/\n"), 0o644)
	if tr.read(".gitignore") != "state/\n" {
		t.Error("positive control: a write through the link does not land in .gitignore")
	}
}

// hs init imports nothing from a rules file the layer refuses, and says so once.
func TestInitSkipsRefusedRulesFiles(t *testing.T) {
	tr := newTestRepo(t)
	outside := filepath.Join(filepath.Dir(tr.root), "rules.md")
	putFile(t, outside, "- Never push to main without a review first\n")
	symlink(t, "../rules.md", filepath.Join(tr.root, "CLAUDE.md"))
	tr.write("AGENTS.md", "- Always run the tests before you commit\n")
	os.MkdirAll(filepath.Join(tr.root, ".clinerules"), 0o755)
	code, so, se := hsRun(tr.root, "init", "--yes", "--no-hooks", "--targets", "claude-code")
	if code != 0 || strings.Count(se, "CLAUDE.md was not read: it is a link that leaves the repo") != 1 || strings.Contains(se, ".clinerules") ||
		!strings.Contains(so, "Imported") || !strings.Contains(so, "1 draft") {
		t.Errorf("hs init with CLAUDE.md a link out: exit %d, want 0, one warning and one draft:\n%s%s", code, so, se)
	}
	if b, _ := os.ReadFile(filepath.Join(tr.root, ".hindsight", "lessons", "L-001.md")); !strings.Contains(string(b), "Always run the tests") {
		t.Errorf("the draft does not come from AGENTS.md:\n%s", b)
	}
}

// Check 11: every home path comes from the test home, never from HOME or XDG_*, in the folders
// section 1 names for this system.
func TestHomePaths(t *testing.T) {
	repo := fakeRepo(t)
	t.Setenv("HOME", repo)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(repo, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(repo, ".cache"))
	home := t.TempDir()
	t.Setenv("HS_TEST_HOME", home)
	config, cache := ".config/hindsight", ".cache/hindsight"
	if runtime.GOOS == "darwin" {
		config, cache = "Library/Application Support/hindsight", "Library/Caches/hindsight"
	}
	for _, c := range []struct {
		k         homeKind
		rel, want string
	}{
		{homeConfig, "credentials", config + "/credentials"},
		{homeConfig, "allow.key", config + "/allow.key"},
		{homePersonal, "acme", ".config/hindsight/personal/acme"},
		{homeCache, "crash-x.txt", cache + "/crash-x.txt"},
		{homeAgent, ".claude/settings.json", ".claude/settings.json"},
		{homeAgent, ".codex/hooks.json", ".codex/hooks.json"},
	} {
		if p, ok := homePath(c.k, c.rel); !ok || p != filepath.Join(home, c.want) {
			t.Errorf("homePath(%d, %q) = %q, %v; want %q", c.k, c.rel, p, ok, filepath.Join(home, c.want))
		}
	}
	for _, rel := range []string{"../x", "/etc/passwd", "a/../../x"} {
		if p, ok := homePath(homeConfig, rel); ok {
			t.Errorf("homePath of %q leaves its folder: %q", rel, p)
		}
	}

	// A crash report lands in the test home's cache folder, 0600 in a 0700 folder, and none in the repo HOME names.
	herr := crash("check", "boom", nil)
	r := crashReports(t)
	dir, _ := homePath(homeCache, "")
	if len(r) != 1 || !strings.Contains(herr.Why, "A report is at") {
		t.Fatalf("crash: reports %v, why %q", r, herr.Why)
	}
	if fi, err := os.Stat(filepath.Join(dir, r[0])); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the crash report: %v, mode %v, want 0600", err, fi.Mode().Perm())
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the crash folder: %v, mode %v, want 0700", err, fi.Mode().Perm())
	}
	filepath.WalkDir(repo, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.Contains(d.Name(), "crash") {
			t.Errorf("a crash report went under HOME: %s", p)
		}
		return nil
	})

	// With no home known nothing is read or written, and the crash report is skipped.
	t.Setenv("HS_TEST_HOME", "not-absolute") // homePath takes only an absolute home, as one "" from the user record
	if _, ok := homePath(homeConfig, "credentials"); ok {
		t.Fatal("homePath with no home known gave a path")
	}
	if herr := crash("check", "boom", nil); strings.Contains(herr.Why, "A report is at") {
		t.Errorf("a crash report with no home known: %q", herr.Why)
	}
	if err := writeHome(homeConfig, "credentials", []byte("x"), 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("writeHome with no home known: %v", err)
	}
	if _, err := readHome(homeConfig, "credentials", 1<<10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("readHome with no home known: %v", err)
	}
	if _, err := os.Stat("not-absolute"); err == nil {
		t.Error("a home file was written in the working folder")
	}
}

// The readers and writers of files outside the repo never wait on a FIFO and keep to their rules.
func TestOutsideFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HS_TEST_HOME", home)
	cfg, _ := homePath(homeConfig, "")
	os.MkdirAll(cfg, 0o700)
	fifo := filepath.Join(cfg, "credentials")
	mkfifo(t, fifo)
	doneWithin(t, time.Second, "readHome of a FIFO", func() {
		_, err := readHome(homeConfig, "credentials", 1<<10)
		wantRefused(t, "readHome of a FIFO", err, reasonNotRegular)
	})
	doneWithin(t, time.Second, "openHome of a FIFO", func() {
		_, err := openHome(homeConfig, "credentials")
		wantRefused(t, "openHome of a FIFO", err, reasonNotRegular)
	})
	doneWithin(t, time.Second, "openOutside of a FIFO", func() {
		_, err := openOutside(fifo)
		wantRefused(t, "openOutside of a FIFO", err, reasonNotRegular)
	})
	doneWithin(t, time.Second, "appendOutside to a FIFO with no reader", func() {
		if err := appendOutside(fifo, []byte("x")); err == nil {
			t.Error("appendOutside to a FIFO with no reader wrote")
		}
	})
	doneWithin(t, time.Second, "writeHome over a FIFO", func() {
		wantRefused(t, "writeHome over a FIFO", writeHome(homeConfig, "credentials", []byte("x"), 0o600), reasonNotRegular)
	})
	// A FIFO with a reader: appendOutside opens it, sees it is no regular file, and hands the reader nothing.
	rd, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	doneWithin(t, time.Second, "appendOutside to a FIFO with a reader", func() {
		wantRefused(t, "appendOutside to a FIFO with a reader", appendOutside(fifo, []byte("x")), reasonNotRegular)
	})
	if n, _ := rd.Read(make([]byte, 8)); n > 0 {
		t.Error("the FIFO's reader got bytes")
	}
	rd.Close()
	// Positive control: a plain open of the FIFO waits.
	waited := make(chan struct{})
	go func() {
		if f, err := os.Open(fifo); err == nil {
			f.Close()
		}
		close(waited)
	}()
	select {
	case <-waited:
		t.Error("positive control: os.Open of the FIFO did not wait")
	case <-time.After(time.Second):
		releaseFIFO(fifo)
	}

	// The step summary: a link at its name is refused, its target keeps its bytes; a new file is 0644 less the umask.
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	putFile(t, target, "mine\n")
	summary := filepath.Join(dir, "summary")
	symlink(t, "target", summary)
	wantRefused(t, "appendOutside through a link", appendOutside(summary, []byte("x")), reasonLink)
	t.Setenv("GITHUB_STEP_SUMMARY", summary)
	writeStepSummary(nil, "stats")
	if b, _ := os.ReadFile(target); string(b) != "mine\n" {
		t.Errorf("the step summary went through the link: %q", b)
	}
	fresh := filepath.Join(dir, "fresh")
	if err := appendOutside(fresh, []byte("a\n")); err != nil {
		t.Fatal(err)
	}
	appendOutside(fresh, []byte("b\n"))
	if b, _ := os.ReadFile(fresh); string(b) != "a\nb\n" {
		t.Errorf("appendOutside: %q", b)
	}
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o644&^umask {
		t.Errorf("appendOutside made %v", fi.Mode().Perm())
	}
	// Positive control: a plain append follows the link.
	if f, err := os.OpenFile(summary, os.O_APPEND|os.O_WRONLY, 0); err == nil {
		f.WriteString("x")
		f.Close()
	}
	if b, _ := os.ReadFile(target); string(b) != "mine\nx" {
		t.Error("positive control: a plain append does not follow the link")
	}

	// The transcript reader reads lines, seeks, and ends at a line over 16 MB.
	tp := filepath.Join(dir, "transcript.jsonl")
	putFile(t, tp, "one\ntwo\n"+strings.Repeat("x", maxLine+2)+"\nthree\n")
	rc, err := openOutside(tp)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := rc.(io.Seeker); !ok {
		t.Error("openOutside's reader does not seek")
	} else if _, err := s.Seek(4, io.SeekStart); err != nil {
		t.Error(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if !strings.HasPrefix(string(b), "two\n") || strings.Contains(string(b), "three") || len(b) > maxLine+64<<10 {
		t.Errorf("openOutside read %d bytes, want two and the long line cut short", len(b))
	}
}

// Home files follow links, the person's own folders; writeHome sets exactly its mode and keeps a link.
func TestHomeWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HS_TEST_HOME", home)
	p, _ := homePath(homeConfig, "credentials")
	putFile(t, p, "old\n")
	os.Chmod(p, 0o644)
	if err := writeHome(homeConfig, "credentials", []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("writeHome left %v, want exactly 0600", fi.Mode().Perm())
	}
	if b, err := readHome(homeConfig, "credentials", 1<<10); err != nil || string(b) != "new\n" {
		t.Errorf("readHome: %q, %v", b, err)
	}
	if _, err := readHome(homeConfig, "credentials", 2); err == nil {
		t.Error("readHome read past its limit")
	}
	// A link in the agent folder: the file it names gets the bytes and the link stays.
	real := filepath.Join(home, "dotfiles", "settings.json")
	putFile(t, real, "{}\n")
	os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	symlink(t, "../dotfiles/settings.json", filepath.Join(home, ".claude", "settings.json"))
	if err := writeHome(homeAgent, ".claude/settings.json", []byte("{\"x\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(home, ".claude", "settings.json")); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Error("writeHome replaced the link")
	}
	if b, _ := os.ReadFile(real); string(b) != "{\"x\":1}\n" {
		t.Errorf("the linked file: %q", b)
	}
	if fi, err := statHome(homeAgent, ".claude/settings.json"); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("statHome does not follow the link: %v", err)
	}
	if err := removeHome(homeConfig, "credentials"); err != nil || fileExists(p) {
		t.Errorf("removeHome: %v", err)
	}
}

// A global core.hooksPath's hook gets exactly its mode, keeps the old hook only where nothing is,
// and is never written through a link.
func TestWriteGlobalHook(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "hooks", "pre-commit")
	if err := writeGlobalHook(p, "", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o755 {
		t.Errorf("the hook is %v, want exactly 0755", fi.Mode().Perm())
	}
	keep := filepath.Join(dir, "hooks", "pre-commit.local")
	if err := writeGlobalHook(p, keep, []byte("#!/bin/sh\nhs\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(keep); string(b) != "#!/bin/sh\n" {
		t.Errorf("the kept hook: %q", b)
	}
	if err := writeGlobalHook(p, keep, []byte("x"), 0o755); !errors.Is(err, syscall.EEXIST) {
		t.Errorf("a keep over a kept hook: %v", err)
	}
	other := filepath.Join(dir, "other")
	putFile(t, other, "mine\n")
	link := filepath.Join(dir, "hooks", "commit-msg")
	symlink(t, "../other", link)
	wantRefused(t, "writeGlobalHook through a link", writeGlobalHook(link, "", []byte("x"), 0o755), reasonLink)
	if b, _ := os.ReadFile(other); string(b) != "mine\n" {
		t.Errorf("the link's target changed: %q", b)
	}
}
