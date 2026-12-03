package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type Finding struct {
	Lesson    string   `json:"lesson"`
	Rule      string   `json:"rule"`
	Check     string   `json:"check"`
	File      string   `json:"file,omitempty"`
	Line      int      `json:"line,omitempty"`
	Column    int      `json:"column,omitempty"`
	EndLine   int      `json:"end_line,omitempty"`
	EndColumn int      `json:"end_column,omitempty"`
	Match     string   `json:"match,omitempty"`
	Message   string   `json:"message,omitempty"`
	Fix       string   `json:"fix,omitempty"`
	frame     []string // source lines around the match: line-1, line, line+1
}

type Skipped struct {
	Lesson string `json:"lesson"`
	Check  string `json:"check"`
	Reason string `json:"reason"`
}

type Allowed struct {
	Lesson string `json:"lesson"`
	File   string `json:"file,omitempty"`
	Line   int    `json:"line,omitempty"`
	Reason string `json:"reason"`
}

type checkRun struct {
	tree       Tree
	files      []string
	staged     bool
	dir        string          // where command checks run
	fill       *fill           // the fill whose wt is dir; nil outside a replay
	timeout    time.Duration   // per command check
	commands   bool            // run command checks at all
	ci         bool            // run commands of reviewed lessons even if this machine has not trusted them
	unreviewed map[string]bool // --ci: lesson files that differ from HEAD (pulled or edited)
	trusted    map[string]bool
	allowEnv   map[string]bool
	findings   []Finding
	skipped    []Skipped
	allowed    []Allowed
	cantRun    []Skipped     // a check that could not run (missing tool, timeout)
	untrusted  []Skipped     // command checks not yet trusted on this machine; Reason is the command
	readErr    error         // the first file that could not be read (errTreeRead): the run fails
	skips      []skippedFile // files the layer or the tree refused, or over the cap: skipped and counted, once each
	skipSeen   map[string]bool
	bin        []string // files whose bytes hold a NUL, named for the proof even when no path list counts them
	binSeen    map[string]bool
	lessonsOK  int
	parts      []*part // the code checks queued (run, add), in order; finish fills the lists above from them
	notShown   int     // findings past a cap: counted, not kept
	kept, text int     // findings kept, and the bytes of their lines
	full       bool    // a cap was reached: no finding is kept from then on
	read       int64   // distinct content read, against checkReadCap
	allowedCap listCap // the allowed lines kept, with the bytes of their reasons
	skippedCap listCap // the skipped entries kept
}

// The caps of one run (docs/specs/hands-off-p1e-budgets.md, slice 3). Test seams: production code
// never changes them. The allowed lines and the skipped entries have caps of their own with the
// same numbers: checkKeepCap of each, and checkTextCap of the allowed lines' reasons.
var (
	checkReadCap int64 = 4 << 30  // distinct content read: blob sizes in a tree, link texts too; sizes at the open in the work tree
	checkKeepCap       = 100000   // findings kept
	checkTextCap       = 64 << 20 // bytes of the kept findings' lines, a line shared by findings once
)

// listCap counts what a run keeps of one list, as room does for findings: at most checkKeepCap
// entries and checkTextCap bytes of their text. Past either it keeps none from then on, and counts
// the rest as not shown.
type listCap struct {
	kept, text, notShown int
	full                 bool
}

// room says whether the list keeps one more entry whose text adds text bytes, and counts it in or
// as not shown.
func (c *listCap) room(text int) bool {
	if c.full || c.kept >= checkKeepCap || c.text+text > checkTextCap {
		c.full = true
		c.notShown++
		return false
	}
	c.kept++
	c.text += text
	return true
}

// part is one entry of a run in today's order: a lesson's code check with what it found, or a
// lesson's SCAR_ALLOW, or a command check pre-commit skips. The pass fills the grep parts; finish puts
// every part's results in the run's lists.
type part struct {
	l        *Lesson
	c        Check
	re       *regexp.Regexp // a grep check's
	findings []Finding      // the ones kept
	allowed  []Allowed
	skipped  []Skipped
	skips    []skippedFile // the files its grep skipped, for checkRun.skip
	err      error         // its pattern or command failed, or a file could not be read (a fileReadErr)
	n        int           // its findings, kept or not
	first    Finding       // the first of them, without its text
}

var allowRe = regexp.MustCompile(`scar:allow\s+(L-\d+)\b[ \t]*([^\n]*)`)

// managedFiles hold lesson text, so content checks skip them (they would match their own rules).
var managedFiles = map[string]bool{"CLAUDE.md": true, "AGENTS.md": true, ".cursor/rules/scarcheck.mdc": true,
	".clinerules/scarcheck.md": true, ".clinerules": true,
	".cursor/rules/scarline.mdc": true, ".clinerules/scarline.md": true, ".github/copilot-instructions.md": true}

func skipPath(p string) bool { return strings.HasPrefix(p, ".scarcheck/") }

// ownFile: one of Scarcheck's own files, which no check reads or counts: a managed file, or in
// .scarcheck its ignore file, its config, a lesson file, and what state and cache hold.
func ownFile(p string) bool {
	switch rest, hs := strings.CutPrefix(p, ".scarcheck/"); {
	case !hs:
		return managedFiles[p]
	case rest == ".gitignore", rest == "config.toml", rest == "config.local.toml", rest == "lessons/.gitkeep",
		strings.HasPrefix(rest, "state/"), strings.HasPrefix(rest, "cache/"):
		return true
	}
	lesson, _ := path.Match(".scarcheck/lessons/L-*.md", p)
	return lesson
}

// The reasons a grep check counts a file that its paths name and that it does not read, besides
// the file layer's reasonHS (a link into .scarcheck). A check with no paths skips the three
// without a count.
const (
	reasonBinary = "is a binary file"
	reasonInHS   = "is in .scarcheck"
)

// run queues every code check of a lesson as the run's next parts; finish runs them.
func (cr *checkRun) run(l *Lesson) {
	if cr.allowEnv[l.ID] {
		if cr.allowedCap.room(0) { // its reason is a constant
			cr.parts = append(cr.parts, &part{allowed: []Allowed{{Lesson: l.ID, Reason: "SCAR_ALLOW"}}})
		}
		return
	}
	cr.lessonsOK++
	for _, c := range l.codeChecks() {
		if c.Kind() == "command" && !cr.commands {
			if cr.skippedCap.room(0) {
				cr.parts = append(cr.parts, &part{skipped: []Skipped{{l.ID, "command", "pre-commit skips command checks (check.precommit_commands)"}}})
			}
			continue
		}
		if c.Kind() == "command" && (!cr.ci || cr.unreviewed[l.Path]) && !cr.trusted[commandHash(c.Command)] {
			// A teammate's lesson can bring a new command in with a git pull; it runs here only
			// after someone on this machine has seen it (scar learn or scar lessons verify).
			// --ci skips this only for lesson files git has unchanged at HEAD: a pull request
			// reviewed those. An edited one needs trust in CI too.
			cr.untrusted = append(cr.untrusted, Skipped{l.ID, "command", c.Command})
			continue
		}
		cr.add(l, c)
	}
}

// add queues l's code check c as the run's next part. The pass reads files for a grep check, a
// command check runs in finish (or in its caller's loop), and a file-absent check, which reads
// nothing, runs now.
func (cr *checkRun) add(l *Lesson, c Check) *part {
	p := &part{l: l, c: c}
	cr.parts = append(cr.parts, p)
	switch c.Kind() {
	case "grep":
		p.re, p.err = regexp.Compile(c.Grep)
	case "file-absent":
		fs, _ := evalCheck(c, l, cr)
		cr.keep(p, fs)
	}
	return p
}

// finish runs the pass for the grep parts, then the command parts, and puts each part's results in
// the run's lists in today's order: lesson, then check, then file. It returns the read cap's
// SC002, and then no command has run.
func (cr *checkRun) finish() *HSError {
	if herr := cr.pass(); herr != nil {
		return herr
	}
	for _, p := range cr.parts {
		if p.l != nil && p.c.Kind() == "command" {
			fs, err := evalCheck(p.c, p.l, cr)
			p.err = err
			cr.keep(p, fs)
		}
		cr.allowed = append(cr.allowed, p.allowed...)
		cr.skipped = append(cr.skipped, p.skipped...)
		for _, s := range p.skips {
			cr.skip(s.Path, s.Reason)
		}
		switch {
		case errors.Is(p.err, errTreeRead):
			if cr.readErr == nil {
				cr.readErr = p.err
			}
		case p.err != nil:
			cr.cantRun = append(cr.cantRun, Skipped{p.l.ID, p.c.Kind(), p.err.Error()})
		default:
			cr.findings = append(cr.findings, p.findings...)
		}
	}
	return nil
}

// errTreeRead marks a file the run could not read (a batch reader past its deadline, a broken
// stream). Skipping it would let a commit with that file pass. A file the layer refuses (a link
// out of the repo, a FIFO, one that cannot be opened) or an object over the batch reader's cap is
// skipped instead, as a binary file is, and counted.
var errTreeRead = errors.New("cannot read")

// fileReadErr is errTreeRead for the file at path.
type fileReadErr struct {
	path string
	err  error
}

func (e *fileReadErr) Error() string {
	return errTreeRead.Error() + " " + e.path + ": " + e.err.Error()
}
func (e *fileReadErr) Unwrap() []error { return []error{errTreeRead, e.err} }

// errReadCap: the run would read more than checkReadCap of distinct content.
var errReadCap = errors.New("over the read cap")

// readCapErr is SC002 for a run stopped at the read cap; no finding is shown.
func readCapErr() *HSError {
	n := sizeText(int(checkReadCap))
	return &HSError{Code: "SC002", Exit: 3, Message: "Scarcheck stopped this check: it would read more than " + n,
		Why: "Scarcheck reads at most " + n + " of files in one check, so a repo cannot make it read without end.",
		Fix: []string{"Check fewer files: name them (scar check <paths>) or use --base <ref>"}}
}

// notShownLine follows the findings in text output when n of them were past a cap.
func notShownLine(n int) string {
	return fmt.Sprintf("%d more repeats not shown: Scarcheck keeps at most %d repeats and %s of their lines per check", n, checkKeepCap, sizeText(checkTextCap))
}

// skipReason is why a check skips a file it could not read, and false for an error that fails the run.
func skipReason(err error) (string, bool) {
	var fr *fileRefused
	switch {
	case errors.As(err, &fr):
		return fr.Reason, true
	case errors.Is(err, errObjectTooBig):
		return reasonOver(int64(gitOutCap)), true
	}
	return "", false
}

