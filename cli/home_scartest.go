//go:build scartest

package main

import (
	"os"
	"os/user"
	"strconv"
)

const scartestBuild = true

// homeDir in test builds is SCAR_TEST_HOME when it is set; otherwise as in home.go.
func homeDir() string {
	if h := os.Getenv("SCAR_TEST_HOME"); h != "" {
		return h
	}
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return ""
	}
	return u.HomeDir
}
