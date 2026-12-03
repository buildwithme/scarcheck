package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var version = "0.1.0-dev" // release builds set it with -ldflags "-X main.version=..."

// --- verification replay ---

// evalled is one commit's replay: what the checks found, what they skipped, the tree's paths,
// the paths that were not read as text, and the content ids of the files this check covers.
type evalled struct {
	findings []Finding
	check    []skippedFile // the check's own skips, which the replay names
	fill     []skippedFile // what a command check's fill left out
	files    []string
	unread   map[string]bool
	blob     map[string]string // path -> content id, for every file in the tree
	readID   map[string]bool   // content ids read as text
	hideAt   map[string]string // content id -> one path that holds it and was not read
	held     []heldBytes       // a hidden file small enough to scan for a moved match
}

// heldBytes is one hidden blob. unseen means its bytes are new or changed and were not read.
type heldBytes struct {
	path, id string
	body     []byte
	unseen   bool
}

// evalAgainst runs code checks against a commit: blobs from the object database, each command in a
// fill of the commit's files (fill.go), never in the person's working tree. It also returns the
// files its checks skipped (a link the tree's rules refuse, an object over the batch reader's cap),
// and what the fills left out. prior is the earlier commit, so a hidden blob that did not change
// is not read again.
func evalAgainst(r *Repo, l *Lesson, checks []Check, rev string, prior *evalled) (evalled, error) {
	sigs := watchSignals()
	defer signal.Stop(sigs)
	// failed returns shown unless raw is a cancel: Ctrl-C can kill the list's or the reader's git before the handler sets the flag, and the caller would save a draft
	failed := func(raw, shown error) (evalled, error) {
		stopIfSignalled(&fill{}, raw, sigs)
		return evalled{}, shown
	}
	tree, err := commitTree(r.Root, rev)
	if err != nil {
		return failed(err, listErr(err))
	}
	defer tree.Close()
	files, _ := tree.Files()
	cr := &checkRun{tree: tree, files: files, timeout: time.Duration(r.Cfg.Check.TimeoutMS) * time.Millisecond}
	parts := make([]*part, len(checks))
	for i, c := range checks {
		if c.Kind() != "block-command" {
			parts[i] = cr.add(l, c)
		}
	}
	// One pass reads each blob once for every grep check; the checks' results and errors then come
	// in their order, as each command runs in its own fill.
	if herr := cr.pass(); herr != nil {
		return evalled{}, herr
	}
	var out []Finding
	var skips []fillSkips
	command := false
	for i, c := range checks {
		p := parts[i]
		switch {
		case p == nil:
			continue
		case c.Kind() == "command":
			command = true
			f, err := fillTree(r.Root, rev)
			if err != nil {
				return evalled{}, replayErr(err)
			}
			defer f.done() // a panic in the check still removes the fill
			cr.dir, cr.fill = f.dir, f
			fs, err := evalCheck(c, l, cr)
			f.done()
			if err != nil {
				return evalled{}, err
			}
			skips = append(skips, f.skips)
			cr.keep(p, fs)
		case p.err != nil:
			var fe *fileReadErr
			switch {
			case errors.As(p.err, &fe) && errors.Is(fe.err, errObjectMissing):
				return evalled{}, fillMissing(visible(fe.path))
			case errors.Is(p.err, errTreeRead):
				return failed(p.err, replayErr(p.err)) // git failed reading the commit, not the check's tool
			}
			return evalled{}, p.err
		}
		out = append(out, p.findings...)
		for _, s := range p.skips {
			cr.skip(s.Path, s.Reason)
		}
	}
	// A link whose target is not a file is absent to the check (ErrNotExist), which is how a
	// deletion looks. It is still in the tree, so a clean result is not proof the rule holds.
	unreadLinks(tree, cr)
	fillSkipped := skippedOf(skips)
	unread := proofUnread(tree, cr, fillSkipped, command)
	blob, readID, hideAt, held := contentCoverage(tree, cr, unread, command, prior)
	return evalled{findings: out, check: cr.skips, fill: fillSkipped, files: files, unread: unread, blob: blob, readID: readID, hideAt: hideAt, held: held}, nil
}

// evalAt runs one commit with no earlier tree to compare.
func evalAt(r *Repo, l *Lesson, checks []Check, rev string) (evalled, error) {
	return evalAgainst(r, l, checks, rev, nil)
}

// shortcut: one new or changed hidden file is read up to 64 KB, and 1 MB of them; past that the replay drafts, scan the rest when a replay needs it.
const (
	hideScan   = 64 << 10
	hideBudget = 1 << 20
)

// contentCoverage records every file's content id. A file the check read is in readID.
// A file it did not read, including one needs() skips (.scarcheck, a managed file), is hidden.
// held is each hidden blob. When prior is set, a blob that is new or changed is read by id
// (a path under .scarcheck is refused by Read). One this replay cannot read is unseen: that is
// not a pass. An unchanged hidden blob is not a new place for the match, and is not read.
func contentCoverage(tree *objTree, cr *checkRun, unread map[string]bool, command bool, prior *evalled) (blob map[string]string, readID map[string]bool, hideAt map[string]string, held []heldBytes) {
	blob, readID, hideAt = map[string]string{}, map[string]bool{}, map[string]string{}
	if tree == nil || tree.ents == nil {
		return
	}
	for _, f := range cr.files {
		id, ok := blobID(tree, f)
		if !ok {
			continue
		}
		blob[f] = id
		if (command || len(cr.needs(f, nil)) > 0) && !unread[f] {
			readID[id] = true
			continue
		}
		if cur, seen := hideAt[id]; !seen || f < cur {
			hideAt[id] = f
		}
	}
	if prior == nil {
		return
	}
	budget := hideBudget
	seen := map[string]bool{}
	already := unreadBlobs(*prior)
	for _, f := range cr.files {
		id := blob[f]
		if id == "" || readID[id] || seen[id] {
			continue
		}
		seen[id] = true
		h := heldBytes{path: f, id: id}
		if already[id] {
			held = append(held, h)
			continue
		}
		n, nOK := blobLen(tree, f)
		if nOK && n <= hideScan && int(n) <= budget {
			if b, err := tree.blob(id); err == nil && int64(len(b)) <= hideScan {
				h.body = b
				budget -= len(b)
				held = append(held, h)
				continue
			}
		}
		h.unseen = true
		held = append(held, h)
	}
	return
}

func blobLen(tree *objTree, p string) (int64, bool) {
	i, ok := tree.find(p)
	if !ok || tree.ents[i].mode == modeSubmodule {
		return 0, false
	}
	if tree.ents[i].mode == modeLink {
		e, err := tree.resolve(p)
		if err != nil {
			return 0, false
		}
		i = e
	}
	n, err := tree.size(tree.ents[i].id)
	return n, err == nil
}

// blobID is the content id of p. A link uses the file it lands on. A path this tree will not
// follow (.scarcheck) still has its own blob, which is the content a move would hide.
func blobID(tree *objTree, p string) (string, bool) {
	i, ok := tree.find(p)
	if !ok || tree.ents[i].mode == modeSubmodule {
		return "", false
	}
	if tree.ents[i].mode == modeLink {
		e, err := tree.resolve(p)
		if err != nil {
			return "", false
		}
		return tree.hexID(tree.ents[e].id), true
	}
	return tree.hexID(tree.ents[i].id), true
}

