package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type Finding struct {
	Lesson    string   `json:"lesson"`
	Rule      string   `json:"rule"`
	Check     string   `json:"check"`
	File      string   `json:"file,omitempty"`
	Line      int      `json:"line,omitempty"`
	Column    int      `json:"column,omitempty"`
	EndLine   int      `json:"end_line,omitempty"`
	EndColumn int      `json:"end_column,omitempty"`
	Match     string   `json:"match,omitempty"`
	Message   string   `json:"message,omitempty"`
	Fix       string   `json:"fix,omitempty"`
	frame     []string // source lines around the match: line-1, line, line+1
}

type Skipped struct {
	Lesson string `json:"lesson"`
	Check  string `json:"check"`
	Reason string `json:"reason"`
}

type Allowed struct {
	Lesson string `json:"lesson"`
	File   string `json:"file,omitempty"`
	Line   int    `json:"line,omitempty"`
	Reason string `json:"reason"`
}

type checkRun struct {
	tree       Tree
	files      []string
	staged     bool
	dir        string          // where command checks run
	fill       *fill           // the fill whose wt is dir; nil outside a replay
	timeout    time.Duration   // per command check
	commands   bool            // run command checks at all
	ci         bool            // run commands of reviewed lessons even if this machine has not trusted them
	unreviewed map[string]bool // --ci: lesson files that differ from HEAD (pulled or edited)
	trusted    map[string]bool
	allowEnv   map[string]bool
	findings   []Finding
	skipped    []Skipped
	allowed    []Allowed
	cantRun    []Skipped     // a check that could not run (missing tool, timeout)
	untrusted  []Skipped     // command checks not yet trusted on this machine; Reason is the command
	readErr    error         // the first file that could not be read (errTreeRead): the run fails
	skips      []skippedFile // files the layer or the tree refused, or over the cap: skipped and counted, once each
	skipSeen   map[string]bool
	lessonsOK  int
}

var allowRe = regexp.MustCompile(`hs:allow\s+(L-\d+)\b[ \t]*([^\n]*)`)

// managedFiles hold lesson text, so content checks skip them (they would match their own rules).
var managedFiles = map[string]bool{"CLAUDE.md": true, "AGENTS.md": true, ".cursor/rules/hindsight.mdc": true,
	".clinerules/hindsight.md": true, ".clinerules": true, ".github/copilot-instructions.md": true}

func skipPath(p string) bool { return strings.HasPrefix(p, ".hindsight/") }

// run applies every code check of a lesson to the run's files.
func (cr *checkRun) run(l *Lesson) {
	if cr.allowEnv[l.ID] {
		cr.allowed = append(cr.allowed, Allowed{Lesson: l.ID, Reason: "HS_ALLOW"})
		return
	}
	cr.lessonsOK++
	for _, c := range l.codeChecks() {
		if c.Kind() == "command" && !cr.commands {
			cr.skipped = append(cr.skipped, Skipped{l.ID, "command", "pre-commit skips command checks (check.precommit_commands)"})
			continue
		}
		if c.Kind() == "command" && (!cr.ci || cr.unreviewed[l.Path]) && !cr.trusted[commandHash(c.Command)] {
			// A teammate's lesson can bring a new command in with a pull; it runs here only
			// after someone on this machine has seen it (hs learn or hs lessons verify).
			// --ci skips this only for lesson files git has unchanged at HEAD: a pull request
			// reviewed those. A lesson hs sync wrote, or an edited one, needs trust in CI too.
			cr.untrusted = append(cr.untrusted, Skipped{l.ID, "command", c.Command})
			continue
		}
		fs, err := evalCheck(c, l, cr)
		if errors.Is(err, errTreeRead) {
			if cr.readErr == nil {
				cr.readErr = err
			}
			continue
		}
		if err != nil {
			cr.cantRun = append(cr.cantRun, Skipped{l.ID, c.Kind(), err.Error()})
			continue
		}
		cr.findings = append(cr.findings, fs...)
	}
}

// errTreeRead marks a file the run could not read (a batch reader past its deadline, a broken
// stream). Skipping it would let a commit with that file pass. A file the layer refuses (a link
// out of the repo, a FIFO, one that cannot be opened) or an object over the batch reader's cap is
// skipped instead, as a binary file is, and counted.
var errTreeRead = errors.New("cannot read")

// skipReason is why a check skips a file it could not read, and false for an error that fails the run.
func skipReason(err error) (string, bool) {
	var fr *fileRefused
	switch {
	case errors.As(err, &fr):
		return fr.Reason, true
	case errors.Is(err, errObjectTooBig):
		return reasonOver(int64(gitOutCap)), true
	}
	return "", false
}

// skip counts f once, with the first reason it was skipped for.
func (cr *checkRun) skip(f, reason string) {
	if cr.skipSeen == nil {
		cr.skipSeen = map[string]bool{}
	}
	if !cr.skipSeen[f] {
		cr.skipSeen[f] = true
		cr.skips = append(cr.skips, skippedFile{f, reason})
	}
}

