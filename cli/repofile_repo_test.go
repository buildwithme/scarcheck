package main

// Checks 7, 8, 11 and the init and lessons parts of 5 of docs/specs/hands-off-p1d-repo-files.md:
// the check trees, the lessons folder, the home paths and the readers and writers outside the repo.

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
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
		Skipped      []Skipped     `json:"skipped"`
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
	// a link into .hindsight. The lessons' paths ['*.js'] name that link and the committed
	// .hindsight/notes.js, so each is counted unread where the check lists it (slice 6).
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

	inHS := skippedFile{".hindsight/notes.js", reasonInHS}
	refused := []skippedFile{{"a.js", reasonAbsLink}, {"big.js", reasonOver(64 << 20)}, {"h.js", reasonHS}}
	for _, form := range []struct {
		flag, line string
		want       []skippedFile
	}{
		{"--all", "! 4 files skipped (in .hindsight, an absolute link, over 64 MB, a link into .hindsight): .hindsight/notes.js, a.js, big.js, h.js\n",
			append([]skippedFile{inHS}, refused...)},
		{"--staged", "! 3 files skipped (an absolute link, over 64 MB, a link into .hindsight): a.js, big.js, h.js\n", refused},
	} {
		what := "hs check " + form.flag
		code, so, se := hsRun(tr.root, "check", "--lesson", "L-001", form.flag)
		if code != 1 || !strings.Contains(se, form.line) {
			t.Errorf("%s: exit %d, want 1 with the skip line %q:\n%s%s", what, code, form.line, so, se)
		}
		for _, f := range []string{"b.js:1", "c.js:1"} {
			if !strings.Contains(so, "\n  "+f) {
				t.Errorf("%s: no match through %s:\n%s", what, f, so)
			}
		}
		_, so, _ = hsRun(tr.root, "check", "--lesson", "L-001", "--json", form.flag)
		c := parseCheck(t, what, so)
		if fmt.Sprint(c.Data.SkippedFiles) != fmt.Sprint(form.want) {
			t.Errorf("%s --json: skipped_files %+v, want %+v (the dangling link and the submodule not counted)", what, c.Data.SkippedFiles, form.want)
		}
		if !c.found("b.js") || !c.found("c.js") || c.found("h.js") {
			t.Errorf("%s --json: repeats %+v, want b.js and c.js, and nothing read through h.js", what, c.Data.Repeats)
		}
	}

	// In CI a counted skip fails the check with its own code; --allow-skip lets it pass.
	ci := []string{"check", "--ci", "--base", base, "--lesson", "L-002"}
	code, so, se := hsRun(tr.root, ci...)
	if code != 1 || !strings.Contains(se, "3 files could not be checked") || !strings.Contains(se, "HS016") ||
		!strings.Contains(se, "3 files skipped (an absolute link, over 64 MB, a link into .hindsight): a.js, big.js, h.js") || !strings.Contains(se, "--allow-skip") {
		t.Errorf("hs check --ci --base: exit %d, want 1 with HS016:\n%s%s", code, so, se)
	}
	code, so, se = hsRun(tr.root, append(ci, "--allow-skip")...)
	if code != 0 || !strings.Contains(se, "3 files skipped") || strings.Contains(se, "HS016") {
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
	// A link the layer does not follow is the name given, maybe a folder: the fix deletes the link.
	errb.Reset()
	warn(".hindsight/state", reasonHSLink)
	if s := errb.String(); !strings.Contains(s, ".hindsight/state was not read: it "+reasonHSLink) || !strings.Contains(s, "Delete the link, then run this again") ||
		strings.Contains(s, "regular file") {
		t.Errorf("warnOnce of a linked folder:\n%s", s)
	}
}

