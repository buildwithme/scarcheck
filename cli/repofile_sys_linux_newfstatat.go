//go:build linux && (amd64 || ppc64 || ppc64le || s390x)

package main

import (
	"syscall"
	"unsafe"
)

// rawFstatat by number: Go's syscall package has no Fstatat on these.
func rawFstatat(dirfd int, name string, st *syscall.Stat_t) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	if _, _, e := syscall.Syscall6(syscall.SYS_NEWFSTATAT, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(st)), atSymlinkNofollow, 0, 0); e != 0 {
		return e
	}
	return nil
}