func evalCheck(c Check, l *Lesson, cr *checkRun) ([]Finding, error) {
	base := Finding{Lesson: l.ID, Rule: l.Rule, Check: c.Kind(), Fix: l.Fix()}
	var out []Finding
	switch c.Kind() {
	case "file-absent":
		for _, f := range cr.files {
			if !skipPath(f) && matchAny(c.FileAbsent, f) {
				fd := base
				fd.File = f
				if cr.staged {
					fd.Message = f + " is staged, and this repo must not have it"
				} else {
					fd.Message = f + " is in the repo, and this repo must not have it"
				}
				out = append(out, fd)
			}
		}
	case "grep":
		re, err := regexp.Compile(c.Grep)
		if err != nil {
			return nil, err
		}
		for _, f := range cr.files {
			if skipPath(f) || managedFiles[f] || (len(c.Paths) > 0 && !matchAny(c.Paths, f)) {
				continue
			}
			data, err := cr.tree.Read(f)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
				continue // deleted, or a folder (a submodule, a nested repo)
			}
			if reason, ok := skipReason(err); ok {
				cr.skipped = append(cr.skipped, Skipped{l.ID, c.Kind(), f + " " + reason + ", so it was not read"})
				cr.skip(f, reason)
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("%w %s: %w", errTreeRead, f, err)
			}
			if bytes.IndexByte(data, 0) >= 0 {
				continue // binary
			}
			out = append(out, grepFile(re, l, base, f, data, cr)...)
		}
	case "command":
		ok, msg, err := runCommand(c.Command, cr.dir, cr.timeout, cr.fill)
		if err != nil {
			return nil, err
		}
		if !ok {
			fd := base
			fd.Message = msg
			out = append(out, fd)
		}
	}
	return out, nil
}

func grepFile(re *regexp.Regexp, l *Lesson, base Finding, f string, data []byte, cr *checkRun) []Finding {
	var out []Finding
	src := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for i, ln := range src {
		locs := re.FindAllStringIndex(ln, -1)
		if len(locs) == 0 {
			continue
		}
		if reason, found := allowedAt(src, i, l.ID); found {
			if reason != "" {
				cr.allowed = append(cr.allowed, Allowed{Lesson: l.ID, File: f, Line: i + 1, Reason: reason})
				continue
			}
			fd := base
			fd.File, fd.Line = f, i+1
			fd.Message = "hs:allow " + l.ID + " needs a reason"
			out = append(out, fd)
			continue
		}
		for _, loc := range locs {
			fd := base
			fd.File, fd.Line, fd.EndLine = f, i+1, i+1
			fd.Column = len([]rune(ln[:loc[0]])) + 1
			fd.EndColumn = len([]rune(ln[:loc[1]])) + 1
			fd.Match = ln[loc[0]:loc[1]]
			for j := i - 1; j <= i+1; j++ {
				if j >= 0 && j < len(src) {
					fd.frame = append(fd.frame, src[j])
				} else {
					fd.frame = append(fd.frame, "\x00")
				}
			}
			out = append(out, fd)
		}
	}
	return out
}

// allowedAt finds "hs:allow <id> <reason>" on line i or the line above.
func allowedAt(src []string, i int, id string) (reason string, found bool) {
	for _, j := range []int{i, i - 1} {
		if j < 0 {
			continue
		}
		for _, m := range allowRe.FindAllStringSubmatch(src[j], -1) {
			if m[1] == id {
				r := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(m[2]), "*/->#"))
				return r, true
			}
		}
	}
	return "", false
}

// errCantRun marks a command that could not run at all, as opposed to one that failed.
var errCantRun = errors.New("could not run")

// f is the replay's fill the command runs in, or nil (hs check).
func runCommand(command, dir string, timeout time.Duration, f *fill) (ok bool, msg string, err error) {
	if f != nil && (dir != f.dir || !filepath.IsAbs(f.dir)) {
		return false, "", fmt.Errorf("%w: a replay's command runs only in its fill", errCantRun)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = commandEnv(os.Environ(), f)
	// Kill the whole process group on timeout, so a test runner's children die too.
	// shortcut: unix only (Setpgid, Kill); add a windows build file when we ship windows binaries.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if f != nil {
		deathSignal(cmd.SysProcAttr)
		lock, err := commandLock(f)
		if err != nil {
			return false, "", fillMachine("the temp folder's lock cannot be passed to the command: "+errnoText(err), "Set TMPDIR to a folder you can write to")
		}
		defer lock.Close()
		// The command holds its own shared lock: no sweep takes the fill while its process lives, hs dead or not.
		cmd.ExtraFiles = []*os.File{lock}
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	// Stdout and Stderr stay nil, so /dev/null: a buffer nothing reads held 2 GB of `yes`.
	if err := startCommand(cmd); err != nil {
		if errors.Is(err, errCancelled) {
			select {} // the signal handler removes the fills and exits 130
		}
		return false, "", fmt.Errorf("%w: %v", errCantRun, err)
	}
	err = cmd.Wait()
	endCommand(cmd)
	if cancelled() {
		select {} // killed by the cancel, not failed: nothing after a cancel is reported or saved
	}
	if ctx.Err() != nil {
		return false, "", fmt.Errorf("%w: \"%s\" ran past its %s timeout", errCantRun, command, ms(timeout))
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		// A crash fails the check (sh can exec its last command, so a crashing test is sh's own death); any other signal comes from outside, as an OOM kill or earlyoom's SIGTERM.
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			if !crashSignals[ws.Signal()] {
				return false, "", fmt.Errorf("%w: \"%s\" was stopped by a signal (%s)", errCantRun, command, ws.Signal())
			}
			return false, fmt.Sprintf("%s was killed by %s", command, ws.Signal()), nil
		}
		if ee.ExitCode() == 127 {
			return false, "", fmt.Errorf("%w: \"%s\": command not found", errCantRun, command)
		}
		return false, fmt.Sprintf("%s exited %d", command, ee.ExitCode()), nil
	}
	if err != nil {
		return false, "", fmt.Errorf("%w: %v", errCantRun, err)
	}
	return true, "", nil
}

