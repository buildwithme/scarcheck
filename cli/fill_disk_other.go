//go:build !darwin && !linux

package main

import (
	"os"
	"path/filepath"
	"syscall"
)

// kernelPath is the path the kernel reports for the open folder d, in the letter case on disk.
func kernelPath(d *os.File) (string, error) {
	p, err := filepath.Abs(d.Name())
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// freeSpace fails closed here, as the memory guard does: Statfs_t differs on each other system, and NetBSD has none.
func freeSpace(dir string) (free, inodes, freeInodes uint64, err error) {
	return 0, 0, 0, syscall.ENOTSUP
}
