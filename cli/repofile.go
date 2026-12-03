package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// linkRule says what a walk does with a link at a part of rel.
type linkRule int

const (
	noLinks     linkRule = iota // a link at any part is refused
	inRepoLinks                 // a relative link that stays in the repo is followed
	checkRead                   // inRepoLinks, and a path into .scarcheck is missing (errIntoHS)
)

// fileRefused is a repo file the layer will not read or write, and why.
type fileRefused struct{ Rel, Reason string }

func (e *fileRefused) Error() string { return e.Rel + " " + e.Reason }

// The reasons a fileRefused gives, besides reasonOver and reasonOpen.
const (
	reasonNotRegular = "is not a regular file"
	reasonAbsLink    = "is an absolute link; make it relative"
	reasonLeaves     = "is a link that leaves the repo"
	reasonBadLink    = "is a link scar cannot read"
	reasonGit        = "links into the repo's git folder"
	reasonHS         = "links into .scarcheck"
	reasonHSLink     = "is a link, and scar reads and writes .scarcheck files only where they are"
	reasonLink       = "is a link"
	reasonHardLink   = "has more than one name (a hard link)"
	reasonTooMany    = "has too many parts or links"
	reasonSwapped    = "changed while scar opened it"
	reasonManyNames  = "holds more than 10000 entries" // maxNames
)

// errSwapped: the file or folder opened is not the one fstatat showed, so another was swapped in.
var errSwapped = errors.New(reasonSwapped)

// errManyNames: a folder listed holds more than maxNames entries, and the rest were not read.
var errManyNames = errors.New(reasonManyNames)

// errIntoHS: a check read's path leads into .scarcheck, through a link. Every reader takes it as
// missing (fs.ErrNotExist); a check counts it, with reasonHS, for a lesson whose paths name the path.
var errIntoHS = fmt.Errorf("%s: %w", reasonHS, fs.ErrNotExist)

func reasonOver(max int64) string { return "is over " + sizeText(int(max)) }

func reasonOpen(err error) string {
	if errors.Is(err, errSwapped) {
		return reasonSwapped
	}
	if errors.Is(err, errManyNames) {
		return reasonManyNames
	}
	return "cannot be opened: " + errText(err)
}

// errText is an OS error number's text, without the path a PathError holds.
func errText(err error) string {
	var n syscall.Errno
	if errors.As(err, &n) {
		return n.Error()
	}
	return err.Error()
}

// The limits of one walk, of a stream and of a folder listing.
const (
	maxParts  = 1024 // names held at once, the open folders included
	maxSteps  = 4096 // names looked up in all, links' targets included
	maxLinks  = 40
	maxStream = 64 << 20
	maxName   = 255   // the longest name macOS and Linux take, in bytes
	maxNames  = 10000 // entries a listing takes
	nameChunk = 256   // names a listing reads at a time
)

// stateIgnoreText is the .gitignore at the top of .scarcheck/state, as ensureDir writes it.
const stateIgnoreText = "# Local only: prompts, commands and hook logs. Never commit.\n*\n"

// Test seams: nil in production.
var (
	repoFileSeam  func(rel string)  // between the last name's fstatat and its open, create or rename
	repoEnterSeam func(name string) // between a folder's fstatat and its open
	repoDirSeam   func(path string) // after a walk opened a folder; path is below the walk's base
	repoLogSeam   func(rel string)  // after withLog opened the log, before it locks it
	repoNamesSeam func(n int)       // after each chunk a listing reads, with its number of names
)

// The state logs that rotate, hooks.jsonl and events.jsonl (docs/specs/hands-off-p1e-budgets.md,
// slice 5). Test seams: production code never changes them.
var (
	logRotateAt int64 = 4 << 20 // a log of this size or more is renamed to <name>.1 before the next append
	logTail     int64 = 8 << 20 // a reader reads each of a log's two files in its last logTail bytes
)

// Test seams, called in test builds only: logRotateSeam at two steps of a rotation, "lock" once
// appendLog found the log big enough and before it tries the lock, "rename" after the fold and
// before the rename; logReadSeam with each read of a log reader and its bytes.
var (
	logRotateSeam func(rel, step string)
	logReadSeam   func(rel string, n int)
)

// --- the system calls, each retried on EINTR, each open with O_CLOEXEC ---

// eintr runs f again while the OS cuts it short with EINTR, as Go's os package does.
func eintr(f func() error) error {
	for {
		if err := f(); err != syscall.EINTR {
			return err
		}
	}
}

// atName refuses a name holding / or NUL: openat follows a link in the middle of a/b even with O_NOFOLLOW.
func atName(name string) error {
	if name == "" || strings.ContainsAny(name, "/\x00") {
		return syscall.EINVAL
	}
	return nil
}

func openAt(dirfd int, name string, flags int, mode uint32) (fd int, err error) {
	if err := atName(name); err != nil {
		return -1, err
	}
	err = eintr(func() (err error) { fd, err = rawOpenat(dirfd, name, flags|syscall.O_CLOEXEC, mode); return })
	return fd, err
}

// statAt is fstatat without following a link at name.
func statAt(dirfd int, name string, st *syscall.Stat_t) error {
	if err := atName(name); err != nil {
		return err
	}
	return eintr(func() error { return rawFstatat(dirfd, name, st) })
}

func readlinkAt(dirfd int, name string, buf []byte) (n int, err error) {
	if err := atName(name); err != nil {
		return 0, err
	}
	err = eintr(func() (err error) { n, err = rawReadlinkat(dirfd, name, buf); return })
	return n, err
}

func mkdirAt(dirfd int, name string, mode uint32) error {
	if err := atName(name); err != nil {
		return err
	}
	return eintr(func() error { return rawMkdirat(dirfd, name, mode) })
}

func renameAt(dirfd int, from, to string) error {
	if err := atName(from); err != nil {
		return err
	}
	if err := atName(to); err != nil {
		return err
	}
	return eintr(func() error { return rawRenameat(dirfd, from, dirfd, to) })
}

func unlinkAt(dirfd int, name string) error {
	if err := atName(name); err != nil {
		return err
	}
	return eintr(func() error { return rawUnlinkat(dirfd, name) })
}

func fstat(fd int, st *syscall.Stat_t) error {
	return eintr(func() error { return syscall.Fstat(fd, st) })
}

func writeAll(fd int, b []byte) error {
	for len(b) > 0 {
		var n int
		if err := eintr(func() (err error) { n, err = syscall.Write(fd, b); return }); err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// fileReader reads an open file from its start for at most left bytes, so a file that grows is not read past that.
type fileReader struct {
	fd        int
	off, left int64
}

func (r *fileReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	var n int
	err := eintr(func() (err error) { n, err = syscall.Pread(r.fd, p, r.off); return })
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		r.left = 0
		return 0, io.EOF
	}
	r.off, r.left = r.off+int64(n), r.left-int64(n)
	return n, nil
}

func (r *fileReader) Close() error {
	if r.fd < 0 {
		return nil
	}
	err := syscall.Close(r.fd)
	r.fd = -1
	return err
}

// fileID is a file's device and inode: the layer tells folders apart by it, never by name.
type fileID struct{ dev, ino uint64 }

func idOf(st *syscall.Stat_t) fileID { return fileID{uint64(st.Dev), uint64(st.Ino)} }

func isDirStat(st *syscall.Stat_t) bool { return st.Mode&syscall.S_IFMT == syscall.S_IFDIR }

// statInfo is an fs.FileInfo from fstatat; Sys is the *syscall.Stat_t, as with os.Lstat.
type statInfo struct {
	name string
	st   syscall.Stat_t
}

func (s *statInfo) Name() string       { return s.name }
func (s *statInfo) Size() int64        { return s.st.Size }
func (s *statInfo) ModTime() time.Time { return statMtime(&s.st) }
func (s *statInfo) IsDir() bool        { return isDirStat(&s.st) }
func (s *statInfo) Sys() any           { return &s.st }

func (s *statInfo) Mode() fs.FileMode {
	m := fs.FileMode(s.st.Mode & 0o777)
	switch s.st.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		m |= fs.ModeDir
	case syscall.S_IFLNK:
		m |= fs.ModeSymlink
	case syscall.S_IFIFO:
		m |= fs.ModeNamedPipe
	case syscall.S_IFSOCK:
		m |= fs.ModeSocket
	case syscall.S_IFCHR:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case syscall.S_IFBLK:
		m |= fs.ModeDevice
	}
	if s.st.Mode&syscall.S_ISUID != 0 {
		m |= fs.ModeSetuid
	}
	if s.st.Mode&syscall.S_ISGID != 0 {
		m |= fs.ModeSetgid
	}
	if s.st.Mode&syscall.S_ISVTX != 0 {
		m |= fs.ModeSticky
	}
	return m
}

type dirEntry struct{ info *statInfo }

func (e dirEntry) Name() string               { return e.info.name }
func (e dirEntry) IsDir() bool                { return e.info.IsDir() }
func (e dirEntry) Type() fs.FileMode          { return e.info.Mode().Type() }
func (e dirEntry) Info() (fs.FileInfo, error) { return e.info, nil }

func notExist(rel string) error { return &fs.PathError{Op: "open", Path: rel, Err: syscall.ENOENT} }

func isFolder(rel string) error { return &fs.PathError{Op: "read", Path: rel, Err: syscall.EISDIR} }

// plainName: a name an at-call gets whole must be one plain part, not one like .git.
func plainName(n string) bool { return n != "." && n != ".." && atName(n) == nil && !likeGit(n) }

const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// openDir opens the folder name in dirfd and checks it is the file st shows, so a swap after the fstatat fails.
func openDir(dirfd int, name string, st *syscall.Stat_t) (int, error) {
	fd, err := openAt(dirfd, name, dirFlags, 0)
	if err != nil {
		return -1, err
	}
	var ost syscall.Stat_t
	if err := fstat(fd, &ost); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	if idOf(&ost) != idOf(st) {
		syscall.Close(fd)
		return -1, errSwapped
	}
	return fd, nil
}

// openParts opens the folder parts name below base, a folder at each part; base stays open.
func openParts(base int, parts []string) (int, error) {
	fd, cur := -1, base
	for _, p := range parts {
		if p == "" {
			continue
		}
		var st syscall.Stat_t
		var err error = syscall.EINVAL
		if p != "." && p != ".." {
			if err = statAt(cur, p, &st); err == nil && !isDirStat(&st) {
				err = syscall.ENOTDIR
			}
		}
		next := -1
		if err == nil {
			next, err = openDir(cur, p, &st)
		}
		if fd >= 0 {
			syscall.Close(fd)
		}
		if err != nil {
			return -1, err
		}
		fd, cur = next, next
	}
	if fd < 0 {
		return openAt(base, ".", dirFlags, 0)
	}
	return fd, nil
}

// openPath opens the folder p (absolute, links resolved) from / one part at a time, so a link at any part fails.
func openPath(p string) (int, error) {
	var root int
	err := eintr(func() (err error) {
		root, err = rawOpenat(atFdcwd, "/", dirFlags|syscall.O_CLOEXEC, 0)
		return
	})
	if err != nil {
		return -1, err
	}
	defer syscall.Close(root)
	return openParts(root, strings.Split(p, "/"))
}

// --- the top folder ---

// repoTop is one repo's top folder, open for the whole process, and the identities walks judge folders by.
type repoTop struct {
	path                     string // the top, links resolved by piece 1b
	fd, commonFd             int
	top, dotGit, git, common fileID
	hs                       fileID // .scarcheck, when it was there at the open
	hasHS                    bool
}

// repoDir is the repo's top level, where every read and write under the repo starts.
type repoDir struct {
	root  string
	mu    sync.Mutex
	t     *repoTop
	plain bool  // a workspace root outside git: walked from / by handles, with no repo check
	fail  error // every call fails with it: a borrowed home that is not the worktree's main checkout
}

var (
	repoDirsMu sync.Mutex
	repoDirs   = map[string]*repoDir{} // Repo.Root -> its layer
	repoTops   = map[string]*repoTop{} // the top -> its open folder, so each repo is opened once
	plainDirs  = map[string]*repoDir{} // a workspace root outside git -> its layer
)

// noGitID stands for the git folders a plain folder's top does not have: no file has it.
var noGitID = fileID{^uint64(0), ^uint64(0)}

