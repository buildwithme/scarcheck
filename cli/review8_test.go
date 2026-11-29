package main

import (
	"testing"
)

// R8-N4: quoted and $VAR config paths count; a glob in a Scarline checkout does not.
func TestCfgGlob(t *testing.T) {
	for _, c := range []string{`cat "$XDG_CONFIG_HOME"/scarline/*`, `cat $XDG_CONFIG_HOME/scarline/*`, `cat ${XDG_CONFIG_HOME}/scarline/*.key`, `cat ~/Library/"Application Support"/scarline/*`} {
		if !touchesState(c) {
			t.Fatal(c)
		}
	}
	if touchesState("ls /x/Scarline/*.md") || touchesState("ls ~/src/scarline/cli/*.go") {
		t.Fatal("a checkout glob")
	}
}
