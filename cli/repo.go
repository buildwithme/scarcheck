package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/bits"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

type Config struct {
	Version int    `toml:"version"`
	Repo    string `toml:"repo"`
	Compile struct {
		Targets []string `toml:"targets"`
		Budget  int      `toml:"budget"`
	} `toml:"compile"`
	Check struct {
		TimeoutMS         int  `toml:"timeout_ms"`
		PrecommitCommands bool `toml:"precommit_commands"`
	} `toml:"check"`
	Hooks struct {
		Suggest string `toml:"suggest"`
	} `toml:"hooks"`
	Guards struct {
		Fail       string `toml:"fail"`
		AgentAllow bool   `toml:"agent_allow"`
	} `toml:"guards"`
}

func defaultConfig() Config {
	var c Config
	c.Version = 1
	c.Compile.Budget = 1500
	c.Check.TimeoutMS = 3000
	c.Hooks.Suggest = "on"
	c.Guards.Fail = "open"
	return c
}

// Repo is a git work tree with a .scarcheck folder. Root is the work tree: every git call and every
// checked file uses it. Home is the folder that holds .scarcheck/: Root, unless a linked worktree
// borrows its main checkout's (section 1 of docs/specs/workspace.md).
type Repo struct {
	Root string
	Home string
	Cfg  Config
}

// home is the folder that holds .scarcheck/: Home, or Root for a Repo made without one.
func (r *Repo) home() string {
	if r.Home != "" {
		return r.Home
	}
	return r.Root
}

func (r *Repo) dir(parts ...string) string {
	return filepath.Join(append([]string{r.home(), ".scarcheck"}, parts...)...)
}

// git runs one call through the runner (gitx.go) and trims the trailing newlines.
func git(dir string, args ...string) (string, error) {
	out, err := runGit(dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\n"), nil
}

func gitRoot(dir string) (string, error) {
	r, err := gitRepoOf(dir)
	return r.top, err
}

func errNotGit(dir string) *HSError {
	return &HSError{Code: "SC002", Exit: 3, Message: visible(tilde(dir)) + " is not inside a git repository",
		Why: "Scarcheck keeps lessons next to your code and checks them against\ngit history, so it needs a repository.",
		Fix: []string{"git init first, or run it inside a repo, or pass -C <dir>"}}
}

// repoRoot finds the git root. Only a folder outside any repo is "not inside a git repository";
// any other failure names its cause.
func repoRoot(dir string) (string, *HSError) {
	root, err := gitRoot(dir)
	var herr *HSError
	switch {
	case errors.As(err, &herr):
		return "", herr // no usable git, a repo scar does not read, a git it stopped
	case errors.Is(err, errOutsideRepo):
		return "", errNotGit(dir)
	case err != nil:
		return "", refuseRepo(err.Error())
	}
	return root, nil
}

// openRepo finds the work tree that holds dir and its Scarcheck home (section 1 of
// docs/specs/workspace.md), runs piece 1b's check there, and loads the home's config. A folder in
// no set-up repo starts no git process.
func openRepo(dir string) (*Repo, *HSError) {
	h, err := findHome(dir)
	if err != nil {
		return nil, refusalErr("SC030", "", err)
	}
	switch {
	case h.tree == "":
		return nil, rootFix(errNotGit(dir), dir)
	case h.way == noHome:
		return nil, rootFix(notSetUp(h.tree), dir)
	}
	if h.way == outerHome {
		r, tracked, herr := openOuter(h, []string{h.path})
		if herr == nil && !tracked[h.path] {
			herr = rootFix(notSetUp(h.tree), dir)
		}
		return r, herr
	}
	// The walk from dir finds the same top unless a .git that step 1 walks past is on the way;
	// then the check runs at the work tree itself.
	root, herr := repoRoot(dir)
	if herr != nil || !sameFile(root, h.tree) {
		if root, herr = repoRoot(h.tree); herr != nil {
			return nil, herr
		}
	}
	home := root
	if h.way == borrowedHome {
		if err := (&Repo{Root: root}).checkBorrowed(h); err != nil {
			return nil, refusalErr("SC002", "", err)
		}
		home = h.home
	}
	return loadRepo(h, root, home, dir)
}

// openOuter is step 2 for paths whose step 1 gave the outer candidate h, all in h's work tree T:
// one ls-files call in the outer work tree for all of them. Nothing runs in T, which an agent
// may have planted (a gitdir: file naming the outer .git, a link to another repo's .git,
// objects/info/alternates) for piece 1b to refuse, which would take the files the outer index
// tracks out of its lessons. tracked holds the paths the outer index tracks; r is the outer repo,
// nil when it tracks none of them.
func openOuter(h pathHome, paths []string) (r *Repo, tracked map[string]bool, herr *HSError) {
	root, herr := repoRoot(h.home)
	if herr != nil {
		return nil, nil, herr
	}
	// ponytail: one call for all the paths; a list past the argument limit fails as SC002.
	args := []string{"ls-files", "-z", "--"}
	for _, p := range paths {
		args = append(args, filepath.ToSlash(relTo(root, p)))
	}
	out, err := git(root, args...)
	if herr := gitHSError(err); herr != nil {
		return nil, nil, herr
	}
	tracked = map[string]bool{}
	keys := make([]string, len(paths))
	for i, a := range args[3:] {
		keys[i] = formKey(a)
	}
	// An entry answers the path it is, or a folder path above it, as a pathspec matches.
	for _, e := range zsplit(out) {
		k := formKey(e)
		for i, p := range paths {
			if k == keys[i] || strings.HasPrefix(k, keys[i]+"/") {
				tracked[p] = true
			}
		}
	}
	if len(tracked) == 0 {
		return nil, tracked, nil
	}
	r, herr = loadRepo(h, root, root, h.path)
	return r, tracked, herr
}

// formKey is a path for matching what ls-files prints to the paths it was asked about in either
// Unicode form: core.precomposeunicode has git take an NFD argument as its NFC name, which it
// prints. With no Unicode tables in Go's standard library, each run of non-ASCII runes, and of
// the ASCII ones a combining mark follows (the bases NFC joins to it), reads as one U+FFFD, the
// same for both forms. "/" never joins a run. ponytail: names that differ only inside such a run
// match too, so a path can be judged by the lessons of an entry the batch printed for another
// path; that judges more, the safe side.
func formKey(p string) string {
	b := make([]byte, 0, len(p))
	run := false
	for i := 0; i < len(p); {
		r, n := utf8.DecodeRuneInString(p[i:])
		next, _ := utf8.DecodeRuneInString(p[i+n:])
		switch {
		case r >= utf8.RuneSelf || r != '/' && unicode.Is(unicode.M, next):
			if !run {
				b = utf8.AppendRune(b, utf8.RuneError)
			}
			run = true
		default:
			b = append(b, byte(r))
			run = false
		}
		i += n
	}
	return string(b)
}

// loadRepo is the Repo of the work tree root whose checks passed, with the config of home, the
// folder that holds .scarcheck/. dir is the folder asked about, for the error's Fix lines.
func loadRepo(h pathHome, root, home, dir string) (*Repo, *HSError) {
	r := &Repo{Root: root, Home: home, Cfg: defaultConfig()}
	d, err := r.homeFiles()
	if err != nil {
		return nil, refusalErr("SC030", ".scarcheck/config.toml", err)
	}
	agentAllow := false
	var shared []byte // config.toml as read
	for _, f := range []string{"config.toml", "config.local.toml"} {
		if f == "config.local.toml" {
			agentAllow = r.Cfg.Guards.AgentAllow
		}
		b, err := d.readIn(".scarcheck/"+f, 256<<10, noLinks)
		switch {
		case f == "config.toml" && errors.Is(err, fs.ErrNotExist):
			return nil, rootFix(notSetUp(home), dir)
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, refusalErr("SC030", "", err)
		case f == "config.toml":
			shared = b
		}
		// Decoding the local file over the shared one overrides only the keys it sets.
		if herr := decodeConfig(f, b, &r.Cfg); herr != nil {
			return nil, herr
		}
	}
	// agent_allow is a team decision: only the committed file, where a change shows in review, sets
	// it. An untracked config.local.toml (which an agent could write) cannot turn it on, nor can a
	// config.toml git does not track at HEAD or that differs from HEAD, nor a borrowed home's.
	r.Cfg.Guards.AgentAllow = agentAllow && h.way != borrowedHome && configAtHead(r.Root, shared)
	if h.way == borrowedHome {
		warnUnusedHome(h)
	}
	return r, nil
}

// notSetUp is SC003 for the work tree root.
func notSetUp(root string) *HSError {
	return &HSError{Code: "SC003", Exit: 3, Message: "This repo is not set up for Scarcheck",
		Why: "There is no .scarcheck/ in " + visible(tilde(root)) + ".",
		Fix: []string{"scar init, or -C <dir> to a repo that is set up"}}
}

// gitHSError is a runner error as the command's error: the runner's own HSError, or SC002 naming it.
func gitHSError(err error) *HSError {
	var herr *HSError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &herr):
		return herr
	}
	return refuseRepo(err.Error())
}

