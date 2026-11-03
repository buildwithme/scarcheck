//go:build darwin

package main

import (
	"syscall"
	"time"
	"unsafe"
)

// sysSetattrlistat is setattrlistat in <sys/syscall.h>; Go's syscall package has no constant or wrapper for it.
const sysSetattrlistat = 524

// clearFlags clears name's user flags with setattrlistat: fchflags needs an open, which a 0000 entry refuses, and FSOPT_NOFOLLOW acts on a link itself.
func clearFlags(dirfd int, name string, link bool) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	attrs := struct {
		bitmapCount            uint16
		reserved               uint16
		common, vol, dir, file uint32
		fork                   uint32
	}{bitmapCount: 5, common: 0x00040000} // ATTR_BIT_MAP_COUNT, ATTR_CMN_FLAGS
	var flags uint32
	const fsoptNoFollow = 1
	_, _, e := syscall.Syscall6(sysSetattrlistat, uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags), fsoptNoFollow)
	if e != 0 {
		return e
	}
	return nil
}

// deathSignal asks the kernel to kill the command when hs dies, where the system has a way; macOS has none.
func deathSignal(a *syscall.SysProcAttr) {}

// changeTime is the inode's change time, which a command cannot set back the way it can the modification time.
func changeTime(st *syscall.Stat_t) time.Time {
	return time.Unix(st.Ctimespec.Unix())
}

// pollNow polls fds once without waiting.
func pollNow(fds []pollFd) error {
	if _, _, e := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), 0); e != 0 {
		return e
	}
	return nil
}
