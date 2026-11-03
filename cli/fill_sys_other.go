//go:build !darwin && !linux

package main

import "syscall"

// clearFlags clears the user flags of name in dirfd (the link itself when link), so done can remove it.
func clearFlags(dirfd int, name string, link bool) error {
	return nil
}

// deathSignal asks the kernel to kill the command when hs dies, where the system has a way.
func deathSignal(a *syscall.SysProcAttr) {}
