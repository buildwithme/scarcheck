package main

// The fill's temp folder: its lock, done with its own walk, and the sweep of fills a dead scar left.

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

// Test seams: walkSeam runs before a walk opens a folder, rootSeam between that open and the root made from it, attrSeam between an entry's check and the change of its flags or mode (macOS), sweepSeam once a fill passed every sweep rule.
var walkSeam, rootSeam, attrSeam, sweepSeam func(name string)

// sweepFills removes fills that earlier scar runs left behind and nothing holds any more.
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
		if strings.HasPrefix(e.Name(), "scar-verify-") {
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
	var sub *os.Root
	var sd *os.File
	var lfi fs.FileInfo
	look := func() error { // the folder, and its lock when there is one
		var err error
		if sub, sd, err = openIn(r, name, fi); err != nil {
			return err
		}
		if lfi, err = sub.Lstat("lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			sub.Close()
			sd.Close()
			return err
		}
		return nil
	}
	err = look()
	if errors.Is(err, fs.ErrPermission) {
		// the command can take its fill's own rights away (chmod 000 .., chmod 600 ..) before scar is killed
		clearFlags(int(d.Fd()), name)
		chmodDir(int(d.Fd()), name, fi, 0o700)
		err = look()
	}
	if err != nil {
		return
	}
	defer sub.Close()
	defer sd.Close()
	if lfi != nil {
		// Read-write as every open of the lock, read-only once the command took writing away (0400, uchg, uappnd); Root.OpenFile follows a link, so the file opened must be the entry itself, and O_NONBLOCK keeps a read-only open of a FIFO from blocking.
		lock, err := sub.OpenFile("lock", os.O_RDWR|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			lock, err = sub.OpenFile("lock", os.O_RDONLY|syscall.O_NONBLOCK, 0)
		}
		if err != nil {
			return
		}
		defer lock.Close()
		now, err := lock.Stat()
		if err != nil || !os.SameFile(lfi, now) || !now.Mode().IsRegular() || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return
		}
	}
	if sweepSeam != nil {
		sweepSeam(name)
	}
	removeTop(r, d, name, fi)
}

// sweepable: a real folder, not a link, owned by this user, that changed over fillAge ago.
func sweepable(fi fs.FileInfo, now time.Time) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && fi.IsDir() && int(st.Uid) == os.Getuid() && !changeTime(st).After(now.Add(-fillAge))
}

