package main

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

// Help never lists a command or flag that only prints SC001 (HIND-13).
func TestHelpHasNoDeadEnds(t *testing.T) {
	for _, l := range later {
		if _, ok := helpTexts[l]; ok {
			t.Errorf("help text for %q, which is not built", l)
		}
	}
	listed := regexp.MustCompile(`(?m)^  ([a-z]+) {2,}`)
	for _, m := range listed.FindAllStringSubmatch(helpTexts["root"], -1) {
		if _, ok := commands[m[1]]; !ok {
			t.Errorf("root help lists %q, which is not a command", m[1])
		}
	}
	for _, s := range []string{"--from-pr", "ast-grep", "semgrep", "sarif", "junit", "--statusline", "hooks test", "--report", "--search-history", "lessons export", "Not built", "  edit <id>", "  ci  ", "install ci"} {
		for k, txt := range helpTexts {
			if strings.Contains(txt, s) {
				t.Errorf("help %q names %q, which is not built", k, s)
			}
		}
	}
	for _, l := range later {
		var out, errb bytes.Buffer
		if code := run([]string{l, "--help"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "not built yet") {
			t.Errorf("scar %s --help: exit %d, stderr %q; want the SC001 not built error", l, code, errb.String())
		}
	}
}
