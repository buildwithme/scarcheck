package main

// The one git runner every git call goes through. Through it, a repo's config, attributes and
// submodules cannot make git run a command, and hs's own environment cannot change which git
// runs or which repo it reads. Spec: docs/specs/hands-off-p1a-git-runner.md.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	gitCallTimeout   = 10 * time.Second // each call outside a hook run
	gitBatchTimeout  = 60 * time.Second // the batch reader outside a hook run
	hookGitBudget    = 2 * time.Second  // all git calls of one hs hook run together
	maxFilterDrivers = 256              // more would grow the environment past what macOS allows
)

// Test seams: production code never changes them.
var (
	gitOutCap     = 64 << 20 // stdout per call, and per object for the batch reader
	gitErrCap     = 64 << 10
	gitCandidates = defaultGitCandidates
	gitStarted    func(*exec.Cmd) // called for every git process started
)

// --- hook budget ---

var (
	gitModeMu    sync.Mutex
	hookDeadline time.Time // zero outside a hook run
)

// setHookRun starts (or ends) a hook run: from now, all git calls together get hookGitBudget.
func setHookRun(on bool) {
	gitModeMu.Lock()
	defer gitModeMu.Unlock()
	hookDeadline = time.Time{}
	if on {
		hookDeadline = time.Now().Add(hookGitBudget)
	}
}

// gitDeadline is when a call starting now must be done, and how long git gets after SIGTERM.
func gitDeadline(batch bool) (time.Time, time.Duration, error) {
	gitModeMu.Lock()
	hook := hookDeadline
	gitModeMu.Unlock()
	if !hook.IsZero() {
		if !time.Now().Before(hook) {
			return hook, 0, fmt.Errorf("the hook's %s for git is used up", hookGitBudget)
		}
		return hook, 500 * time.Millisecond, nil
	}
	d := gitCallTimeout
	if batch {
		d = gitBatchTimeout
	}
	return time.Now().Add(d), time.Second, nil
}

// --- binary ---

var (
	gitBinMu   sync.Mutex
	gitBinPath string
	gitBinErr  error
	gitBinDone bool
)

// gitBinary is the git that every call runs, found once per process.
func gitBinary() (string, error) {
	gitBinMu.Lock()
	defer gitBinMu.Unlock()
	if !gitBinDone {
		gitBinPath, gitBinErr = findGit(gitCandidates())
		gitBinDone = true
	}
	return gitBinPath, gitBinErr
}

// defaultGitCandidates never searches PATH. On macOS the /usr/bin/git shim is skipped: it follows
// a lookup cache the person owns, and without developer tools it opens an install dialog.
func defaultGitCandidates() []string {
	if runtime.GOOS != "darwin" {
		return []string{"/usr/bin/git", "/bin/git", "/usr/local/bin/git"}
	}
	var out []string
	const link = "/var/db/xcode_select_link"
	if fi, err := os.Lstat(link); errors.Is(err, fs.ErrNotExist) {
		out = append(out, "/Library/Developer/CommandLineTools/usr/bin/git")
	} else if st, ok := statOf(fi); ok && fi.Mode()&os.ModeSymlink != 0 && st.Uid == 0 {
		if dev, err := os.Readlink(link); err == nil {
			if !filepath.IsAbs(dev) {
				dev = filepath.Join(filepath.Dir(link), dev)
			}
			out = append(out, filepath.Join(dev, "usr", "bin", "git"))
		}
	}
	return append(out, "/opt/homebrew/bin/git", "/usr/local/bin/git")
}

// findGit returns the first candidate, links resolved, that only root or the person can change
// and that is git 2.31 or later (GIT_CONFIG_COUNT). Otherwise HS009 lists each path and why.
func findGit(cands []string) (string, error) {
	var tried []string
	for _, p := range cands {
		real, why := gitPathCheck(p)
		if why == "" {
			why = gitVersionCheck(real)
		}
		if why == "" {
			return real, nil
		}
		tried = append(tried, p+": "+why)
	}
	return "", &HSError{Code: "HS009", Exit: 3, Message: "No usable git found",
		Why: "Hindsight runs git only from fixed places it trusts.\n" + strings.Join(tried, "\n"),
		Fix: []string{"Install git 2.31 or later (on macOS: xcode-select --install)"}}
}

