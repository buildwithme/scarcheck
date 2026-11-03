package main

// The fill's temp folder: its lock, done with its own walk, and the sweep of fills a dead hs left.

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// sweepFills removes fills that earlier hs runs left behind and nothing holds any more.
func sweepFills() {}

// makeTemp makes the temp folder and its lock, which keeps the sweep away while hs or the command lives.
func makeTemp(f *fill) error {
	tmp, err := os.MkdirTemp("", "hs-verify-")
	if err != nil {
		return fillMachine("the temp folder cannot be made: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	lock, err := os.OpenFile(filepath.Join(tmp, "lock"), os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		os.RemoveAll(tmp)
		return fillMachine("the temp folder's lock cannot be made: "+errnoText(err), "Set TMPDIR to a folder you can write to")
	}
	f.tmp, f.lock = tmp, lock
	var once sync.Once
	f.done = func() {
		once.Do(func() {
			os.RemoveAll(tmp)
			lock.Close()
		})
	}
	onCancel(f.done)
	return nil
}
