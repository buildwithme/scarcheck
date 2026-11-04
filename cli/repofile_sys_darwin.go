//go:build darwin

package main

import (
	"syscall"
	"time"
	"unsafe"
)

// renameat, linkat, unlinkat, readlinkat and mkdirat in <sys/syscall.h>; openat and fstatat64 are in fill_sys_darwin.go.
const (
	sysRenameat   = 465
	sysLinkat     = 471
	sysUnlinkat   = 472
	sysReadlinkat = 473
	sysMkdirat    = 475
)

// atFdcwd is AT_FDCWD, used only to open "/" itself.
const atFdcwd = -2

// readlinkSize: macOS keeps link targets of at most 1023 bytes.
const readlinkSize = 1024

func rawOpenat(dirfd int, name string, flags int, mode uint32) (int, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	r, _, e := syscall.Syscall6(sysOpenat, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(flags), uintptr(mode), 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

func rawFstatat(dirfd int, name string, st *syscall.Stat_t) error { return lstatAt(dirfd, name, st) }

func rawReadlinkat(dirfd int, name string, buf []byte) (int, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return 0, err
	}
	r, _, e := syscall.Syscall6(sysReadlinkat, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

func rawMkdirat(dirfd int, name string, mode uint32) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall(sysMkdirat, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(mode)); e != 0 {
		return e
	}
	return nil
}

func rawRenameat(fromfd int, from string, tofd int, to string) error {
	p, err := syscall.BytePtrFromString(from)
	if err != nil {
		return err
	}
	q, err := syscall.BytePtrFromString(to)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall6(sysRenameat, uintptr(fromfd), uintptr(unsafe.Pointer(p)), uintptr(tofd), uintptr(unsafe.Pointer(q)), 0, 0); e != 0 {
		return e
	}
	return nil
}

// rawLinkat gives the file from a second name, to; flags 0, so a link at from is linked itself.
func rawLinkat(fromfd int, from string, tofd int, to string) error {
	p, err := syscall.BytePtrFromString(from)
	if err != nil {
		return err
	}
	q, err := syscall.BytePtrFromString(to)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall6(sysLinkat, uintptr(fromfd), uintptr(unsafe.Pointer(p)), uintptr(tofd), uintptr(unsafe.Pointer(q)), 0, 0); e != 0 {
		return e
	}
	return nil
}

func rawUnlinkat(dirfd int, name string) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall(sysUnlinkat, uintptr(dirfd), uintptr(unsafe.Pointer(p)), 0); e != 0 {
		return e
	}
	return nil
}

func rawFlock(fd, how int) error { return syscall.Flock(fd, how) }

// rawFsync asks the disk itself to keep the bytes (F_FULLFSYNC), as os.File.Sync does on macOS.
func rawFsync(fd int) error {
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_FULLFSYNC, 0); e != 0 {
		return syscall.Fsync(fd)
	}
	return nil
}

func statMtime(st *syscall.Stat_t) time.Time { return time.Unix(st.Mtimespec.Unix()) }
