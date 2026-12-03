package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type target struct {
	name, file string
	whole      bool   // Scarcheck owns the whole file
	header     string // written above the block in whole files
	old        string // the file's name before the rename to Scarcheck: read when file is missing, removed after the write
}

var allTargets = []target{
	{name: "claude-code", file: "CLAUDE.md"},
	{name: "codex", file: "AGENTS.md"},
	{name: "cursor", file: ".cursor/rules/scarcheck.mdc", old: ".cursor/rules/scarline.mdc", whole: true,
		header: "---\ndescription: Scarcheck lessons for this repo. Managed by scar compile.\nalwaysApply: true\n---\n"},
	{name: "cline", file: ".clinerules/scarcheck.md", old: ".clinerules/scarline.md", whole: true},
	{name: "copilot", file: ".github/copilot-instructions.md"},
}

var targetNames = []string{"claude-code", "codex", "cursor", "cline", "copilot"}

func targetByName(n string) (target, bool) {
	for _, t := range allTargets {
		if t.name == n {
			return t, true
		}
	}
	return target{}, false
}

// workspaceOf is r's workspace (section 8 of docs/specs/workspace.md): the git work tree that holds
// r's home, from step 1 run on the folder above Home, so for a worktree the folder above its main
// checkout. "" when the home is in no other work tree.
func workspaceOf(r *Repo) (string, error) {
	h, err := findHome(filepath.Dir(r.home()))
	return h.tree, err
}

// workspaceBlock is r's workspace and the name of r's block in the workspace's rules files: the
// home's path there, with forward slashes. Both are "" when r has no workspace. It starts no git
// process, so a hook can ask which block is r's.
func workspaceBlock(r *Repo) (w, block string, err error) {
	w, err = workspaceOf(r)
	if w == "" {
		return "", "", err
	}
	return w, filepath.ToSlash(relTo(w, realPath(r.home()))), err
}

// compileDest is where a compile writes (section 8 of docs/specs/workspace.md): the repo's own
// rules files, or, for a local-only repo in a workspace, the workspace's, in a block named by the
// repo's path there.
type compileDest struct {
	top   string   // the folder the targets' files are under
	block string   // the block's name; "" for the repo's own, unnamed block
	d     *repoDir // top's layer
}

// compileDestOf decides where r compiles the targets named. Only a repo whose config git ignores
// writes into its workspace, so a cloned repo someone else controls cannot write into the
// workspace's files. With no targets nothing is written, so no block needs a name.
func compileDestOf(r *Repo, targets []string) (compileDest, *HSError) {
	var w, block string
	var werr error
	if len(targets) > 0 {
		w, block, werr = workspaceBlock(r)
	}
	if w != "" || werr != nil {
		local, herr := localOnly(r)
		if herr != nil {
			return compileDest{}, herr
		}
		if local {
			if werr != nil {
				return compileDest{}, refusalErr("SC030", "", werr)
			}
			if !blockNameOK(block) {
				return compileDest{}, &HSError{Code: "SC001", Exit: 2, Message: "The repo's path cannot name a block: " + visible(block),
					Why: "A block name holds only ASCII letters, digits, ., _, - and /, and no --.",
					Fix: []string{"Set compile.targets = [] or move the repo"}}
			}
			d, err := rootFiles(w)
			if err != nil {
				return compileDest{}, refusalErr("SC020", "", err)
			}
			return compileDest{top: w, block: block, d: d}, nil
		}
	}
	d, err := r.files()
	if err != nil {
		return compileDest{}, refusalErr("SC020", "", err)
	}
	return compileDest{top: r.Root, d: d}, nil
}

// localOnly: git ignores the home's config.toml in the home's own work tree and tracks no file
// under .scarcheck/, the rule scar init --local uses. git never counts a tracked file as ignored, so
// a repo that shares its config, or will once it is committed, is not; nor is one that ignores its
// config but commits lessons, whose publisher's lesson text would reach the workspace's files.
func localOnly(r *Repo) (bool, *HSError) {
	_, err := runGit(r.home(), "check-ignore", "-q", "--", ".scarcheck/config.toml")
	switch {
	case exitCode(err) == 1:
		return false, nil
	case err != nil:
		return false, gitHSError(err)
	}
	tracked, err := trackedHome(r.home())
	if err != nil {
		return false, gitHSError(err)
	}
	return tracked == "", nil
}