// unreadLinks counts a symlink a grep check needed when following it does not land on a file.
// The check already counts a link it refuses. A missing target is not that, and not a deletion.
func unreadLinks(tree *objTree, cr *checkRun) {
	if tree == nil || tree.ents == nil {
		return
	}
	var need []int
	for _, f := range cr.files {
		if need = cr.needs(f, need[:0]); len(need) == 0 {
			continue
		}
		e, ok := tree.find(f)
		if !ok || tree.ents[e].mode != modeLink {
			continue
		}
		_, err := tree.resolve(f)
		if errors.Is(err, fs.ErrNotExist) {
			cr.skip(f, reasonBadLink)
		}
	}
}

// listErr is commitTree's failure, sorted like listTree's: it comes before any check reads the commit, so no check kind is a way out.
func listErr(err error) *HSError {
	e := replayErr(treeListErr(err))
	if strings.HasPrefix(e.Message, fillRefused("").Message) {
		e.Why = "git cannot list this commit's files, so no check can read them."
		if slices.Equal(e.Fix, fillRefused("").Fix) {
			e.Fix = []string{"Pick another fix commit, or archive the lesson"}
		}
	}
	return e
}

// replayErr is a fill's error as it is; any other error is a git failure no fill rule sorts,
// shown escaped, never with cantRunErr's Fix about the check's tool.
func replayErr(err error) *HSError {
	var herr *HSError
	if errors.As(err, &herr) && herr.Code != "" {
		e := *herr
		return &e
	}
	e := fillMachine("git failed: "+visible(err.Error()), "Run it again; if git fails the same way, re-clone the repo from a source you trust")
	e.Why = "git failed while reading this commit from the clone."
	return e
}

// proofUnread is every path this replay did not read as text: a counted skip, a binary, a link
// that does not land on a file, and, for a command check, a file the fill wrote but whose bytes
// are not text. A path that is not in the tree is not here: that is a deletion.
func proofUnread(tree *objTree, cr *checkRun, fill []skippedFile, command bool) map[string]bool {
	out := map[string]bool{}
	add := func(p string) {
		if p != "" {
			out[p] = true
		}
	}
	for _, s := range cr.skips {
		add(s.Path)
	}
	for _, s := range fill {
		add(s.Path)
	}
	for _, p := range cr.bin {
		add(p)
	}
	if tree == nil || tree.ents == nil {
		return out
	}
	for _, f := range cr.files {
		if out[f] {
			continue
		}
		e, ok := tree.find(f)
		if !ok {
			continue
		}
		if tree.ents[e].mode == modeLink {
			if _, err := tree.resolve(f); err != nil {
				add(f)
				continue
			}
		}
		if !command {
			continue
		}
		b, err := tree.Read(f)
		if err != nil || bytes.IndexByte(b, 0) >= 0 {
			add(f)
		}
	}
	return out
}

// lostRead is a path the check matched, or a file a command check could read, that the after
// commit did not read, or a path that now holds those bytes and was not read. A path missing
// from the after tree is a deletion. A path unread in both commits blocks only when it still
// holds the bytes the check could read before.
// shortcut: a command check has no path list, so hiding an unrelated file in the same commit blocks; narrow this when a command names the paths it reads.
func lostRead(before, after evalled, command bool) string {
	for _, fd := range before.findings {
		if fd.File != "" && after.unread[fd.File] {
			return fd.File
		}
	}
	if command {
		for _, f := range before.files {
			if !before.unread[f] && after.unread[f] {
				return f
			}
		}
	}
	ids := map[string]bool{}
	if command {
		for _, f := range before.files {
			if !before.unread[f] && before.blob[f] != "" {
				ids[before.blob[f]] = true
			}
		}
	} else {
		for _, fd := range before.findings {
			if before.blob[fd.File] != "" {
				ids[before.blob[fd.File]] = true
			}
		}
	}
	path := ""
	for id := range ids {
		if after.readID[id] {
			continue
		}
		if p := after.hideAt[id]; p != "" && (path == "" || p < path) {
			path = p
		}
	}
	if path != "" {
		return path
	}
	// The exact matched text in a new or changed hidden blob is still that match.
	// An unchanged hidden blob is not. A relevant blob this replay did not read is not a pass.
	// This is the exact text, not every other string the pattern could match.
	var needles [][]byte
	for _, fd := range before.findings {
		if fd.Check == "grep" && fd.Match != "" {
			needles = append(needles, []byte(fd.Match))
		}
	}
	if len(needles) == 0 {
		return ""
	}
	matchPath, unseenPath := "", ""
	already := unreadBlobs(before)
	for _, h := range after.held {
		if already[h.id] {
			continue
		}
		if h.unseen {
			if unseenPath == "" || h.path < unseenPath {
				unseenPath = h.path
			}
			continue
		}
		for _, n := range needles {
			if bytes.Contains(h.body, n) && (matchPath == "" || h.path < matchPath) {
				matchPath = h.path
			}
		}
	}
	if matchPath != "" {
		return matchPath
	}
	return unseenPath
}

// unreadBlobs is every blob the earlier commit held and its checks did not read.
// The same bytes at a new path are not a new copy. A new or changed blob is.
func unreadBlobs(before evalled) map[string]bool {
	ids := map[string]bool{}
	for _, id := range before.blob {
		if id != "" && !before.readID[id] {
			ids[id] = true
		}
	}
	return ids
}

// skippedFile is one entry a replay's fills left out; the path is raw, escaped where a line is built.
type skippedFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// skipKinds are the fills' skip lists in the note's order: the reason for one, then for more.
var skipKinds = [][2]string{{"file over 50 MB", "files over 50 MB"}, {"link that was refused", "links that were refused"},
	{"HEAD file of a repo-shaped folder", "HEAD files of repo-shaped folders"}, {".hg file", ".hg files"}}

// skippedOf lists what one commit's fills left out, each path once: every command check fills the same commit.
func skippedOf(fills []fillSkips) []skippedFile {
	out := []skippedFile{}
	seen := map[skippedFile]bool{}
	for i, k := range skipKinds {
		for _, s := range fills {
			for _, p := range [][]string{s.big, s.links, s.heads, s.hg}[i] {
				if e := (skippedFile{p, k[0]}); !seen[e] {
					seen[e] = true
					out = append(out, e)
				}
			}
		}
	}
	return out
}

// skipNote is the line after a replay's line: how many of each kind were left out, and the first 5 paths.
func skipNote(skipped []skippedFile) string {
	var parts, paths []string
	for _, k := range skipKinds {
		n := 0
		for _, s := range skipped {
			if s.Reason == k[0] {
				n++
				if len(paths) < 5 {
					paths = append(paths, visible(s.Path))
				}
			}
		}
		if n > 0 {
			parts = append(parts, plural(n, k[0], k[1]))
		}
	}
	return "Skipped in the replay: " + strings.Join(parts, ", ") + " · " + strings.Join(paths, ", ")
}

// replayed is one commit's replay for --json: the commit and what its fills left out.
type replayed struct {
	Commit  string        `json:"commit"`
	Skipped []skippedFile `json:"skipped"`
}

// replayData is lessonData with the replays that ran.
func replayData(l *Lesson, replays []replayed) map[string]any {
	d := lessonData(l)
	d["replays"] = replays
	return d
}

type replay struct {
	before, after string // full shas: the fix's parent and the fix
	label         string // how "before" is shown: a41f9e2^ or a sha
	bad, good     string // commands from the session, for guards
}