// crashSignals are the ones a program raises on itself when it crashes, abort() included.
var crashSignals = map[syscall.Signal]bool{syscall.SIGSEGV: true, syscall.SIGBUS: true, syscall.SIGILL: true, syscall.SIGFPE: true,
	syscall.SIGTRAP: true, syscall.SIGSYS: true, syscall.SIGABRT: true}

// searchPaths name folders a program loads code from; a relative or empty entry would load the commit's.
var searchPaths = map[string]bool{"PATH": true, "PYTHONPATH": true, "NODE_PATH": true, "PERL5LIB": true, "PERLLIB": true,
	"RUBYLIB": true, "CLASSPATH": true, "GCONV_PATH": true, "XDG_CONFIG_DIRS": true, "XDG_DATA_DIRS": true, "GEM_PATH": true,
	"PYTHONHOME": true, "KUBECONFIG": true, "SSL_CERT_DIR": true, "TERMINFO_DIRS": true, "LOCPATH": true, "NLSPATH": true}

// absPaths name one file or folder a program reads config or code from; a relative one would be the commit's.
var absPaths = map[string]bool{"HOME": true, "BASH_ENV": true, "ENV": true, "ZDOTDIR": true, "PYTHONUSERBASE": true,
	"PYTHONSTARTUP": true, "TMPDIR": true, "GEM_HOME": true, "BUNDLE_GEMFILE": true, "CURL_HOME": true, "PHPRC": true,
	"AWS_CONFIG_FILE": true, "PIP_CONFIG_FILE": true, "SSL_CERT_FILE": true, "TERMINFO": true,
	"JAVA_HOME": true, "CARGO_HOME": true}

// relativeEntry starts at the current folder (".", ".venv", "./x": in a fill, the commit's) or at "~": a tool expands it from HOME, which the command may not have.
func relativeEntry(e string) bool {
	return strings.HasPrefix(e, ".") || strings.HasPrefix(e, "~")
}

// absEntries keeps the entries that start with "/".
func absEntries(es []string) []string {
	return slices.DeleteFunc(es, func(e string) bool { return !strings.HasPrefix(e, "/") })
}

// luaPath is a Lua search path without its relative templates; ";;", where Lua puts its default path, stays.
func luaPath(v string) string {
	pre, post, dflt := strings.Cut(v, ";;")
	v = strings.Join(absEntries(strings.Split(pre, ";")), ";")
	if dflt {
		v += ";;" + strings.Join(absEntries(strings.Split(post, ";")), ";")
	}
	return v
}

// commandEnv is hs's environment without GIT_* (the commit in progress); in a fill, git stops at the fill and refuses bare repos, and no loader path points into it.
func commandEnv(environ []string, f *fill) []string {
	env := []string{}
	path := false
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "GIT_"):
			continue
		case f == nil:
		case strings.HasPrefix(k, "LD_") || strings.HasPrefix(k, "DYLD_"):
			continue
		case searchPaths[k]:
			keep := absEntries(strings.Split(v, ":"))
			if len(keep) == 0 {
				continue
			}
			kv = k + "=" + strings.Join(keep, ":")
			path = path || k == "PATH"
		case k == "LUA_PATH" || k == "LUA_CPATH" || strings.HasPrefix(k, "LUA_PATH_5_") || strings.HasPrefix(k, "LUA_CPATH_5_"):
			if v = luaPath(v); v == "" {
				continue
			}
			kv = k + "=" + v
		case k == "MAKEFILES": // make splits it on blanks
			keep := absEntries(strings.Fields(v))
			if len(keep) == 0 {
				continue
			}
			kv = k + "=" + strings.Join(keep, " ")
		case absPaths[k] || strings.HasPrefix(k, "XDG_"):
			if !strings.HasPrefix(v, "/") {
				continue
			}
		case k == "NO_PROXY" || k == "no_proxy": // its entries are host suffixes, like .example.com
		default: // any other variable may name a path a tool reads, as CURL_HOME=. made curl read the commit's .curlrc; it goes whole, since cutting a value that is not a list changes what the rest means
			if slices.ContainsFunc(strings.Split(v, ":"), relativeEntry) {
				continue
			}
		}
		env = append(env, kv)
	}
	if f != nil {
		if !path {
			env = append(env, "PATH=/usr/bin:/bin") // sh's own default for an unset PATH can end in "."
		}
		env = append(env, "GIT_CEILING_DIRECTORIES="+f.tmp+":"+filepath.Dir(f.tmp),
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.bareRepository", "GIT_CONFIG_VALUE_0=explicit")
	}
	return env
}

