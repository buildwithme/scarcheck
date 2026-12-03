package main

// The one git runner every git call goes through. Through it, a repo's config, attributes and
// submodules cannot make git run a command, and scar's own environment cannot change which git
// runs or which repo it reads. Git works only on the repo Go found (gitrepo.go), named to it by
// GIT_DIR and GIT_WORK_TREE, and a git process that grows past 1 GB is killed.
// Specs: docs/specs/hands-off-p1a-git-runner.md, docs/specs/hands-off-p1b-repo-check.md.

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
	"sync/atomic"
	"syscall"
	"time"
)

const (
	hookGitBudget  = 2 * time.Second                      // all git calls of one scar hook run together
	hookRunLimit   = hookGitBudget + 500*time.Millisecond // a whole scar hook run, on the same clock (the hook timer, hooks.go)
	maxConfigNames = 256                                  // filter drivers and config hooks together; more would grow the environment past what macOS allows
)

// Test seams: production code never changes them.
var (
	gitCallTimeout      = 10 * time.Second // each call outside a hook run
	gitBatchTimeout     = 60 * time.Second // the batch reader outside a hook run
	gitOutCap           = 64 << 20         // stdout per call, and per object for the batch reader
	gitSmallOutCap      = 64 << 10         // stdout of the calls that print a line or a few (gitOutCapFor)
	gitErrCap           = 64 << 10
	gitCandidates       = defaultGitCandidates
	gitStarted          func(*exec.Cmd) // called for every git process started
	versionCheckStarted func()          // called before each git version check
)

// --- hook budget ---

var (
	gitModeMu    sync.Mutex
	hookDeadline time.Time // zero outside a hook run
	hookPaused   bool      // git is being looked up: the hook's clock stands still
	gitStruck    bool      // a git call on a repo was stopped at its deadline (strikeGit)
)

// setHookRun starts (or ends) a hook run: from now, all git calls together get hookGitBudget.
// Either way a strike is gone, so each run starts clean.
func setHookRun(on bool) {
	gitModeMu.Lock()
	defer gitModeMu.Unlock()
	hookDeadline, hookPaused, gitStruck = time.Time{}, false, false
	if on {
		hookDeadline = time.Now().Add(hookGitBudget)
	}
}

// waitHookEnd returns true once a hook run's hookRunLimit is up, on the clock its git runs on,
// which stands still while git is looked up. It returns false once the run is over.
func waitHookEnd() bool {
	for {
		gitModeMu.Lock()
		git, paused := hookDeadline, hookPaused
		gitModeMu.Unlock()
		if git.IsZero() {
			return false
		}
		left := time.Until(git.Add(hookRunLimit - hookGitBudget))
		switch {
		case paused:
			left = 10 * time.Millisecond
		case left <= 0:
			return true
		}
		time.Sleep(left)
	}
}

// pauseHookClock stops a hook run's clock while git is looked up, so a slow lookup is not
// taken for a slow repo; each version check gets its own hookGitBudget meanwhile. resume
// restarts the clock with the time that was left.
func pauseHookClock() (resume func()) {
	gitModeMu.Lock()
	defer gitModeMu.Unlock()
	if hookDeadline.IsZero() || hookPaused {
		return func() {}
	}
	left := time.Until(hookDeadline)
	hookPaused = true
	return func() {
		gitModeMu.Lock()
		defer gitModeMu.Unlock()
		hookPaused = false
		if !hookDeadline.IsZero() {
			hookDeadline = time.Now().Add(left)
		}
	}
}

// hookTimeUp: a hook run's time for git has passed. The Go repo check stops there too
// (repoCheckSlow), so a slow check is not taken for a git that does not answer.
func hookTimeUp() bool {
	gitModeMu.Lock()
	hook, paused := hookDeadline, hookPaused
	gitModeMu.Unlock()
	return !hook.IsZero() && !paused && !time.Now().Before(hook)
}

// gitStopped is SC002 for a call the runner stopped at its deadline or its output cap: a fact
// about this repo (huge, slow or broken), not a bug in scar.
func gitStopped(name, cause string) *HSError {
	return &HSError{Code: "SC002", Exit: 3, Message: "Scarcheck stopped git on this repo: " + cause,
		Why: visible(name) + " ran past what Scarcheck allows one git call.",
		Fix: []string{"Look for what makes git slow or its output huge in this repo, like a huge index or a hanging file in .git"}}
}

// gitTimeErr is SC002 for a call past its deadline: in a hook run, the hook's budget for all
// its git calls together ran out, which says nothing about this one call.
func gitTimeErr(name string, batch bool) *HSError {
	gitModeMu.Lock()
	hook, paused := !hookDeadline.IsZero(), hookPaused
	gitModeMu.Unlock()
	d := gitCallTimeout
	switch {
	case paused:
		d = hookGitBudget // the version check's own cap
	case hook:
		return gitStopped(name, fmt.Sprintf("the hook's %g s for git ran out", hookGitBudget.Seconds()))
	case batch:
		d = gitBatchTimeout
	}
	return gitStopped(name, fmt.Sprintf("git took longer than %g s", d.Seconds()))
}

const gitStrikeWhy = "Scarcheck runs no more git in this repo until the command ends."

// strikeGit is one strike: herr, the error of a git call on a repo stopped at its deadline, sets
// it and says so. From then on every git call on a repo in this process fails at once
// (gitRepo.usable), so a repo that makes git wait costs one deadline, not one per call.
func strikeGit(herr *HSError) *HSError {
	gitModeMu.Lock()
	gitStruck = true
	gitModeMu.Unlock()
	herr.Why += "\n" + gitStrikeWhy
	return herr
}

// gitStrikeErr is SC002 for a git call on a repo after the strike; it starts no process.
func gitStrikeErr() *HSError {
	herr := gitStopped("", "an earlier git call ran out of time")
	herr.Why = gitStrikeWhy
	return herr
}

func struck() bool {
	gitModeMu.Lock()
	defer gitModeMu.Unlock()
	return gitStruck
}

func gitSizeErr(name string, limit int) *HSError {
	return gitStopped(name, "git output passed "+sizeText(limit))
}