// trackedHome is the first path git tracks under .scarcheck/ in the work tree at dir, "" for none.
// It reads the index listing, since a pathspec is literal and so matches case, and counts any first
// part a disk could open as .scarcheck (likeName): .SCARCHECK/lessons/L-001.md is read as
// .scarcheck/lessons/L-001.md where the disk ignores case. The listing is streamed and stops at the
// first such path, so no index is held whole.
func trackedHome(dir string) (string, error) {
	found := ""
	errFound := errors.New("found")
	err := gitEach(dir, func(rec []byte, cut bool) error {
		if first, _, _ := bytes.Cut(rec, []byte{'/'}); likeName(string(first), ".scarcheck") {
			found = string(rec)
			return errFound
		}
		return nil
	}, "ls-files", "-z")
	if err != nil && !errors.Is(err, errFound) {
		return "", err
	}
	return found, nil
}

var blockNameRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// blockNameOK: name can stand in a marker line. "--" would end the HTML comment the marker is.
func blockNameOK(name string) bool {
	return blockNameRe.MatchString(name) && !strings.Contains(name, "--") && !strings.HasPrefix(name, "/") &&
		!slices.Contains(strings.Split(name, "/"), "..") && name != "."
}

// target is the target named n as compile writes it under dest's folder.
func (dest compileDest) target(n string) (target, *HSError) {
	t, ok := targetByName(n)
	if !ok {
		return t, unknownTarget(n)
	}
	if t.name == "cline" {
		st, err := dest.d.statIn(".clinerules", inRepoLinks)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return t, refusalErr("SC020", dest.shown(".clinerules"), err)
		}
		if err == nil && !st.IsDir() {
			t = target{name: "cline", file: ".clinerules"} // the older single-file form: add a block to it
		}
	}
	return t, nil
}

// shown is how compile names a target's file: relative to the repo, or by its full path in a
// workspace, so a write there is never a surprise. It is the raw name; print sites escape it.
func (dest compileDest) shown(file string) string {
	if dest.block == "" {
		return file
	}
	return tilde(filepath.Join(dest.top, file))
}

// rulesFile is one compile target's file, as scar compile writes it.
type rulesFile struct {
	Target string // the target's name, as compile.targets names it
	Path   string // the file's full path: in the workspace for a local-only repo that has one
	Block  string // the block's name in it; "" for the repo's own block
}

// rulesFiles names the file each of r's compile targets writes, the way scar compile decides it.
// scar hooks status reads the targets through it.
func rulesFiles(r *Repo) ([]rulesFile, *HSError) {
	dest, herr := compileDestOf(r, r.Cfg.Compile.Targets)
	if herr != nil {
		return nil, herr
	}
	var out []rulesFile
	for _, n := range r.Cfg.Compile.Targets {
		t, herr := dest.target(n)
		if herr != nil {
			return nil, herr
		}
		out = append(out, rulesFile{Target: n, Path: filepath.Join(dest.top, t.file), Block: dest.block})
	}
	return out, nil
}

var (
	startRe   = regexp.MustCompile(`(?m)^<!-- scarcheck:start v1 sha=([0-9a-f]{12}) -->\n`)
	anyMark   = regexp.MustCompile(`(?m)^<!-- scarcheck:(start|end)\b.*$`)
	startLine = regexp.MustCompile(`(?m)^<!-- scarcheck:start\b.*$`)
	endMark   = "<!-- scarcheck:end -->"
	lineID    = regexp.MustCompile(`(?m)^- \*\*(L-\d+)\*\* (.*)$`)

	// A line is a marker only when the whole line is exactly one; a workspace block's name its repo.
	plainStartRe = regexp.MustCompile(`^<!-- scarcheck:start v1 sha=([0-9a-f]{12}) -->$`)
	namedStartRe = regexp.MustCompile(`^<!-- scarcheck:start v1 sha=([0-9a-f]{12}) repo=([A-Za-z0-9._/-]+) -->$`)
	namedEndRe   = regexp.MustCompile(`^<!-- scarcheck:end repo=([A-Za-z0-9._/-]+) -->$`)
)

func namedStart(sha, name string) string {
	return "<!-- scarcheck:start v1 sha=" + sha + " repo=" + name + " -->"
}
func namedEnd(name string) string { return "<!-- scarcheck:end repo=" + name + " -->" }

// markLine is a line that starts like a marker: from and to are its bytes without the newline.
type markLine struct {
	from, to int
	exact    bool   // the whole line is a marker; false for one that only looks like one
	open     bool   // a start marker
	name     string // the block's name; "" for a repo's own block
	sha      string
}

