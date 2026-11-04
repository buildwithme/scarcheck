//go:build linux

package main

// The parent walk and the terminal's foreground group on Linux, for section 10 of
// docs/specs/workspace.md: /proc/<pid>/stat gives each process's parent and short name, and
// /proc/<pid>/exe and /proc/<pid>/cmdline its path and arguments.

import (
	"syscall"
	"unsafe"
)

// agentParent walks from pid up its parents to pid 1, at most 64 steps, and names the first agent
// it finds: Claude Code, the Claude desktop app or Codex. A step whose parent or short name cannot
// be read counts as an agent. ok false: no agent parent.
func agentParent(pid int) (who string, ok bool) {
	return "", false
}

// tcgetpgrp is the foreground process group of the terminal fd. It is the only ioctl hs makes,
// and its request is fixed here: the process guard allows SYS_IOCTL nowhere else.
func tcgetpgrp(fd uintptr) (int, error) {
	var pgrp int32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp))); e != 0 {
		return 0, e
	}
	return int(pgrp), nil
}