// configAtHead: b, the config.toml read, is byte for byte the file git tracks at HEAD in the work
// tree root, read from the object database. A diff would not do: it trusts the index's
// assume-unchanged and skip-worktree bits, which an agent can set to hide its edit. A git call
// that fails says no.
func configAtHead(root string, b []byte) bool {
	const cfg = ".scarcheck/config.toml"
	out, err := git(root, "ls-tree", "-z", "-l", "HEAD", "--", cfg)
	recs := zsplit(out)
	if err != nil || len(recs) != 1 {
		return false
	}
	meta, p, _ := strings.Cut(recs[0], "\t")
	f := strings.Fields(meta) // "<mode> blob <id> <size>"
	if p != cfg || len(f) != 4 || f[0] == "120000" || f[1] != "blob" || f[3] != strconv.Itoa(len(b)) {
		return false
	}
	t := &objTree{root: root, blobs: map[string]string{cfg: f[2]}}
	defer t.Close()
	head, err := t.object(cfg)
	return err == nil && bytes.Equal(head, b)
}

// typedLine is the typed command line without a typed -C, and typedWarn warns as UI.Warn does;
// run() sets both for a typed command and leaves them nil in a hook. The error at a folder with
// no home builds its Fix lines from typedLine; typedWarn says what openRepo finds once per process.
var (
	typedLine []string
	typedWarn func(headline, why string)
)

var (
	unusedMu     sync.Mutex
	unusedWarned = map[string]bool{}
)

// warnUnusedHome warns a typed command once per worktree that its own .scarcheck, tracked or not,
// is not used: nothing written or committed in a worktree replaces its main checkout's lessons.
func warnUnusedHome(h pathHome) {
	if typedWarn == nil {
		return
	}
	if _, err := statOutside(sub(h.tree, ".scarcheck")); errors.Is(err, fs.ErrNotExist) {
		return
	}
	unusedMu.Lock()
	seen := unusedWarned[h.tree]
	unusedWarned[h.tree] = true
	unusedMu.Unlock()
	if !seen {
		typedWarn(visible(tilde(h.tree))+"/.scarcheck is not used: this worktree uses "+visible(tilde(h.home))+"/.scarcheck",
			"A worktree uses its main checkout's lessons and config; change them there.")
	}
}

// rootMax is how many set-up repos the error at a folder with no home lists in its Fix.
const rootMax = 5

// rootFix gives the error at a folder with no home (SC003, or SC002 outside git) a Fix that lists
// up to 5 set-up repos below dir, one scar -C line each, then how many more; the code and exit stay.
// With no typed line (a hook), under --staged, or with no set-up repo below, no Fix changes, and
// under --staged no scan runs.
func rootFix(herr *HSError, dir string) *HSError {
	if typedLine == nil || slices.Contains(typedLine, "--staged") {
		return herr
	}
	f, err := resolveLink(dir)
	if err != nil {
		return herr
	}
	found, stopped, err := scanRepos(f, false)
	if stopped && typedWarn != nil {
		typedWarn(fmt.Sprintf("Stopped looking for repos after %d folders; run it in a smaller folder", scanMax), "")
	}
	var fix []string
	n := 0
	for _, s := range found {
		if s.err != nil {
			continue
		}
		if n++; n <= rootMax {
			fix = append(fix, fixLine(s.tree, typedLine))
		}
	}
	if err != nil || n == 0 {
		return herr
	}
	if n > rootMax {
		fix = append(fix, fmt.Sprintf("and %d more", n-rootMax))
	}
	out := *herr
	out.Fix = fix
	return &out
}

