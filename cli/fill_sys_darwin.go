//go:build darwin

package main

import (
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// setattrlistat, fstatat64 and openat in <sys/syscall.h>; Go's syscall package has no constant or exported wrapper for them.
const (
	sysSetattrlistat = 524
	sysFstatat64     = 470
	sysOpenat        = 463
)

// lstatAt is fstatat with AT_SYMLINK_NOFOLLOW: name in dirfd, a link itself.
func lstatAt(dirfd int, name string, st *syscall.Stat_t) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	const atSymlinkNoFollow = 0x20
	if _, _, e := syscall.Syscall6(sysFstatat64, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(st)), atSymlinkNoFollow, 0, 0); e != 0 {
		return e
	}
	return nil
}

// setAttr sets one common attribute of name with setattrlistat: no open, which a 0000 entry refuses, and FSOPT_NOFOLLOW acts on a link itself.
func setAttr(dirfd int, name string, attr, val uint32) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	attrs := struct {
		bitmapCount            uint16
		reserved               uint16
		common, vol, dir, file uint32
		fork                   uint32
	}{bitmapCount: 5, common: attr} // ATTR_BIT_MAP_COUNT
	const fsoptNoFollow = 1
	_, _, e := syscall.Syscall6(sysSetattrlistat, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&val)), unsafe.Sizeof(val), fsoptNoFollow)
	if e != 0 {
		return e
	}
	return nil
}

const (
	attrCmnAccessMask = 0x00020000
	attrCmnFlags      = 0x00040000
)

// statEntry opens name in dirfd, a link itself (O_SYMLINK), and stats it, so the change that follows acts on the entry checked; fd is -1 when the entry refuses the open (0000, a socket), and st is then read by name.
func statEntry(dirfd int, name string, st *syscall.Stat_t) (fd int, err error) {
	if name == "." { // dirfd itself: a lookup of "." needs search, which a 0600 or 0400 folder lacks
		r, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(dirfd), syscall.F_DUPFD_CLOEXEC, 0)
		if e != 0 {
			return -1, e
		}
		if err := syscall.Fstat(int(r), st); err != nil {
			syscall.Close(int(r))
			return -1, err
		}
		return int(r), nil
	}
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	r, _, e := syscall.Syscall6(sysOpenat, uintptr(dirfd), uintptr(unsafe.Pointer(p)), syscall.O_RDONLY|syscall.O_SYMLINK|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0, 0, 0)
	if e == syscall.EACCES || e == syscall.EOPNOTSUPP {
		return -1, lstatAt(dirfd, name, st)
	}
	if e != 0 {
		return -1, e
	}
	if err := syscall.Fstat(int(r), st); err != nil {
		syscall.Close(int(r))
		return -1, err
	}
	return int(r), nil
}

// clearFlags clears name's uchg and uappnd and keeps its other flags; a file with another hard link keeps them, since that link may be outside the fill.
func clearFlags(dirfd int, name string) error {
	var st syscall.Stat_t
	fd, err := statEntry(dirfd, name, &st)
	if err != nil {
		return err
	}
	if fd >= 0 {
		defer syscall.Close(fd)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR && st.Nlink > 1 {
		return syscall.EMLINK
	}
	const ufImmutable, ufAppend = 0x2, 0x4
	if st.Flags&(ufImmutable|ufAppend) == 0 {
		return nil
	}
	if attrSeam != nil {
		attrSeam(name)
	}
	if fd < 0 {
		return setAttr(dirfd, name, attrCmnFlags, st.Flags&^(ufImmutable|ufAppend))
	}
	return syscall.Fchflags(fd, int(st.Flags&^(ufImmutable|ufAppend)))
}

// chmodDir sets the mode of the folder name while it is still the folder fi; neither the open nor setattrlistat follows a link.
func chmodDir(dirfd int, name string, fi fs.FileInfo, mode uint32) error {
	var st syscall.Stat_t
	fd, err := statEntry(dirfd, name, &st)
	if err != nil {
		return err
	}
	if fd >= 0 {
		defer syscall.Close(fd)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || !sameInode(&st, fi) {
		return syscall.ESTALE
	}
	if attrSeam != nil {
		attrSeam(name)
	}
	if fd < 0 {
		return setAttr(dirfd, name, attrCmnAccessMask, mode)
	}
	return syscall.Fchmod(fd, mode)
}

// fdRoot is a root on the folder d is open on: opening /dev/fd/N gives the same open folder, not a new lookup by name.
func fdRoot(d *os.File) (*os.Root, error) {
	return os.OpenRoot("/dev/fd/" + strconv.Itoa(int(d.Fd())))
}

// deathSignal asks the kernel to kill the command when scar dies, where the system has a way; macOS has none.
func deathSignal(a *syscall.SysProcAttr) {}

// changeTime is the inode's change time, which a command cannot set back the way it can the modification time.
func changeTime(st *syscall.Stat_t) time.Time {
	return time.Unix(st.Ctimespec.Unix())
}

// pollNow polls fds once without waiting.
func pollNow(fds []pollFd) error {
	if _, _, e := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), 0); e != 0 {
		return e
	}
	return nil
}
