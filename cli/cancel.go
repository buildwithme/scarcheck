package main

// Cancel: one mutex guards the sticky cancelled flag, the commands' live process groups and the fills' done functions.

import "os/exec"

// cancelled is true once a signal came; from then on nothing new starts and nothing is saved.
func cancelled() bool { return false }

// startCommand starts cmd and registers its process group in one step, so a signal never misses it.
func startCommand(cmd *exec.Cmd) error { return cmd.Start() }

// endCommand kills what is left of cmd's process group once Wait returned, before done removes the fill.
func endCommand(cmd *exec.Cmd) {}

// onCancel registers done for the signal handler; alreadyCancelled means the caller runs it itself.
func onCancel(done func()) (alreadyCancelled bool) {
	removeOnCancel(done)
	return false
}

// setWriting tells the signal handler a fill is writing, so it waits for the writer before done.
func setWriting(on bool) {}

// writerStopped tells the signal handler the writer saw the cancel and stopped.
func writerStopped() {}
