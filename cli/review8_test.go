package main

import (
	"testing"
)

// R8-N4: quoted and $VAR config paths count; a glob in a Scarcheck checkout does not.
func TestCfgGlob(t *testing.T) {
	for _, c := range []string{`cat "$XDG_CONFIG_HOME"/scarcheck/*`, `cat $XDG_CONFIG_HOME/scarcheck/*`, `cat ${XDG_CONFIG_HOME}/scarcheck/*.key`, `cat ~/Library/"Application Support"/scarcheck/*`} {
		if !touchesState(c) {
			t.Fatal(c)
		}
	}
	if touchesState("ls /x/Scarcheck/*.md") || touchesState("ls ~/src/scarcheck/cli/*.go") {
		t.Fatal("a checkout glob")
	}
}
