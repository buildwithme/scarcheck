package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// linkRule says what a walk does with a link at a part of rel.
type linkRule int

const (
	noLinks     linkRule = iota // a link at any part is refused
	inRepoLinks                 // a relative link that stays in the repo is followed
	checkRead                   // inRepoLinks, and a path into .hindsight is skipped without a count
)

// fileRefused is a repo file the layer will not read or write, and why.
type fileRefused struct{ Rel, Reason string }

func (e *fileRefused) Error() string { return e.Rel + " " + e.Reason }

// repoDir is the repo's top level, where every read and write under the repo starts.
type repoDir struct {
	root string
}

func (r *Repo) files() (*repoDir, error) { return &repoDir{root: r.Root}, nil }

func (d *repoDir) full(rel string) string { return filepath.Join(d.root, filepath.FromSlash(rel)) }

func (d *repoDir) readIn(rel string, max int64, rule linkRule) ([]byte, error) {
	return os.ReadFile(d.full(rel))
}

func (d *repoDir) openIn(rel string, max int64) (io.ReadCloser, error) {
	f, err := os.Open(d.full(rel))
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (d *repoDir) statIn(rel string, rule linkRule) (fs.FileInfo, error) {
	return os.Stat(d.full(rel))
}

func (d *repoDir) listIn(rel string, rule linkRule) ([]fs.DirEntry, error) {
	return os.ReadDir(d.full(rel))
}

// resolveIn is the path below the top, slash-separated, of the file rel's links lead to.
func (d *repoDir) resolveIn(rel string, rule linkRule) (string, error) {
	real, err := resolveLink(d.full(rel))
	if err != nil {
		return "", err
	}
	out, err := filepath.Rel(d.root, real)
	if err != nil || !within(real, d.root) || out == ".." || strings.HasPrefix(out, ".."+string(filepath.Separator)) {
		return "", &fileRefused{rel, "is a link that leaves the repo"}
	}
	if inGitDir(d.root, real) {
		return "", &fileRefused{rel, "links into the repo's git folder"}
	}
	return filepath.ToSlash(out), nil
}

func (d *repoDir) writeIn(rel string, data []byte, mode os.FileMode, rule linkRule) error {
	return writeAtomic(d.full(rel), data, mode)
}

func (d *repoDir) appendIn(rel string, data []byte) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	p := d.full(rel)
	if err := stateLink(p); err != nil {
		return err
	}
	if err := ensureDir(&Repo{Root: d.root}, path.Dir(rel)); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	f.Chmod(0o600) // a file made before 0600 was the rule is tightened too
	_, err = f.Write(data)
	return err
}

// withLog runs fn with the log at rel locked (flock), so two parallel hooks never use the same record.
func (d *repoDir) withLog(rel string, fn func(records io.Reader, add func([]byte) error) error) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	p := d.full(rel)
	if err := stateLink(p); err != nil {
		return err
	}
	if err := ensureDir(&Repo{Root: d.root}, path.Dir(rel)); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	add := func(b []byte) error {
		_, err := f.Write(b)
		return err
	}
	return fn(struct{ io.Reader }{f}, add) // the wrapper keeps the *os.File inside the layer
}

func (d *repoDir) removeIn(rel string, rule linkRule) error {
	return removeFile(d.full(rel))
}

func (d *repoDir) renameIn(dirRel, oldName, newName string) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	return os.Rename(filepath.Join(d.full(dirRel), oldName), filepath.Join(d.full(dirRel), newName))
}

func (d *repoDir) mkdirIn(rel string, mode os.FileMode) error {
	return os.MkdirAll(d.full(rel), mode)
}

// hooksDir is the folder git runs hooks from, as gitHooksDir judges it.
type hooksDir struct {
	dir string
}

func hooksDirOf(r *Repo) (hooksDir, error) {
	dir, err := gitHooksDir(r.Root)
	return hooksDir{dir: dir}, err
}

// readHookIn follows a link at name only under inRepoLinks, and only while it stays in the repo, as hs hooks status shows it.
func (d *repoDir) readHookIn(h hooksDir, name string, max int64, rule linkRule) ([]byte, error) {
	p := filepath.Join(h.dir, name)
	if rule == noLinks || !isLink(p) {
		return readHook(p)
	}
	real, ok := insideRoot(d.root, p)
	if !ok {
		return nil, &fileRefused{name, "is a link that leaves the repo"}
	}
	return readRegular(real, syscall.O_NOFOLLOW)
}