// sizeText is n bytes in the largest whole unit: 4 GB, 64 MB, 64 KB, 1000 bytes.
func sizeText(n int) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GB", n>>30)
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// gitDeadline is when a call starting now must be done, and how long git gets after SIGTERM.
func gitDeadline(batch bool) (time.Time, time.Duration, error) {
	gitModeMu.Lock()
	hook, paused := hookDeadline, hookPaused
	gitModeMu.Unlock()
	if paused {
		return time.Now().Add(hookGitBudget), 500 * time.Millisecond, nil
	}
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

// gitBinary is the git that every call runs, found once per process, when the first call needs
// it: a hook outside a repo, or in a repo Go refuses, starts no git. A hook run's clock is paused
// meanwhile.
func gitBinary() (string, error) {
	gitBinMu.Lock()
	defer gitBinMu.Unlock()
	if !gitBinDone {
		resume := pauseHookClock()
		gitBinPath, gitBinErr = findGit(gitCandidates())
		resume()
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
// and that is git 2.31 or later (GIT_CONFIG_COUNT). Otherwise SC009 lists each path and why.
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
		tried = append(tried, visible(p+": "+why))
	}
	return "", &HSError{Code: "SC009", Exit: 3, Message: "No usable git found",
		Why: "Scarcheck runs git only from fixed places it trusts.\n" + strings.Join(tried, "\n"),
		Fix: []string{hs009Fix}}
}

// hs009Fix is the SC009 row's fix in design/cli/cli.md, word for word (a test compares them).
const hs009Fix = "Install the Xcode command line tools (xcode-select --install) or Homebrew git"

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
// groupMayWrite. Access control lists are not read.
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
	case mode&0o020 != 0 && !groupMayWrite(st.Gid, runtime.GOOS):
		return fmt.Sprintf("%s can be changed by group %d", p, st.Gid)
	}
	return ""
}

// groupMayWrite: group wheel (0), and admin (80) on macOS only; elsewhere 80 is an ordinary group.
func groupMayWrite(gid uint32, goos string) bool {
	return gid == 0 || gid == 80 && goos == "darwin"
}

func statOf(fi fs.FileInfo) (*syscall.Stat_t, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return st, ok
}

func gitVersionCheck(bin string) string {
	if versionCheckStarted != nil {
		versionCheckStarted()
	}
	out, err := gitExec(bin, "/", nil, []string{"version"}, []string{"version"}, gitConfig(nil), "")
	if err != nil {
		return err.Error()
	}
	v := strings.TrimSpace(string(out))
	num, _, _ := strings.Cut(strings.TrimPrefix(v, "git version "), " ")
	nums := strings.SplitN(num, ".", 3)
	if !strings.HasPrefix(v, "git version ") || len(nums) < 2 {
		return fmt.Sprintf("cannot read the version from \"%s\"", v)
	}
	major, err1 := strconv.Atoi(nums[0])
	minor, err2 := strconv.Atoi(nums[1])
	if err1 != nil || err2 != nil {
		return fmt.Sprintf("cannot read the version from \"%s\"", v)
	}
	if major < 2 || major == 2 && minor < 31 {
		return fmt.Sprintf("version %d.%d is older than 2.31", major, minor)
	}
	return ""
}

// --- environment and config ---

