//go:build (!darwin && !linux) || (linux && (386 || arm || mips || mipsle))

package main

import (
	"errors"
	"syscall"
	"time"
)

// Every call fails here, so the top never opens and every repo file is refused, as the fill is; 32-bit Linux has only fstatat64, which the process guard does not list.

const atFdcwd = -100

const readlinkSize = 1024

func rawOpenat(dirfd int, name string, flags int, mode uint32) (int, error) {
	return -1, errors.ErrUnsupported
}

func rawFstatat(dirfd int, name string, st *syscall.Stat_t) error { return errors.ErrUnsupported }

func rawReadlinkat(dirfd int, name string, buf []byte) (int, error) {
	return 0, errors.ErrUnsupported
}

func rawMkdirat(dirfd int, name string, mode uint32) error { return errors.ErrUnsupported }

func rawRenameat(fromfd int, from string, tofd int, to string) error {
	return errors.ErrUnsupported
}

func rawLinkat(fromfd int, from string, tofd int, to string) error { return errors.ErrUnsupported }

func rawUnlinkat(dirfd int, name string) error { return errors.ErrUnsupported }

func rawFlock(fd, how int) error { return errors.ErrUnsupported }

func rawFsync(fd int) error { return errors.ErrUnsupported }

func statMtime(st *syscall.Stat_t) time.Time { return time.Time{} }
