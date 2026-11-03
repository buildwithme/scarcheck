//go:build hstest

package main

import (
	"os"
	"os/user"
	"strconv"
)

const hstestBuild = true

// homeDir in test builds is HS_TEST_HOME when it is set; otherwise as in home.go.
func homeDir() string {
	if h := os.Getenv("HS_TEST_HOME"); h != "" {
		return h
	}
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return ""
	}
	return u.HomeDir
}