// skip counts f once, with the first reason it was skipped for.
func (cr *checkRun) skip(f, reason string) {
	if cr.skipSeen == nil {
		cr.skipSeen = map[string]bool{}
	}
	if !cr.skipSeen[f] {
		cr.skipSeen[f] = true
		cr.skips = append(cr.skips, skippedFile{f, reason})
	}
}

// room says whether the run keeps one more finding whose lines add text bytes, and counts it in.
// Past either cap it keeps none from then on.
func (cr *checkRun) room(text int) bool {
	if cr.full || cr.kept >= checkKeepCap || cr.text+text > checkTextCap {
		cr.full = true
		return false
	}
	cr.kept++
	cr.text += text
	return true
}

// keep adds the findings fs to part p within the run's caps.
func (cr *checkRun) keep(p *part, fs []Finding) {
	for _, fd := range fs {
		if p.n++; p.n == 1 {
			p.first = fd
		}
		if cr.room(0) {
			p.findings = append(p.findings, fd)
		} else {
			cr.notShown++
		}
	}
}

// evalCheck runs one check alone: a grep check as a run of its own on cr's tree and files, which
// hands cr its allowed lines and skips.
func evalCheck(c Check, l *Lesson, cr *checkRun) ([]Finding, error) {
	base := Finding{Lesson: l.ID, Rule: l.Rule, Check: c.Kind(), Fix: l.Fix()}
	var out []Finding
	switch c.Kind() {
	case "file-absent":
		for _, f := range cr.files {
			if !skipPath(f) && matchAny(c.FileAbsent, f) {
				fd := base
				fd.File = f
				if cr.staged {
					fd.Message = f + " is staged, and this repo must not have it"
				} else {
					fd.Message = f + " is in the repo, and this repo must not have it"
				}
				out = append(out, fd)
			}
		}
	case "grep":
		one := &checkRun{tree: cr.tree, files: cr.files, allowedCap: cr.allowedCap, skippedCap: cr.skippedCap} // within cr's caps
		p := one.add(l, c)
		if herr := one.pass(); herr != nil {
			return nil, herr
		}
		cr.allowedCap, cr.skippedCap = one.allowedCap, one.skippedCap
		cr.allowed = append(cr.allowed, p.allowed...)
		cr.skipped = append(cr.skipped, p.skipped...)
		for _, s := range p.skips {
			cr.skip(s.Path, s.Reason)
		}
		cr.notShown += one.notShown
		if p.err != nil {
			return nil, p.err
		}
		out = p.findings
	case "command":
		ok, msg, err := runCommand(c.Command, cr.dir, cr.timeout, cr.fill)
		if err != nil {
			return nil, err
		}
		if !ok {
			fd := base
			fd.Message = msg
			out = append(out, fd)
		}
	}
	return out, nil
}

// --- the pass: each file read once for every grep check ---

// contentKey names a file's content before it is read: its blob in a tree (by its number there),
// its device and inode in the work tree. A run reads one kind only.
type contentKey struct {
	obj int32
	id  fileID
}

// keyRead is what a run knows of one content: the grep parts run on it and what each found, which
// every later path with that content gets.
type keyRead struct {
	ran     []keyRun
	counted bool  // its size is in the read cap's sum (the work tree)
	binary  bool  // it holds a NUL byte, so no part greps it
	err     error // its read from a tree failed, not as a skip: a part that needs it again fails so
}

type keyRun struct {
	p int      // the part, by index in checkRun.parts
	g *keyGrep // nil: it found nothing
}

// keyGrep is what a grep part found in one content, with no file set: n findings, the ones kept
// with their lines copied out of the file, and allows allowed lines, the ones kept with their
// reasons copied.
type keyGrep struct {
	n       int
	first   Finding
	found   []Finding
	allows  int
	allowed []Allowed
}

func (kr *keyRead) result(p int) (*keyGrep, bool) {
	for _, r := range kr.ran {
		if r.p == p {
			return r.g, true
		}
	}
	return nil, false
}

// ranAll: every part in need ran on this content.
func (kr *keyRead) ranAll(need []int) bool {
	for _, p := range need {
		if _, ok := kr.result(p); !ok {
			return false
		}
	}
	return true
}

// treeKeys are the content keys of a tree run's files, compact: a run can have a million files.
type treeKeys struct {
	obj  []int32       // by file: its content's object number, or -1
	err  map[int]error // by file: why a file a part needs has no content
	left []int32       // by object: the files still to come with that content
}

// pass reads each file the grep parts need once and runs every part that applies on that one read:
// files outer, parts inner. Each content (contentKey) is read once, and again only for a part no
// earlier path with it needed; what a part found in it goes to every path with it, and in a tree it
// is kept only while a later path has that content. Past the read cap it returns SC002: in a tree
// before its first content read, in the work tree before the read that would pass it.
func (cr *checkRun) pass() *HSError {
	if !slices.ContainsFunc(cr.parts, func(p *part) bool { return p.re != nil && p.err == nil }) {
		return nil
	}
	keys := map[contentKey]*keyRead{}
	o, inTree := cr.tree.(*objTree)
	var tk *treeKeys
	var d *repoDir
	var derr error
	if inTree {
		var err error
		if tk, err = cr.treeKeys(o); err != nil {
			return readCapErr()
		}
	} else {
		w, _ := cr.tree.(workTree)
		d, derr = (&Repo{Root: w.root}).files()
	}
	var need []int
	for i, f := range cr.files {
		if need = cr.needs(f, need[:0]); len(need) == 0 {
			continue
		}
		if skipPath(f) {
			cr.take(f, need, nil, nil, &fileRefused{f, reasonInHS}) // counted unread
			continue
		}
		var kr *keyRead
		var data []byte
		err := derr
		switch {
		case inTree:
			kr, data, err = cr.readTree(o, tk, i, keys, need)
		case err == nil:
			kr, data, err = cr.readWork(d, f, keys, need)
		}
		if errors.Is(err, errReadCap) {
			return readCapErr()
		}
		cr.take(f, need, kr, data, err)
	}
	return nil
}

// needs appends to need the grep parts that read f, by index: in the part's paths if it has any,
// and with no error yet. No part reads one of Scarcheck's own files, and another file in
// .scarcheck is needed only by the parts whose paths name it, which count it unread.
func (cr *checkRun) needs(f string, need []int) []int {
	if ownFile(f) {
		return need
	}
	hs := skipPath(f)
	for i, p := range cr.parts {
		if p.re != nil && p.err == nil && (len(p.c.Paths) == 0 && !hs || matchAny(p.c.Paths, f)) {
			need = append(need, i)
		}
	}
	return need
}

// treeKeys finds the key of each tree file a grep part needs, sizes first: before its first
// --batch read it sums the sizes of the entries those files are, and before the first content read
// the sizes of the distinct blobs it would read, link texts included, each sum against the read
// cap (errReadCap, its only error). A blob over the per-file cap is skipped unread.
func (cr *checkRun) treeKeys(o *objTree) (*treeKeys, error) {
	tk := &treeKeys{obj: make([]int32, len(cr.files)), err: map[int]error{}, left: make([]int32, len(o.ids)/max(o.idLen, 1))}
	seen := make([]bool, len(tk.left))
	count := func(id int32, n int64) error {
		if seen[id] {
			return nil
		}
		if n > checkReadCap-cr.read {
			return errReadCap
		}
		seen[id] = true
		cr.read += n
		return nil
	}
	var need []int
	for i, f := range cr.files {
		tk.obj[i] = -1
		e, ok := o.find(f)
		if need = cr.needs(f, need[:0]); len(need) == 0 || skipPath(f) || !ok || o.ents[e].mode == modeSubmodule {
			continue
		}
		id := o.ents[e].id
		n, err := o.size(id)
		if err != nil {
			tk.err[i] = err
			continue
		}
		if link := o.ents[e].mode == modeLink; link && (n == 0 || n > maxTreeLink) || !link && n > int64(gitOutCap) {
			continue // not read
		}
		if err := count(id, n); err != nil {
			return nil, err
		}
	}
	o.onLink = count
	defer func() { o.onLink = nil }()
	for i, f := range cr.files {
		if need = cr.needs(f, need[:0]); len(need) == 0 || skipPath(f) || tk.err[i] != nil {
			continue
		}
		e, err := o.resolve(f)
		if errors.Is(err, errReadCap) {
			return nil, err
		} else if err != nil {
			tk.err[i] = err
			continue
		}
		id := o.ents[e].id
		n, err := o.size(id)
		switch {
		case err != nil:
			tk.err[i] = err
		case n > int64(gitOutCap):
			tk.err[i] = fmt.Errorf("%s is over %s: %w", o.hexID(id), sizeText(gitOutCap), errObjectTooBig)
		default:
			if err := count(id, n); err != nil {
				return nil, err
			}
			tk.obj[i] = id
			tk.left[id]++
		}
	}
	return tk, nil
}

// readTree reads the content of tree file i, keyed in tk, unless every part in need ran on it. Its
// key stays in keys only while a later file has that content.
func (cr *checkRun) readTree(o *objTree, tk *treeKeys, i int, keys map[contentKey]*keyRead, need []int) (*keyRead, []byte, error) {
	id := tk.obj[i]
	if id < 0 {
		return nil, nil, tk.err[i]
	}
	k := contentKey{obj: id}
	kr := keys[k]
	tk.left[id]--
	switch {
	case kr == nil:
		kr = &keyRead{}
		if tk.left[id] > 0 {
			keys[k] = kr
		}
	case tk.left[id] == 0:
		delete(keys, k)
	}
	if kr.err != nil || kr.ranAll(need) {
		return kr, nil, kr.err
	}
	data, err := o.blob(o.hexID(id))
	if _, skip := skipReason(err); err != nil && !skip {
		kr.err = err
	}
	return kr, data, err
}

// readWork finds work-tree file f's content with its walk and reads it unless every part in need
// ran on it, its size at the open counted once against the read cap.
func (cr *checkRun) readWork(d *repoDir, f string, keys map[contentKey]*keyRead, need []int) (*keyRead, []byte, error) {
	var kr *keyRead
	at := int64(-1) // the size this read counted at the open
	data, err := d.readCheck(f, int64(gitOutCap), func(id fileID) bool {
		k := contentKey{id: id}
		if kr = keys[k]; kr == nil {
			kr = &keyRead{}
			keys[k] = kr
		}
		return !kr.ranAll(need)
	}, func(n int64) error {
		if !kr.counted {
			if n > checkReadCap-cr.read {
				return errReadCap
			}
			cr.read, kr.counted, at = cr.read+n, true, n
		}
		return nil
	})
	if err == nil && at >= 0 && int64(len(data)) > at {
		// it grew after the open: those bytes count too
		if cr.read += int64(len(data)) - at; cr.read > checkReadCap {
			return nil, nil, errReadCap
		}
	}
	return kr, data, err
}