// --- hs check ---

// skipUnsetFlag is hs check --staged --skip-unset (section 7 of docs/specs/workspace.md): a repo
// with no home skips its checks with one line instead of HS003. Only its name so far: cmdCheck
// does not take it yet, so it is still an unknown flag.
const skipUnsetFlag = "skip-unset"

func cmdCheck(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"staged": false, "all": false, "base": true, "lesson": true,
		"ci": false, "format": true, "timeout": true, "fix": false, "allow-skip": false})
	if perr != nil {
		return nil, perr
	}
	if f.has("fix") {
		return nil, notBuilt("hs check --fix")
	}
	format := f.str("format", "text")
	switch format {
	case "text", "json", "github":
	case "sarif", "junit":
		return nil, notBuilt("hs check --format " + format)
	default:
		return nil, usageErr("Unknown format "+visible(format), "Formats: text, json, github")
	}
	if format == "json" {
		g.ui.json = true
	}
	ci := f.has("ci") || g.ui.ci
	r, herr := openRepo(g.dir)
	if herr != nil {
		return nil, herr
	}
	if f.has("staged") {
		if herr := stagedIndexErr(r.Root); herr != nil {
			return nil, herr
		}
	}
	lessons, err := r.loadLessons()
	if err != nil {
		return nil, lessonErr(err)
	}
	start := time.Now()

	cr := &checkRun{dir: r.Root, allowEnv: map[string]bool{}, commands: true, ci: f.has("ci"), trusted: r.trustedCommands()}
	if cr.ci {
		cr.unreviewed = unreviewedLessons(r, lessons)
	}
	cr.timeout = time.Duration(r.Cfg.Check.TimeoutMS) * time.Millisecond
	if t := f.str("timeout", ""); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil || n <= 0 {
			return nil, usageErr("--timeout needs milliseconds, like 3000", "")
		}
		cr.timeout = time.Duration(n) * time.Millisecond
	}
	allowVar := os.Getenv("HS_ALLOW")
	if allowVar != "" && inAgentShell() && !r.Cfg.Guards.AgentAllow {
		// A script the agent wrote can set HS_ALLOW where the pre-tool-use hook cannot see it.
		r.logEvent(Event{Type: "refused", Source: "check", Detail: "HS_ALLOW in an agent shell"})
		g.ui.Warn("HS_ALLOW is ignored in an agent's shell", "Ask the user; they can reply: hs:allow <id> <reason>")
		allowVar = ""
	}
	for _, id := range strings.Split(allowVar, ",") {
		if id = strings.ToUpper(strings.TrimSpace(id)); id != "" {
			cr.allowEnv[id] = true
		}
	}

	scope, scopeWord := "changed", "changed files"
	var files []string
	missing := "" // --staged: the first file read whose object is not in this clone
	switch {
	case f.has("staged"):
		scope, scopeWord = "staged", "staged files"
		cr.staged = true
		cr.commands = r.Cfg.Check.PrecommitCommands || ci
		var out string
		if hasHead(r.Root) {
			out, err = git(r.Root, "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR")
		} else {
			out, err = git(r.Root, "ls-files", "-z")
		}
		if err != nil {
			return nil, gitListErr(err)
		}
		files = zsplit(out)
		only := map[string]bool{}
		for _, p := range files {
			only[p] = true
		}
		t, err := indexTree(r.Root, only)
		if err != nil {
			return nil, gitListErr(err)
		}
		defer t.Close()
		cr.tree = missingTree{t, &missing}
	case f.has("all"):
		scope, scopeWord = "all", "files"
		out, err := git(r.Root, "ls-files", "-z")
		if err != nil {
			return nil, gitListErr(err)
		}
		files = zsplit(out)
	case f.str("base", "") != "":
		ref := f.str("base", "")
		scope, scopeWord = "base", "changed files"
		if _, herr := resolveCommit(r.Root, ref); herr != nil {
			herr.Message = "Cannot find " + visible(ref) + " in this clone"
			if s, _ := git(r.Root, "rev-parse", "--is-shallow-repository"); s == "true" {
				herr.Why = "The checkout is shallow, so Hindsight cannot work out\nwhich files this change touched."
				herr.Fix = []string{"Set fetch-depth: 0 on actions/checkout, or run hs check --ci --all"}
			}
			return nil, herr
		}
		mb, err := git(r.Root, "merge-base", ref, "HEAD")
		if err != nil {
			why := visible(err.Error())
			if herr := (*HSError)(nil); errors.As(err, &herr) {
				why = herr.Message // the runner's own error, built escaped
			}
			return nil, &HSError{Code: "HS012", Exit: 2, Message: "No merge base with " + visible(ref), Why: why,
				Fix: []string{"git fetch, or run hs check --all"}}
		}
		out, err := git(r.Root, "diff", "--name-only", "-z", "--diff-filter=ACMR", mb)
		if err != nil {
			return nil, gitListErr(err)
		}
		files = zsplit(out)
	default:
		var out string
		if len(f.pos) > 0 || !hasHead(r.Root) {
			out, err = git(r.Root, "ls-files", "-z")
		} else {
			out, err = git(r.Root, "diff", "--name-only", "-z", "--diff-filter=ACMR", "HEAD")
		}
		if err != nil {
			return nil, gitListErr(err)
		}
		files = zsplit(out)
		untracked, err := git(r.Root, "ls-files", "-z", "--others", "--exclude-standard")
		if err != nil {
			return nil, gitListErr(err)
		}
		files = append(files, zsplit(untracked)...)
		if len(f.pos) > 0 {
			scope, scopeWord = "paths", "files"
		}
	}
	if len(f.pos) > 0 {
		files = underPaths(r.Root, g.dir, files, f.pos)
	}
	if cr.tree == nil {
		cr.tree = workTree{root: r.Root}
	}
	cr.files = files

	only := map[string]bool{}
	for _, id := range f.list("lesson") {
		l, herr := findLesson(lessons, id, r)
		if herr != nil {
			return nil, herr
		}
		only[l.ID] = true
	}
	stop := func() {}
	if scope == "all" && len(files) > 200 {
		stop = g.ui.Spinner(fmt.Sprintf("Checking %s files against %s lessons", thousands(len(files)), thousands(len(lessons))))
	}
	for _, l := range lessons {
		if len(only) > 0 && !only[l.ID] {
			continue
		}
		if l.State != "verified" && l.State != "stale" {
			continue
		}
		if trig := l.fileTriggers(); scope != "all" && len(trig) > 0 && !anyMatch(trig, files) {
			continue
		}
		cr.run(l)
	}
	stop()
	if cr.readErr != nil {
		if missing != "" && errors.Is(cr.readErr, errObjectMissing) {
			return nil, stagedMissing(visible(missing))
		}
		return nil, internalErr(cr.readErr)
	}
	// In CI a counted skip fails the check, unless --allow-skip: a file nobody read must not pass.
	var skipErr *HSError
	var summaryNotes []string
	if len(cr.skips) > 0 {
		line := skipLine(cr.skips)
		if ci && !f.has("allow-skip") {
			skipErr = &HSError{Code: "HS016", Exit: 1, Message: plural(len(cr.skips), "file", "files") + " could not be checked", Why: line,
				Fix: []string{"Make them regular files inside the repo, or allow skips: --allow-skip"}}
			summaryNotes = append(summaryNotes, "Failed: "+line)
		} else {
			g.ui.Warn(line, "")
			summaryNotes = append(summaryNotes, line)
		}
	}
	elapsed := time.Since(start)
	if cr.staged {
		for _, fd := range cr.findings {
			r.logEvent(Event{Type: "caught", Lesson: fd.Lesson, Source: "pre-commit", Detail: fd.File})
		}
	}
	for _, a := range cr.allowed {
		if a.Reason == "HS_ALLOW" {
			r.logEvent(Event{Type: "allowed", Lesson: a.Lesson, Source: "check", Detail: "HS_ALLOW"})
		}
	}

	data := map[string]any{"scope": scope, "lessons_checked": cr.lessonsOK, "files_checked": len(files),
		"duration_ms": elapsed.Milliseconds(), "repeats": nonNil(cr.findings), "skipped": nonNil(append(cr.skipped, cr.cantRun...)),
		"allowed": nonNil(cr.allowed), "skipped_files": nonNil(cr.skips)}

	for _, s := range cr.untrusted {
		fix := "Read it, then run it once: hs lessons verify " + s.Lesson
		if ci {
			fix = "Review the lesson in a pull request and commit it: --ci runs only lessons committed at HEAD"
		}
		g.ui.Warn(s.Lesson+" has a command check this machine has not run before, so it was skipped", "Command: "+visibleSource(s.Reason)+"\n"+fix)
	}
	data["untrusted"] = nonNil(cr.untrusted)

	// Annotations go with text output only; --format json keeps stdout one JSON document.
	github := format == "github" || (format == "text" && !g.ui.json && ci && os.Getenv("GITHUB_ACTIONS") == "true")
	if github {
		for _, fd := range cr.findings {
			fmt.Fprintln(g.ui.out, annotation(fd))
		}
	}
	if format != "github" {
		printFindings(g.ui, cr.findings)
	}

	var herr2 *HSError
	if len(cr.cantRun) > 0 {
		c := cr.cantRun[0]
		e := &HSError{Code: "HS015", Exit: 1, Message: c.Lesson + " could not run its " + c.Check + " check",
			Why: visibleSource(strings.TrimPrefix(c.Reason, errCantRun.Error()+": ")),
			Fix: []string{"Install the tool or raise check.timeout_ms in .hindsight/config.toml"}}
		if ci && !f.has("allow-skip") {
			e.Why += "\nIn CI a check that cannot run counts as a failure."
			e.Fix = append(e.Fix, "or allow skips: --allow-skip")
			herr2 = e
			summaryNotes = append(summaryNotes, "Failed: "+e.Message)
		} else {
			g.ui.Warn(e.Message, e.Why)
			summaryNotes = append(summaryNotes, e.Message)
		}
	}
	if ci {
		writeStepSummary(cr.findings, stats0(cr, files, scopeWord, start), summaryNotes...)
	}
	stats := stats0(cr, files, scopeWord, start)
	if len(cr.findings) > 0 {
		nfiles := map[string]bool{}
		grep := false
		for _, fd := range cr.findings {
			nfiles[fd.File] = true
			grep = grep || fd.Check == "grep"
		}
		where := " in " + plural(len(nfiles), "file", "files")
		if cr.staged && os.Getenv("GIT_INDEX_FILE") != "" {
			where = " · commit stopped" // running inside git commit
		}
		g.ui.Result("%s%s · %s", plural(len(cr.findings), "repeat", "repeats"), where, stats)
		if grep && os.Getenv("GIT_INDEX_FILE") != "" {
			g.ui.Hint("Fix it and commit again, or allow this line: // hs:allow %s <reason>", firstGrep(cr.findings))
		} else if grep {
			g.ui.Hint("Meant it? Put // hs:allow %s <reason> on the line above", firstGrep(cr.findings))
		}
	}
	if herr2 != nil {
		if skipErr != nil {
			g.ui.Warn(skipErr.Why, "") // one error: the check that could not run comes first
		}
		return data, herr2
	}
	if skipErr != nil {
		return data, skipErr
	}
	if len(cr.findings) > 0 {
		return data, &HSError{Exit: 1, Code: "", Message: ""}
	}
	if !g.ui.quiet {
		g.ui.Out("%s No repeats · %s", g.ui.sym("✓"), stats)
	}
	return data, nil
}

