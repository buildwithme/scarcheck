//go:build linux

package main

// Reads a process's memory on Linux.

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// procMemory is a process's anonymous resident memory plus its swap, from /proc/<pid>/status
// (parseProcStatus). Pages of mapped files are not in it.
func procMemory(pid int) (uint64, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return 0, errProcGone
	}
	if err != nil {
		return 0, err
	}
	return parseProcStatus(b)
}