// markLines lists the lines of s that start like a marker. A start counts only with a newline
// after it, as startRe reads it.
func markLines(s string) []markLine {
	var out []markLine
	for at := 0; at < len(s); {
		to, next := len(s), len(s)
		if i := strings.IndexByte(s[at:], '\n'); i >= 0 {
			to, next = at+i, at+i+1
		}
		ln, nl := s[at:to], to < len(s)
		if anyMark.MatchString(ln) {
			k := markLine{from: at, to: to}
			if m := plainStartRe.FindStringSubmatch(ln); m != nil && nl {
				k.exact, k.open, k.sha = true, true, m[1]
			} else if m := namedStartRe.FindStringSubmatch(ln); m != nil && nl {
				k.exact, k.open, k.sha, k.name = true, true, m[1], m[2]
			} else if ln == endMark {
				k.exact = true
			} else if m := namedEndRe.FindStringSubmatch(ln); m != nil {
				k.exact, k.name = true, m[1]
			}
			out = append(out, k)
		}
		at = next
	}
	return out
}

// holdsBlock: the rules file text holds a start marker of the block named name ("" a repo's own
// block), exactly as compile writes it.
func holdsBlock(text, name string) bool {
	for _, k := range markLines(strings.ReplaceAll(text, "\r\n", "\n")) {
		if k.exact && k.open && k.name == name {
			return true
		}
	}
	return false
}

// blockMask is a rules file as one block's compile reads it: every other block, from its start
// marker to its end, and every lone marker of another block stands as one token line, so splice
// and forceSplice see only this block and the text around it. A named block's own markers are
// written in the unnamed form splice reads, and a line that only looks like a marker is hidden
// too: it is the unnamed block's, as it was before named blocks.
type blockMask struct {
	text string
	name string
	toks []string // in file order
	orig []string // what each token stands for
}

func maskBlocks(old, name, inner string) blockMask {
	m := blockMask{name: name}
	pre := "\x00hs"
	for strings.Contains(old, pre) || strings.Contains(inner, pre) {
		pre += "\x00"
	}
	var b strings.Builder
	at := 0
	put := func(from, to int, with string) {
		b.WriteString(old[at:from])
		b.WriteString(with)
		at = to
	}
	hide := func(from, to int) {
		tok := pre + ":" + strconv.Itoa(len(m.toks)) + "\x00"
		m.toks, m.orig = append(m.toks, tok), append(m.orig, old[from:to])
		put(from, to, tok)
	}
	ks := markLines(old)
	for i := 0; i < len(ks); i++ {
		k := ks[i]
		switch {
		case k.exact && k.name == name:
			switch {
			case name == "":
			case k.open:
				put(k.from, k.to, "<!-- scarcheck:start v1 sha="+k.sha+" -->")
			default:
				put(k.from, k.to, endMark)
			}
		case k.exact && k.open:
			end := k.to
			for j := i + 1; j < len(ks); j++ {
				if e := ks[j]; e.exact && !e.open && e.name == k.name {
					end, i = e.to, j
					break
				}
			}
			hide(k.from, end)
		case k.exact || name != "":
			hide(k.from, k.to)
		}
	}
	b.WriteString(old[at:])
	m.text = b.String()
	return m
}

// unmask is s with this block's markers named again and every token back to its text. Every
// unnamed marker left in a named block's masked text is that block's own.
func (m blockMask) unmask(s string) string {
	if m.name != "" {
		var b strings.Builder
		for _, ln := range strings.SplitAfter(s, "\n") {
			body := strings.TrimSuffix(ln, "\n")
			if sm := plainStartRe.FindStringSubmatch(body); sm != nil {
				ln = namedStart(sm[1], m.name) + ln[len(body):]
			} else if body == endMark {
				ln = namedEnd(m.name) + ln[len(body):]
			}
			b.WriteString(ln)
		}
		s = b.String()
	}
	for i, tok := range m.toks {
		s = strings.Replace(s, tok, m.orig[i], 1)
	}
	return s
}

// onlyOthers: s holds other blocks and nothing else but blank space.
func (m blockMask) onlyOthers(s string) bool {
	n := 0
	for _, tok := range m.toks {
		if strings.Contains(s, tok) {
			n++
			s = strings.Replace(s, tok, "", 1)
		}
	}
	return n > 0 && strings.TrimSpace(s) == ""
}

// others is the other blocks of s, each followed by a blank line, for a whole file --force rewrites.
func (m blockMask) others(s string) string {
	var b strings.Builder
	for _, tok := range m.toks {
		if strings.Contains(s, tok) {
			b.WriteString(tok + "\n\n")
		}
	}
	return b.String()
}

