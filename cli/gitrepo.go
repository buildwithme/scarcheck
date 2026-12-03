package main

// Finds and checks the repo in Go before git runs, so git never searches folders on its own and
// never uses another repo's git folder or objects. The runner then names the repo to git (GIT_DIR,
// GIT_WORK_TREE). Spec: docs/specs/hands-off-p1b-repo-check.md, sections 2 and 3.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
)

// Test seams: production code never changes them.
var (
	// fileOwner is the uid that owns a file.
	fileOwner = func(fi fs.FileInfo) (int, bool) {
		st, ok := statOf(fi)
		if !ok {
			return 0, false
		}
		return int(st.Uid), true
	}
	// fileDevice is the device a file is on, for the file system boundary.
	fileDevice = func(fi fs.FileInfo) (uint64, bool) {
		st, ok := statOf(fi)
		if !ok {
			return 0, false
		}
		return uint64(st.Dev), true
	}
	// maxRepoEntries caps the entries one find lists, across every git dir it checks (a linked
	// worktree's common dir, each submodule level): the folders of objects, objects/pack,
	// objects/info, refs and reftable together.
	maxRepoEntries = 25_000
)

// maxSubmoduleDepth caps how many submodules deep the parent walk goes.
const maxSubmoduleDepth = 8

// errOutsideRepo: no repo holds the folder, so no git process starts there.
var errOutsideRepo = errors.New("not inside a git repository")

// repoCheckSlow is the reason a hook run's repo check stops once the hook's time for git has
// passed; the hook says so instead of blaming git.
const repoCheckSlow = "the repo check took too long"

// repoWalkStarted is called for every repo walk findRepo starts (a test seam).
var repoWalkStarted func(dir string)

// repoWalk is one find: start is the folder scar runs in, and left counts down maxRepoEntries.
type repoWalk struct {
	start string
	left  int
}

// foundRepo is a repo Go found and checked. Every path is absolute, with links resolved.
type foundRepo struct {
	top, gitDir, common string
	dotGit              fs.FileInfo // <top>/.git as it was checked (Lstat)
}

// checkedTops is <top> as each repo check saw it (Lstat), by the stat of the .git entry that check
// judged (foundRepo.dotGit), so the file layer opens the top only while it is still that folder.
var (
	checkedTopsMu sync.Mutex
	checkedTops   = map[*syscall.Stat_t]fs.FileInfo{}
)

// checkedTop is the top the repo check that judged dotGit saw.
func checkedTop(dotGit fs.FileInfo) (fs.FileInfo, bool) {
	st, ok := statOf(dotGit)
	if !ok {
		return nil, false
	}
	checkedTopsMu.Lock()
	defer checkedTopsMu.Unlock()
	top, ok := checkedTops[st]
	return top, ok
}

// refuseRepo is SC002 with a reason that names a file. The reason can hold names the repo chose,
// so it is escaped here (visible): callers pass it raw.
func refuseRepo(reason string) *HSError {
	return &HSError{Code: "SC002", Exit: 3, Message: "Scarcheck does not read this repo: " + visible(reason),
		Why: "Scarcheck checks a repo's .git before git runs there, so that git reads only that repo\nand writes nothing outside it.",
		Fix: []string{"Fix or remove what it names, or run scar in a plain clone of the repo"}}
}

// sub joins a name to a folder as text, as git does: filepath.Join would clean a ".." away
// before the links in front of it are resolved.
func sub(dir, name string) string {
	if strings.HasSuffix(dir, "/") {
		return dir + name
	}
	return dir + "/" + name
}

// findRepo is section 2: from dir, made absolute and links resolved, up to the first folder that
// decides.
func findRepo(dir string) (foundRepo, error) {
	if repoWalkStarted != nil {
		repoWalkStarted(dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return foundRepo{}, errOutsideRepo
	}
	start, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return foundRepo{}, errOutsideRepo
	}
	return findRepoFrom(start, 0, &repoWalk{start: start, left: maxRepoEntries})
}