// verify replays a lesson's checks and guards. On success it returns the proof. Either way it
// returns the replays that ran, for --json.
// checks are the ones to prove (a draft's proposed checks, or the lesson's own).
func verify(g *Global, r *Repo, l *Lesson, checks []Check, rp replay) (*Proof, []replayed, *HSError) {
	u := g.ui
	u.Line("  Verifying without touching your working tree")
	var code, guards []Check
	for _, c := range checks {
		if c.Kind() == "block-command" {
			guards = append(guards, c)
		} else {
			code = append(code, c)
		}
	}
	tmp := *l
	warned := map[string]bool{}
	tooBig := func(files []skippedFile) {
		for _, f := range files {
			if !warned[f.Path] {
				warned[f.Path] = true
				warnSkippedFile(u, f)
			}
		}
	}
	replays := []replayed{}
	// noted follows a replay's line with what its fills left out.
	noted := func(commit string, skipped []skippedFile) {
		replays = append(replays, replayed{Commit: commit, Skipped: skipped})
		if len(skipped) > 0 {
			u.Line("  %-11s %s", "", skipNote(skipped))
		}
	}
	before, after := commitLabel(r.Root, rp.before), commitLabel(r.Root, rp.after)
	proof := &Proof{Before: ProofStep{Commit: before}, After: ProofStep{Commit: after},
		VerifiedAt: time.Now().UTC().Format(time.RFC3339), HS: version}
	var unreadPath string // a file the check read before the fix and did not read after it
	var beforeEval evalled
	command := false
	for _, c := range code {
		if c.Kind() == "command" {
			command = true
		}
	}
	if len(code) > 0 {
		bf, err := evalAgainst(r, &tmp, code, rp.before, nil)
		if err != nil {
			return nil, replays, cantRunErr(l, err)
		}
		beforeEval = bf
		tooBig(bf.check)
		if len(bf.findings) == 0 {
			u.Line("  %s %-9s check passes, but it must fail here", u.sym("✗"), rp.label)
			noted(before, bf.fill)
			return nil, replays, &HSError{Code: "SC010", Exit: 1, Message: "Not verified: the check does not catch the mistake",
				Why: "Before the fix it finds nothing, so it would miss a repeat too."}
		}
		u.Line("  %s %-9s check fails, as it should · %s", u.sym("✗"), rp.label, visible(firstPlace(bf.findings)))
		noted(before, bf.fill)
		af, err := evalAgainst(r, &tmp, code, rp.after, &bf)
		if err != nil {
			return nil, replays, cantRunErr(l, err)
		}
		tooBig(af.check)
		if len(af.findings) > 0 {
			u.Line("  %s %-9s check fails, but it must pass here", u.sym("✗"), short(rp.after))
			noted(after, af.fill)
			return nil, replays, &HSError{Code: "SC011", Exit: 1, Message: "Not verified: the check also flags the fixed code",
				Why: fmt.Sprintf("It matches %s the fix kept, like %s.\nA check that fails on good code would block your team for nothing.",
					plural(len(af.findings), "place", "places"), visible(firstPlace(af.findings)))}
		}
		// The file the check matched has to be gone, or read and clean. A file that was already
		// unread can stay unread. Replacing the matched file, or moving its bytes onto a path
		// this replay does not read, is not a pass.
		unreadPath = lostRead(bf, af, command)
		if unreadPath != "" {
			u.Line("  %s %-9s not a pass: %s was not read", u.sym("!"), short(rp.after), visible(unreadPath))
		} else {
			u.Line("  %s %-9s check passes", u.sym("✓"), short(rp.after))
			proof.Before.Result, proof.After.Result = "fail", "pass"
		}
		noted(after, af.fill)
	}
	guardOK := false
	for _, gd := range guards {
		re := regexp.MustCompile(gd.BlockCommand) // validated on parse
		if rp.bad == "" || !re.MatchString(rp.bad) {
			what := "there is no recorded command to block"
			if rp.bad != "" {
				what = fmt.Sprintf("it does not match %q, the command the agent ran", rp.bad)
			}
			u.Line("  %s %-9s %s", u.sym("✗"), "guard", what)
			return nil, replays, &HSError{Code: "SC010", Exit: 1, Message: "Not verified: the guard does not catch the mistake",
				Why: "A guard must match the bad command recorded in the session (" + what + ")."}
		}
		if rp.good != "" && re.MatchString(rp.good) {
			u.Line("  %s %-9s also blocks %q", u.sym("✗"), "guard", rp.good)
			return nil, replays, &HSError{Code: "SC011", Exit: 1, Message: "Not verified: the guard also blocks the fix",
				Why: fmt.Sprintf("It matches %q, the command that replaced the mistake.", rp.good)}
		}
		allows := ""
		if rp.good != "" {
			allows = fmt.Sprintf(" · allows %q", rp.good)
		}
		u.Line("  %s %-9s blocks %q%s", u.sym("✓"), "guard", rp.bad, allows)
		guardOK = true
	}
	if len(code) == 0 {
		if guardOK {
			u.Line("  %s %-9s recorded command only, not a file replay", u.sym("✓"), "guard")
		}
		return nil, replays, nil // a guard match is not a before/after proof
	}
	if len(code) > 0 && hasHead(r.Root) {
		// once: a commit landing during the replay changes neither the files its checks see nor its label
		head, err := git(r.Root, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return nil, replays, replayErr(err)
		}
		hf, err := evalAgainst(r, &tmp, code, head, &beforeEval)
		if err != nil {
			return nil, replays, cantRunErr(l, err)
		}
		tooBig(hf.check)
		if len(hf.findings) == 0 {
			if path := lostRead(beforeEval, hf, command); path != "" {
				u.Line("  %s %-9s not a pass: %s was not read", u.sym("!"), "HEAD", visible(path))
			} else {
				u.Line("  %s %-9s check passes · 0 existing violations", u.sym("✓"), "HEAD")
			}
		} else {
			// shortcut: no baseline.json yet; the lesson is held back as failing until HEAD is clean.
			u.Line("  %s %-9s %s, like %s · held back from rules files until fixed", u.sym("!"), "HEAD",
				plural(len(hf.findings), "existing violation", "existing violations"), visible(firstPlace(hf.findings)))
		}
		noted(commitLabel(r.Root, head), hf.fill)
	}
	if unreadPath != "" {
		why := visible(unreadPath) + " was not read after the fix, so finding nothing is not proof the rule holds.\nDeleting the matched file is a pass. A file that was already hidden does not block this while its bytes stay the same. A hidden file whose bytes changed, or a new one this replay could not scan, does. The scan looks for the exact matched text, not for every other string the pattern could match."
		if guardOK {
			why += "\nThe guard matched the recorded command. That is not a replay of this file."
		}
		return nil, replays, &HSError{Code: "SC011", Exit: 1, Message: "Not verified: the check did not read " + visible(unreadPath) + " in " + short(rp.after),
			Why: why,
			Fix: []string{"Make that file a regular file inside the repo, or delete it, and run this again"}}
	}
	return proof, replays, nil
}

// commitLabel names a replayed commit in --json and the proof: git's shortest unique id of at least 7 characters, or the first 7 when git cannot say.
func commitLabel(root, full string) string {
	if s, err := git(root, "rev-parse", "--short=7", full); err == nil && s != "" {
		return s
	}
	return short(full)
}