func blockSHA(inner string) string {
	h := sha256.Sum256([]byte(inner))
	return hex.EncodeToString(h[:])[:12]
}

// renderInner is the text between the markers.
func renderInner(repo string, ls []*Lesson) string {
	var b strings.Builder
	b.WriteString("<!-- Managed by scar compile. Edit .scarcheck/lessons/, not this block. -->\n")
	b.WriteString("## Scarcheck lessons\n\n")
	b.WriteString("Verified lessons for " + oneLine(repo) + ". Each one has a check that runs in pre-commit and CI.\n\n")
	for _, l := range ls {
		b.WriteString(lessonLine(l) + "\n")
	}
	return b.String()
}

// renderNamed is the text between a workspace block's markers. It names the repo by its path in
// the workspace only: the config's repo value is not written there.
func renderNamed(name string, ls []*Lesson) string {
	var b strings.Builder
	b.WriteString("Scarcheck lessons for " + name + "/. Their paths are inside that folder.\n")
	b.WriteString("<!-- Managed by scar compile. Edit " + name + "/.scarcheck/lessons/, not this block. -->\n")
	b.WriteString("Each one has a check that runs in pre-commit and CI.\n\n")
	for _, l := range ls {
		b.WriteString(lessonLine(l) + "\n")
	}
	return b.String()
}

func lessonLine(l *Lesson) string {
	s := "- **" + l.ID + "** " + oneLine(l.Rule)
	if fix := oneLine(l.Fix()); fix != "" {
		s += " Fix: " + fix
	}
	return s
}

// oneLine folds all whitespace, newlines included, so lesson text can never add a line
// (a marker, or a payload) to a rules file.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func blockText(inner string) string {
	return "<!-- scarcheck:start v1 sha=" + blockSHA(inner) + " -->\n" + inner + endMark + "\n"
}

// splice returns the file with a fresh block. handEdited is true when the block's text
// no longer matches the sha it was written with, or its markers are broken.
func splice(old string, inner string) (out string, handEdited bool, oldInner string) {
	block := blockText(inner)
	if len(startLine.FindAllStringIndex(old, 2)) > 1 {
		return old, true, "" // two blocks (a bad merge): which one is current is unknown
	}
	loc := startRe.FindStringSubmatchIndex(old)
	if loc == nil {
		if anyMark.MatchString(old) {
			return old, true, "" // a marker is there but not one we wrote
		}
		if old != "" && !strings.HasSuffix(old, "\n") {
			old += "\n"
		}
		if old != "" {
			old += "\n"
		}
		return old + block, false, ""
	}
	rest := old[loc[1]:]
	e := endLine.FindStringIndex(rest)
	if e == nil {
		return old, true, ""
	}
	end := e[0]
	oldInner = rest[:end]
	if blockSHA(oldInner) != old[loc[2]:loc[3]] {
		return old, true, oldInner
	}
	after := strings.TrimPrefix(rest[end+len(endMark):], "\n")
	return old[:loc[0]] + block + after, false, oldInner
}

// forceSplice replaces whatever is between the first start line and the end marker after it.
// Markers count only at the start of a line, so prose that mentions one is kept.
func forceSplice(old, inner string) string {
	block := blockText(inner)
	loc := startLine.FindStringIndex(old)
	if loc == nil { // only stray markers (no start line): drop those lines, then add a fresh block
		var kept []string
		for _, ln := range strings.SplitAfter(old, "\n") {
			if !anyMark.MatchString(strings.TrimRight(ln, "\r\n")) {
				kept = append(kept, ln)
			}
		}
		out, _, _ := splice(strings.Join(kept, ""), inner)
		return out
	}
	s := loc[0]
	e := endLine.FindStringIndex(old[s:])
	if e == nil { // no end marker: drop only the start line, never the text after it
		_, after, _ := strings.Cut(old[s:], "\n")
		return old[:s] + block + after
	}
	after := strings.TrimPrefix(old[s+e[1]:], "\n")
	// More blocks after this one (a bad merge) are dropped, so one block remains.
	for {
		s2 := startLine.FindStringIndex(after)
		if s2 == nil {
			break
		}
		e2 := endLine.FindStringIndex(after[s2[0]:])
		if e2 == nil {
			_, rest, _ := strings.Cut(after[s2[0]:], "\n") // a start with no end: drop that line only
			after = after[:s2[0]] + rest
			break
		}
		after = after[:s2[0]] + strings.TrimPrefix(after[s2[0]+e2[1]:], "\n")
	}
	return old[:s] + block + after
}

