//go:build linux

package main

import (
	"os"
	"strconv"
	"syscall"
)

// kernelPath is the path the kernel reports for the open folder d, in the letter case on disk.
func kernelPath(d *os.File) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(int(d.Fd())))
}

// freeSpace is the free bytes and inodes of the file system that holds dir; inodes is 0 where it reports none.
func freeSpace(dir string) (free, inodes, freeInodes uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, 0, err
	}
	unit := uint64(st.Frsize) // the unit of the block counts; older kernels leave it 0
	if unit == 0 {
		unit = uint64(st.Bsize)
	}
	// ponytail: this use of mulSat has no test, as a statfs seam would need a test file per system
	return mulSat(st.Bavail, unit), st.Files, st.Ffree, nil
}