// gitEnviron is git's whole environment, built from nothing. With a repo, git is told its git
// dir and work tree, so it never searches folders and a repo's core.worktree cannot move the
// top level. GIT_CEILING_DIRECTORIES passes only in scartest builds: tests need it, elsewhere it
// can make scar think it is outside a repo.
func gitEnviron(home string, keepCeiling bool, pin *gitRepo, index string, config [][2]string) []string {
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	if home != "" {
		env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	}
	if pin != nil {
		env = append(env, "GIT_DIR="+pin.gitDir, "GIT_WORK_TREE="+pin.top)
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
	// Keep git's own memory small and in one thread, under the memory guard's limit.
	{"index.threads", "1"}, {"core.deltaBaseCacheLimit", "96m"},
}

// hooksPathArgs reads core.hooksPath and the scope that set it, for the hooks folder rule.
var hooksPathArgs = []string{"config", "-z", "--show-scope", "--get", "core.hooksPath"}

// gitConfig is the overrides for one call. `diff <rev>` refreshes .git/index when files are
// stat-dirty, and writing the index runs the post-index-change hook, so hooks are off, except
// for the two calls that must see the real hooks folder and run no hook: `rev-parse --git-path
// hooks` and the core.hooksPath read.
func gitConfig(args []string) [][2]string {
	c := slices.Clone(gitOverrides)
	hooksQuery := len(args) > 0 && args[0] == "rev-parse" && slices.Contains(args, "--git-path") || slices.Equal(args, hooksPathArgs)
	if !hooksQuery {
		c = append(c, [2]string{"core.hooksPath", "/dev/null"})
	}
	return c
}

// --- per folder and per git dir ---

// gitRepo is a repo Go found and checked (gitrepo.go), as every call there names it to git.
type gitRepo struct {
	top, gitDir, common string
	dotGit              fs.FileInfo // <top>/.git as checked
}

// usable is the check before every git process in a repo: no call there was killed for memory,
// no call on a repo was stopped at its deadline (the strike), and <top>/.git is still the entry
// Go checked.
func (r *gitRepo) usable() error {
	if memoryKilledIn(r.common) {
		return gitMemoryErr(r)
	}
	if struck() {
		return gitStrikeErr()
	}
	if fi, err := os.Lstat(sub(r.top, ".git")); err != nil || !os.SameFile(fi, r.dotGit) {
		return refuseRepo(tilde(sub(r.top, ".git")) + " changed after Scarcheck checked it")
	}
	return nil
}

type gitIndex struct {
	path   string
	err    error
	warned bool
}

// repoConfig is what the runner reads once per git dir from the config git sees there.
type repoConfig struct {
	off     [][2]string // overrides that turn off each filter driver and config hook it names
	origins []string    // where the repo's own config entries come from, like "file:<path>", once each
}

var (
	gitCacheMu sync.Mutex
	gitRepos   = map[string]gitRepo{}    // folder -> first call's answer
	gitConfigs = map[string]repoConfig{} // git dir -> its repo config read
	gitIndexes = map[string]*gitIndex{}  // git dir -> checked GIT_INDEX_FILE
)

// firstCallArgs: with GIT_DIR and GIT_WORK_TREE set, git repeats them as the top level and git
// dir, while the common dir is the folder git really reads (a commondir file's target).
var firstCallArgs = []string{"rev-parse", "--show-toplevel", "--absolute-git-dir", "--path-format=absolute", "--git-common-dir"}

// gitRepoOf finds and checks the repo in Go, then makes the first call there, pinned and without
// GIT_INDEX_FILE. Git must name the same folders Go found. Outside a repo it returns
// errOutsideRepo and starts no process. Only an answer is cached.
func gitRepoOf(dir string) (gitRepo, error) {
	gitCacheMu.Lock()
	r, ok := gitRepos[dir]
	gitCacheMu.Unlock()
	if ok {
		return r, nil
	}
	found, err := findRepo(dir)
	if err != nil {
		return gitRepo{}, err
	}
	r = gitRepo{top: found.top, gitDir: found.gitDir, common: found.common, dotGit: found.dotGit}
	out, err := gitRun(dir, &r, firstCallArgs, firstCallArgs, gitConfig(firstCallArgs), "")
	if err != nil {
		return gitRepo{}, err
	}
	got := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(got) != 3 || slices.Contains(got, "") {
		return gitRepo{}, fmt.Errorf("git rev-parse: unexpected answer \"%s\"", out)
	}
	if !sameFile(got[0], r.top) || !sameFile(got[1], r.gitDir) {
		return gitRepo{}, refuseRepo(fmt.Sprintf("git names the top level %s and the git dir %s, not the ones Scarcheck checked", tilde(got[0]), tilde(got[1])))
	}
	if !sameFile(got[2], r.common) {
		return gitRepo{}, refuseRepo(fmt.Sprintf("git reads the common dir %s, not %s", tilde(got[2]), tilde(r.common)))
	}
	// Keyed by the top too: a command started in a subfolder runs its later calls at the top, and
	// those must not walk again with a fresh budget.
	gitCacheMu.Lock()
	gitRepos[dir], gitRepos[r.top] = r, r
	gitCacheMu.Unlock()
	return r, nil
}

// repoConfigArgs reads all the config git sees in a repo, each entry with its scope and the file
// it came from, includes followed.
var repoConfigArgs = []string{"config", "--list", "-z", "--show-scope", "--show-origin", "--includes"}

// gitRepoConfig is the repo config read, once per git dir, before the second call there. Every
// later call gets its overrides. A repo whose own config pulls in a file outside its git dir is
// refused. A config change after this read is an accepted limit.
func gitRepoConfig(dir string, r gitRepo) (repoConfig, error) {
	gitCacheMu.Lock()
	c, ok := gitConfigs[r.gitDir]
	gitCacheMu.Unlock()
	if ok {
		return c, nil
	}
	out, err := gitRun(dir, &r, repoConfigArgs, repoConfigArgs, gitConfig(repoConfigArgs), "")
	if err != nil {
		return repoConfig{}, err
	}
	if c, err = parseRepoConfig(out); err != nil {
		return repoConfig{}, err
	}
	for _, o := range c.origins {
		if why := configOutside(dir, o, r.common); why != "" {
			return repoConfig{}, refuseRepo(why)
		}
	}
	gitCacheMu.Lock()
	gitConfigs[r.gitDir] = c
	gitCacheMu.Unlock()
	return c, nil
}

// parseRepoConfig reads `config --list -z --show-scope --show-origin`: entries
// "scope\0origin\0key\nvalue\0" or "scope\0origin\0key\0". A driver or hook name is the text between
// the first and the last dot of the key; a key with no second dot (filter.clean, from a [filter]
// section with no name) names nothing. Past maxConfigNames names it stops at once.
func parseRepoConfig(out []byte) (repoConfig, error) {
	var c repoConfig
	seen := map[string]bool{}
	from := map[string]bool{}
	for s := string(out); s != ""; {
		var scope, origin, entry string
		scope, s, _ = strings.Cut(s, "\x00")
		origin, s, _ = strings.Cut(s, "\x00")
		entry, s, _ = strings.Cut(s, "\x00")
		if (scope == "local" || scope == "worktree") && !from[origin] {
			from[origin] = true
			c.origins = append(c.origins, origin)
		}
		key, _, _ := strings.Cut(entry, "\n")
		sect, rest, _ := strings.Cut(key, ".")
		i := strings.LastIndex(rest, ".")
		switch {
		case sect != "filter" && sect != "hook" || i < 0 || seen[sect+"."+rest[:i]]:
		default:
			seen[sect+"."+rest[:i]] = true
			if len(seen) > maxConfigNames {
				return repoConfig{}, &HSError{Code: "SC002", Exit: 3, Message: "Scarcheck does not read this repo: too many filter drivers and hooks",
					Why: fmt.Sprintf("Its git config names more than %d filter drivers and hooks; Scarcheck turns each one off and stops there.", maxConfigNames)}
			}
			p := key[:len(sect)+1+i+1] // "filter.<name>." or "hook.<name>."
			if sect == "filter" {
				c.off = append(c.off, [2]string{p + "clean", ""}, [2]string{p + "smudge", ""}, [2]string{p + "process", ""}, [2]string{p + "required", "false"})
			} else {
				// Config hooks ignore core.hooksPath; each of these alone stops one (git 2.54).
				c.off = append(c.off, [2]string{p + "enabled", "false"}, [2]string{p + "event", ""}, [2]string{p + "command", ""})
			}
		}
	}
	return c, nil
}

// configOutside: a file the repo's own config (local or worktree scope) pulls in through an
// include or includeIf lies outside its common dir, so git would take settings from another repo
// or folder (an include of the surrounding repo's .git/config gives it that repo's origin and
// email). Compared by folders, links resolved, not as text.
func configOutside(dir, origin, common string) string {
	p, ok := strings.CutPrefix(origin, "file:")
	if !ok {
		return fmt.Sprintf("its git config has settings from \"%s\", not from a file in its git dir", origin)
	}
	if !strings.HasPrefix(p, "/") {
		p = sub(dir, p)
	}
	if real, err := filepath.EvalSymlinks(p); err != nil || !within(real, common) {
		return "its git config includes " + tilde(p) + ", which is outside its git dir " + tilde(common)
	}
	return ""
}

var indexName = regexp.MustCompile(`^(index|index\.lock|next-index-[0-9]+\.lock)$`)

// checkIndexFile applies the index rule to the GIT_INDEX_FILE scar was started with. Git sets it
// for hooks during git commit -a, git commit <paths> and a plain git commit (relative), so the
// pre-commit check must read that index. Returns "" when it is unset or empty. Git opens the
// path as given, so it is never cleaned: a . or .. segment is refused, since through a link
// `link/../.git/index` names another file than it seems to.
func checkIndexFile(r gitRepo) (string, error) {
	v := os.Getenv("GIT_INDEX_FILE")
	if v == "" {
		return "", nil
	}
	if segs := strings.Split(v, "/"); slices.Contains(segs, ".") || slices.Contains(segs, "..") {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s has a . or .. in its path", v)
	}
	p := v
	if !strings.HasPrefix(p, "/") {
		p = r.top + "/" + p // git runs hooks at the top level
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s: %v", v, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s is not a regular file", v)
	}
	base := filepath.Base(p)
	if !indexName.MatchString(base) {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s is not named index, index.lock or next-index-<digits>.lock", v)
	}
	want := filepath.Join(r.gitDir, base)
	if g, err := os.Lstat(want); err != nil || !os.SameFile(fi, g) {
		return "", fmt.Errorf("GIT_INDEX_FILE=%s is not the file %s", v, want)
	}
	return want, nil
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
// stderr; scar check --staged stops on it first (stagedIndexErr).
func gitIndexPath(r gitRepo) string {
	ix := gitIndexOf(r)
	if ix.err != nil {
		gitCacheMu.Lock()
		if !ix.warned {
			ix.warned = true
			fmt.Fprintf(os.Stderr, "scarcheck: ignoring %s\n", ix.err)
		}
		gitCacheMu.Unlock()
	}
	return ix.path
}

// stagedIndexErr is SC002 when the index git is committing fails the index rule, so the
// pre-commit check blocks the commit instead of reading another index.
func stagedIndexErr(dir string) *HSError {
	r, err := gitRepoOf(dir)
	if err != nil {
		return nil // openRepo already answered for this folder
	}
	if ix := gitIndexOf(r); ix.err != nil {
		return &HSError{Code: "SC002", Exit: 3, Message: "Scarcheck cannot read the index git is committing: " + visible(ix.err.Error()),
			Why: "The pre-commit check reads the files git is about to commit.", Fix: []string{"Commit without a custom GIT_INDEX_FILE"}}
	}
	return nil
}

// --- what callers may ask for ---

// gitOptions are exactly the options the code uses. A new one is added here, and in the spec, first.
var gitOptions = map[string][]string{
	"rev-parse":    {"--show-toplevel", "--absolute-git-dir", "--is-shallow-repository", "--verify", "-q", "--short=7", "--git-path", "--path-format=absolute", "--git-common-dir"},
	"merge-base":   nil,
	"diff":         {"--cached", "--name-only", "-z", "--diff-filter=ACMR", "--diff-filter=D", "-M"},
	"ls-files":     {"-z", "-s", "--others", "--exclude-standard"},
	"ls-tree":      {"-r", "-z", "-l", "--full-tree"},
	"status":       {"--porcelain", "-z", "--untracked-files=all", "--ignored", "--no-renames"},
	"log":          {"-1", "--reverse", "--no-merges", "--format=%s", "--format=%H", "--since=*", "--author=*"},
	"symbolic-ref": {"--quiet"},
	"config":       {"--get", "--get-all", "--get-regexp", "--list", "-z", "--show-scope", "--show-origin", "--includes"},
	"cat-file":     {"--batch", "--batch-check"},
	"check-ignore": {"-q"},
	"version":      nil,
}

// configModes are the config options that pick what a call reads; it takes exactly one.
var configModes = []string{"--get", "--get-all", "--get-regexp", "--list"}

// gitAllowed refuses a call before any process starts, naming the argument.
func gitAllowed(args []string) error {
	if len(args) == 0 {
		return errors.New("git: no subcommand")
	}
	sub := args[0]
	opts, ok := gitOptions[sub]
	if !ok {
		return fmt.Errorf("git \"%s\" is not a call scar makes", sub)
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
				return fmt.Errorf("git %s: option \"%s\" is not allowed", sub, a)
			}
			if sub == "config" && slices.Contains(configModes, a) {
				modes++
			}
			continue
		}
		// A .. segment (sub/../../x) reaches outside the repo; a range A..B is one segment and passes.
		if strings.HasPrefix(a, "/") || strings.HasPrefix(a, ".") || slices.Contains(strings.Split(a, "/"), "..") ||
			strings.ContainsFunc(a, func(r rune) bool { return r <= ' ' || r == 0x7f || r >= 0x80 && r < 0xa0 }) {
			return fmt.Errorf("git %s: argument \"%s\" is not allowed", sub, a)
		}
		plain = append(plain, a)
	}
	bad := ""
	switch sub {
	case "diff":
		if dashdash {
			bad = "diff takes no -- and no paths"
		} else if !slices.Contains(args[1:], "--name-only") {
			bad = "diff takes --name-only" // names only: never file content
		}
	case "symbolic-ref":
		if !slices.Equal(args[1:], []string{"--quiet", "HEAD"}) {
			bad = "symbolic-ref takes exactly --quiet HEAD"
		}
	case "config":
		keys := 1
		if slices.Contains(args[1:], "--list") {
			keys = 0
		}
		if modes != 1 || len(plain) != keys || dashdash || keys == 1 && args[len(args)-1] != plain[0] {
			bad = "config takes --list, or one of --get, --get-all, --get-regexp, then one key"
		}
	case "cat-file":
		if len(args) != 2 || !slices.Contains(opts, args[1]) {
			bad = "cat-file takes only --batch or --batch-check"
		}
	case "version":
		if len(args) != 1 {
			bad = "version takes no arguments"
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
	return gitCall(dir, nil, args)
}

// gitEach runs one allowed listing call in dir and hands each record of its stdout to each as git
// writes it, so no listing is held whole: a record ends with a NUL, or is cut when the output ends
// inside it. rec is valid only during the call. It has runGit's deadline, memory guard and strike;
// a record over gitOutCap stops git with gitSizeErr, and an error from each stops git and comes back
// as it is.
func gitEach(dir string, each func(rec []byte, cut bool) error, args ...string) error {
	_, err := gitCall(dir, each, args)
	return err
}

func gitCall(dir string, each func(rec []byte, cut bool) error, args []string) ([]byte, error) {
	if err := gitAllowed(args); err != nil {
		return nil, err
	}
	switch args[0] {
	case "cat-file":
		return nil, errors.New("git cat-file runs only through the batch reader")
	case "version":
		return gitRun(dir, nil, args, args, gitConfig(args), "")
	}
	r, err := gitRepoOf(dir)
	if err != nil {
		return nil, err
	}
	rc, err := gitRepoConfig(dir, r)
	if err != nil {
		return nil, err
	}
	if each != nil {
		return gitRun(dir, &r, gitRunnerFlags(args), args, append(gitConfig(args), rc.off...), gitIndexPath(r), each)
	}
	return gitRun(dir, &r, gitRunnerFlags(args), args, append(gitConfig(args), rc.off...), gitIndexPath(r))
}

// gitConfigGet reads one config key in a repo whose check is not finished (a submodule's
// core.worktree, gitrepo.go), pinned to it. ok is false when the key is unset.
func gitConfigGet(pin *gitRepo, key string) (value string, ok bool, err error) {
	args := []string{"config", "--get", key}
	if err := gitAllowed(args); err != nil {
		return "", false, err
	}
	out, err := gitRun(pin.top, pin, args, args, gitConfig(args), "")
	if exitCode(err) == 1 {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSuffix(string(out), "\n"), true, nil
}

// gitOutCapFor is a call's stdout cap: the calls that print a line or a few get the small one.
func gitOutCapFor(args []string) int {
	opts := args
	if i := slices.Index(args, "--"); i >= 0 {
		opts = args[:i]
	}
	switch opts[0] {
	case "rev-parse", "symbolic-ref", "merge-base", "version":
		return gitSmallOutCap
	case "log":
		if slices.Contains(opts, "-1") {
			return gitSmallOutCap
		}
	case "config":
		if slices.Contains(opts, "--get") || slices.Contains(opts, "--get-all") {
			return gitSmallOutCap
		}
	}
	return gitOutCap
}

// gitCancelKill: a git of this command died of a cancelling signal scar did not send, maybe before the handler set the flag (run waits for it).
var gitCancelKill atomic.Bool

// diedOfCancel: the process died of one of the cancelSignals; SIGKILL and SIGPIPE come from elsewhere and cancel nothing.
func diedOfCancel(ps *os.ProcessState) bool {
	if ps == nil {
		return false
	}
	ws, ok := ps.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && slices.Contains(cancelSignals, os.Signal(ws.Signal()))
}

// exitCode is git's exit code for a call that ran and exited, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func gitRun(dir string, pin *gitRepo, args, shown []string, config [][2]string, index string, each ...func(rec []byte, cut bool) error) ([]byte, error) {
	bin, err := gitBinary()
	if err != nil {
		return nil, err
	}
	return gitExec(bin, dir, pin, args, shown, config, index, each...)
}

// gitRecordSeam is a test seam: called for each record a streamed call hands on.
var gitRecordSeam func()

// gitExec streams stdout into a capped buffer; past the cap git is stopped and the call fails.
// With each (at most one), it hands each record to each instead, as gitEach says, and returns no
// output. pin is the repo the call works on (nil for `git version`): git is told it, and the call
// starts no process once the repo fails pin.usable. The memory guard watches git until Wait returns.
func gitExec(bin, dir string, pin *gitRepo, args, shown []string, config [][2]string, index string, each ...func(rec []byte, cut bool) error) ([]byte, error) {
	name := "git " + strings.Join(shown, " ")
	if pin != nil {
		if err := pin.usable(); err != nil {
			return nil, err
		}
	}
	deadline, wait, err := gitDeadline(false)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", name, err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	outCap := gitOutCapFor(args)
	out := &capBuffer{max: outCap, full: cancel}
	var recs *recordWriter
	errb := &capBuffer{max: gitErrCap}
	env := gitEnviron(homeDir(), scartestBuild, pin, index, config)
	if args[0] == "check-ignore" {
		// check-ignore refuses literal pathspecs (exit 128); its paths are constants scar passes after --.
		env = slices.DeleteFunc(env, func(kv string) bool { return kv == "GIT_LITERAL_PATHSPECS=1" })
	}
	cmd := gitCommand(ctx, bin, dir, args, env, wait)
	cmd.Stdout, cmd.Stderr = out, errb
	if len(each) > 0 {
		recs = &recordWriter{each: each[0], max: outCap, stop: cancel}
		cmd.Stdout = recs
	}
	gitLive.Lock()
	if gitLive.stopped {
		gitLive.Unlock()
		return nil, fmt.Errorf("%s: %w", name, errHookOver)
	}
	if err := cmd.Start(); err != nil {
		gitLive.Unlock()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	gitLive.procs[cmd.Process] = true
	gitLive.Unlock()
	watch := watchMemory(cmd.Process)
	if gitStarted != nil {
		gitStarted(cmd)
	}
	err = cmd.Wait()
	reaped(cmd.Process)
	watch.end()
	gitPeak(name, cmd.ProcessState)
	if ctx.Err() == nil && diedOfCancel(cmd.ProcessState) { // not the SIGTERM of the deadline or the cap
		gitCancelKill.Store(true)
	}
	if kerr := watch.killErr(cmd.ProcessState, pin, name); kerr != nil {
		return nil, kerr
	}
	switch {
	case out.overCap(), recs != nil && recs.over:
		return nil, gitSizeErr(name, outCap)
	case recs != nil && recs.err != nil:
		return nil, recs.err // the caller stopped git: not its deadline
	case err != nil && ctx.Err() != nil && pin != nil:
		return nil, strikeGit(gitTimeErr(name, false))
	case err != nil && ctx.Err() != nil:
		return nil, gitTimeErr(name, false) // a version check: a slow candidate must not stop the next one
	case err != nil:
		return nil, fmt.Errorf("%s: %w: %s", name, err, cleanStderr(errb.bytes()))
	case recs != nil && len(recs.rec) > 0:
		return nil, recs.hand(recs.rec, true)
	}
	return out.bytes(), nil
}

// recordWriter is a streamed call's stdout: it hands each NUL-ended record to each as git writes
// it. A record over max, or an error from each, stops git and drops the rest. exec's copy goroutine
// calls Write; gitExec reads the fields once Wait has returned.
type recordWriter struct {
	each func(rec []byte, cut bool) error
	max  int
	stop func()
	rec  []byte // the record so far
	over bool
	err  error
}

func (w *recordWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && !w.over && w.err == nil {
		i := bytes.IndexByte(p, 0)
		part := p
		if i >= 0 {
			part = p[:i]
		}
		if len(w.rec)+len(part) > w.max {
			w.over = true
			break
		}
		if i < 0 {
			w.rec = append(w.rec, part...)
			break
		}
		if len(w.rec) > 0 {
			part = append(w.rec, part...)
			w.rec = part[:0]
		}
		w.err = w.hand(part, false)
		p = p[i+1:]
	}
	if (w.over || w.err != nil) && w.stop != nil {
		w.stop()
		w.stop = nil
	}
	return n, nil
}

func (w *recordWriter) hand(rec []byte, cut bool) error {
	if scartestBuild && gitRecordSeam != nil {
		gitRecordSeam()
	}
	return w.each(rec, cut)
}

// gitPeak, in test builds with SCAR_TEST_GIT_PEAKS set, prints a git's resource use on stderr once
// its Wait has returned, for the tests of git's peak memory (check 9 of hands-off-p1e-budgets.md).
func gitPeak(name string, ps *os.ProcessState) {
	if scartestBuild && ps != nil && os.Getenv("SCAR_TEST_GIT_PEAKS") != "" {
		fmt.Fprintf(os.Stderr, "scartest: git peak: %s: %+v\n", name, ps.SysUsage())
	}
}

// gitLive is every git process this scar started and has not reaped, for the hook timer's kill.
// The two starts register under its lock, so no start slips in after stopGit.
var gitLive = struct {
	sync.Mutex
	stopped bool // the hook timer ended the run: no git starts
	procs   map[*os.Process]bool
}{procs: map[*os.Process]bool{}}

// errHookOver: the hook timer ended the run, so no git and no write starts. Nobody prints it:
// the timer prints its own line and exits.
var errHookOver = errors.New("the hook ran out of time (2.5 s)")

// stopGit is the hook timer's end of git: none starts from now, and each one still running is
// killed (SIGKILL by pid: git stays in scar's process group, so never the group).
func stopGit() {
	gitLive.Lock()
	defer gitLive.Unlock()
	gitLive.stopped = true
	for p := range gitLive.procs {
		p.Kill()
	}
}

// reaped drops p from gitLive once its Wait returned.
func reaped(p *os.Process) {
	gitLive.Lock()
	delete(gitLive.procs, p)
	gitLive.Unlock()
}

// gitCommand: at the deadline git gets SIGTERM, so it removes its lock files, then SIGKILL after
// wait. Git stays in scar's process group.
func gitCommand(ctx context.Context, bin, dir string, args, env []string, wait time.Duration) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = wait
	return cmd
}

// capBuffer keeps the first max bytes. Past them it calls full (if set) and drops the rest, so
// the copy keeps draining git until it stops. exec's copy goroutine writes while the batch
// reader may read, so every access holds mu.
type capBuffer struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	max  int
	over bool
	full func()
}