// files is r's layer. Its first call opens the top at once, close to the repo check that found r,
// and a failure to open it is the error, here and from each later call, which tries again. The
// layer comes back with the error too, so a caller may go on and have each call report the failure
// for its own file. After a memory stop nothing is opened, so a write refused then needs no repo.
func (r *Repo) files() (*repoDir, error) {
	repoDirsMu.Lock()
	d := repoDirs[r.Root]
	if d == nil {
		d = &repoDir{root: r.Root}
		repoDirs[r.Root] = d
	}
	repoDirsMu.Unlock()
	if memoryStopped() != nil {
		return d, nil
	}
	_, err := d.ready("")
	return d, err
}

// homeOpenSeam runs in homeFiles before a borrowed home is opened (a test seam: nil in production).
var homeOpenSeam func(home string)

// homeFiles is the layer of r's Home, where every reader and writer of a .scarcheck/ path starts:
// opened as files() opens Root, and the same handle when Home is Root. A borrowed home is opened by
// handles from / and its .git, as fstatat shows it, must be the common dir piece 1b checked for
// Root: a main checkout swapped after openRepo's check is refused, and every call on the layer
// fails with that refusal (SC002), so no file of the swapped-in folder is read.
func (r *Repo) homeFiles() (*repoDir, error) {
	if r.Home == "" || r.Home == r.Root {
		return r.files()
	}
	td, err := r.files()
	if err != nil {
		return td, err
	}
	if homeOpenSeam != nil {
		homeOpenSeam(r.Home)
	}
	hd, err := (&Repo{Root: r.Home}).files()
	if err != nil || memoryStopped() != nil {
		return hd, err // after a memory stop nothing is opened, and every write is refused
	}
	tt, err := td.ready("")
	if err != nil {
		return td, err
	}
	ht, err := hd.ready("")
	if err != nil {
		return hd, err
	}
	if ht.dotGit != tt.common {
		fail := refuseRepo(tilde(sub(r.Home, ".git")) + " is not the common dir of " + tilde(r.Root))
		return &repoDir{root: r.Home, fail: fail}, fail
	}
	return hd, nil
}

// checkBorrowed is step 2 of section 1 for a borrowed home h of the worktree r.Root: the person
// owns the main checkout and its .scarcheck, as piece 1b requires of a top, and its .git, not
// followed, is a folder and the very common dir piece 1b checked for the worktree. The failure is
// SC002.
func (r *Repo) checkBorrowed(h pathHome) error {
	for _, p := range []string{h.home, sub(h.home, ".scarcheck")} {
		if why := ownedByYou(p); why != "" {
			return refuseRepo(why)
		}
	}
	d, err := r.files()
	if err != nil {
		return err
	}
	t, err := d.ready("")
	if err != nil {
		return err
	}
	fi, err := os.Lstat(sub(h.home, ".git"))
	if st, ok := statOf(fi); err != nil || !ok || !fi.IsDir() || idOf(st) != t.common {
		return refuseRepo(tilde(sub(h.home, ".git")) + " is not the common dir of " + tilde(r.Root))
	}
	return nil
}

// topID is the identity of the top r's layer opened.
func (r *Repo) topID() (fileID, error) {
	d, err := r.files()
	if err != nil {
		return fileID{}, err
	}
	t, err := d.ready("")
	if err != nil {
		return fileID{}, err
	}
	return t.top, nil
}

// rootFiles is the layer of a workspace root's top, opened as files() opens a repo's, without
// .scarcheck: inside a git repo after piece 1b's check on top, outside git walked from / by handles
// (section 3 of docs/specs/workspace.md).
func rootFiles(top string) (*repoDir, error) {
	if _, err := gitRepoOf(top); !errors.Is(err, errOutsideRepo) {
		return (&Repo{Root: top}).files()
	}
	repoDirsMu.Lock()
	d := plainDirs[top]
	if d == nil {
		d = &repoDir{root: top, plain: true}
		plainDirs[top] = d
	}
	repoDirsMu.Unlock()
	if memoryStopped() != nil {
		return d, nil
	}
	_, err := d.ready("")
	return d, err
}

// ready opens the top once, after piece 1b's repo check; rel is the file a failure is reported for.
func (d *repoDir) ready(rel string) (*repoTop, error) {
	if d.fail != nil {
		return nil, d.fail
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.t != nil {
		return d.t, nil
	}
	if d.plain {
		t, err := openPlain(d.root)
		if err != nil {
			if rel == "" {
				rel = tilde(d.root)
			}
			return nil, &fileRefused{rel, reasonOpen(err)}
		}
		d.t = t
		return t, nil
	}
	g, err := gitRepoOf(d.root)
	if err != nil {
		return nil, err
	}
	repoDirsMu.Lock()
	defer repoDirsMu.Unlock()
	if t := repoTops[g.top]; t != nil {
		d.t = t
		return t, nil
	}
	t, err := openTop(g)
	var herr *HSError
	if errors.As(err, &herr) {
		return nil, err
	}
	if err != nil {
		if rel == "" {
			rel = tilde(g.top) // files() asks for the top itself
		}
		return nil, &fileRefused{rel, reasonOpen(err)}
	}
	repoTops[g.top], d.t = t, t
	return t, nil
}

// openTop opens g's top, git folder and common folder, and requires the top's .git to be the entry piece 1b checked.
func openTop(g gitRepo) (*repoTop, error) {
	fd, err := openPath(g.top)
	if err != nil {
		return nil, err
	}
	t := &repoTop{path: g.top, fd: fd, commonFd: -1}
	if err := t.ids(g); err != nil {
		syscall.Close(t.fd)
		if t.commonFd >= 0 {
			syscall.Close(t.commonFd)
		}
		return nil, err
	}
	return t, nil
}

// openPlain opens a folder outside git as a top: walked from / with no link on the way, and with no
// git folder for a walk to stay out of.
func openPlain(p string) (*repoTop, error) {
	fd, err := openPath(p)
	if err != nil {
		return nil, err
	}
	var st syscall.Stat_t
	if err := fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return nil, err
	}
	t := &repoTop{path: p, fd: fd, commonFd: -1, top: idOf(&st), dotGit: noGitID, git: noGitID, common: noGitID}
	if statAt(fd, ".scarcheck", &st) == nil && isDirStat(&st) {
		t.hs, t.hasHS = idOf(&st), true
	}
	return t, nil
}

func (t *repoTop) ids(g gitRepo) error {
	var st syscall.Stat_t
	if err := fstat(t.fd, &st); err != nil {
		return err
	}
	t.top = idOf(&st)
	if top, ok := checkedTop(g.dotGit); !ok || !sameInode(&st, top) {
		return refuseRepo(tilde(g.top) + " changed after Scarcheck checked it")
	}
	if err := statAt(t.fd, ".git", &st); err != nil || !sameInode(&st, g.dotGit) {
		return refuseRepo(tilde(sub(g.top, ".git")) + " changed after Scarcheck checked it")
	}
	t.dotGit = idOf(&st)
	var err error
	if t.git, err = t.folder(g.gitDir, false); err != nil {
		return err
	}
	if t.common, err = t.folder(g.common, true); err != nil {
		return err
	}
	if statAt(t.fd, ".scarcheck", &st) == nil && isDirStat(&st) {
		t.hs, t.hasHS = idOf(&st), true
	}
	return nil
}

// folder opens p, relative to the top when it is inside it, and gives its identity; keep keeps it open as the common folder.
func (t *repoTop) folder(p string, keep bool) (fileID, error) {
	var fd int
	var err error
	if rest, ok := strings.CutPrefix(p, strings.TrimSuffix(t.path, "/")+"/"); ok {
		fd, err = openParts(t.fd, strings.Split(rest, "/"))
	} else {
		fd, err = openPath(p)
	}
	if err != nil {
		return fileID{}, err
	}
	var st syscall.Stat_t
	if err := fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return fileID{}, err
	}
	if p == sub(t.path, ".git") && idOf(&st) != t.dotGit {
		syscall.Close(fd)
		return fileID{}, refuseRepo(tilde(p) + " changed after Scarcheck checked it")
	}
	if keep {
		t.commonFd = fd
	} else {
		syscall.Close(fd)
	}
	return idOf(&st), nil
}

// --- the walk ---

// frame is one folder a walk holds open.
type frame struct {
	fd   int
	name string // its name in the folder below it on the stack
	kind int
}

const (
	plainDir = iota
	hsDir    // .scarcheck itself
	inHSDir  // a folder below .scarcheck, outside state
	stateDir // .scarcheck/state, or a folder below it
)

// step is one name a walk looks up: a part of rel, of a link's target, or of the hooks folder.
type step struct {
	name  string
	hooks bool // the hooks folder's own path: no link there, and the git folder may be entered
}

type walkOpts struct {
	mk       bool   // make missing folders
	dirMode  uint32 // their mode; 0755 when 0, and always 0700 under .scarcheck/state
	dirs     bool   // the last name is a folder to enter as well
	keepLink bool   // a link at the last name is the result itself, neither followed nor refused
	text     bool   // a missing folder ends the walk, the names below it kept as text
}

// walk goes down names one at a time from an open folder, each looked up and opened relative to the one before.
type walk struct {
	walkOpts
	t       *repoTop
	rel     string // what a refusal names
	rule    linkRule
	fromTop bool // the base is the top, not the common folder
	stack   []frame
	name    string // the last name, in the folder on top of the stack; "" when the result is that folder
	st      syscall.Stat_t
	exists  bool
	rest    []string
	links   int
	steps   int
	judged  bool // the names after a missing folder passed unseen, and no link has added names since
}