func gitPathCheck(p string) (string, string) {
	real, err := filepath.EvalSymlinks(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "not found"
	}
	if err != nil {
		return "", err.Error()
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err.Error()
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return "", real + " is not an executable file"
	}
	for d := real; ; d = filepath.Dir(d) {
		if why := ownerCheck(d); why != "" {
			return "", why
		}
		if filepath.Dir(d) == d {
			return real, ""
		}
	}
}

// ownerCheck: owned by root or the person; no write bit for others; group write only for
// group wheel (0) or admin (80). Access control lists are not read.
func ownerCheck(p string) string {
	fi, err := os.Lstat(p)
	if err != nil {
		return err.Error()
	}
	st, ok := statOf(fi)
	if !ok {
		return p + ": no owner information"
	}
	mode := fi.Mode().Perm()
	switch {
	case st.Uid != 0 && int(st.Uid) != os.Getuid():
		return fmt.Sprintf("%s is owned by user %d", p, st.Uid)
	case mode&0o002 != 0:
		return p + " can be changed by anyone"
	case mode&0o020 != 0 && st.Gid != 0 && st.Gid != 80:
		return fmt.Sprintf("%s can be changed by group %d", p, st.Gid)
	}
	return ""
}

func statOf(fi fs.FileInfo) (*syscall.Stat_t, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return st, ok
}

func gitVersionCheck(bin string) string {
	out, err := gitExec(bin, "/", []string{"version"}, []string{"version"}, gitConfig(nil), "")
	if err != nil {
		return err.Error()
	}
	v := strings.TrimSpace(string(out))
	num, _, _ := strings.Cut(strings.TrimPrefix(v, "git version "), " ")
	nums := strings.SplitN(num, ".", 3)
	if !strings.HasPrefix(v, "git version ") || len(nums) < 2 {
		return fmt.Sprintf("cannot read the version from %q", v)
	}
	major, err1 := strconv.Atoi(nums[0])
	minor, err2 := strconv.Atoi(nums[1])
	if err1 != nil || err2 != nil {
		return fmt.Sprintf("cannot read the version from %q", v)
	}
	if major < 2 || major == 2 && minor < 31 {
		return fmt.Sprintf("version %d.%d is older than 2.31", major, minor)
	}
	return ""
}

// --- environment and config ---

// gitEnviron is git's whole environment, built from nothing. GIT_CEILING_DIRECTORIES passes only
// in hstest builds: tests need it, elsewhere it can make hs think it is outside a repo.
func gitEnviron(home string, keepCeiling bool, index string, config [][2]string) []string {
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	if home != "" {
		env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	}
	env = append(env, "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0",
		// A promisor remote with an ext:: URL in .git/config runs a command when git lazily
		// fetches a missing object; GIT_ALLOW_PROTOCOL alone covers git before 2.44.
		"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=none",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1",
		"GIT_CONFIG_COUNT="+strconv.Itoa(len(config)))
	for i, kv := range config {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+kv[0], "GIT_CONFIG_VALUE_"+n+"="+kv[1])
	}
	if index != "" {
		env = append(env, "GIT_INDEX_FILE="+index)
	}
	if c, ok := os.LookupEnv("GIT_CEILING_DIRECTORIES"); ok && keepCeiling {
		env = append(env, "GIT_CEILING_DIRECTORIES="+c)
	}
	return env
}

// gitOverrides beat the repo's and the person's config files and need no quoting.
var gitOverrides = [][2]string{
	{"core.fsmonitor", "false"}, {"core.untrackedCache", "false"}, {"core.pager", "cat"},
	{"credential.helper", ""}, {"protocol.allow", "never"}, {"core.sshCommand", ""}, {"core.askPass", ""},
	{"core.gitProxy", ""}, {"core.alternateRefsCommand", ""},
	{"gc.auto", "0"}, {"maintenance.auto", "false"},
	{"log.showSignature", "false"}, {"log.mailmap", "false"}, {"status.renames", "false"}, {"diff.renameLimit", "1000"},
	{"safe.bareRepository", "explicit"},
	{"diff.ignoreSubmodules", "all"}, {"submodule.recurse", "false"}, {"status.submoduleSummary", "false"},
	{"user.useConfigOnly", "true"},
	// status reads a repo's diff.orderFile too, and takes no -O; a FIFO there hangs it.
	{"diff.orderFile", "/dev/null"},
}

