//go:build linux

package main

import (
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

// clearFlags has nothing to clear: Linux's immutable and append-only flags need CAP_LINUX_IMMUTABLE, which a command run as this user lacks.
func clearFlags(dirfd int, name string, link bool) error {
	return nil
}

// oPath is O_PATH on every Linux Go builds for; amd64's syscall package lacks the constant.
const oPath = 0x200000

// chmodDir sets the mode of the folder name while it is still the folder fi: an O_PATH open never follows a link and needs no rights on the folder.
func chmodDir(dirfd int, name string, fi fs.FileInfo, mode uint32) error {
	fd, err := syscall.Openat(dirfd, name, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || !sameInode(&st, fi) {
		return syscall.ESTALE
	}
	return syscall.Chmod("/proc/self/fd/"+strconv.Itoa(fd), mode)
}

// fdRoot is a root on the folder d is open on: /proc/self/fd/N leads to that open folder, not to a new lookup by name.
func fdRoot(d *os.File) (*os.Root, error) {
	return os.OpenRoot("/proc/self/fd/" + strconv.Itoa(int(d.Fd())))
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
