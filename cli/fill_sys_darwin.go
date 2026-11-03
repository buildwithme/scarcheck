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

// setattrlistat and fstatat64 in <sys/syscall.h>; Go's syscall package has no constant or wrapper for either.
const (
	sysSetattrlistat = 524
	sysFstatat64     = 470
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

// clearFlags clears name's uchg and uappnd and keeps its other flags; a file with another hard link keeps them, since that link may be outside the fill.
func clearFlags(dirfd int, name string, link bool) error {
	var st syscall.Stat_t
	if err := lstatAt(dirfd, name, &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR && st.Nlink > 1 {
		return syscall.EMLINK
	}
	const ufImmutable, ufAppend = 0x2, 0x4
	if st.Flags&(ufImmutable|ufAppend) == 0 {
		return nil
	}
	return setAttr(dirfd, name, attrCmnFlags, st.Flags&^(ufImmutable|ufAppend))
}

// chmodDir sets the mode of the folder name while it is still the folder fi; setattrlistat never follows a link.
func chmodDir(dirfd int, name string, fi fs.FileInfo, mode uint32) error {
	var st syscall.Stat_t
	if err := lstatAt(dirfd, name, &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || !sameInode(&st, fi) {
		return syscall.ESTALE
	}
	return setAttr(dirfd, name, attrCmnAccessMask, mode)
}

// fdRoot is a root on the folder d is open on: opening /dev/fd/N gives the same open folder, not a new lookup by name.
func fdRoot(d *os.File) (*os.Root, error) {
	return os.OpenRoot("/dev/fd/" + strconv.Itoa(int(d.Fd())))
}

// deathSignal asks the kernel to kill the command when hs dies, where the system has a way; macOS has none.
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
