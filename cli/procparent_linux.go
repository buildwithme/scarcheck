//go:build linux

package main

// The parent walk and the terminal's foreground group on Linux, for section 10 of
// docs/specs/workspace.md: /proc/<pid>/stat gives each process's parent and short name, and
// /proc/<pid>/exe and /proc/<pid>/cmdline its path and arguments.

import (
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// agentParent walks from pid up its parents to pid 1, at most 64 steps, and names the first agent
// it finds: Claude Code, the Claude desktop app or Codex. A step whose parent or short name cannot
// be read counts as an agent. ok false: no agent parent. pid 0 is hs's own parent.
func agentParent(pid int) (who string, ok bool) {
	if pid == 0 {
		pid = os.Getppid()
	}
	for step := 0; step < maxParentSteps; step++ {
		if pid == 1 {
			return "", false
		}
		dir := "/proc/" + strconv.Itoa(pid) + "/"
		stat, err := os.ReadFile(dir + "stat")
		if err != nil {
			return unreadableStep, true
		}
		// "<pid> (<comm>) <state> <ppid> ...": comm may hold blanks and parentheses.
		s := string(stat)
		i, j := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if i < 0 || j < i {
			return unreadableStep, true
		}
		name, f := s[i+1:j], strings.Fields(s[j+1:])
		ppid := 0
		if len(f) >= 2 {
			ppid, _ = strconv.Atoi(f[1])
		}
		if name == "" || ppid <= 0 {
			return unreadableStep, true
		}
		// The path and arguments of a process of another user cannot be read: the step is then
		// judged by its short name.
		path, _ := os.Readlink(dir + "exe")
		var argv []string
		if fl, err := os.Open(dir + "cmdline"); err == nil {
			b, _ := io.ReadAll(io.LimitReader(fl, 4<<20))
			fl.Close()
			if len(b) > 0 {
				argv = strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
			}
		}
		if agentProcess(name, path, argv) {
			return name, true
		}
		pid = ppid
	}
	return unreadableStep, true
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