func stats0(cr *checkRun, files []string, scopeWord string, start time.Time) string {
	return fmt.Sprintf("%s · %s · %s", plural(cr.lessonsOK, "lesson", "lessons"), plural(len(files), strings.TrimSuffix(scopeWord, "s"), scopeWord), ms(time.Since(start)))
}

// stagedMissing is HS012 for hs check --staged: an object a staged file needs is not in this clone,
// as fillMissing is for a replay. path is escaped.
func stagedMissing(path string) *HSError {
	return &HSError{Code: "HS012", Exit: 2, Message: "A staged file is not in this clone: " + path,
		Why: "hs check --staged reads staged files from git's objects, and one this file needs is missing\n(a damaged clone or index).",
		Fix: []string{"Stage the file again with git add, or re-clone the repo from a source you trust"}}
}

// gitListErr is a failed listing call of hs check. git's exit 128 is its fatal error about the
// repo (a damaged index, a tree it cannot read), so it is HS002 with git's message, not a crash.
func gitListErr(err error) *HSError {
	if exitCode(err) != 128 {
		return internalErr(err)
	}
	var ee *exec.ExitError
	errors.As(err, &ee)
	_, msg, _ := strings.Cut(err.Error(), ee.Error()+": ")
	if strings.Contains(msg, "index") {
		return &HSError{Code: "HS002", Exit: 3, Message: "git cannot read this repo's index", Why: "git says: " + visible(msg),
			Fix: []string{"Delete the index (.git/index in a plain clone), then run git reset: your files stay, staged changes become unstaged"}}
	}
	return &HSError{Code: "HS002", Exit: 3, Message: "git cannot list this repo's files", Why: "git says: " + visible(msg),
		Fix: []string{"Run git fsck to find what is damaged, or re-clone the repo from a source you trust"}}
}