func (d *repoDir) writeHookIn(h hooksDir, name, keep string, data []byte, mode os.FileMode) error {
	if keep != "" {
		keep = filepath.Join(h.dir, keep)
	}
	return writeHook(filepath.Join(h.dir, name), keep, data, mode)
}

func (d *repoDir) removeHookIn(h hooksDir, name string) error {
	return removeFile(filepath.Join(h.dir, name))
}

func (d *repoDir) renameHookIn(h hooksDir, oldName, newName string) error {
	if err := memoryStopped(); err != nil {
		return err
	}
	return os.Rename(filepath.Join(h.dir, oldName), filepath.Join(h.dir, newName))
}

// refusalErr turns a layer error into the caller's code; name "" shows the refused file's own path.
func refusalErr(code, name string, err error) *HSError {
	why := err.Error()
	var fr *fileRefused
	if errors.As(err, &fr) {
		why = fr.Reason
		if name == "" {
			name = fr.Rel
		}
	}
	switch code {
	case "HS041":
		return &HSError{Code: code, Exit: 1, Message: visible(name) + " cannot be read, so it was not changed: " + visible(why)}
	case "HS030":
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
	homeConfig   homeKind = iota // the credentials and the allowance key
	homePersonal                 // pulled personal lessons, one folder per workspace
	homeCache                    // crash reports
	homeAgent                    // user-scope agent settings, under the home folder itself
)

var errNoHome = fmt.Errorf("the home folder is not known: %w", fs.ErrNotExist)

// homePath is the file rel in the folder of kind k; false when that folder is not known.
func homePath(k homeKind, rel string) (string, bool) {
	if !filepath.IsLocal(rel) {
		return "", false
	}
	var base string
	switch k {
	case homeConfig:
		d, err := os.UserConfigDir()
		if err != nil {
			return "", false
		}
		base = filepath.Join(d, "hindsight")
	case homePersonal:
		d := os.Getenv("XDG_CONFIG_HOME")
		if home, err := os.UserHomeDir(); d == "" && err == nil {
			d = filepath.Join(home, ".config")
		}
		if d == "" {
			return "", false
		}
		base = filepath.Join(d, "hindsight", "personal")
	case homeCache:
		base = filepath.Join(os.Getenv("HOME"), ".cache", "hindsight")
		if d, err := os.UserCacheDir(); err == nil {
			base = filepath.Join(d, "hindsight")
		}
	case homeAgent:
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		base = home
	default:
		return "", false
	}
	return filepath.Join(base, rel), true
}

func readHome(k homeKind, rel string, max int64) ([]byte, error) {
	p, ok := homePath(k, rel)
	if !ok {
		return nil, errNoHome
	}
	return os.ReadFile(p)
}

func openHome(k homeKind, rel string) (io.ReadCloser, error) {
	p, ok := homePath(k, rel)
	if !ok {
		return nil, errNoHome
	}
	return openOutside(p)
}

// writeHome makes the missing folders 0700, as the credentials folder is made.
func writeHome(k homeKind, rel string, data []byte, mode os.FileMode) error {
	p, ok := homePath(k, rel)
	if !ok {
		return errNoHome
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return writeAtomic(p, data, mode)
}

func removeHome(k homeKind, rel string) error {
	p, ok := homePath(k, rel)
	if !ok {
		return errNoHome
	}
	return removeFile(p)
}

func statHome(k homeKind, rel string) (fs.FileInfo, error) {
	p, ok := homePath(k, rel)
	if !ok {
		return nil, errNoHome
	}
	return os.Stat(p)
}

// openOutside opens a file outside every repo that the agent names, such as its transcript.
func openOutside(p string) (io.ReadCloser, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// appendOutside appends to a file the CI runner names, such as $GITHUB_STEP_SUMMARY.
func appendOutside(p string, data []byte) error {
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// writeGlobalHook writes a hook in a core.hooksPath the person set in their own global or system config.
func writeGlobalHook(p, keep string, data []byte, mode os.FileMode) error {
	return writeHook(p, keep, data, mode)
}
