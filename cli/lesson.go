package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Check is one entry of a lesson's checks list. Exactly one kind is set.
type Check struct {
	FileAbsent   []string `yaml:"file-absent,flow,omitempty" json:"file-absent,omitempty"`
	Grep         string   `yaml:"grep,omitempty" json:"grep,omitempty"`
	Paths        []string `yaml:"paths,flow,omitempty" json:"paths,omitempty"` // grep only; empty means every file
	Command      string   `yaml:"command,omitempty" json:"command,omitempty"`
	BlockCommand string   `yaml:"block-command,omitempty" json:"block-command,omitempty"`
	Instead      string   `yaml:"instead,omitempty" json:"instead,omitempty"`
}

func (c Check) Kind() string {
	switch {
	case len(c.FileAbsent) > 0:
		return "file-absent"
	case c.Grep != "":
		return "grep"
	case c.Command != "":
		return "command"
	case c.BlockCommand != "":
		return "block-command"
	}
	return ""
}

func (c Check) Arg() string {
	switch c.Kind() {
	case "file-absent":
		return strings.Join(c.FileAbsent, ", ")
	case "grep":
		if len(c.Paths) > 0 {
			return c.Grep + " in " + strings.Join(c.Paths, ",")
		}
		return c.Grep
	case "command":
		return c.Command
	}
	return c.BlockCommand
}

type ProofStep struct {
	Commit string `yaml:"commit" json:"commit"`
	Result string `yaml:"result" json:"result"`
}

type Proof struct {
	Before     ProofStep `yaml:"before,flow" json:"before"`
	After      ProofStep `yaml:"after,flow" json:"after"`
	VerifiedAt string    `yaml:"verified_at" json:"verified_at"`
	HS         string    `yaml:"scar,omitempty" json:"scar,omitempty"`
}

type Evidence struct {
	Commit     string `yaml:"commit,omitempty"`
	Correction string `yaml:"correction,omitempty"`
}

type Lesson struct {
	ID             string     `yaml:"id"`
	Rule           string     `yaml:"rule"`
	Scope          string     `yaml:"scope"`
	Trigger        []string   `yaml:"trigger,flow,omitempty"`
	Status         string     `yaml:"status"` // verified, draft, archived
	Evidence       []Evidence `yaml:"evidence,omitempty"`
	Checks         []Check    `yaml:"checks,omitempty"`
	ProposedChecks []Check    `yaml:"proposed_checks,omitempty"`
	Proof          *Proof     `yaml:"proof,omitempty"`
	LearnedBy      string     `yaml:"learned_by,omitempty"`
	ReviewAfter    string     `yaml:"review_after,omitempty"`
	ArchivedReason string     `yaml:"archived_reason,omitempty"`
	ConflictsWith  []string   `yaml:"conflicts_with,flow,omitempty"`

	Body string `yaml:"-"` // the why, then a "Fix:" line
	Path string `yaml:"-"`

	// Derived, never written.
	State string `yaml:"-"` // verified, draft, archived, stale, conflict, failing
	Note  string `yaml:"-"` // why it is held back
}

func (l *Lesson) Num() int {
	n, _ := strconv.Atoi(strings.TrimPrefix(l.ID, "L-"))
	return n
}

// Fix is the body's "Fix:" line; Why is the rest.
func (l *Lesson) Fix() string {
	for _, ln := range strings.Split(l.Body, "\n") {
		if strings.HasPrefix(ln, "Fix:") {
			return stripFixLabel(strings.TrimPrefix(ln, "Fix:")) // also reads older "Fix: Fix: x" lines
		}
	}
	return ""
}