// take gives the parts in need path f's results: what earlier reads of its content (kr) found for
// a part, and for the others a grep of data, or err. No part greps a binary content, and the parts
// with paths count f as skipped.
func (cr *checkRun) take(f string, need []int, kr *keyRead, data []byte, err error) {
	var src []string
	var lines map[int]string // the lines of data kept findings hold, copied out of it
	if err == nil && bytes.IndexByte(data, 0) >= 0 {
		kr.binary = true
	}
	listed := false // f is in a part's skips
	for _, i := range need {
		p := cr.parts[i]
		var g *keyGrep
		ran := false
		if kr != nil {
			g, ran = kr.result(i)
		}
		switch {
		case ran:
			cr.give(p, g, f)
		case err != nil:
			listed = cr.fail(p, f, err, listed)
			continue
		default:
			if !kr.binary {
				if src == nil {
					src, lines = srcLines(data), map[int]string{}
				}
				g = cr.grepKey(p, f, src, lines)
			}
			kr.ran = append(kr.ran, keyRun{i, g})
		}
		if kr.binary && len(p.c.Paths) > 0 {
			listed = cr.unread(p, f, reasonBinary, listed)
		}
	}
	if kr != nil && kr.binary {
		cr.sawBinary(f)
	}
}

// sawBinary remembers f for the proof. A check with no paths does not warn about it.
func (cr *checkRun) sawBinary(f string) {
	if cr.binSeen == nil {
		cr.binSeen = map[string]bool{}
	}
	if cr.binSeen[f] {
		return
	}
	cr.binSeen[f] = true
	cr.bin = append(cr.bin, f)
}

// fail gives part p path f's read error: nothing for a deleted file or a folder (a submodule, a
// nested repo), or for a link into .scarcheck unless p's paths name it; a counted skip for that
// link, for one the layer refused or over the per-file cap; and else the error that fails the run.
// listed says an earlier part has f in its skips, which counts f for the run (checkRun.skip takes
// the first in part order); it returns whether a part has it now.
func (cr *checkRun) fail(p *part, f string, err error, listed bool) bool {
	if errors.Is(err, errIntoHS) && len(p.c.Paths) > 0 {
		return cr.unread(p, f, reasonHS, listed)
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
		return listed
	}
	if reason, ok := skipReason(err); ok {
		return cr.unread(p, f, reason, listed)
	}
	p.err = &fileReadErr{f, err}
	return listed
}

// unread counts f as a file part p did not read, for reason: in p's skipped entries, and in its
// skips unless listed (as in fail). It returns true.
func (cr *checkRun) unread(p *part, f, reason string, listed bool) bool {
	if cr.skippedCap.room(0) {
		p.skipped = append(p.skipped, Skipped{p.l.ID, p.c.Kind(), f + " " + reason + ", so it was not read"})
	}
	if !listed {
		p.skips = append(p.skips, skippedFile{f, reason})
	}
	return true
}

// grepKey runs grep part p on src, the lines of one content read for path f. What it finds goes to
// p for f within the run's caps, each kept match's lines copied out of the file once per content
// (lines), and comes back for the later paths with that content.
func (cr *checkRun) grepKey(p *part, f string, src []string, lines map[int]string) *keyGrep {
	g := &keyGrep{}
	base := Finding{Lesson: p.l.ID, Rule: p.l.Rule, Check: p.c.Kind(), Fix: p.l.Fix()}
	line := func(j int) string { return lines[j] }
	grepLines(p.re, p.l.ID, f, src, func(i int, loc []int, note string) {
		if g.n++; g.n == 1 {
			g.first = base // its place only: firstPlace names the line
			g.first.Line = i + 1
		}
		text := 0
		if loc != nil {
			for j := max(i-1, 0); j <= min(i+1, len(src)-1); j++ {
				if _, ok := lines[j]; !ok {
					text += len(src[j])
				}
			}
		}
		if !cr.room(text) {
			cr.notShown++
			return
		}
		if loc != nil {
			for j := max(i-1, 0); j <= min(i+1, len(src)-1); j++ {
				if _, ok := lines[j]; !ok {
					lines[j] = strings.Clone(src[j])
				}
			}
		}
		fd := lineFinding(base, p.l.ID, src, i, loc, line)
		if note != "" && fd.Message == "" {
			fd.Message = note
		}
		g.found = append(g.found, fd)
		fd.File = f
		p.findings = append(p.findings, fd)
	}, func(i int, reason string) {
		if g.allows++; !cr.allowedCap.room(len(reason)) {
			return
		}
		a := Allowed{Lesson: p.l.ID, Line: i + 1, Reason: strings.Clone(reason)}
		g.allowed = append(g.allowed, a)
		a.File = f
		p.allowed = append(p.allowed, a)
	})
	if p.n == 0 && g.n > 0 {
		p.first = g.first
		p.first.File = f
	}
	p.n += g.n
	if g.n == 0 && g.allows == 0 {
		return nil
	}
	return g
}

// give adds to part p, for path f, what an earlier read of f's content found for it.
func (cr *checkRun) give(p *part, g *keyGrep, f string) {
	if g == nil {
		return
	}
	if p.n == 0 && g.n > 0 {
		p.first = g.first
		p.first.File = f
	}
	p.n += g.n
	for _, fd := range g.found {
		if !cr.room(0) {
			cr.notShown++
			continue
		}
		fd.File = f
		p.findings = append(p.findings, fd)
	}
	cr.notShown += g.n - len(g.found)
	for _, a := range g.allowed {
		if !cr.allowedCap.room(0) { // its reason is the earlier read's
			continue
		}
		a.File = f
		p.allowed = append(p.allowed, a)
	}
	cr.allowedCap.notShown += g.allows - len(g.allowed)
}

// srcLines are a file's lines as grep checks see them.
func srcLines(data []byte) []string {
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// grepFile greps one file's data for lesson l: the post-tool-use hook's check of an edited file.
func grepFile(re *regexp.Regexp, l *Lesson, base Finding, f string, data []byte, cr *checkRun) []Finding {
	var out []Finding
	src := srcLines(data)
	base.File = f
	line := func(j int) string { return src[j] }
	grepLines(re, l.ID, f, src, func(i int, loc []int, note string) {
		fd := lineFinding(base, l.ID, src, i, loc, line)
		if note != "" && fd.Message == "" {
			fd.Message = note
		}
		out = append(out, fd)
	}, func(i int, reason string) {
		if cr.allowedCap.room(len(reason)) {
			cr.allowed = append(cr.allowed, Allowed{Lesson: l.ID, File: f, Line: i + 1, Reason: reason})
		}
	})
	return out
}

// grepLines runs re over src as a check reports it: hit for each match on a line (loc, its byte
// range there), hit with loc nil for a line a "scar:allow <id>" with no reason is on or above, and
// allow for each line a "scar:allow <id> <reason>" allows. note is set when a marker was not a
// comment because its line starts inside a string, so the match is still reported.
func grepLines(re *regexp.Regexp, id, path string, src []string, hit func(i int, loc []int, note string), allow func(i int, reason string)) {
	start := waiverCarry(path, src)
	for i, ln := range src {
		locs := re.FindAllStringIndex(ln, -1)
		if len(locs) == 0 {
			continue
		}
		if reason, found := allowedAt(path, src, start, i, id); found {
			if reason != "" {
				allow(i, reason)
			} else {
				hit(i, nil, "")
			}
			continue
		}
		note := buriedAllow(path, src, start, i, id)
		for _, loc := range locs {
			hit(i, loc, note)
		}
	}
}

// lineFinding is base's finding at line i of src: a match at loc, its text and frame from line, or
// with loc nil a scar:allow that needs a reason.
func lineFinding(base Finding, id string, src []string, i int, loc []int, line func(j int) string) Finding {
	fd := base
	fd.Line = i + 1
	if loc == nil {
		fd.Message = "scar:allow " + id + " needs a reason"
		return fd
	}
	ln := src[i]
	fd.EndLine = i + 1
	fd.Column = len([]rune(ln[:loc[0]])) + 1
	fd.EndColumn = len([]rune(ln[:loc[1]])) + 1
	fd.Match = line(i)[loc[0]:loc[1]]
	for j := i - 1; j <= i+1; j++ {
		if j >= 0 && j < len(src) {
			fd.frame = append(fd.frame, line(j))
		} else {
			fd.frame = append(fd.frame, "\x00")
		}
	}
	return fd
}

// allowedAt finds "scar:allow <id> <reason>" in a comment on line i or the line above.
// A marker inside a string or a block comment is not one. A // language also accepts
// a one-line /* */ comment. A format with no comments has no inline waiver.
func allowedAt(path string, src []string, start []qstate, i int, id string) (reason string, found bool) {
	mark := allowMark(path)
	if mark == "" {
		return "", false
	}
	for _, j := range []int{i, i - 1} {
		if j < 0 || j >= len(src) {
			continue
		}
		_, at := scanWaiverLine(src[j], mark, start[j])
		if at < 0 {
			continue
		}
		body := waiverBody(src[j], at)
		for _, m := range allowRe.FindAllStringSubmatch(body, -1) {
			if m[1] == id {
				r := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(m[2]), "*/->#"))
				return r, true
			}
		}
	}
	return "", false
}

// qstate is how far a waiver scan has read. It is not a language parser.
// bt/d3/s3 are a backtick or triple-quoted string, blk a /* */ comment, dq/sq an
// ordinary string continued with a trailing backslash. interp is an open ${ inside bt.
// unsure sticks: a nested backtick, a YAML block scalar, or an ordinary string
// left open by an even run of trailing backslashes. Every later waiver stays checked.
type qstate struct {
	bt, d3, s3, blk, dq, sq, unsure, interp bool
}

func (s qstate) blocked() bool {
	return s.unsure || s.bt || s.d3 || s.s3 || s.blk || s.dq || s.sq
}

// waiverCarry[i] is the scan state at the start of line i.
func waiverCarry(path string, src []string) []qstate {
	start := make([]qstate, len(src))
	mark := allowMark(path)
	var st qstate
	for i, line := range src {
		start[i] = st
		st, _ = scanWaiverLine(line, mark, st)
	}
	return start
}