// mdEscape keeps text from the repo (a file name, a rule) plain in the step summary's markdown:
// no link, image, HTML, emphasis, math or table cell of its own, and one line.
var mdEscape = strings.NewReplacer("\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "~", "\\~", "[", "\\[", "]", "\\]",
	"<", "\\<", ">", "\\>", "&", "\\&", "|", "\\|", "$", "\\$", "!", "\\!", "@", "\\@", "\n", " ", "\r", " ")

// writeStepSummary appends a table to $GITHUB_STEP_SUMMARY when GitHub Actions provides one,
// unless a memory stop came first. notes follow it, one line each: the skip line and a check that
// could not run, so a job they failed does not read as a clean one.
func writeStepSummary(fs []Finding, stats string, notes ...string) {
	p := os.Getenv("GITHUB_STEP_SUMMARY")
	if p == "" || memoryStopped() != nil {
		return
	}
	var b strings.Builder
	b.WriteString("### Hindsight\n\n")
	if len(fs) == 0 {
		b.WriteString("No repeats · " + stats + "\n")
	} else {
		fmt.Fprintf(&b, "%s · %s\n\n| Lesson | Where | Rule |\n|---|---|---|\n", plural(len(fs), "repeat", "repeats"), stats)
		for _, f := range fs {
			where := f.File
			if f.Line > 0 {
				where += ":" + strconv.Itoa(f.Line)
			}
			fmt.Fprintf(&b, "| %s | %s | %s |\n", mdEscape.Replace(f.Lesson), mdEscape.Replace(where), mdEscape.Replace(f.Rule))
		}
	}
	for _, n := range notes {
		b.WriteString("\n" + mdEscape.Replace(n) + "\n")
	}
	appendOutside(p, []byte(b.String())) // a FIFO, a link or a folder there gets nothing
}

