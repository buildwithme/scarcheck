//go:build !scartest

package main

import (
	"os"
	"os/user"
	"strconv"
)

const scartestBuild = false

// homeDir is the home folder of the user record for the real user id, or "" when the lookup
// fails. $HOME is not read: whoever starts scar can point it anywhere.
func homeDir() string {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return ""
	}
	return u.HomeDir
}
