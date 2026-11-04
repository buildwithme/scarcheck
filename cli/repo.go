package main

import (
	"bufio"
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

// Repo is a git work tree with a .hindsight folder.
type Repo struct {
	Root string
	Cfg  Config
}

func (r *Repo) dir(parts ...string) string {
	return filepath.Join(append([]string{r.Root, ".hindsight"}, parts...)...)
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

// openRepo finds the git root and its .hindsight folder and loads config.
func openRepo(dir string) (*Repo, *HSError) {
	root, herr := repoRoot(dir)
	if herr != nil {
		return nil, herr
	}
	r := &Repo{Root: root, Cfg: defaultConfig()}
	d, err := r.files()
	if err != nil {
		return nil, refusalErr("HS030", ".hindsight/config.toml", err)
	}
	agentAllow := false
	for _, f := range []string{"config.toml", "config.local.toml"} {
		if f == "config.local.toml" {
			agentAllow = r.Cfg.Guards.AgentAllow
		}
		b, err := d.readIn(".hindsight/"+f, 256<<10, noLinks)
		switch {
		case f == "config.toml" && errors.Is(err, fs.ErrNotExist):
			return nil, &HSError{Code: "HS003", Exit: 3, Message: "This repo is not set up for Hindsight",
				Why: "There is no .hindsight/ in " + visible(tilde(root)) + ".",
				Fix: []string{"hs init, or -C <dir> to a repo that is set up"}}
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, refusalErr("HS030", "", err)
		}
		// Decoding the local file over the shared one overrides only the keys it sets.
		if _, err := toml.Decode(string(b), &r.Cfg); err != nil {
			return nil, &HSError{Code: "HS030", Exit: 2, Message: ".hindsight/" + f + " does not parse",
				Why: visible(err.Error()), Fix: []string{"Fix that line, then run this again"}}
		}
	}
	// agent_allow is a team decision: only the committed file, where a change shows in review, sets it.
	// An untracked config.local.toml (which an agent could write) cannot turn it on.
	r.Cfg.Guards.AgentAllow = agentAllow
	return r, nil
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

// writeAtomic writes via a temp file in the same folder, then renames.
// A symlink is followed, so the file it points to is updated and the link stays.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	return writeLocked(path, data, mode)
}

// writeHook writes a git hook. Unlike writeAtomic it never follows a link at path (the rename
// replaces the link), and the file gets exactly mode, set on the open file. With keep, the old
// hook is first renamed to keep, as one step for Ctrl-C.
func writeHook(path, keep string, data []byte, mode os.FileMode) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	if keep != "" {
		if err := os.Rename(path, keep); err != nil {
			return err
		}
		wrote++
	}
	return writeTemp(path, data, mode)
}

func writeLocked(path string, data []byte, mode os.FileMode) error {
	if err := stateLink(path); err != nil {
		return err
	}
	path, err := resolveLink(path)
	if err != nil {
		return err
	}
	if st, err := os.Lstat(path); err == nil {
		mode = st.Mode().Perm()
	} else {
		mode &^= umask
	}
	return writeTemp(path, data, mode)
}

// writeTemp writes a temp file in path's folder with mode, then renames it over path. After a
// memory stop it writes nothing.
func writeTemp(path string, data []byte, mode os.FileMode) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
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

// removeFile deletes a file hs wrote, unless a memory stop came first.
func removeFile(path string) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	return os.Remove(path)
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
	d, err := r.files()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(v)
	return d.appendIn(rel, append(b, '\n'))
}

// ensureDir creates rel with noLinks, 0700; under .hindsight/state it also drops a "*" .gitignore
// at the state root. When both are there it makes nothing; after a memory stop it refuses.
func ensureDir(r *Repo, rel string) error {
	d, err := r.files()
	if err != nil {
		return err
	}
	return d.mkdirIn(rel, 0o700)
}

// readJSONL calls fn for each line that decodes; bad lines are skipped. A refused file reads as
// empty, with a warning in a typed command; it is read up to its size at the open.
func readJSONL[T any](r *Repo, rel string, fn func(T)) {
	d, err := r.files()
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

// maxTreeLink is the longest link target a tree's link entry may hold, as Linux allows.
const maxTreeLink = 4095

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
			b, err := o.object(cur)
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
		o.Close() // the stream is out of step now; the next Read starts a fresh one
	}
	return data, err
}

func (o *objTree) Close() {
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
	d, err := r.files()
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
	if errors.As(err, &fr) || errors.As(err, &pe) || errors.As(err, &herr) {
		return err
	}
	return &fs.PathError{Op: "read", Path: rel, Err: err}
}

// insideRoot resolves p (resolveLink) and reports whether the file it names is root or below it,
// judged by os.SameFile on each folder above it, not by text, and not in the repo's git dir.
// Callers read and write the returned path, never p.
func insideRoot(root, p string) (string, bool) {
	real, err := resolveLink(p)
	return real, err == nil && within(real, root) && !inGitDir(root, real)
}

// inGitDir: real lies in the git dir or common dir of the repo at root, which git owns: a link
// there would let hs write git's config or a hook git runs. The repo is the one the command
// opened (gitRepoOf answers from its cache); outside a repo nothing is in a git dir.
func inGitDir(root, real string) bool {
	r, err := gitRepoOf(root)
	return err == nil && (within(real, r.gitDir) || within(real, r.common))
}

// repoFile is insideRoot that refuses: a committed link must not let hs read or change a file
// elsewhere on the machine, or in the repo's git dir. name is how the message shows p.
func repoFile(root, p, name string) (string, *HSError) {
	real, err := resolveLink(p)
	if err != nil {
		return "", &HSError{Code: "HS020", Exit: 1, Message: visible(name) + " cannot be followed, so it was not changed", Why: visible(err.Error())}
	}
	if !within(real, root) {
		return "", outsideRepoErr(name, real)
	}
	if inGitDir(root, real) {
		return "", &HSError{Code: "HS020", Exit: 1, Message: visible(name) + " links into the repo's git folder, so it was not changed",
			Why: "It points to " + visible(tilde(real)) + ".", Fix: []string{"Replace the link with a file, or point it at a file in the work tree"}}
	}
	return real, nil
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
