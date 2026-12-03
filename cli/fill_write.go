package main

// The fill's list and writes: ls-tree, the name rules, folders, files and submodules.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

var (
	// unreadTree is git's word for a folder's tree a partial clone does not hold (a --filter=tree:0 clone).
	unreadTree = regexp.MustCompile(`error: Could not read ([0-9a-f]{40,64})`)
	// notTree is git's word for a tree entry that names an object of another type.
	notTree = regexp.MustCompile(`error: Object [0-9a-f]{40,64} not a tree`)
	// wrongType is git's word for an object the commit names as another type than it has, at any exit (git can segfault after it).
	wrongType = regexp.MustCompile(`error: object [0-9a-f]{40,64} is a [a-z]+, not a [a-z]+`)
	// damagedObject names the damaged object in git's last line, not a pack's checksum or a folder of the repo's path.
	damagedObject = regexp.MustCompile(`(?:loose|packed) object ([0-9a-f]{40,64}) \(stored in `)
	// badTree is git dying on the bytes of a tree the commit holds.
	badTree = []string{"fatal: empty filename in tree entry", "fatal: too-short tree object", "fatal: malformed mode in tree entry"}
	// badCommit is git refusing the commit object's own lines: garbage, or a tree or parent line that is not an id.
	badCommit = []string{"error: bogus commit object ", "error: bad tree pointer in commit ", "error: bad parents in commit "}
	// badName is git finding no object for the name it was given.
	badName = regexp.MustCompile(`fatal: Not a valid object name (\S+)`)
	// promisorFetch is git 2.43 (and later, with GIT_NO_LAZY_FETCH) refusing to get an object this clone does not hold.
	promisorFetch = regexp.MustCompile(`could not fetch ([0-9a-f]{40,64}) from promisor remote`)
)

// listTree lists the commit's entries with one runner call, ls-tree -r -z -l --full-tree, read as
// git writes it: it stops at the first entry past fillMaxCount, or past the listing caps.
func listTree(repo, rev string) ([]fillEntry, error) {
	var entries []fillEntry
	var c listCount
	err := gitEach(repo, func(rec []byte, cut bool) error {
		if cut {
			return fillRefused("git listed an entry Scarcheck cannot read: " + visible(string(rec)))
		}
		if len(entries) == fillMaxCount {
			return fillRefused(fmt.Sprintf("more than %d files and folders", fillMaxCount))
		}
		e, err := parseTreeRecord(string(rec))
		if err != nil {
			return err
		}
		if herr := c.add(len(e.path)); herr != nil {
			return herr
		}
		entries = append(entries, e)
		return nil
	}, "ls-tree", "-r", "-z", "-l", "--full-tree", rev)
	if err != nil {
		return nil, treeListErr(err)
	}
	return entries, nil
}

// treeListErr sorts a replay's failed ls-tree (listTree's, or commitTree's in evalAt) by git's words: SC002 for the commit, SC012 for the clone.
func treeListErr(err error) error {
	var herr *HSError
	if errors.As(err, &herr) && strings.HasPrefix(herr.Message, listCapPrefix) {
		return fillRefused("its list of files has " + strings.TrimPrefix(herr.Message, listCapPrefix)) // a listing cap: a list that long is the commit's
	}
	// git's stderr, after its exit or its death by a signal; empty for the runner's own refusals and limits, which go back unchanged
	code, msg := -1, ""
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
		_, msg, _ = strings.Cut(err.Error(), ee.Error()+": ")
	}
	has := func(s string) bool { return strings.Contains(msg, s) }
	switch m := unreadTree.FindStringSubmatch(msg); {
	case has(" is corrupt"):
		id := ""
		if d := damagedObject.FindStringSubmatch(msg); d != nil {
			id = " " + d[1]
		}
		return fillMissing("a damaged git object" + id)
	case m != nil && code == 1:
		return fillMissing("the folder with git object " + m[1])
	case wrongType.MatchString(msg), code == 128 && slices.ContainsFunc(badCommit, has):
		return fillRefused("git cannot list its files: " + visible(msg))
	case has("error: exceeded maximum allowed tree depth"):
		// git reads the setting from its global and system config too, and no check kind reads past it
		e := fillRefused("a path in this commit is deeper than git's core.maxTreeDepth allows")
		e.Fix = []string{"Find the setting with git config --show-origin core.maxTreeDepth"}
		return e
	case code == 128 && has("from promisor remote"):
		id := ""
		if d := promisorFetch.FindStringSubmatch(msg); d != nil {
			id = " " + d[1]
		}
		return fillMissing("a git object this clone does not hold" + id)
	case code == 128 && has("fatal: not a tree object"):
		// git says the same for a commit this clone lacks and for one whose own tree it lacks (a --filter=tree:0 clone)
		return fillMissing("the commit or its top folder")
	case code == 128 && badName.MatchString(msg):
		return fillMissing("the commit " + visible(badName.FindStringSubmatch(msg)[1])) // a parent a shallow clone cut off, or a root commit's
	case code == 1 && notTree.MatchString(msg), code == 128 && slices.ContainsFunc(badTree, has):
		return fillRefused("git cannot list its files: " + visible(msg))
	}
	return err
}