var endLine = regexp.MustCompile(`(?m)^<!-- scarcheck:end -->$`)

// legacyMark is a block marker written before the rename to Scarcheck. ourMarks reads it, and the
// old Cursor header, as the new ones, so an old block is replaced in place, not added to.
var legacyMark = regexp.MustCompile(`(?m)^<!-- scarline:(start|end)\b`)

func ourMarks(s string) string {
	s = strings.Replace(s, "\ndescription: Scarline lessons for this repo.", "\ndescription: Scarcheck lessons for this repo.", 1)
	return legacyMark.ReplaceAllString(s, "<!-- scarcheck:$1")
}

// handEditedLines names the lines of the block named name that changed, for the SC020 message.
func handEditedLines(file, name string) string {
	m := startRe.FindStringIndex(file)
	if name != "" {
		m = nil
		for _, k := range markLines(file) {
			if k.exact && k.open && k.name == name {
				m = []int{k.from, k.to + 1}
				break
			}
		}
	}
	if m == nil {
		return "The scarcheck markers were changed or removed."
	}
	first := strings.Count(file[:m[1]], "\n") + 1
	return fmt.Sprintf("The block starting at line %d changed after the last compile.", first)
}

func changes(oldInner string, ls []*Lesson) (add, mod, del []string) {
	old := map[string]string{}
	for _, m := range lineID.FindAllStringSubmatch(oldInner, -1) {
		old[m[1]] = m[0]
	}
	seen := map[string]bool{}
	for _, l := range ls {
		seen[l.ID] = true
		prev, ok := old[l.ID]
		switch {
		case !ok:
			add = append(add, l.ID)
		case prev != lessonLine(l):
			mod = append(mod, l.ID)
		}
	}
	for id := range old {
		if !seen[id] {
			del = append(del, id)
		}
	}
	sort.Strings(del)
	return
}

func changeWord(add, mod, del []string) string {
	var p []string
	if len(add) > 0 {
		p = append(p, fmt.Sprintf("+%d", len(add)))
	}
	if len(mod) > 0 {
		p = append(p, fmt.Sprintf("~%d", len(mod)))
	}
	if len(del) > 0 {
		p = append(p, fmt.Sprintf("-%d", len(del)))
	}
	if len(p) == 0 {
		return "none"
	}
	return strings.Join(p, " ")
}

// maxRulesFile is the largest rules file compile reads and splices.
const maxRulesFile = 1 << 20

// shortcut: tokens are estimated as chars/4; upgrade to a real BPE tokenizer if budgets prove off by more than 10%.
func tokens(s string) int { return (len(s) + 3) / 4 }

type compileOpts struct {
	targets []string
	budget  int
	dryRun  bool
	check   bool
	force   bool
}

// markFailing holds back verified lessons whose code checks flag HEAD, all of them in one run that
// reads each blob once. It returns the error that stopped it from reading HEAD, the read cap's
// included, and then holds no lesson back; compile warns (or stops, on a memory stop), the listings
// show what they have.
func markFailing(r *Repo, ls []*Lesson) error {
	if !hasHead(r.Root) {
		return nil
	}
	var cr *checkRun
	type lessonParts struct {
		l     *Lesson
		parts []*part
	}
	var todo []lessonParts
	for _, l := range ls {
		if l.State != "verified" || len(l.codeChecks()) == 0 {
			continue
		}
		if cr == nil {
			tree, err := commitTree(r.Root, "HEAD")
			if err != nil {
				return err
			}
			defer tree.Close()
			files, _ := tree.Files()
			cr = &checkRun{tree: tree, files: files, dir: r.Root}
		}
		lp := lessonParts{l: l}
		for _, c := range l.codeChecks() {
			if c.Kind() != "command" { // shortcut: command checks only run in check and verify; compile stays fast.
				lp.parts = append(lp.parts, cr.add(l, c))
			}
		}
		todo = append(todo, lp)
	}
	if cr == nil {
		return nil
	}
	if herr := cr.pass(); herr != nil {
		return herr
	}
	for _, lp := range todo {
		for _, p := range lp.parts {
			if p.err == nil && p.n > 0 {
				lp.l.State = "failing"
				lp.l.Note = fmt.Sprintf("its %s check flags HEAD (%s)", p.c.Kind(), firstPlace([]Finding{p.first}))
				break
			}
		}
	}
	return nil
}

