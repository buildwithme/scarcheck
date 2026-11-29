//go:build !darwin && !linux

package main

// The parent walk and the terminal's foreground group of section 10 of docs/specs/workspace.md
// read processes on macOS and Linux only.

import "errors"

// agentParent walks from pid up its parents to pid 1, at most 64 steps, and names the first agent
// it finds: Claude Code, the Claude desktop app or Codex. A step whose parent or short name cannot
// be read counts as an agent. ok false: no agent parent. pid 0 is scar's own parent.
func agentParent(pid int) (who string, ok bool) {
	return "", false
}

// tcgetpgrp is the foreground process group of the terminal fd; there is none to read here.
func tcgetpgrp(fd uintptr) (int, error) {
	return 0, errors.ErrUnsupported
}