// buriedAllow is the note for a marker on this line or the line above that was not applied.
// The match stays a finding.
func buriedAllow(path string, src []string, start []qstate, i int, id string) string {
	mark := allowMark(path)
	if mark == "" {
		return ""
	}
	for _, j := range []int{i, i - 1} {
		if j < 0 || j >= len(src) || !strings.Contains(src[j], "scar:allow "+id) {
			continue
		}
		st := start[j]
		end, at := scanWaiverLine(src[j], mark, st)
		if at >= 0 {
			continue
		}
		if st.unsure || end.unsure {
			return "scar:allow " + id + " was not applied because an earlier line is a YAML block, a nested template, or an unclosed string this check does not parse, so this line was still checked"
		}
		return "scar:allow " + id + " is inside a string, so it was not a comment and this line was still checked"
	}
	return ""
}

// waiverBody is the comment text after the mark at, with a one-line closer removed.
func waiverBody(line string, at int) string {
	used := line[at:]
	n := 2
	closer := ""
	switch {
	case strings.HasPrefix(used, "/*"):
		closer = "*/"
	case strings.HasPrefix(used, "<!--"):
		n = 4
		closer = "-->"
	case strings.HasPrefix(used, "--"):
		n = 2
	case strings.HasPrefix(used, "#"):
		n = 1
	}
	body := used[n:]
	if closer != "" {
		if end := strings.Index(body, closer); end >= 0 {
			body = body[:end]
		}
	}
	return body
}

// scanWaiverLine reads one line from st. A comment in code returns its byte index.
// Delimiters inside a comment or a string do not open another string.
// shortcut: `${` closed by a backtick, a YAML block header, or an even run of trailing
// backslashes on an open quote, sticks unsure for the rest of the file. A real comment after that stays checked.
func scanWaiverLine(line, mark string, st qstate) (qstate, int) {
	if st.unsure {
		return st, -1
	}
	if mark == "#" && !st.blocked() && yamlBlock(line) {
		st.unsure = true
		return st, -1
	}
	comment := -1
	for i := 0; i < len(line); {
		switch {
		case st.blk:
			if strings.HasPrefix(line[i:], "*/") {
				st.blk = false
				i += 2
				continue
			}
			i++
		case st.bt:
			if line[i] == '\\' {
				if i+1 >= len(line) {
					return st, comment // a trailing backslash continues the template
				}
				i += 2 // \` and \${ are not a closer or an interpolation
				continue
			}
			if line[i] == '`' {
				if st.interp {
					st.unsure = true
					return st, -1
				}
				st.bt = false
				i++
				continue
			}
			if strings.HasPrefix(line[i:], "${") {
				st.interp = true
				i += 2
				continue
			}
			if st.interp && line[i] == '}' {
				st.interp = false
			}
			i++
		case st.d3:
			if strings.HasPrefix(line[i:], `"""`) {
				st.d3 = false
				i += 3
				continue
			}
			i++
		case st.s3:
			if strings.HasPrefix(line[i:], "'''") {
				st.s3 = false
				i += 3
				continue
			}
			i++
		case st.dq || st.sq:
			if line[i] == '\\' {
				if i+1 >= len(line) {
					return st, comment
				}
				i += 2
				continue
			}
			if (st.dq && line[i] == '"') || (st.sq && line[i] == '\'') {
				st.dq, st.sq = false, false
			}
			i++
		case mark != "" && mark != "/*" && strings.HasPrefix(line[i:], mark) && !(mark == "//" && i > 0 && line[i-1] == ':'):
			return st, i
		case (mark == "//" || mark == "/*") && strings.HasPrefix(line[i:], "/*"):
			if end := strings.Index(line[i+2:], "*/"); end >= 0 {
				if comment < 0 {
					comment = i
				}
				i += 2 + end + 2
				continue
			}
			st.blk = true
			i += 2
		case strings.HasPrefix(line[i:], `"""`):
			st.d3 = true
			i += 3
		case strings.HasPrefix(line[i:], "'''"):
			st.s3 = true
			i += 3
		case line[i] == '`':
			st.bt = true
			i++
		case line[i] == '"':
			st.dq = true
			i++
		case line[i] == '\'':
			st.sq = true
			i++
		default:
			i++
		}
	}
	if st.dq || st.sq {
		n := 0
		for n < len(line) && line[len(line)-1-n] == '\\' {
			n++
		}
		// An even run does not continue the string and did not close it. Fail closed.
		if n > 0 && n%2 == 0 {
			st.unsure = true
			return st, -1
		}
		st.dq, st.sq = false, false
	}
	return st, comment
}

// yamlBlock is a YAML block scalar header: | or >, then an optional chomp (+ or -)
// and an optional indent digit 1-9, in either order. The following lines are not
// comments, and this check does not find where the block ends.
func yamlBlock(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" || s[0] == '#' {
		return false
	}
	if i := strings.Index(s, " #"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	i := strings.Index(s, ":")
	if i < 0 {
		return false
	}
	rest := strings.TrimSpace(s[i+1:])
	if rest == "" || (rest[0] != '|' && rest[0] != '>') {
		return false
	}
	return yamlIndicators(rest[1:])
}

func yamlIndicators(rest string) bool {
	chomp, indent := false, false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case c == '+' || c == '-':
			if chomp {
				return false
			}
			chomp = true
		case c >= '1' && c <= '9':
			if indent {
				return false
			}
			indent = true
		default:
			return false
		}
	}
	return true
}

// errCantRun marks a command that could not run at all, as opposed to one that failed.
var errCantRun = errors.New("could not run")

// f is the replay's fill the command runs in, or nil (scar check).
func runCommand(command, dir string, timeout time.Duration, f *fill) (ok bool, msg string, err error) {
	if f != nil && (dir != f.dir || !filepath.IsAbs(f.dir)) {
		return false, "", fmt.Errorf("%w: a replay's command runs only in its fill", errCantRun)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = commandEnv(os.Environ(), f)
	// Kill the whole process group on timeout, so a test runner's children die too.
	// shortcut: unix only (Setpgid, Kill); add a windows build file when we ship windows binaries.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if f != nil {
		deathSignal(cmd.SysProcAttr)
		lock, err := commandLock(f)
		if err != nil {
			return false, "", fillMachine("the temp folder's lock cannot be passed to the command: "+errnoText(err), "Set TMPDIR to a folder you can write to")
		}
		defer lock.Close()
		// The command holds its own shared lock: no sweep takes the fill while its process lives, scar dead or not.
		cmd.ExtraFiles = []*os.File{lock}
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	// Stdout and Stderr stay nil, so /dev/null: a buffer nothing reads held 2 GB of `yes`.
	if err := startCommand(cmd); err != nil {
		if errors.Is(err, errCancelled) {
			select {} // the signal handler removes the fills and exits 130
		}
		return false, "", fmt.Errorf("%w: %v", errCantRun, err)
	}
	err = cmd.Wait()
	endCommand(cmd)
	if cancelled() {
		select {} // killed by the cancel, not failed: nothing after a cancel is reported or saved
	}
	if ctx.Err() != nil {
		return false, "", fmt.Errorf("%w: \"%s\" ran past its %s timeout", errCantRun, command, ms(timeout))
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		// A crash fails the check (sh can exec its last command, so a crashing test is sh's own death); any other signal comes from outside, as an OOM kill or earlyoom's SIGTERM.
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			if !crashSignals[ws.Signal()] {
				return false, "", fmt.Errorf("%w: \"%s\" was stopped by a signal (%s)", errCantRun, command, ws.Signal())
			}
			return false, fmt.Sprintf("%s was killed by %s", command, ws.Signal()), nil
		}
		if ee.ExitCode() == 127 {
			return false, "", fmt.Errorf("%w: \"%s\": command not found", errCantRun, command)
		}
		return false, fmt.Sprintf("%s exited %d", command, ee.ExitCode()), nil
	}
	if err != nil {
		return false, "", fmt.Errorf("%w: %v", errCantRun, err)
	}
	return true, "", nil
}

// crashSignals are the ones a program raises on itself when it crashes, abort() included.
var crashSignals = map[syscall.Signal]bool{syscall.SIGSEGV: true, syscall.SIGBUS: true, syscall.SIGILL: true, syscall.SIGFPE: true,
	syscall.SIGTRAP: true, syscall.SIGSYS: true, syscall.SIGABRT: true}

// searchPaths name folders a program loads code from; a relative or empty entry would load the commit's.
var searchPaths = map[string]bool{"PATH": true, "PYTHONPATH": true, "NODE_PATH": true, "PERL5LIB": true, "PERLLIB": true,
	"RUBYLIB": true, "CLASSPATH": true, "GCONV_PATH": true, "XDG_CONFIG_DIRS": true, "XDG_DATA_DIRS": true, "GEM_PATH": true,
	"PYTHONHOME": true, "KUBECONFIG": true, "SSL_CERT_DIR": true, "TERMINFO_DIRS": true, "LOCPATH": true, "NLSPATH": true}

// absPaths name one file or folder a program reads config or code from; a relative one would be the commit's.
var absPaths = map[string]bool{"HOME": true, "BASH_ENV": true, "ENV": true, "ZDOTDIR": true, "PYTHONUSERBASE": true,
	"PYTHONSTARTUP": true, "TMPDIR": true, "GEM_HOME": true, "BUNDLE_GEMFILE": true, "CURL_HOME": true, "PHPRC": true,
	"AWS_CONFIG_FILE": true, "PIP_CONFIG_FILE": true, "SSL_CERT_FILE": true, "TERMINFO": true,
	"JAVA_HOME": true, "CARGO_HOME": true}

// relativeEntry starts at the current folder (".", ".venv", "./x": in a fill, the commit's) or at "~": a tool expands it from HOME, which the command may not have.
func relativeEntry(e string) bool {
	return strings.HasPrefix(e, ".") || strings.HasPrefix(e, "~")
}

// absEntries keeps the entries that start with "/".
func absEntries(es []string) []string {
	return slices.DeleteFunc(es, func(e string) bool { return !strings.HasPrefix(e, "/") })
}

// luaPath is a Lua search path without its relative templates; ";;", where Lua puts its default path, stays.
func luaPath(v string) string {
	pre, post, dflt := strings.Cut(v, ";;")
	v = strings.Join(absEntries(strings.Split(pre, ";")), ";")
	if dflt {
		v += ";;" + strings.Join(absEntries(strings.Split(post, ";")), ";")
	}
	return v
}