// findRepoFrom walks up from start (absolute, links resolved). The first .git entry decides,
// and the walk never goes on past one that fails. A folder with no .git that holds HEAD,
// objects and refs is outside a repo (git would refuse it as a bare repo or as the inside of
// .git). It stops at a file system boundary and, in test builds, below a
// GIT_CEILING_DIRECTORIES entry. depth is how many submodules deep the caller is.
func findRepoFrom(start string, depth int, w *repoWalk) (foundRepo, error) {
	ceil := ceilingDirs()
	var dev uint64
	for d := start; ; d = filepath.Dir(d) {
		if d != start && ceil[d] {
			return foundRepo{}, errOutsideRepo
		}
		fi, err := os.Lstat(d)
		if err != nil {
			return foundRepo{}, errOutsideRepo
		}
		n, ok := fileDevice(fi)
		if !ok {
			return foundRepo{}, errOutsideRepo
		}
		if d == start {
			dev = n
		} else if n != dev {
			return foundRepo{}, errOutsideRepo
		}
		gfi, err := os.Lstat(sub(d, ".git"))
		if err == nil {
			r, err := checkDotGit(d, gfi, depth, w)
			if st, ok := statOf(gfi); ok && err == nil {
				checkedTopsMu.Lock()
				checkedTops[st] = fi
				checkedTopsMu.Unlock()
			}
			return r, err
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return foundRepo{}, errOutsideRepo // a folder scar cannot look into: git is not asked either
		}
		if holdsAll(d, "HEAD", "objects", "refs") {
			return foundRepo{}, errOutsideRepo
		}
		if filepath.Dir(d) == d {
			return foundRepo{}, errOutsideRepo
		}
	}
}

func holdsAll(dir string, names ...string) bool {
	for _, n := range names {
		if _, err := os.Lstat(sub(dir, n)); err != nil {
			return false
		}
	}
	return true
}

// ceilingDirs are the GIT_CEILING_DIRECTORIES entries, in test builds only: elsewhere the
// variable could make scar think it is outside a repo.
func ceilingDirs() map[string]bool {
	if !scartestBuild {
		return nil
	}
	m := map[string]bool{}
	for _, c := range strings.Split(os.Getenv("GIT_CEILING_DIRECTORIES"), ":") {
		if !filepath.IsAbs(c) {
			continue
		}
		if r, err := filepath.EvalSymlinks(c); err == nil {
			c = r
		}
		m[filepath.Clean(c)] = true
	}
	return m
}

// checkDotGit is section 3: <top>/.git must be a main git dir, or a .git file naming a linked
// worktree's folder or a submodule's git dir. The person must own every folder git will use.
func checkDotGit(top string, fi fs.FileInfo, depth int, w *repoWalk) (foundRepo, error) {
	p := sub(top, ".git")
	var r foundRepo
	parent := "" // the git dir that holds a submodule's
	switch {
	case fi.IsDir():
		if why := mainGitDir(p, w); why != "" {
			return foundRepo{}, refuseRepo(why)
		}
		r = foundRepo{top: top, gitDir: p, common: p, dotGit: fi}
	case fi.Mode().IsRegular():
		target, err := readPathFile(p, top, "gitdir: ")
		if err != nil {
			return foundRepo{}, refuseRepo(err.Error())
		}
		// Linked worktree folders always hold commondir; a main or submodule git dir never does.
		if _, err := os.Lstat(sub(target, "commondir")); err == nil {
			common, why := linkedWorktree(p, fi, target, w)
			if why != "" {
				return foundRepo{}, refuseRepo(why)
			}
			r = foundRepo{top: top, gitDir: target, common: common, dotGit: fi}
		} else {
			if parent, err = submoduleParent(top, target, depth, w); err != nil {
				return foundRepo{}, err
			}
			r = foundRepo{top: top, gitDir: target, common: target, dotGit: fi}
		}
	default:
		return foundRepo{}, refuseRepo(tilde(p) + " is a link or a special file")
	}
	// Git skips its own ownership check (safe.directory) for a repo named in GIT_DIR, so scar keeps it.
	for _, d := range []string{top, r.gitDir, r.common, parent} {
		if d == "" {
			continue
		}
		if why := ownedByYou(d); why != "" {
			return foundRepo{}, refuseRepo(why)
		}
	}
	if parent != "" {
		if err := submoduleWorktreeIsTop(r); err != nil {
			return foundRepo{}, err
		}
	}
	return r, nil
}

// headContent is a HEAD git can use without another file: a branch name or a full object id.
var headContent = regexp.MustCompile(`^(ref:[ \t]*refs/[^\x00\n]*|[0-9a-f]{40}|[0-9a-f]{64})\n?$`)