func (d *repoDir) walkIn(rel string, rule linkRule, o walkOpts) (*walk, error) {
	t, err := d.ready(rel)
	if err != nil {
		return nil, err
	}
	w := &walk{walkOpts: o, t: t, rel: rel, rule: rule, fromTop: true, stack: []frame{{fd: t.fd}}}
	var steps []step
	if rel != "" || !o.dirs {
		if steps, err = w.relSteps(rel); err != nil {
			return nil, err
		}
	}
	if err := w.run(steps); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

// relSteps splits a caller's rel; an empty part, . or .. there is refused.
func (w *walk) relSteps(rel string) ([]step, error) {
	parts := strings.Split(rel, "/")
	if len(parts) > maxParts {
		return nil, w.refuse(reasonTooMany)
	}
	out := make([]step, len(parts))
	for i, p := range parts {
		if p == "" || p == "." || p == ".." || atName(p) != nil {
			return nil, w.refuse(reasonOpen(syscall.EINVAL))
		}
		out[i] = step{name: p}
	}
	return out, nil
}

func (w *walk) run(q []step) error {
	for len(q) > 0 {
		s := q[0]
		q = q[1:]
		if w.steps++; w.steps > maxSteps {
			return w.refuse(reasonTooMany)
		}
		last := len(q) == 0
		cur := w.stack[len(w.stack)-1]
		switch s.name {
		case "", ".":
			if last {
				return w.self()
			}
			continue
		case "..":
			if len(w.stack) == 1 {
				return w.refuse(reasonLeaves) // above the top, even if the path comes back
			}
			w.pop()
			if last {
				return w.self()
			}
			continue
		}
		if !s.hooks && likeGit(s.name) {
			return w.refuse(reasonGit)
		}
		var st syscall.Stat_t
		err := statAt(cur.fd, s.name, &st)
		if err == syscall.ENOENT {
			switch {
			case last && !w.dirs:
				w.name = s.name
				return nil
			case slices.ContainsFunc(q, func(s step) bool { return s.name == ".." }):
				return w.refuse(reasonBadLink) // as resolveLink: nothing to go up from
			case !w.text && !w.mk:
				return notExist(w.rel)
			}
			if err := w.unseen(s, q); err != nil {
				return err
			}
			if w.text {
				w.name = s.name
				for _, r := range q {
					if r.name != "" && r.name != "." {
						w.rest = append(w.rest, r.name) // as the walk skips them, so the text is the file a write makes
					}
				}
				return nil
			}
			if err := w.mkdir(cur, s.name); err != nil {
				return err
			}
			err = statAt(cur.fd, s.name, &st)
		}
		if err != nil {
			return w.osErr(err)
		}
		switch st.Mode & syscall.S_IFMT {
		case syscall.S_IFLNK:
			if last && w.keepLink {
				return w.final(s.name, &st)
			}
			if s.hooks || w.rule == noLinks {
				return &fileRefused{w.below(s.name), w.linkReason(cur, s.name)} // the link is named, not the file asked for
			}
			t, err := w.target(cur.fd, s.name)
			if err != nil {
				return err
			}
			if q = append(t, q...); len(q)+len(w.stack)-1 > maxParts {
				return w.refuse(reasonTooMany)
			}
			w.judged = false
		case syscall.S_IFDIR:
			if last && !w.dirs {
				return w.final(s.name, &st)
			}
			if err := w.enter(s, &st, slices.ContainsFunc(q, func(s step) bool { return s.name == ".." })); err != nil {
				return err
			}
			if last {
				return w.self()
			}
		default:
			if last && !w.dirs {
				return w.final(s.name, &st)
			}
			return w.osErr(syscall.ENOTDIR)
		}
	}
	return w.self()
}

// unseen judges by name the names below the missing folder s, which no fstatat can show, before a
// write makes them or a key names them: a part like .git, .scarcheck made at the top where the rule
// refuses entering it, a name too long for the disk, and a folder where a file is asked for.
func (w *walk) unseen(s step, q []step) error {
	if w.judged {
		return nil
	}
	if !s.hooks && w.fromTop && len(w.stack) == 1 && likeName(s.name, ".scarcheck") {
		if err := w.intoHS(s); err != nil {
			return err
		}
	}
	for _, u := range append([]step{s}, q...) {
		switch {
		case !u.hooks && likeGit(u.name):
			return w.refuse(reasonGit)
		case len(u.name) > maxName:
			return w.refuse(reasonOpen(syscall.ENAMETOOLONG))
		}
	}
	if !w.dirs && len(q) > 0 && (q[len(q)-1].name == "" || q[len(q)-1].name == ".") {
		return isFolder(w.rel)
	}
	w.judged = true
	return nil
}

func (w *walk) linkReason(cur frame, name string) string {
	if cur.kind != plainDir || len(w.stack) == 1 && w.fromTop && strings.EqualFold(name, ".scarcheck") {
		return reasonHSLink
	}
	return reasonLink
}

// target is the link name's target as steps. readlinkat writes no NUL and cuts a longer target to
// the buffer's length without an error, so a target of readlinkSize-1 bytes or more is refused: the
// longest read is readlinkSize-2 bytes, as maxTreeLink takes in trees.
func (w *walk) target(dirfd int, name string) ([]step, error) {
	if w.links++; w.links > maxLinks {
		return nil, w.refuse(reasonTooMany)
	}
	buf := make([]byte, readlinkSize)
	n, err := readlinkAt(dirfd, name, buf)
	if err != nil {
		return nil, w.osErr(err)
	}
	if n <= 0 || n >= len(buf)-1 {
		return nil, w.refuse(reasonBadLink)
	}
	if buf[0] == '/' {
		return nil, w.refuse(reasonAbsLink)
	}
	parts := strings.Split(string(buf[:n]), "/")
	out := make([]step, len(parts))
	for i, p := range parts {
		out[i] = step{name: p}
	}
	return out, nil
}

// enter opens the folder s in the folder on top of the stack and pushes it, unless the rules refuse it;
// back: a .. is still to come, so the folders below stay open for it.
func (w *walk) enter(s step, st *syscall.Stat_t, back bool) error {
	cur := w.stack[len(w.stack)-1]
	id := idOf(st)
	if !s.hooks && (id == w.t.dotGit || id == w.t.git || id == w.t.common) {
		return w.refuse(reasonGit)
	}
	kind := plainDir
	switch {
	case cur.kind == hsDir && strings.EqualFold(s.name, "state"), cur.kind == stateDir:
		kind = stateDir
	case cur.kind != plainDir:
		kind = inHSDir
	case w.isHS(id):
		if err := w.intoHS(s); err != nil {
			return err
		}
		kind = hsDir
	}
	if repoEnterSeam != nil {
		repoEnterSeam(s.name)
	}
	fd, err := openDir(cur.fd, s.name, st)
	if err != nil {
		return w.osErr(err)
	}
	w.stack = append(w.stack, frame{fd: fd, name: s.name, kind: kind})
	if below := &w.stack[len(w.stack)-2]; w.rule == noLinks && !back && len(w.stack) > 2 {
		syscall.Close(below.fd) // no link and no .. to come, so nothing comes back to it; the base stays open
		below.fd = -1
	}
	if kind == stateDir && cur.kind == hsDir && w.mk {
		if err := w.stateIgnore(fd); err != nil {
			return err
		}
	}
	if repoDirSeam != nil {
		repoDirSeam(w.path())
	}
	return nil
}

// isHS: id is .scarcheck, as the top held it at its open or holds it now (scar init makes it later).
func (w *walk) isHS(id fileID) bool {
	if w.t.hasHS && id == w.t.hs {
		return true
	}
	var st syscall.Stat_t
	return w.fromTop && len(w.stack) == 1 && statAt(w.t.fd, ".scarcheck", &st) == nil && idOf(&st) == id
}

// intoHS is the rule for a walk that enters .scarcheck; a check read takes it as missing (errIntoHS).
func (w *walk) intoHS(s step) error {
	switch {
	case s.hooks || w.rule == noLinks:
		return nil
	case w.rule == checkRead && w.fromTop && len(w.stack) == 1:
		return &fs.PathError{Op: "open", Path: w.rel, Err: errIntoHS}
	}
	return w.refuse(reasonHS)
}

// final makes name, which st shows, the result, unless it is the git folder, the top's .git or .scarcheck.
func (w *walk) final(name string, st *syscall.Stat_t) error {
	w.name, w.st, w.exists = name, *st, true
	id := idOf(st)
	if id == w.t.dotGit || id == w.t.git || id == w.t.common {
		return w.refuse(reasonGit)
	}
	if isDirStat(st) && w.stack[len(w.stack)-1].kind == plainDir && w.isHS(id) {
		return w.intoHS(step{name: name})
	}
	return nil
}

// self makes the folder on top of the stack the result.
func (w *walk) self() error {
	w.name, w.exists = "", true
	if err := fstat(w.dir(), &w.st); err != nil {
		return w.osErr(err)
	}
	return nil
}

func (w *walk) mkdir(cur frame, name string) error {
	mode := w.dirMode
	if mode == 0 {
		mode = 0o755
	}
	if cur.kind == stateDir || cur.kind == hsDir && strings.EqualFold(name, "state") {
		mode = 0o700
	}
	if err := mkdirAt(cur.fd, name, mode); err != nil && err != syscall.EEXIST {
		return &fs.PathError{Op: "mkdir", Path: w.rel, Err: err}
	}
	return nil
}

// stateIgnore drops the "*" .gitignore at the top of .scarcheck/state, as ensureDir does, so no state file is committed.
func (w *walk) stateIgnore(dirfd int) error {
	var st syscall.Stat_t
	if statAt(dirfd, ".gitignore", &st) != syscall.ENOENT {
		return nil
	}
	fd, err := openAt(dirfd, ".gitignore", syscall.O_CREAT|syscall.O_EXCL|syscall.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err == syscall.EEXIST {
		return nil
	}
	if err != nil {
		return &fs.PathError{Op: "create", Path: ".scarcheck/state/.gitignore", Err: err}
	}
	err = writeAll(fd, []byte(stateIgnoreText))
	if cerr := syscall.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		return &fs.PathError{Op: "write", Path: ".scarcheck/state/.gitignore", Err: err}
	}
	return nil
}

func (w *walk) pop() {
	if fd := w.dir(); fd >= 0 {
		syscall.Close(fd)
	}
	w.stack = w.stack[:len(w.stack)-1]
}

// close closes the folders the walk opened; its base stays open for the process.
func (w *walk) close() {
	for len(w.stack) > 1 {
		w.pop()
	}
}

func (w *walk) dir() int { return w.stack[len(w.stack)-1].fd }

// path is the result below the walk's base, as text.
func (w *walk) path() string {
	var parts []string
	for _, f := range w.stack[1:] {
		parts = append(parts, f.name)
	}
	if w.name != "" {
		parts = append(parts, w.name)
	}
	return strings.Join(append(parts, w.rest...), "/")
}

func (w *walk) refuse(reason string) error { return &fileRefused{w.rel, reason} }

// below is name in the folder on top of the stack, as a path below the walk's base: with no link
// followed, that is where the name is.
func (w *walk) below(name string) string {
	parts := make([]string, 0, len(w.stack))
	for _, f := range w.stack[1:] {
		parts = append(parts, f.name)
	}
	return strings.Join(append(parts, name), "/")
}

// osErr: a missing file is fs.ErrNotExist; any other OS error refuses the file.
func (w *walk) osErr(err error) error {
	if err == syscall.ENOENT {
		return notExist(w.rel)
	}
	return w.refuse(reasonOpen(err))
}

// regular: the result is a regular file of at most max bytes (max < 0: any size).
func (w *walk) regular(max int64) error {
	switch {
	case !w.exists:
		return notExist(w.rel)
	case isDirStat(&w.st):
		return isFolder(w.rel)
	case w.st.Mode&syscall.S_IFMT != syscall.S_IFREG:
		return w.refuse(reasonNotRegular)
	case max >= 0 && w.st.Size > max:
		return w.refuse(reasonOver(max))
	}
	return nil
}

// openFile opens the result, which fstatat showed as a regular file, and checks the open file is that one and still fits.
func (w *walk) openFile(flags int, max int64) (int, error) {
	if err := w.regular(max); err != nil {
		return -1, err
	}
	if repoFileSeam != nil {
		repoFileSeam(w.rel)
	}
	fd, err := openAt(w.dir(), w.name, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return -1, w.osErr(err)
	}
	id := idOf(&w.st)
	err = fstat(fd, &w.st)
	if err == nil {
		err = w.regular(max)
	} else {
		err = w.osErr(err)
	}
	if err == nil && idOf(&w.st) != id {
		err = w.refuse(reasonSwapped)
	}
	if err != nil {
		syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}

// read reads the result, a regular file of at most max bytes.
func (w *walk) read(max int64) ([]byte, error) {
	fd, err := w.openFile(syscall.O_RDONLY, max)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	return w.readOpen(fd, max)
}

// readOpen reads fd, the result openFile opened, of at most max bytes.
func (w *walk) readOpen(fd int, max int64) ([]byte, error) {
	b, err := io.ReadAll(&fileReader{fd: fd, left: max + 1})
	if err != nil {
		return nil, w.refuse(reasonOpen(err))
	}
	if int64(len(b)) > max {
		return nil, w.refuse(reasonOver(max))
	}
	return b, nil
}

// replace writes data to a new temp file in the result's folder, sets perm on the open file, syncs it and renames it over the name.
func (w *walk) replace(data []byte, perm uint32) error {
	dir := w.dir()
	tmp, err := w.temp(data, perm)
	if err != nil {
		return err
	}
	if repoFileSeam != nil {
		repoFileSeam(w.rel)
	}
	if err := renameAt(dir, tmp, w.name); err != nil {
		unlinkAt(dir, tmp)
		return &fs.PathError{Op: "write", Path: w.rel, Err: err}
	}
	return nil
}

// unlink removes the result, a file or a link itself; a folder is refused with EISDIR on every system.
func (w *walk) unlink() error {
	switch {
	case !w.exists:
		return notExist(w.rel)
	case w.name == "" || isDirStat(&w.st):
		return isFolder(w.rel)
	}
	if err := unlinkAt(w.dir(), w.name); err == syscall.ENOENT {
		return notExist(w.rel)
	} else if err != nil {
		return &fs.PathError{Op: "remove", Path: w.rel, Err: err}
	}
	return nil
}

func (w *walk) rename(oldName, newName string) error {
	if !plainName(oldName) || !plainName(newName) {
		return w.refuse(reasonOpen(syscall.EINVAL))
	}
	if err := renameAt(w.dir(), oldName, newName); err == syscall.ENOENT {
		return notExist(path.Join(w.rel, oldName))
	} else if err != nil {
		return &fs.PathError{Op: "rename", Path: path.Join(w.rel, oldName), Err: err}
	}
	return nil
}

// --- the calls ---

func (d *repoDir) readIn(rel string, max int64, rule linkRule) ([]byte, error) {
	if max < 0 {
		return nil, &fileRefused{rel, reasonOpen(syscall.EINVAL)} // every read has a limit
	}
	w, err := d.walkIn(rel, rule, walkOpts{})
	if err != nil {
		return nil, err
	}
	defer w.close()
	return w.read(max)
}

// readCheck reads rel for a check as readIn does with checkRead, links followed inside the repo and
// a path into .scarcheck missing, but first hands open the file's key: the device and inode of the
// walk's last fstatat. When open says no, nothing is opened and the data is nil. Once the file is
// open and still the one the walk found, size sees its size at the open and can refuse the read
// with its error.
func (d *repoDir) readCheck(rel string, max int64, open func(id fileID) bool, size func(n int64) error) ([]byte, error) {
	if max < 0 {
		return nil, &fileRefused{rel, reasonOpen(syscall.EINVAL)} // every read has a limit
	}
	w, err := d.walkIn(rel, checkRead, walkOpts{})
	if err != nil {
		return nil, err
	}
	defer w.close()
	if err := w.regular(max); err != nil {
		return nil, err
	}
	if !open(idOf(&w.st)) {
		return nil, nil
	}
	fd, err := w.openFile(syscall.O_RDONLY, max)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	if err := size(w.st.Size); err != nil {
		return nil, err
	}
	return w.readOpen(fd, max)
}

// openIn streams a state file up to its size at the open, at most 64 MB: lines appended later are not read.
func (d *repoDir) openIn(rel string, max int64) (io.ReadCloser, error) {
	if max < 0 || max > maxStream {
		max = maxStream
	}
	w, err := d.walkIn(rel, noLinks, walkOpts{})
	if err != nil {
		return nil, err
	}
	defer w.close()
	fd, err := w.openFile(syscall.O_RDONLY, max)
	if err != nil {
		return nil, err
	}
	return &fileReader{fd: fd, left: w.st.Size}, nil
}

func (d *repoDir) statIn(rel string, rule linkRule) (fs.FileInfo, error) {
	w, err := d.walkIn(rel, rule, walkOpts{})
	if err != nil {
		return nil, err
	}
	defer w.close()
	if !w.exists {
		return nil, notExist(rel)
	}
	return &statInfo{path.Base(rel), w.st}, nil
}

// listIn lists the folder rel by name, each entry as fstatat shows it, a link itself; a folder of
// more than maxNames entries is refused.
func (d *repoDir) listIn(rel string, rule linkRule) ([]fs.DirEntry, error) {
	w, err := d.walkIn(rel, rule, walkOpts{dirs: true})
	if err != nil {
		return nil, err
	}
	defer w.close()
	fd, err := openAt(w.dir(), ".", dirFlags, 0)
	if err != nil {
		return nil, w.osErr(err)
	}
	names, err := namesOf(fd)
	if err != nil {
		return nil, w.refuse(reasonOpen(err))
	}
	out := make([]fs.DirEntry, 0, len(names))
	for _, n := range names {
		var st syscall.Stat_t
		if err := statAt(w.dir(), n, &st); err == syscall.ENOENT {
			continue // removed while listed
		} else if err != nil {
			return nil, w.refuse(reasonOpen(err))
		}
		out = append(out, dirEntry{&statInfo{n, st}})
	}
	return out, nil
}

// resolveIn is the path below the top, slash-separated, of the file rel's links lead to.
func (d *repoDir) resolveIn(rel string, rule linkRule) (string, error) {
	w, err := d.walkIn(rel, rule, walkOpts{text: true})
	if err != nil {
		return "", err
	}
	defer w.close()
	return w.path(), nil
}

// writeIn replaces rel through a temp file; under inRepoLinks the file the links lead to gets the bytes and the links stay.
func (d *repoDir) writeIn(rel string, data []byte, mode os.FileMode, rule linkRule) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	return d.writeHeld(rel, data, mode, rule)
}

// writeHeld is writeIn's write, for a caller that holds writeMu and checked the memory stop.
func (d *repoDir) writeHeld(rel string, data []byte, mode os.FileMode, rule linkRule) error {
	w, err := d.walkIn(rel, rule, walkOpts{mk: true})
	if err != nil {
		return err
	}
	defer w.close()
	perm := uint32((mode &^ umask).Perm())
	if w.exists {
		if err := w.regular(-1); err != nil {
			return err
		}
		perm = uint32(w.st.Mode & 0o777)
	}
	if err := w.replace(data, perm); err != nil {
		return err
	}
	if w.stack[len(w.stack)-1].kind != stateDir {
		wrote++ // the local record is not a file the user asked for
	}
	return nil
}

// createIn makes rel with noLinks and never replaces a file there: a temp file in the folder, as
// writeIn writes one, linked to the name with linkat, then removed. A name that exists is
// fs.ErrExist; a disk that refuses hard links fails (section 9 of docs/specs/workspace.md).
func (d *repoDir) createIn(rel string, data []byte, mode os.FileMode) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	w, err := d.walkIn(rel, noLinks, walkOpts{mk: true})
	if err != nil {
		return err
	}
	defer w.close()
	switch {
	case w.exists && isDirStat(&w.st):
		return isFolder(rel)
	case w.exists:
		return &fs.PathError{Op: "create", Path: rel, Err: syscall.EEXIST}
	}
	dir := w.dir()
	tmp, err := w.temp(data, uint32((mode &^ umask).Perm()))
	if err != nil {
		return err
	}
	if repoFileSeam != nil {
		repoFileSeam(rel)
	}
	var lerr error
	if repoLinkSeam != nil {
		lerr = repoLinkSeam(rel)
	}
	if lerr == nil {
		lerr = eintr(func() error { return rawLinkat(dir, tmp, dir, w.name) })
	}
	unlinkAt(dir, tmp)
	switch {
	case lerr == nil:
		wrote++
		return nil
	case lerr == syscall.EEXIST:
		return &fs.PathError{Op: "create", Path: rel, Err: syscall.EEXIST}
	case lerr == syscall.EPERM || lerr == syscall.ENOTSUP || lerr == syscall.EOPNOTSUPP:
		return &HSError{Code: "SC015", Exit: 1, Message: "This disk cannot create a lesson file without replacing one",
			Why: visible(rel) + ": the disk refuses a second name for a file (" + errText(lerr) + "), which scar needs so two runs never write one id.",
			Fix: []string{"Keep the repo on a disk that takes hard links (APFS, ext4), then run this again"}}
	}
	return &fs.PathError{Op: "create", Path: rel, Err: lerr}
}

