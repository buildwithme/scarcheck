//go:build darwin

package main

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

// kernelPath is the path the kernel reports for the open folder d, in the letter case on disk.
func kernelPath(d *os.File) (string, error) {
	var buf [1024]byte // MAXPATHLEN, what F_GETPATH writes at most
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, d.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return "", errno
	}
	n := bytes.IndexByte(buf[:], 0)
	if n < 0 {
		return "", syscall.ENAMETOOLONG
	}
	return string(buf[:n]), nil
}

// freeSpace is the free bytes and inodes of the file system that holds dir; inodes is 0 where it reports none.
func freeSpace(dir string) (free, inodes, freeInodes uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, 0, err
	}
	// ponytail: this use of mulSat has no test, as a statfs seam would need a test file per system
	return mulSat(st.Bavail, uint64(st.Bsize)), st.Files, st.Ffree, nil
}