// gitConfig is the overrides for one call. `diff <rev>` refreshes .git/index when files are
// stat-dirty, and writing the index runs the post-index-change hook, so hooks are off, except
// for `rev-parse --git-path hooks`, which must report the real hooks folder.
func gitConfig(args []string) [][2]string {
	c := slices.Clone(gitOverrides)
	if len(args) == 0 || args[0] != "rev-parse" || !slices.Contains(args, "--git-path") {
		c = append(c, [2]string{"core.hooksPath", "/dev/null"})
	}
	return c
}

// --- per folder and per git dir ---

type gitRepo struct{ top, gitDir string }

type gitIndex struct {
	path   string
	err    error
	warned bool
}

var (
	gitCacheMu sync.Mutex
	gitRepos   = map[string]gitRepo{}     // folder -> first call's answer
	gitFilters = map[string][][2]string{} // git dir -> filter driver overrides
	gitIndexes = map[string]*gitIndex{}   // git dir -> checked GIT_INDEX_FILE
)

// gitRepoOf is the first call for a folder, run without GIT_INDEX_FILE. A bare repo fails it
// (no top level), so hs treats it as outside a repo. Only an answer is cached.
func gitRepoOf(dir string) (gitRepo, error) {
	gitCacheMu.Lock()
	r, ok := gitRepos[dir]
	gitCacheMu.Unlock()
	if ok {
		return r, nil
	}
	args := []string{"rev-parse", "--show-toplevel", "--absolute-git-dir"}
	out, err := gitRun(dir, args, args, gitConfig(args), "")
	if err != nil {
		return gitRepo{}, err
	}
	top, gitDir, _ := strings.Cut(strings.TrimRight(string(out), "\n"), "\n")
	if top == "" || gitDir == "" || strings.Contains(gitDir, "\n") {
		return gitRepo{}, fmt.Errorf("git rev-parse: unexpected answer %q", out)
	}
	r = gitRepo{top: top, gitDir: gitDir}
	gitCacheMu.Lock()
	gitRepos[dir] = r
	gitCacheMu.Unlock()
	return r, nil
}

// gitFilterConfig turns off every filter driver the repo's config names, read once per git dir.
// A config change after this read is an accepted limit.
func gitFilterConfig(dir string, r gitRepo) ([][2]string, error) {
	gitCacheMu.Lock()
	f, ok := gitFilters[r.gitDir]
	gitCacheMu.Unlock()
	if ok {
		return f, nil
	}
	args := []string{"config", "-z", "--get-regexp", `^filter\.`}
	out, err := gitRun(dir, args, args, gitConfig(args), "")
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		out, err = nil, nil // no filter config
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range strings.Split(string(out), "\x00") {
		key, _, _ := strings.Cut(e, "\n") // "key\nvalue" or "key"
		rest, ok := strings.CutPrefix(key, "filter.")
		i := strings.LastIndex(rest, ".")
		if !ok || i < 0 { // filter.clean: a [filter] section with no name marks nothing
			continue
		}
		if name := rest[:i]; !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) > maxFilterDrivers {
		return nil, &HSError{Code: "HS002", Exit: 3, Message: "Hindsight does not read this repo: too many filter drivers",
			Why: fmt.Sprintf("Its git config names %d filter drivers; Hindsight turns each one off and stops at %d.", len(names), maxFilterDrivers)}
	}
	for _, n := range names {
		p := "filter." + n + "."
		f = append(f, [2]string{p + "clean", ""}, [2]string{p + "smudge", ""}, [2]string{p + "process", ""}, [2]string{p + "required", "false"})
	}
	gitCacheMu.Lock()
	gitFilters[r.gitDir] = f
	gitCacheMu.Unlock()
	return f, nil
}

var indexName = regexp.MustCompile(`^(index|index\.lock|next-index-[0-9]+\.lock)$`)