// repoLinkSeam, when set, is the error createIn's linkat gets instead of making the link (a test seam).
var repoLinkSeam func(rel string) error

// temp writes data to a new temp file in the result's folder with exactly perm, synced, and gives its name.
func (w *walk) temp(data []byte, perm uint32) (string, error) {
	dir := w.dir()
	var tmp string
	var fd int
	var err error
	for range 100 {
		tmp = ".hs-tmp-" + strconv.FormatUint(rand.Uint64(), 36)
		if fd, err = openAt(dir, tmp, syscall.O_CREAT|syscall.O_EXCL|syscall.O_WRONLY|syscall.O_NOFOLLOW, 0o600); err != syscall.EEXIST {
			break
		}
	}
	if err != nil {
		return "", &fs.PathError{Op: "create", Path: w.rel, Err: err}
	}
	err = writeAll(fd, data)
	if err == nil {
		err = eintr(func() error { return syscall.Fchmod(fd, perm) })
	}
	if err == nil {
		err = eintr(func() error { return rawFsync(fd) }) // a power cut must not leave an empty file behind the rename or link
	}
	if cerr := syscall.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		unlinkAt(dir, tmp)
		return "", &fs.PathError{Op: "write", Path: w.rel, Err: err}
	}
	return tmp, nil
}

func (d *repoDir) appendIn(rel string, data []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	fd, err := d.openLog(rel, syscall.O_WRONLY)
	if err != nil {
		return err
	}
	err = writeAll(fd, data)
	if cerr := syscall.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		return &fs.PathError{Op: "write", Path: rel, Err: err}
	}
	return nil
}

// appendLog appends data to the state log rel as appendIn does, and first rotates rel when it
// holds logRotateAt or more. The rotation runs under the flock of the file it renames, tried once
// without waiting, and only while rel is still that file (device and inode): fold keeps what the
// older rel.1 holds, rel is renamed to rel.1, replacing it, and data goes into a new rel. A lock
// another run holds, a fold that fails or a rename that fails leave rel as it is, and data goes
// into it; when another run rotated rel meanwhile, data goes into its new rel. Where flock is not
// supported (repofile_sys_other.go) nothing is rotated.
func (d *repoDir) appendLog(rel string, data []byte, fold *logFold) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	w, err := d.logWalk(rel)
	if err != nil {
		return err
	}
	defer w.close()
	fd, err := w.openLog(syscall.O_WRONLY)
	if err != nil {
		return err
	}
	var st syscall.Stat_t
	if fstat(fd, &st) == nil && st.Size >= logRotateAt {
		if fd, err = d.rotate(w, fd, idOf(&st), fold); err != nil {
			return err
		}
	}
	err = writeAll(fd, data)
	if cerr := syscall.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		return &fs.PathError{Op: "write", Path: rel, Err: err}
	}
	return nil
}

// logFold keeps what a rotation drops: fn reads the <name>.1 the rename is about to replace, as a
// log reader reads it, and gives the new bytes of the state file rel, written through a temp file.
type logFold struct {
	rel string
	fn  func(old io.Reader) ([]byte, error)
}

// rotate is appendLog's rotation of the log w found and opened at fd, the file id. It gives the
// file to append to, and closes the other.
func (d *repoDir) rotate(w *walk, fd int, id fileID, fold *logFold) (int, error) {
	if scartestBuild && logRotateSeam != nil {
		logRotateSeam(w.rel, "lock")
	}
	if eintr(func() error { return rawFlock(fd, syscall.LOCK_EX|syscall.LOCK_NB) }) != nil {
		return fd, nil // another run holds the lock, or there is no flock here
	}
	var st syscall.Stat_t
	if err := statAt(w.dir(), w.name, &st); err != nil || idOf(&st) != id {
		syscall.Close(fd) // another run rotated it: the record goes into the new file
		w.exists = false
		return w.openLog(syscall.O_WRONLY)
	}
	if fold != nil && d.foldLog(w.rel, fold) != nil {
		return fd, nil
	}
	if scartestBuild && logRotateSeam != nil {
		logRotateSeam(w.rel, "rename")
	}
	if renameAt(w.dir(), w.name, w.name+".1") != nil {
		return fd, nil
	}
	w.exists = false
	nfd, err := w.openLog(syscall.O_WRONLY)
	if err != nil {
		return fd, nil // the record goes into the old file, now rel.1, which readers read too
	}
	syscall.Close(fd)
	return nfd, nil
}

// foldLog writes what fold keeps of the rel.1 a rotation of rel is about to replace. A rel.1 no
// reader reads (missing, or refused) holds nothing to keep.
func (d *repoDir) foldLog(rel string, fold *logFold) error {
	old, err := d.tailIn(rel + ".1")
	if err != nil {
		return nil
	}
	defer old.Close()
	b, err := fold.fn(old)
	if err != nil {
		return err
	}
	return d.writeHeld(fold.rel, b, 0o600, noLinks)
}

// logReader reads a log file as tailIn opened it.
type logReader struct {
	fileReader
	rel string
	id  fileID
	cut bool // the window starts inside the file: its bytes up to the first newline are dropped
}

func (r *logReader) Read(p []byte) (int, error) {
	for {
		n, err := r.fileReader.Read(p)
		if scartestBuild && logReadSeam != nil {
			logReadSeam(r.rel, n)
		}
		if !r.cut || n == 0 {
			return n, err
		}
		if i := bytes.IndexByte(p[:n], '\n'); i >= 0 {
			r.cut = false
			if n = copy(p, p[i+1:n]); n > 0 {
				return n, err
			}
		}
		if err != nil {
			return 0, err
		}
	}
}

// tailIn opens the state file rel, of any size, to read as a log reader does: its last logTail
// bytes up to its size at the open, from the first line that starts in them.
func (d *repoDir) tailIn(rel string) (*logReader, error) {
	w, err := d.walkIn(rel, noLinks, walkOpts{})
	if err != nil {
		return nil, err
	}
	defer w.close()
	fd, err := w.openFile(syscall.O_RDONLY, -1)
	if err != nil {
		return nil, err
	}
	r := &logReader{fileReader: fileReader{fd: fd, left: w.st.Size}, rel: rel, id: idOf(&w.st)}
	if skip := w.st.Size - logTail; skip > 0 {
		r.off, r.left, r.cut = skip, logTail, true
	}
	return r, nil
}

