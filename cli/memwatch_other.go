//go:build !darwin && !linux

package main

// The memory guard reads git's memory on macOS and Linux only. Elsewhere every read fails, so
// the guard stops every git process: it fails closed.

import "errors"

func procMemory(int) (uint64, error) {
	return 0, errors.New("only macOS and Linux are supported")
}