// fixLine is a Fix line that runs line in the repo at p: scar -C <p> and line, each argument quoted
// with shQuote, the whole shown through visibleSource. p is relative to the working folder when it
// is below it. A path visible would escape gets no runnable line: it is named, with a cd there.
func fixLine(p string, line []string) string {
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(realPath(wd), p); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			p = rel
		}
	}
	if visible(p) != p {
		return "cd to " + visible(p) + " and run the command there"
	}
	parts := []string{"scar", "-C", shQuote(p)}
	for _, a := range line {
		parts = append(parts, shQuote(a))
	}
	return visibleSource(strings.Join(parts, " "))
}

// openScanned opens a repo the scan found. Its folder must still be the one the scan saw, before
// openRepo and as the top openRepo opened, so a folder swapped after the scan is refused (SC002)
// and never opened under the scanned name.
func openScanned(s scannedRepo) (*Repo, *HSError) {
	if s.err != nil {
		return nil, refusalErr("SC030", "", s.err)
	}
	changed := refuseRepo(tilde(s.tree) + " changed after Scarcheck found it")
	if h, err := findHome(s.tree); err != nil || h.tree != s.tree || h.treeID != s.treeID {
		return nil, changed
	}
	r, herr := openRepo(s.tree)
	if herr != nil {
		return nil, herr
	}
	if id, err := r.topID(); err != nil || id != s.treeID {
		return nil, changed
	}
	return r, nil
}

// maxConfigDepth bounds a config's nesting before toml.Decode, whose memory grows with the square
// of it: 16 KB nested 4000 deep takes 800 MB, in every hook.
const maxConfigDepth = 4

// decodeConfig decodes .scarcheck/<f> into cfg, unless it nests past maxConfigDepth.
func decodeConfig(f string, b []byte, cfg *Config) *HSError {
	if line := tooDeep(b); line > 0 {
		return &HSError{Code: "SC030", Exit: 2, Message: ".scarcheck/" + f + " is nested too deeply",
			Why: fmt.Sprintf("Line %d nests more than %d deep (brackets, braces and the dots of a key), and scar does not read a config that deep.", line, maxConfigDepth),
			Fix: []string{"Fix that line, then run this again"}}
	}
	if _, err := toml.Decode(string(b), cfg); err != nil {
		return &HSError{Code: "SC030", Exit: 2, Message: ".scarcheck/" + f + " does not parse",
			Why: visible(err.Error()), Fix: []string{"Fix that line, then run this again"}}
	}
	return nil
}

// tooDeep is the line where b, outside strings and comments, has more than maxConfigDepth of [ and
// { open plus dots in the key being read; 0 if it never does. Each key's dots count from its own
// statement, which keeps the parser's key depth to a few levels per bracket, so its cost stays linear.
func tooDeep(b []byte) int {
	var open []byte // 'h' a table header, '[' an array, '{' an inline table
	line, dots, key := 1, 0, true
	for i := 0; i < len(b); i++ {
		switch c := b[i]; c {
		case '\n':
			line++
			if len(open) == 0 {
				key, dots = true, 0
			}
		case '#':
			for i+1 < len(b) && b[i+1] != '\n' {
				i++
			}
		case '"', '\'':
			i, line = stringEnd(b, i, line)
		case '=':
			key, dots = false, 0
		case '.':
			if key {
				dots++
			}
		case '[', '{':
			kind := c
			if c == '[' && key && len(open) == 0 {
				kind = 'h'
				if i+1 < len(b) && b[i+1] == '[' {
					i++ // [[ opens one array-of-tables header
				}
			}
			open = append(open, kind)
			key, dots = kind != '[', 0
		case ']', '}':
			if len(open) > 0 { // a stray close must not hide the nesting after it
				open = open[:len(open)-1]
			}
			key, dots = false, 0
		case ',':
			key, dots = len(open) > 0 && open[len(open)-1] == '{', 0
		}
		if len(open)+dots > maxConfigDepth {
			return line
		}
	}
	return 0
}

// stringEnd is the index of the last byte of the TOML string that starts at b[i], and its line.
// A one-line string ends at a newline, where TOML stops with an error, so no bracket after it hides.
func stringEnd(b []byte, i, line int) (int, int) {
	q := b[i]
	multi := i+2 < len(b) && b[i+1] == q && b[i+2] == q
	if multi {
		i += 2
	}
	for i++; i < len(b); i++ {
		switch c := b[i]; {
		case c == '\n':
			if !multi {
				return i - 1, line
			}
			line++
		case c == '\\' && q == '"' && i+1 < len(b) && (multi || b[i+1] != '\n'):
			if i++; b[i] == '\n' {
				line++
			}
		case c == q && !multi:
			return i, line
		case c == q && i+2 < len(b) && b[i+1] == q && b[i+2] == q:
			i += 2
			for n := 0; n < 2 && i+1 < len(b) && b[i+1] == q; n++ {
				i++ // up to two more quotes end the text, as in """a"""""
			}
			return i, line
		}
	}
	return len(b) - 1, line
}

// tilde shows a path under the home folder of the user record as ~/...; $HOME is not read.
func tilde(p string) string {
	if h := homeDir(); h != "" && (p == h || strings.HasPrefix(p, h+string(filepath.Separator))) {
		return "~" + strings.TrimPrefix(p, h)
	}
	return p
}

// writeMu makes a write and Ctrl-C exclusive: a cancel waits for the write in flight,
// so no temp file is left and "Nothing was written" is only said when it is true.
var (
	writeMu sync.Mutex
	wrote   int
)

// umask is read once at start; new files get mode &^ umask, as os.WriteFile would.
// shortcut: unix only (syscall.Umask), like the process-group kill in check.go.
var umask = func() os.FileMode { m := syscall.Umask(0); syscall.Umask(m); return os.FileMode(m) }()