// openLogs opens the two files of the log rel to read, in the order a reader reads them: rel.1,
// then rel, each as tailIn opens it. rel is opened first, so a rotation between the two opens
// shows one file twice, and it is read once. A missing file is left out; errs holds each other
// refusal.
func (d *repoDir) openLogs(rel string) (rs []io.ReadCloser, errs []error) {
	cur, err := d.tailIn(rel)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	old, err := d.tailIn(rel + ".1")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	if old != nil && cur != nil && old.id == cur.id {
		old.Close()
		old = nil
	}
	if old != nil {
		rs = append(rs, old)
	}
	if cur != nil {
		rs = append(rs, cur)
	}
	return rs, errs
}

// openLog opens the state file rel to append (acc is O_WRONLY or O_RDWR), made 0600 when missing; it must have one name.
func (d *repoDir) openLog(rel string, acc int) (int, error) {
	w, err := d.logWalk(rel)
	if err != nil {
		return -1, err
	}
	defer w.close()
	return w.openLog(acc)
}

// logWalk walks to the state file rel, making the folders that are missing.
func (d *repoDir) logWalk(rel string) (*walk, error) {
	if !strings.HasPrefix(rel, ".scarcheck/state/") {
		return nil, &fileRefused{rel, reasonOpen(syscall.EINVAL)}
	}
	return d.walkIn(rel, noLinks, walkOpts{mk: true})
}

// openLog opens the walk's result as d.openLog does.
func (w *walk) openLog(acc int) (int, error) {
	rel := w.rel
	flags := acc | syscall.O_APPEND | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	for tries := 0; !w.exists; tries++ {
		if repoFileSeam != nil {
			repoFileSeam(rel)
		}
		fd, err := openAt(w.dir(), w.name, flags|syscall.O_CREAT|syscall.O_EXCL, 0o600)
		if err == nil {
			return fd, nil
		}
		if err != syscall.EEXIST && err != syscall.ENOENT {
			return -1, &fs.PathError{Op: "create", Path: rel, Err: err}
		}
		if err != syscall.EEXIST || tries > 0 {
			return -1, w.osErr(err)
		}
		if err := w.restat(); err != nil {
			return -1, err
		}
	}
	fd, err := w.openFile(flags, -1)
	if err != nil {
		return -1, err
	}
	if w.st.Nlink != 1 {
		syscall.Close(fd) // an append writes through every name of the file
		return -1, w.refuse(reasonHardLink)
	}
	syscall.Fchmod(fd, 0o600) // a file made before 0600 was the rule is tightened too
	return fd, nil
}

// restat looks at the last name again, after a create found something there.
func (w *walk) restat() error {
	var st syscall.Stat_t
	err := statAt(w.dir(), w.name, &st)
	switch {
	case err == syscall.ENOENT:
		return nil
	case err != nil:
		return w.osErr(err)
	case st.Mode&syscall.S_IFMT == syscall.S_IFLNK:
		return w.refuse(w.linkReason(w.stack[len(w.stack)-1], w.name))
	}
	return w.final(w.name, &st)
}

// withLog runs fn with the log at rel locked (flock), so two parallel hooks never use the same record.
func (d *repoDir) withLog(rel string, fn func(records io.Reader, add func([]byte) error) error) error {
	fd, err := func() (int, error) {
		writeMu.Lock()
		defer writeMu.Unlock() // a panic in the open must not leave it held: crash() writes through it
		if err := memoryStopped(); err != nil {
			return -1, err
		}
		return d.openLog(rel, syscall.O_RDWR)
	}()
	if err != nil {
		return err
	}
	l := &heldLog{rd: fileReader{fd: fd}}
	defer l.close()
	if repoLogSeam != nil {
		repoLogSeam(rel)
	}
	if err := lockLog(fd); err != nil {
		return &fs.PathError{Op: "lock", Path: rel, Err: err}
	}
	var st syscall.Stat_t
	if err := fstat(fd, &st); err != nil {
		return &fileRefused{rel, reasonOpen(err)}
	}
	if st.Size > maxStream {
		return &fileRefused{rel, reasonOver(maxStream)}
	}
	l.rd.left = st.Size
	add := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := memoryStopped(); err != nil {
			return err
		}
		if err := l.write(b); err != nil {
			return &fs.PathError{Op: "write", Path: rel, Err: err}
		}
		return nil
	}
	return fn(l, add) // a heldLog has no Close, so fn cannot close the log
}

// heldLog is the log while withLog holds it. Once withLog returns, its reader and add fail: the
// file's number is closed, and a later open may have taken it for another file.
type heldLog struct {
	mu sync.Mutex
	rd fileReader // rd.fd is -1 once closed
}

func (l *heldLog) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rd.fd < 0 {
		return 0, fs.ErrClosed
	}
	return l.rd.Read(p)
}

func (l *heldLog) write(b []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rd.fd < 0 {
		return fs.ErrClosed
	}
	return writeAll(l.rd.fd, b)
}

func (l *heldLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rd.Close()
}

// lockLog takes the log's lock without waiting on it, tried every 20 ms for up to 1 s: a hook never waits on another process.
func lockLog(fd int) error {
	until := time.Now().Add(time.Second)
	for {
		err := rawFlock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == syscall.EINTR:
			continue
		case err != syscall.EWOULDBLOCK || time.Now().After(until):
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// removeIn deletes rel: under noLinks a link there itself, under inRepoLinks the file the links lead to.
func (d *repoDir) removeIn(rel string, rule linkRule) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	w, err := d.walkIn(rel, rule, walkOpts{keepLink: rule == noLinks})
	if err != nil {
		return err
	}
	defer w.close()
	return w.unlink()
}

// renameIn renames oldName to newName in the folder dirRel ("" is the top).
func (d *repoDir) renameIn(dirRel, oldName, newName string) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	w, err := d.walkIn(dirRel, noLinks, walkOpts{dirs: true})
	if err != nil {
		return err
	}
	defer w.close()
	return w.rename(oldName, newName)
}

// mkdirIn makes the missing folders of rel with mode (0700 under .scarcheck/state).
func (d *repoDir) mkdirIn(rel string, mode os.FileMode) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	w, err := d.walkIn(rel, noLinks, walkOpts{mk: true, dirs: true, dirMode: uint32(mode.Perm())})
	if err != nil {
		return err
	}
	w.close()
	return nil
}

// --- the hooks folder ---

// hooksDir is the folder git runs hooks from, as hooksFolder judges it, as names below the top or the common folder.
type hooksDir struct {
	dir    string   // the folder hooksFolder gave, for messages and for a global one's path
	parts  []string // the folder's names below its base
	common bool     // the base is the common folder, outside the top (a linked worktree, a submodule)
	global bool     // a core.hooksPath of the person's own outside the repo: used by path
}

// hooksDirOf takes the folder git gives as text, links not resolved, so a link on its path is refused by the walk.
// Only a core.hooksPath of the person's own is used by path; any other that is below neither base
// (a link on its path) is refused, and so is one of the person's own that a link leads into the repo.
func hooksDirOf(r *Repo) (hooksDir, error) {
	dir, p, own, err := hooksFolder(r.Root)
	h := hooksDir{dir: dir}
	if err != nil {
		return h, err
	}
	d, _ := r.files()
	t, err := d.ready("hooks")
	if err != nil {
		return h, err
	}
	var ok bool
	if h.parts, ok = partsBelow(p, t.top); ok {
		return h, nil
	}
	if h.parts, h.common = partsBelow(p, t.common); h.common {
		return h, nil
	}
	_, inTop := partsBelow(dir, t.top)
	_, inCommon := partsBelow(dir, t.common)
	if !own || inTop || inCommon {
		if l := linkOnPath(p); l != "" {
			return h, linkRefused(l)
		}
		if own {
			return h, linkRefused(p) // no folder above it is a link, so p is the one that leads into the repo
		}
		return h, &hooksRefused{hooksPathOutside}
	}
	h.global = true
	return h, nil
}

// linkOnPath is the last folder of p's path that is a link, the one that led p out of the repo or
// into it (a system alias such as macOS /var comes before it), or "" when none is.
func linkOnPath(p string) string {
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			if fi, err := os.Lstat(p[:i]); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
				return p[:i]
			}
		}
	}
	return ""
}

// partsBelow is p's names below the folder id, found by comparing each folder above p with it by identity, as within does.
func partsBelow(p string, id fileID) ([]string, bool) {
	segs := strings.Split(p, "/")
	for i := len(segs); i > 0; i-- {
		head := strings.Join(segs[:i], "/")
		if head == "" {
			head = "/"
		}
		fi, err := os.Lstat(head)
		if err != nil {
			continue
		}
		if st, ok := statOf(fi); !ok || idOf(st) != id {
			continue
		}
		var parts []string
		for _, s := range segs[i:] {
			if s != "" && s != "." {
				parts = append(parts, s)
			}
		}
		return parts, true
	}
	return nil, false
}

// rel is name in h as a refusal names it: below h's base, or its path in a folder of the person's own.
func (h hooksDir) rel(name string) string {
	if h.global {
		return sub(h.dir, name)
	}
	return strings.Join(append(slices.Clone(h.parts), name), "/")
}

// plain refuses a hook name that is not one plain part, on either branch: filepath.Join would clean a .. away.
func (h hooksDir) plain(names ...string) error {
	for _, n := range names {
		if !plainName(n) {
			return &fileRefused{h.rel(n), reasonOpen(syscall.EINVAL)}
		}
	}
	return nil
}

// hookWalk goes down h's folder from its base with noLinks, entering the git folder there only, then to name by rule.
// Callers check name with h.plain first.
func (d *repoDir) hookWalk(h hooksDir, name string, rule linkRule, o walkOpts) (*walk, error) {
	rel := h.rel(name)
	t, err := d.ready(rel)
	if err != nil {
		return nil, err
	}
	w := &walk{walkOpts: o, t: t, rel: rel, rule: rule, fromTop: !h.common, stack: []frame{{fd: t.fd}}}
	if h.common {
		w.stack[0].fd = t.commonFd
		w.rule = noLinks // a link at a hook outside the top is shown, not followed
	}
	steps := make([]step, 0, len(h.parts)+1)
	for _, p := range h.parts {
		steps = append(steps, step{name: p, hooks: true})
	}
	if name != "" || !o.dirs {
		steps = append(steps, step{name: name})
	}
	if err := w.run(steps); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

// readHookIn reads a hook; under inRepoLinks a link at name is followed from the hooks folder, .. included, as scar hooks status shows it.
func (d *repoDir) readHookIn(h hooksDir, name string, max int64, rule linkRule) ([]byte, error) {
	if err := h.plain(name); err != nil {
		return nil, err
	}
	if h.global {
		return readOutside(filepath.Join(h.dir, name), max)
	}
	w, err := d.hookWalk(h, name, rule, walkOpts{})
	if err != nil {
		return nil, err
	}
	defer w.close()
	return w.read(max)
}

// resolveHookIn is the file name leads to on the status walk, below the top; in a hooks folder outside the top it is that file's own path, and a link there is refused.
func (d *repoDir) resolveHookIn(h hooksDir, name string) (string, error) {
	if err := h.plain(name); err != nil {
		return "", err
	}
	if h.global {
		return filepath.Join(h.dir, name), nil
	}
	w, err := d.hookWalk(h, name, inRepoLinks, walkOpts{text: true})
	if err != nil {
		return "", err
	}
	defer w.close()
	if h.common {
		return filepath.Join(h.dir, name), nil
	}
	return w.path(), nil
}

// readOutside reads a hook in a folder of the person's own, without following a link at it or waiting on a FIFO.
func readOutside(p string, max int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, &fileRefused{p, reasonNotRegular}
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(b)) > max {
		return nil, &fileRefused{p, reasonOver(max)}
	}
	return b, err
}

