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
	"syscall"
)

// fileOwner is the uid that owns a file; a test seam.
var fileOwner = func(fi fs.FileInfo) (int, bool) {
	st, ok := statOf(fi)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// errOutsideRepo: no repo holds the folder, so no git process starts there.
var errOutsideRepo = errors.New("not inside a git repository")

// foundRepo is a repo Go found and checked. Every path is absolute, with links resolved.
type foundRepo struct {
	top, gitDir, common string
	dotGit              fs.FileInfo // <top>/.git as it was checked (Lstat)
}

func refuseRepo(reason string) *HSError {
	return &HSError{Code: "HS002", Exit: 3, Message: "Hindsight does not read this repo: " + reason,
		Why: "Hindsight checks a repo's .git before git runs there, so that git reads only that repo\nand writes nothing outside it.",
		Fix: []string{"Fix or remove what it names, or run hs in a plain clone of the repo"}}
}

// sub joins a name to a folder as text, as git does: filepath.Join would clean a ".." away
// before the links in front of it are resolved.
func sub(dir, name string) string {
	if strings.HasSuffix(dir, "/") {
		return dir + name
	}
	return dir + "/" + name
}

// findRepo is section 2: from dir, links resolved, up to the first folder that decides.
func findRepo(dir string) (foundRepo, error) {
	start, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return foundRepo{}, errOutsideRepo
	}
	return findRepoFrom(start)
}

// findRepoFrom walks up from start (links resolved). A folder that holds HEAD, objects and refs
// is outside a repo (git would refuse it as a bare repo or as the inside of .git). The first
// .git entry decides, and the walk never goes on past one that fails. It stops at a file system
// boundary and, in test builds, below a GIT_CEILING_DIRECTORIES entry.
func findRepoFrom(start string) (foundRepo, error) {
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
		st, ok := statOf(fi)
		if !ok {
			return foundRepo{}, errOutsideRepo
		}
		if d == start {
			dev = uint64(st.Dev)
		} else if uint64(st.Dev) != dev {
			return foundRepo{}, errOutsideRepo
		}
		if holdsAll(d, "HEAD", "objects", "refs") {
			return foundRepo{}, errOutsideRepo
		}
		gfi, err := os.Lstat(sub(d, ".git"))
		if err == nil {
			return checkDotGit(d, gfi)
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return foundRepo{}, errOutsideRepo // a folder hs cannot look into: git is not asked either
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
// variable could make hs think it is outside a repo.
func ceilingDirs() map[string]bool {
	if !hstestBuild {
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
func checkDotGit(top string, fi fs.FileInfo) (foundRepo, error) {
	p := sub(top, ".git")
	var r foundRepo
	parent := "" // the git dir that holds a submodule's
	switch {
	case fi.IsDir():
		if why := mainGitDir(p); why != "" {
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
			common, why := linkedWorktree(p, fi, target)
			if why != "" {
				return foundRepo{}, refuseRepo(why)
			}
			r = foundRepo{top: top, gitDir: target, common: common, dotGit: fi}
		} else {
			if parent, err = submoduleParent(top, target); err != nil {
				return foundRepo{}, err
			}
			r = foundRepo{top: top, gitDir: target, common: target, dotGit: fi}
		}
	default:
		return foundRepo{}, refuseRepo(tilde(p) + " is a link or a special file")
	}
	// Git skips its own ownership check (safe.directory) for a repo named in GIT_DIR, so hs keeps it.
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
// that sends git to another repo's objects or refs, and no link where git reads or writes the
// index, refs or packs. It returns the reason it fails, or "".
func mainGitDir(g string) string {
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
	for _, n := range []string{"index", "packed-refs", "objects/pack", "objects/info"} {
		if isLink(sub(g, n)) {
			return tilde(sub(g, n)) + " is a link"
		}
	}
	if d, err := os.Open(sub(g, "objects/pack")); err == nil {
		ents, _ := d.ReadDir(-1)
		d.Close()
		for _, e := range ents {
			if e.Type()&fs.ModeSymlink != 0 {
				return tilde(sub(g, "objects/pack/"+e.Name())) + " is a link"
			}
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
func linkedWorktree(dotGit string, fi fs.FileInfo, wt string) (string, string) {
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
	if why := mainGitDir(common); why != "" {
		return "", why
	}
	if why := headFile(sub(wt, "HEAD")); why != "" {
		return "", why
	}
	if isLink(sub(wt, "index")) {
		return "", tilde(sub(wt, "index")) + " is a link"
	}
	return common, ""
}

// submoduleParent checks a .git file's target that is not a linked worktree: a submodule's git
// dir, under the modules folder of the git dir of the repo found above <top>, by the same rules.
// It returns that git dir.
func submoduleParent(top, target string) (string, error) {
	p := sub(top, ".git")
	if filepath.Dir(top) == top {
		return "", refuseRepo(tilde(p) + " names " + tilde(target) + ", but no repo above holds it")
	}
	parent, err := findRepoFrom(filepath.Dir(top))
	if errors.Is(err, errOutsideRepo) {
		return "", refuseRepo(tilde(p) + " names " + tilde(target) + ", but no repo above holds it")
	}
	if err != nil {
		return "", err
	}
	// Both paths have their links resolved, so a target under <g>/modules/ has no link between.
	if !strings.HasPrefix(target, sub(parent.gitDir, "modules/")) {
		return "", refuseRepo(tilde(p) + " names " + tilde(target) + ", which is not under " + tilde(sub(parent.gitDir, "modules")))
	}
	if why := mainGitDir(target); why != "" {
		return "", refuseRepo(why)
	}
	return parent.gitDir, nil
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
		return refuseRepo(fmt.Sprintf("the core.worktree of %s is %q, which is not %s", tilde(r.gitDir), v, tilde(r.top)))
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
		return "", fmt.Errorf("%s does not start with %q", tilde(p), prefix)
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
		return "", fmt.Errorf("%s names %q, which cannot be found: %v", tilde(p), s, pathErr(err))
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