// withRel names a refusal of the top itself, which names no file, by the file the caller wanted.
func TestWithRelNamesTheTop(t *testing.T) {
	herr := refusalErr("HS020", "", withRel(".hindsight/lessons", &fileRefused{"", reasonOpen(syscall.EACCES)}))
	if !strings.Contains(herr.Message, ".hindsight/lessons cannot be read: cannot be opened") {
		t.Errorf("withRel of the top's refusal: %q", herr.Message)
	}
	if err := withRel(".hindsight/lessons", &fileRefused{".hindsight/lessons/L-1.md", reasonLink}); err.(*fileRefused).Rel != ".hindsight/lessons/L-1.md" {
		t.Errorf("withRel renamed a refusal that names its file: %v", err)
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
// and is never written through a link. Under umask 077, so a write that leans on the umask, or
// keeps an old hook's mode, shows.
func TestWriteGlobalHook(t *testing.T) {
	oldMask, saved := syscall.Umask(0o077), umask
	umask = 0o077
	defer func() { syscall.Umask(oldMask); umask = saved }()
	dir := t.TempDir()
	p := filepath.Join(dir, "hooks", "pre-commit")
	if err := writeGlobalHook(p, "", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o755 {
		t.Errorf("the hook is %v, want exactly 0755", fi.Mode().Perm())
	}
	loose := filepath.Join(dir, "hooks", "post-commit")
	putFile(t, loose, "#!/bin/sh\n")
	os.Chmod(loose, 0o777)
	if err := writeGlobalHook(loose, "", []byte("#!/bin/sh\nhs\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(loose); fi.Mode().Perm() != 0o755 {
		t.Errorf("an old 0777 hook is %v, want exactly 0755", fi.Mode().Perm())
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

// A write the OS fails under the repo (a read-only folder here, a full disk alike) is HS020 naming
// the file, never a crash report: hs lessons archive, hs learn and hs init.
func TestRepoWriteFailures(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a 0555 folder")
	}
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("a.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "add moment")
	lessons := filepath.Join(tr.root, ".hindsight", "lessons")
	os.Chmod(lessons, 0o555)
	t.Cleanup(func() { os.Chmod(lessons, 0o755) })
	for _, c := range []struct {
		args []string
		file string
	}{
		{[]string{"lessons", "archive", "L-001", "--reason", "old"}, ".hindsight/lessons/L-001.md"},
		{[]string{"learn", "--from-commit", "HEAD", "--rule", "Use dayjs", "--draft", "--yes"}, ".hindsight/lessons/L-002.md"},
	} {
		code, so, se := hsRun(tr.root, c.args...)
		if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, c.file+" cannot be written: permission denied") {
			t.Errorf("hs %s with a read-only lessons folder: exit %d, want 1 with HS020:\n%s%s", c.args[0], code, so, se)
		}
	}
	if r := crashReports(t); len(r) > 0 {
		t.Errorf("a failed lesson write wrote a crash report: %v", r)
	}

	tr = newTestRepo(t)
	hs := filepath.Join(tr.root, ".hindsight")
	os.Mkdir(hs, 0o555)
	t.Cleanup(func() { os.Chmod(hs, 0o755) })
	code, so, se := hsRun(tr.root, "init", "--yes", "--no-hooks", "--no-import", "--targets", "claude-code")
	if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, ".hindsight/lessons cannot be written: permission denied") {
		t.Errorf("hs init with a read-only .hindsight: exit %d, want 1 with HS020:\n%s%s", code, so, se)
	}
	if r := crashReports(t); len(r) > 0 {
		t.Errorf("hs init wrote a crash report: %v", r)
	}
}

// Check 5, hs learn's save itself: .hindsight/lessons swapped for a link after hs learn listed it
// (a replay can take minutes in between) refuses the save, and docs/ keeps its bytes.
func TestLearnSaveStaysInTheRepo(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "add moment")
	tr.write("docs/readme.md", "docs\n")
	tr.write(".hindsight/state/sync.json", "{}\n")
	lessons := filepath.Join(tr.root, ".hindsight", "lessons")
	swapped := false
	repoFileSeam = func(rel string) {
		if rel == ".hindsight/state/sync.json" && !swapped { // nextLessonNumber reads it after its listing
			swapped = true
			os.RemoveAll(lessons)
			os.Symlink("../docs", lessons)
		}
	}
	defer func() { repoFileSeam = nil }()
	code, so, se := hsRun(tr.root, "learn", "--from-commit", "HEAD", "--rule", "Use dayjs", "--draft", "--yes")
	if !swapped {
		t.Fatal("the seam never ran: hs learn did not read sync.json after its listing")
	}
	if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, ".hindsight/lessons cannot be read: "+reasonHSLink) {
		t.Errorf("hs learn with .hindsight/lessons swapped for a link before the save: exit %d, want 1 with HS020:\n%s%s", code, so, se)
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

// Check 5, hs init's writes themselves: .hindsight/lessons made a link after hs init judged its
// targets refuses the first write, and docs/ keeps its bytes.
func TestInitWritesStayInTheRepo(t *testing.T) {
	tr := newTestRepo(t)
	tr.write("docs/readme.md", "docs\n")
	hs := filepath.Join(tr.root, ".hindsight")
	os.Mkdir(hs, 0o755)
	ran := false
	initSeam = func() {
		ran = true
		os.Symlink("../docs", filepath.Join(hs, "lessons"))
	}
	defer func() { initSeam = nil }()
	code, so, se := hsRun(tr.root, "init", "--yes", "--no-hooks", "--no-import", "--targets", "claude-code")
	if !ran {
		t.Fatal("the seam never ran")
	}
	if code != 1 || !strings.Contains(se, "HS020") || !strings.Contains(se, ".hindsight/lessons cannot be read") {
		t.Errorf("hs init with .hindsight/lessons made a link after its checks: exit %d, want 1 with HS020:\n%s%s", code, so, se)
	}
	if ents, _ := os.ReadDir(filepath.Join(tr.root, "docs")); len(ents) != 1 || tr.read("docs/readme.md") != "docs\n" {
		t.Errorf("hs init wrote into docs/: %v", ents)
	}
	for _, p := range []string{"config.toml", ".gitignore", "state"} {
		if _, err := os.Lstat(filepath.Join(hs, p)); err == nil {
			t.Errorf("hs init made .hindsight/%s after it refused", p)
		}
	}
	if r := crashReports(t); len(r) > 0 {
		t.Errorf("hs init wrote a crash report: %v", r)
	}
	// Positive control: a plain write through the link lands in docs/.
	os.WriteFile(filepath.Join(hs, "lessons", ".gitkeep"), nil, 0o644)
	if _, err := os.Stat(filepath.Join(tr.root, "docs", ".gitkeep")); err != nil {
		t.Error("positive control: a write through the link does not land in docs/")
	}
}

// Check 7, the tree's link rules: in the work tree and the index alike, a link above the top, into a
// part like .git, through a file, up from a missing part, past 40 links or with a target longer than
// readlink takes is skipped and counted; so is an empty target, which only an index holds. A file two
// lessons skip counts once.
func TestCheckTreeLinkRules(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n    paths: ['*.js']\n")
	tr.lesson("L-002", "rule: No left-pad.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'left-pad'\n    paths: ['*.js']\n")
	tr.write("lib/b.js", "import m from \"moment\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	link := func(target, name string) { symlink(t, target, filepath.Join(tr.root, name)) }
	link("../outside.js", "out.js")
	link("lib/.git/x", "git.js")
	link("lib/b.js/x", "file.js")
	link("nothere/../lib/b.js", "up.js")
	// l.js enters a chain c01 -> c02 -> ... -> c40 -> lib/b.js at c01, 41 links; ok.js at c02, 40.
	link("c01", "l.js")
	for i := 1; i < 40; i++ {
		link(fmt.Sprintf("c%02d", i+1), fmt.Sprintf("c%02d", i))
	}
	link("lib/b.js", "c40")
	link("c02", "ok.js")
	// The longest target the work tree's readlink takes leads to lib/b.js, and one byte more is
	// skipped, in both forms alike.
	dir := strings.Repeat("d", 200)
	tr.write(dir+"/keep.txt", "x\n")
	targetOf := func(n int) string {
		unit, end := dir+"/../", len("lib/b.js")
		k := (n - end) / len(unit)
		return strings.Repeat(unit, k) + "lib/" + strings.Repeat("/", n-end-k*len(unit)) + "b.js"
	}
	link(targetOf(readlinkSize-2), "edge.js")
	link(targetOf(readlinkSize-1), "over.js")
	if l, err := os.Readlink(filepath.Join(tr.root, "over.js")); err != nil || len(l) != readlinkSize-1 {
		t.Fatalf("positive control: over.js holds %d bytes, %v; want %d", len(l), err, readlinkSize-1)
	}
	tr.git("add", "-A")
	empty := tr.git("hash-object", "-w", "--stdin")
	tr.write("long.txt", strings.Repeat("a", maxTreeLink+1))
	long := tr.git("hash-object", "-w", "long.txt")
	os.Remove(filepath.Join(tr.root, "long.txt"))
	tr.git("update-index", "--add", "--cacheinfo", "120000,"+empty+",empty.js")
	tr.git("update-index", "--add", "--cacheinfo", "120000,"+long+",long.js")
	if out := tr.git("ls-files", "-s", "out.js", "empty.js"); strings.Count(out, "120000 ") != 2 {
		t.Fatalf("positive control: the links are not staged as links: %q", out)
	}

	disk := map[string]string{"out.js": reasonLeaves, "git.js": reasonGit, "file.js": reasonOpen(syscall.ENOTDIR),
		"up.js": reasonBadLink, "l.js": reasonTooMany, "over.js": reasonBadLink}
	index := map[string]string{"empty.js": reasonBadLink, "long.js": reasonBadLink}
	for k, v := range disk {
		index[k] = v
	}
	for _, c := range []struct {
		form    string
		want    map[string]string
		repeats []string
	}{{"--all", disk, []string{"lib/b.js", "ok.js", "edge.js"}}, {"--staged", index, []string{"ok.js", "edge.js"}}} {
		_, so, se := hsRun(tr.root, "check", c.form)
		if !strings.Contains(se, fmt.Sprintf("! %d files skipped (", len(c.want))) {
			t.Errorf("hs check %s: want %d files skipped:\n%s%s", c.form, len(c.want), so, se)
		}
		_, so, _ = hsRun(tr.root, "check", c.form, "--json")
		j := parseCheck(t, c.form, so)
		got := map[string]string{}
		for _, s := range j.Data.SkippedFiles {
			got[s.Path] = s.Reason
		}
		if len(got) != len(c.want) || len(j.Data.SkippedFiles) != len(c.want) {
			t.Errorf("hs check %s: skipped_files %+v, want each of %v once", c.form, j.Data.SkippedFiles, c.want)
		}
		for f, reason := range c.want {
			if got[f] != reason {
				t.Errorf("hs check %s: %s skipped for %q, want %q", c.form, f, got[f], reason)
			}
			n := 0
			for _, s := range j.Data.Skipped {
				if strings.HasPrefix(s.Reason, f+" ") {
					n++
				}
			}
			if n != 2 {
				t.Errorf("hs check %s: %s is in %d lessons' skipped lists, want 2", c.form, f, n)
			}
		}
		for _, f := range c.repeats {
			if !j.found(f) {
				t.Errorf("hs check %s: no match through %s: %+v", c.form, f, j.Data.Repeats)
			}
		}
	}
}

// A replay reads a commit's link entries as the entries they name: the fix commit and its parent
// hold b.js -> lib/target.txt, and only the parent's target has the mistake.
func TestReplayFollowsCommitLinks(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("lib/target.txt", "import m from \"moment\"\n")
	symlink(t, "lib/target.txt", filepath.Join(tr.root, "b.js"))
	tr.git("add", "-A")
	tr.git("commit", "-qm", "add moment")
	tr.write("lib/target.txt", "import d from \"dayjs\"\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "use dayjs")
	code, so, se := hsRun(tr.root, "learn", "--from-commit", "HEAD", "--rule", "Use dayjs, not moment", "--check", "grep:moment@*.js", "--yes")
	if code != 0 || !strings.Contains(se, "check fails, as it should · b.js:1") || !strings.Contains(so, "L-001 verified") {
		t.Errorf("hs learn with the mistake behind a committed link: exit %d, want 0, verified through b.js:\n%s%s", code, so, se)
	}
}

// An index entry whose object this clone does not have, a link or a file, stops hs check --staged
// with HS012 naming it, not a crash report.
func TestCheckStagedMissingObject(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	gone := strings.Repeat("1", len(tr.git("rev-parse", "HEAD")))
	for _, mode := range []string{"120000", "100644"} {
		tr.git("update-index", "--add", "--cacheinfo", mode+","+gone+",x.js")
		code, so, se := hsRun(tr.root, "check", "--staged")
		if code != 2 || !strings.Contains(se, "HS012") || !strings.Contains(se, "A staged file is not in this clone: x.js") {
			t.Errorf("hs check --staged with a %s entry whose object is gone: exit %d, want 2 with HS012:\n%s%s", mode, code, so, se)
		}
		tr.git("update-index", "--force-remove", "x.js")
	}
	if r := crashReports(t); len(r) > 0 {
		t.Errorf("hs check --staged wrote a crash report: %v", r)
	}
}

// --ci's list of unreviewed lessons uses the lessons the check loaded: where git cannot tell (no
// HEAD), every one of them is unreviewed, even when the lessons cannot be loaded again.
func TestUnreviewedLessonsWithoutHead(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	r := tr.repo()
	tr.write(".hindsight/lessons/L-001.md", "not a lesson\n")
	tr.git("update-ref", "-d", "HEAD")
	if hasHead(r.Root) {
		t.Fatal("positive control: the repo still has a HEAD")
	}
	ls := []*Lesson{{ID: "L-002", Path: r.dir("lessons", "L-002.md")}}
	if m := unreviewedLessons(r, ls); !m[ls[0].Path] {
		t.Errorf("unreviewedLessons with no HEAD: %v, want L-002 unreviewed", m)
	}
}

// The CI step summary names the files a check skipped, and says when they failed the job.
func TestStepSummaryNamesSkips(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	symlink(t, "/dev/zero", filepath.Join(tr.root, "a.js"))
	tr.git("add", "-A")
	tr.git("commit", "-qm", "base")
	summary := filepath.Join(tr.home, "summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summary)
	line := "1 file skipped (an absolute link): a.js"
	code, so, se := hsRun(tr.root, "check", "--ci", "--all")
	if b, _ := os.ReadFile(summary); code != 1 || !strings.Contains(se, "HS016") || !strings.Contains(string(b), "\nFailed: "+line+"\n") {
		t.Errorf("hs check --ci with a skip: exit %d, want 1 with HS016 and the skip in the summary:\n%s%s\nsummary:\n%s", code, so, se, b)
	}
	os.Remove(summary)
	code, so, se = hsRun(tr.root, "check", "--ci", "--all", "--allow-skip")
	if b, _ := os.ReadFile(summary); code != 0 || !strings.Contains(string(b), "\n"+line+"\n") || strings.Contains(string(b), "Failed") {
		t.Errorf("hs check --ci --allow-skip: exit %d, want 0 with the skip line in the summary:\n%s%s\nsummary:\n%s", code, so, se, b)
	}
}

// A typed command warns once about a JSONL state file the layer refuses, and reads it as empty.
func TestStateFileWarning(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("docs/events.jsonl", "{\"type\":\"caught\",\"lesson\":\"L-001\"}\n")
	state := filepath.Join(tr.root, ".hindsight", "state")
	os.MkdirAll(state, 0o700)
	symlink(t, "../../docs/events.jsonl", filepath.Join(state, "events.jsonl"))
	code, so, se := hsRun(tr.root, "lessons")
	if n := strings.Count(se, ".hindsight/state/events.jsonl was not read: it "+reasonHSLink); code != 0 || n != 1 {
		t.Errorf("hs lessons with events.jsonl a link: exit %d, %d warnings, want 0 and 1:\n%s%s", code, n, so, se)
	}
	// Positive control: a plain read through the link finds the event.
	if b, _ := os.ReadFile(filepath.Join(state, "events.jsonl")); !strings.Contains(string(b), "caught") {
		t.Error("positive control: a read through the link does not reach docs/events.jsonl")
	}

	// A link at the state folder is named itself, once, however many files below it are read, so
	// deleting what the warning names deletes the link and docs/ keeps its files.
	tr = newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	tr.write("docs/events.jsonl", "{\"type\":\"caught\",\"lesson\":\"L-001\"}\n")
	tr.write("docs/trusted.jsonl", "{}\n")
	state = filepath.Join(tr.root, ".hindsight", "state")
	os.RemoveAll(state)
	symlink(t, "../docs", state)
	code, so, se = hsRun(tr.root, "lessons")
	if n := strings.Count(se, ".hindsight/state was not read: it "+reasonHSLink); code != 0 || n != 1 || strings.Contains(se, "jsonl was not read") {
		t.Errorf("hs lessons with .hindsight/state a link: exit %d, %d warnings for the link, want 0 and 1, none for a file below it:\n%s%s", code, n, so, se)
	}
	if err := os.Remove(state); err != nil || tr.read("docs/events.jsonl") == "" {
		t.Errorf("deleting the named link: %v", err)
	}
}

// Check 11, the real writers: the credentials, the allowance key and a user-scope install land in
// the test home, in the folders section 1 names, while HOME and XDG_* name another folder.
func TestHomeWritersUseTheTestHome(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	elsewhere := t.TempDir()
	t.Setenv("HOME", elsewhere)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(elsewhere, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(elsewhere, ".cache"))
	config := ".config/hindsight"
	if runtime.GOOS == "darwin" {
		config = "Library/Application Support/hindsight"
	}
	if err := saveCreds(&Creds{Token: "t"}); err != nil {
		t.Fatal(err)
	}
	if key := allowKey(); len(key) != 32 {
		t.Fatalf("allowKey: %d bytes", len(key))
	}
	if code, so, se := hsRun(tr.root, "hooks", "install", "claude-code", "--scope", "user"); code != 0 {
		t.Fatalf("hs hooks install --scope user: exit %d:\n%s%s", code, so, se)
	}
	for rel, want := range map[string]string{config + "/credentials": `"token": "t"`, config + "/allow.key": "", ".claude/settings.json": "hs hook"} {
		if b, err := os.ReadFile(filepath.Join(tr.home, rel)); err != nil || !strings.Contains(string(b), want) {
			t.Errorf("%s in the test home: %v, %q", rel, err, b)
		}
	}
	if got := entriesUnder(t, elsewhere); len(got) > 0 {
		t.Errorf("a home writer wrote where HOME or XDG_* point: %v", got)
	}
}

// detectAgents does not count an agent file the layer refuses.
func TestDetectAgentsSkipsRefusedFiles(t *testing.T) {
	tr := newTestRepo(t)
	putFile(t, filepath.Join(filepath.Dir(tr.root), "rules.md"), "- x\n")
	symlink(t, "../rules.md", filepath.Join(tr.root, "CLAUDE.md"))
	tr.write("AGENTS.md", "- x\n")
	if targets, _ := detectAgents(tr.root); strings.Join(targets, ",") != "codex" {
		t.Errorf("detectAgents with CLAUDE.md a link out of the repo: %v, want codex only", targets)
	}
	// Positive control: a plain stat follows the link.
	if _, err := os.Stat(filepath.Join(tr.root, "CLAUDE.md")); err != nil {
		t.Errorf("positive control: %v", err)
	}
}

// A link at .hindsight/config.toml and a refused config.local.toml stop a command with HS030.
func TestConfigFilesRefused(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	cfg := filepath.Join(tr.root, ".hindsight", "config.toml")
	shared := filepath.Join(tr.root, ".hindsight", "shared.toml")
	os.Rename(cfg, shared)
	symlink(t, "shared.toml", cfg)
	code, so, se := hsRun(tr.root, "check")
	if code != 2 || !strings.Contains(se, "HS030") || !strings.Contains(se, ".hindsight/config.toml cannot be read: "+reasonHSLink) {
		t.Errorf("hs check with config.toml a link: exit %d, want 2 with HS030:\n%s%s", code, so, se)
	}
	if b, _ := os.ReadFile(cfg); !strings.Contains(string(b), "version = 1") {
		t.Error("positive control: a read through the link does not reach the config")
	}
	os.Remove(cfg)
	os.Rename(shared, cfg)
	local := filepath.Join(tr.root, ".hindsight", "config.local.toml")
	mkfifo(t, local)
	doneWithin(t, 3*time.Second, "hs check with a FIFO at config.local.toml", func() {
		code, so, se := hsRun(tr.root, "check")
		if code != 2 || !strings.Contains(se, "HS030") || !strings.Contains(se, ".hindsight/config.local.toml cannot be read: "+reasonNotRegular) {
			t.Errorf("hs check with a FIFO at config.local.toml: exit %d, want 2 with HS030:\n%s%s", code, so, se)
		}
	})
	releaseFIFO(local)
}

// costOf runs f and fails if it runs past d or allocates more than max bytes. A run past d stops
// the test at once, so a runaway f in a reverted build cannot pile up behind the next case.
func costOf(t *testing.T, what string, d time.Duration, max uint64, f func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	done := make(chan struct{})
	go func() {
		f()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s is still running after %s", what, d)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > max {
		t.Errorf("%s allocated %d MB, want under %d MB", what, n>>20, max>>20)
	}
}

// Check 3, the config's part: a small config nested deep, by brackets, braces or the dots of a key,
// is HS030 within 1 s and 100 MB, before toml.Decode, whose memory grows with the square of the depth.
func TestConfigNestedTooDeeply(t *testing.T) {
	dots := strings.Repeat("a.", 125000) + "a"
	for what, src := range map[string]string{
		"inline tables 50000 deep":          "zz = " + strings.Repeat("{b=", 50000) + "1" + strings.Repeat("}", 50000) + "\n",
		"inline tables never closed":        "a = " + strings.Repeat("{b=", 60000),
		"arrays 250000 deep":                "a = " + strings.Repeat("[", 250000),
		"a dotted key of 125000 parts":      dots + " = 1\n",
		"a table header of 125000 parts":    "[" + dots + "]\n",
		"an array-of-tables header":         "[[" + dots + "]]\n",
		"a dotted key in an inline table":   "zz = {" + dots + " = 1}\n",
		"stray closes before the nesting":   strings.Repeat("]}", 1000) + "\na = " + strings.Repeat("[", 250000),
		"a one-line string left open":       "s = \"" + strings.Repeat("x", 100) + "\na = " + strings.Repeat("[", 250000),
		"a literal string ending in \\":     "s = 'x\\'\na = " + strings.Repeat("[", 250000),
		"a basic string with \\ at its end": "s = \"x\\\na = " + strings.Repeat("[", 250000),
	} {
		for _, f := range []string{"config.toml", "config.local.toml"} {
			var herr *HSError
			cfg := defaultConfig()
			costOf(t, f+" with "+what, time.Second, 100<<20, func() { herr = decodeConfig(f, []byte(src), &cfg) })
			if herr == nil || herr.Code != "HS030" || herr.Message != ".hindsight/"+f+" is nested too deeply" {
				t.Errorf("%s with %s: %+v, want HS030 nested too deeply", f, what, herr)
			}
		}
	}

	// Positive control: toml.Decode alone spends over 100 MB on 6 KB nested 1500 deep.
	src := "zz = " + strings.Repeat("{b=", 1500) + "1" + strings.Repeat("}", 1500) + "\n"
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var v map[string]any
	toml.Decode(src, &v)
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n < 100<<20 {
		t.Errorf("positive control: toml.Decode of 1500 levels allocated only %d MB", n>>20)
	}

	// The same through openRepo, for config.local.toml after a good config.toml, and through hs check.
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write(".hindsight/config.local.toml", "a = "+strings.Repeat("{b=", 60000))
	if _, herr := openRepo(tr.root); herr == nil || herr.Code != "HS030" || herr.Message != ".hindsight/config.local.toml is nested too deeply" ||
		!strings.Contains(herr.Why, "Line 1 nests more than 4 deep") {
		t.Errorf("openRepo with a nested config.local.toml: %+v, want HS030", herr)
	}
	os.Remove(filepath.Join(tr.root, ".hindsight", "config.local.toml"))
	tr.write(".hindsight/config.toml", "version = 1\n\n[compile]\ntargets = "+strings.Repeat("[", 5)+"\n")
	if code, so, se := hsRun(tr.root, "check"); code != 2 || !strings.Contains(se, "HS030") || !strings.Contains(se, ".hindsight/config.toml is nested too deeply") {
		t.Errorf("hs check with a nested config.toml: exit %d, want 2 with HS030:\n%s%s", code, so, se)
	}
}

// The depth is counted outside strings and comments only, and a string's end is where TOML puts it:
// a config 4 deep everywhere decodes, and each way to hide brackets in a string that TOML has
// already closed is refused on the line that goes past 4.
func TestTooDeepReadsStringsAndComments(t *testing.T) {
	ok := `version = 1
x = [[[[1]]]]
y = {a = {b = {c = [1]}}}
p.q.r.s.t = 1
"p.q.r.s.t.u.v" = 1
s = "[[[[[[{{{{ \" [[[[[["
t = '[[[[[[ \'
tl = ['a\', '[[[[[[']
u = """
[[[[[[ {{{{{{ \"""[[[[[[
"""
v = '''[[[[[[{{{{{{'''
w = """a""""" # [[[[[[[[
z = [ # [[[[[[[
  1.5, 2.5,
]
[a.b.c.d]
e = {f.g.h = 1}
[[k.l.m]]
n = 1
`
	cfg := defaultConfig()
	if line := tooDeep([]byte(ok)); line != 0 {
		t.Errorf("tooDeep of a config 4 deep: line %d, want 0", line)
	}
	if herr := decodeConfig("config.toml", []byte(ok), &cfg); herr != nil {
		t.Errorf("decodeConfig of a config 4 deep: %+v", herr)
	}
	for src, line := range map[string]int{
		"x = [[[[[1]]]]]\n":                    1,
		"[a.b.c.d.e]\n":                        1,
		"a.b.c.d.e.f = 1\n":                    1,
		"x = {a.b.c.d = 1}\n":                  0,
		"x = {a.b.c.d.e = 1}\n":                1,
		"x = [\n  [[[[1]]]],\n]\n":             2,
		"t = 'a\\'\ny = [[[[[1]]]]]\n":         2,
		"s = \"a\ny = [[[[[1]]]]]\n":           2,
		"s = \"a\\\ny = [[[[[1]]]]]\n":         2,
		"u = \"\"\"\n\n\"\"\"[[[[[\n":          3,
		"x = ['a\\', [[[[[1]]]]], 'b']\n":      1,
		"x = [\"\"\"a\"\"\"\", [[[[[1]]]]]]\n": 1,
		"w = '''a''''' [[[[[\n":                1,
		"]]]]]]]]\ny = [[[[[1]]]]]\n":          2,
		"# \"\ny = [[[[[1]]]]]\n":              2,
		"a = {\n b = {c = {d = {e = [1]}}}}\n": 2,
	} {
		if got := tooDeep([]byte(src)); got != line {
			t.Errorf("tooDeep(%q) = %d, want %d", src, got, line)
		}
	}
}

// Check 4's settings part: a settings file of nested brackets is "not valid JSON" past 64 levels,
// quickly and in little memory; 64 levels still parse.
func TestSettingsNestingIsBounded(t *testing.T) {
	for _, src := range []string{
		strings.Repeat("[", maxJSONDepth) + strings.Repeat("]", maxJSONDepth),
		strings.Repeat(`{"a":`, maxJSONDepth) + "1" + strings.Repeat("}", maxJSONDepth),
	} {
		if _, err := parseJSON([]byte(src)); err != nil {
			t.Errorf("parseJSON of %d levels: %v", maxJSONDepth, err)
		}
	}
	if _, err := parseJSON([]byte(strings.Repeat(`{"a":`, maxJSONDepth+1) + "1" + strings.Repeat("}", maxJSONDepth+1))); err == nil ||
		!strings.Contains(err.Error(), "it nests more than 64 deep") {
		t.Errorf("parseJSON of %d levels: %v, want an error", maxJSONDepth+1, err)
	}
	big := []byte(strings.Repeat("[", 1<<20))
	var herr *HSError
	costOf(t, "a 1 MB settings file of brackets", time.Second, 50<<20, func() { _, herr = settingsNode(".claude/settings.json", big) })
	if herr == nil || herr.Code != "HS041" || !strings.Contains(herr.Message, "is not valid JSON") || !strings.Contains(herr.Why, "nests more than 64 deep") {
		t.Errorf("settingsNode of 1 MB of brackets: %+v, want HS041 not valid JSON", herr)
	}
}
