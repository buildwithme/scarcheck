//go:build !darwin && !linux

package main

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// clearFlags clears the user flags of name in dirfd (the link itself when link), so done can remove it.
func clearFlags(dirfd int, name string, link bool) error {
	return nil
}

// chmodDir fails closed: no fill is ever made where hs runs no git (memwatch_other.go).
func chmodDir(dirfd int, name string, fi fs.FileInfo, mode uint32) error {
	return errors.ErrUnsupported
}

// fdRoot fails closed, so a walk removes nothing here.
func fdRoot(d *os.File) (*os.Root, error) {
	return nil, errors.ErrUnsupported
}

// deathSignal asks the kernel to kill the command when hs dies, where the system has a way.
func deathSignal(a *syscall.SysProcAttr) {}

// changeTime fails closed: no fill is ever old enough to sweep where hs runs no git (memwatch_other.go).
func changeTime(st *syscall.Stat_t) time.Time {
	return time.Now()
}

// pollNow fails, so every SIGPIPE cancels here, as the spec reads.
func pollNow(fds []pollFd) error { return errors.ErrUnsupported }
