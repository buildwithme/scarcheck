//go:build darwin

package main

// Reads a process's memory footprint on macOS.

import (
	"encoding/binary"
	"syscall"
	"unsafe"
)

const (
	sysProcInfo           = 336 // the proc_info system call
	procInfoCallPidRusage = 9   // proc_pid_rusage
	rusageInfoV2          = 2
	physFootprintAt       = 72 // ri_phys_footprint in rusage_info_v2; byte 64 is the resident size
)

// procMemory is a process's physical footprint, the memory macOS charges it: proc_pid_rusage,
// called as the proc_info system call so no cgo is needed. Clean pages of mapped files are not
// in it. An exited process not yet reaped reads 0; a reaped one fails with ESRCH, which the
// watch judges like any other read error.
func procMemory(pid int) (uint64, error) {
	var buf [256]byte // rusage_info_v2 is 160 bytes
	_, _, e := syscall.Syscall6(sysProcInfo, procInfoCallPidRusage, uintptr(pid), rusageInfoV2, 0, uintptr(unsafe.Pointer(&buf[0])), 0)
	if e != 0 {
		return 0, e
	}
	return binary.LittleEndian.Uint64(buf[physFootprintAt : physFootprintAt+8]), nil
}