// commandEnv is scar's environment without GIT_* (the commit in progress); in a fill, git stops at the fill and refuses bare repos, and no loader path points into it.
func commandEnv(environ []string, f *fill) []string {
	env := []string{}
	path := false
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "GIT_"):
			continue
		case f == nil:
		case strings.HasPrefix(k, "LD_") || strings.HasPrefix(k, "DYLD_"):
			continue
		case searchPaths[k]:
			keep := absEntries(strings.Split(v, ":"))
			if len(keep) == 0 {
				continue
			}
			kv = k + "=" + strings.Join(keep, ":")
			path = path || k == "PATH"
		case k == "LUA_PATH" || k == "LUA_CPATH" || strings.HasPrefix(k, "LUA_PATH_5_") || strings.HasPrefix(k, "LUA_CPATH_5_"):
			if v = luaPath(v); v == "" {
				continue
			}
			kv = k + "=" + v
		case k == "MAKEFILES": // make splits it on blanks
			keep := absEntries(strings.Fields(v))
			if len(keep) == 0 {
				continue
			}
			kv = k + "=" + strings.Join(keep, " ")
		case absPaths[k] || strings.HasPrefix(k, "XDG_"):
			if !strings.HasPrefix(v, "/") {
				continue
			}
		case k == "NO_PROXY" || k == "no_proxy": // its entries are host suffixes, like .example.com
		default: // any other variable may name a path a tool reads, as CURL_HOME=. made curl read the commit's .curlrc; it goes whole, since cutting a value that is not a list changes what the rest means
			if slices.ContainsFunc(strings.Split(v, ":"), relativeEntry) {
				continue
			}
		}
		env = append(env, kv)
	}
	if f != nil {
		if !path {
			env = append(env, "PATH=/usr/bin:/bin") // sh's own default for an unset PATH can end in "."
		}
		env = append(env, "GIT_CEILING_DIRECTORIES="+f.tmp+":"+filepath.Dir(f.tmp),
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.bareRepository", "GIT_CONFIG_VALUE_0=explicit")
	}
	return env
}

// --- scar check ---

// skipUnsetFlag is scar check --staged --skip-unset (section 7 of docs/specs/workspace.md): a repo
// with no home skips its checks with one line instead of SC003, so a pre-commit hook in a hooks
// folder many repos share never blocks a repo with no Scarcheck.
const skipUnsetFlag = "skip-unset"

func cmdCheck(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"staged": false, "all": false, "base": true, "lesson": true,
		"ci": false, "format": true, "timeout": true, "fix": false, "allow-skip": false, skipUnsetFlag: false})
	if perr != nil {
		return nil, perr
	}
	if f.has("fix") {
		return nil, notBuilt("scar check --fix")
	}
	if f.has(skipUnsetFlag) && !f.has("staged") {
		return nil, usageErr("--skip-unset only goes with --staged", "scar check --staged --skip-unset")
	}
	format := f.str("format", "text")
	switch format {
	case "text", "json", "github":
	case "sarif", "junit":
		return nil, notBuilt("scar check --format " + format)
	default:
		return nil, usageErr("Unknown format "+visible(format), "Formats: text, json, github")
	}
	if format == "json" {
		g.ui.json = true
	}
	ci := f.has("ci") || g.ui.ci
	// --staged, --base, --lesson and CI mode work in one repo only: at a root they keep its error.
	if !f.has("staged") && !f.has("base") && !f.has("lesson") && !ci {
		if data, herr, ok := checkRoot(g, f, format); ok {
			return data, herr
		}
	}
	r, herr := openRepo(g.dir)
	if herr != nil {
		if herr.Code == "SC003" && f.has(skipUnsetFlag) {
			where := g.dir
			if h, err := findHome(g.dir); err == nil && h.tree != "" {
				where = h.tree
			}
			fmt.Fprintln(g.ui.err, g.ui.net("scarcheck: "+visible(tilde(where))+" is not set up, lesson checks skipped", false))
			return nil, nil
		}
		return nil, herr
	}
	return checkRepo(g, r, f, format, ci, f.pos, "")
}

// checkRoot is scar check at a folder with no home (section 5 of docs/specs/workspace.md): each
// set-up repo the scan finds below it is checked as scar -C <repo> check would check it, in path
// order, one block each, then one summary line. With paths, each goes to its own repo, a folder
// with no home is scanned, and a file with no home is skipped. ok false: not a root, or nothing
// to check, so the caller gives today's error.
func checkRoot(g *Global, f *flags, format string) (any, *HSError, bool) {
	h, err := findHome(g.dir)
	if err != nil || h.way != noHome && h.way != outerHome {
		return nil, nil, false
	}
	if h.way == outerHome {
		// Step 2 decides an outer candidate: an outer index that does not track the folder (SC003)
		// leaves it with no home.
		if _, herr := openRepo(g.dir); herr == nil || herr.Code != "SC003" {
			return nil, nil, false
		}
	}
	root, err := resolveLink(g.dir)
	if err != nil {
		return nil, nil, false
	}
	u := g.ui
	type target struct {
		r     *Repo
		herr  *HSError
		pos   []string // the typed paths that are in this repo
		whole bool     // a scan found it: all of it is checked
	}
	targets := map[string]*target{}
	at := func(tree string) *target {
		if targets[tree] == nil {
			targets[tree] = &target{}
		}
		return targets[tree]
	}
	scan := func(dir string) {
		found, stopped, err := scanRepos(dir, false)
		if stopped {
			u.Warn(fmt.Sprintf("Stopped looking for repos after %d folders; run it in a smaller folder", scanMax), "")
		}
		if err != nil {
			at(dir).herr = refusalErr("SC030", "", err)
			return
		}
		for _, s := range found {
			t := at(s.tree)
			if t.r == nil && t.herr == nil {
				t.r, t.herr = openScanned(s)
			}
			t.whole = true
		}
	}
	var skipped []string
	if len(f.pos) == 0 {
		scan(root)
	}
	for _, p := range f.pos {
		abs := p
		if !filepath.IsAbs(p) {
			abs = filepath.Join(g.dir, p)
		}
		h, err := findHome(abs)
		if err != nil {
			at(abs).herr = refusalErr("SC030", "", err)
			continue
		}
		real, err := resolveLink(abs)
		if err != nil {
			at(abs).herr = refusalErr("SC030", "", err)
			continue
		}
		dir := real // the deepest folder of the path that exists
		for fi, err := statOutside(dir); (err != nil || !fi.IsDir()) && filepath.Dir(dir) != dir; fi, err = statOutside(dir) {
			dir = filepath.Dir(dir)
		}
		if h.way != noHome {
			r, herr := openRepo(dir)
			switch {
			case herr == nil:
				t := at(r.Root)
				if t.r == nil {
					t.r = r
				}
				t.pos = append(t.pos, abs)
				continue
			case herr.Code != "SC003":
				at(h.tree).herr = herr
				continue
			}
		}
		if dir == real {
			scan(real)
		} else if !slices.Contains(skipped, p) {
			skipped = append(skipped, p)
		}
	}
	if len(skipped) > 0 {
		names := make([]string, len(skipped))
		for i, s := range skipped {
			names[i] = visible(s)
		}
		u.Warn(plural(len(skipped), "file", "files")+" skipped (in no set-up repo): "+strings.Join(names, ", "), "")
	}
	if len(targets) == 0 {
		return nil, nil, false
	}
	trees := slices.Sorted(maps.Keys(targets))
	scope := "changed"
	if len(f.pos) > 0 {
		scope = "paths"
	}
	repos := []map[string]any{}
	totals := map[string]int{}
	repeats, repeatRepos, failed, exit := 0, 0, 0, 0
	var firstErr *HSError
	for _, tree := range trees {
		t := targets[tree]
		rel := filepath.ToSlash(relTo(root, tree))
		u.Result("%s", u.bold(visible(rel)))
		entry := map[string]any{"repo": rel, "error": nil}
		herr := t.herr
		if herr == nil {
			pos := t.pos
			if t.whole {
				pos = nil
			}
			var data map[string]any
			data, herr = checkRepo(g, t.r, f, format, false, pos, rel)
			for k, v := range data {
				entry[k] = v
				if n, ok := countOf(v); ok {
					totals[k] += n
				}
			}
			fs, _ := data["repeats"].([]Finding)
			if n, _ := countOf(data["repeats_not_shown"]); len(fs)+n > 0 {
				repeats += len(fs) + n
				repeatRepos++
			}
		}
		if herr != nil && herr.Message != "" {
			u.PrintError(herr)
			entry["error"] = map[string]any{"code": herr.Code, "message": u.net(herr.Message, false)}
			failed++
			exit = max(exit, herr.Exit)
			if firstErr == nil {
				firstErr = herr
			}
		}
		repos = append(repos, entry)
	}
	totals["repos"] = len(trees)
	data := map[string]any{"scope": scope, "repos": repos, "totals": totals}
	if len(skipped) > 0 {
		var sk []skippedFile
		for _, s := range skipped {
			sk = append(sk, skippedFile{s, "in no set-up repo"})
		}
		data["skipped_files"] = sk
		totals["skipped_files"] += len(sk)
	}
	summary := []string{plural(len(trees), "repo", "repos") + " checked"}
	if failed > 0 {
		summary = append(summary, plural(failed, "repo", "repos")+" failed")
	}
	switch {
	case repeats > 0:
		u.Result("%s in %s · %s", plural(repeats, "repeat", "repeats"), plural(repeatRepos, "repo", "repos"), strings.Join(summary, " · "))
		return data, &HSError{Exit: 1}, true
	case failed > 0:
		u.Result("No repeats · %s", strings.Join(summary, " · "))
	default:
		u.Out("%s No repeats · %s", u.sym("✓"), strings.Join(summary, " · "))
		return data, nil, true
	}
	if exit == 1 || !u.json {
		return data, &HSError{Exit: exit}, true // printed in its block already
	}
	e := *firstErr
	e.Exit = exit
	return data, &e, true
}

// countOf is a field of one repo's check data as data.totals sums it: a number, or a list's length.
func countOf(v any) (int, bool) {
	switch v := v.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case []Finding:
		return len(v), true
	case []Skipped:
		return len(v), true
	case []Allowed:
		return len(v), true
	case []skippedFile:
		return len(v), true
	}
	return 0, false
}