// parseTreeList reads ls-tree -z output: each record ends with a NUL, so a last one without is cut short.
func parseTreeList(out string) ([]fillEntry, error) {
	recs := strings.Split(out, "\x00")
	if last := recs[len(recs)-1]; last != "" {
		return nil, fillRefused("git listed an entry Scarcheck cannot read: " + visible(last))
	}
	entries := make([]fillEntry, 0, len(recs)-1)
	for _, rec := range recs[:len(recs)-1] {
		e, err := parseTreeRecord(rec)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// parseTreeRecord reads "<mode> SP <type> SP <object> SP+ <size> TAB <path>"; the path may hold any byte but NUL.
func parseTreeRecord(rec string) (fillEntry, error) {
	bad := func() (fillEntry, error) {
		return fillEntry{}, fillRefused("git listed an entry Scarcheck cannot read: " + visible(rec))
	}
	meta, path, ok := strings.Cut(rec, "\t")
	mode, rest, ok1 := strings.Cut(meta, " ")
	typ, rest, ok2 := strings.Cut(rest, " ")
	obj, rest, ok3 := strings.Cut(rest, " ")
	size := strings.TrimLeft(rest, " ")
	if !ok || !ok1 || !ok2 || !ok3 || !fullObjectID.MatchString(obj) || size == "" {
		return bad()
	}
	e := fillEntry{mode: mode, typ: typ, obj: obj, size: -1, path: path}
	switch {
	case mode == "160000" && typ == "commit" && size == "-":
		return e, nil
	case (mode == "100644" || mode == "100755" || mode == "120000") && typ == "blob":
		if size == "BAD" {
			return fillEntry{}, fillMissing(visible(path))
		}
		n, err := strconv.ParseInt(size, 10, 64)
		if err != nil || strings.Trim(size, "0123456789") != "" {
			return bad() // ParseInt alone takes a sign
		}
		e.size = n
		return e, nil
	case mode != "100644" && mode != "100755" && mode != "120000" && mode != "160000":
		return fillEntry{}, fillRefused("it holds an entry of a kind Scarcheck does not write (mode " + visible(mode) + "): " + visible(path))
	}
	return bad()
}

// checkNames refuses names that could act as a repo or leave the folder, and skips .hg entries.
func checkNames(entries []fillEntry, skips *fillSkips) ([]fillEntry, error) {
	kept := make([]fillEntry, 0, len(entries))
	for _, e := range entries {
		hg := false
		for _, part := range strings.Split(e.path, "/") {
			switch {
			case part == "" || part == "." || part == "..":
				return nil, fillRefused("it holds a path with an empty, . or .. part: " + visible(e.path))
			case likeGit(part):
				return nil, fillRefused("it holds a file named like .git: " + visible(e.path))
			case likeName(part, ".hg"):
				hg = true
			}
		}
		if hg {
			skips.hg = append(skips.hg, e.path)
			continue
		}
		kept = append(kept, e)
	}
	return kept, nil
}

// likeGit is a name part HFS+ or NTFS could take for .git: .git or git~1, then dots and spaces, then the end or an NTFS stream.
func likeGit(part string) bool { return likeName(part, ".git", "git~1") }

// likeName is a name part HFS+ or NTFS could take for one of names: one of them, then dots and spaces, then the end or an NTFS stream.
func likeName(part string, names ...string) bool {
	p := foldName(part)
	for _, pre := range names {
		pre = foldName(pre)
		n := 0
		for range utf8.RuneCountInString(pre) {
			if n == len(p) {
				break
			}
			_, w := utf8.DecodeRuneInString(p[n:])
			n += w
		}
		if strings.EqualFold(p[:n], pre) {
			rest := strings.TrimLeft(p[n:], ". ")
			if rest == "" || rest[0] == ':' {
				return true
			}
		}
	}
	return false
}

// nameLetters are the characters a disk that ignores case takes as more than one letter, which strings.EqualFold leaves apart.
var nameLetters = strings.NewReplacer("ß", "ss", "ẞ", "ss", "ﬀ", "ff", "ﬁ", "fi", "ﬂ", "fl", "ﬃ", "ffi", "ﬄ", "ffl", "ﬅ", "st", "ﬆ", "st")

// foldName drops the characters HFS+ ignores in names and spells out ß and the Latin ligatures; compare its results with strings.EqualFold.
func foldName(part string) string {
	b := make([]byte, 0, len(part))
	for i := 0; i < len(part); {
		r, n := utf8.DecodeRuneInString(part[i:])
		if !(r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x206a && r <= 0x206f || r == 0xfeff) {
			b = append(b, part[i:i+n]...)
		}
		i += n
	}
	return nameLetters.Replace(string(b))
}

// writeFill makes wt, opens the root on it, then writes folders (links' folders too), files and submodules; the links come later.
func writeFill(f *fill, entries []fillEntry) error {
	if err := fillStep(f); err != nil {
		return err
	}
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		return fillMachine("the folder for the files cannot be made: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	if err := fillStep(f); err != nil {
		return err
	}
	wt, err := os.OpenRoot(f.dir)
	if err != nil {
		return fillMachine("the folder for the files cannot be opened: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	f.wt = wt
	for _, e := range entries {
		parts := strings.Split(e.path, "/")
		for i := 1; i < len(parts); i++ {
			if err := f.mkdir(strings.Join(parts[:i], "/")); err != nil {
				return err
			}
		}
		var err error
		switch e.mode {
		case "120000":
			continue // the links step makes the link in the folders made here, and makes none itself
		case "160000":
			// a submodule's folder stays out of made, so a second entry by its name is refused and nothing lands in it
			if err = fillStep(f); err == nil {
				err = writeErr(f.wt.Mkdir(e.path, 0o755), e.path)
			}
		default:
			err = f.writeFile(e)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// mkdir makes one folder of the fill once; "exists" on a folder the fill did not make is two names the disk merged.
func (f *fill) mkdir(dir string) error {
	if f.made[dir] {
		return nil
	}
	if err := fillStep(f); err != nil {
		return err
	}
	if err := f.wt.Mkdir(dir, 0o755); err != nil {
		return writeErr(err, dir)
	}
	f.made[dir] = true
	return nil
}

// writeFile writes one blob as 0644 or 0755, whatever other bits the tree names, never through a link or over a file.
func (f *fill) writeFile(e fillEntry) error {
	b, err := f.blob(e.path)
	if err != nil {
		return err
	}
	perm := os.FileMode(0o644)
	if e.mode == "100755" {
		perm = 0o755
	}
	if err := fillStep(f); err != nil {
		return err
	}
	w, err := f.wt.OpenFile(e.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return writeErr(err, e.path)
	}
	_, err = w.Write(b)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return writeErr(err, e.path)
}

// writeErr names who is at fault for a failed write: the commit for a name the disk merged or refuses, else this machine.
func writeErr(err error, path string) error {
	var n syscall.Errno
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrExist):
		return fillRefused("two names in this commit are the same on this disk: " + visible(path))
	case errors.As(err, &n) && (n == syscall.EILSEQ || n == syscall.ENAMETOOLONG || n == syscall.EINVAL):
		return fillRefused("this disk refuses a name in it (" + n.Error() + "): " + visible(path))
	}
	return fillMachine("writing "+visible(path)+" failed: "+errnoText(err), "Free some disk space, or set TMPDIR to a folder you can write to")
}