// mainGitDir is the main git dir test: a folder with a HEAD file, objects and refs folders, nothing
// that sends git to another repo's objects or refs, and no link or special file where git reads
// or writes the index, config, refs or objects. It returns the reason it fails, or "".
func mainGitDir(g string, w *repoWalk) string {
	if fi, err := os.Lstat(g); err != nil || !fi.IsDir() {
		return tilde(g) + " is not a folder"
	}
	if why := headFile(sub(g, "HEAD")); why != "" {
		return why
	}
	for _, n := range []string{"objects", "refs"} {
		if fi, err := os.Lstat(sub(g, n)); err != nil || !fi.IsDir() {
			return tilde(sub(g, n)) + " is not a folder"
		}
	}
	for _, n := range []string{"commondir", "objects/info/alternates"} {
		if _, err := os.Lstat(sub(g, n)); err == nil {
			return tilde(sub(g, n)) + " is there, so git would read another repo"
		}
	}
	for _, n := range []string{"index", "packed-refs", "config", "config.worktree", "shallow", "info", "logs"} {
		if why := plainEntry(sub(g, n), n == "info" || n == "logs"); why != "" {
			return why
		}
	}
	// Only folders and regular files in objects (the loose object folders, pack, info), in pack
	// or info, and anywhere under refs and reftable.
	for _, d := range []struct {
		name     string
		absentOK bool
	}{{"objects", false}, {"objects/pack", true}, {"objects/info", true}} {
		dir := sub(g, d.name)
		if why := listDir(dir, d.absentOK, w, "run `git gc`", func(e fs.DirEntry) string { return plainDirEntry(dir, e) }); why != "" {
			return why
		}
	}
	if why := walkNoLinks(sub(g, "refs"), false, w); why != "" {
		return why
	}
	return walkNoLinks(sub(g, "reftable"), true, w)
}

// plainEntry: p is absent, or a regular file (a folder when dir), not a link or a special file
// like a FIFO, which would make git wait.
func plainEntry(p string, dir bool) string {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return fmt.Sprintf("cannot read %s: %v", tilde(p), pathErr(err))
	case fi.Mode()&fs.ModeSymlink != 0:
		return tilde(p) + " is a link"
	case dir && !fi.IsDir():
		return tilde(p) + " is not a folder"
	case !dir && !fi.Mode().IsRegular():
		return tilde(p) + " is not a regular file"
	}
	return ""
}

// plainDirEntry: an entry the folder dir lists is a folder or a regular file.
func plainDirEntry(dir string, e fs.DirEntry) string {
	switch {
	case e.Type()&fs.ModeSymlink != 0:
		return tilde(sub(dir, e.Name())) + " is a link"
	case !e.IsDir() && !e.Type().IsRegular():
		return tilde(sub(dir, e.Name())) + " is not a regular file or a folder"
	}
	return ""
}

// listDir calls fn for each entry of the folder p, read in chunks, and stops at fn's first
// reason. The folder is opened without following a link or waiting on a FIFO swapped in after
// the Lstat. absentOK lets a missing folder pass, also one removed while it is listed; anything
// else that is not a folder, or does not read, fails. Each entry counts against the find's
// budget; past it the reason names p and fix. In a hook run it stops once the hook's time for
// git has passed (repoCheckSlow).
func listDir(p string, absentOK bool, w *repoWalk, fix string, fn func(fs.DirEntry) string) string {
	if hookTimeUp() {
		return repoCheckSlow
	}
	fi, err := os.Lstat(p)
	switch {
	case absentOK && errors.Is(err, fs.ErrNotExist):
		return ""
	case err != nil:
		return fmt.Sprintf("cannot read %s: %v", tilde(p), pathErr(err))
	case fi.Mode()&fs.ModeSymlink != 0:
		return tilde(p) + " is a link"
	case !fi.IsDir():
		return tilde(p) + " is not a folder"
	}
	d, err := os.OpenFile(p, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if absentOK && errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("cannot read %s: %v", tilde(p), pathErr(err))
	}
	defer d.Close()
	for {
		ents, err := d.ReadDir(256)
		for _, e := range ents {
			if w.left--; w.left < 0 {
				return fmt.Sprintf("the repo check stopped at %s: its git dirs hold more than %d refs and object folders in all; %s", tilde(p), maxRepoEntries, fix)
			}
			if why := fn(e); why != "" {
				return why
			}
		}
		if err == io.EOF || absentOK && errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		if err != nil {
			return fmt.Sprintf("cannot read %s: %v", tilde(p), pathErr(err))
		}
		if hookTimeUp() {
			return repoCheckSlow
		}
	}
}

