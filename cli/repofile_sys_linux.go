//go:build linux && !(386 || arm || mips || mipsle)

package main

import (
	"syscall"
	"time"
	"unsafe"
)

// atFdcwd is AT_FDCWD, used only to open "/" itself.
const atFdcwd = -100

// readlinkSize: Linux keeps link targets of at most 4095 bytes.
const readlinkSize = 4096

// atSymlinkNofollow is AT_SYMLINK_NOFOLLOW, which Go's syscall package does not export here.
const atSymlinkNofollow = 0x100

func rawOpenat(dirfd int, name string, flags int, mode uint32) (int, error) {
	return syscall.Openat(dirfd, name, flags, mode)
}

// rawReadlinkat by number: Go's syscall package has no Readlinkat.
func rawReadlinkat(dirfd int, name string, buf []byte) (int, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return 0, err
	}
	r, _, e := syscall.Syscall6(syscall.SYS_READLINKAT, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

func rawMkdirat(dirfd int, name string, mode uint32) error { return syscall.Mkdirat(dirfd, name, mode) }

func rawRenameat(fromfd int, from string, tofd int, to string) error {
	return syscall.Renameat(fromfd, from, tofd, to)
}

// rawLinkat by number: Go's syscall package does not export Linkat here. flags 0, so a link at
// from is linked itself.
func rawLinkat(fromfd int, from string, tofd int, to string) error {
	p, err := syscall.BytePtrFromString(from)
	if err != nil {
		return err
	}
	q, err := syscall.BytePtrFromString(to)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall6(syscall.SYS_LINKAT, uintptr(fromfd), uintptr(unsafe.Pointer(p)), uintptr(tofd), uintptr(unsafe.Pointer(q)), 0, 0); e != 0 {
		return e
	}
	return nil
}

func rawUnlinkat(dirfd int, name string) error { return syscall.Unlinkat(dirfd, name) }

func rawFlock(fd, how int) error { return syscall.Flock(fd, how) }

func rawFsync(fd int) error { return syscall.Fsync(fd) }

func statMtime(st *syscall.Stat_t) time.Time { return time.Unix(st.Mtim.Unix()) }