// checkRepo is scar check in the one repo r: pos are the paths typed, absolute or relative to the
// working folder; prefix, a root's path to r, goes before each file of a github annotation.
func checkRepo(g *Global, r *Repo, f *flags, format string, ci bool, pos []string, prefix string) (map[string]any, *HSError) {
	if f.has("staged") {
		if herr := stagedIndexErr(r.Root); herr != nil {
			return nil, herr
		}
	}
	lessons, err := r.loadLessons()
	if err != nil {
		return nil, lessonErr(err)
	}
	start := time.Now()

	cr := &checkRun{dir: r.Root, allowEnv: map[string]bool{}, commands: true, ci: f.has("ci"), trusted: r.trustedCommands()}
	if cr.ci {
		cr.unreviewed = unreviewedLessons(r, lessons)
	}
	cr.timeout = time.Duration(r.Cfg.Check.TimeoutMS) * time.Millisecond
	if t := f.str("timeout", ""); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil || n <= 0 {
			return nil, usageErr("--timeout needs milliseconds, like 3000", "")
		}
		cr.timeout = time.Duration(n) * time.Millisecond
	}
	allowVar := os.Getenv("SCAR_ALLOW")
	if allowVar != "" && inAgentShell() && !r.Cfg.Guards.AgentAllow {
		// A script the agent wrote can set SCAR_ALLOW where the pre-tool-use hook cannot see it.
		r.logEvent(Event{Type: "refused", Source: "check", Detail: "SCAR_ALLOW in an agent shell"})
		g.ui.Warn("SCAR_ALLOW is ignored in an agent's shell", "Ask the user; they can reply: scar:allow <id> <reason>")
		allowVar = ""
	}
	for _, id := range strings.Split(allowVar, ",") {
		if id = strings.ToUpper(strings.TrimSpace(id)); id != "" {
			cr.allowEnv[id] = true
		}
	}

	scope, scopeWord := "changed", "changed files"
	var files []string
	switch {
	case f.has("staged"):
		scope, scopeWord = "staged", "staged files"
		cr.staged = true
		cr.commands = r.Cfg.Check.PrecommitCommands || ci
		if hasHead(r.Root) {
			files, err = gitNames(r.Root, "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR")
		} else {
			files, err = gitNames(r.Root, "ls-files", "-z")
		}
		if err != nil {
			return nil, gitListErr(err)
		}
		only := map[string]bool{}
		for _, p := range files {
			only[p] = true
		}
		t, err := indexTree(r.Root, only)
		if err != nil {
			return nil, gitListErr(err)
		}
		defer t.Close()
		cr.tree = t
	case f.has("all"):
		scope, scopeWord = "all", "files"
		if files, err = gitNames(r.Root, "ls-files", "-z"); err != nil {
			return nil, gitListErr(err)
		}
	case f.str("base", "") != "":
		ref := f.str("base", "")
		scope, scopeWord = "base", "changed files"
		if _, herr := resolveCommit(r.Root, ref); herr != nil {
			herr.Message = "Cannot find " + visible(ref) + " in this clone"
			if s, _ := git(r.Root, "rev-parse", "--is-shallow-repository"); s == "true" {
				herr.Why = "The checkout is shallow, so Scarcheck cannot work out\nwhich files this change touched."
				herr.Fix = []string{"Set fetch-depth: 0 on actions/checkout, or run scar check --ci --all"}
			}
			return nil, herr
		}
		mb, err := git(r.Root, "merge-base", ref, "HEAD")
		if err != nil {
			why := visible(err.Error())
			if herr := (*HSError)(nil); errors.As(err, &herr) {
				why = herr.Message // the runner's own error, built escaped
			}
			return nil, &HSError{Code: "SC012", Exit: 2, Message: "No merge base with " + visible(ref), Why: why,
				Fix: []string{"git fetch, or run scar check --all"}}
		}
		if files, err = gitNames(r.Root, "diff", "--name-only", "-z", "--diff-filter=ACMR", mb); err != nil {
			return nil, gitListErr(err)
		}
	default:
		if len(pos) > 0 || !hasHead(r.Root) {
			files, err = gitNames(r.Root, "ls-files", "-z")
		} else {
			files, err = gitNames(r.Root, "diff", "--name-only", "-z", "--diff-filter=ACMR", "HEAD")
		}
		if err != nil {
			return nil, gitListErr(err)
		}
		untracked, err := gitNames(r.Root, "ls-files", "-z", "--others", "--exclude-standard")
		if err != nil {
			return nil, gitListErr(err)
		}
		files = append(files, untracked...)
		if len(pos) > 0 {
			scope, scopeWord = "paths", "files"
		}
	}
	if len(pos) > 0 {
		files = underPaths(r.Root, g.dir, files, pos)
	}
	if cr.tree == nil {
		cr.tree = workTree{root: r.Root}
	}
	cr.files = files

	only := map[string]bool{}
	for _, id := range f.list("lesson") {
		l, herr := findLesson(lessons, id, r)
		if herr != nil {
			return nil, herr
		}
		only[l.ID] = true
	}
	stop := func() {}
	if scope == "all" && len(files) > 200 {
		stop = g.ui.Spinner(fmt.Sprintf("Checking %s files against %s lessons", thousands(len(files)), thousands(len(lessons))))
	}
	for _, l := range lessons {
		if len(only) > 0 && !only[l.ID] {
			continue
		}
		if l.State != "verified" && l.State != "stale" {
			continue
		}
		if trig := l.fileTriggers(); scope != "all" && len(trig) > 0 && !anyMatch(trig, files) {
			continue
		}
		cr.run(l)
	}
	herr := cr.finish()
	stop()
	if herr != nil {
		return nil, herr
	}
	if cr.readErr != nil {
		var fe *fileReadErr
		if cr.staged && errors.As(cr.readErr, &fe) && errors.Is(fe.err, errObjectMissing) {
			return nil, stagedMissing(visible(fe.path))
		}
		return nil, internalErr(cr.readErr)
	}
	// In CI, or when the user named the path, a skip is not a clean run.
	// Naming nothing still warns. --allow-skip keeps the warning.
	var skipErr *HSError
	var summaryNotes []string
	if len(cr.skips) > 0 {
		line := skipLine(cr.skips)
		if (ci || len(pos) > 0) && !f.has("allow-skip") {
			skipErr = &HSError{Code: "SC016", Exit: 1, Message: plural(len(cr.skips), "file", "files") + " could not be checked", Why: line,
				Fix: skipFix(cr.skips)}
			summaryNotes = append(summaryNotes, "Failed: "+line)
		} else {
			g.ui.Warn(line, "")
			summaryNotes = append(summaryNotes, line)
		}
	}
	elapsed := time.Since(start)
	if cr.staged {
		for _, fd := range cr.findings {
			r.logEvent(Event{Type: "caught", Lesson: fd.Lesson, Source: "pre-commit", Detail: fd.File})
		}
	}
	for _, a := range cr.allowed {
		if a.Reason == "SCAR_ALLOW" {
			r.logEvent(Event{Type: "allowed", Lesson: a.Lesson, Source: "check", Detail: "SCAR_ALLOW"})
		}
	}

	data := map[string]any{"scope": scope, "lessons_checked": cr.lessonsOK, "files_checked": len(files),
		"duration_ms": elapsed.Milliseconds(), "repeats": nonNil(cr.findings), "skipped": nonNil(append(cr.skipped, cr.cantRun...)),
		"allowed": nonNil(cr.allowed), "skipped_files": nonNil(cr.skips), "repeats_not_shown": cr.notShown,
		"allowed_not_shown": cr.allowedCap.notShown, "skipped_not_shown": cr.skippedCap.notShown}

	for _, s := range cr.untrusted {
		fix := "Read it, then run it once: scar lessons verify " + s.Lesson
		if ci {
			fix = "Review the lesson in a pull request and commit it: --ci runs only lessons committed at HEAD"
		}
		g.ui.Warn(s.Lesson+" has a command check this machine has not run before, so it was skipped", "Command: "+visibleSource(s.Reason)+"\n"+fix)
	}
	data["untrusted"] = nonNil(cr.untrusted)

	// Annotations go with text output only; --format json keeps stdout one JSON document.
	github := format == "github" || (format == "text" && !g.ui.json && ci && os.Getenv("GITHUB_ACTIONS") == "true")
	if github {
		for _, fd := range cr.findings {
			if prefix != "" && fd.File != "" {
				fd.File = path.Join(prefix, fd.File) // at a root, the file as the root names it
			}
			fmt.Fprintln(g.ui.out, annotation(fd))
		}
	}
	if format != "github" {
		printFindings(g.ui, cr.findings)
		if cr.notShown > 0 {
			g.ui.Result("%s", notShownLine(cr.notShown))
		}
	}

	var herr2 *HSError
	if len(cr.cantRun) > 0 {
		c := cr.cantRun[0]
		e := &HSError{Code: "SC015", Exit: 1, Message: c.Lesson + " could not run its " + c.Check + " check",
			Why: visibleSource(strings.TrimPrefix(c.Reason, errCantRun.Error()+": ")),
			Fix: []string{"Install the tool or raise check.timeout_ms in .scarcheck/config.toml"}}
		if ci && !f.has("allow-skip") {
			e.Why += "\nIn CI a check that cannot run counts as a failure."
			e.Fix = append(e.Fix, "or allow skips: --allow-skip")
			herr2 = e
			summaryNotes = append(summaryNotes, "Failed: "+e.Message)
		} else {
			g.ui.Warn(e.Message, e.Why)
			summaryNotes = append(summaryNotes, e.Message)
		}
	}
	if cr.notShown > 0 {
		summaryNotes = append(summaryNotes, notShownLine(cr.notShown))
	}
	missed := uncheckedInputs(r.Root, g.dir, files, pos)
	if missed != nil {
		summaryNotes = append(summaryNotes, missed.Message)
		if missed.Why != "" {
			summaryNotes = append(summaryNotes, missed.Why)
		}
	}
	if ci {
		writeStepSummary(cr.findings, stats0(cr, files, scopeWord, start), summaryNotes...)
	}
	stats := stats0(cr, files, scopeWord, start)
	repeats := len(cr.findings) + cr.notShown // the result line counts the ones not shown too
	if repeats > 0 {
		nfiles := map[string]bool{}
		grep := false
		for _, fd := range cr.findings {
			nfiles[fd.File] = true
			grep = grep || fd.Check == "grep"
		}
		where := " in " + plural(len(nfiles), "file", "files")
		if cr.staged && os.Getenv("GIT_INDEX_FILE") != "" {
			where = " · commit stopped" // running inside git commit
		}
		g.ui.Result("%s%s · %s", plural(repeats, "repeat", "repeats"), where, stats)
		if grep && os.Getenv("GIT_INDEX_FILE") != "" {
			id, file := firstGrep(cr.findings)
			g.ui.Hint("Fix it and commit again, or allow this line: %s", allowHintText(id, file))
		} else if grep {
			id, file := firstGrep(cr.findings)
			g.ui.Hint("Meant it? Put %s on the line above", allowHintText(id, file))
		}
	}
	if herr2 != nil {
		if skipErr != nil {
			g.ui.Warn(skipErr.Why, "") // one error: the check that could not run comes first
		}
		return data, herr2
	}
	if skipErr != nil {
		return data, skipErr
	}
	if missed != nil && repeats > 0 {
		g.ui.Warn(missed.Message, missed.Why)
	}
	if repeats > 0 {
		return data, &HSError{Exit: 1, Code: "", Message: ""}
	}
	if missed != nil {
		return data, missed
	}
	if !g.ui.quiet {
		g.ui.Out("%s No repeats · %s", g.ui.sym("✓"), stats)
	}
	return data, nil
}