// makeTemp makes the temp folder and its lock, which keeps the sweep away while scar or the command lives.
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
	tmp, err := os.MkdirTemp(parent, "scar-verify-")
	if err != nil {
		return fillMachine("the temp folder cannot be made: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	made, err := os.Lstat(tmp)
	if err != nil {
		os.Remove(tmp)
		return fillMachine("the temp folder cannot be read: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	// Read-write, as every open of the lock: an NFSv4 client refuses a shared lock on a write-only file and an exclusive one on a read-only file.
	lock, err := os.OpenFile(tmp+"/lock", os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		removeTemp(tmp, made)
		return fillMachine("the temp folder's lock cannot be made: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	// Shared: the command gets its own shared lock (commandLock), so dropping its lock never drops scar's; the sweep needs LOCK_EX.
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		lock.Close()
		removeTemp(tmp, made)
		return fillMachine("the temp folder's lock cannot be taken: "+errnoText(err), "Set TMPDIR to a folder on a disk that supports file locks")
	}
	f.tmp, f.lock = tmp, lock
	var once sync.Once
	f.done = func() {
		once.Do(func() {
			removeTemp(tmp, made)
			lock.Close()
		})
	}
	cancelReg.dones = append(cancelReg.dones, f.done)
	return nil
}

// commandLock opens the fill's lock again for the command, with its own shared lock on its own open file.
func commandLock(f *fill) (*os.File, error) {
	l, err := os.OpenFile(f.tmp+"/lock", os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	a, err := l.Stat()
	if err == nil {
		var b fs.FileInfo
		if b, err = f.lock.Stat(); err == nil && !os.SameFile(a, b) {
			err = syscall.ESTALE
		}
	}
	if err == nil {
		err = syscall.Flock(int(l.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// removeTemp removes the fill folder at path while it is still the folder made; its parent is only read.
func removeTemp(path string, made fs.FileInfo) {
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
	removeTop(r, d, filepath.Base(path), made)
}

// removeTop removes the fill folder name from r (open as d) while it is the folder want, on d's own device.
func removeTop(r *os.Root, d *os.File, name string, want fs.FileInfo) {
	if pfi, err := d.Stat(); err == nil && statDev(want) == statDev(pfi) { // a mount at the top is never crossed
		removeIn(r, d, name, want, statDev(want), false)
	}
}

// removeIn removes name from the folder r (open as d), a folder's entries first; want, when set, is what name must still be; fix says d is inside the fill.
func removeIn(r *os.Root, d *os.File, name string, want fs.FileInfo, dev uint64, fix bool) error {
	fi, err := r.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if want != nil && !os.SameFile(fi, want) {
		return syscall.ESTALE
	}
	if fi.IsDir() {
		if statDev(fi) != dev {
			return syscall.EXDEV // a mount point on another device inside the fill is never crossed
		}
		if err := emptyIn(r, d, name, fi, dev); err != nil {
			return err
		}
	}
	err = r.Remove(name)
	if errors.Is(err, fs.ErrPermission) {
		// Flags before modes: a uchg folder refuses chmod.
		clearFlags(int(d.Fd()), name)
		if fix {
			clearFlags(int(d.Fd()), ".")
			d.Chmod(0o700)
		}
		err = r.Remove(name)
	}
	return err
}

// emptyIn removes every entry of the folder name, opened only if it is still the folder fi.
func emptyIn(r *os.Root, d *os.File, name string, fi fs.FileInfo, dev uint64) error {
	sub, sd, err := openIn(r, name, fi)
	if errors.Is(err, fs.ErrPermission) {
		clearFlags(int(d.Fd()), name)
		chmodDir(int(d.Fd()), name, fi, 0o700)
		sub, sd, err = openIn(r, name, fi)
	}
	if err != nil {
		return err
	}
	defer sub.Close()
	defer sd.Close()
	// A folder with read but no search (0600, 0400) opens, yet no entry in it can be looked up; the mode is the open folder's own.
	if now, err := sd.Stat(); err == nil && now.Mode().Perm()&0o700 != 0o700 {
		clearFlags(int(sd.Fd()), ".")
		sd.Chmod(0o700)
	}
	names, err := sd.Readdirnames(-1)
	if err != nil {
		return err
	}
	var first error
	for _, n := range names {
		if err := removeIn(sub, sd, n, nil, dev, true); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// openIn opens the folder name in r only if it is still the folder fi (Root.OpenFile follows a link); O_DIRECTORY refuses a FIFO put there without opening it (on Linux fdRoot's plain reopen through /proc/self/fd would block on one), and the root comes from that same open folder.
func openIn(r *os.Root, name string, fi fs.FileInfo) (*os.Root, *os.File, error) {
	if walkSeam != nil {
		walkSeam(name)
	}
	sd, err := r.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	if rootSeam != nil {
		rootSeam(name)
	}
	sub, err := fdRoot(sd)
	if now, serr := sd.Stat(); err == nil && (serr != nil || !os.SameFile(fi, now)) {
		sub.Close()
		err = syscall.ESTALE
	}
	if err != nil {
		sd.Close()
		return nil, nil, err
	}
	return sub, sd, nil
}

// statDev is the device of fi; a var so tests can fake a mount.
var statDev = func(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}

// sameInode says st is the file fi describes.
func sameInode(st *syscall.Stat_t, fi fs.FileInfo) bool {
	o, ok := fi.Sys().(*syscall.Stat_t)
	return ok && o.Dev == st.Dev && o.Ino == st.Ino
}