// writeHookIn writes a hook with exactly mode, never through a link; with keep, the old hook is first renamed to keep, as one step for Ctrl-C.
func (d *repoDir) writeHookIn(h hooksDir, name, keep string, data []byte, mode os.FileMode) error {
	if err := h.plain(name); err != nil {
		return err
	}
	if keep != "" {
		if err := h.plain(keep); err != nil {
			return err
		}
	}
	if h.global {
		if keep != "" {
			keep = filepath.Join(h.dir, keep)
		}
		return writeGlobalHook(filepath.Join(h.dir, name), keep, data, mode)
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	w, err := d.hookWalk(h, name, noLinks, walkOpts{mk: true})
	if err != nil {
		return err
	}
	defer w.close()
	if w.exists {
		if err := w.regular(-1); err != nil {
			return err
		}
	}
	if keep != "" {
		if err := w.keep(keep); err != nil {
			return err
		}
		wrote++
	}
	if err := w.replace(data, uint32(mode.Perm())); err != nil {
		return err
	}
	wrote++
	return nil
}

// keep renames the result to keep, a plain name that must be free, so no hook of the person's is written over.
func (w *walk) keep(keep string) error {
	var st syscall.Stat_t
	if err := statAt(w.dir(), keep, &st); err == nil {
		return &fs.PathError{Op: "rename", Path: keep, Err: syscall.EEXIST}
	} else if err != syscall.ENOENT {
		return w.osErr(err)
	}
	if err := renameAt(w.dir(), w.name, keep); err != nil {
		return &fs.PathError{Op: "rename", Path: w.rel, Err: err}
	}
	return nil
}

func (d *repoDir) removeHookIn(h hooksDir, name string) error {
	if err := h.plain(name); err != nil {
		return err
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	if h.global {
		return os.Remove(filepath.Join(h.dir, name))
	}
	w, err := d.hookWalk(h, name, noLinks, walkOpts{keepLink: true})
	if err != nil {
		return err
	}
	defer w.close()
	return w.unlink()
}

func (d *repoDir) renameHookIn(h hooksDir, oldName, newName string) error {
	if err := h.plain(oldName, newName); err != nil {
		return err
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	if h.global {
		return os.Rename(filepath.Join(h.dir, oldName), filepath.Join(h.dir, newName))
	}
	w, err := d.hookWalk(h, "", noLinks, walkOpts{dirs: true})
	if err != nil {
		return err
	}
	defer w.close()
	return w.rename(oldName, newName)
}

// statOutside is the entry at p, an absolute path with its links resolved, walked from / with noLinks before any repo is open.
func statOutside(p string) (fs.FileInfo, error) {
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if !strings.HasPrefix(p, "/") || slices.ContainsFunc(parts, func(s string) bool { return s == "" || s == "." || s == ".." }) {
		return nil, &fileRefused{p, reasonOpen(syscall.EINVAL)}
	}
	cur, err := openPath("/")
	if err != nil {
		return nil, &fileRefused{p, reasonOpen(err)}
	}
	defer func() { syscall.Close(cur) }()
	for i, name := range parts {
		var st syscall.Stat_t
		switch err := statAt(cur, name, &st); {
		case err == syscall.ENOENT:
			return nil, notExist(p)
		case err != nil:
			return nil, &fileRefused{p, reasonOpen(err)}
		case st.Mode&syscall.S_IFMT == syscall.S_IFLNK && strings.EqualFold(name, ".scarcheck"):
			return nil, &fileRefused{"/" + strings.Join(parts[:i+1], "/"), reasonHSLink} // the link is named
		case st.Mode&syscall.S_IFMT == syscall.S_IFLNK:
			return nil, &fileRefused{"/" + strings.Join(parts[:i+1], "/"), reasonLink}
		case i == len(parts)-1:
			return &statInfo{name, st}, nil
		case !isDirStat(&st):
			return nil, &fileRefused{p, reasonOpen(syscall.ENOTDIR)}
		}
		next, err := openDir(cur, name, &st)
		if err != nil {
			return nil, &fileRefused{p, reasonOpen(err)}
		}
		syscall.Close(cur)
		cur = next
	}
	return nil, notExist(p)
}

// --- workspaces: the home of a path, and the set-up repos below a folder ---

// homeWay is how a work tree gets its Scarcheck home (section 1 of docs/specs/workspace.md).
type homeWay int

const (
	noHome       homeWay = iota // the path is not in a set-up repo
	ownHome                     // the work tree's own .scarcheck/config.toml
	borrowedHome                // a linked worktree uses its main checkout's
	outerHome                   // a candidate: an outer set-up work tree's, kept only when its index tracks the path (step 2)
)

// pathHome is step 1's answer for one path: paths and identities only, found with no git process.
type pathHome struct {
	path     string // the path asked about, absolute, links resolved in its deepest existing part
	tree     string // T, the work tree the walk ended at; "" when it ended outside any repo
	treeID   fileID // T's device and inode
	way      homeWay
	home     string // the folder that holds .scarcheck/: T, the main checkout or the outer work tree; "" with noHome
	homeID   fileID
	common   string // borrowedHome: the common dir, <home>/.git
	commonID fileID
	worktree string   // borrowedHome: the worktree id, the last part of the worktree's git folder <common>/worktrees/<id>
	noted    []string // the folders the walk passed whose .scarcheck/ holds config.toml, nearest first
}

// findHome is step 1 of section 1 for the path p: from its deepest existing part up to the work
// tree that holds it, then that tree's home. It starts no git process. A refused .scarcheck
// candidate stops the lookup and is the error, naming it.
//
// The walk stops where piece 1b's findRepoFrom stops: a file system boundary, a test-build
// ceiling, a folder that cannot be read, and a folder holding HEAD, objects and refs. Unlike git,
// it walks past a .git entry git would not count as a repo (an empty or garbage file, a link to
// nothing), so a planted one leaves the files with the repo whose index tracks them. A work tree
// with no home of its own goes on up to the next work tree, the outer candidate step 2 decides.
// A refused candidate at the work tree itself is that tree's own home: openRepo's read of its
// config names the refusal as it always has.
func findHome(p string) (pathHome, error) {
	abs, err := resolveLink(p)
	if err != nil {
		return pathHome{path: p}, nil // a path that cannot be resolved is in no repo scar can open
	}
	h := pathHome{path: abs}
	start := abs
	for {
		fi, err := os.Lstat(start)
		if err == nil {
			if !fi.IsDir() {
				start = filepath.Dir(start)
			}
			break
		}
		if filepath.Dir(start) == start {
			return h, nil
		}
		start = filepath.Dir(start)
	}
	ceil := ceilingDirs()
	var dev uint64
	for d := start; ; d = filepath.Dir(d) {
		if d != start && ceil[d] {
			return h, nil
		}
		fi, err := os.Lstat(d)
		if err != nil {
			return h, nil
		}
		n, ok := fileDevice(fi)
		if !ok {
			return h, nil
		}
		if d == start {
			dev = n
		} else if n != dev {
			return h, nil
		}
		set, refused := hsCandidate(d)
		if set || refused != nil {
			h.noted = append(h.noted, d)
		}
		kind, gitDir := gitEntry(d)
		switch {
		case kind == gitUnreadable:
			return h, nil
		case kind == gitCounts && h.tree == "":
			h.tree, h.treeID = d, idOfInfo(fi)
			if err := h.borrow(gitDir); err != nil || h.way == borrowedHome {
				return h, err
			}
			if set || refused != nil {
				h.way, h.home, h.homeID = ownHome, d, h.treeID
				return h, nil
			}
		case kind == gitCounts: // the next work tree above a tree with no home of its own
			if refused != nil {
				return h, refused
			}
			if set {
				h.way, h.home, h.homeID = outerHome, d, idOfInfo(fi)
			}
			return h, nil
		case refused != nil:
			return h, refused
		case holdsAll(d, "HEAD", "objects", "refs"):
			return h, nil
		}
		if filepath.Dir(d) == d {
			return h, nil
		}
	}
}

func idOfInfo(fi fs.FileInfo) fileID {
	if st, ok := statOf(fi); ok {
		return idOf(st)
	}
	return fileID{}
}

// hsCandidate judges d/.scarcheck as piece 1d's findScarcheckRoot did: set when it holds
// config.toml, walked from / without following a link; any other answer than a missing file is
// a refused candidate, named in the error.
func hsCandidate(d string) (set bool, refused error) {
	if _, err := os.Lstat(sub(d, ".scarcheck")); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		if !movedLegacy(d) {
			return false, nil
		}
	}
	_, err := statOutside(sub(d, ".scarcheck/config.toml"))
	var fr *fileRefused
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case errors.As(err, &fr):
		return false, &fileRefused{tilde(fr.Rel), fr.Reason}
	}
	return false, err
}

// movedLegacy renames d/.scarline, the folder from before the rename to Scarcheck, to
// d/.scarcheck when its config.toml is there, read as hsCandidate reads it (no links). The
// lessons and state move with it in one rename, so nothing is copied or lost. It says so on
// stderr; when the rename fails the folder stays as it was and the repo reads as not set up.
func movedLegacy(d string) bool {
	if _, err := os.Lstat(sub(d, ".scarline")); err != nil { // the cheap test first: step 1 runs it in every folder
		return false
	}
	if _, err := statOutside(sub(d, ".scarline/config.toml")); err != nil {
		return false
	}
	if err := os.Rename(sub(d, ".scarline"), sub(d, ".scarcheck")); err != nil {
		fmt.Fprintf(os.Stderr, "scarcheck: %s/.scarline was not moved to .scarcheck (%v). Rename it by hand.\n", visible(tilde(d)), err)
		return false
	}
	fmt.Fprintf(os.Stderr, "scarcheck: moved %s/.scarline to .scarcheck (Scarline is now Scarcheck). Commit the move.\n", visible(tilde(d)))
	return true
}

// What a folder's .git entry is to step 1.
const (
	gitNone       = iota // no entry, or one git would not count: the walk goes on
	gitUnreadable        // the entry cannot be looked at: the walk stops, as findRepoFrom's does
	gitCounts            // git counts it as a repo: the folder is a work tree
)

// gitEntry judges d/.git by git's is_git_directory rule: a folder, or a file whose gitdir: line
// names a folder, that holds HEAD, with objects and refs in it or in the folder its commondir
// names. gitDir is that folder.
func gitEntry(d string) (kind int, gitDir string) {
	p := sub(d, ".git")
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return gitNone, ""
	case err != nil:
		return gitUnreadable, ""
	case fi.Mode()&fs.ModeSymlink != 0:
		if fi, err = os.Stat(p); err != nil {
			return gitNone, "" // a link to nothing
		}
		if fi.IsDir() && isGitDir(p) {
			return gitCounts, p // piece 1b refuses the link in step 2
		}
		return gitNone, ""
	case fi.IsDir():
		if isGitDir(p) {
			return gitCounts, p
		}
	case fi.Mode().IsRegular():
		if g, err := readPathFile(p, d, "gitdir: "); err == nil && isGitDir(g) {
			return gitCounts, g
		}
	}
	return gitNone, ""
}

// isGitDir: g holds HEAD, and objects and refs are folders in g or in the folder its commondir names.
func isGitDir(g string) bool {
	if _, err := os.Lstat(sub(g, "HEAD")); err != nil {
		return false
	}
	base := g
	if _, err := os.Lstat(sub(g, "commondir")); err == nil {
		cd, err := readPathFile(sub(g, "commondir"), g, "")
		if err != nil {
			return false
		}
		base = cd
	}
	for _, n := range []string{"objects", "refs"} {
		if fi, err := os.Stat(sub(base, n)); err != nil || !fi.IsDir() {
			return false
		}
	}
	return true
}

// borrow makes h's work tree borrow its main checkout's home when the tree is a linked worktree
// (its git folder g is <common>/worktrees/<id>, whose commondir names <common>), the common dir is
// named .git beside a folder M that holds .scarcheck/config.toml, and that repo is not bare. A
// refused candidate at M is the error. A worktree of a bare repo, of a --separate-git-dir checkout
// and of a submodule borrow nothing.
func (h *pathHome) borrow(g string) error {
	if _, err := os.Lstat(sub(g, "commondir")); err != nil || filepath.Base(filepath.Dir(g)) != "worktrees" {
		return nil
	}
	common := filepath.Dir(filepath.Dir(g))
	if cd, err := readPathFile(sub(g, "commondir"), g, ""); err != nil || !sameFile(cd, common) {
		return nil
	}
	cfi, err := os.Lstat(common)
	if err != nil || !cfi.IsDir() || filepath.Base(common) != ".git" || bareRepo(common) {
		return nil
	}
	m := filepath.Dir(common)
	set, refused := hsCandidate(m)
	if refused != nil {
		return refused
	}
	mfi, err := os.Lstat(m)
	if !set || err != nil {
		return nil
	}
	h.way, h.home, h.homeID = borrowedHome, m, idOfInfo(mfi)
	h.common, h.commonID, h.worktree = common, idOfInfo(cfi), filepath.Base(g)
	return nil
}