// skipCauses name a skip's reason in the skip line; any other reason drops its leading "is ".
var skipCauses = map[string]string{reasonNotRegular: "not a regular file", reasonAbsLink: "an absolute link",
	reasonLeaves: "a link out of the repo", reasonBadLink: "a link hs cannot read", reasonGit: "into the repo's git folder",
	reasonHS: "a link into .hindsight", reasonTooMany: "too many parts or links"}

func skipCause(reason string) string {
	if c, ok := skipCauses[reason]; ok {
		return c
	}
	return strings.TrimPrefix(reason, "is ")
}

// skipLine is the one line for the files a check skipped: how many, their causes, and the first 5.
func skipLine(skips []skippedFile) string {
	var causes, names []string
	for _, s := range skips {
		if c := skipCause(s.Reason); !slices.Contains(causes, c) {
			causes = append(causes, c)
		}
		if len(names) < 5 {
			names = append(names, visible(s.Path))
		}
	}
	line := plural(len(skips), "file", "files") + " skipped (" + strings.Join(causes, ", ") + "): " + strings.Join(names, ", ")
	if len(skips) > 5 {
		line += fmt.Sprintf(" and %d more", len(skips)-5)
	}
	return line
}

// warnSkippedFile is hs learn's and hs lessons verify's line for a file a replay's check did not read.
func warnSkippedFile(u *UI, s skippedFile) {
	why := "Hindsight reads only regular files inside the repo, links followed inside it; this one was skipped."
	if strings.HasPrefix(s.Reason, "is over ") {
		why = "Hindsight reads files up to " + sizeText(gitOutCap) + "; a bigger one is skipped, like a binary file."
	}
	u.Warn(visible(s.Path)+" was not checked: it "+visible(s.Reason), why)
}

// warnTrust says when a trust record could not be written, so the next check's
// "has not run before" is not a surprise.
func warnTrust(u *UI, id string, err error) {
	if err == nil {
		return
	}
	fix := "Then run hs lessons verify " + id
	var fr *fileRefused
	if errors.As(err, &fr) && fr.Reason == reasonHSLink {
		// Rel is the part that is the link (.hindsight/state), not the file asked for: deleting
		// that file would delete the link's target.
		fix = "Delete the link " + visible(fr.Rel) + ", then run hs lessons verify " + id
	}
	u.Warn("This machine could not record that you trust the command", visible(err.Error())+"\n"+fix)
}

// unreviewedLessons lists lesson files that are untracked, ignored or differ from HEAD.
// If git cannot tell, every lesson of ls, the ones the check loaded, counts as unreviewed.
func unreviewedLessons(r *Repo, ls []*Lesson) map[string]bool {
	m := map[string]bool{}
	// --ignored too: a team that keeps lessons out of git gets every lesson from hs sync,
	// and git status lists those files only with it ("!! path").
	out, err := git(r.Root, "status", "--porcelain", "-z", "--untracked-files=all", "--ignored", "--no-renames", "--", ".hindsight/lessons")
	if err != nil || !hasHead(r.Root) {
		for _, l := range ls {
			m[l.Path] = true
		}
		return m
	}
	for _, e := range zsplit(out) {
		if len(e) > 3 {
			m[filepath.Join(r.Root, e[3:])] = true
		}
	}
	return m
}

// --- trust on first use for command checks: .hindsight/state/trusted.jsonl, local only ---

// commandHash is keyed by this user's allow key: a trusted.jsonl from git, or a line an
// agent appended without the key, trusts nothing. "" (no key) trusts nothing either.
func commandHash(cmd string) string {
	key := allowKey()
	if key == nil {
		return ""
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(cmd))
	return hex.EncodeToString(m.Sum(nil))
}

type trustRecord struct {
	SHA256 string `json:"sha256"`
}

func (r *Repo) trustedCommands() map[string]bool {
	m := map[string]bool{}
	readJSONL(r, ".hindsight/state/trusted.jsonl", func(t trustRecord) {
		if t.SHA256 != "" {
			m[t.SHA256] = true
		}
	})
	return m
}