// parentOf is the fix's parent, which the replay compares the fix with.
func parentOf(root, full string) (string, *HSError) {
	if p, err := git(root, "rev-parse", "--verify", "-q", full+"^"); err == nil && p != "" {
		return p, nil
	}
	e := &HSError{Code: "SC012", Exit: 2, Message: short(full) + " has no parent to compare with",
		Why: "Verification needs the commit before the fix.", Fix: []string{"Pick the commit that fixed the mistake"}}
	if s, _ := git(root, "rev-parse", "--is-shallow-repository"); s == "true" {
		e.Why = "Verification needs the commit before the fix, and the checkout is shallow, so it is missing."
		e.Fix = []string{"Run git fetch --unshallow; in CI set fetch-depth: 0"}
	}
	return "", e
}

func cantRunErr(l *Lesson, err error) *HSError {
	var herr *HSError
	if errors.As(err, &herr) && herr.Code != "" {
		e := *herr // the runner's own errors (a replay it refuses, no usable git) keep their code
		return &e
	}
	why := visible(err.Error()) // a file name (errTreeRead)
	if errors.Is(err, errCantRun) {
		why = visibleSource(err.Error()) // a command
	}
	return &HSError{Code: "SC015", Exit: 1, Message: l.ID + " could not run its check", Why: why, Fix: []string{toolFix}}
}

// toolFix is cantRunErr's Fix for a check that could not run: its tool is missing or it timed out.
const toolFix = "Install the tool or raise check.timeout_ms in .scarcheck/config.toml"

// saveUncancelled saves l unless a signal came: then it blocks and the handler exits 130, so nothing is saved after a cancel.
func saveUncancelled(r *Repo, l *Lesson) error {
	afterCancel()
	return r.saveLesson(l)
}

// --- drafting, local and deterministic ---

// draftFromCommit proposes checks from the fix diff: a deleted file becomes file-absent.
// shortcut: removed calls are not turned into grep patterns yet; pass --check grep:<regex>.
func draftFromCommit(r *Repo, sha string) []Check {
	// -M: a renamed file is not read as deleted.
	out, err := git(r.Root, "diff", "-M", "--name-only", "--diff-filter=D", "-z", sha+"^", sha)
	if err != nil {
		return nil
	}
	if files := zsplit(out); len(files) > 0 {
		return []Check{{FileAbsent: files}}
	}
	return nil
}

// draftGuard turns the bad command into a guard on its first two words, if the good one differs.
func draftGuard(bad, good string) *Check {
	bw, gw := strings.Fields(bad), strings.Fields(good)
	if len(bw) == 0 || (len(gw) > 0 && gw[0] == bw[0]) {
		return nil
	}
	n := 2
	if len(bw) < 2 || strings.HasPrefix(bw[1], "-") {
		n = 1
	}
	c := Check{BlockCommand: "^" + regexp.QuoteMeta(strings.Join(bw[:n], " ")) + `\b`}
	if len(gw) >= 2 {
		c.Instead = strings.Join(gw[:2], " ") + " {args}"
	}
	return &c
}

func ruleFromText(s string) string { return tidyRule(stripRuleLabels(s)) }

// stripRuleLabels drops a leading "no,"/"wrong:" and commit labels like "fix(scope):".
// scar learn masks secrets between this and tidyRule: after the labels are gone, so a
// secret-looking scope does not garble them, and before tidyRule capitalizes and folds spaces.
func stripRuleLabels(s string) string {
	const sp = `[\s\v\x{85}\p{Z}]` // what strings.TrimSpace counts as space
	s = strings.TrimSpace(s)
	s = regexp.MustCompile(`(?i)^(no|nope|wrong|stop)[.,!:]?`+sp+`+`).ReplaceAllString(s, "")
	for p := regexp.MustCompile(`(?i)^(fix|chore|feat|refactor|build|ci|docs|test)(\([^)]*\))?!?:` + sp + `*`); p.MatchString(s); {
		s = p.ReplaceAllString(s, "")
	}
	return s
}

func tidyRule(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return s
	}
	first, size := utf8.DecodeRuneInString(s)
	s = string(unicode.ToUpper(first)) + s[size:]
	s = regexp.MustCompile(`([.!?] )([a-z])`).ReplaceAllStringFunc(s, strings.ToUpper)
	if !strings.ContainsAny(s[len(s)-1:], ".!?") {
		s += "."
	}
	return s
}

// fixLabel is a leading "Fix:" or conventional "fix(scope):". The body line
// already says "Fix:", so a subject like "fix: x" would print the label twice.
var fixLabel = regexp.MustCompile(`(?i)^fix(\([^)]*\))?!?\s*:\s*`)

// stripFixLabel must be idempotent: wireBody strips the stored fix line again
// and compares it with the stripped subject, so a leftover label or a Unicode
// space after it (\s is ASCII only, TrimSpace is not) would send the subject.
func stripFixLabel(s string) string {
	s = strings.TrimSpace(s)
	for {
		t := strings.TrimSpace(fixLabel.ReplaceAllString(s, ""))
		if t == "" || t == s {
			return s
		}
		s = t
	}
}

func parseCheckFlag(s string) (Check, *HSError) {
	kind, arg, ok := strings.Cut(s, ":")
	if !ok || arg == "" {
		return Check{}, usageErr("--check needs <kind>:<arg>, like grep:moment\\(", "Kinds: file-absent, grep, command")
	}
	var c Check
	switch kind {
	case "file-absent":
		for _, p := range strings.Split(arg, ",") {
			c.FileAbsent = append(c.FileAbsent, strings.TrimSpace(p))
		}
	case "grep":
		// grep:<regex> or grep:<regex>@<glob,glob>
		if re, paths, ok := strings.Cut(arg, "@"); ok {
			c.Grep, c.Paths = re, strings.Split(paths, ",")
		} else {
			c.Grep = arg
		}
	case "command":
		c.Command = arg
	case "ast-grep", "semgrep":
		return c, notBuilt("--check " + kind)
	default:
		return c, usageErr("Unknown check kind "+visible(kind), closest(kind, []string{"file-absent", "grep", "command"}))
	}
	if err := c.validate(); err != nil {
		return c, usageErr("--check "+visibleSource(s+": "+err.Error()), "")
	}
	return c, nil
}

// --- scar learn ---

