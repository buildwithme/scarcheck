//go:build linux && (arm64 || riscv64 || loong64 || mips64 || mips64le)

package main

import "syscall"

func rawFstatat(dirfd int, name string, st *syscall.Stat_t) error {
	return syscall.Fstatat(dirfd, name, st, atSymlinkNofollow)
}
