package main

// The fill's temp folder: its lock, done with its own walk, and the sweep of fills a dead hs left.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// fillAge is how long ago a fill's folder must have changed before a sweep may remove it; tests set it.
var fillAge = 10 * time.Minute

// sweepFills removes fills that earlier hs runs left behind and nothing holds any more.
func sweepFills() {
	dir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return
	}
	// ReadDir and a prefix, never a glob: a [, * or ? in TMPDIR would match other folders.
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer r.Close()
	d, err := r.Open(".")
	if err != nil {
		return
	}
	defer d.Close()
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "hs-verify-") {
			sweepOne(r, d, e.Name())
		}
	}
}

// sweepOne removes one old fill of this user whose lock is missing or free; anything else stays.
func sweepOne(r *os.Root, d *os.File, name string) {
	fi, err := r.Lstat(name)
	if err != nil || !sweepable(fi, time.Now()) {
		return
	}
	sub, err := r.OpenRoot(name)
	if err != nil {
		return
	}
	defer sub.Close()
	if now, err := sub.Stat("."); err != nil || !os.SameFile(fi, now) {
		return
	}
	lfi, err := sub.Lstat("lock")
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil || !lfi.Mode().IsRegular():
		return
	default:
		// O_NONBLOCK: a FIFO put there after the Lstat must not block the sweep.
		lock, err := sub.OpenFile("lock", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return
		}
		defer lock.Close()
		if now, err := lock.Stat(); err != nil || !os.SameFile(lfi, now) || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return
		}
	}
	removeIn(r, d, name, statDev(fi), false)
}

// sweepable: a real folder, not a link, owned by this user, that changed over fillAge ago.
func sweepable(fi fs.FileInfo, now time.Time) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && fi.IsDir() && int(st.Uid) == os.Getuid() && !changeTime(st).After(now.Add(-fillAge))
}

// makeTemp makes the temp folder and its lock, which keeps the sweep away while hs or the command lives.
func makeTemp(f *fill) error {
	parent, err := filepath.Abs(os.TempDir())
	if err != nil {
		return fillMachine("the temp folder cannot be found: "+errnoText(err), "Set TMPDIR to an absolute path")
	}
	// Under the cancel mutex, so the signal handler either comes first and nothing is made, or finds done registered.
	cancelReg.Lock()
	if cancelReg.on {
		cancelReg.Unlock()
		select {} // only the signal handler exits
	}
	defer cancelReg.Unlock()
	tmp, err := os.MkdirTemp(parent, "hs-verify-")
	if err != nil {
		return fillMachine("the temp folder cannot be made: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	lock, err := os.OpenFile(tmp+"/lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		removeTemp(tmp)
		return fillMachine("the temp folder's lock cannot be made: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		removeTemp(tmp)
		return fillMachine("the temp folder's lock cannot be taken: "+errnoText(err), "Set TMPDIR to a folder on a disk that supports file locks")
	}
	f.tmp, f.lock = tmp, lock
	var once sync.Once
	f.done = func() {
		once.Do(func() {
			removeTemp(tmp)
			lock.Close()
		})
	}
	cancelReg.dones = append(cancelReg.dones, f.done)
	return nil
}

// removeTemp removes the folder path with the walk; its parent is only read.
func removeTemp(path string) {
	r, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return
	}
	defer r.Close()
	d, err := r.Open(".")
	if err != nil {
		return
	}
	defer d.Close()
	name := filepath.Base(path)
	if fi, err := r.Lstat(name); err == nil {
		removeIn(r, d, name, statDev(fi), false)
	}
}

// removeIn removes name from the folder r (open as d), a folder's entries first; fix says d is inside the fill.
func removeIn(r *os.Root, d *os.File, name string, dev uint64, fix bool) error {
	fi, err := r.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		if statDev(fi) != dev {
			return syscall.EXDEV // a mount inside the fill is never crossed
		}
		if err := emptyIn(r, d, name, fi, dev); err != nil {
			return err
		}
	}
	err = r.Remove(name)
	if errors.Is(err, fs.ErrPermission) {
		// Flags before modes: a uchg folder refuses chmod.
		clearFlags(int(d.Fd()), name, fi.Mode()&fs.ModeSymlink != 0)
		if fix {
			clearFlags(int(d.Fd()), ".", false)
			d.Chmod(0o700)
		}
		err = r.Remove(name)
	}
	return err
}

// emptyIn removes every entry of the folder name, opened only if it is still the folder fi describes.
func emptyIn(r *os.Root, d *os.File, name string, fi fs.FileInfo, dev uint64) error {
	sub, sd, err := openIn(r, name, fi)
	if errors.Is(err, fs.ErrPermission) {
		clearFlags(int(d.Fd()), name, false)
		r.Chmod(name, 0o700)
		sub, sd, err = openIn(r, name, fi)
	}
	if err != nil {
		return err
	}
	defer sub.Close()
	defer sd.Close()
	names, err := sd.Readdirnames(-1)
	if err != nil {
		return err
	}
	var first error
	for _, n := range names {
		if err := removeIn(sub, sd, n, dev, true); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// openIn opens the folder name in r as a root and a file; os.Root follows a link inside r, so the result must be fi itself.
func openIn(r *os.Root, name string, fi fs.FileInfo) (*os.Root, *os.File, error) {
	sub, err := r.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	sd, err := sub.Open(".")
	if err == nil {
		now, serr := sd.Stat()
		if serr == nil && os.SameFile(fi, now) {
			return sub, sd, nil
		}
		sd.Close()
		err = syscall.ESTALE
	}
	sub.Close()
	return nil, nil, err
}

func statDev(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}
