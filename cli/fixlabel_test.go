package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Unicode spaces built from code points, so an editor cannot turn them into plain spaces.
var (
	nbsp = string(rune(0x00a0))
	ideo = string(rune(0x3000))
)

// commitFix commits a moment-to-dayjs fix with this subject.
func commitFix(t *testing.T, subject string) *testRepo {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.write("a.js", "moment()\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", "use moment")
	tr.write("a.js", "dayjs()\n")
	tr.git("add", "-A")
	tr.git("commit", "-qm", subject)
	return tr
}

// learnSubject learns a lesson from a commitFix commit.
func learnSubject(t *testing.T, subject string) (*testRepo, *Lesson) {
	tr := commitFix(t, subject)
	tr.hs(0, "learn", "--from-commit", "HEAD", "--check", `grep:moment\(@*.js`, "--yes")
	p := ".scarcheck/lessons/L-001.md"
	l, err := parseLesson(p, []byte(tr.read(p)))
	if err != nil {
		t.Fatal(err)
	}
	return tr, l
}

// A "fix(scope):" commit subject gives one Fix label, not "Fix: fix(scope): ...",
// and bodyNoSubjects still drops that subject-made line, also when the subject repeats the label.
func TestFixLabelOnce(t *testing.T) {
	for _, subject := range []string{"fix(dates): use dayjs, not moment", "Fix: fix(dates): use dayjs, not moment",
		"fix:" + nbsp + "use dayjs, not moment", "fix(dates):" + ideo + "use dayjs, not moment"} {
		t.Run(subject, func(t *testing.T) {
			tr, l := learnSubject(t, subject)
			if got := l.Fix(); got != "use dayjs, not moment" {
				t.Fatalf("Fix() = %q\n%s", got, l.Body)
			}
			if w := bodyNoSubjects(l); strings.Contains(w, "dayjs") {
				t.Fatalf("commit subject kept: %q", w)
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
// bodyNoSubjects redact different strings.
func TestTrailingSpaceSubjectStaysLocal(t *testing.T) {
	_, l := learnSubject(t, "fix: drop api_key="+nbsp)
	if w := bodyNoSubjects(l); strings.Contains(w, "api_key") {
		t.Fatalf("commit subject kept: %q", w)
	}
}

// The rule made from a subject goes into rules files, so its secrets are masked before
// ruleFromText capitalizes or folds spaces.
func TestRuleFromSubjectIsRedacted(t *testing.T) {
	for subject, secret := range map[string]string{ // secret: the part that must not survive
		"fix: ghp_" + strings.Repeat("a", 36) + " leaked, rotate": strings.Repeat("a", 36), // capitalized to Ghp_
		"fix: token=" + ideo + "SECRET1234":                       "SECRET1234",            // space folded after =
	} {
		t.Run(secret, func(t *testing.T) {
			_, l := learnSubject(t, subject)
			if strings.Contains(l.Rule, secret) {
				t.Fatalf("rule keeps the secret: %q", l.Rule)
			}
		})
	}
}

// A subject that leaves no rule text is refused, not saved as a lesson that fails to load.
func TestEmptyRuleRefused(t *testing.T) {
	tr := commitFix(t, "fix:")
	_, se := tr.hs(2, "learn", "--from-commit", "HEAD", "--check", `grep:moment\(@*.js`, "--yes")
	if !strings.Contains(se, "The rule is empty") {
		t.Fatal(se)
	}
	if _, err := os.Stat(filepath.Join(tr.root, ".scarcheck/lessons/L-001.md")); err == nil {
		t.Fatal("lesson written with an empty rule")
	}
}

// Labels come off before secrets are masked, so a secret-looking scope does not garble the rule.
func TestScopeWithSecretWordGivesCleanRule(t *testing.T) {
	_, l := learnSubject(t, "fix(bearer auth): send the header")
	if l.Rule != "Send the header." {
		t.Fatalf("rule = %q", l.Rule)
	}
}

// A blank --rule is refused with a hint about --rule itself.
func TestBlankRuleFlagHint(t *testing.T) {
	tr := commitFix(t, "use dayjs")
	_, se := tr.hs(2, "learn", "--from-commit", "HEAD", "--rule", "   ", "--check", `grep:moment\(@*.js`, "--yes")
	if !strings.Contains(se, "Pass a --rule with text") {
		t.Fatal(se)
	}
}