// bareRepo: the config in the git folder g sets core.bare to true, read as git reads a boolean
// (includes are not followed). A config that cannot be read counts as bare, so nothing is borrowed.
func bareRepo(g string) bool {
	fd, _, err := openRegular(sub(g, "config"), syscall.O_RDONLY|syscall.O_NOFOLLOW, 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	defer syscall.Close(fd)
	b, err := io.ReadAll(&fileReader{fd: fd, left: 1 << 20})
	if err != nil {
		return true
	}
	return setsBare(string(b))
}

// setsBare reads core.bare from a git config's text: the last one in a [core] section wins.
func setsBare(cfg string) bool {
	bare, inCore := false, false
	for _, line := range strings.Split(cfg, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "[") {
			end := strings.IndexByte(s, ']')
			if end < 0 {
				inCore = false
				continue
			}
			inCore = strings.EqualFold(strings.TrimSpace(s[1:end]), "core")
			s = strings.TrimSpace(s[end+1:])
		}
		if !inCore {
			continue
		}
		key, val, hasVal := strings.Cut(s, "=")
		if !hasVal {
			key, _, _ = strings.Cut(strings.NewReplacer(";", "#").Replace(key), "#")
		}
		if !strings.EqualFold(strings.TrimSpace(key), "bare") {
			continue
		}
		bare = !hasVal || gitTrue(val)
	}
	return bare
}

// gitTrue is a git config boolean's value: true, yes, on or a number that is not 0, any case,
// after its comment and quotes are dropped.
func gitTrue(v string) bool {
	quoted, end := false, len(v)
	for i, c := range v {
		if c == '"' {
			quoted = !quoted
		} else if !quoted && (c == '#' || c == ';') {
			end = i
			break
		}
	}
	s := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(v[:end], `"`, "")))
	if n, err := strconv.Atoi(s); err == nil {
		return n != 0
	}
	return s == "true" || s == "yes" || s == "on"
}

// scannedRepo is one set-up work tree the scan found: its home, with tree the folder found and
// treeID the folder the scan opened, which openRepo requires the repo's top to be.
type scannedRepo struct {
	pathHome
	err error // step 1 refused the folder's .scarcheck candidate: that repo's own row reports it
}

// scanRepos is the scan of section 4: the set-up repos below the folder f (absolute, links
// resolved), breadth first and in byte order, at most 3 levels down and 2000 folders, each folder
// opened by handles from / with no git process. hook: the session-start hook's limits (30 ms, and
// never from the user folder or a folder above it). stopped: a limit ended it before every folder
// was seen.
//
// Each folder below f is opened from f's handle one part at a time, and each entry is judged by
// fstatat without following: a link, a file or a FIFO is skipped, never opened, and so is a
// folder on another device than f and one named like .git, .scarcheck or node_modules. A folder
// that is a repo (its .git counts, or it holds HEAD, objects and refs) is recorded and not
// entered; it counts when step 1 finds it its own or a borrowed home. Each result's treeID is the
// folder as fstatat showed it; openScanned requires the repo's top to be that same file.
func scanRepos(f string, hook bool) (found []scannedRepo, stopped bool, err error) {
	if hook {
		if home := homeDir(); home == "" || within(home, f) {
			return nil, false, nil // never from the user folder or a folder above it
		}
	}
	if scanStarted != nil {
		scanStarted(f)
	}
	until := scanClock().Add(scanHookTime)
	top, err := openPath(f)
	if err != nil {
		return nil, false, &fileRefused{tilde(f), reasonOpen(err)}
	}
	defer syscall.Close(top)
	var st syscall.Stat_t
	if err := fstat(top, &st); err != nil {
		return nil, false, &fileRefused{tilde(f), reasonOpen(err)}
	}
	dev, ok := fileDevice(&statInfo{f, st})
	if !ok {
		return nil, false, &fileRefused{tilde(f), reasonOpen(syscall.EINVAL)}
	}
	type folder struct {
		parts []string
		level int
	}
	queue := []folder{{nil, 0}}
	seen := map[fileID]bool{}
	for opened := 0; len(queue) > 0; opened++ {
		if opened >= scanMax || cancelled() || hook && !scanClock().Before(until) {
			return found, true, nil
		}
		q := queue[0]
		queue = queue[1:]
		fd := top
		if len(q.parts) > 0 {
			if fd, err = openParts(top, q.parts); err != nil {
				continue // changed or unreadable since its parent was listed: not looked into
			}
		}
		names, err := readNames(fd)
		if err != nil {
			if fd != top {
				syscall.Close(fd)
			}
			continue
		}
		dir := f
		for _, p := range q.parts {
			dir = sub(dir, p)
		}
		for _, n := range names {
			if hook && !scanClock().Before(until) {
				if fd != top {
					syscall.Close(fd)
				}
				return found, true, nil
			}
			if likeGit(n) || likeName(n, ".scarcheck", ".scarline", "node_modules") {
				continue
			}
			var cst syscall.Stat_t
			if statAt(fd, n, &cst) != nil || !isDirStat(&cst) {
				continue
			}
			if d, ok := fileDevice(&statInfo{n, cst}); !ok || d != dev {
				continue
			}
			child, id := sub(dir, n), idOf(&cst)
			if kind, _ := gitEntry(child); kind == gitCounts || holdsAll(child, "HEAD", "objects", "refs") {
				if seen[id] {
					continue
				}
				seen[id] = true
				h, err := findHome(child)
				switch {
				case err != nil:
					found = append(found, scannedRepo{pathHome{path: child, tree: child, treeID: id}, err})
				case h.tree == child && h.treeID == id && (h.way == ownHome || h.way == borrowedHome):
					found = append(found, scannedRepo{pathHome: h})
				}
				continue
			} else if kind == gitUnreadable {
				continue
			}
			if q.level+1 < scanLevels {
				queue = append(queue, folder{append(slices.Clip(q.parts), n), q.level + 1})
			}
		}
		if fd != top {
			syscall.Close(fd)
		}
	}
	return found, false, nil
}

// The scan's limits (section 4 of docs/specs/workspace.md): folders below the start that are
// judged, folders opened and listed, and the session-start hook's time.
const (
	scanLevels   = 3
	scanMax      = 2000
	scanHookTime = 30 * time.Millisecond
)

// Test seams.
var (
	scanStarted func(f string) // each scan scanRepos starts; nil in production
	scanClock   = time.Now     // the clock of the session-start hook's 30 ms
)

// readNames lists the open folder fd by name, sorted in byte order, as namesOf does.
func readNames(fd int) ([]string, error) {
	lfd, err := openAt(fd, ".", dirFlags, 0)
	if err != nil {
		return nil, err
	}
	return namesOf(lfd)
}

// namesOf lists the folder lfd, which it closes, by name, sorted in byte order. It reads the names
// a chunk at a time and stops with errManyNames past maxNames, so a folder of millions of entries
// is never read whole.
func namesOf(lfd int) ([]string, error) {
	syscall.SetNonblock(lfd, false) // so os.NewFile reads it as a plain folder
	f := os.NewFile(uintptr(lfd), ".")
	defer f.Close()
	var names []string
	for {
		chunk, err := f.Readdirnames(nameChunk)
		if repoNamesSeam != nil {
			repoNamesSeam(len(chunk))
		}
		names = append(names, chunk...)
		switch {
		case len(names) > maxNames:
			return nil, errManyNames
		case err == io.EOF:
			slices.Sort(names)
			return names, nil
		case err != nil:
			return nil, err
		}
	}
}

// lessonCount is the number of lessons in h's home, from a listing of its .scarcheck/lessons/ with
// no git process (section 2, session start at a folder with no home).
func lessonCount(h pathHome) (int, error) {
	if h.home == "" {
		return 0, nil
	}
	p := sub(h.home, ".scarcheck/lessons")
	fd, err := openPath(p)
	if err == syscall.ENOENT {
		return 0, nil
	}
	if err != nil {
		return 0, &fileRefused{tilde(p), reasonOpen(err)}
	}
	defer syscall.Close(fd)
	names, err := readNames(fd)
	if err != nil {
		return 0, &fileRefused{tilde(p), reasonOpen(err)}
	}
	n := 0
	for _, name := range names {
		if strings.HasPrefix(name, "L-") && strings.HasSuffix(name, ".md") {
			n++
		}
	}
	return n, nil
}

// systemLink is the target of the link at p when it is a system alias, as macOS /var and /tmp are:
// root owns the link and scar does not run as root, so no agent of this user made it.
func systemLink(p string) (string, bool) {
	var st syscall.Stat_t
	if eintr(func() error { return syscall.Lstat(p, &st) }) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFLNK || st.Uid != 0 || syscall.Getuid() == 0 {
		return "", false
	}
	target, err := os.Readlink(p)
	return target, err == nil
}

// refusalErr turns a layer error into the caller's code; name "" shows the refused file's own path.
func refusalErr(code, name string, err error) *HSError {
	var herr *HSError
	if errors.As(err, &herr) {
		return herr // the repo check's own error, from the layer's first call in a repo
	}
	why := err.Error()
	var fr *fileRefused
	var pe *fs.PathError
	var le *os.LinkError
	written := false // the OS failed a change (a write, create, rename, mkdir or remove), not a read or a rule
	switch {
	case errors.As(err, &fr):
		why = fr.Reason
		if name == "" {
			name = fr.Rel
		} else if fr.Rel != name && (fr.Reason == reasonLink || fr.Reason == reasonHSLink) {
			why = fr.Rel + " " + fr.Reason // a folder on the way to name is the link
		}
	case errors.As(err, &pe):
		why = errText(pe.Err)
		if errors.Is(err, syscall.EISDIR) {
			why = "is a folder"
		}
		if name == "" {
			name = pe.Path
		}
		written = slices.Contains([]string{"write", "create", "createtemp", "rename", "mkdir", "remove", "chmod", "sync", "close"}, pe.Op)
	case errors.As(err, &le):
		why, written = errText(le.Err), true
		if name == "" {
			name = le.New
		}
	}
	if name == "" {
		name = "a file in this repo"
	}
	if fr != nil {
		// a link out of the repo or into git's or scar's own folder is SC020 whoever asks: the link is named, the reason is in Why
		fix := "Replace the link with a file, or point it at a file in the work tree"
		msg := ""
		switch fr.Reason {
		case reasonLeaves:
			msg, fix = " links outside this repo, so it was not changed", "Replace the link with a file, or point it inside the repo"
		case reasonGit:
			msg = " links into the repo's git folder, so it was not changed"
		case reasonHS:
			msg = " links into .scarcheck, so it was not changed"
		}
		if msg != "" {
			return &HSError{Code: "SC020", Exit: 1, Message: visible(name) + msg, Why: visible(fr.Error()) + ".", Fix: []string{fix}}
		}
	}
	if written {
		exit := 1
		if code == "SC030" {
			exit = 2
		}
		return &HSError{Code: code, Exit: exit, Message: visible(name) + " cannot be written: " + visible(why),
			Fix: []string{"Free some space on its disk, or make its folder writable for you, then run this again"}}
	}
	switch code {
	case "SC041":
		return &HSError{Code: code, Exit: 1, Message: visible(name) + " cannot be read, so it was not changed: " + visible(why)}
	case "SC030":
		return &HSError{Code: code, Exit: 2, Message: visible(name) + " cannot be read: " + visible(why)}
	}
	return &HSError{Code: code, Exit: 1, Message: visible(name) + " cannot be read: " + visible(why),
		Fix: []string{"Delete or replace it, then run this again"}}
}

// refusedWarn, when set by a typed command, warns once about a refused file a reader treats as missing.
var refusedWarn func(rel, reason string)

// homeKind names a folder of the person's own, so a home file cannot be pointed at a repo file.
type homeKind int

const (
	homeConfig homeKind = iota // the allowance key
	homeCache                  // crash reports
	homeAgent                  // user-scope agent settings, under the home folder itself
)

var errNoHome = fmt.Errorf("the home folder is not known: %w", fs.ErrNotExist)

// maxLine ends a read of the agent's transcript at a line this long, as readJSONL's scanner does.
const maxLine = 16 << 20

// homePath is the file rel in the folder of kind k, built from the home folder of the user record
// only: $HOME and XDG_* are not read, since a repo's agent settings can set them for every hook.
// False when that home is not known. rel "" is the folder itself.
// agentDirRel is an agent's config folder below the home folder: dir (a profile, such as
// CODEX_HOME=~/.codex-work) when it lies inside the home folder, else def.
func agentDirRel(dir, def string) string {
	home := homeDir()
	if dir == "" || !filepath.IsAbs(dir) || !filepath.IsAbs(home) {
		return def
	}
	if rel, err := filepath.Rel(home, filepath.Clean(dir)); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return def
}