func cmdLearn(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"from-session": false, "from-commit": true, "from-pr": true, "test": true,
		"rule": true, "check": true, "guard": true, "instead": true, "scope": true, "review-after": true, "draft": false,
		"compile": false, "dismiss": false, "yes": false, "finding": true, "verified-by": true})
	if perr != nil {
		return nil, perr
	}
	if f.has("from-pr") {
		return nil, notBuilt("scar learn --from-pr")
	}
	finding, herr := reviewText(f, "finding")
	if herr != nil {
		return nil, herr
	}
	verifiedBy, herr := reviewText(f, "verified-by")
	if herr != nil {
		return nil, herr
	}
	u := g.ui
	r, herr := learnRepo(g, f)
	if herr != nil {
		return nil, herr
	}
	if f.has("dismiss") {
		c, herr := pickCandidate(r, f.pos)
		if herr != nil {
			return nil, herr
		}
		if c == nil {
			u.Out("No lesson candidate to dismiss")
			return nil, nil
		}
		appendJSONL(r, ".scarcheck/state/candidates.jsonl", Candidate{ID: c.ID, Dismissed: true})
		u.Out("%s Dismissed candidate %s · it is not suggested again", u.sym("✓"), c.ID)
		return map[string]any{"dismissed": c.ID}, nil
	}
	scope := f.str("scope", "repo")
	if scope != "repo" && scope != "org" && scope != "personal" {
		return nil, usageErr("Unknown scope "+visible(scope), "Scopes: repo, org, personal")
	}
	days := 90
	if v := f.str("review-after", ""); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, usageErr("--review-after needs a number of days, like 90", "")
		}
		days = n
	}

	var checks []Check
	for _, s := range f.list("check") {
		c, herr := parseCheckFlag(s)
		if herr != nil {
			return nil, herr
		}
		checks = append(checks, c)
	}
	for _, s := range f.list("guard") {
		c := Check{BlockCommand: s, Instead: f.str("instead", "")}
		if err := c.validate(); err != nil {
			return nil, usageErr("--guard "+visibleSource(s+": "+err.Error()), "")
		}
		checks = append(checks, c)
	}
	if t := f.str("test", ""); t != "" {
		checks = append(checks, Check{Command: t})
	}

	l := &Lesson{Scope: scope, Status: "verified", LearnedBy: gitUser(r.Root)}
	var rp replay
	var cand *Candidate
	var full string // the fix
	rule, fix := f.str("rule", ""), ""
	if rule == "" && finding != "" {
		rule = tidyRule(finding)
	}

	guardOnly := false // a guard from the recorded command, with no commit claimed
	if learnsFromSession(f) {
		var herr *HSError
		cand, herr = pickCandidate(r, f.pos)
		if herr != nil {
			return nil, herr
		}
		if cand == nil {
			return nil, &HSError{Code: "SC070", Exit: 2, Message: "No lesson candidate from your agent hooks",
				Why: "Candidates come from corrections in Claude Code or Codex sessions (scar hooks install).",
				Fix: []string{"Name the evidence: scar learn --from-commit <sha> --rule \"<text>\""}}
		}
		if tree := worktreeOf(r); cand.Tree != tree {
			where := "the main checkout"
			if cand.Tree != "" {
				where = "worktree " + visible(cand.Tree)
			}
			return nil, &HSError{Code: "SC070", Exit: 2, Message: "This candidate came from " + where + "; run scar learn --from-session there",
				Why: "Its fix commit is on that work tree's branch, and its edited files are that work tree's.",
				Fix: []string{sessionFix("cd to that work tree, then ", cand.ID, "")}}
		}
		u.Line("%s Correction  %s %s, turn %d: %q", u.sym("●"), agentName(cand.Agent), shortSession(cand.Session), cand.Turn, cand.Text)
		// A guard is the recorded command. It does not need a commit, and it does not prove files changed.
		if len(checks) > 0 && onlyGuards(checks) {
			guardOnly = true
			if rule == "" {
				if at := hiddenAt(tidyRule(redact(stripRuleLabels(cand.Text))), false, true); at != "" {
					return nil, usageErr("The rule has a hidden character, "+at,
						"The rule comes from the correction: pass --rule \"<text>\"")
				}
				rule = tidyRule(redact(stripRuleLabels(cand.Text)))
			}
			rp.bad, rp.good = cand.Bad, cand.Good
			l.Evidence = []Evidence{{Correction: correctionRef(cand)}}
			if fix == "" {
				fix = "the command the hook recorded"
			}
		} else {
			sha := fixCommitAfter(r.Root, cand.At, r.touched(cand.Session))
			if sha == "" {
				dirty, _ := git(r.Root, "status", "--porcelain")
				why := "A code check compares the commit before the fix with the fix,\nand no commit was made after the correction."
				if d := lines(dirty); len(d) > 0 {
					why = "A code check compares the commit before the fix with the fix, and\n" + visible(strings.TrimSpace(d[0][2:])) + " still has uncommitted changes."
				}
				return nil, &HSError{Code: "SC014", Exit: 1, Message: "The fix is not committed yet", Why: why,
					Fix:  []string{"Commit the fix, then name it: scar learn --from-commit <sha> --rule \"<text>\""},
					Note: "The candidate is kept for 14 days"}
			}
			if full, herr = resolveCommit(r.Root, sha); herr != nil {
				return nil, herr
			}
			// The correction is not written into a lesson here. A hidden character in it is still refused.
			if rule == "" {
				if at := hiddenAt(tidyRule(redact(stripRuleLabels(cand.Text))), false, true); at != "" {
					return nil, usageErr("The rule has a hidden character, "+at,
						"The rule comes from the correction or the commit subject: pass --rule \"<text>\"")
				}
			}
			// HEAD moving is not a record of who committed. Replay of trees is scar learn --from-commit.
			return nil, &HSError{Code: "SC014", Exit: 1, Message: "This session did not record " + short(full),
				Why:  "Commit " + short(full) + " is on this branch after the correction.\nScarcheck does not treat a commit as this session's because HEAD moved.\nA terminal commit and another session's commit look the same, so this command will not mark a code check verified from it.",
				Fix:  []string{"If that commit is the one you mean: scar learn --from-commit " + short(full) + " --rule \"<text>\""},
				Note: "The candidate is kept. A guard is separate: scar learn --from-session --guard '<regex>' checks the recorded command and does not replay files."}
		}
	} else {
		ref := f.str("from-commit", "HEAD")
		if full, herr = resolveCommit(r.Root, ref); herr != nil {
			return nil, herr
		}
		rp = replay{after: full, label: short(full) + "^"}
		l.Evidence = []Evidence{{Commit: short(full)}}
		if len(checks) == 0 {
			checks = draftFromCommit(r, full)
		}
	}
	var subject string
	if !guardOnly {
		if rp.before, herr = parentOf(r.Root, full); herr != nil {
			return nil, herr
		}
		subject, _ = git(r.Root, "log", "-1", "--format=%s", rp.after)
		subject = strings.TrimSpace(subject) // git keeps trailing Unicode spaces; wireBody trims before it redacts
		u.Line("%s Fix         %s %s", u.sym("●"), short(rp.after), visible(subject))
		l.Evidence[0].Commit += " " + subject
		if rule == "" {
			rule = tidyRule(redact(stripRuleLabels(subject)))
		}
		if fix == "" {
			fix = subject
		}
	}
	l.Rule = redact(rule)
	if strings.TrimSpace(l.Rule) == "" { // a subject like "fix:" leaves nothing, and an empty rule fails every later load
		hint := "Pass a --rule with text"
		if f.str("rule", "") == "" {
			hint = "The rule comes from the correction or the commit subject: pass --rule \"<text>\""
		}
		return nil, usageErr("The rule is empty", hint)
	}
	fix = stripFixLabel(redact(fix))
	if guardOnly {
		l.Body = "A guard from a command the hook recorded. This is not a replay of a commit or of repository files.\n\n"
	} else {
		l.Body = "Learned from " + short(rp.after) + ": " + subject + "\n\n"
	}
	if finding != "" || verifiedBy != "" {
		if finding != "" {
			l.Body += "Found in review: " + finding + "\n"
		}
		if verifiedBy != "" {
			l.Body += "Verified by: " + verifiedBy + "\n"
		}
		l.Body += "\n"
	}
	l.Body += "Fix: " + fix
	// A pasted soft hyphen would hide in every rules file the lesson reaches.
	// bodyNoSubjects drops the subject lines, so an emoji in a commit subject never blocks.
	if at := hiddenAt(l.Rule, false, true); at != "" {
		hint := "Retype it, or paste it as plain text"
		if f.str("rule", "") == "" { // made from the correction or the commit subject
			hint = "The rule comes from the correction or the commit subject: pass --rule \"<text>\""
		}
		return nil, usageErr("The rule has a hidden character, "+at, hint)
	}
	if at := hiddenAt(bodyNoSubjects(l), true, true); at != "" {
		return nil, usageErr("The fix text has a hidden character, "+at, "Retype it, or paste it as plain text")
	}
	u.Line("%s Rule        %s", u.sym("✓"), visibleSource(l.Rule))
	u.Line("%s Fix text    %s", u.sym("✓"), visibleSource(fix)) // the commit subject, which the hidden-character check skips
	if finding != "" {
		u.Line("%s Finding     %s", u.sym("✓"), visible(finding))
	}
	if verifiedBy != "" {
		u.Line("%s Verified by %s", u.sym("✓"), visible(verifiedBy))
	}
	for _, c := range checks {
		label := "Check"
		if c.Kind() == "block-command" {
			label = "Guard"
		}
		u.Line("%s %-11s %s %s", u.sym("✓"), label, c.Kind(), visibleSource(c.Arg()))
		if c.Instead != "" {
			u.Line("  %-11s %s", "Instead", visibleSource(c.Instead))
		}
	}
	n, err := nextLessonNumber(r) // before the prompt: no point approving a lesson that cannot be saved
	if err != nil {
		return nil, refusalErr("SC020", "", err)
	}
	if n > maxLessonNum {
		return nil, idCapErr()
	}
	l.ID = fmt.Sprintf("L-%03d", n)
	l.ReviewAfter = time.Now().AddDate(0, 0, days).Format("2006-01-02")
	if err := r.lessonRoom(map[string]int{l.ID + ".md": len(l.Marshal())}); err != nil {
		return nil, refusalErr("SC020", "", err)
	}
	if !f.has("yes") {
		if !u.interactive() {
			return nil, needInput("--yes")
		}
		if !u.Ask(fmt.Sprintf("Save as a %s lesson for %s?", scope, visible(r.Cfg.Repo))) {
			u.Line("Nothing was written.")
			return nil, nil
		}
	}

	if len(checks) == 0 || f.has("draft") {
		l.Status, l.ProposedChecks = "draft", checks
		taken, err := createUncancelled(r, l)
		if err != nil {
			return nil, repoWriteErr(err)
		}
		why := "Saved without verifying (--draft)."
		if len(checks) == 0 {
			why = "Scarcheck could not draft a check from this evidence."
		}
		u.Line("%s Saved as draft %s · %s%s", u.sym("○"), l.ID, relTo(r.home(), l.Path), takenNote(l, taken))
		if len(checks) == 0 {
			return lessonData(l), &HSError{Code: "SC010", Exit: 1, Message: "Not verified: there is no check", Why: why,
				Fix: []string{"Add one, like --check grep:<regex> or --check file-absent:<path>, then scar lessons verify " + l.ID}}
		}
		return lessonData(l), nil
	}
	// A guard needs the session's bad command to replay; without one it stays proposed
	// and the other checks verify on their own (as scar lessons verify does).
	var unproven []Check
	if rp.bad == "" {
		var code []Check
		for _, c := range checks {
			if c.Kind() == "block-command" {
				unproven = append(unproven, c)
			} else {
				code = append(code, c)
			}
		}
		if len(code) > 0 {
			checks = code
		} else {
			unproven = nil // only guards: verify reports SC010
		}
	}
	proof, replays, herr := verify(g, r, l, checks, rp)
	if herr != nil {
		l.Status, l.ProposedChecks = "draft", append(checks, unproven...)
		taken, err := createUncancelled(r, l)
		if err != nil {
			return nil, repoWriteErr(err)
		}
		fix := slices.Clone(herr.Fix) // a replay or a check that could not run keeps its own way out (a fill's SC002, SC012, SC015, the tool's)
		if len(fix) == 0 {
			fix = []string{"Fix the check in " + relTo(r.home(), l.Path)}
		}
		fix[len(fix)-1] += ", then scar lessons verify " + l.ID
		herr.Fix = append([]string{"Saved as draft " + l.ID + takenNote(l, taken) + ". Drafts stay out of rules files and never block."}, fix...)
		return replayData(l, replays), herr
	}
	l.Checks, l.ProposedChecks, l.Proof = checks, unproven, proof
	for _, c := range unproven {
		u.Warn("Guard "+visibleSource(c.Arg())+" stays proposed", "There is no recorded session command to replay it against, so it does not block yet.")
	}
	taken, err := createUncancelled(r, l)
	if err != nil {
		return nil, repoWriteErr(err)
	}
	trustReplayed(u, r, l.ID, checks, f.has("yes"))
	if cand != nil {
		appendJSONL(r, ".scarcheck/state/candidates.jsonl", Candidate{ID: cand.ID, Dismissed: true}) // learned, not suggested again
	}
	u.Out("%s %s verified · %s%s", u.sym("✓"), l.ID, relTo(r.home(), l.Path), takenNote(l, taken))
	if f.has("compile") {
		return replayData(l, replays), runCompile(g, r, compileOpts{budget: r.Cfg.Compile.Budget})
	}
	u.Hint("scar compile to write it into %s", plural(len(r.Cfg.Compile.Targets), "rules file", "rules files"))
	return replayData(l, replays), nil
}