func stats0(cr *checkRun, files []string, scopeWord string, start time.Time) string {
	return fmt.Sprintf("%s · %s · %s", plural(cr.lessonsOK, "lesson", "lessons"), plural(len(files), strings.TrimSuffix(scopeWord, "s"), scopeWord), ms(time.Since(start)))
}

// stagedMissing is SC012 for scar check --staged: an object a staged file needs is not in this clone,
// as fillMissing is for a replay. path is escaped.
func stagedMissing(path string) *HSError {
	return &HSError{Code: "SC012", Exit: 2, Message: "A staged file is not in this clone: " + path,
		Why: "scar check --staged reads staged files from git's objects, and one this file needs is missing\n(a damaged clone or index).",
		Fix: []string{"Stage the file again with git add, or re-clone the repo from a source you trust"}}
}

// gitListErr is a failed listing call of scar check. git's exit 128 is its fatal error about the
// repo (a damaged index, a tree it cannot read), so it is SC002 with git's message, not a crash.
func gitListErr(err error) *HSError {
	if exitCode(err) != 128 {
		return internalErr(err)
	}
	var ee *exec.ExitError
	errors.As(err, &ee)
	_, msg, _ := strings.Cut(err.Error(), ee.Error()+": ")
	if strings.Contains(msg, "index") {
		return &HSError{Code: "SC002", Exit: 3, Message: "git cannot read this repo's index", Why: "git says: " + visible(msg),
			Fix: []string{"Delete the index (.git/index in a plain clone), then run git reset: your files stay, staged changes become unstaged"}}
	}
	return &HSError{Code: "SC002", Exit: 3, Message: "git cannot list this repo's files", Why: "git says: " + visible(msg),
		Fix: []string{"Run git fsck to find what is damaged, or re-clone the repo from a source you trust"}}
}

// mdEscape keeps text from the repo (a file name, a rule) plain in the step summary's markdown:
// no link, image, HTML, emphasis, math or table cell of its own, and one line.
var mdEscape = strings.NewReplacer("\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "~", "\\~", "[", "\\[", "]", "\\]",
	"<", "\\<", ">", "\\>", "&", "\\&", "|", "\\|", "$", "\\$", "!", "\\!", "@", "\\@", "\n", " ", "\r", " ")

// writeStepSummary appends a table to $GITHUB_STEP_SUMMARY when GitHub Actions provides one,
// unless a memory stop came first. notes follow it, one line each: the skip line and a check that
// could not run, so a job they failed does not read as a clean one.
func writeStepSummary(fs []Finding, stats string, notes ...string) {
	p := os.Getenv("GITHUB_STEP_SUMMARY")
	if p == "" || memoryStopped() != nil {
		return
	}
	var b strings.Builder
	b.WriteString("### Scarcheck\n\n")
	if len(fs) == 0 {
		b.WriteString("No repeats · " + stats + "\n")
	} else {
		fmt.Fprintf(&b, "%s · %s\n\n| Lesson | Where | Rule |\n|---|---|---|\n", plural(len(fs), "repeat", "repeats"), stats)
		for _, f := range fs {
			where := f.File
			if f.Line > 0 {
				where += ":" + strconv.Itoa(f.Line)
			}
			fmt.Fprintf(&b, "| %s | %s | %s |\n", mdEscape.Replace(f.Lesson), mdEscape.Replace(where), mdEscape.Replace(f.Rule))
		}
	}
	for _, n := range notes {
		b.WriteString("\n" + mdEscape.Replace(n) + "\n")
	}
	appendOutside(p, []byte(b.String())) // a FIFO, a link or a folder there gets nothing
}

// skipCauses name a skip's reason in the skip line; any other reason drops its leading "is ".
var skipCauses = map[string]string{reasonNotRegular: "not a regular file", reasonAbsLink: "an absolute link",
	reasonLeaves: "a link out of the repo", reasonBadLink: "a link scar cannot read", reasonGit: "into the repo's git folder",
	reasonHS: "a link into .scarcheck", reasonTooMany: "too many parts or links"}

// pathSkips are the reasons a check counts a file only because a lesson's paths name it.
var pathSkips = []string{reasonBinary, reasonInHS, reasonHS}

// skipFix is SC016's Fix for skips: one line for the files the layer refused or found too big, one
// for the files a lesson's paths name.
func skipFix(skips []skippedFile) []string {
	var fix []string
	named := func(s skippedFile) bool { return slices.Contains(pathSkips, s.Reason) }
	if slices.ContainsFunc(skips, func(s skippedFile) bool { return !named(s) }) {
		fix = append(fix, "Make them regular files inside the repo, or allow skips: --allow-skip")
	}
	if slices.ContainsFunc(skips, named) {
		fix = append(fix, "Narrow the paths of the lessons that name them, or allow skips: --allow-skip")
	}
	return fix
}

func skipCause(reason string) string {
	if c, ok := skipCauses[reason]; ok {
		return c
	}
	return strings.TrimPrefix(reason, "is ")
}

// skipLine is the one line for the files a check skipped: how many, their causes, and the first 5.
func skipLine(skips []skippedFile) string {
	var causes, names []string
	for _, s := range skips {
		if c := skipCause(s.Reason); !slices.Contains(causes, c) {
			causes = append(causes, c)
		}
		if len(names) < 5 {
			names = append(names, visible(s.Path))
		}
	}
	line := plural(len(skips), "file", "files") + " skipped (" + strings.Join(causes, ", ") + "): " + strings.Join(names, ", ")
	if len(skips) > 5 {
		line += fmt.Sprintf(" and %d more", len(skips)-5)
	}
	return line
}

// warnSkippedFile is scar learn's and scar lessons verify's line for a file a replay's check did not read.
func warnSkippedFile(u *UI, s skippedFile) {
	why := "Scarcheck reads only regular files inside the repo, links followed inside it; this one was skipped."
	switch {
	case strings.HasPrefix(s.Reason, "is over "):
		why = "Scarcheck reads files up to " + sizeText(gitOutCap) + "; a bigger one is skipped, like a binary file."
	case s.Reason == reasonBinary:
		why = "Scarcheck checks text files only; this one holds a NUL byte, and the lesson's paths name it."
	case s.Reason == reasonInHS:
		why = "Scarcheck does not check files in .scarcheck; the lesson's paths name this one."
	}
	u.Warn(visible(s.Path)+" was not checked: it "+visible(s.Reason), why)
}

// warnTrust says when a trust record could not be written, so the next check's
// "has not run before" is not a surprise.
func warnTrust(u *UI, id string, err error) {
	if err == nil {
		return
	}
	fix := "Then run scar lessons verify " + id
	var fr *fileRefused
	if errors.As(err, &fr) && fr.Reason == reasonHSLink {
		// Rel is the part that is the link (.scarcheck/state), not the file asked for: deleting
		// that file would delete the link's target.
		fix = "Delete the link " + visible(fr.Rel) + ", then run scar lessons verify " + id
	}
	u.Warn("This machine could not record that you trust the command", visible(err.Error())+"\n"+fix)
}

// unreviewedLessons lists lesson files that are untracked, ignored or differ from HEAD.
// If git cannot tell, every lesson of ls, the ones the check loaded, counts as unreviewed: so
// does every lesson of a borrowed home, whose files are not in this work tree's git.
func unreviewedLessons(r *Repo, ls []*Lesson) map[string]bool {
	m := map[string]bool{}
	if r.home() != r.Root {
		for _, l := range ls {
			m[l.Path] = true
		}
		return m
	}
	// --ignored too: a repo that keeps lessons out of git (scar init --local) has them only as
	// ignored files, and git status lists those only with it ("!! path").
	out, err := git(r.Root, "status", "--porcelain", "-z", "--untracked-files=all", "--ignored", "--no-renames", "--", ".scarcheck/lessons")
	if err != nil || !hasHead(r.Root) {
		for _, l := range ls {
			m[l.Path] = true
		}
		return m
	}
	for _, e := range zsplit(out) {
		if len(e) > 3 {
			m[filepath.Join(r.Root, e[3:])] = true
		}
	}
	return m
}

// --- trust on first use for command checks: .scarcheck/state/trusted.jsonl, local only ---

// commandHash is keyed by this user's allow key: a trusted.jsonl from git, or a line an
// agent appended without the key, trusts nothing. "" (no key) trusts nothing either.
func commandHash(cmd string) string {
	key := allowKey()
	if key == nil {
		return ""
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(cmd))
	return hex.EncodeToString(m.Sum(nil))
}

type trustRecord struct {
	SHA256 string `json:"sha256"`
}

func (r *Repo) trustedCommands() map[string]bool {
	m := map[string]bool{}
	readJSONL(r, ".scarcheck/state/trusted.jsonl", func(t trustRecord) {
		if t.SHA256 != "" {
			m[t.SHA256] = true
		}
	})
	return m
}

// trust records the command checks among checks as seen and run by this user.
func (r *Repo) trust(checks []Check) error {
	have := r.trustedCommands()
	for _, c := range checks {
		if h := commandHash(c.Command); c.Kind() == "command" && h != "" && !have[h] {
			if err := appendJSONL(r, ".scarcheck/state/trusted.jsonl", trustRecord{h}); err != nil {
				return err
			}
			have[h] = true
		}
	}
	return nil
}

func firstGrep(fs []Finding) (id, file string) {
	for _, f := range fs {
		if f.Check == "grep" {
			return f.Lesson, f.File
		}
	}
	return "", ""
}