func homePath(k homeKind, rel string) (string, bool) {
	home := homeDir()
	if !filepath.IsAbs(home) || rel != "" && !filepath.IsLocal(rel) {
		return "", false
	}
	mac := runtime.GOOS == "darwin"
	var base string
	switch k {
	case homeConfig:
		base = filepath.Join(home, ".config", "scarcheck")
		if mac {
			base = filepath.Join(home, "Library", "Application Support", "scarcheck")
		}
		// The folder from before the rename to Scarcheck stays in use while it is the only one, so
		// its allow key, settings and personal lessons keep working.
		old := filepath.Join(filepath.Dir(base), "scarline")
		if _, err := os.Lstat(base); errors.Is(err, fs.ErrNotExist) {
			if fi, err := os.Lstat(old); err == nil && fi.IsDir() {
				base = old
			}
		}
	case homeCache:
		base = filepath.Join(home, ".cache", "scarcheck")
		if mac {
			base = filepath.Join(home, "Library", "Caches", "scarcheck")
		}
	case homeAgent:
		base = home
	default:
		return "", false
	}
	return filepath.Join(base, rel), true
}

// openRegular opens p as a regular file of at most max bytes (max < 0: any size), without waiting on a FIFO;
// links are followed unless flags has O_NOFOLLOW. It returns the file's size at the open.
func openRegular(p string, flags int, max int64) (int, int64, error) {
	var fd int
	err := eintr(func() (err error) {
		fd, err = syscall.Open(p, flags|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o644)
		return
	})
	switch {
	case err == syscall.ELOOP && flags&syscall.O_NOFOLLOW != 0:
		return -1, 0, &fileRefused{p, reasonLink}
	case err == syscall.ENOENT:
		return -1, 0, notExist(p)
	case err == syscall.EISDIR:
		return -1, 0, isFolder(p)
	case err != nil:
		return -1, 0, &fileRefused{p, reasonOpen(err)} // as a repo file's open says it
	}
	var st syscall.Stat_t
	switch err = fstat(fd, &st); {
	case err != nil:
		err = &fileRefused{p, reasonOpen(err)}
	case isDirStat(&st):
		err = isFolder(p)
	case st.Mode&syscall.S_IFMT != syscall.S_IFREG:
		err = &fileRefused{p, reasonNotRegular}
	case max >= 0 && st.Size > max:
		err = &fileRefused{p, reasonOver(max)}
	}
	if err != nil {
		syscall.Close(fd)
		return -1, 0, err
	}
	return fd, st.Size, nil
}

// readHome reads a home file of at most max bytes; links are followed, the person's own folders.
func readHome(k homeKind, rel string, max int64) ([]byte, error) {
	p, ok := homePath(k, rel)
	if !ok {
		return nil, errNoHome
	}
	fd, _, err := openRegular(p, syscall.O_RDONLY, max)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	b, err := io.ReadAll(&fileReader{fd: fd, left: max + 1})
	if err != nil {
		return nil, &fileRefused{p, reasonOpen(err)}
	}
	if int64(len(b)) > max {
		return nil, &fileRefused{p, reasonOver(max)}
	}
	return b, nil
}

// openHome streams a home file up to its size at the open, at most 64 MB, as openIn does.
func openHome(k homeKind, rel string) (io.ReadCloser, error) {
	p, ok := homePath(k, rel)
	if !ok {
		return nil, errNoHome
	}
	fd, size, err := openRegular(p, syscall.O_RDONLY, maxStream)
	if err != nil {
		return nil, err
	}
	return &fileReader{fd: fd, left: size}, nil
}

// writeHome replaces a home file through a temp file and never loosens it: an existing file keeps
// its mode, tightened to mode (a 0644 file becomes 0600, a 0600 settings file stays
// 0600), and a new one gets mode &^ umask. The missing folders are made 0700, and the kind's own
// folder is tightened to 0700; the agent kind's is the home folder, the person's, left as it is.
// A link at the name is followed, so the file it names gets the bytes and the link stays.
// A crash report (the cache kind) is not a file the person asked for, so a cancel does not count it.
func writeHome(k homeKind, rel string, data []byte, mode os.FileMode) error {
	return putHome(k, rel, data, mode, k != homeCache)
}

// putHome is writeHome; count: the person asked for the file, so a cancel counts it as written.
func putHome(k homeKind, rel string, data []byte, mode os.FileMode, count bool) error {
	p, ok := homePath(k, rel)
	if !ok {
		return errNoHome
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if base, _ := homePath(k, ""); k != homeAgent {
		if fi, err := os.Stat(base); err == nil && fi.IsDir() && fi.Mode().Perm()&0o077 != 0 {
			if err := os.Chmod(base, 0o700); err != nil {
				return err
			}
		}
	}
	real, err := resolveLink(p)
	if err != nil {
		return err
	}
	perm := mode.Perm() &^ umask
	if fi, err := os.Lstat(real); err == nil && !fi.Mode().IsRegular() {
		return &fileRefused{real, reasonNotRegular}
	} else if err == nil {
		perm = fi.Mode().Perm() & mode.Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := replaceFile(real, data, perm); err != nil {
		return err
	}
	if count {
		wrote++
	}
	return nil
}

// replaceFile writes data to a new temp file beside p, sets exactly perm on the open file, syncs it and renames it over p.
// A failure is a change the OS refused (refusalErr's "cannot be written"), named by p.
func replaceFile(p string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".hs-tmp-*")
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		return &fs.PathError{Op: "create", Path: p, Err: pe.Err} // CreateTemp says "open" for the file it makes
	} else if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync() // a power cut must not leave an empty file behind the rename
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		os.Remove(tmp)
		if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
			pe.Path = p // not the temp file's name
		}
	}
	return err
}

func removeHome(k homeKind, rel string) error {
	p, ok := homePath(k, rel)
	if !ok {
		return errNoHome
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	return os.Remove(p)
}

func statHome(k homeKind, rel string) (fs.FileInfo, error) {
	p, ok := homePath(k, rel)
	if !ok {
		return nil, errNoHome
	}
	return os.Stat(p)
}

// appendHome appends data to the home file rel of kind k: made 0600 when missing, opened with
// O_APPEND, and flock held around the write, as withLog holds a repo log, since parallel hooks
// append at once (section 2 of docs/specs/workspace.md, the session record).
//
// Missing folders are made 0700. The file is never reached through a link at its name, never a
// FIFO waited on, and must have one name, since an append writes through every name of a file.
func appendHome(k homeKind, rel string, data []byte) error {
	p, ok := homePath(k, rel)
	if !ok || rel == "" {
		return errNoHome
	}
	fd, err := func() (int, error) {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := memoryStopped(); err != nil {
			return -1, err
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return -1, err
		}
		var fd int
		err := eintr(func() (err error) {
			fd, err = syscall.Open(p, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
			return
		})
		switch {
		case err == syscall.ELOOP:
			return -1, &fileRefused{p, reasonLink}
		case err != nil:
			return -1, &fs.PathError{Op: "create", Path: p, Err: err}
		}
		var st syscall.Stat_t
		switch err = fstat(fd, &st); {
		case err != nil:
			err = &fileRefused{p, reasonOpen(err)}
		case st.Mode&syscall.S_IFMT != syscall.S_IFREG:
			err = &fileRefused{p, reasonNotRegular}
		case st.Nlink != 1:
			err = &fileRefused{p, reasonHardLink}
		}
		if err != nil {
			syscall.Close(fd)
			return -1, err
		}
		syscall.Fchmod(fd, 0o600)
		return fd, nil
	}()
	if err != nil {
		return err
	}
	defer syscall.Close(fd) // the close drops the lock
	if err := lockLog(fd); err != nil {
		return &fs.PathError{Op: "lock", Path: p, Err: err}
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	if err := writeAll(fd, data); err != nil {
		return &fs.PathError{Op: "write", Path: p, Err: err}
	}
	return nil
}

// listHome lists the home folder rel of kind k by name, each entry as fstatat shows it, a link
// itself, as listIn lists a repo folder. Links on the way to the folder are followed: the
// person's own folders, as readHome reads them. A missing folder is fs.ErrNotExist.
func listHome(k homeKind, rel string) ([]fs.DirEntry, error) {
	p, ok := homePath(k, rel)
	if !ok {
		return nil, errNoHome
	}
	var fd int
	err := eintr(func() (err error) {
		fd, err = syscall.Open(p, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		return
	})
	switch {
	case err == syscall.ENOENT:
		return nil, notExist(p)
	case err != nil:
		return nil, &fileRefused{p, reasonOpen(err)}
	}
	defer syscall.Close(fd)
	names, err := readNames(fd)
	if err != nil {
		return nil, &fileRefused{p, reasonOpen(err)}
	}
	out := make([]fs.DirEntry, 0, len(names))
	for _, n := range names {
		var st syscall.Stat_t
		if err := statAt(fd, n, &st); err == syscall.ENOENT {
			continue // removed while listed
		} else if err != nil {
			return nil, &fileRefused{p, reasonOpen(err)}
		}
		out = append(out, dirEntry{&statInfo{n, st}})
	}
	return out, nil
}

// openOutside opens a file outside every repo that the agent names, such as its transcript: a
// regular file only, never waiting on a FIFO, read with no total limit until a line passes 16 MB.
// The reader also seeks, so a read can go on where the last one stopped.
func openOutside(p string) (io.ReadCloser, error) {
	fd, _, err := openRegular(p, syscall.O_RDONLY, -1)
	if err != nil {
		return nil, err
	}
	return &lineReader{fd: fd}, nil
}

// lineReader reads an open file from off, and ends the read once a line has run past maxLine.
type lineReader struct {
	fd   int
	off  int64
	line int64 // bytes since the last newline
}

func (r *lineReader) Read(p []byte) (int, error) {
	if r.line > maxLine {
		return 0, io.EOF
	}
	if left := maxLine + 1 - r.line; int64(len(p)) > left {
		p = p[:left] // no read jumps past a line's limit unseen
	}
	var n int
	if err := eintr(func() (err error) { n, err = syscall.Pread(r.fd, p, r.off); return }); err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, io.EOF
	}
	if i := bytes.LastIndexByte(p[:n], '\n'); i >= 0 {
		r.line = int64(n - 1 - i)
	} else {
		r.line += int64(n)
	}
	r.off += int64(n)
	return n, nil
}

// Seek moves to an offset from the start or from where the read is; a line in progress starts over.
func (r *lineReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.off
	default:
		return r.off, syscall.EINVAL
	}
	if offset < 0 {
		return r.off, syscall.EINVAL
	}
	r.off, r.line = offset, 0
	return offset, nil
}

func (r *lineReader) Close() error {
	if r.fd < 0 {
		return nil
	}
	err := syscall.Close(r.fd)
	r.fd = -1
	return err
}

// appendOutside appends to a file the CI runner names, such as $GITHUB_STEP_SUMMARY: made 0644
// when missing, a regular file only, never through a link at its name and never waiting on a FIFO.
func appendOutside(p string, data []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	fd, _, err := openRegular(p, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_CREAT|syscall.O_NOFOLLOW, -1)
	if err != nil {
		return err
	}
	err = writeAll(fd, data)
	if cerr := syscall.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		return &fs.PathError{Op: "write", Path: p, Err: err}
	}
	return nil
}

// writeGlobalHook writes a hook in a core.hooksPath the person set in their own global or system
// config, as writeHookIn does in the repo: exactly mode, never through a link at the name, and
// with keep the old hook first renamed to keep, which must be free.
func writeGlobalHook(p, keep string, data []byte, mode os.FileMode) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := memoryStopped(); err != nil {
		return err
	}
	switch fi, err := os.Lstat(p); {
	case err == nil && fi.Mode()&fs.ModeSymlink != 0:
		return &fileRefused{p, reasonLink}
	case err == nil && fi.IsDir():
		return isFolder(p)
	case err == nil && !fi.Mode().IsRegular():
		return &fileRefused{p, reasonNotRegular}
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if keep != "" {
		if _, err := os.Lstat(keep); err == nil {
			return &fs.PathError{Op: "rename", Path: keep, Err: syscall.EEXIST}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Rename(p, keep); err != nil {
			return err
		}
		wrote++
	}
	if err := replaceFile(p, data, mode.Perm()); err != nil {
		return err
	}
	wrote++
	return nil
}
