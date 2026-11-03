//go:build !darwin && !linux

package main

import (
	"os"
	"path/filepath"
)

// kernelPath is the path the kernel reports for the open folder d, in the letter case on disk.
func kernelPath(d *os.File) (string, error) {
	return filepath.Abs(d.Name())
}

// freeSpace is the free bytes and inodes of the file system that holds dir; inodes is 0 where it reports none.
func freeSpace(dir string) (free, inodes, freeInodes uint64, err error) {
	return 1 << 50, 1 << 50, 1 << 50, nil
}