// walkNoLinks lists p and every folder under it, and fails on the first entry that is neither a
// folder nor a regular file. Folders wait on a list, so only one is open at a time. A folder
// below p may be gone by the time it is listed: deleting a branch, fetch --prune and pack-refs
// remove empty ref folders while scar runs.
func walkNoLinks(p string, absentOK bool, w *repoWalk) string {
	todo := []string{p}
	for len(todo) > 0 {
		d := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		why := listDir(d, absentOK || d != p, w, "run `git pack-refs --all`", func(e fs.DirEntry) string {
			if why := plainDirEntry(d, e); why != "" {
				return why
			}
			if e.IsDir() {
				todo = append(todo, sub(d, e.Name()))
			}
			return ""
		})
		if why != "" {
			return why
		}
	}
	return ""
}

func headFile(p string) string {
	b, err := readSmallFile(p)
	if err != nil {
		return err.Error()
	}
	if !headContent.Match(b) {
		return tilde(p) + " holds neither a branch name nor a commit id"
	}
	return ""
}

// linkedWorktree checks a .git file's target that holds commondir: <common>/worktrees/<id>, whose
// commondir names <common> and whose gitdir names this .git file back. It returns <common>, or
// the reason it fails.
func linkedWorktree(dotGit string, fi fs.FileInfo, wt string, w *repoWalk) (string, string) {
	if filepath.Base(filepath.Dir(wt)) != "worktrees" {
		return "", tilde(dotGit) + " names " + tilde(wt) + ", which is not a linked worktree's folder"
	}
	common := filepath.Dir(filepath.Dir(wt))
	cd, err := readPathFile(sub(wt, "commondir"), wt, "")
	if err != nil {
		return "", err.Error()
	}
	if !sameFile(cd, common) {
		return "", tilde(sub(wt, "commondir")) + " names " + tilde(cd) + ", not " + tilde(common)
	}
	back, err := readPathFile(sub(wt, "gitdir"), wt, "")
	if bfi, serr := os.Lstat(back); err != nil || serr != nil || !os.SameFile(bfi, fi) {
		return "", tilde(sub(wt, "gitdir")) + " does not name " + tilde(dotGit) + "; run `git worktree repair` in it"
	}
	if why := mainGitDir(common, w); why != "" {
		return "", why
	}
	if why := headFile(sub(wt, "HEAD")); why != "" {
		return "", why
	}
	for _, n := range []string{"index", "config.worktree", "logs"} {
		if why := plainEntry(sub(wt, n), n == "logs"); why != "" {
			return "", why
		}
	}
	// The worktree's own refs (refs/bisect, refs/worktree, refs/rewritten), if it has any: in
	// refs, or in reftable in a reftable repo.
	for _, n := range []string{"refs", "reftable"} {
		if why := walkNoLinks(sub(wt, n), true, w); why != "" {
			return "", why
		}
	}
	return common, ""
}

// submoduleParent checks a .git file's target that is not a linked worktree: a submodule's git
// dir, under the modules folder of the git dir of the repo found above <top>, by the same rules.
// It returns that git dir. depth is how many submodules deep top is.
func submoduleParent(top, target string, depth int, w *repoWalk) (string, error) {
	p := sub(top, ".git")
	if depth >= maxSubmoduleDepth {
		return "", refuseRepo(fmt.Sprintf("submodules are nested more than %d deep here (%s)", maxSubmoduleDepth, tilde(w.start)))
	}
	if filepath.Dir(top) == top {
		return "", refuseRepo(tilde(p) + " names " + tilde(target) + ", but no repo above holds it")
	}
	parent, err := findRepoFrom(filepath.Dir(top), depth+1, w)
	if errors.Is(err, errOutsideRepo) {
		return "", refuseRepo(tilde(p) + " names " + tilde(target) + ", but no repo above holds it")
	}
	if err != nil {
		return "", err
	}
	if !underModules(target, sub(parent.gitDir, "modules")) {
		return "", refuseRepo(tilde(p) + " names " + tilde(target) + ", which is not under " + tilde(sub(parent.gitDir, "modules")))
	}
	if why := mainGitDir(target, w); why != "" {
		return "", refuseRepo(why)
	}
	return parent.gitDir, nil
}