func (l *Lesson) Why() string {
	var out []string
	for _, ln := range strings.Split(l.Body, "\n") {
		if !strings.HasPrefix(ln, "Fix:") {
			out = append(out, ln)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func (l *Lesson) codeChecks() []Check {
	var out []Check
	for _, c := range l.Checks {
		if c.Kind() != "block-command" {
			out = append(out, c)
		}
	}
	return out
}

func (l *Lesson) guards() []Check {
	var out []Check
	for _, c := range l.Checks {
		if c.Kind() == "block-command" {
			out = append(out, c)
		}
	}
	return out
}

var idRe = regexp.MustCompile(`^L-\d+$`)

func parseLesson(path string, data []byte) (*Lesson, error) {
	s := string(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))
	if !strings.HasPrefix(s, "---\n") {
		return nil, fmt.Errorf("%s: missing front matter", path)
	}
	fm, body, ok := strings.Cut(s[4:], "\n---\n")
	if !ok {
		fm, ok = strings.CutSuffix(s[4:], "\n---")
		if !ok {
			return nil, fmt.Errorf("%s: front matter is not closed with ---", path)
		}
	}
	var l Lesson
	dec := yaml.NewDecoder(strings.NewReader(fm))
	dec.KnownFields(true)
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !idRe.MatchString(l.ID) {
		return nil, fmt.Errorf("%s: id \"%s\" is not like L-142", path, l.ID)
	}
	if strings.TrimSpace(l.Rule) == "" {
		return nil, fmt.Errorf("%s: rule is empty", path)
	}
	switch l.Status {
	case "verified", "draft", "archived":
	default:
		return nil, fmt.Errorf("%s: status \"%s\" must be verified, draft or archived", path, l.Status)
	}
	for i, c := range append(append([]Check{}, l.Checks...), l.ProposedChecks...) {
		if err := c.validate(); err != nil {
			return nil, fmt.Errorf("%s: check %d: %v", path, i+1, err)
		}
	}
	if l.Scope == "" {
		l.Scope = "repo"
	}
	l.Body = strings.TrimSpace(body)
	l.Path = path
	l.State = l.Status
	return &l, nil
}

func (c Check) validate() error {
	n := 0
	for _, set := range []bool{len(c.FileAbsent) > 0, c.Grep != "", c.Command != "", c.BlockCommand != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("needs exactly one of file-absent, grep, command, block-command")
	}
	for _, re := range []string{c.Grep, c.BlockCommand} {
		if re != "" {
			if _, err := regexp.Compile(re); err != nil {
				return fmt.Errorf("bad regex \"%s\": %v", re, err)
			}
		}
	}
	if c.Instead != "" && c.BlockCommand == "" {
		return fmt.Errorf("instead only goes with block-command")
	}
	if len(c.Paths) > 0 && c.Grep == "" {
		return fmt.Errorf("paths only goes with grep")
	}
	return nil
}

func (l *Lesson) Marshal() []byte {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	enc.Encode(l)
	enc.Close()
	return []byte("---\n" + b.String() + "---\n" + l.Body + "\n")
}

// saveLesson writes l at its path below the repo, through the file layer with noLinks, when
// .scarcheck/lessons has room for it.
func (r *Repo) saveLesson(l *Lesson) error {
	if l.Path == "" {
		l.Path = r.dir("lessons", l.ID+".md")
	}
	data := l.Marshal()
	if err := r.lessonRoom(map[string]int{filepath.Base(l.Path): len(data)}); err != nil {
		return err
	}
	d, err := r.homeFiles()
	if err != nil {
		return err
	}
	return d.writeIn(filepath.ToSlash(relTo(r.home(), l.Path)), data, 0o644, noLinks)
}

// The lesson caps: scar reads at most maxLessons lesson files and maxLessonBytes of lessons in all.
const (
	maxLessons     = 1000
	maxLessonBytes = 8 << 20
)

// lessonCapErr is the SC020 of a lesson cap, the reader's or a writer's.
func lessonCapErr(msg string) *HSError {
	return &HSError{Code: "SC020", Exit: 1, Message: msg,
		Why: "Scarcheck reads at most 1000 lesson files and 8 MB of lessons, so a repo cannot slow every hook or turn lessons off in secret. Past either, it reads none.",
		Fix: []string{"Delete lesson files you no longer need from .scarcheck/lessons (archived lessons count too), then run this again"}}
}

// entrySize is the size of e as the listing shows it.
func entrySize(e fs.DirEntry) int64 {
	if fi, err := e.Info(); err == nil {
		return fi.Size()
	}
	return 0
}

// lessonBytes is the size in all of the lesson files ents, as the listing shows them.
func lessonBytes(ents []fs.DirEntry) int64 {
	var n int64
	for _, e := range ents {
		n += entrySize(e)
	}
	return n
}

// lessonRoom checks .scarcheck/lessons has room for files, by name the bytes each would hold: a
// name it does not have is one more lesson, one it has is replaced, so a save that replaces a
// lesson file checks only the 8 MB. It reads no lesson file.
func (r *Repo) lessonRoom(files map[string]int) error {
	ents, err := r.lessonFiles()
	if err != nil {
		return err
	}
	have := map[string]int64{}
	for _, e := range ents {
		have[e.Name()] = entrySize(e)
	}
	n, size := len(ents), lessonBytes(ents)
	for name, b := range files {
		old, ok := have[name]
		if !ok {
			n++
		}
		size += int64(b) - old
	}
	if n > len(ents) && n > maxLessons {
		return lessonCapErr("No room for another lesson: .scarcheck/lessons holds 1000 lessons")
	}
	if size > maxLessonBytes {
		return lessonCapErr("No room for this lesson: .scarcheck/lessons would pass 8 MB")
	}
	return nil
}

// repoWriteErr is a failed write of a repo file (a lesson, what scar init makes): every error of the
// file layer, a refused file or a write the OS failed (a read-only folder, a full disk), is SC020
// naming that file; only an error from outside the layer is a crash report.
func repoWriteErr(err error) *HSError {
	var fr *fileRefused
	var pe *fs.PathError
	var herr *HSError
	if errors.As(err, &fr) || errors.As(err, &pe) || errors.As(err, &herr) {
		return refusalErr("SC020", "", err)
	}
	return internalErr(err)
}

// lessonReadSeam is a test seam: called before each lesson file loadLessons reads.
var lessonReadSeam func(rel string)

// loadLessons reads every lesson file and derives states. Unreadable files are errors:
// a typo in one lesson must not silently switch off its checks. Past a lesson cap it reads
// none: the count and the sizes are the listing's, and the bytes read are summed too, so a file
// that grows after the listing cannot pass 8 MB.
func (r *Repo) loadLessons() ([]*Lesson, error) {
	var out []*Lesson
	files, err := r.lessonFiles()
	if err != nil {
		return nil, err
	}
	tooMany := lessonCapErr(".scarcheck/lessons cannot be read: it holds more than 1000 lessons")
	tooBig := lessonCapErr(".scarcheck/lessons cannot be read: it holds more than 8 MB of lessons")
	switch {
	case len(files) > maxLessons:
		return nil, tooMany
	case lessonBytes(files) > maxLessonBytes:
		return nil, tooBig
	}
	d, err := r.homeFiles()
	if err != nil {
		return nil, err
	}
	var read int64
	for _, e := range files {
		p := r.dir("lessons", e.Name())
		rel := filepath.ToSlash(relTo(r.home(), p))
		if lessonReadSeam != nil {
			lessonReadSeam(rel)
		}
		data, err := d.readIn(rel, 256<<10, noLinks)
		if err != nil {
			return nil, err
		}
		if read += int64(len(data)); read > maxLessonBytes {
			return nil, tooBig
		}
		l, err := parseLesson(rel, data)
		if err != nil {
			return nil, err
		}
		l.Path = p
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Num() < out[j].Num() })
	deriveStates(out, time.Now())
	return out, nil
}

// lessonFiles lists .scarcheck/lessons/L-*.md, sorted by name, with noLinks, each entry as the
// listing shows it. It matches the names itself: filepath.Glob would read the repo path as a
// pattern, so a path with * ? [ or \ finds nothing. A missing folder holds no lessons; any other
// listing error is returned, so a file at .scarcheck/lessons cannot turn every check off.
func (r *Repo) lessonFiles() ([]fs.DirEntry, error) {
	d, err := r.homeFiles()
	if err != nil {
		return nil, err
	}
	ents, err := d.listIn(".scarcheck/lessons", noLinks)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []fs.DirEntry
	for _, e := range ents {
		if n := e.Name(); strings.HasPrefix(n, "L-") && strings.HasSuffix(n, ".md") {
			out = append(out, e)
		}
	}
	return out, nil
}

func relTo(root, p string) string {
	if rel, err := filepath.Rel(root, p); err == nil {
		return rel
	}
	return p
}

// lessonErr is loadLessons' error: a lesson or the lessons folder the layer refused is SC020
// "<file> cannot be read"; a lesson that does not parse is SC030.
func lessonErr(err error) *HSError {
	var fr *fileRefused
	var pe *fs.PathError
	var herr *HSError
	if errors.As(err, &fr) || errors.As(err, &pe) || errors.As(err, &herr) {
		return refusalErr("SC020", "", err)
	}
	why := visible(err.Error())
	// A YAML type error lists one problem per line: each line is escaped on its own and keeps it.
	var te *yaml.TypeError
	if errors.As(err, &te) {
		ls := make([]string, len(te.Errors))
		for i, e := range te.Errors {
			ls[i] = visible(e)
		}
		why = visible(strings.TrimSuffix(err.Error(), te.Error())) + "yaml: unmarshal errors:\n  " + strings.Join(ls, "\n  ")
	}
	return &HSError{Code: "SC030", Exit: 2, Message: "A lesson file does not parse", Why: why,
		Fix: []string{"Fix the front matter in that file, then run this again"}}
}

// deriveStates marks expired lessons stale and the newer side of each conflict.
func deriveStates(ls []*Lesson, now time.Time) {
	today := now.Format("2006-01-02")
	for _, l := range ls {
		if l.Status == "verified" && l.ReviewAfter != "" && l.ReviewAfter < today {
			l.State, l.Note = "stale", "review date "+l.ReviewAfter+" passed"
		}
	}
	for _, c := range findConflicts(ls) {
		if c.newer.State == "verified" {
			c.newer.State, c.newer.Note = "conflict", "conflicts with "+c.older.ID
		}
	}
}

// --- conflicts ---

type conflict struct {
	older, newer *Lesson
	word         string
}

var (
	// shortcut: verbs are matched in English rule text only; upgrade to a drafted structured "requires/forbids" field when non-English rules appear.
	forbidRe  = regexp.MustCompile(`\b(?:never|don't|do not|dont|avoid|no)\s+(?:use\s+|run\s+|add\s+|call\s+)?([a-z0-9][\w.@/-]*)(?:\s+or\s+([a-z0-9][\w.@/-]*))?`)
	insteadRe = regexp.MustCompile(`\b([a-z0-9][\w.@/-]*)\s+(?:not|instead of)\s+([a-z0-9][\w.@/-]*)`)
	requireRe = regexp.MustCompile(`\b(?:use|always use|prefer|run|with)\s+([a-z0-9][\w.@/-]*)`)
	stopWords = map[string]bool{"the": true, "a": true, "an": true, "it": true, "this": true, "that": true, "them": true, "any": true, "new": true, "one": true, "more": true}
)

func ruleTerms(l *Lesson) (req, forbid map[string]bool) {
	req, forbid = map[string]bool{}, map[string]bool{}
	text := strings.ToLower(l.Rule)
	for _, m := range forbidRe.FindAllStringSubmatch(text, -1) {
		forbid[m[1]], forbid[m[2]] = true, m[2] != ""
	}
	for _, m := range insteadRe.FindAllStringSubmatch(text, -1) {
		forbid[m[2]] = true
	}
	for _, m := range requireRe.FindAllStringSubmatch(text, -1) {
		if !forbid[m[1]] {
			req[m[1]] = true
		}
	}
	// What a check forbids counts too: file-absent yarn.lock forbids yarn.
	for _, c := range l.Checks {
		for _, f := range c.FileAbsent {
			base := strings.ToLower(filepath.Base(f))
			for _, tool := range []string{"yarn", "npm", "pnpm", "bun", "pip", "poetry", "pipenv", "uv"} {
				if strings.HasPrefix(base, tool+".") || strings.HasPrefix(base, tool+"-") || (tool == "npm" && base == "package-lock.json") {
					forbid[tool] = true
				}
			}
		}
	}
	for w := range req {
		if stopWords[w] || len(w) < 2 {
			delete(req, w)
		}
	}
	for w, ok := range forbid {
		if !ok || stopWords[w] || len(w) < 2 {
			delete(forbid, w)
		}
	}
	return req, forbid
}

// findConflicts pairs verified lessons where one requires what the other forbids.
// shortcut: every repo-scoped lesson covers the whole repo, so paths always overlap; compare trigger globs once lessons carry path scopes.
func findConflicts(ls []*Lesson) []conflict {
	type terms struct{ req, forbid map[string]bool }
	t := map[*Lesson]terms{}
	var active []*Lesson
	for _, l := range ls {
		if l.Status == "verified" {
			r, f := ruleTerms(l)
			t[l] = terms{r, f}
			active = append(active, l)
		}
	}
	clash := func(a, b *Lesson) string {
		for w := range t[a].req {
			if t[b].forbid[w] {
				return w
			}
		}
		return ""
	}
	var out []conflict
	for i, a := range active {
		for _, b := range active[i+1:] {
			w := clash(a, b)
			if w == "" {
				w = clash(b, a)
			}
			if w == "" {
				continue
			}
			older, newer := a, b
			if b.Num() < a.Num() {
				older, newer = b, a
			}
			out = append(out, conflict{older, newer, w})
		}
	}
	return out
}

// --- globs ---

// globMatch matches gitignore-style patterns: ** spans folders, a pattern without / matches at any depth.
func globMatch(pattern, path string) bool {
	pattern = strings.TrimPrefix(pattern, "./")
	if !strings.Contains(strings.TrimSuffix(pattern, "/"), "/") {
		pattern = "**/" + pattern
	}
	re, err := regexp.Compile("^" + globRegex(pattern) + "$")
	return err == nil && re.MatchString(path)
}

func globRegex(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				if i+1 < len(p) && p[i+1] == '/' {
					i++
					b.WriteString(`(?:.*/)?`)
				} else {
					b.WriteString(`.*`)
				}
			} else {
				b.WriteString(`[^/]*`)
			}
		case '?':
			b.WriteString(`[^/]`)
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

func matchAny(patterns []string, path string) bool {
	for _, p := range patterns {
		if globMatch(p, path) {
			return true
		}
	}
	return false
}

// fileTriggers are the trigger entries that are path globs (not tool:Bash and friends).
func (l *Lesson) fileTriggers() []string {
	var out []string
	for _, t := range l.Trigger {
		if !strings.HasPrefix(t, "tool:") {
			out = append(out, t)
		}
	}
	return out
}

func findLesson(ls []*Lesson, id string, r *Repo) (*Lesson, *HSError) {
	id = strings.ToUpper(id)
	if !strings.HasPrefix(id, "L-") {
		id = "L-" + id
	}
	for _, l := range ls {
		if l.ID == id {
			return l, nil
		}
	}
	e := &HSError{Code: "SC013", Exit: 2, Message: "No lesson " + visible(id) + " in " + visible(r.Cfg.Repo)}
	if len(ls) == 0 {
		e.Why = "This repo has no lessons yet."
		e.Fix = []string{"scar learn --from-commit <sha> records the first one"}
		return nil, e
	}
	e.Why = "The highest id is " + ls[len(ls)-1].ID + "."
	want, _ := strconv.Atoi(strings.TrimPrefix(id, "L-"))
	best := ls[0]
	for _, l := range ls {
		if abs(l.Num()-want) < abs(best.Num()-want) {
			best = l
		}
	}
	e.Fix = []string{"Did you mean " + best.ID + "? scar lessons show " + best.ID}
	return nil, e
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// maxLessonNum is the id rule: L- and 1 to 6 digits.
const maxLessonNum = 999999

// hiddenRune can hide or reorder text an agent reads: controls but tab, format characters
// (zero-width, bidi, soft hyphen), line separators, the whole tag block and variation
// selectors 17-256. The set is in docs/testdata/hidden-chars.json.
func hiddenRune(r rune) bool {
	return r != '\t' && unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029 ||
		r >= 0xe0000 && r <= 0xe007f || r >= 0xe0100 && r <= 0xe01ef
}

// hiddenAt names the first hidden character in s and where it is ("U+00AD at 14", counted
// in characters), or "". lines lets LF and CR through (a body). vsRuns also refuses two
// variation selectors in a row: one shapes an emoji (❤️), a run can carry data. Only scar learn
// asks for that.
func hiddenAt(s string, lines, vsRuns bool) string {
	i, prevVS := 0, false
	for _, r := range s {
		i++
		vs := r >= 0xfe00 && r <= 0xfe0f
		if hiddenRune(r) && !(lines && (r == '\n' || r == '\r')) || vsRuns && vs && prevVS {
			return fmt.Sprintf("U+%04X at %d", r, i)
		}
		prevVS = vs
	}
	return ""
}