// checkIndexFile applies the index rule to the GIT_INDEX_FILE hs was started with. Git sets it
// for hooks during git commit -a, git commit <paths> and a plain git commit (relative), so the
// pre-commit check must read that index. Returns "" when it is unset or empty.
func checkIndexFile(r gitRepo) (string, error) {
	v := os.Getenv("GIT_INDEX_FILE")
	if v == "" {
		return "", nil
	}
	p := v
	if !filepath.IsAbs(p) {
		p = filepath.Join(r.top, p) // git runs hooks at the top level
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s: %v", v, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s is not a regular file", v)
	}
	if !indexName.MatchString(filepath.Base(p)) {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s is not named index, index.lock or next-index-<digits>.lock", v)
	}
	d, err1 := os.Stat(filepath.Dir(p))
	g, err2 := os.Stat(r.gitDir)
	if err1 != nil || err2 != nil || !os.SameFile(d, g) {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s is not in the git dir %s", v, r.gitDir)
	}
	return p, nil
}

func gitIndexOf(r gitRepo) *gitIndex {
	gitCacheMu.Lock()
	defer gitCacheMu.Unlock()
	ix := gitIndexes[r.gitDir]
	if ix == nil {
		ix = &gitIndex{}
		ix.path, ix.err = checkIndexFile(r)
		gitIndexes[r.gitDir] = ix
	}
	return ix
}

// gitIndexPath is the index a call gets. A value that fails the rule is dropped with one line on
// stderr; hs check --staged stops on it first (stagedIndexErr).
func gitIndexPath(r gitRepo) string {
	ix := gitIndexOf(r)
	if ix.err != nil {
		gitCacheMu.Lock()
		if !ix.warned {
			ix.warned = true
			fmt.Fprintf(os.Stderr, "hindsight: ignoring %s\n", ix.err)
		}
		gitCacheMu.Unlock()
	}
	return ix.path
}

// stagedIndexErr is HS002 when the index git is committing fails the index rule, so the
// pre-commit check blocks the commit instead of reading another index.
func stagedIndexErr(dir string) *HSError {
	r, err := gitRepoOf(dir)
	if err != nil {
		return nil // openRepo already answered for this folder
	}
	if ix := gitIndexOf(r); ix.err != nil {
		return &HSError{Code: "HS002", Exit: 3, Message: "Hindsight cannot read the index git is committing: " + ix.err.Error(),
			Why: "The pre-commit check reads the files git is about to commit.", Fix: []string{"Commit without a custom GIT_INDEX_FILE"}}
	}
	return nil
}

// --- what callers may ask for ---

// gitOptions are exactly the options the code uses. A new one is added here, and in the spec, first.
var gitOptions = map[string][]string{
	"rev-parse":    {"--show-toplevel", "--absolute-git-dir", "--is-shallow-repository", "--verify", "-q", "--short=7", "--git-path"},
	"merge-base":   nil,
	"diff":         {"--cached", "--name-only", "-z", "--diff-filter=ACMR", "--diff-filter=D", "-M"},
	"ls-files":     {"-z", "-s", "--others", "--exclude-standard"},
	"ls-tree":      {"-r", "-z", "--full-tree"},
	"status":       {"--porcelain", "-z", "--untracked-files=all", "--ignored", "--no-renames"},
	"log":          {"-1", "--reverse", "--no-merges", "--format=%s", "--format=%H", "--since=*", "--author=*"},
	"symbolic-ref": {"--quiet"},
	"config":       {"--get", "--get-all", "--get-regexp", "-z"},
	"cat-file":     {"--batch"},
	"version":      nil,
}

