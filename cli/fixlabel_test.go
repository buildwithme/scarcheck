package main

import (
	"strings"
	"testing"
)

// A "fix(scope):" commit subject gives one Fix label, not "Fix: fix(scope): ...",
// and sync still drops that subject-made line.
func TestFixLabelOnce(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment()\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "use moment")
	tr.write("a.js", "dayjs()\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "fix(dates): use dayjs, not moment")
	tr.hs(0, "learn", "--from-commit", "HEAD", "--check", `grep:moment\(@*.js`, "--yes")
	p := ".hindsight/lessons/L-001.md"
	l, err := parseLesson(p, []byte(tr.read(p)))
	if err != nil {
		t.Fatal(err)
	}
	if got := l.Fix(); got != "use dayjs, not moment" {
		t.Fatalf("Fix() = %q\n%s", got, l.Body)
	}
	tr.hs(0, "compile")
	if md := tr.read("CLAUDE.md"); strings.Contains(strings.ToLower(md), "fix: fix") || !strings.Contains(md, "Fix: use dayjs, not moment") {
		t.Fatalf("CLAUDE.md:\n%s", md)
	}
	if w := wireBody(l); strings.Contains(w, "dayjs") {
		t.Fatalf("commit subject left the machine: %q", w)
	}
	old := &Lesson{Body: "Learned from abc1234: Fix: x\n\nFix: Fix: x"}
	if got := old.Fix(); got != "x" {
		t.Fatalf("older lesson Fix() = %q", got)
	}
}
