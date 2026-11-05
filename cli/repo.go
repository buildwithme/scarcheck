package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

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

// Repo is a git work tree with a .hindsight folder. Root is the work tree: every git call and every
// checked file uses it. Home is the folder that holds .hindsight/: Root, unless a linked worktree
// borrows its main checkout's (section 1 of docs/specs/workspace.md).
type Repo struct {
	Root string
	Home string
	Cfg  Config
}

// home is the folder that holds .hindsight/: Home, or Root for a Repo made without one.
func (r *Repo) home() string {
	if r.Home != "" {
		return r.Home
	}
	return r.Root
}

func (r *Repo) dir(parts ...string) string {
	return filepath.Join(append([]string{r.home(), ".hindsight"}, parts...)...)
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
	return &HSError{Code: "HS002", Exit: 3, Message: visible(tilde(dir)) + " is not inside a git repository",
		Why: "Hindsight keeps lessons next to your code and checks them against\ngit history, so it needs a repository.",
		Fix: []string{"git init first, or run it inside a repo, or pass -C <dir>"}}
}

// repoRoot finds the git root. Only a folder outside any repo is "not inside a git repository";
// any other failure names its cause.
func repoRoot(dir string) (string, *HSError) {
	root, err := gitRoot(dir)
	var herr *HSError
	switch {
	case errors.As(err, &herr):
		return "", herr // no usable git, a repo hs does not read, a git it stopped
	case errors.Is(err, errOutsideRepo):
		return "", errNotGit(dir)
	case err != nil:
		return "", refuseRepo(err.Error())
	}
	return root, nil
}

