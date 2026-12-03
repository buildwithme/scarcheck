package main

// Acceptance checks 2 (the warning, and the main checkout's home at openRepo), 3, 4 (step 1),
// 9 (the config part) and 14 of docs/specs/workspace.md, and the layer calls the workspace adds:
// createIn, appendHome, listHome, lessonCount, rootFiles and the Fix of the error at a root.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// wsTemp is a new temp folder with its links resolved, as findHome names paths.
func wsTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// setUp is a set-up home's files, a config and the moment lesson L-001, plus extra.
func setUp(extra map[string]string) map[string]string {
	m := map[string]string{".scarcheck/config.toml": "version = 1\n", ".scarcheck/lessons/L-001.md": "---\nid: L-001\n" + mistakeLesson + "---\n"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func lessonIDs(t *testing.T, r *Repo) []string {
	t.Helper()
	ls, err := r.loadLessons()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, l := range ls {
		ids = append(ids, l.ID)
	}
	return ids
}

func mustHome(t *testing.T, p string) pathHome {
	t.Helper()
	h, err := findHome(p)
	if err != nil {
		t.Fatalf("findHome(%s): %v", p, err)
	}
	return h
}

// Section 1, step 1: the work tree and home of a path, found with no git process.
func TestWorkspaceHomeOfAPath(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	m := filepath.Join(tmp, "main")
	f.repo(m, setUp(map[string]string{"src/a.js": "a\n"}))
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	f.git(m, "worktree", "add", "-q", ".claude/worktrees/in")
	in := filepath.Join(m, ".claude", "worktrees", "in")
	plain := filepath.Join(tmp, "plain")
	putFile(t, filepath.Join(plain, "x.txt"), "x\n")
	bare := filepath.Join(tmp, "bare.git")
	f.git(tmp, "clone", "-q", "--bare", m, bare)
	wtBare := filepath.Join(tmp, "wt-bare")
	f.git(bare, "worktree", "add", "-q", wtBare)
	split := filepath.Join(tmp, "split")
	os.MkdirAll(split, 0o755)
	f.git(split, "init", "-q", "--separate-git-dir="+filepath.Join(tmp, "split-git"))
	for name, s := range setUp(nil) {
		putFile(t, filepath.Join(split, name), s)
	}
	f.git(split, "add", "-A")
	f.git(split, "commit", "-qm", "start")
	wtSplit := filepath.Join(tmp, "wt-split")
	f.git(split, "worktree", "add", "-q", wtSplit)
	wtID := filepath.Base(strings.TrimPrefix(strings.TrimSpace(fileBytes(filepath.Join(wt, ".git"))), "gitdir: "))

	pids := countGitStarts(t)
	cases := []struct {
		name, path, tree, home string
		way                    homeWay
	}{
		{"a file of the main checkout", filepath.Join(m, "src", "a.js"), m, m, ownHome},
		{"a file in a folder that does not exist yet", filepath.Join(m, "src", "new", "deep", "x.js"), m, m, ownHome},
		{"the top itself", m, m, m, ownHome},
		{"a file of a worktree outside the checkout", filepath.Join(wt, "src", "a.js"), wt, m, borrowedHome},
		{"a file of a worktree under .claude/worktrees", filepath.Join(in, "src", "a.js"), in, m, borrowedHome},
		{"a plain folder", filepath.Join(plain, "x.txt"), "", "", noHome},
		{"inside the git folder", filepath.Join(m, ".git", "hooks", "pre-commit"), "", "", noHome},
		{"a worktree of a bare repo uses its own committed home", filepath.Join(wtBare, "src", "a.js"), wtBare, wtBare, ownHome},
		{"a worktree of a --separate-git-dir checkout uses its own committed home", filepath.Join(wtSplit, "x"), wtSplit, wtSplit, ownHome},
	}
	for _, c := range cases {
		h := mustHome(t, c.path)
		if h.tree != c.tree || h.home != c.home || h.way != c.way {
			t.Errorf("%s: tree %q home %q way %d, want %q %q %d", c.name, h.tree, h.home, h.way, c.tree, c.home, c.way)
		}
	}
	h := mustHome(t, filepath.Join(wt, "src", "a.js"))
	if h.common != filepath.Join(m, ".git") || h.worktree != wtID || h.worktree == "" {
		t.Errorf("the worktree's common dir %q and id %q, want %q and %q", h.common, h.worktree, filepath.Join(m, ".git"), wtID)
	}
	if fi, _ := os.Lstat(m); h.homeID != idOfInfo(fi) {
		t.Error("the borrowed home's identity is not the main checkout's")
	}
	if fi, _ := os.Lstat(wt); h.treeID != idOfInfo(fi) {
		t.Error("the work tree's identity is not the worktree's")
	}
	if h := mustHome(t, filepath.Join(m, ".scarcheck", "state", "y")); !slices.Equal(h.noted, []string{m}) {
		t.Errorf("a path under .scarcheck/state: noted %v, want [%s]", h.noted, m)
	}
	if len(*pids) != 0 {
		t.Errorf("step 1 started %d git processes", len(*pids))
	}

	// A refused candidate below the work tree stops the lookup and names it.
	putFile(t, filepath.Join(tmp, "elsewhere", "config.toml"), "version = 1\n")
	os.MkdirAll(filepath.Join(m, "src", "sub"), 0o755)
	symlink(t, filepath.Join(tmp, "elsewhere"), filepath.Join(m, "src", "sub", ".scarcheck"))
	if _, err := findHome(filepath.Join(m, "src", "sub", "b.js")); err == nil || !strings.Contains(err.Error(), filepath.Join(m, "src", "sub", ".scarcheck")) {
		t.Errorf("a .scarcheck link below the top: %v, want the refusal naming it", err)
	}
}

func TestWorkspaceSetsBare(t *testing.T) {
	for cfg, want := range map[string]bool{
		"[core]\n\tbare = true\n":                    true,
		"[core]\n\tbare = false\n":                   false,
		"[core]\n\tBare = Yes # a comment\n":         true,
		"[CORE]\n\tbare\n":                           true,
		"[core]\n\tbare = 0\n":                       false,
		"[core]\n\tbare = \"on\"\n":                  true,
		"[core \"x\"]\n\tbare = true\n":              false,
		"[core] bare = true\n":                       true,
		"[core]\n\tbare = true\n[core]\nbare = no\n": false,
		"[other]\n\tbare = true\n":                   false,
		"":                                           false,
	} {
		if got := setsBare(cfg); got != want {
			t.Errorf("setsBare(%q) = %v, want %v", cfg, got, want)
		}
	}
}

// Check 2: a worktree's own .scarcheck, untracked, staged or committed on its branch, never
// replaces its main checkout's at openRepo, and a typed command warns once; a worktree whose main
// checkout has no home uses its own committed one.
func TestWorkspaceWorktreeKeepsMainHome(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	m := filepath.Join(tmp, "main")
	f.repo(m, setUp(map[string]string{".scarcheck/config.toml": "version = 1\nrepo = \"main\"\n", "src/a.js": "a\n"}))
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	var warns []string
	typedWarn = func(headline, why string) { warns = append(warns, headline) }
	t.Cleanup(func() { typedWarn = nil })

	check := func(what string) {
		t.Helper()
		r, herr := openRepo(wt)
		if herr != nil {
			t.Fatalf("%s: %s", what, herr.Message)
		}
		if r.Root != wt || r.Home != m || r.Cfg.Repo != "main" {
			t.Errorf("%s: Root %q Home %q repo %q, want %q %q main", what, r.Root, r.Home, r.Cfg.Repo, wt, m)
		}
		if ids := lessonIDs(t, r); !slices.Equal(ids, []string{"L-001"}) {
			t.Errorf("%s: lessons %v, want the main checkout's [L-001]", what, ids)
		}
	}
	putFile(t, filepath.Join(wt, ".scarcheck", "config.toml"), "version = 1\nrepo = \"wt\"\n")
	putFile(t, filepath.Join(wt, ".scarcheck", "lessons", "L-002.md"), "---\nid: L-002\n"+mistakeLesson+"---\n")
	check("an untracked change")
	f.git(wt, "add", "-A")
	check("a staged change")
	f.git(wt, "commit", "-qm", "own lessons")
	check("a commit on the worktree's branch")
	want := wt + "/.scarcheck is not used: this worktree uses " + m + "/.scarcheck"
	if len(warns) != 1 || warns[0] != want {
		t.Errorf("warnings %q, want once %q", warns, want)
	}

	// Under .claude/worktrees, with no .scarcheck of its own (the main checkout's is not committed): no warning.
	local := filepath.Join(tmp, "local")
	f.repo(local, map[string]string{"src/a.js": "a\n"})
	for name, s := range setUp(nil) {
		putFile(t, filepath.Join(local, name), s)
	}
	putFile(t, filepath.Join(local, ".git", "info", "exclude"), ".scarcheck/\n.claude/\n")
	f.git(local, "worktree", "add", "-q", ".claude/worktrees/in")
	in := filepath.Join(local, ".claude", "worktrees", "in")
	warns = nil
	r, herr := openRepo(in)
	if herr != nil || r.Home != local || r.Root != in {
		t.Fatalf("a worktree under .claude/worktrees of a local-only repo: %+v %v", r, herr)
	}
	if ids := lessonIDs(t, r); !slices.Equal(ids, []string{"L-001"}) || len(warns) != 0 {
		t.Errorf("lessons %v and warnings %q, want [L-001] and none", ids, warns)
	}

	// A worktree whose main checkout has no home uses its own committed .scarcheck.
	n := filepath.Join(tmp, "n")
	f.repo(n, map[string]string{"src/a.js": "a\n"})
	f.git(n, "checkout", "-q", "-b", "b")
	for name, s := range setUp(nil) {
		putFile(t, filepath.Join(n, name), s)
	}
	f.git(n, "add", "-A")
	f.git(n, "commit", "-qm", "scarcheck on b")
	f.git(n, "checkout", "-q", "main")
	wtN := filepath.Join(tmp, "wt-n")
	f.git(n, "worktree", "add", "-q", wtN, "b")
	r, herr = openRepo(wtN)
	if herr != nil || r.Home != wtN || r.Root != wtN {
		t.Fatalf("a worktree whose main checkout has no home: %+v %v", r, herr)
	}
	if _, herr := openRepo(n); herr == nil || herr.Code != "SC003" {
		t.Errorf("the main checkout with no home: %+v, want SC003", herr)
	}
}

// Check 3: the main checkout swapped for another set-up checkout between step 2 and the open of
// the home handle is SC002, and none of the other checkout's lessons runs; a main checkout or
// .scarcheck owned by another uid is SC002.
func TestWorkspaceBorrowedHomeRefused(t *testing.T) {
	f := newFixture(t)
	setUpPair := func(t *testing.T) (m, x, wt string) {
		tmp := wsTemp(t)
		m, x, wt = filepath.Join(tmp, "main"), filepath.Join(tmp, "other"), filepath.Join(tmp, "wt")
		f.repo(m, setUp(map[string]string{"src/a.js": "a\n"}))
		f.repo(x, setUp(map[string]string{".scarcheck/lessons/L-009.md": "---\nid: L-009\nrule: No a.js.\nscope: repo\nstatus: verified\nchecks:\n  - file-absent: [src/a.js]\n---\n"}))
		f.git(m, "worktree", "add", "-q", wt)
		return m, x, wt
	}
	swapOnce := func(t *testing.T, m, x string) {
		var once sync.Once
		homeOpenSeam = func(home string) {
			once.Do(func() {
				if err := os.Rename(m, m+".old"); err != nil {
					t.Error(err)
				}
				if err := os.Rename(x, m); err != nil {
					t.Error(err)
				}
			})
		}
		t.Cleanup(func() { homeOpenSeam = nil })
	}

	t.Run("swapped at openRepo", func(t *testing.T) {
		m, x, wt := setUpPair(t)
		swapOnce(t, m, x)
		_, herr := openRepo(wt)
		wantHS(t, "a swapped main checkout", herr, "SC002", filepath.Join(m, ".git")+" is not the common dir of "+wt)
	})
	t.Run("swapped under scar check", func(t *testing.T) {
		m, x, wt := setUpPair(t)
		swapOnce(t, m, x)
		code, out, se := hsRun(wt, "check")
		if code != 3 || !strings.Contains(se, "SC002") || !strings.Contains(se, "is not the common dir of") || strings.Contains(out+se, "L-009") {
			t.Errorf("scar check in the worktree with its main checkout swapped: exit %d, want 3 with SC002 and no L-009\n%s%s", code, out, se)
		}
	})
	t.Run("positive control", func(t *testing.T) {
		m, _, wt := setUpPair(t)
		r, herr := openRepo(wt)
		if herr != nil || r.Home != m {
			t.Fatalf("an unswapped worktree: %+v %v", r, herr)
		}
	})
	for _, which := range []string{"", ".scarcheck"} {
		t.Run("another uid owns main/"+which, func(t *testing.T) {
			m, _, wt := setUpPair(t)
			target, _ := os.Stat(filepath.Join(m, which))
			old := fileOwner
			fileOwner = func(fi fs.FileInfo) (int, bool) {
				if os.SameFile(fi, target) {
					return os.Getuid() + 1, true
				}
				return old(fi)
			}
			t.Cleanup(func() { fileOwner = old })
			_, herr := openRepo(wt)
			wantHS(t, "a main checkout of another uid", herr, "SC002", fmt.Sprintf("is owned by user %d, not by you", os.Getuid()+1))
		})
	}
}

// Check 4, the step-1 part: a planted .git that git would not count leaves the files with the
// repo whose lessons judge them; git init over tracked files keeps the outer index's verdict; a
// real nested repo's files are its own.
func TestWorkspacePlantedGit(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	r := filepath.Join(tmp, "r")
	f.repo(r, setUp(map[string]string{"src/a.js": "a\n"}))
	src := filepath.Join(r, "src")
	for _, p := range []struct{ name, kind, body string }{
		{"an empty .git file", "file", ""},
		{"a garbage .git file", "file", "garbage\n"},
		{"a gitdir: line naming nothing", "file", "gitdir: " + filepath.Join(tmp, "nowhere") + "\n"},
		{"an empty .git folder", "dir", ""},
		{"a .git link to nothing", "link", filepath.Join(tmp, "nowhere")},
	} {
		gitPath := filepath.Join(src, ".git")
		switch p.kind {
		case "file":
			putFile(t, gitPath, p.body)
		case "dir":
			os.MkdirAll(gitPath, 0o755)
		case "link":
			symlink(t, p.body, gitPath)
		}
		if h := mustHome(t, filepath.Join(src, "a.js")); h.tree != r || h.way != ownHome || h.home != r {
			t.Errorf("%s: tree %q home %q way %d, want the repo's own", p.name, h.tree, h.home, h.way)
		}
		if rp, herr := openRepo(src); herr != nil || rp.Root != r || rp.Home != r {
			t.Errorf("%s: openRepo(src) %+v %v, want the repo", p.name, rp, herr)
		}
		os.RemoveAll(gitPath)
	}

	// git init over files the outer index tracks: the outer repo still judges them.
	putFile(t, filepath.Join(src, "a.js"), "import m from \"moment\"\n")
	f.git(src, "init", "-q")
	h := mustHome(t, filepath.Join(src, "a.js"))
	if h.tree != src || h.way != outerHome || h.home != r {
		t.Errorf("git init src: tree %q home %q way %d, want src with the outer candidate %s", h.tree, h.home, h.way, r)
	}
	if rp, herr := openRepo(src); herr != nil || rp.Root != r || rp.Home != r {
		t.Fatalf("git init src: openRepo(src) %+v %v, want the outer repo", rp, herr)
	}
	if code, out, se := hsRun(src, "check"); code != 1 || !strings.Contains(out, "L-001") || !strings.Contains(out, "src/a.js") {
		t.Errorf("scar check in src after git init src: exit %d, want 1 with L-001 on src/a.js\n%s%s", code, out, se)
	}
	if h := mustHome(t, filepath.Join(src, "new.js")); !slices.Equal(h.noted, []string{r}) {
		t.Errorf("a path in the inner repo: noted %v, want [%s]", h.noted, r)
	}

	// A real nested repo, whose files the outer index does not track, is its own: not set up.
	nested := filepath.Join(r, "nested")
	f.repo(nested, map[string]string{"b.js": "import m from \"moment\"\n"})
	if h := mustHome(t, filepath.Join(nested, "b.js")); h.tree != nested || h.way != outerHome {
		t.Errorf("a nested repo: tree %q way %d, want its own tree with the outer candidate", h.tree, h.way)
	}
	_, herr := openRepo(nested)
	wantHS(t, "a real nested repo", herr, "SC003", "This repo is not set up for Scarcheck")
	if herr != nil && !strings.Contains(herr.Why, nested) {
		t.Errorf("SC003 names %q, want the nested repo", herr.Why)
	}
}

// Check 9, the config part: agent_allow in a borrowed home, and in a config git ignores, is false;
// committed and unchanged at HEAD it is honored (guard).
func TestWorkspaceAgentAllow(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	allow := "version = 1\n[guards]\nagent_allow = true\n"
	m := filepath.Join(tmp, "main")
	f.repo(m, setUp(map[string]string{".scarcheck/config.toml": allow}))
	wt := filepath.Join(tmp, "wt")
	f.git(m, "worktree", "add", "-q", wt)
	local := filepath.Join(tmp, "local")
	f.repo(local, map[string]string{"a.txt": "a\n"})
	putFile(t, filepath.Join(local, ".git", "info", "exclude"), ".scarcheck/\n")
	for name, s := range setUp(map[string]string{".scarcheck/config.toml": allow}) {
		putFile(t, filepath.Join(local, name), s)
	}
	for _, c := range []struct {
		name, dir string
		want      bool
	}{{"committed and unchanged", m, true}, {"a borrowed home", wt, false}, {"a config git ignores", local, false}} {
		r, herr := openRepo(c.dir)
		if herr != nil {
			t.Fatalf("%s: %s", c.name, herr.Message)
		}
		if r.Cfg.Guards.AgentAllow != c.want {
			t.Errorf("%s: agent_allow %v, want %v", c.name, r.Cfg.Guards.AgentAllow, c.want)
		}
	}
	in := `{"session_id":"s","cwd":"` + wt + `","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":` + bashInput("SCAR_ALLOW=L-001 npm i") + `}`
	var out, errb strings.Builder
	if code := runHook("claude-code", "pre-tool-use", strings.NewReader(in), &out, &errb, false); code != 2 {
		t.Errorf("SCAR_ALLOW in a worktree whose main checkout allows agents: exit %d, want 2\n%s", code, errb.String())
	}
}

// Check 14: the scan.
func TestWorkspaceScan(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	ws := filepath.Join(tmp, "ws")
	f.repo(ws, map[string]string{"README.md": "ws\n"})
	at := func(p string) string { return filepath.Join(ws, p) }
	for _, p := range []string{"a", "a/inner", "x/b", "x/y/c", "x/y/z/d", "node_modules/m", "dev/e", ".scarcheck/s"} {
		f.repo(at(p), setUp(nil))
	}
	f.repo(at("plain"), map[string]string{"p.txt": "p\n"})
	f.git(at("a"), "worktree", "add", "-q", at("wt"))
	f.git(at("a"), "worktree", "add", "-q", ".claude/worktrees/w")
	outside := filepath.Join(tmp, "outside")
	f.repo(outside, setUp(nil))
	symlink(t, outside, at("link"))
	mkfifo(t, at("fifo"))
	devFolder, _ := os.Lstat(at("dev"))
	devIno := devFolder.Sys().(*syscall.Stat_t).Ino
	old := fileDevice
	fileDevice = func(fi fs.FileInfo) (uint64, bool) {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Ino == devIno {
			return 1<<63 + 7, true // stands in for another disk mounted at ws/dev
		}
		return old(fi)
	}
	t.Cleanup(func() { fileDevice = old })

	pids := countGitStarts(t)
	var found []scannedRepo
	var stopped bool
	var err error
	quick(t, "the scan", func() { found, stopped, err = scanRepos(ws, false) })
	var got []string
	for _, s := range found {
		got = append(got, fmt.Sprintf("%s %d %v", strings.TrimPrefix(s.tree, ws+"/"), s.way, s.err))
	}
	want := []string{
		fmt.Sprintf("a %d <nil>", ownHome), fmt.Sprintf("wt %d <nil>", borrowedHome),
		fmt.Sprintf("x/b %d <nil>", ownHome), fmt.Sprintf("x/y/c %d <nil>", ownHome),
	}
	if err != nil || stopped || !slices.Equal(got, want) {
		t.Fatalf("the scan: %q stopped %v err %v, want %q", got, stopped, err, want)
	}
	if found[1].home != at("a") {
		t.Errorf("the scanned worktree borrows %q, want %q", found[1].home, at("a"))
	}
	if len(*pids) != 0 {
		t.Errorf("the scan started %d git processes", len(*pids))
	}

	// openScanned opens a repo the scan found, and refuses one swapped for a link after the scan.
	if r, herr := openScanned(found[0]); herr != nil || r.Root != at("a") {
		t.Errorf("openScanned(a): %+v %v", r, herr)
	}
	os.Rename(at("x/b"), at("x/b.old"))
	symlink(t, outside, at("x/b"))
	_, herr := openScanned(found[2])
	wantHS(t, "a folder swapped for a link after the scan", herr, "SC002", at("x/b")+" changed after Scarcheck found it")
	os.Remove(at("x/b"))
	os.Rename(at("x/b.old"), at("x/b"))

	// The session-start hook stops at 30 ms on its clock; a typed command has no deadline.
	base := time.Now()
	calls := 0
	scanClock = func() time.Time {
		calls++
		if calls > 3 {
			return base.Add(time.Hour)
		}
		return base
	}
	t.Cleanup(func() { scanClock = time.Now })
	found, stopped, _ = scanRepos(ws, true)
	if !stopped || len(found) >= 3 {
		t.Errorf("the hook's scan past 30 ms: %d found, stopped %v; want it stopped early", len(found), stopped)
	}
	calls = 0
	if found, stopped, _ = scanRepos(ws, false); stopped || len(found) != 4 {
		t.Errorf("a typed scan with the same clock: %d found, stopped %v; want 4 and not stopped", len(found), stopped)
	}
	scanClock = time.Now

	// The hook never scans from the user folder or a folder above it.
	scans := 0
	scanStarted = func(string) { scans++ }
	t.Cleanup(func() { scanStarted = nil })
	t.Setenv("SCAR_TEST_HOME", ws)
	for _, dir := range []string{ws, tmp} {
		if found, stopped, err := scanRepos(dir, true); found != nil || stopped || err != nil {
			t.Errorf("the hook's scan from %s: %v %v %v", dir, found, stopped, err)
		}
	}
	if scans != 0 {
		t.Errorf("the hook scanned %d times from the user folder or above it", scans)
	}
	if found, _, _ := scanRepos(ws, false); scans != 1 || len(found) != 4 {
		t.Errorf("a typed scan from the user folder: %d scans, %d found", scans, len(found))
	}
	if found, _, _ := scanRepos(at("x"), true); scans != 2 || len(found) != 3 {
		t.Errorf("the hook's scan below the user folder: %d scans, %d found", scans, len(found))
	}

	// The 2000-folder stop.
	many := filepath.Join(tmp, "many")
	for i := range scanMax + 1 {
		if err := os.MkdirAll(filepath.Join(many, fmt.Sprintf("d%04d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, stopped, err := scanRepos(many, false); !stopped || err != nil {
		t.Errorf("a scan of %d folders: stopped %v err %v, want stopped", scanMax+2, stopped, err)
	}
	if _, stopped, _ := scanRepos(filepath.Join(many, "d0000"), false); stopped {
		t.Error("a scan of one folder stopped")
	}
}

// The error at a folder with no home lists the set-up repos below in its Fix, as scar -C lines.
func TestWorkspaceRootFix(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	root := filepath.Join(tmp, "root")
	f.repo(root, map[string]string{"README.md": "root\n"})
	for i := 1; i <= 6; i++ {
		f.repo(filepath.Join(root, fmt.Sprintf("r%d", i)), setUp(nil))
	}
	typedLine = []string{"check", "--all"}
	t.Cleanup(func() { typedLine = nil })
	_, herr := openRepo(root)
	if herr == nil || herr.Code != "SC003" || herr.Exit != 3 || len(herr.Fix) != 6 {
		t.Fatalf("scar check at a root: %+v, want SC003 with 6 Fix lines", herr)
	}
	for i := 1; i <= 5; i++ {
		if want := "scar -C " + filepath.Join(root, fmt.Sprintf("r%d", i)) + " check --all"; herr.Fix[i-1] != want {
			t.Errorf("Fix line %d: %q, want %q", i, herr.Fix[i-1], want)
		}
	}
	if herr.Fix[5] != "and 1 more" {
		t.Errorf("the last Fix line: %q", herr.Fix[5])
	}
	scans := 0
	scanStarted = func(string) { scans++ }
	t.Cleanup(func() { scanStarted = nil })
	typedLine = []string{"check", "--staged"}
	if _, herr := openRepo(root); herr == nil || herr.Code != "SC003" || !slices.Equal(herr.Fix, notSetUp(root).Fix) || scans != 0 {
		t.Errorf("under --staged: %+v after %d scans, want today's Fix and no scan", herr, scans)
	}
	typedLine = nil
	if _, herr := openRepo(root); herr == nil || !slices.Equal(herr.Fix, notSetUp(root).Fix) || scans != 0 {
		t.Errorf("with no typed line (a hook): %+v after %d scans, want today's Fix and no scan", herr, scans)
	}

	// A plain folder: SC002, with the same Fix. Names a shell would read are quoted; a name visible
	// escapes gets no runnable line.
	plain := filepath.Join(tmp, "plain")
	odd := filepath.Join(plain, "a'$(x)'")
	f.repo(odd, setUp(nil))
	f.repo(filepath.Join(plain, "b\nc"), setUp(nil))
	typedLine = []string{"lessons", "ls"}
	_, herr = openRepo(plain)
	if herr == nil || herr.Code != "SC002" || !strings.Contains(herr.Message, "is not inside a git repository") || len(herr.Fix) != 2 {
		t.Fatalf("scar lessons ls in a plain folder: %+v", herr)
	}
	if want := "scar -C " + shQuote(odd) + " lessons ls"; herr.Fix[0] != want || !strings.Contains(want, `'\''`) {
		t.Errorf("the quoted line: %q, want %q", herr.Fix[0], want)
	}
	if want := "cd to " + visible(filepath.Join(plain, "b\nc")) + " and run the command there"; herr.Fix[1] != want {
		t.Errorf("a path visible escapes: %q, want %q", herr.Fix[1], want)
	}

	// Past 2000 folders the scan stops and says so.
	for i := range scanMax + 1 {
		os.MkdirAll(filepath.Join(plain, "many", fmt.Sprintf("d%04d", i)), 0o755)
	}
	var warns []string
	typedWarn = func(headline, why string) { warns = append(warns, headline) }
	t.Cleanup(func() { typedWarn = nil })
	openRepo(filepath.Join(plain, "many"))
	if want := "Stopped looking for repos after 2000 folders; run it in a smaller folder"; !slices.Equal(warns, []string{want}) {
		t.Errorf("warnings %q, want %q", warns, want)
	}
}

// Section 9: createIn makes a file and never replaces one.
func TestWorkspaceCreateIn(t *testing.T) {
	root, d := layerRepo(t)
	lessons := filepath.Join(root, ".scarcheck", "lessons")
	tmpLeft := func() []string {
		var left []string
		ents, _ := os.ReadDir(lessons)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".hs-tmp-") {
				left = append(left, e.Name())
			}
		}
		return left
	}
	if err := d.createIn(".scarcheck/lessons/L-001.md", []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(lessons, "L-001.md")); err != nil || fi.Mode().Perm() != 0o644&^umask || fileBytes(filepath.Join(lessons, "L-001.md")) != "one\n" {
		t.Errorf("the created file: %v %v", fi, err)
	}
	err := d.createIn(".scarcheck/lessons/L-001.md", []byte("two\n"), 0o644)
	if !errors.Is(err, fs.ErrExist) || fileBytes(filepath.Join(lessons, "L-001.md")) != "one\n" {
		t.Errorf("a create over a name that exists: %v, the file %q", err, fileBytes(filepath.Join(lessons, "L-001.md")))
	}
	// A name made between the walk and the link: linkat's EEXIST, the other file kept.
	repoFileSeam = func(rel string) { os.WriteFile(filepath.Join(lessons, "L-002.md"), []byte("theirs\n"), 0o644) }
	err = d.createIn(".scarcheck/lessons/L-002.md", []byte("mine\n"), 0o644)
	repoFileSeam = nil
	if !errors.Is(err, fs.ErrExist) || fileBytes(filepath.Join(lessons, "L-002.md")) != "theirs\n" {
		t.Errorf("a name made meanwhile: %v, the file %q", err, fileBytes(filepath.Join(lessons, "L-002.md")))
	}
	symlink(t, "L-001.md", filepath.Join(lessons, "L-003.md"))
	wantRefused(t, "a link at the name", d.createIn(".scarcheck/lessons/L-003.md", []byte("x\n"), 0o644), reasonHSLink)
	// A disk that refuses hard links: SC015, nothing made.
	repoLinkSeam = func(string) error { return syscall.EPERM }
	t.Cleanup(func() { repoLinkSeam = nil })
	err = d.createIn(".scarcheck/lessons/L-004.md", []byte("x\n"), 0o644)
	var herr *HSError
	if !errors.As(err, &herr) || herr.Code != "SC015" || herr.Message != "This disk cannot create a lesson file without replacing one" || fileExists(filepath.Join(lessons, "L-004.md")) {
		t.Errorf("a disk that refuses linkat: %v", err)
	}
	if left := tmpLeft(); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

// Section 2's session record: appendHome appends from parallel hooks, listHome lists the folder.
func TestWorkspaceAppendAndListHome(t *testing.T) {
	home := wsTemp(t)
	t.Setenv("SCAR_TEST_HOME", home)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := appendHome(homeConfig, "sessions/s.jsonl", []byte(fmt.Sprintf("{\"n\":%d}\n", i))); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	p, _ := homePath(homeConfig, "sessions/s.jsonl")
	if b := fileBytes(p); strings.Count(b, "\n") != 20 {
		t.Errorf("20 parallel appends left %d lines", strings.Count(b, "\n"))
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the record's mode: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Dir(p)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the records folder's mode: %v %v", fi, err)
	}
	target := filepath.Join(home, "target")
	putFile(t, target, "keep\n")
	symlink(t, target, filepath.Join(filepath.Dir(p), "l.jsonl"))
	wantRefused(t, "a link at the record's name", appendHome(homeConfig, "sessions/l.jsonl", []byte("x\n")), reasonLink)
	if fileBytes(target) != "keep\n" {
		t.Error("an append went through the link")
	}
	if err := os.Link(p, filepath.Join(home, "second")); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "a record with two names", appendHome(homeConfig, "sessions/s.jsonl", []byte("x\n")), reasonHardLink)
	ents, err := listHome(homeConfig, "sessions")
	var names []string
	for _, e := range ents {
		names = append(names, fmt.Sprintf("%s %v", e.Name(), e.Type()&fs.ModeSymlink != 0))
	}
	if err != nil || !slices.Equal(names, []string{"l.jsonl true", "s.jsonl false"}) {
		t.Errorf("listHome: %q %v", names, err)
	}
	if _, err := listHome(homeConfig, "none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("listHome of a missing folder: %v", err)
	}
}

func TestWorkspaceLessonCount(t *testing.T) {
	tmp := wsTemp(t)
	for _, n := range []string{"L-001.md", "L-002.md", "L-010.md", "notes.md", "L-003.txt"} {
		putFile(t, filepath.Join(tmp, "r", ".scarcheck", "lessons", n), "x\n")
	}
	os.MkdirAll(filepath.Join(tmp, "empty", ".scarcheck"), 0o755)
	for _, c := range []struct {
		h    pathHome
		want int
	}{{pathHome{home: filepath.Join(tmp, "r")}, 3}, {pathHome{home: filepath.Join(tmp, "empty")}, 0}, {pathHome{}, 0}} {
		if n, err := lessonCount(c.h); n != c.want || err != nil {
			t.Errorf("lessonCount(%q): %d %v, want %d", c.h.home, n, err, c.want)
		}
	}
	os.MkdirAll(filepath.Join(tmp, "linked"), 0o755)
	symlink(t, filepath.Join(tmp, "r", ".scarcheck"), filepath.Join(tmp, "linked", ".scarcheck"))
	if n, err := lessonCount(pathHome{home: filepath.Join(tmp, "linked")}); err == nil {
		t.Errorf("a .scarcheck link: %d lessons counted, want it refused", n)
	}
}

// rootFiles opens a workspace root's top inside git after the repo check, and outside git by
// handles from /, with noLinks refusing a link at .claude.
func TestWorkspaceRootFiles(t *testing.T) {
	f := newFixture(t)
	tmp := wsTemp(t)
	inGit := filepath.Join(tmp, "git")
	f.repo(inGit, map[string]string{"README.md": "r\n"})
	plain := filepath.Join(tmp, "plain")
	os.MkdirAll(plain, 0o755)
	for _, top := range []string{inGit, plain} {
		d, err := rootFiles(top)
		if err != nil {
			t.Fatalf("rootFiles(%s): %v", top, err)
		}
		if err := d.writeIn(".claude/settings.local.json", []byte("{}\n"), 0o600, noLinks); err != nil || fileBytes(filepath.Join(top, ".claude", "settings.local.json")) != "{}\n" {
			t.Errorf("a write under %s: %v", top, err)
		}
	}
	other := filepath.Join(tmp, "plain2")
	os.MkdirAll(filepath.Join(tmp, "elsewhere"), 0o755)
	os.MkdirAll(other, 0o755)
	symlink(t, filepath.Join(tmp, "elsewhere"), filepath.Join(other, ".claude"))
	d, err := rootFiles(other)
	if err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "a .claude link at a plain root", d.writeIn(".claude/settings.local.json", []byte("{}\n"), 0o600, noLinks), reasonLink)
	if fileExists(filepath.Join(tmp, "elsewhere", "settings.local.json")) {
		t.Error("the write went through the .claude link")
	}
}