// resolveLink returns the file p names, every link resolved as the OS resolves it: a ".." after a
// link goes up from where the link points, not from the text before it, in p as in a link's
// target. A part that does not exist yet (a file about to be written, a dangling link's target)
// is joined back on its parent's resolved path.
func resolveLink(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		p = wd + "/" + p // not filepath.Abs, which would apply ".." before the links
	}
	rest := ""
	for hops := 0; ; {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(real, rest), nil
		}
		dir, base := p, ""
		if i := strings.LastIndex(strings.TrimRight(p, "/"), "/"); i >= 0 {
			dir, base = p[:max(i, 1)], strings.TrimRight(p[i+1:], "/")
		}
		fi, err := os.Lstat(p)
		switch {
		case err == nil && fi.Mode()&os.ModeSymlink != 0:
			if hops++; hops > 40 {
				return "", fmt.Errorf("%s: too many links", p)
			}
			l, err := os.Readlink(p)
			if err != nil {
				return "", err
			}
			if !strings.HasPrefix(l, "/") {
				l = dir + "/" + l // not filepath.Join, which would apply ".." before the links
			}
			p = l
		case errors.Is(err, fs.ErrNotExist) && base != ".." && dir != p:
			if base != "." {
				rest = filepath.Join(base, rest)
			}
			p = dir
		case err == nil:
			return "", errors.New(p + " cannot be resolved")
		default:
			return "", err
		}
	}
}

// --- state: .scarcheck/state is gitignored and never leaves the machine ---

type Event struct {
	At      time.Time `json:"at"`
	Type    string    `json:"type"` // caught, allowed, refused, hook_error
	Lesson  string    `json:"lesson,omitempty"`
	Source  string    `json:"source,omitempty"`
	Session string    `json:"session,omitempty"`
	// Detail can hold a file path or a (redacted) command. It stays on this machine.
	Detail string `json:"detail,omitempty"`
}

func (r *Repo) logEvent(e Event) {
	e.At = time.Now().UTC()
	appendJSONL(r, eventsLog, e)
}

// The two state logs that rotate (appendLog), and the totals file a rotation of events.jsonl keeps.
const (
	eventsLog  = ".scarcheck/state/events.jsonl"
	hooksLog   = ".scarcheck/state/hooks.jsonl"
	caughtFile = ".scarcheck/state/caught.json"
	maxCaught  = 4 << 20
)

// appendJSONL appends one record; the two logs rotate. State files hold prompt text and commands,
// so they are private (0600) and the state folder ignores itself even if .scarcheck/.gitignore is
// gone. After a memory stop it writes nothing.
func appendJSONL(r *Repo, rel string, v any) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	d, err := r.homeFiles()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(v)
	b = append(b, '\n')
	switch rel {
	case eventsLog:
		return d.appendLog(rel, b, &logFold{caughtFile, func(old io.Reader) ([]byte, error) { return foldCaught(d, old) }})
	case hooksLog:
		return d.appendLog(rel, b, nil)
	}
	return d.appendIn(rel, b)
}

// caughtTotals is .scarcheck/state/caught.json: the catches of the events.jsonl.1 files that
// rotations replaced.
type caughtTotals struct {
	Through time.Time              `json:"through"` // the newest catch added
	Lessons map[string]caughtCount `json:"lessons"`
}

// caughtCount is a lesson's catches: how many, and the time and agent of the last one.
type caughtCount struct {
	N      int       `json:"count"`
	Last   time.Time `json:"last"`
	Source string    `json:"source,omitempty"`
}

func (t *caughtTotals) add(e Event) {
	c := t.Lessons[e.Lesson]
	c.N++
	if !e.At.Before(c.Last) {
		c.Last, c.Source = e.At, e.Source
	}
	t.Lessons[e.Lesson] = c
}

// readCaught reads caught.json, up to 4 MB; a missing file holds no totals.
func readCaught(d *repoDir) (caughtTotals, error) {
	t := caughtTotals{Lessons: map[string]caughtCount{}}
	b, err := d.readIn(caughtFile, maxCaught, noLinks)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &t)
	}
	if err != nil {
		return caughtTotals{Lessons: map[string]caughtCount{}}, err
	}
	if t.Lessons == nil {
		t.Lessons = map[string]caughtCount{}
	}
	return t, nil
}

// foldCaught adds the catches in old, the events.jsonl.1 a rotation replaces, to caught.json's
// totals, and gives the file's new bytes. Only catches after its through are added, so a .1 that
// a cut run folded before its rename is not counted twice.
func foldCaught(d *repoDir, old io.Reader) ([]byte, error) {
	t, err := readCaught(d)
	if err != nil {
		return nil, err
	}
	through := t.Through
	sc := bufio.NewScanner(old)
	sc.Buffer(make([]byte, 64*1024), maxLine)
	for sc.Scan() {
		var e Event
		// Only the lines that can be catches are decoded: a fold runs inside a hook run.
		if !bytes.Contains(sc.Bytes(), []byte(`"caught"`)) || json.Unmarshal(sc.Bytes(), &e) != nil || e.Type != "caught" || !e.At.After(through) {
			continue
		}
		t.add(e)
		if e.At.After(t.Through) {
			t.Through = e.At
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(t)
	if len(b) > maxCaught {
		return nil, errors.New(caughtFile + " would hold more than 4 MB")
	}
	return b, nil
}

// catches counts each lesson's catches: caught.json's totals plus the caught events after its
// through in the two files of events.jsonl.
func (r *Repo) catches() map[string]caughtCount {
	t := caughtTotals{Lessons: map[string]caughtCount{}}
	if d, err := r.homeFiles(); err == nil {
		var cerr error
		if t, cerr = readCaught(d); cerr != nil {
			noteRefused(cerr)
		}
	}
	readLog(r, eventsLog, func(e Event) {
		if e.Type == "caught" && e.At.After(t.Through) {
			t.add(e)
		}
	})
	return t.Lessons
}

// ensureDir creates rel with noLinks, 0700; under .scarcheck/state it also drops a "*" .gitignore
// at the state root. When both are there it makes nothing; after a memory stop it refuses.
func ensureDir(r *Repo, rel string) error {
	d, err := r.homeFiles()
	if err != nil {
		return err
	}
	return d.mkdirIn(rel, 0o700)
}

// readJSONL calls fn for each line that decodes; bad lines are skipped. A refused file reads as
// empty, with a warning in a typed command; it is read up to its size at the open.
func readJSONL[T any](r *Repo, rel string, fn func(T)) {
	d, err := r.homeFiles()
	if err != nil {
		return
	}
	f, err := d.openIn(rel, maxStream)
	if err != nil {
		noteRefused(err)
		return
	}
	defer f.Close()
	scanJSONL(f, fn)
}

// readLog is readJSONL for a log that rotates (appendLog): it reads rel.1, then rel, each up to
// its last logTail bytes.
func readLog[T any](r *Repo, rel string, fn func(T)) {
	d, err := r.homeFiles()
	if err != nil {
		return
	}
	rs, errs := d.openLogs(rel)
	for _, err := range errs {
		noteRefused(err)
	}
	for _, f := range rs {
		scanJSONL(f, fn)
		f.Close()
	}
}

// scanJSONL calls fn for each line of f that decodes; bad lines are skipped.
func scanJSONL[T any](f io.Reader, fn func(T)) {
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), maxLine)
	for sc.Scan() {
		var v T
		if json.Unmarshal(sc.Bytes(), &v) == nil {
			fn(v)
		}
	}
}