func (c *capBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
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

func (c *capBuffer) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.buf.Bytes())
}

func (c *capBuffer) overCap() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.over
}

// cleanStderr puts git's message on one line. It stays raw in the error: it can quote names the
// repo chose, so the message built from that error escapes it (visible).
func cleanStderr(b []byte) string {
	return strings.TrimSpace(strings.NewReplacer("\n", " ", "\t", " ", "\r", " ").Replace(string(b)))
}

// --- the batch reader's process ---

var fullObjectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// gitBatch is one long-lived `git cat-file --batch`, or `--batch-check` for sizes only. It lives
// until its deadline: 60 s, or the hook budget in a hook run.
type gitBatch struct {
	name    string // "git cat-file --batch" or "git cat-file --batch-check"
	cmd     *exec.Cmd
	ctx     context.Context
	cancel  context.CancelFunc
	in      io.WriteCloser
	out     *bufio.Reader
	errb    *capBuffer
	pin     gitRepo
	watch   *memWatch
	broken  bool // out of step with the stream; close it
	stopped bool
	killErr error // the memory guard's error, once git has stopped
	waitErr error // Wait's result, once git has stopped: how git ended
}

// startGitBatchUntil also ends at until (zero: no end of its own), so a fill's reads stop with its
// writes. opt is cat-file's option: --batch when none is given, --batch-check for sizes (size).
func startGitBatchUntil(dir string, until time.Time, opt ...string) (*gitBatch, error) {
	args := append([]string{"cat-file"}, opt...)
	if len(opt) == 0 {
		args = append(args, "--batch")
	}
	if err := gitAllowed(args); err != nil {
		return nil, err
	}
	name := "git " + strings.Join(args, " ")
	if !until.IsZero() && !time.Now().Before(until) {
		return nil, gitTimeErr(name, true)
	}
	r, err := gitRepoOf(dir)
	if err != nil {
		return nil, err
	}
	rc, err := gitRepoConfig(dir, r)
	if err != nil {
		return nil, err
	}
	if err := r.usable(); err != nil {
		return nil, err
	}
	bin, err := gitBinary()
	if err != nil {
		return nil, err
	}
	deadline, wait, err := gitDeadline(true)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", name, err)
	}
	if !until.IsZero() && until.Before(deadline) {
		deadline = until
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	b := &gitBatch{name: name, ctx: ctx, cancel: cancel, errb: &capBuffer{max: gitErrCap}, pin: r}
	b.cmd = gitCommand(ctx, bin, dir, args, gitEnviron(homeDir(), scartestBuild, &r, gitIndexPath(r), append(gitConfig(args), rc.off...)), wait)
	b.cmd.Stderr = b.errb
	if b.in, err = b.cmd.StdinPipe(); err == nil {
		var stdout io.ReadCloser
		if stdout, err = b.cmd.StdoutPipe(); err == nil {
			b.out = bufio.NewReader(stdout)
			gitLive.Lock()
			if err = errHookOver; !gitLive.stopped {
				if err = b.cmd.Start(); err == nil {
					gitLive.procs[b.cmd.Process] = true
				}
			}
			gitLive.Unlock()
		}
	}
	if err != nil {
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, strikeGit(gitTimeErr(name, true)) // the deadline passed after the check above
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	b.watch = watchMemory(b.cmd.Process)
	if gitStarted != nil {
		gitStarted(b.cmd)
	}
	return b, nil
}

// errObjectTooBig: an object over gitOutCap, which the batch reader does not read. Checks skip
// it, as they skip a binary file.
var errObjectTooBig = errors.New("too big to read")

// errObjectMissing (git answered "<id> missing") is not os.ErrNotExist, so no check takes a missing blob for a deleted file.
var errObjectMissing = errors.New("not in this clone")

// batchReadSeam is a test seam: called with each object the batch reader is asked for.
var batchReadSeam func(obj string)

// read sends one full hex object id and returns that object. One over gitOutCap is not read
// (errObjectTooBig). When the stream fails because the memory guard killed git or the deadline
// passed, it returns that error.
func (b *gitBatch) read(obj string) ([]byte, error) {
	if scartestBuild && batchReadSeam != nil {
		batchReadSeam(obj)
	}
	size, err := b.ask(obj)
	if err != nil {
		return nil, err
	}
	if size > int64(gitOutCap) {
		b.broken = true
		b.cancel() // git is writing an object nobody reads: stop it
		return nil, fmt.Errorf("%s is over %s: %w", obj, sizeText(gitOutCap), errObjectTooBig)
	}
	buf := make([]byte, size+1) // content plus the trailing newline
	if _, err := io.ReadFull(b.out, buf); err != nil {
		return nil, b.fail(obj, err)
	}
	return buf[:size], nil
}

// ask sends one full hex object id and reads git's header for it: the object's size, or
// errObjectMissing. A --batch-check process answers no more; an answer for another object puts the
// stream out of step (broken).
func (b *gitBatch) ask(obj string) (int64, error) {
	if !fullObjectID.MatchString(obj) {
		return 0, fmt.Errorf("%s: \"%s\" is not a full object id", b.name, obj)
	}
	if _, err := io.WriteString(b.in, obj+"\n"); err != nil {
		return 0, b.fail(obj, err)
	}
	header, err := b.out.ReadString('\n')
	if err != nil {
		return 0, b.fail(obj, err)
	}
	f := strings.Fields(header)
	if len(f) == 2 && f[1] == "missing" {
		if f[0] == obj {
			return 0, fmt.Errorf("cat-file: %s: %w", obj, errObjectMissing)
		}
		b.broken = true // an answer for another object: the stream is out of step
		b.cancel()
		return 0, fmt.Errorf("cat-file: %s", strings.TrimSpace(header))
	}
	if len(f) != 3 || f[0] != obj {
		b.broken = true // not obj's answer: the stream is out of step, and the bytes that follow are another object's
		b.cancel()      // nobody reads what git still writes
		return 0, fmt.Errorf("cat-file: %s", strings.TrimSpace(header))
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil || size < 0 {
		b.broken = true
		b.cancel()
		return 0, fmt.Errorf("cat-file: %s", strings.TrimSpace(header))
	}
	return size, nil
}

// fail ends a stream that is out of step, and returns the memory guard's error when it killed
// git, the deadline's when it passed, SC015 "git failed" when git ran out of memory (this
// machine's), SC012 when git found obj damaged, or else SC002 with err: git stopped on its own
// halfway through an answer (a git killed from outside), a fact about this repo.
func (b *gitBatch) fail(obj string, err error) error {
	b.broken = true
	if kerr := b.stop(); kerr != nil {
		return kerr
	}
	if errors.Is(b.ctx.Err(), context.DeadlineExceeded) {
		return strikeGit(gitTimeErr(b.name, true))
	}
	herr := &HSError{Code: "SC002", Exit: 3, Message: "git stopped halfway through a file in this repo",
		Why: visible(strings.TrimSpace(b.name + ": " + err.Error() + " " + cleanStderr(b.errb.bytes()))),
		Fix: []string{"Look for a broken object with git fsck, or try again"}}
	var ee *exec.ExitError
	if errors.As(b.waitErr, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return &gitSignalled{herr, ee}
		}
	}
	stderr := string(b.errb.bytes())
	// inflate's "out of memory" or malloc's "Out of memory" is this machine's, not the object's, whatever else git printed
	if strings.Contains(strings.ToLower(stderr), "out of memory") {
		return replayErr(errors.New(strings.TrimSpace(b.name + ": " + err.Error() + " " + cleanStderr(b.errb.bytes()))))
	}
	// a bad checksum or a cut stream, in a loose object or a pack: git's own words for an object it cannot read back
	if strings.Contains(stderr, "inflate: data stream error") || strings.Contains(stderr, "is corrupt") || strings.Contains(stderr, "unable to stream") {
		return fillMissing("a damaged git object " + obj)
	}
	return herr
}

// gitSignalled is fail's error for a git killed by a signal: errors.As finds the HSError, and a fill the exit, to tell a cancel from a broken repo.
type gitSignalled struct {
	herr *HSError
	exit *exec.ExitError
}

func (e *gitSignalled) Error() string   { return e.herr.Error() }
func (e *gitSignalled) Unwrap() []error { return []error{e.herr, e.exit} }

// stop ends git once (stdin closed, then Wait) and the memory watch with it. It returns the
// guard's error when the guard killed git; that error sticks to the repo either way.
func (b *gitBatch) stop() error {
	if !b.stopped {
		b.stopped = true
		b.in.Close()
		b.waitErr = b.cmd.Wait()
		reaped(b.cmd.Process)
		b.watch.end()
		gitPeak(b.name, b.cmd.ProcessState)
		if b.ctx.Err() == nil && diedOfCancel(b.cmd.ProcessState) { // not the SIGTERM of the deadline or an out-of-step answer
			gitCancelKill.Store(true)
		}
		b.cancel()
		b.killErr = b.watch.killErr(b.cmd.ProcessState, &b.pin, b.name)
	}
	return b.killErr
}

func (b *gitBatch) close() { b.stop() }

// --- memory guard ---

const (
	gitMemLimit = 1 << 30   // git is killed above this
	gitMemFast  = 512 << 20 // past this the watch reads every 2 ms instead of 10
)

// Test seams: production code never changes them.
var (
	gitMemRead   = procMemory
	gitMemKilled func(pid int, bytes uint64) // called when the guard kills git for memory
)

// memWatch reads one git process's memory from start until its Wait returns. Pages of files
// git maps (packs, packed-refs) are not counted: the system can drop them, and the deadline
// bounds the time.
type memWatch struct {
	stop, done chan struct{}
	memory     bool  // git was killed for using more than gitMemLimit
	readErr    error // git was killed because its memory could not be read
}

func watchMemory(p *os.Process) *memWatch {
	w := &memWatch{stop: make(chan struct{}), done: make(chan struct{})}
	go w.run(p)
	return w
}

// run kills git (SIGKILL) above the limit, and on any read error: the guard fails closed. A read
// that fails because Wait has already reaped git stays quiet, since Kill then returns
// os.ErrProcessDone. With Go 1.23 or later on Linux 5.4 or later, Go signals through a pidfd;
// otherwise the same reap race as macOS. On macOS Go cannot wait for git to become waitable without reaping it
// (os/wait_unimp.go, Go issue 13987), so a Kill that races the reap could, in a very unlikely
// case, signal a process that took git's pid since.
func (w *memWatch) run(p *os.Process) {
	defer close(w.done)
	var t *time.Timer
	for {
		n, err := gitMemRead(p.Pid)
		switch {
		case err != nil:
			if p.Kill() == nil {
				w.readErr = err
			}
			return
		case n > gitMemLimit:
			if p.Kill() == nil {
				w.memory = true
				if gitMemKilled != nil {
					gitMemKilled(p.Pid, n)
				}
			}
			return
		}
		next := 10 * time.Millisecond
		if n > gitMemFast {
			next = 2 * time.Millisecond
		}
		if t == nil {
			t = time.NewTimer(next)
			defer t.Stop()
		} else {
			t.Reset(next) // its last value was received below
		}
		select {
		case <-w.stop:
			return
		case <-t.C:
		}
	}
}

// end stops the watch; call it once Wait has returned.
func (w *memWatch) end() {
	close(w.stop)
	<-w.done
}

// killErr is the call's error when the watch killed git and git died of that SIGKILL.
func (w *memWatch) killErr(ps *os.ProcessState, pin *gitRepo, name string) error {
	if ps == nil || !w.memory && w.readErr == nil {
		return nil
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		return nil
	}
	if w.memory {
		return gitMemoryErr(pin)
	}
	return fmt.Errorf("%s: Scarcheck cannot read how much memory git uses (%v), so it stopped git", name, w.readErr)
}

var (
	memMu     sync.Mutex
	memKilled = map[string]bool{} // common dirs where the guard killed a call
	memHit    bool                // a call of this command got the memory error
)

// gitMemoryErr is the guard's error. It sticks: every later call in that repo returns it without
// starting git, and the command exits with it (main.go), whatever the caller does with it.
func gitMemoryErr(pin *gitRepo) *HSError {
	memMu.Lock()
	if pin != nil {
		memKilled[pin.common] = true
	}
	memHit = true
	memMu.Unlock()
	return memoryErr()
}

func memoryErr() *HSError {
	return &HSError{Code: "SC002", Exit: 3, Message: "git used more than 1 GB on this repo, so Scarcheck stopped it",
		Why: "A file git reads in this repo, in .git or in the work tree, made it grow past 1 GB.\nScarcheck runs no more git in this repo until the command ends.",
		Fix: []string{"Look for a huge or endless file git reads there, like a ref, info/exclude or a .gitignore"}}
}

func memoryKilledIn(common string) bool {
	memMu.Lock()
	defer memMu.Unlock()
	return memKilled[common]
}

// writesOff: the hook timer ended the run, so no write starts (stopWrites).
var writesOff atomic.Bool

// memoryStopped is the guard's error once a call of this command got it, or nil. Every write and
// remove scar makes checks it first and changes nothing then, so code that drops the error changes
// nothing before the command exits with it. Once the hook timer ended the run, it is errHookOver.
func memoryStopped() error {
	if writesOff.Load() {
		return errHookOver
	}
	memMu.Lock()
	defer memMu.Unlock()
	if !memHit {
		return nil
	}
	return memoryErr()
}

// stopWrites is the hook timer's end of writes: none starts from now, and it waits until end for
// the one in flight, as the Ctrl-C handler does with writeMu.
func stopWrites(end time.Time) {
	writesOff.Store(true)
	for !writeMu.TryLock() && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
	}
}

