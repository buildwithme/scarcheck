package main

// Cancel: one mutex guards the sticky cancelled flag, the commands' live process groups and the fills' done functions.

import (
	"errors"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"
)

var cancelReg = struct {
	sync.Mutex
	on      bool         // a signal came
	groups  map[int]bool // process groups of the commands that run
	dones   []func()
	writing bool // a fill is writing; the handler waits for it to stop before done
}{groups: map[int]bool{}}

// errCancelled: a signal came first, so the command never started.
var errCancelled = errors.New("cancelled")

// cancelled is true once a signal came; from then on nothing new starts and nothing is saved.
func cancelled() bool {
	cancelReg.Lock()
	defer cancelReg.Unlock()
	return cancelReg.on
}

// startCommand starts cmd and registers its process group in one step, so a signal never misses it.
func startCommand(cmd *exec.Cmd) error {
	cancelReg.Lock()
	defer cancelReg.Unlock()
	if cancelReg.on {
		return errCancelled
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	cancelReg.groups[cmd.Process.Pid] = true
	return nil
}

// endCommand kills what is left of cmd's process group once Wait returned, before done removes the fill.
func endCommand(cmd *exec.Cmd) {
	pgid := cmd.Process.Pid
	syscall.Kill(-pgid, syscall.SIGKILL)
	groupsGone([]int{pgid})
	cancelReg.Lock()
	delete(cancelReg.groups, pgid) // only now: a group id is free for reuse once the group is gone
	cancelReg.Unlock()
}

// onCancel registers done for the signal handler; alreadyCancelled means the caller runs it itself.
func onCancel(done func()) (alreadyCancelled bool) {
	cancelReg.Lock()
	defer cancelReg.Unlock()
	if cancelReg.on {
		return true
	}
	cancelReg.dones = append(cancelReg.dones, done)
	return false
}

// setWriting tells the signal handler a fill is writing, so it waits for the writer before done.
func setWriting(on bool) {
	cancelReg.Lock()
	cancelReg.writing = on
	cancelReg.Unlock()
}

// writerStopped tells the signal handler the writer saw the cancel and stopped.
func writerStopped() { setWriting(false) }

// cancelAll is the handler's locked pass (cancel, kill, copy the dones); wait then polls the writer and the killed groups with the mutex released.
func cancelAll() (dones []func(), wait func()) {
	cancelReg.Lock()
	cancelReg.on = true
	pgids := killGroupsLocked()
	dones = slices.Clone(cancelReg.dones)
	cancelReg.Unlock()
	return dones, func() {
		for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			cancelReg.Lock()
			writing := cancelReg.writing
			cancelReg.Unlock()
			if !writing {
				break
			}
		}
		groupsGone(pgids)
	}
}

// killGroups is a second signal's pass before hs exits at once; it waits for the mutex at most 200 ms, long enough for startCommand to register the group it starts, since makeTemp may hold it stuck on the disk.
func killGroups() {
	for end := time.Now().Add(200 * time.Millisecond); ; time.Sleep(time.Millisecond) {
		if cancelReg.TryLock() {
			cancelReg.on = true
			killGroupsLocked()
			cancelReg.Unlock()
			return
		}
		if !time.Now().Before(end) {
			return
		}
	}
}

func killGroupsLocked() []int {
	var pgids []int
	for g := range cancelReg.groups {
		syscall.Kill(-g, syscall.SIGKILL)
		pgids = append(pgids, g)
	}
	return pgids
}

// groupsGone polls until every group in pgids is gone, at most 1 s in all; a group of unreaped zombies counts as alive, so a container run needs an init that reaps them (docker run --init).
func groupsGone(pgids []int) {
	end := time.Now().Add(time.Second)
	for _, g := range pgids {
		for syscall.Kill(-g, 0) != syscall.ESRCH && time.Now().Before(end) {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// pollFd is struct pollfd, laid out the same on macOS and Linux.
type pollFd struct {
	fd              int32
	events, revents int16
}

// stdioBroken: hs's own output is a pipe or socket nobody reads (POLLERR on Linux, POLLHUP on macOS); a failed poll counts as broken.
func stdioBroken() bool {
	const pollOut, pollErr, pollHup = 0x4, 0x8, 0x10
	fds := []pollFd{{fd: 1, events: pollOut}, {fd: 2, events: pollOut}}
	return pollNow(fds) != nil || (fds[0].revents|fds[1].revents)&(pollErr|pollHup) != 0
}
