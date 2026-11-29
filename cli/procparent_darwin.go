//go:build darwin

package main

// The parent walk and the terminal's foreground group on macOS, for section 10 of
// docs/specs/workspace.md: sysctl kern.proc.pid gives each process's parent and short name, and
// kern.procargs2 its path and arguments, both by number.

import (
	"bytes"
	"encoding/binary"
	"os"
	"syscall"
	"unsafe"
)

const (
	sysSysctl     = 202 // __sysctl in <sys/syscall.h>
	ctlKern       = 1   // CTL_KERN
	kernArgmax    = 8   // KERN_ARGMAX
	kernProc      = 14  // KERN_PROC
	kernProcPID   = 1   // KERN_PROC_PID
	kernProcargs2 = 49  // KERN_PROCARGS2
	// struct kinfo_proc on 64-bit macOS (arm64 and amd64 alike): kp_proc.p_comm, MAXCOMLEN+1
	// bytes at 243, and kp_eproc.e_ppid at 560.
	kinfoProcSize = 648
	commAt        = 243
	commLen       = 17
	ppidAt        = 560
)

// sysctlMIB reads the value the numbers mib name into buf: its length, or the length it needs
// with buf empty.
func sysctlMIB(mib []int32, buf []byte) (int, error) {
	n := uintptr(len(buf))
	var p unsafe.Pointer
	if len(buf) > 0 {
		p = unsafe.Pointer(&buf[0])
	}
	if _, _, e := syscall.Syscall6(sysSysctl, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)), uintptr(p), uintptr(unsafe.Pointer(&n)), 0, 0); e != 0 {
		return 0, e
	}
	return int(n), nil
}

// agentParent walks from pid up its parents to pid 1, at most 64 steps, and names the first agent
// it finds: Claude Code, the Claude desktop app or Codex. A step whose parent or short name cannot
// be read counts as an agent. ok false: no agent parent. pid 0 is scar's own parent.
func agentParent(pid int) (who string, ok bool) {
	if pid == 0 {
		pid = os.Getppid()
	}
	var b [4]byte
	argmax := 1 << 20
	if n, err := sysctlMIB([]int32{ctlKern, kernArgmax}, b[:]); err == nil && n == 4 {
		if v := int(int32(binary.LittleEndian.Uint32(b[:]))); v > 0 && v <= 16<<20 {
			argmax = v
		}
	}
	args := make([]byte, argmax)
	for step := 0; step < maxParentSteps; step++ {
		if pid == 1 {
			return "", false
		}
		var kp [kinfoProcSize]byte
		if n, err := sysctlMIB([]int32{ctlKern, kernProc, kernProcPID, int32(pid)}, kp[:]); err != nil || n != kinfoProcSize {
			return unreadableStep, true
		}
		comm := kp[commAt : commAt+commLen]
		name := string(comm[:max(bytes.IndexByte(comm, 0), 0)])
		ppid := int(int32(binary.LittleEndian.Uint32(kp[ppidAt:])))
		if name == "" || ppid <= 0 {
			return unreadableStep, true
		}
		// The path and arguments of a process of another user cannot be read: the step is then
		// judged by its short name.
		path, argv := "", []string(nil)
		if n, err := sysctlMIB([]int32{ctlKern, kernProcargs2, int32(pid)}, args); err == nil {
			path, argv = procargs(args[:n])
		}
		if agentProcess(name, path, argv) {
			return name, true
		}
		pid = ppid
	}
	return unreadableStep, true
}

// procargs reads kern.procargs2: argc, the executable path, NUL padding, then argc arguments.
func procargs(b []byte) (path string, argv []string) {
	if len(b) < 4 {
		return "", nil
	}
	argc := int(int32(binary.LittleEndian.Uint32(b)))
	rest := b[4:]
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return string(rest), nil
	}
	path, rest = string(rest[:i]), bytes.TrimLeft(rest[i:], "\x00")
	for ; argc > 0 && len(rest) > 0; argc-- {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			return path, append(argv, string(rest))
		}
		argv, rest = append(argv, string(rest[:j])), rest[j+1:]
	}
	return path, argv
}

// tcgetpgrp is the foreground process group of the terminal fd. It is the only ioctl scar makes,
// and its request is fixed here: the process guard allows SYS_IOCTL nowhere else.
func tcgetpgrp(fd uintptr) (int, error) {
	var pgrp int32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp))); e != 0 {
		return 0, e
	}
	return int(pgrp), nil
}