// openRepo finds the work tree that holds dir and its Hindsight home (section 1 of
// docs/specs/workspace.md), runs piece 1b's check there, and loads the home's config. A folder in
// no set-up repo starts no git process.
func openRepo(dir string) (*Repo, *HSError) {
	h, err := findHome(dir)
	if err != nil {
		return nil, refusalErr("HS030", "", err)
	}
	switch {
	case h.tree == "":
		return nil, rootFix(errNotGit(dir), dir)
	case h.way == noHome:
		return nil, rootFix(notSetUp(h.tree), dir)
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
	switch h.way {
	case outerHome:
		// Step 2: the outer repo's index tracks the path, so its lessons judge it there.
		if root, herr = repoRoot(h.home); herr != nil {
			return nil, herr
		}
		out, err := git(root, "ls-files", "-z", "--", filepath.ToSlash(relTo(root, h.path)))
		if herr := gitHSError(err); herr != nil {
			return nil, herr
		}
		if out == "" {
			return nil, rootFix(notSetUp(h.tree), dir)
		}
		home = root
	case borrowedHome:
		if err := (&Repo{Root: root}).checkBorrowed(h); err != nil {
			return nil, refusalErr("HS002", "", err)
		}
		home = h.home
	}
	r := &Repo{Root: root, Home: home, Cfg: defaultConfig()}
	d, err := r.homeFiles()
	if err != nil {
		return nil, refusalErr("HS030", ".hindsight/config.toml", err)
	}
	agentAllow := false
	var shared []byte // config.toml as read
	for _, f := range []string{"config.toml", "config.local.toml"} {
		if f == "config.local.toml" {
			agentAllow = r.Cfg.Guards.AgentAllow
		}
		b, err := d.readIn(".hindsight/"+f, 256<<10, noLinks)
		switch {
		case f == "config.toml" && errors.Is(err, fs.ErrNotExist):
			return nil, rootFix(notSetUp(home), dir)
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, refusalErr("HS030", "", err)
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

// notSetUp is HS003 for the work tree root.
func notSetUp(root string) *HSError {
	return &HSError{Code: "HS003", Exit: 3, Message: "This repo is not set up for Hindsight",
		Why: "There is no .hindsight/ in " + visible(tilde(root)) + ".",
		Fix: []string{"hs init, or -C <dir> to a repo that is set up"}}
}

// gitHSError is a runner error as the command's error: the runner's own HSError, or HS002 naming it.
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
	const cfg = ".hindsight/config.toml"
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

// warnUnusedHome warns a typed command once per worktree that its own .hindsight, tracked or not,
// is not used: nothing written or committed in a worktree replaces its main checkout's lessons.
func warnUnusedHome(h pathHome) {
	if typedWarn == nil {
		return
	}
	if _, err := statOutside(sub(h.tree, ".hindsight")); errors.Is(err, fs.ErrNotExist) {
		return
	}
	unusedMu.Lock()
	seen := unusedWarned[h.tree]
	unusedWarned[h.tree] = true
	unusedMu.Unlock()
	if !seen {
		typedWarn(visible(tilde(h.tree))+"/.hindsight is not used: this worktree uses "+visible(tilde(h.home))+"/.hindsight",
			"A worktree uses its main checkout's lessons and config; change them there.")
	}
}

// rootMax is how many set-up repos the error at a folder with no home lists in its Fix.
const rootMax = 5

// rootFix gives the error at a folder with no home (HS003, or HS002 outside git) a Fix that lists
// up to 5 set-up repos below dir, one hs -C line each, then how many more; the code and exit stay.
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

// fixLine is a Fix line that runs line in the repo at p: hs -C <p> and line, each argument quoted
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
	parts := []string{"hs", "-C", shQuote(p)}
	for _, a := range line {
		parts = append(parts, shQuote(a))
	}
	return visibleSource(strings.Join(parts, " "))
}

// openScanned opens a repo the scan found. Its folder must still be the one the scan saw, before
// openRepo and as the top openRepo opened, so a folder swapped after the scan is refused (HS002)
// and never opened under the scanned name.
func openScanned(s scannedRepo) (*Repo, *HSError) {
	if s.err != nil {
		return nil, refusalErr("HS030", "", s.err)
	}
	changed := refuseRepo(tilde(s.tree) + " changed after Hindsight found it")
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

// decodeConfig decodes .hindsight/<f> into cfg, unless it nests past maxConfigDepth.
func decodeConfig(f string, b []byte, cfg *Config) *HSError {
	if line := tooDeep(b); line > 0 {
		return &HSError{Code: "HS030", Exit: 2, Message: ".hindsight/" + f + " is nested too deeply",
			Why: fmt.Sprintf("Line %d nests more than %d deep (brackets, braces and the dots of a key), and hs does not read a config that deep.", line, maxConfigDepth),
			Fix: []string{"Fix that line, then run this again"}}
	}
	if _, err := toml.Decode(string(b), cfg); err != nil {
		return &HSError{Code: "HS030", Exit: 2, Message: ".hindsight/" + f + " does not parse",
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

// --- state: .hindsight/state is gitignored and never leaves the machine ---

type Event struct {
	At      time.Time `json:"at"`
	Type    string    `json:"type"` // caught, allowed, refused, hook_error
	Lesson  string    `json:"lesson,omitempty"`
	Source  string    `json:"source,omitempty"`
	Session string    `json:"session,omitempty"`
	// Detail can hold a file path or a (redacted) command. It stays on this machine:
	// a future hs sync sends counts per lesson only, never Detail.
	Detail string `json:"detail,omitempty"`
}

func (r *Repo) logEvent(e Event) {
	e.At = time.Now().UTC()
	appendJSONL(r, ".hindsight/state/events.jsonl", e)
}

// appendJSONL appends one record. State files hold prompt text and commands, so they are
// private (0600) and the state folder ignores itself even if .hindsight/.gitignore is gone.
// After a memory stop it writes nothing.
func appendJSONL(r *Repo, rel string, v any) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	d, err := r.homeFiles()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(v)
	return d.appendIn(rel, append(b, '\n'))
}

// ensureDir creates rel with noLinks, 0700; under .hindsight/state it also drops a "*" .gitignore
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
	readJSONL(r, ".hindsight/state/events.jsonl", func(e Event) { out = append(out, e) })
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
// inside the repo, a path into .hindsight missing.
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
	blobs map[string]string // path -> object name
	modes map[string]string // path -> git mode of every entry, in a check's tree, which follows its links; nil in a fill, which reads them raw
	dirs  map[string]bool   // the folders modes implies, made at the first link
	batch *gitBatch
	until time.Time // a replay fill's deadline for the batch reader; zero outside a fill
	// Sizes first (check reads): git cat-file --batch-check answers each object's size once, and
	// each link text is read once. onLink, when set, sees a link text's object and size before it
	// is read, and can refuse the read.
	check  *gitBatch
	sizes  map[string]int64
	links  map[string][]byte
	onLink func(obj string, size int64) error
}

func (o *objTree) Files() ([]string, error) { return o.files, nil }

// Read streams blobs through one long-lived `git cat-file --batch`. In a check's tree a link
// entry is read as the entry it names.
func (o *objTree) Read(p string) ([]byte, error) {
	if o.modes != nil {
		var err error
		if p, err = o.resolve(p); err != nil {
			return nil, err
		}
	}
	return o.object(p)
}

// maxTreeLink is the longest link target a tree's link entry may hold: the longest the work tree's
// readlink takes, so --all and --staged skip the same links.
const maxTreeLink = readlinkSize - 2

// resolve is the entry p names, its link entries followed by the inRepoLinks rules against every
// entry of the tree: relative targets only, .. from the link's folder and never above the top, at
// most 40 links, no part like .git. A path whose first part is exactly .hindsight, a folder, a
// submodule or no entry at all is not a file (os.ErrNotExist or EISDIR, which a check does not
// count); every other refusal is a fileRefused, which it counts.
func (o *objTree) resolve(p string) (string, error) {
	refuse := func(reason string) (string, error) { return "", &fileRefused{p, reason} }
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
		if len(done) == 0 && part == ".hindsight" {
			return "", os.ErrNotExist // hs's own folder: skipped, as the work tree skips it
		}
		cur := path.Join(path.Join(done...), part)
		mode, ok := o.modes[cur]
		switch {
		case mode == "120000":
			if links++; links > maxLinks {
				return refuse(reasonTooMany)
			}
			b, err := o.linkText(cur)
			if errors.Is(err, errObjectTooBig) || err == nil && (len(b) == 0 || len(b) > maxTreeLink) {
				return refuse(reasonBadLink)
			}
			if err != nil {
				return "", err
			}
			if b[0] == '/' {
				return refuse(reasonAbsLink)
			}
			if q = append(strings.Split(string(b), "/"), q...); len(q)+len(done) > maxParts {
				return refuse(reasonTooMany)
			}
		case mode == "160000":
			return "", os.ErrNotExist // a submodule names a commit of another repo: like a folder, it holds no text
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
			return "", os.ErrNotExist
		}
	}
	r := path.Join(done...)
	if _, ok := o.modes[r]; !ok {
		return "", &fs.PathError{Op: "read", Path: p, Err: syscall.EISDIR} // the top or a folder
	}
	return r, nil
}

// isDir: some entry of the tree lies below p.
func (o *objTree) isDir(p string) bool {
	if o.dirs == nil {
		o.dirs = map[string]bool{}
		for e := range o.modes {
			for i := strings.LastIndexByte(e, '/'); i > 0; i = strings.LastIndexByte(e[:i], '/') {
				if o.dirs[e[:i]] {
					break
				}
				o.dirs[e[:i]] = true
			}
		}
	}
	return o.dirs[p]
}

// object reads the entry p's object as it is, a link's target text included.
func (o *objTree) object(p string) ([]byte, error) {
	obj, ok := o.blobs[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return o.blob(obj)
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

// size is the size of the object obj, asked once of git cat-file --batch-check.
func (o *objTree) size(obj string) (int64, error) {
	if n, ok := o.sizes[obj]; ok {
		return n, nil
	}
	if !fullObjectID.MatchString(obj) {
		return 0, fmt.Errorf("git cat-file --batch-check: \"%s\" is not a full object id", obj)
	}
	if o.check == nil {
		b, err := startGitBatchUntil(o.root, o.until, "--batch-check")
		if err != nil {
			return 0, err
		}
		o.check = b
	}
	n, err := o.check.ask(obj)
	if o.check.broken {
		o.check.close()
		o.check = nil
	}
	if err != nil {
		return 0, err
	}
	if o.sizes == nil {
		o.sizes = map[string]int64{}
	}
	o.sizes[obj] = n
	return n, nil
}

// linkText is the target text of the link entry p, read once per object, sizes first: an empty
// one or one longer than maxTreeLink comes back empty, unread.
func (o *objTree) linkText(p string) ([]byte, error) {
	obj, ok := o.blobs[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	if b, ok := o.links[obj]; ok {
		return b, nil
	}
	n, err := o.size(obj)
	if err != nil || n == 0 || n > maxTreeLink {
		return nil, err
	}
	if o.onLink != nil {
		if err := o.onLink(obj, n); err != nil {
			return nil, err
		}
	}
	b, err := o.blob(obj)
	if err != nil {
		return nil, err
	}
	if o.links == nil {
		o.links = map[string][]byte{}
	}
	o.links[obj] = b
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

func commitTree(root, rev string) (*objTree, error) {
	out, err := git(root, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	t := &objTree{root: root, blobs: map[string]string{}, modes: map[string]string{}}
	for _, rec := range strings.Split(out, "\x00") {
		// "<mode> blob <sha>\t<path>", or "160000 commit <sha>\t<path>" for a submodule
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		if f := strings.Fields(meta); len(f) == 3 {
			t.modes[path] = f[0]
			if f[1] == "blob" {
				t.files = append(t.files, path)
				t.blobs[path] = f[2]
			}
		}
	}
	return t, nil
}

// indexTree is the staged content, as it will be committed. only filters the files a check reads,
// not the entries, so a staged link resolves against the whole index.
func indexTree(root string, only map[string]bool) (*objTree, error) {
	out, err := git(root, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	t := &objTree{root: root, blobs: map[string]string{}, modes: map[string]string{}}
	for _, rec := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		t.modes[path] = f[0]
		// A submodule (160000) names a commit in another repo: like a folder, it holds no text.
		if f[0] != "160000" {
			t.blobs[path] = f[1]
			if only == nil || only[path] {
				t.files = append(t.files, path)
			}
		}
	}
	return t, nil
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

// resolveCommit returns the full sha, or HS012.
func resolveCommit(root, ref string) (string, *HSError) {
	sha, err := git(root, "rev-parse", "--verify", "-q", ref+"^{commit}")
	if err != nil || sha == "" {
		why := "It is not a commit in this clone."
		if s, _ := git(root, "rev-parse", "--is-shallow-repository"); s == "true" {
			why = "The checkout is shallow, so older commits are missing."
		}
		return "", &HSError{Code: "HS012", Exit: 2, Message: "Cannot find " + visible(ref) + " in this clone", Why: why,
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

// nextLessonNumber is past every lesson file and every id the sync state names. A listing or a
// sync.json that is there but refused stops the caller, since a number could be used twice; its
// error names that file.
func nextLessonNumber(r *Repo) (int, error) {
	d, err := r.homeFiles()
	if err != nil {
		return 0, withRel(".hindsight/lessons", err)
	}
	n := 0
	ents, err := d.listIn(".hindsight/lessons", noLinks)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, withRel(".hindsight/lessons", err)
	}
	for _, e := range ents {
		name := strings.TrimSuffix(e.Name(), ".md")
		if v, err := strconv.Atoi(strings.TrimPrefix(name, "L-")); err == nil && v > n {
			n = v
		}
	}
	// Also past every id this repo has seen on the server, personal ones included:
	// their files live outside .hindsight/lessons.
	var st syncState
	switch b, err := d.readIn(".hindsight/state/sync.json", 4<<20, noLinks); {
	case err == nil:
		json.Unmarshal(b, &st)
	case !errors.Is(err, fs.ErrNotExist):
		return 0, withRel(".hindsight/state/sync.json", err)
	}
	if st.MaxID > n { // an id this checkout's sync has seen (or below next_id) is not reused
		n = st.MaxID
	}
	for _, m := range []map[string]syncEntry{st.Lessons, st.Personal} {
		for id := range m {
			if v, err := strconv.Atoi(strings.TrimPrefix(id, "L-")); err == nil && v > n {
				n = v
			}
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