// takeMemoryHit returns the guard's error when a call since the last take got it, and resets.
func takeMemoryHit() *HSError {
	memMu.Lock()
	hit := memHit
	memHit = false
	memMu.Unlock()
	if !hit {
		return nil
	}
	return memoryErr()
}

// parseProcStatus reads Linux's /proc/<pid>/status (memwatch_linux.go): RssAnon plus VmSwap, in
// bytes. A kernel without RssAnon (before 4.5) gives VmRSS, less RssFile and RssShmem when it
// has them. It lives here so every build tests it. A zombie (exited, not reaped) has none: 0.
func parseProcStatus(b []byte) (uint64, error) {
	v := map[string]uint64{}
	for _, ln := range strings.Split(string(b), "\n") {
		key, val, ok := strings.Cut(ln, ":")
		if !ok {
			continue
		}
		f := strings.Fields(val)
		switch key {
		case "State":
			if len(f) > 0 && (f[0] == "Z" || f[0] == "X") {
				return 0, nil
			}
			continue
		case "RssAnon", "VmSwap", "VmRSS", "RssFile", "RssShmem":
		default:
			continue
		}
		if len(f) != 2 || f[1] != "kB" {
			return 0, fmt.Errorf("/proc status: cannot read \"%s\"", ln)
		}
		kb, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("/proc status: cannot read \"%s\"", ln)
		}
		v[key] = kb << 10
	}
	anon, ok := v["RssAnon"]
	if !ok {
		rss, ok := v["VmRSS"]
		if !ok {
			return 0, errors.New("/proc status: no RssAnon or VmRSS line")
		}
		anon = rss - min(rss, v["RssFile"]+v["RssShmem"])
	}
	return anon + v["VmSwap"], nil
}