// noteRefused hands refusedWarn a file a reader treats as missing because the layer refused it,
// a folder included; a missing file says nothing.
func noteRefused(err error) {
	if refusedWarn == nil {
		return
	}
	var fr *fileRefused
	var pe *fs.PathError
	switch {
	case errors.As(err, &fr):
		refusedWarn(fr.Rel, fr.Reason)
	case errors.Is(err, syscall.EISDIR) && errors.As(err, &pe):
		refusedWarn(pe.Path, "is a folder")
	}
}

func (r *Repo) events() []Event {
	var out []Event
	readLog(r, eventsLog, func(e Event) { out = append(out, e) })
	return out
}

// --- tree sources: the same checks read a commit, the index or the working tree ---

type Tree interface {
	Files() ([]string, error)
	Read(path string) ([]byte, error)
}

type workTree struct {
	root  string
	files []string
}

func (w workTree) Files() ([]string, error) { return w.files, nil }

// Read reads a work-tree file of at most the batch reader's cap by checkRead: links followed
// inside the repo, a path into .scarcheck missing.
func (w workTree) Read(p string) ([]byte, error) {
	d, err := (&Repo{Root: w.root}).files()
	if err != nil {
		return nil, err
	}
	return d.readIn(p, int64(gitOutCap), checkRead)
}

// objTree reads blobs from the object database, for a commit or the index.
type objTree struct {
	root  string
	files []string
	blobs map[string]string // path -> object name, in a tree made by hand (a fill, configAtHead), which reads them raw
	// A check's tree (commitTree, indexTree) keeps every entry git listed, compactly, and follows its
	// links: paths and ents by entry, in git's order, and each distinct object id once.
	paths []string
	ents  []treeEntry
	order []int32 // the entries by path when git did not list them so; nil when it did
	ids   []byte  // the distinct object ids, idLen bytes each, numbered by treeEntry.id
	idLen int
	batch *gitBatch
	until time.Time // a replay fill's deadline for the batch reader; zero outside a fill
	// Sizes first (check reads): git cat-file --batch-check answers each object's size once, and
	// each link text is read once. onLink, when set, sees a link text's object and size before it
	// is read, and can refuse the read.
	check  *gitBatch
	sizes  []int64 // by id, -1 not asked yet; nil before the first ask
	links  map[int32][]byte
	onLink func(id int32, size int64) error
}

// treeEntry is one entry of a check's tree; its path is the same index of objTree.paths.
type treeEntry struct {
	id   int32  // its object, by number in objTree.ids
	mode uint32 // git's mode as a number
}

const (
	modeLink      = 0o120000
	modeSubmodule = 0o160000 // names a commit of another repo: like a folder, it holds no text
)

func (o *objTree) Files() ([]string, error) { return o.files, nil }

// Read streams blobs through one long-lived `git cat-file --batch`. In a check's tree a link
// entry is read as the entry it names.
func (o *objTree) Read(p string) ([]byte, error) {
	if o.ents == nil {
		return o.object(p)
	}
	i, err := o.resolve(p)
	if err != nil {
		return nil, err
	}
	return o.blob(o.hexID(o.ents[i].id))
}

// hexID is the object id numbered id, as git names it.
func (o *objTree) hexID(id int32) string {
	return hex.EncodeToString(o.ids[int(id)*o.idLen : int(id+1)*o.idLen])
}

// pathAt is the path of the entry at place k in path order.
func (o *objTree) pathAt(k int) string {
	if o.order != nil {
		return o.paths[o.order[k]]
	}
	return o.paths[k]
}

// find is the entry with path p, the last one git listed when it listed p more than once.
func (o *objTree) find(p string) (int, bool) {
	k := sort.Search(len(o.paths), func(k int) bool { return o.pathAt(k) > p })
	if k == 0 || o.pathAt(k-1) != p {
		return 0, false
	}
	if o.order != nil {
		return int(o.order[k-1]), true
	}
	return k - 1, true
}

// maxTreeLink is the longest link target a tree's link entry may hold: the longest the work tree's
// readlink takes, so --all and --staged skip the same links.
const maxTreeLink = readlinkSize - 2