// firstPlace names the first finding. It is the repo's text, kept raw for --json (a lesson's
// note); print sites escape it with visible.
func firstPlace(fs []Finding) string {
	f := fs[0]
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	if f.File != "" {
		return f.File + " exists"
	}
	return f.Message
}

// rank orders lessons for the budget: repeats caught in 90 days, then scope, then age.
func rank(r *Repo, ls []*Lesson) map[string]int {
	caught := map[string]int{}
	cut := time.Now().AddDate(0, 0, -90)
	for _, e := range r.events() {
		if e.Type == "caught" && e.At.After(cut) {
			caught[e.Lesson]++
		}
	}
	scope := map[string]int{"repo": 0, "org": 1, "personal": 2}
	sort.SliceStable(ls, func(i, j int) bool {
		a, b := ls[i], ls[j]
		if caught[a.ID] != caught[b.ID] {
			return caught[a.ID] > caught[b.ID]
		}
		if scope[a.Scope] != scope[b.Scope] {
			return scope[a.Scope] < scope[b.Scope]
		}
		return a.Num() < b.Num()
	})
	return caught
}

func runCompile(g *Global, r *Repo, o compileOpts) *HSError {
	start := time.Now()
	u := g.ui
	lessons, err := r.loadLessons()
	if err != nil {
		return lessonErr(err)
	}
	// Only a memory stop ends the compile; a HEAD git cannot list (too big, too slow, a partial
	// clone) leaves the lessons as they are, with a warning.
	if err := markFailing(r, lessons); err != nil {
		if merr := memoryStopped(); merr != nil {
			return internalErr(merr)
		}
		why := visible(err.Error())
		if herr := (*HSError)(nil); errors.As(err, &herr) {
			why = herr.Message // the runner's own error (a refusal, a stop), built escaped
		}
		u.Warn("Could not check verified lessons against HEAD", why+"\nNo lesson was held back as failing.")
	}
	var in, held []*Lesson
	for _, l := range lessons {
		switch l.State {
		case "verified":
			in = append(in, l)
		case "conflict", "failing", "stale":
			held = append(held, l)
		}
	}
	names := o.targets
	if len(names) == 0 {
		names = r.Cfg.Compile.Targets
	}
	dest, herr := compileDestOf(r, names)
	if herr != nil {
		return herr
	}
	// Config text goes into the repo's own block through oneLine; a hidden character in it is refused.
	if at := hiddenAt(oneLine(r.Cfg.Repo), false, false); at != "" && dest.block == "" && len(names) > 0 {
		return &HSError{Code: "SC001", Exit: 2, Message: "The repo name in .scarcheck/config.toml holds a hidden character (" + at + ")",
			Why: "It would be written into the rules files, where a reader cannot see it.",
			Fix: []string{"Set repo in .scarcheck/config.toml to plain text, then scar compile"}}
	}
	render := func(ls []*Lesson) string {
		if dest.block != "" {
			return renderNamed(dest.block, ls)
		}
		return renderInner(r.Cfg.Repo, ls)
	}
	caught := rank(r, in)
	budget := o.budget
	if budget <= 0 {
		budget = r.Cfg.Compile.Budget
	}
	kept := in
	need := tokens(render(in))
	for len(kept) > 0 && tokens(render(kept)) > budget {
		kept = kept[:len(kept)-1]
	}
	dropped := in[len(kept):]
	sort.Slice(kept, func(i, j int) bool { return kept[i].Num() < kept[j].Num() })
	inner := render(kept)
	used := tokens(inner)

	type row struct {
		file, change, sameAs string // file and sameAs as printed
		tokens               int
		edited               bool
		why                  string
		changed              bool
		add, mod, del        []string
	}
	var rows []row
	seen := map[string]string{}
	type write struct{ key, file, out, drop string } // file as named, raw; drop: the old-named file to remove after
	var writes []write                               // in target order, so a write that fails leaves a known set written before it
	d := dest.d
	for _, n := range names {
		t, herr := dest.target(n)
		if herr != nil {
			return herr
		}
		name := dest.shown(t.file)
		// Keyed by the file the links lead to, so two targets linked to one file are one write; a
		// dangling link is keyed by the file it will create. The read and the write use the key.
		key, err := d.resolveIn(t.file, inRepoLinks)
		if err != nil {
			return refusalErr("SC020", name, err)
		}
		if first, dup := seen[key]; dup {
			rows = append(rows, row{file: visible(name), sameAs: first})
			continue
		}
		seen[key] = visible(name)
		readKey, drop := key, ""
		if t.old != "" { // the file still has its Scarline name: read it, write the new name, then remove it
			if _, err := d.statIn(key, inRepoLinks); errors.Is(err, fs.ErrNotExist) {
				if k, err := d.resolveIn(t.old, inRepoLinks); err == nil {
					if _, err := d.statIn(k, inRepoLinks); err == nil {
						readKey, drop = k, k
					}
				}
			}
		}
		oldB, err := d.readIn(readKey, maxRulesFile, inRepoLinks)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return refusalErr("SC020", name, err)
		}
		// CRLF files are spliced as LF and written back as CRLF, so the sha stays stable.
		crlf := strings.Contains(string(oldB), "\r\n")
		raw := strings.ReplaceAll(string(oldB), "\r\n", "\n")
		old := ourMarks(raw)
		// Each compile reads and replaces only its own block: the others are masked.
		m := maskBlocks(old, dest.block, inner)
		if len(kept) == 0 && !anyMark.MatchString(m.text) {
			// No lessons and no block yet: an empty block would only add noise to the file.
			rows = append(rows, row{file: visible(name), tokens: used, change: changeWord(nil, nil, nil)})
			continue
		}
		var out, oldInner string
		var edited bool
		switch {
		case t.whole && old == "":
			out = t.header + blockText(inner)
		case t.whole:
			// A whole file we own: our header, then our block or other repos' blocks. Anything else is a hand edit.
			body, ok := strings.CutPrefix(m.text, t.header)
			out, edited, oldInner = splice(body, inner)
			out = t.header + out
			edited = edited || !ok || !startRe.MatchString(body) && !m.onlyOthers(body)
		default:
			out, edited, oldInner = splice(m.text, inner)
		}
		if edited && o.force {
			edited = false
			if t.whole {
				out = t.header + m.others(m.text) + blockText(inner)
			} else {
				out = forceSplice(m.text, inner)
			}
		}
		out = m.unmask(out)
		rw := row{file: visible(name), tokens: used, edited: edited}
		if edited {
			rw.why = handEditedLines(old, dest.block)
		} else {
			rw.add, rw.mod, rw.del = changes(oldInner, kept)
			rw.change = changeWord(rw.add, rw.mod, rw.del)
			rw.changed = out != raw || drop != ""
			if rw.changed {
				if crlf {
					out = strings.ReplaceAll(out, "\n", "\r\n")
				}
				writes = append(writes, write{key, name, out, drop})
			}
		}
		rows = append(rows, rw)
	}

	overBudget := func() {
		if len(dropped) == 0 {
			return
		}
		u.Warn(fmt.Sprintf("Over budget: %d lessons need %s tokens, the budget is %s", len(in), thousands(need), thousands(budget)), "")
		u.Line("  Kept %d by rank. These leave the text and keep their checks:", len(kept))
		shown := 0
		for _, l := range dropped {
			if caught[l.ID] == 0 && !g.verbose {
				continue
			}
			u.Line("  %s  %s  %d caught · %s", l.ID, visibleSource(l.Rule), caught[l.ID], visible(l.Scope))
			shown++
		}
		if rest := len(dropped) - shown; rest > 0 {
			u.Line("  +%d with no repeats in 90 days (-v lists them)", rest)
		}
	}
	heldLine := func(l *Lesson, sym string) string {
		return fmt.Sprintf("%s Held back %s %s · scar lessons show %s", sym, l.ID, visible(l.Note), l.ID)
	}

	if o.dryRun {
		byID := map[string][3]int{}
		for _, rw := range rows {
			for i, ids := range [][]string{rw.add, rw.mod, rw.del} {
				for _, id := range ids {
					c := byID[id]
					c[i]++
					byID[id] = c
				}
			}
		}
		ids := make([]string, 0, len(byID))
		for id := range byID {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			c := byID[id]
			sym, n := "+", c[0]
			if c[1] > 0 {
				sym, n = "~", c[1]
			} else if c[2] > 0 {
				sym, n = "-", c[2]
			}
			u.Out("%s %s  in %s", sym, id, plural(n, "file", "files"))
		}
		for _, l := range held {
			u.Out("%s %s  held back    %s · scar lessons show %s", u.sym("⇄"), l.ID, visible(l.Note), l.ID)
		}
		overBudget()
		nfiles := len(writes)
		for _, rw := range rows {
			if rw.edited {
				u.Result("%s %s: the Scarcheck block was edited by hand, it would be skipped", u.sym("✗"), rw.file)
			}
		}
		u.Out("Nothing written (dry run) · %s would change · %s / %s tokens", plural(nfiles, "file", "files"), thousands(used), thousands(budget))
		return nil
	}

	if o.check {
		stale := 0
		for _, rw := range rows {
			switch {
			case rw.edited:
				stale++
				u.Result("%s %s: the Scarcheck block was edited by hand", u.sym("✗"), rw.file)
			case rw.changed:
				stale++
				u.Result("%s %s is out of date · %s", u.sym("✗"), rw.file, rw.change)
			case rw.sameAs == "":
				u.Out("%s %s is up to date", u.sym("✓"), rw.file)
			}
		}
		if stale > 0 {
			u.Hint("Run scar compile and commit the rules files")
			return &HSError{Exit: 1}
		}
		return nil
	}

	for i, w := range writes {
		err := d.writeIn(w.key, []byte(w.out), 0o644, inRepoLinks)
		if err == nil && w.drop != "" {
			if err = d.removeIn(w.drop, inRepoLinks); errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		}
		if err != nil {
			herr := refusalErr("SC020", w.file, err)
			if i == 0 {
				return herr
			}
			done := make([]string, i)
			for j, w := range writes[:i] {
				done[j] = visible(w.file)
			}
			e := *herr // a copy: refusalErr can hand back the repo check's own error
			e.Why = strings.TrimSpace(e.Why + "\nWritten before it: " + strings.Join(done, ", ") + ".")
			return &e
		}
	}
	u.Out("  %-33s%-9s%-9s%6s", "target", "lessons", "change", "tokens")
	var editedRows []row
	for _, rw := range rows {
		switch {
		case rw.sameAs != "":
			u.Out("%s %s%s", u.sym("✓"), fileCol(rw.file), "same file as "+rw.sameAs)
		case rw.edited:
			editedRows = append(editedRows, rw)
		default:
			u.Out("%s %s%-9d%-9s%6s", u.sym("✓"), fileCol(rw.file), len(kept), rw.change, thousands(rw.tokens))
		}
	}
	for _, l := range held {
		sym := u.sym("!")
		u.warnings = append(u.warnings, "Held back "+l.ID)
		u.Line("%s", heldLine(l, sym))
	}
	overBudget()
	if len(editedRows) > 0 {
		rw := editedRows[0]
		files := []string{}
		for _, e := range editedRows {
			files = append(files, e.file)
		}
		return &HSError{Code: "SC020", Exit: 1, Message: rw.file + ": the Scarcheck block was edited by hand",
			Why: rw.why + " Compiling\nwould overwrite that edit, so " + strings.Join(files, ", ") + " was skipped.",
			Fix: []string{"Move your text above the scarcheck:start line, then scar compile",
				"Make it a lesson: scar learn --rule \"...\" · drop it: scar compile --force"}}
	}
	u.Out("%s written · budget %s / %s · %s", plural(len(writes), "file", "files"), thousands(used), thousands(budget), ms(time.Since(start)))
	return nil
}

