package main

import (
	"testing"
)

// R8-N4: quoted and $VAR config paths count; a glob in a Hindsight checkout does not.
func TestCfgGlob(t *testing.T) {
	for _, c := range []string{`cat "$XDG_CONFIG_HOME"/hindsight/*`, `cat $XDG_CONFIG_HOME/hindsight/*`, `cat ${XDG_CONFIG_HOME}/hindsight/*.key`, `cat ~/Library/"Application Support"/hindsight/*`} {
		if !touchesState(c) {
			t.Fatal(c)
		}
	}
	if touchesState("ls /x/Hindsight/*.md") || touchesState("ls ~/src/hindsight/cli/*.go") {
		t.Fatal("a checkout glob")
	}
}