// resolve is the entry p names, its link entries followed by the inRepoLinks rules against every
// entry of the tree: relative targets only, .. from the link's folder and never above the top, at
// most 40 links, no part like .git. A folder, a submodule or no entry at all is not a file
// (os.ErrNotExist or EISDIR, which a check does not count), and a path whose first part is exactly
// .scarcheck is errIntoHS, missing too; every other refusal is a fileRefused, which it counts.
func (o *objTree) resolve(p string) (int, error) {
	refuse := func(reason string) (int, error) { return 0, &fileRefused{p, reason} }
	q := strings.Split(p, "/")
	if len(q) > maxParts {
		return refuse(reasonTooMany)
	}
	if slices.ContainsFunc(q, func(s string) bool { return s == "" || s == "." || s == ".." }) {
		return refuse(reasonOpen(syscall.EINVAL)) // as the work tree's walk refuses them in a path it is given
	}
	var done []string
	links, steps := 0, 0
	for len(q) > 0 {
		part := q[0]
		q = q[1:]
		if steps++; steps > maxSteps {
			return refuse(reasonTooMany)
		}
		switch part {
		case "", ".":
			continue
		case "..":
			if len(done) == 0 {
				return refuse(reasonLeaves) // above the top, even if the path comes back
			}
			done = done[:len(done)-1]
			continue
		}
		if likeGit(part) {
			return refuse(reasonGit)
		}
		if len(done) == 0 && part == ".scarcheck" {
			return 0, errIntoHS // scar's own folder, as the work tree's walk gives it
		}
		cur := path.Join(path.Join(done...), part)
		i, ok := o.find(cur)
		switch {
		case ok && o.ents[i].mode == modeLink:
			if links++; links > maxLinks {
				return refuse(reasonTooMany)
			}
			b, err := o.linkText(i)
			if errors.Is(err, errObjectTooBig) || err == nil && (len(b) == 0 || len(b) > maxTreeLink) {
				return refuse(reasonBadLink)
			}
			if err != nil {
				return 0, err
			}
			if b[0] == '/' {
				return refuse(reasonAbsLink)
			}
			if q = append(strings.Split(string(b), "/"), q...); len(q)+len(done) > maxParts {
				return refuse(reasonTooMany)
			}
		case ok && o.ents[i].mode == modeSubmodule:
			return 0, os.ErrNotExist
		case ok:
			done = append(done, part)
			if slices.ContainsFunc(q, func(s string) bool { return s != "" && s != "." }) {
				return refuse(reasonOpen(syscall.ENOTDIR)) // a file used as a folder, as the work tree refuses it
			}
		case o.isDir(cur):
			done = append(done, part)
		default:
			if slices.Contains(q, "..") {
				return refuse(reasonBadLink) // as resolveLink: nothing to go up from
			}
			return 0, os.ErrNotExist
		}
	}
	i, ok := o.find(path.Join(done...))
	if !ok {
		return 0, &fs.PathError{Op: "read", Path: p, Err: syscall.EISDIR} // the top or a folder
	}
	return i, nil
}

// isDir: some entry of the tree lies below p. In path order those entries follow p+"/" at once.
func (o *objTree) isDir(p string) bool {
	dir := p + "/"
	k := sort.Search(len(o.paths), func(k int) bool { return o.pathAt(k) >= dir })
	return k < len(o.paths) && strings.HasPrefix(o.pathAt(k), dir)
}