// within: p is dir or lies below it, compared by os.SameFile (Lstat) on each folder above p, so
// the letter case a path was typed in does not matter. p has its links resolved.
func within(p, dir string) bool {
	dfi, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	for d := p; ; d = filepath.Dir(d) {
		if fi, err := os.Lstat(d); err == nil && os.SameFile(fi, dfi) {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

// underModules: a folder above target, reached with no link on the way, is the modules folder
// itself (os.SameFile, so the letter case a path was typed in does not matter).
func underModules(target, modules string) bool {
	mfi, err := os.Lstat(modules)
	if err != nil || !mfi.IsDir() {
		return false
	}
	for d := filepath.Dir(target); ; d = filepath.Dir(d) {
		fi, err := os.Lstat(d)
		if err != nil || fi.Mode()&fs.ModeSymlink != 0 {
			return false
		}
		if os.SameFile(fi, mfi) {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

// submoduleWorktreeIsTop: the submodule's core.worktree, relative to its git dir, names <top>,
// so the git dir really belongs to this folder. It is read with the repo pinned.
func submoduleWorktreeIsTop(r foundRepo) error {
	v, ok, err := gitConfigGet(&gitRepo{top: r.top, gitDir: r.gitDir, common: r.common, dotGit: r.dotGit}, "core.worktree")
	if err != nil {
		return err
	}
	if !ok {
		return refuseRepo(tilde(r.gitDir) + " has no core.worktree, so it names no work tree")
	}
	wt := v
	if !strings.HasPrefix(wt, "/") {
		wt = sub(r.gitDir, wt)
	}
	if !sameFile(wt, r.top) {
		return refuseRepo(fmt.Sprintf("the core.worktree of %s is \"%s\", which is not %s", tilde(r.gitDir), v, tilde(r.top)))
	}
	return nil
}

// maxPathFile is the size limit for the small files section 3 reads.
const maxPathFile = 4 << 10

// readSmallFile reads a regular file (not a link) of at most 4 KB. It opens without following a
// link and without waiting on a FIFO swapped in after the check.
func readSmallFile(p string) ([]byte, error) {
	if isLink(p) {
		return nil, errors.New(tilde(p) + " is a link")
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %v", tilde(p), pathErr(err))
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, errors.New(tilde(p) + " is not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxPathFile+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %v", tilde(p), pathErr(err))
	}
	if len(b) > maxPathFile {
		return nil, errors.New(tilde(p) + " is larger than 4 KB")
	}
	return b, nil
}

// readPathFile reads a .git file, a commondir or a worktree's gitdir as git does: only trailing
// \n and \r are removed, spaces are kept. A relative path is joined as text to rel, then
// resolved with links (links before "..", as git does).
func readPathFile(p, rel, prefix string) (string, error) {
	b, err := readSmallFile(p)
	if err != nil {
		return "", err
	}
	s, ok := strings.CutPrefix(string(b), prefix)
	if !ok {
		return "", fmt.Errorf("%s does not start with \"%s\"", tilde(p), prefix)
	}
	s = strings.TrimRight(s, "\r\n")
	if s == "" || strings.ContainsRune(s, 0) {
		return "", errors.New(tilde(p) + " does not hold a path")
	}
	if !strings.HasPrefix(s, "/") {
		s = sub(rel, s)
	}
	real, err := filepath.EvalSymlinks(s)
	if err != nil {
		return "", fmt.Errorf("%s names \"%s\", which cannot be found: %v", tilde(p), s, pathErr(err))
	}
	return real, nil
}

func pathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func isLink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

func ownedByYou(p string) string {
	fi, err := os.Stat(p)
	if err != nil {
		return fmt.Sprintf("cannot read %s: %v", tilde(p), pathErr(err))
	}
	uid, ok := fileOwner(fi)
	if !ok {
		return tilde(p) + ": no owner information"
	}
	if uid != os.Getuid() {
		return fmt.Sprintf("%s is owned by user %d, not by you", tilde(p), uid)
	}
	return ""
}