// onlyGuards is a lesson whose checks are all command guards. That is the recorded command, not a tree.
func onlyGuards(checks []Check) bool {
	for _, c := range checks {
		if c.Kind() != "block-command" {
			return false
		}
	}
	return true
}

// learnsFromSession: scar learn takes a session's candidate, not a named commit.
func learnsFromSession(f *flags) bool {
	return f.has("from-session") || (f.str("from-commit", "") == "" && f.str("test", "") == "")
}

// reviewText is --finding or --verified-by (section 11 of docs/specs/workspace.md): one line of at
// most 200 runes after redact, with no hidden character, and only with --from-commit. scar checks
// its form, never its truth: the proof is the replay.
func reviewText(f *flags, name string) (string, *HSError) {
	if !f.has(name) {
		return "", nil
	}
	if !f.has("from-commit") {
		return "", usageErr("--"+name+" needs --from-commit", "scar learn --from-commit <sha> --"+name+" \"<text>\"")
	}
	v := strings.TrimSpace(f.str(name, ""))
	switch {
	case v == "":
		return "", usageErr("--"+name+" needs text", "")
	case strings.ContainsAny(v, "\n\r"):
		return "", usageErr("--"+name+" must be one line", "Pass the title only, on one line")
	}
	v = redact(v)
	if n := utf8.RuneCountInString(v); n > 200 {
		return "", usageErr(fmt.Sprintf("--%s is %d characters; it takes at most 200", name, n), "Shorten it to the finding's title")
	}
	if at := hiddenAt(v, false, true); at != "" {
		return "", usageErr("--"+name+" has a hidden character, "+at, "Retype it, or paste it as plain text")
	}
	return v, nil
}

// sessionFix is a Fix line that runs scar learn --from-session arg between the plain texts before
// and after, built as fixLine builds one: arg quoted with shQuote, the line shown through
// visibleSource. An arg visible would escape gets no runnable line: <id> stands in, and the line
// names the arg through visible.
func sessionFix(before, arg, after string) string {
	if visible(arg) != arg {
		return before + "scar learn --from-session <id>" + after + ", where <id> is " + visible(arg)
	}
	return visibleSource(before + "scar learn --from-session " + shQuote(arg) + after)
}

// commitID is what --from-commit takes at a workspace root: a commit's sha of 12 to 64 hex
// characters, never a ref name. A 7-character id is cheap to match in a clone someone else controls.
var commitID = regexp.MustCompile(`^[0-9a-fA-F]{12,64}$`)

