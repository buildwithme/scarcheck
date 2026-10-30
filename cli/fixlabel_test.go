package main

import (
	"strings"
	"testing"
)

// learnSubject commits a moment-to-dayjs fix with this subject and learns a lesson from it.
func learnSubject(t *testing.T, subject string) (*testRepo, *Lesson) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment()\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "use moment")
	tr.write("a.js", "dayjs()\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", subject)
	tr.hs(0, "learn", "--from-commit", "HEAD", "--check", `grep:moment\(@*.js`, "--yes")
	p := ".hindsight/lessons/L-001.md"
	l, err := parseLesson(p, []byte(tr.read(p)))
	if err != nil {
		t.Fatal(err)
	}
	return tr, l
}

// A "fix(scope):" commit subject gives one Fix label, not "Fix: fix(scope): ...",
// and sync still drops that subject-made line, also when the subject repeats the label.
func TestFixLabelOnce(t *testing.T) {
	for _, subject := range []string{"fix(dates): use dayjs, not moment", "Fix: fix(dates): use dayjs, not moment",
		"fix: use dayjs, not moment", "fix(dates):　use dayjs, not moment"} {
		t.Run(subject, func(t *testing.T) {
			tr, l := learnSubject(t, subject)
			if got := l.Fix(); got != "use dayjs, not moment" {
				t.Fatalf("Fix() = %q\n%s", got, l.Body)
			}
			if w := wireBody(l); strings.Contains(w, "dayjs") {
				t.Fatalf("commit subject left the machine: %q", w)
			}
			tr.hs(0, "compile")
			if md := tr.read("CLAUDE.md"); !strings.Contains(md, "**L-001** Use dayjs, not moment. Fix: use dayjs, not moment\n") {
				t.Fatalf("CLAUDE.md:\n%s", md)
			}
		})
	}
	old := &Lesson{Body: "Learned from abc1234: Fix: x\n\nFix: Fix: x"}
	if got := old.Fix(); got != "x" {
		t.Fatalf("older lesson Fix() = %q", got)
	}
}

// A trailing Unicode space after an empty secret label must not make learn and
// wireBody redact different strings.
func TestTrailingSpaceSubjectStaysLocal(t *testing.T) {
	_, l := learnSubject(t, "fix: drop api_key= ")
	if w := wireBody(l); strings.Contains(w, "api_key") {
		t.Fatalf("commit subject left the machine: %q", w)
	}
}