// gitAllowed refuses a call before any process starts, naming the argument.
func gitAllowed(args []string) error {
	if len(args) == 0 {
		return errors.New("git: no subcommand")
	}
	sub := args[0]
	opts, ok := gitOptions[sub]
	if !ok {
		return fmt.Errorf("git %q is not a call hs makes", sub)
	}
	var plain []string
	modes, dashdash := 0, false
	for _, a := range args[1:] {
		if a == "--" {
			dashdash = true
			break // paths follow; they are not checked
		}
		if strings.HasPrefix(a, "-") {
			if !slices.ContainsFunc(opts, func(o string) bool {
				p, wild := strings.CutSuffix(o, "*")
				return a == o || wild && strings.HasPrefix(a, p)
			}) {
				return fmt.Errorf("git %s: option %q is not allowed", sub, a)
			}
			if sub == "config" && a != "-z" {
				modes++
			}
			continue
		}
		if strings.HasPrefix(a, "/") || strings.HasPrefix(a, ".") || strings.ContainsFunc(a, func(r rune) bool {
			return r <= ' ' || r == 0x7f || r >= 0x80 && r < 0xa0
		}) {
			return fmt.Errorf("git %s: argument %q is not allowed", sub, a)
		}
		plain = append(plain, a)
	}
	bad := ""
	switch sub {
	case "diff":
		if dashdash {
			bad = "diff takes no -- and no paths"
		}
	case "symbolic-ref":
		if !slices.Equal(args[1:], []string{"--quiet", "HEAD"}) {
			bad = "symbolic-ref takes exactly --quiet HEAD"
		}
	case "config":
		if modes != 1 || len(plain) != 1 || dashdash || args[len(args)-1] != plain[0] {
			bad = "config takes one of --get, --get-all, --get-regexp, then one key"
		}
	case "cat-file", "version":
		if len(args) != len(opts)+1 || dashdash {
			bad = sub + " takes only " + strings.Join(opts, " ")
		}
	}
	if bad != "" {
		return fmt.Errorf("git %s: %s", strings.Join(args, " "), bad)
	}
	return nil
}

// gitRunnerFlags go right after the subcommand name. --fixed-strings: --author gets an email from
// repo config, and as a pattern .* would match every author.
func gitRunnerFlags(args []string) []string {
	var add []string
	switch args[0] {
	case "diff":
		add = []string{"--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "-O/dev/null"}
		if !slices.Contains(args[1:], "-M") {
			add = append(add, "--no-renames")
		}
	case "log":
		add = []string{"--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "--no-renames", "-O/dev/null", "--no-mailmap", "--fixed-strings"}
	case "status":
		add = []string{"--ignore-submodules=all"}
	}
	return append(append([]string{args[0]}, add...), args[1:]...)
}

// --- running ---

// runGit runs one allowed git call in dir and returns its stdout.
func runGit(dir string, args ...string) ([]byte, error) {
	if err := gitAllowed(args); err != nil {
		return nil, err
	}
	switch args[0] {
	case "cat-file":
		return nil, errors.New("git cat-file runs only through the batch reader")
	case "version":
		return gitRun(dir, args, args, gitConfig(args), "")
	}
	r, err := gitRepoOf(dir)
	if err != nil {
		return nil, err
	}
	config := gitConfig(args)
	switch args[0] {
	case "status", "diff", "log", "ls-files":
		f, err := gitFilterConfig(dir, r)
		if err != nil {
			return nil, err
		}
		config = append(config, f...)
	}
	return gitRun(dir, gitRunnerFlags(args), args, config, gitIndexPath(r))
}

// gitWorktree runs `worktree add` and `worktree remove` for the replay in cli/learn.go, the only
// caller outside the allow-list until piece 1c removes them. It gets the runner's binary,
// environment, overrides and deadline, never GIT_INDEX_FILE: the new worktree's checkout would
// write the index it names.
func gitWorktree(root string, args ...string) error {
	r, err := gitRepoOf(root)
	if err != nil {
		return err
	}
	f, err := gitFilterConfig(root, r)
	if err != nil {
		return err
	}
	args = append([]string{"worktree"}, args...)
	_, err = gitRun(root, args, args, append(gitConfig(args), f...), "")
	return err
}

func gitRun(dir string, args, shown []string, config [][2]string, index string) ([]byte, error) {
	bin, err := gitBinary()
	if err != nil {
		return nil, err
	}
	return gitExec(bin, dir, args, shown, config, index)
}

// gitExec streams stdout into a capped buffer; past the cap git is stopped and the call fails.
func gitExec(bin, dir string, args, shown []string, config [][2]string, index string) ([]byte, error) {
	name := "git " + strings.Join(shown, " ")
	deadline, wait, err := gitDeadline(false)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", name, err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	out := &capBuffer{max: gitOutCap, full: cancel}
	errb := &capBuffer{max: gitErrCap}
	cmd := gitCommand(ctx, bin, dir, args, gitEnviron(homeDir(), hstestBuild, index, config), wait)
	cmd.Stdout, cmd.Stderr = out, errb
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if gitStarted != nil {
		gitStarted(cmd)
	}
	err = cmd.Wait()
	switch {
	case out.over:
		return nil, fmt.Errorf("%s: output too large (over %d bytes)", name, gitOutCap)
	case err != nil && ctx.Err() != nil:
		return nil, fmt.Errorf("%s: no answer in time, stopped", name)
	case err != nil:
		return nil, fmt.Errorf("%s: %w: %s", name, err, cleanStderr(errb.buf.Bytes()))
	}
	return out.buf.Bytes(), nil
}

// gitCommand: at the deadline git gets SIGTERM, so it removes its lock files, then SIGKILL after
// wait. Git stays in hs's process group.
func gitCommand(ctx context.Context, bin, dir string, args, env []string, wait time.Duration) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = wait
	return cmd
}

// capBuffer keeps the first max bytes. Past them it calls full (if set) and drops the rest, so
// the copy keeps draining git until it stops.
type capBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
	full func()
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); len(p) <= room {
		c.buf.Write(p)
	} else if !c.over {
		c.buf.Write(p[:max(room, 0)])
		c.over = true
		if c.full != nil {
			c.full()
		}
	}
	return len(p), nil
}