// learnRepo is the repo scar learn works in. At a folder with no home (section 6 of
// docs/specs/workspace.md), --from-commit names a sha, and the one set-up home below that holds
// it is the repo, as with -C <repo>; --from-session keeps the folder's error.
func learnRepo(g *Global, f *flags) (*Repo, *HSError) {
	h, err := findHome(g.dir)
	if err != nil || h.way != noHome && h.way != outerHome || learnsFromSession(f) {
		return openRepo(g.dir)
	}
	if h.way == outerHome {
		// Step 2 decides an outer candidate: an outer index that does not track the folder (SC003)
		// leaves it with no home.
		if r, herr := openRepo(g.dir); herr == nil || herr.Code != "SC003" {
			return r, herr
		}
	}
	root, err := resolveLink(g.dir)
	if err != nil {
		return openRepo(g.dir)
	}
	found, stopped, err := scanRepos(root, false)
	if stopped {
		g.ui.Warn(fmt.Sprintf("Stopped looking for repos after %d folders; run it in a smaller folder", scanMax), "")
	}
	// The work trees of one home are asked once, its main checkout first.
	byHome := map[fileID]scannedRepo{}
	var homes []fileID
	for _, s := range found {
		if s.err != nil {
			continue
		}
		old, seen := byHome[s.homeID]
		if !seen {
			homes = append(homes, s.homeID)
		}
		if !seen || s.tree == s.home && old.tree != old.home {
			byHome[s.homeID] = s
		}
	}
	if err != nil || len(homes) == 0 {
		return openRepo(g.dir)
	}
	sha := f.str("from-commit", "")
	if !commitID.MatchString(sha) {
		var fix []string
		for i, id := range homes {
			if i == rootMax {
				fix = append(fix, fmt.Sprintf("and %d more", len(homes)-rootMax))
				break
			}
			fix = append(fix, fixLine(byHome[id].tree, typedLine))
		}
		return nil, &HSError{Code: "SC070", Exit: 2, Message: "At a workspace root, pass at least 12 characters of the commit's sha, or run it with -C <repo>",
			Why: "A ref name such as HEAD or a branch names a commit in every repo below " + visible(tilde(root)) + ", and a shorter id can match a commit in a repo someone else controls.", Fix: fix}
	}
	type holder struct {
		r    *Repo
		tree string
		full string
	}
	var held []holder
	for _, id := range homes {
		s := byHome[id]
		r, herr := openScanned(s)
		if herr != nil {
			g.ui.Warn(visible(filepath.ToSlash(relTo(root, s.tree)))+" was not searched: "+herr.Message, "")
			continue
		}
		if full, err := git(r.Root, "rev-parse", "--verify", "-q", sha+"^{commit}"); err == nil && full != "" {
			held = append(held, holder{r, s.tree, full})
		} else if herr := gitHSError(err); exitCode(err) != 1 && herr != nil {
			g.ui.Warn(visible(filepath.ToSlash(relTo(root, s.tree)))+" was not searched: "+herr.Message, "")
		}
	}
	switch len(held) {
	case 0:
		return nil, &HSError{Code: "SC012", Exit: 2, Message: "Cannot find " + sha + " in any set-up repo below " + visible(tilde(root)),
			Why: "No set-up repo below this folder holds that commit.", Fix: []string{"git fetch in the repo that should hold it, or check the sha"}}
	case 1:
		g.ui.Line("%s Found %s in %s", g.ui.sym("✓"), short(held[0].full), visible(filepath.ToSlash(relTo(root, held[0].tree))))
		return held[0].r, nil
	}
	var paths, fix []string
	for _, h := range held {
		paths = append(paths, visible(filepath.ToSlash(relTo(root, h.tree))))
		fix = append(fix, fixLine(h.tree, typedLine))
	}
	return nil, &HSError{Code: "SC070", Exit: 2, Message: short(held[0].full) + " is in " + plural(len(held), "repo", "repos") + " here",
		Why: "Pick the repo whose history holds the fix:\n" + strings.Join(paths, "\n"), Fix: fix}
}

// createUncancelled creates the new lesson l unless a signal came, as saveUncancelled saves one.
func createUncancelled(r *Repo, l *Lesson) (taken string, err error) {
	afterCancel()
	return createLesson(r, l)
}

// maxIDTries is how many ids a new lesson tries before SC001.
const maxIDTries = 50

// createLesson saves the new lesson l under its id without replacing a file (section 9 of
// docs/specs/workspace.md). When another run took the id meanwhile, l takes the next free number,
// is rendered again and tried again; taken is the id it had first when that changed.
func createLesson(r *Repo, l *Lesson) (taken string, err error) {
	first := l.ID
	for try := 0; try < maxIDTries; try++ {
		l.Path = r.dir("lessons", l.ID+".md")
		data := l.Marshal()
		if err := r.lessonRoom(map[string]int{l.ID + ".md": len(data)}); err != nil {
			return "", err
		}
		d, err := r.homeFiles()
		if err != nil {
			return "", err
		}
		err = d.createIn(filepath.ToSlash(relTo(r.home(), l.Path)), data, 0o644)
		switch {
		case err == nil && l.ID != first:
			return first, nil
		case !errors.Is(err, fs.ErrExist):
			return "", err
		}
		n, err := nextLessonNumber(r)
		if err != nil {
			return "", err
		}
		n = max(n, l.Num()+1)
		if n > maxLessonNum {
			return "", idCapErr()
		}
		l.ID = fmt.Sprintf("L-%03d", n)
	}
	return "", &HSError{Code: "SC001", Exit: 2, Message: fmt.Sprintf("No free lesson id after %d tries", maxIDTries),
		Why: "Other runs kept taking the next lesson id while this one saved.", Fix: []string{"Run it again once the other scar learn runs are done"}}
}

// takenNote is the done line's note when l's id changed while it was saved.
func takenNote(l *Lesson, taken string) string {
	if taken == "" {
		return ""
	}
	return " · saved as " + l.ID + " (" + taken + " was taken meanwhile)"
}

// trustReplayed records the command checks among checks that ran in the replay as trusted on this
// machine, each after a yes from the person at the terminal (section 10 of
// docs/specs/workspace.md). With --yes (yes), --no-input, no terminal or in an agent shell it
// records none and says how a person trusts each.
func trustReplayed(u *UI, r *Repo, id string, checks []Check, yes bool) {
	have := r.trustedCommands()
	ask := !yes && !u.noInput && !inAgentShell()
	for _, c := range checks {
		h := commandHash(c.Command)
		if c.Kind() != "command" || have[h] {
			continue
		}
		have[h] = true // a command two checks name is asked about once
		if ask && u.askTrust(c.Command) {
			warnTrust(u, id, r.trust([]Check{c}))
			continue
		}
		u.Warn(id+" has a command check that is not trusted on this machine: "+visibleSource(c.Command),
			"A person trusts it by running scar lessons verify "+id+" in a terminal outside the agent app.")
	}
}

func inChecks(list []Check, c Check) bool {
	for _, x := range list {
		if x.Kind() == c.Kind() && x.Arg() == c.Arg() {
			return true
		}
	}
	return false
}

func lessonData(l *Lesson) map[string]any {
	return map[string]any{"id": l.ID, "status": l.Status, "rule": l.Rule, "file": l.Path}
}

func agentName(a string) string {
	switch a {
	case "claude-code":
		return "Claude Code"
	case "codex":
		return "Codex"
	}
	return a
}

func gitUser(root string) string {
	s, _ := git(root, "config", "--get", "user.email")
	return s
}

// correctionRef names the correction in a lesson's evidence, with the full session id.
func correctionRef(c *Candidate) string {
	return fmt.Sprintf("%s session %s, turn %d", agentName(c.Agent), c.Session, c.Turn)
}