// fileCol is the target column: 33 wide, and a full path longer than that keeps one space after it.
func fileCol(file string) string {
	if len(file) >= 33 {
		return file + " "
	}
	return fmt.Sprintf("%-33s", file)
}

func unknownTarget(n string) *HSError {
	return &HSError{Code: "SC001", Exit: 2, Message: "Unknown target " + visible(n),
		Why: "Targets: " + strings.Join(targetNames, ", ") + ".", Fix: []string{closest(n, targetNames)}}
}

func cmdCompile(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"target": true, "dry-run": false, "budget": true, "check": false, "force": false})
	if perr != nil {
		return nil, perr
	}
	if len(f.pos) > 0 {
		return nil, usageErr("scar compile takes no arguments", "Pick files with --target <name>")
	}
	r, herr := openRepo(g.dir)
	if herr != nil {
		return nil, herr
	}
	o := compileOpts{targets: f.list("target"), dryRun: f.has("dry-run"), check: f.has("check"), force: f.has("force")}
	for _, t := range o.targets {
		if _, ok := targetByName(t); !ok {
			return nil, unknownTarget(t)
		}
	}
	if b := f.str("budget", ""); b != "" {
		var err error
		if o.budget, err = strconv.Atoi(b); err != nil || o.budget <= 0 {
			return nil, usageErr("--budget needs a number of tokens, like 1500", "")
		}
	}
	return nil, runCompile(g, r, o)
}