// trust records the command checks among checks as seen and run by this user.
func (r *Repo) trust(checks []Check) error {
	have := r.trustedCommands()
	for _, c := range checks {
		if h := commandHash(c.Command); c.Kind() == "command" && h != "" && !have[h] {
			if err := appendJSONL(r, ".hindsight/state/trusted.jsonl", trustRecord{h}); err != nil {
				return err
			}
			have[h] = true
		}
	}
	return nil
}

func firstGrep(fs []Finding) string {
	for _, f := range fs {
		if f.Check == "grep" {
			return f.Lesson
		}
	}
	return ""
}

func anyMatch(globs, files []string) bool {
	for _, f := range files {
		if matchAny(globs, f) {
			return true
		}
	}
	return false
}

// underPaths keeps files inside the given paths (relative to where hs was started).
func underPaths(root, cwd string, files, paths []string) []string {
	var prefixes []string
	for _, p := range paths {
		abs := p
		if !filepath.IsAbs(p) {
			abs = filepath.Join(cwd, p)
		}
		rel := filepath.ToSlash(relTo(root, abs))
		prefixes = append(prefixes, strings.TrimSuffix(rel, "/"))
	}
	var out []string
	for _, f := range files {
		for _, p := range prefixes {
			if p == "." || f == p || strings.HasPrefix(f, p+"/") {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func annotation(fd Finding) string {
	esc := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	escProp := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
	props := []string{}
	if fd.File != "" {
		props = append(props, "file="+escProp.Replace(fd.File))
	}
	if fd.Line > 0 {
		props = append(props, fmt.Sprintf("line=%d", fd.Line))
	}
	if fd.Column > 0 {
		props = append(props, fmt.Sprintf("col=%d,endColumn=%d", fd.Column, fd.EndColumn))
	}
	props = append(props, "title="+escProp.Replace("Hindsight "+fd.Lesson))
	msg := fd.Rule
	if fd.Fix != "" {
		msg += " Fix: " + fd.Fix
	}
	return "::error " + strings.Join(props, ",") + "::" + esc.Replace(msg)
}

// printFindings writes repeats grouped by lesson, on stdout.
func printFindings(u *UI, fs []Finding) {
	var order []string
	by := map[string][]Finding{}
	for _, f := range fs {
		if _, ok := by[f.Lesson]; !ok {
			order = append(order, f.Lesson)
		}
		by[f.Lesson] = append(by[f.Lesson], f)
	}
	// File names, source lines and lesson text come from the repo: shown with escapes.
	for _, id := range order {
		group := by[id]
		u.Result("%s %s  %s", u.sym("✗"), u.bold(visible(id)), visibleSource(group[0].Rule))
		for _, f := range group {
			if f.Line > 0 {
				loc := fmt.Sprintf("%s:%d", visible(f.File), f.Line)
				if f.Column > 0 {
					loc += fmt.Sprintf(":%d", f.Column)
				}
				u.Result("  %s", loc)
			}
			if f.Message != "" {
				u.Result("  %s", visible(f.Message))
			}
			for k, src := range f.frame {
				if src == "\x00" {
					continue
				}
				n := f.Line - 1 + k
				// A CRLF file's \r and the BOM that starts a file are not shown.
				ln := strings.TrimSuffix(src, "\r")
				cut := 0
				if n == 1 && strings.HasPrefix(ln, "\ufeff") {
					ln, cut = ln[len("\ufeff"):], len("\ufeff")
				}
				u.Result("  %5d │ %s", n, visibleSource(ln))
				if k == 1 {
					// The caret sits under the match as shown, escapes included.
					from := min(max(byteAt(src, f.Column-1)-cut, 0), len(ln))
					to := min(max(byteAt(src, f.EndColumn-1)-cut, from), len(ln))
					pad := utf8.RuneCountInString(visibleSource(ln[:from]))
					width := utf8.RuneCountInString(visibleSource(ln[from:to]))
					u.Result("        │ %s%s", strings.Repeat(" ", pad), u.paint(roleFail, strings.Repeat("^", max(1, width))))
				}
			}
		}
		if group[0].Fix != "" {
			u.Result("  %s   %s", u.dim("fix"), u.code(visibleSource(group[0].Fix)))
		}
		u.Result("")
	}
}

// byteAt is the byte offset of character n in s, a byte that is not UTF-8 counted as one
// character, as grepFile counts columns.
func byteAt(s string, n int) int {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return i
}

// inAgentShell is true under an agent's shell tool: Claude Code sets CLAUDE_CODE_CHILD_SESSION=1
// (not in IDE terminals, so a person there keeps HS_ALLOW) and Codex sets CODEX_THREAD_ID.
// shortcut: env markers an agent's script can clear (env -i); upgrade if agents start doing that.
func inAgentShell() bool {
	return os.Getenv("CLAUDE_CODE_CHILD_SESSION") == "1" || os.Getenv("CODEX_THREAD_ID") != ""
}