// pickCandidate finds an open candidate by id or session prefix, or the newest one, of r's own
// work tree first. A prefix that fits more than one session is an error, not a guess.
func pickCandidate(r *Repo, pos []string) (*Candidate, *HSError) {
	var open []*Candidate
	for _, c := range r.loadCandidates() {
		// A candidate nobody turned into a lesson within 14 days is dropped, so old ones stop coming back.
		if !c.Dismissed && (c.At.IsZero() || time.Since(c.At) < 14*24*time.Hour) {
			open = append(open, c)
		}
	}
	if len(pos) == 0 {
		if len(open) == 0 {
			return nil, nil
		}
		tree := worktreeOf(r)
		for i := len(open) - 1; i >= 0; i-- {
			if open[i].Tree == tree {
				return open[i], nil
			}
		}
		return open[len(open)-1], nil
	}
	var hit *Candidate
	sessions := map[string]bool{}
	for _, c := range open {
		if c.ID == pos[0] {
			return c, nil
		}
		if strings.HasPrefix(c.Session, pos[0]) {
			hit = c // the newest wins within one session
			sessions[c.Session] = true
		}
	}
	if len(sessions) > 1 {
		var ids []string
		for s := range sessions {
			ids = append(ids, shortSession(s))
		}
		sort.Strings(ids)
		return nil, &HSError{Code: "SC070", Exit: 2, Message: visible(pos[0]) + " matches candidates from " + plural(len(sessions), "session", "sessions"),
			Why: "Sessions " + visible(strings.Join(ids, ", ")) + " start with it.", Fix: []string{"Pass more of the session id, or a candidate id from scar status"}}
	}
	return hit, nil
}

// --- scar lessons verify ---

func lessonsVerify(g *Global, r *Repo, ls []*Lesson, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"commit": true, "search-history": false})
	if perr != nil {
		return nil, perr
	}
	if f.has("search-history") {
		return nil, notBuilt("scar lessons verify --search-history")
	}
	if len(f.pos) != 1 {
		return nil, usageErr("scar lessons verify needs a lesson id", "scar lessons verify L-142")
	}
	l, herr := findLesson(ls, f.pos[0], r)
	if herr != nil {
		return nil, herr
	}
	checks := l.Checks
	if l.Status == "draft" {
		checks = append(append([]Check{}, l.Checks...), l.ProposedChecks...)
	}
	sha := f.str("commit", "")
	if sha == "" && l.Proof != nil {
		sha = l.Proof.After.Commit
	}
	if sha == "" && len(l.Evidence) > 0 {
		sha, _, _ = strings.Cut(l.Evidence[0].Commit, " ")
	}
	if sha == "" {
		return nil, usageErr(l.ID+" has no fix commit to replay", "scar lessons verify "+l.ID+" --commit <sha>")
	}
	full, herr := resolveCommit(r.Root, sha)
	if herr != nil {
		return nil, herr
	}
	parent, herr := parentOf(r.Root, full) // a root commit, or the last one a shallow clone holds
	if herr != nil {
		return nil, herr
	}
	subject, _ := git(r.Root, "log", "-1", "--format=%s", full)
	u := g.ui
	u.Line("%s Fix         %s %s", u.sym("●"), short(full), visible(subject))
	for _, c := range checks {
		label := "Check"
		if c.Kind() == "block-command" {
			label = "Guard"
		}
		u.Line("%s %-11s %s %s", u.sym("✓"), label, c.Kind(), visibleSource(c.Arg()))
	}
	rp := replay{before: parent, after: full, label: short(full) + "^"}
	// Guards replay against the session commands that drafted them, when there was a session.
	for _, c := range r.loadCandidates() {
		if len(l.Evidence) > 0 && l.Evidence[0].Correction == correctionRef(c) {
			rp.bad, rp.good = c.Bad, c.Good
		}
	}
	// Without the recorded session commands, guards keep the proof they got when learned.
	toVerify := checks
	var unproven []Check // guards of a draft that cannot be replayed now
	if rp.bad == "" {
		var code []Check
		for _, c := range checks {
			if c.Kind() != "block-command" {
				code = append(code, c)
			} else if l.Status == "draft" && !inChecks(l.Checks, c) {
				unproven = append(unproven, c)
			}
		}
		if len(code) > 0 {
			toVerify = code
		}
	}
	proof, replays, herr := verify(g, r, l, toVerify, rp)
	if herr != nil {
		if l.Status == "draft" && len(herr.Fix) == 0 { // a replay or a check that could not run keeps its own way out
			herr.Fix = []string{"Some rules have no reliable check. " + l.ID + " stays a draft: out of rules files, never blocks. Or archive it: scar lessons archive " + l.ID}
		}
		return replayData(l, replays), herr
	}
	if l.Status == "draft" {
		// A draft guard without its session commands was not replayed, so it stays proposed.
		var promote []Check
		for _, c := range l.ProposedChecks {
			if !inChecks(unproven, c) {
				promote = append(promote, c)
			}
		}
		l.Checks, l.ProposedChecks = append(l.Checks, promote...), unproven
		for _, c := range unproven {
			u.Warn("Guard "+visibleSource(c.Arg())+" stays proposed", "There is no recorded session command to replay it against, so it does not block yet.")
		}
	}
	l.Status, l.Proof = "verified", proof
	l.ReviewAfter = time.Now().AddDate(0, 0, 90).Format("2006-01-02")
	if err := saveUncancelled(r, l); err != nil {
		return nil, repoWriteErr(err)
	}
	trustReplayed(u, r, l.ID, l.Checks, false)
	u.Out("%s %s verified · review after %s", u.sym("✓"), l.ID, l.ReviewAfter)
	return replayData(l, replays), nil
}

// idCapErr: a lesson here reached L-999999, the id rule's last number.
// shortcut: no automatic way out; upgrade by renumbering into unused lower ids.
func idCapErr() *HSError {
	return &HSError{Code: "SC001", Exit: 2, Message: "No free lesson id below L-999999",
		Why: "Lesson ids are L- and up to 6 digits, and a lesson here is at L-999999.",
		Fix: []string{"Write the lesson file by hand in .scarcheck/lessons/ with an id no lesson uses (file name and id:)"}}
}

// learnedFrom is the body line scar learn --from-commit writes; it holds the commit subject.
var learnedFrom = regexp.MustCompile(`(?m)^Learned from [0-9a-f]+: .*\n*`)

// bodyNoSubjects is the lesson text without commit subjects in the body. It drops the
// "Learned from <sha>: <subject>" line and a line that is only a subject (the Fix: line of
// scar learn --from-commit). A line that only mentions the subject (a "wip" in the why text)
// stays, and so does a fix text the user wrote.
func bodyNoSubjects(l *Lesson) string {
	body := learnedFrom.ReplaceAllString(l.Body, "")
	for _, e := range l.Evidence {
		_, subj, _ := strings.Cut(strings.TrimSpace(e.Commit), " ")
		if subj = strings.TrimSpace(subj); subj == "" {
			continue
		}
		var keep []string
		for _, ln := range strings.Split(body, "\n") {
			// The default fix line is the subject without its "fix:" label, so compare without it.
			if t := stripFixLabel(strings.TrimPrefix(strings.TrimSpace(ln), "Fix:")); t != stripFixLabel(subj) && t != stripFixLabel(redact(subj)) {
				keep = append(keep, ln)
			}
		}
		body = strings.Join(keep, "\n")
	}
	return strings.TrimSpace(body)
}