// cleanStderr removes control characters before git's message is shown.
func cleanStderr(b []byte) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case r < ' ' || r == 0x7f || r >= 0x80 && r < 0xa0:
			return -1
		}
		return r
	}, string(b)))
}

// --- the batch reader's process ---

var fullObjectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// gitBatch is one long-lived `git cat-file --batch`. It lives until its deadline: 60 s, or the
// hook budget in a hook run.
type gitBatch struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	in     io.WriteCloser
	out    *bufio.Reader
	errb   *capBuffer
	broken bool // out of step with the stream; close it
}

func startGitBatch(dir string) (*gitBatch, error) {
	r, err := gitRepoOf(dir)
	if err != nil {
		return nil, err
	}
	bin, err := gitBinary()
	if err != nil {
		return nil, err
	}
	deadline, wait, err := gitDeadline(true)
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch: %v", err)
	}
	args := []string{"cat-file", "--batch"}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	b := &gitBatch{cancel: cancel, errb: &capBuffer{max: gitErrCap}}
	b.cmd = gitCommand(ctx, bin, dir, args, gitEnviron(homeDir(), hstestBuild, gitIndexPath(r), gitConfig(args)), wait)
	b.cmd.Stderr = b.errb
	if b.in, err = b.cmd.StdinPipe(); err == nil {
		var stdout io.ReadCloser
		if stdout, err = b.cmd.StdoutPipe(); err == nil {
			b.out = bufio.NewReader(stdout)
			err = b.cmd.Start()
		}
	}
	if err != nil {
		cancel()
		return nil, fmt.Errorf("git cat-file --batch: %w", err)
	}
	if gitStarted != nil {
		gitStarted(b.cmd)
	}
	return b, nil
}

// read sends one full hex object id and returns that object, capped at gitOutCap.
func (b *gitBatch) read(obj string) ([]byte, error) {
	if !fullObjectID.MatchString(obj) {
		return nil, fmt.Errorf("git cat-file --batch: %q is not a full object id", obj)
	}
	if _, err := io.WriteString(b.in, obj+"\n"); err != nil {
		b.broken = true
		return nil, err
	}
	header, err := b.out.ReadString('\n')
	if err != nil {
		b.broken = true
		return nil, fmt.Errorf("git cat-file --batch: %v %s", err, cleanStderr(b.errb.buf.Bytes()))
	}
	f := strings.Fields(header)
	if len(f) != 3 {
		return nil, fmt.Errorf("cat-file: %s", strings.TrimSpace(header))
	}
	size, err := strconv.Atoi(f[2])
	if err != nil || size < 0 {
		b.broken = true
		return nil, fmt.Errorf("cat-file: %s", strings.TrimSpace(header))
	}
	if size > gitOutCap {
		b.broken = true
		b.cancel() // git is writing an object nobody reads: stop it
		return nil, fmt.Errorf("git cat-file --batch: %s: output too large (over %d bytes)", obj, gitOutCap)
	}
	buf := make([]byte, size+1) // content plus the trailing newline
	if _, err := io.ReadFull(b.out, buf); err != nil {
		b.broken = true
		return nil, err
	}
	return buf[:size], nil
}

func (b *gitBatch) close() {
	b.in.Close()
	b.cmd.Wait()
	b.cancel()
}