// object reads the entry p's object as it is, a link's target text included.
func (o *objTree) object(p string) ([]byte, error) {
	if o.ents == nil {
		obj, ok := o.blobs[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		return o.blob(obj)
	}
	i, ok := o.find(p)
	if !ok || o.ents[i].mode == modeSubmodule {
		return nil, os.ErrNotExist
	}
	return o.blob(o.hexID(o.ents[i].id))
}

// blob reads the object obj through the batch reader.
func (o *objTree) blob(obj string) ([]byte, error) {
	if !fullObjectID.MatchString(obj) {
		return nil, fmt.Errorf("git cat-file --batch: \"%s\" is not a full object id", obj)
	}
	if o.batch == nil {
		b, err := startGitBatchUntil(o.root, o.until)
		if err != nil {
			return nil, err
		}
		o.batch = b
	}
	data, err := o.batch.read(obj)
	if o.batch.broken {
		o.closeBatch() // the stream is out of step now; the next Read starts a fresh one
	}
	return data, err
}

// size is the size of the object numbered id, asked once of git cat-file --batch-check.
func (o *objTree) size(id int32) (int64, error) {
	if o.sizes == nil {
		o.sizes = make([]int64, len(o.ids)/o.idLen)
		for i := range o.sizes {
			o.sizes[i] = -1
		}
	}
	if n := o.sizes[id]; n >= 0 {
		return n, nil
	}
	if o.check == nil {
		b, err := startGitBatchUntil(o.root, o.until, "--batch-check")
		if err != nil {
			return 0, err
		}
		o.check = b
	}
	n, err := o.check.ask(o.hexID(id))
	if o.check.broken {
		o.check.close()
		o.check = nil
	}
	if err != nil {
		return 0, err
	}
	o.sizes[id] = n
	return n, nil
}

// linkText is the target text of the link entry i, read once per object, sizes first: an empty
// one or one longer than maxTreeLink comes back empty, unread.
func (o *objTree) linkText(i int) ([]byte, error) {
	id := o.ents[i].id
	if b, ok := o.links[id]; ok {
		return b, nil
	}
	n, err := o.size(id)
	if err != nil || n == 0 || n > maxTreeLink {
		return nil, err
	}
	if o.onLink != nil {
		if err := o.onLink(id, n); err != nil {
			return nil, err
		}
	}
	b, err := o.blob(o.hexID(id))
	if err != nil {
		return nil, err
	}
	if o.links == nil {
		o.links = map[int32][]byte{}
	}
	o.links[id] = b
	return b, nil
}

func (o *objTree) Close() {
	o.closeBatch()
	if o.check != nil {
		o.check.close()
		o.check = nil
	}
}

func (o *objTree) closeBatch() {
	if o.batch != nil {
		o.batch.close()
		o.batch = nil
	}
}

// The caps of one listing in a check's run, the fill's included (docs/specs/hands-off-p1e-budgets.md,
// slice 4). Test seams: production code never changes them.
var (
	listMaxEntries = 1000000
	listMaxPaths   = 100 << 20 // bytes of the paths
)

// listCount counts one listing's records and their path bytes as git writes them.
type listCount struct{ n, paths int }

// add counts one more record with a path of n bytes, and is the cap's SC002 past either cap: then
// the record is not kept.
func (c *listCount) add(n int) *HSError {
	c.n++
	c.paths += n
	switch {
	case c.n > listMaxEntries:
		return listEntriesErr()
	case c.paths > listMaxPaths:
		return listPathsErr()
	}
	return nil
}

// listCapPrefix starts the Message of a listing stopped at a cap; the rest is what git listed more of.
const listCapPrefix = "Scarcheck stopped this check: git listed "

func listEntriesErr() *HSError {
	return listCapErr(fmt.Sprintf("more than %d entries", listMaxEntries),
		fmt.Sprintf("Scarcheck keeps at most %d entries of a tree or the index in one check", listMaxEntries))
}

func listPathsErr() *HSError {
	return listCapErr("more than "+sizeText(listMaxPaths)+" of paths",
		"Scarcheck keeps at most "+sizeText(listMaxPaths)+" of paths from one listing in a check")
}

func listCapErr(what, keeps string) *HSError {
	return &HSError{Code: "SC002", Exit: 3, Message: listCapPrefix + what,
		Why: keeps + ", so a repo cannot make it hold them all in memory.",
		Fix: []string{"Check only what changed: scar check, or scar check --base <ref>"}}
}

// pathArena keeps a listing's paths in shared strings of about 1 MB, so a path costs its bytes and
// its string header. A Builder never changes bytes it holds, so each String stays valid.
type pathArena struct{ b *strings.Builder }

func (a *pathArena) add(p []byte) string {
	if a.b == nil || a.b.Cap()-a.b.Len() < len(p) {
		a.b = new(strings.Builder)
		a.b.Grow(max(1<<20, len(p)))
	}
	a.b.Write(p)
	s := a.b.String()
	return s[len(s)-len(p):]
}

// gitNames is one -z listing of names of a check's run, read as git writes it, within the caps.
func gitNames(dir string, args ...string) ([]string, error) {
	var names []string
	var c listCount
	var a pathArena
	err := gitEach(dir, func(rec []byte, cut bool) error {
		if cut {
			rec = bytes.TrimRight(rec, "\n")
		}
		if herr := c.add(len(rec)); herr != nil {
			return herr
		}
		if len(rec) > 0 {
			names = append(names, a.add(rec))
		}
		return nil
	}, args...)
	if err != nil {
		return nil, err
	}
	return names, nil
}

func commitTree(root, rev string) (*objTree, error) {
	// "<mode> blob <sha>\t<path>", or "160000 commit <sha>\t<path>" for a submodule
	return treeList(root, 2, nil, "ls-tree", "-r", "-z", "--full-tree", rev)
}

// indexTree is the staged content, as it will be committed. only filters the files a check reads,
// not the entries, so a staged link resolves against the whole index.
func indexTree(root string, only map[string]bool) (*objTree, error) {
	// "<mode> <sha> <stage>\t<path>"
	return treeList(root, 1, only, "ls-files", "-s", "-z")
}

// treeList reads a check's tree listing as git writes it, within the caps: each record
// "<f0> <f1> <f2>\t<path>" with the mode in f0 and the object id in field idAt becomes one entry.
// Its files are the entries that are no submodule, those in only when only is not nil, in git's
// order. A record of another shape is skipped.
func treeList(root string, idAt int, only map[string]bool, args ...string) (*objTree, error) {
	t := &objTree{root: root, ents: []treeEntry{}}
	var ids idSet
	var c listCount
	var a pathArena
	sorted := true
	err := gitEach(root, func(rec []byte, cut bool) error {
		if cut {
			rec = bytes.TrimRight(rec, "\n")
		}
		meta, p, ok := bytes.Cut(rec, []byte{'\t'})
		if herr := c.add(len(p)); herr != nil {
			return herr
		}
		f, three := treeFields(meta)
		mode, octal := octalMode(f[0])
		if !ok || !three || !octal {
			return nil
		}
		h := f[idAt]
		if t.idLen == 0 && (len(h) == 40 || len(h) == 64) {
			t.idLen = len(h) / 2
		}
		if t.idLen == 0 || len(h) != 2*t.idLen {
			return fmt.Errorf("git %s: \"%s\" is not a full object id", args[0], visible(string(h)))
		}
		var id [32]byte
		if _, err := hex.Decode(id[:t.idLen], h); err != nil {
			return fmt.Errorf("git %s: \"%s\" is not a full object id", args[0], visible(string(h)))
		}
		s := a.add(p)
		if n := len(t.paths); n > 0 && s < t.paths[n-1] {
			sorted = false
		}
		t.paths = append(t.paths, s)
		t.ents = append(t.ents, treeEntry{id: ids.add(id[:t.idLen]), mode: mode})
		return nil
	}, args...)
	if err != nil {
		return nil, err
	}
	t.ids = ids.ids
	if !sorted {
		t.order = make([]int32, len(t.paths))
		for i := range t.order {
			t.order[i] = int32(i)
		}
		slices.SortStableFunc(t.order, func(a, b int32) int { return strings.Compare(t.paths[a], t.paths[b]) })
	}
	file := func(i int) bool { return t.ents[i].mode != modeSubmodule && (only == nil || only[t.paths[i]]) }
	n := 0
	for i := range t.paths {
		if file(i) {
			n++
		}
	}
	if n == len(t.paths) {
		t.files = t.paths
		return t, nil
	}
	t.files = make([]string, 0, n)
	for i, p := range t.paths {
		if file(i) {
			t.files = append(t.files, p)
		}
	}
	return t, nil
}

// idSet numbers a listing's distinct object ids as they arrive and keeps each once in ids: a
// table of their numbers, open addressing, so a million ids cost their bytes and a few MB more.
// The seed keeps a repo from choosing ids that all land on one slot.
type idSet struct {
	ids   []byte
	slots []int32 // the number of the id there, plus one; 0 is free
	seed  uint64
}

func (s *idSet) add(id []byte) int32 {
	n := len(id)
	count := len(s.ids) / n
	if 2*(count+1) > len(s.slots) {
		s.grow(n)
	}
	mask := len(s.slots) - 1
	for i := s.slot(id); ; i = (i + 1) & mask {
		k := s.slots[i]
		if k == 0 {
			s.ids = append(s.ids, id...)
			s.slots[i] = int32(count + 1)
			return int32(count)
		}
		if bytes.Equal(s.ids[int(k-1)*n:int(k)*n], id) {
			return k - 1
		}
	}
}

// slot is where id's search starts: the top bits of its first 8 bytes, seeded and mixed.
func (s *idSet) slot(id []byte) int {
	return int((binary.LittleEndian.Uint64(id) ^ s.seed) * 0x9e3779b97f4a7c15 >> (64 - bits.Len(uint(len(s.slots)-1))))
}

// grow doubles the table (at first, makes it) and puts every id back in it.
func (s *idSet) grow(n int) {
	if s.slots == nil {
		var b [8]byte
		rand.Read(b[:])
		s.seed = binary.LittleEndian.Uint64(b[:])
	}
	s.slots = make([]int32, max(2*len(s.slots), 1024))
	mask := len(s.slots) - 1
	for k := 0; k < len(s.ids)/n; k++ {
		i := s.slot(s.ids[k*n : (k+1)*n])
		for s.slots[i] != 0 {
			i = (i + 1) & mask
		}
		s.slots[i] = int32(k + 1)
	}
}

// treeFields splits "<a> <b> <c>" as strings.Fields would, into exactly three fields, without
// allocating: a listing has a million of them.
func treeFields(meta []byte) (f [3][]byte, ok bool) {
	n := 0
	for {
		meta = bytes.TrimLeft(meta, " ")
		if len(meta) == 0 {
			return f, n == 3
		}
		if n == 3 {
			return f, false
		}
		i := bytes.IndexByte(meta, ' ')
		if i < 0 {
			i = len(meta)
		}
		f[n], meta = meta[:i], meta[i:]
		n++
	}
}

// octalMode is a mode as git lists it, in octal digits.
func octalMode(b []byte) (uint32, bool) {
	if len(b) == 0 || len(b) > 7 {
		return 0, false
	}
	var m uint32
	for _, c := range b {
		if c < '0' || c > '7' {
			return 0, false
		}
		m = m<<3 | uint32(c-'0')
	}
	return m, true
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func zsplit(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\x00") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// hasHead is false only when git says there is no HEAD (exit 1). A runner error (a deadline, the
// memory guard) is passed on: it counts as a HEAD, so the caller's next call, which reads HEAD
// or the index, fails with it instead of the caller quietly checking less.
func hasHead(root string) bool {
	_, err := git(root, "rev-parse", "--verify", "-q", "HEAD")
	return exitCode(err) != 1
}

// resolveCommit returns the full sha, or SC012.
func resolveCommit(root, ref string) (string, *HSError) {
	sha, err := git(root, "rev-parse", "--verify", "-q", ref+"^{commit}")
	if err != nil || sha == "" {
		why := "It is not a commit in this clone."
		if s, _ := git(root, "rev-parse", "--is-shallow-repository"); s == "true" {
			why = "The checkout is shallow, so older commits are missing."
		}
		return "", &HSError{Code: "SC012", Exit: 2, Message: "Cannot find " + visible(ref) + " in this clone", Why: why,
			Fix: []string{"git fetch, or check the sha; in CI set fetch-depth: 0"}}
	}
	return sha, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// nextLessonNumber is past every lesson file. A listing that is there but refused stops the
// caller, since a number could be used twice; its error names that file.
func nextLessonNumber(r *Repo) (int, error) {
	d, err := r.homeFiles()
	if err != nil {
		return 0, withRel(".scarcheck/lessons", err)
	}
	n := 0
	ents, err := d.listIn(".scarcheck/lessons", noLinks)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, withRel(".scarcheck/lessons", err)
	}
	for _, e := range ents {
		name := strings.TrimSuffix(e.Name(), ".md")
		if v, err := strconv.Atoi(strings.TrimPrefix(name, "L-")); err == nil && v > n {
			n = v
		}
	}
	return n + 1, nil
}

// withRel gives an error that names no file the name rel, so refusalErr shows it.
func withRel(rel string, err error) error {
	var fr *fileRefused
	var pe *fs.PathError
	var herr *HSError
	if errors.As(err, &fr) && fr.Rel == "" {
		return &fileRefused{rel, fr.Reason} // the top itself, refused at the layer's first call
	}
	if fr != nil || errors.As(err, &pe) || errors.As(err, &herr) {
		return err
	}
	return &fs.PathError{Op: "read", Path: rel, Err: err}
}

// realPath resolves symlinks in p, also when p does not exist yet (a file about to be written):
// the deepest existing parent is resolved and the rest joined back on.
func realPath(p string) string {
	rest := ""
	for d := filepath.Clean(p); ; d = filepath.Dir(d) {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(r, rest)
		}
		if filepath.Dir(d) == d {
			return p
		}
		rest = filepath.Join(filepath.Base(d), rest)
	}
}

// originURL is the first remote.origin.url.
// insteadOf rewriting is not applied.
func originURL(root string) string {
	out, err := git(root, "config", "--get-all", "remote.origin.url")
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(out, "\n")
	return first
}

// splitRemote cuts scheme://[user@]host[:port]/path or [user@]host:path into host and path.
func splitRemote(raw string) (host, path string) {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "://"); i >= 0 {
		if u, err := url.Parse(raw); err == nil && u.Scheme != "file" {
			return u.Hostname(), u.Path
		}
	} else if c := strings.Index(raw, ":"); c > 0 && !strings.Contains(raw[:c], "/") {
		return raw[strings.LastIndex(raw[:c], "@")+1 : c], raw[c+1:]
	}
	return "", ""
}

// hostedSlug turns a remote into the repo name scar init writes:
// owner/name for github.com (also www. and ssh.github.com, GitHub's names for it),
// host/owner/name for any other host, lowercase, .git dropped. A private host (localhost, an IP,
// .local, a tailnet or router name...) gives "", and so does a subgroup path (host/group/sub/name):
// shortening it could merge repos. The cases are in docs/testdata/repo-slugs.json.
func hostedSlug(raw string) string {
	host, path := splitRemote(raw)
	return slugOf(host, path)
}

func slugOf(host, path string) string {
	host = strings.ToLower(host)
	if host == "www.github.com" || host == "ssh.github.com" {
		host = "github.com"
	}
	parts := strings.Split(strings.TrimSuffix(strings.ToLower(strings.Trim(path, "/")), ".git"), "/")
	if !publicHost(host) || len(parts) != 2 {
		return ""
	}
	for _, p := range parts {
		if !slugPartRe.MatchString(p) || p == "." || p == ".." {
			return ""
		}
	}
	if host == "github.com" {
		return parts[0] + "/" + parts[1]
	}
	return host + "/" + parts[0] + "/" + parts[1]
}

var (
	slugPartRe = regexp.MustCompile(`^[a-z0-9_.-]{1,100}$`)
	hostRe     = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
)

// publicHost is a dotted name with a letter TLD that is not a
// private suffix, so no IPs, localhost or .local. A tailnet (.ts.net) or FRITZ!Box (.fritz.box)
// name ends in a public suffix but still names a machine.
func publicHost(h string) bool {
	if !hostRe.MatchString(h) || strings.HasSuffix(h, ".ts.net") || strings.HasSuffix(h, ".fritz.box") {
		return false
	}
	switch h[strings.LastIndex(h, ".")+1:] {
	case "local", "localhost", "localdomain", "internal", "lan", "home", "corp", "intranet", "test", "invalid", "example", "arpa":
		return false
	}
	return true
}
