package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

// Repo is a git work tree with a .hindsight folder.
type Repo struct {
	Root string
	Cfg  Config
}

func (r *Repo) dir(parts ...string) string {
	return filepath.Join(append([]string{r.Root, ".hindsight"}, parts...)...)
}

// gitEnv keeps a repo's own config from making git fetch. A promisor remote with an
// ext:: URL in .git/config would otherwise run a command when git lazily fetches a
// missing object, and the repo's protocol.ext.allow beats -c protocol.allow=never.
func gitEnv(extra ...string) []string {
	return append(append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=none"), extra...)
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func gitRoot(dir string) (string, error) { return git(dir, "rev-parse", "--show-toplevel") }

func errNotGit(dir string) *HSError {
	return &HSError{Code: "HS002", Exit: 3, Message: tilde(dir) + " is not inside a git repository",
		Why: "Hindsight keeps lessons next to your code and checks them against\ngit history, so it needs a repository.",
		Fix: []string{"git init first, or run it inside a repo, or pass -C <dir>"}}
}

// openRepo finds the git root and its .hindsight folder and loads config.
func openRepo(dir string) (*Repo, *HSError) {
	root, err := gitRoot(dir)
	if err != nil {
		return nil, errNotGit(dir)
	}
	if _, err := os.Stat(filepath.Join(root, ".hindsight", "config.toml")); err != nil {
		return nil, &HSError{Code: "HS003", Exit: 3, Message: "This repo is not set up for Hindsight",
			Why: "There is no .hindsight/ in " + tilde(root) + ".",
			Fix: []string{"hs init, or -C <dir> to a repo that is set up"}}
	}
	r := &Repo{Root: root, Cfg: defaultConfig()}
	agentAllow := false
	for _, f := range []string{"config.toml", "config.local.toml"} {
		if f == "config.local.toml" {
			agentAllow = r.Cfg.Guards.AgentAllow
		}
		p := r.dir(f)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		// Decoding the local file over the shared one overrides only the keys it sets.
		if _, err := toml.DecodeFile(p, &r.Cfg); err != nil {
			return nil, &HSError{Code: "HS030", Exit: 2, Message: ".hindsight/" + f + " does not parse",
				Why: err.Error(), Fix: []string{"Fix that line, then run this again"}}
		}
	}
	// agent_allow is a team decision: only the committed file, where a change shows in review, sets it.
	// An untracked config.local.toml (which an agent could write) cannot turn it on.
	r.Cfg.Guards.AgentAllow = agentAllow
	return r, nil
}

func tilde(p string) string {
	if h, err := os.UserHomeDir(); err == nil && h != "" && (p == h || strings.HasPrefix(p, h+string(filepath.Separator))) {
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

// writeAtomic writes via a temp file in the same folder, then renames.
// A symlink is followed, so the file it points to is updated and the link stays.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	return writeLocked(path, data, mode)
}

// moveAndWrite renames path to keep, then writes path, as one step for Ctrl-C.
func moveAndWrite(path, keep string, data []byte, mode os.FileMode) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := os.Rename(path, keep); err != nil {
		return err
	}
	wrote++
	return writeLocked(path, data, mode)
}

func writeLocked(path string, data []byte, mode os.FileMode) error {
	if err := stateLink(path); err != nil {
		return err
	}
	path = followLink(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	} else {
		mode &^= umask
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".hs-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync() // a power cut must not leave an empty file behind the rename
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if !strings.Contains(filepath.ToSlash(path), "/.hindsight/state/") {
		wrote++ // the local record is not a file the user asked for
	}
	return nil
}

// errStateLink: a link committed at .hindsight/state, a subfolder or a file in it.
var errStateLink = errors.New("is a link; .hindsight/state holds only local files")

// stateLink refuses a link anywhere from .hindsight down to path: that folder holds
// only local files, and a committed state, sessions/ or hook-backups/ link (or one at the
// file) could point a write at ~/.zshrc or a tracked folder.
func stateLink(path string) error {
	p := filepath.ToSlash(path)
	i := strings.Index(p, "/.hindsight/state/")
	if i < 0 {
		return nil
	}
	for q := p; len(q) >= i+len("/.hindsight"); q = filepath.ToSlash(filepath.Dir(q)) { // .hindsight itself too
		if fi, err := os.Lstat(filepath.FromSlash(q)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s %w", q, errStateLink)
		}
	}
	return nil
}

// followLink returns the file a symlink points to, even when that file does not exist yet.
func followLink(path string) string {
	for i := 0; i < 40; i++ {
		l, err := os.Readlink(path)
		if err != nil {
			return path
		}
		if !filepath.IsAbs(l) {
			l = filepath.Join(filepath.Dir(path), l)
		}
		path = l
	}
	return path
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
	appendJSONL(r.dir("state", "events.jsonl"), e)
}

// appendJSONL appends one record. State files hold prompt text and commands, so they are
// private (0600) and the state folder ignores itself even if .hindsight/.gitignore is gone.
func appendJSONL(path string, v any) error {
	if err := stateLink(path); err != nil {
		return err
	}
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	f.Chmod(0o600) // a file made before 0600 was the rule is tightened too
	b, _ := json.Marshal(v)
	_, err = f.Write(append(b, '\n'))
	return err
}

// ensureDir creates dir; under .hindsight/state it also drops a "*" .gitignore at the state root.
func ensureDir(dir string) error {
	if err := stateLink(filepath.Join(dir, "x")); err != nil { // before MkdirAll, which follows links
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	slash := filepath.ToSlash(dir)
	if i := strings.Index(slash, ".hindsight/state"); i >= 0 {
		gi := filepath.Join(filepath.FromSlash(slash[:i+len(".hindsight/state")]), ".gitignore")
		if err := stateLink(gi); err != nil {
			return err
		}
		if _, err := os.Stat(gi); err != nil {
			return os.WriteFile(gi, []byte("# Local only: prompts, commands and hook logs. Never commit.\n*\n"), 0o600)
		}
	}
	return nil
}

// readJSONL calls fn for each line that decodes; bad lines are skipped.
func readJSONL[T any](path string, fn func(T)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var v T
		if json.Unmarshal(sc.Bytes(), &v) == nil {
			fn(v)
		}
	}
}

func (r *Repo) events() []Event {
	var out []Event
	readJSONL(r.dir("state", "events.jsonl"), func(e Event) { out = append(out, e) })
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
func (w workTree) Read(p string) ([]byte, error) {
	return os.ReadFile(filepath.Join(w.root, filepath.FromSlash(p)))
}

// objTree reads blobs from the object database, for a commit or the index.
type objTree struct {
	root  string
	files []string
	blobs map[string]string // path -> object name
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   *bufio.Reader
}

func (o *objTree) Files() ([]string, error) { return o.files, nil }

// Read streams blobs through one long-lived `git cat-file --batch`.
func (o *objTree) Read(p string) ([]byte, error) {
	obj, ok := o.blobs[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	if o.cmd == nil {
		o.cmd = exec.Command("git", "-C", o.root, "cat-file", "--batch")
		o.cmd.Env = gitEnv()
		var err error
		if o.in, err = o.cmd.StdinPipe(); err != nil {
			return nil, err
		}
		stdout, err := o.cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		o.out = bufio.NewReader(stdout)
		if err := o.cmd.Start(); err != nil {
			o.cmd = nil
			return nil, err
		}
	}
	if _, err := fmt.Fprintln(o.in, obj); err != nil {
		o.Close()
		return nil, err
	}
	header, err := o.out.ReadString('\n')
	if err != nil {
		o.Close()
		return nil, err
	}
	f := strings.Fields(header)
	if len(f) != 3 {
		return nil, fmt.Errorf("cat-file: %s", strings.TrimSpace(header))
	}
	size, err := strconv.Atoi(f[2])
	if err != nil {
		return nil, err
	}
	buf := make([]byte, size+1) // content plus the trailing newline
	if _, err := io.ReadFull(o.out, buf); err != nil {
		o.Close() // the stream is out of step now; the next Read starts a fresh one
		return nil, err
	}
	return buf[:size], nil
}

func (o *objTree) Close() {
	if o.cmd != nil {
		o.in.Close()
		o.cmd.Wait()
		o.cmd = nil
	}
}

func commitTree(root, rev string) (*objTree, error) {
	out, err := git(root, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	t := &objTree{root: root, blobs: map[string]string{}}
	for _, rec := range strings.Split(out, "\x00") {
		// "<mode> blob <sha>\t<path>"
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) == 3 && f[1] == "blob" {
			t.files = append(t.files, path)
			t.blobs[path] = f[2]
		}
	}
	return t, nil
}

// indexTree is the staged content, as it will be committed.
func indexTree(root string, only map[string]bool) (*objTree, error) {
	out, err := git(root, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	t := &objTree{root: root, blobs: map[string]string{}}
	for _, rec := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok || (only != nil && !only[path]) {
			continue
		}
		if f := strings.Fields(meta); len(f) == 3 {
			t.files = append(t.files, path)
			t.blobs[path] = f[1]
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

func hasHead(root string) bool {
	_, err := git(root, "rev-parse", "--verify", "-q", "HEAD")
	return err == nil
}

// resolveCommit returns the full sha, or HS012.
func resolveCommit(root, ref string) (string, *HSError) {
	sha, err := git(root, "rev-parse", "--verify", "-q", ref+"^{commit}")
	if err != nil || sha == "" {
		why := "It is not a commit in this clone."
		if s, _ := git(root, "rev-parse", "--is-shallow-repository"); s == "true" {
			why = "The checkout is shallow, so older commits are missing."
		}
		return "", &HSError{Code: "HS012", Exit: 2, Message: "Cannot find " + ref + " in this clone", Why: why,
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

func nextLessonNumber(r *Repo) int {
	n := 0
	ents, _ := os.ReadDir(r.dir("lessons"))
	for _, e := range ents {
		name := strings.TrimSuffix(e.Name(), ".md")
		if v, err := strconv.Atoi(strings.TrimPrefix(name, "L-")); err == nil && v > n {
			n = v
		}
	}
	// Also past every id this repo has seen on the server, personal ones included:
	// their files live outside .hindsight/lessons.
	var st syncState
	if b, err := os.ReadFile(r.dir("state", "sync.json")); err == nil {
		json.Unmarshal(b, &st)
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
	return n + 1
}

// insideRoot is true when p, links resolved, is root or under it.
func insideRoot(root, p string) bool {
	rel, err := filepath.Rel(realPath(root), realPath(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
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
