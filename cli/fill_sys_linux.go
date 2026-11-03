//go:build linux

package main

import (
	"syscall"
	"time"
	"unsafe"
)

// clearFlags has nothing to clear: Linux's immutable and append-only flags need CAP_LINUX_IMMUTABLE, which a command run as this user lacks.
func clearFlags(dirfd int, name string, link bool) error {
	return nil
}

// deathSignal asks the kernel to kill the command when hs dies, where the system has a way.
func deathSignal(a *syscall.SysProcAttr) {
	a.Pdeathsig = syscall.SIGKILL
}

// changeTime is the inode's change time, which a command cannot set back the way it can the modification time.
func changeTime(st *syscall.Stat_t) time.Time {
	return time.Unix(st.Ctim.Unix())
}

// pollNow polls fds once without waiting; ppoll, since arm64 Linux has no poll.
func pollNow(fds []pollFd) error {
	var zero syscall.Timespec
	if _, _, e := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), uintptr(unsafe.Pointer(&zero)), 0, 0, 0); e != 0 {
		return e
	}
	return nil
}