// allowMark is the comment syntax of the file's language, or "" when the format has
// no comments and a line cannot waive a finding. // is not a YAML, JSON, CSS or Dockerfile comment.
// ext is taken from the last path part so this stays out of path/filepath (the file scan).
func allowMark(path string) string {
	base := path
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		base = path[i+1:]
	}
	low := strings.ToLower(base)
	switch {
	case low == "dockerfile" || low == "containerfile" || strings.HasPrefix(low, "dockerfile."):
		return "#"
	}
	switch strings.ToLower(fileExt(path)) {
	case ".py", ".yaml", ".yml", ".toml", ".sh", ".rb", ".pl", ".r":
		return "#"
	case ".sql", ".lua":
		return "--"
	case ".html", ".xml", ".md", ".svg":
		return "<!--"
	case ".css":
		return "/*"
	case ".json":
		return ""
	default:
		return "//"
	}
}

// fileExt is the last path part's extension, including the dot. A leading dot on the name is not one.
func fileExt(path string) string {
	base := path
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		base = path[i+1:]
	}
	if i := strings.LastIndex(base, "."); i > 0 {
		return base[i:]
	}
	return ""
}

func allowHintText(id, file string) string {
	mark := allowMark(file)
	if mark == "" {
		return "no inline waiver: " + file + " has no comments"
	}
	s := mark + " scar:allow " + id + " <reason>"
	switch mark {
	case "<!--":
		s += " -->"
	case "/*":
		s += " */"
	}
	return s
}

// uncheckedInputs fails when a path the user named was not checked. An empty
// selection (no paths named) is not one of these. The reason is specific:
// ignored by git, does not exist, outside this repo, or not in this check.
func uncheckedInputs(root, cwd string, files, paths []string) *HSError {
	var ignored, missing, outside, other []string
	for _, p := range paths {
		abs := namedPath(cwd, p)
		rel := strings.TrimSuffix(filepath.ToSlash(relTo(root, abs)), "/")
		hit := false
		for _, f := range files {
			if rel == "." || f == rel || strings.HasPrefix(f, rel+"/") {
				hit = true
				break
			}
		}
		if hit {
			continue
		}
		switch {
		case pathOutside(root, abs):
			outside = append(outside, p)
		case gitIgnored(root, rel):
			ignored = append(ignored, p)
		default:
			if _, err := statOutside(abs); errors.Is(err, os.ErrNotExist) {
				missing = append(missing, p)
			} else {
				other = append(other, p)
			}
		}
	}
	var notes []string
	add := func(why string, ps []string) {
		if len(ps) > 0 {
			notes = append(notes, why+", not checked: "+visible(strings.Join(ps, ", ")))
		}
	}
	add("ignored by git", ignored)
	add("does not exist", missing)
	add("outside this repo", outside)
	add("not in this check", other)
	if len(notes) == 0 {
		return nil
	}
	why := ""
	if len(notes) > 1 {
		why = strings.Join(notes[1:], "\n")
	}
	return &HSError{Exit: 1, Message: notes[0], Why: why}
}

func pathOutside(root, abs string) bool {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return true
	}
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func gitIgnored(root, rel string) bool {
	if rel == "" || rel == "." {
		return false
	}
	_, err := git(root, "check-ignore", "-q", "--", rel)
	return err == nil
}

func anyMatch(globs, files []string) bool {
	for _, f := range files {
		if matchAny(globs, f) {
			return true
		}
	}
	return false
}

// namedPath is a path the user named, made absolute from cwd, with the links in its folders
// resolved the way the repo root is (macOS /var is /private/var). The last part is kept as named,
// so a link there is still judged as a link.
func namedPath(cwd, p string) string {
	abs := p
	if !filepath.IsAbs(p) {
		abs = filepath.Join(cwd, p)
	}
	if base := filepath.Base(abs); base != "." && base != ".." && base != "/" {
		return filepath.Join(realPath(filepath.Dir(abs)), base)
	}
	return realPath(abs)
}

// underPaths keeps files inside the given paths (relative to where scar was started).
func underPaths(root, cwd string, files, paths []string) []string {
	var prefixes []string
	for _, p := range paths {
		abs := namedPath(cwd, p)
		rel := filepath.ToSlash(relTo(root, abs))
		prefixes = append(prefixes, strings.TrimSuffix(rel, "/"))
	}
	var out []string
	for _, f := range files {
		for _, p := range prefixes {
			if p == "." || f == p || strings.HasPrefix(f, p+"/") {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func annotation(fd Finding) string {
	esc := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")
	escProp := strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C")
	props := []string{}
	if fd.File != "" {
		props = append(props, "file="+escProp.Replace(fd.File))
	}
	if fd.Line > 0 {
		props = append(props, fmt.Sprintf("line=%d", fd.Line))
	}
	if fd.Column > 0 {
		props = append(props, fmt.Sprintf("col=%d,endColumn=%d", fd.Column, fd.EndColumn))
	}
	props = append(props, "title="+escProp.Replace("Scarcheck "+fd.Lesson))
	msg := fd.Rule
	if fd.Fix != "" {
		msg += " Fix: " + fd.Fix
	}
	return "::error " + strings.Join(props, ",") + "::" + esc.Replace(msg)
}

// printFindings writes repeats grouped by lesson, on stdout.
func printFindings(u *UI, fs []Finding) {
	var order []string
	by := map[string][]Finding{}
	for _, f := range fs {
		if _, ok := by[f.Lesson]; !ok {
			order = append(order, f.Lesson)
		}
		by[f.Lesson] = append(by[f.Lesson], f)
	}
	// File names, source lines and lesson text come from the repo: shown with escapes.
	for _, id := range order {
		group := by[id]
		u.Result("%s %s  %s", u.sym("✗"), u.bold(visible(id)), visibleSource(group[0].Rule))
		for _, f := range group {
			if f.Line > 0 {
				loc := fmt.Sprintf("%s:%d", visible(f.File), f.Line)
				if f.Column > 0 {
					loc += fmt.Sprintf(":%d", f.Column)
				}
				u.Result("  %s", loc)
			}
			if f.Message != "" {
				u.Result("  %s", visible(f.Message))
			}
			for k, src := range f.frame {
				if src == "\x00" {
					continue
				}
				n := f.Line - 1 + k
				// A CRLF file's \r and the BOM that starts a file are not shown.
				ln := strings.TrimSuffix(src, "\r")
				cut := 0
				if n == 1 && strings.HasPrefix(ln, "\ufeff") {
					ln, cut = ln[len("\ufeff"):], len("\ufeff")
				}
				u.Result("  %5d │ %s", n, visibleSource(ln))
				if k == 1 {
					// The caret sits under the match as shown, escapes included.
					from := min(max(byteAt(src, f.Column-1)-cut, 0), len(ln))
					to := min(max(byteAt(src, f.EndColumn-1)-cut, from), len(ln))
					pad := utf8.RuneCountInString(visibleSource(ln[:from]))
					width := utf8.RuneCountInString(visibleSource(ln[from:to]))
					u.Result("        │ %s%s", strings.Repeat(" ", pad), u.paint(roleFail, strings.Repeat("^", max(1, width))))
				}
			}
		}
		if group[0].Fix != "" {
			u.Result("  %s   %s", u.dim("fix"), u.code(visibleSource(group[0].Fix)))
		}
		u.Result("")
	}
}

// byteAt is the byte offset of character n in s, a byte that is not UTF-8 counted as one
// character, as grepFile counts columns.
func byteAt(s string, n int) int {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return i
}

// inAgentShell is true under an agent's shell tool: Claude Code sets CLAUDE_CODE_CHILD_SESSION=1
// (not in IDE terminals, so a person there keeps SCAR_ALLOW) and Codex sets CODEX_THREAD_ID. A
// script can clear those, so it is also true when a parent process is an agent (section 10 of
// docs/specs/workspace.md); a process the agent detaches from itself has none (Accepted limits).
func inAgentShell() bool {
	if os.Getenv("CLAUDE_CODE_CHILD_SESSION") == "1" || os.Getenv("CODEX_THREAD_ID") != "" {
		return true
	}
	switch {
	case agentParentSeam != nil:
		_, ok := agentParentSeam()
		return ok
	case scartestBuild:
		return false
	}
	_, ok := agentParent(0)
	return ok
}

// agentParentSeam, when a test sets it, stands in for the walk from scar's parent. A test build
// that leaves it nil walks nothing, so no test depends on the agent that runs it.
var agentParentSeam func() (who string, ok bool)

// The parent walk's limit, and the name a step it cannot read gets: such a step counts as an agent.
const (
	maxParentSteps = 64
	unreadableStep = "a process Scarcheck cannot read"
)

// statParent reads the short name and parent of a Linux /proc/<pid>/stat,
// "<pid> (<comm>) <state> <ppid> ...", where comm may hold blanks and parentheses. ok false: the
// step cannot be read, or its parent is 0.
func statParent(s string) (name string, ppid int, ok bool) {
	i, j := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if i < 0 || j < i {
		return "", 0, false
	}
	name, f := s[i+1:j], strings.Fields(s[j+1:])
	if len(f) < 2 || name == "" {
		return "", 0, false
	}
	// A parent 0 is outside the pid namespace (docker exec), where an agent may hide: fail closed.
	if ppid, err := strconv.Atoi(f[1]); err == nil && ppid > 0 {
		return name, ppid, true
	}
	return "", 0, false
}

// agentProcess: a process with this short name, executable path and arguments is an agent's.
// The Claude Code CLI's native install runs ~/.local/share/claude/versions/<version>, whose short
// name is the version, started through the link ~/.local/bin/claude: macOS then gives the link's
// path, and argv[0] is claude, both judged as text (the link is not followed). The npm install
// runs node with the package's script as an argument.
func agentProcess(name, exe string, args []string) bool {
	switch name {
	case "claude", "Claude", "codex":
		return true
	}
	parts := strings.Split(exe, "/")
	if parts[len(parts)-1] == "claude" || len(args) > 0 && args[0][strings.LastIndexByte(args[0], '/')+1:] == "claude" {
		return true
	}
	for i, p := range parts {
		if p == "Claude.app" || p == "claude" && i+1 < len(parts) && parts[i+1] == "versions" {
			return true
		}
	}
	for _, a := range args {
		parts := strings.Split(a, "/")
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == "@anthropic-ai" && parts[i+1] == "claude-code" {
				return true
			}
		}
	}
	return false
}
