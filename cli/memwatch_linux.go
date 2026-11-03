//go:build linux

package main

// Reads a process's memory on Linux.

import (
	"os"
	"strconv"
)

// procMemory is a process's anonymous resident memory plus its swap, from /proc/<pid>/status
// (parseProcStatus). Pages of mapped files are not in it. Any read error is the watch's to judge.
func procMemory(pid int) (uint64, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, err
	}
	return parseProcStatus(b)
}
