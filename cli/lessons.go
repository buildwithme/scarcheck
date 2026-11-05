package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

var stateSym = map[string]string{"verified": "✓", "draft": "○", "conflict": "⇄", "stale": "!", "failing": "✗", "archived": "-"}
var attention = map[string]int{"conflict": 0, "failing": 1, "stale": 2, "draft": 3, "verified": 4, "archived": 5}

func cmdLessons(g *Global, args []string) (any, *HSError) {
	if len(args) == 0 {
		args = []string{"ls"}
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "ls", "list", "show", "verify", "archive", "restore":
	case "edit", "export", "import":
		return nil, notBuilt("hs lessons " + sub)
	default:
		return nil, usageErr("Unknown subcommand lessons "+visible(sub), closest(sub, []string{"ls", "show", "edit", "verify", "archive", "restore", "export", "import"}))
	}
	r, herr := openRepo(g.dir)
	if herr != nil {
		return nil, herr
	}
	ls, err := r.loadLessons()
	if err != nil {
		return nil, lessonErr(err)
	}
	switch sub {
	case "show":
		return lessonsShow(g, r, ls, rest)
	case "verify":
		return lessonsVerify(g, r, ls, rest)
	case "archive", "restore":
		return lessonsArchive(g, r, ls, sub, rest)
	}
	return lessonsList(g, r, ls, rest)
}

func lessonsList(g *Global, r *Repo, ls []*Lesson, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"state": true, "scope": true, "repo": true, "by": true, "sort": true, "all": false})
	if perr != nil {
		return nil, perr
	}
	if f.has("repo") || f.has("all") {
		return nil, notBuilt("hs lessons ls --repo/--all (needs sync)")
	}
	markFailing(r, ls)
	states := map[string]bool{}
	for _, s := range f.list("state") {
		if _, ok := stateSym[s]; !ok {
			return nil, usageErr("Unknown state "+visible(s), "States: verified, draft, stale, conflict, failing, archived")
		}
		states[s] = true
	}
	caught := map[string]int{}
	last := map[string]time.Time{}
	for _, e := range r.events() {
		if e.Type == "caught" {
			caught[e.Lesson]++
			last[e.Lesson] = e.At
		}
	}
	var out []*Lesson
	for _, l := range ls {
		if len(states) > 0 && !states[l.State] {
			continue
		}
		if len(states) == 0 && l.State == "archived" {
			continue
		}
		if s := f.str("scope", ""); s != "" && l.Scope != s {
			continue
		}
		if b := f.str("by", ""); b != "" && l.LearnedBy != b {
			continue
		}
		out = append(out, l)
	}
	switch key := f.str("sort", "caught"); key {
	case "caught":
		sort.SliceStable(out, func(i, j int) bool {
			a, b := out[i], out[j]
			if attention[a.State] != attention[b.State] {
				return attention[a.State] < attention[b.State]
			}
			return caught[a.ID] > caught[b.ID]
		})
	case "recent":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Num() > out[j].Num() })
	case "id":
	default:
		return nil, usageErr("Unknown sort key "+visible(key), "Keys: caught, recent, id")
	}
	u := g.ui
	var rows []map[string]any
	counts := map[string]int{}
	if len(out) == 0 {
		u.Result("No lessons yet")
		u.Hint("hs learn --from-commit <sha> records the first one")
		return []map[string]any{}, nil
	}
	u.Result("%-6s %-11s %-9s %6s  %s", "ID", "STATE", "SCOPE", "CAUGHT", "RULE")
	for _, l := range out {
		counts[l.State]++
		c := fmt.Sprint(caught[l.ID])
		if l.State == "draft" {
			c = "-"
		}
		scope := l.Scope
		if scope == "repo" {
			scope = r.Cfg.Repo
		}
		rule := l.Rule
		if rr := []rune(rule); len(rr) > 44 {
			rule = string(rr[:43]) + "…"
		}
		u.Result("%-6s %s %-9s %-9s %6s  %s", l.ID, u.sym(stateSym[l.State]), l.State, trunc(visible(scope), 9), c, visibleSource(rule))
		rows = append(rows, map[string]any{"id": l.ID, "state": l.State, "scope": l.Scope, "caught": caught[l.ID], "rule": l.Rule, "note": l.Note})
	}
	parts := []string{fmt.Sprintf("%d apply here", len(out))}
	for _, s := range []string{"verified", "conflict", "failing", "stale", "draft", "archived"} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	u.Result("%s", strings.Join(parts, " · "))
	return rows, nil
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func lessonsShow(g *Global, r *Repo, ls []*Lesson, args []string) (any, *HSError) {
	f, perr := parseFlags(args, nil)
	if perr != nil {
		return nil, perr
	}
	if len(f.pos) != 1 {
		return nil, usageErr("hs lessons show needs a lesson id", "hs lessons show L-142")
	}
	l, herr := findLesson(ls, f.pos[0], r)
	if herr != nil {
		return nil, herr
	}
	markFailing(r, []*Lesson{l})
	u := g.ui
	scope := l.Scope
	if scope == "repo" {
		scope = "repo " + r.Cfg.Repo
	}
	u.Result("%s · %s %s · %s", l.ID, u.sym(stateSym[l.State]), l.State, visible(scope))
	u.Result("%s", visibleSource(l.Rule))
	if l.Note != "" {
		u.Result("%s held back: %s", u.sym("!"), visible(l.Note))
	}
	u.Result("")
	// field prints v line by line; callers escape the repo's text in v.
	field := func(k, v string) {
		for i, ln := range strings.Split(v, "\n") {
			if i == 0 {
				u.Result("%-9s %s", k, ln)
			} else {
				u.Result("%-9s %s", "", ln)
			}
		}
	}
	// Lesson text keeps its line breaks: each line is escaped on its own.
	lessonText := func(s string) string {
		ls := strings.Split(s, "\n")
		for i, l := range ls {
			ls[i] = visibleSource(l)
		}
		return strings.Join(ls, "\n")
	}
	if w := l.Why(); w != "" {
		field("why", lessonText(w))
	}
	if fx := l.Fix(); fx != "" {
		field("fix", lessonText(fx))
	}
	for i, c := range l.Checks {
		k, where := "checks", "pre-commit, CI"
		if c.Kind() == "block-command" {
			k, where = "guard", "Claude Code, Codex"
		} else if c.Kind() == "command" {
			where = "CI"
		}
		if i > 0 && k == "checks" {
			k = ""
		}
		field(k, fmt.Sprintf("%-14s %s  %s", c.Kind(), visibleSource(c.Arg()), where))
	}
	for i, c := range l.ProposedChecks {
		k := "proposed"
		if i > 0 {
			k = ""
		}
		field(k, fmt.Sprintf("%-14s %s  never runs until verified", c.Kind(), visibleSource(c.Arg())))
	}
	if p := l.Proof; p != nil {
		when := p.VerifiedAt
		if t, err := time.Parse(time.RFC3339, p.VerifiedAt); err == nil {
			when = t.Local().Format("Jan 2")
		}
		before := p.Before.Commit
		if before == "" {
			before = p.After.Commit + "^"
		}
		field("proof", fmt.Sprintf("%s %s fails · %s %s passes · verified %s", u.sym("✗"), visible(before), u.sym("✓"), visible(p.After.Commit), visible(when)))
	}
	var ev []string
	for _, e := range l.Evidence {
		if e.Commit != "" {
			ev = append(ev, "commit "+visible(e.Commit))
		}
		if e.Correction != "" {
			ev = append(ev, visibleSource(e.Correction))
		}
	}
	if len(ev) > 0 {
		field("evidence", strings.Join(ev, "\n"))
	}
	n, last := 0, Event{}
	for _, e := range r.events() {
		if e.Type == "caught" && e.Lesson == l.ID {
			n++
			last = e
		}
	}
	if n > 0 {
		field("caught", fmt.Sprintf("%s · last %s, %s", plural(n, "repeat", "repeats"), ago(last.At), agentName(last.Source)))
	}
	by := l.LearnedBy
	if by == "" {
		by = "unknown"
	}
	if l.ReviewAfter != "" {
		by += " · review after " + l.ReviewAfter
	}
	field("by", visible(by))
	if l.ArchivedReason != "" {
		field("archived", visibleSource(l.ArchivedReason))
	}
	field("file", visible(relTo(r.home(), l.Path)))
	return map[string]any{"id": l.ID, "state": l.State, "rule": l.Rule, "scope": l.Scope, "checks": l.Checks,
		"proposed_checks": nonNil(l.ProposedChecks), "proof": l.Proof, "evidence": nonNil(l.Evidence), "caught": n,
		"review_after": l.ReviewAfter, "file": relTo(r.home(), l.Path)}, nil
}

func lessonsArchive(g *Global, r *Repo, ls []*Lesson, sub string, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"reason": true})
	if perr != nil {
		return nil, perr
	}
	if len(f.pos) != 1 {
		return nil, usageErr("hs lessons "+sub+" needs a lesson id", "hs lessons "+sub+" L-142")
	}
	l, herr := findLesson(ls, f.pos[0], r)
	if herr != nil {
		return nil, herr
	}
	u := g.ui
	if sub == "archive" {
		reason := f.str("reason", "")
		if reason == "" {
			return nil, usageErr("hs lessons archive needs a reason", "hs lessons archive "+l.ID+" --reason \"<text>\"")
		}
		l.Status, l.ArchivedReason = "archived", reason
		if err := r.saveLesson(l); err != nil {
			return nil, repoWriteErr(err)
		}
		u.Out("%s Archived %s %s", u.sym("✓"), l.ID, visibleSource(l.Rule))
		u.Out("  Leaves rules files at the next compile, checks stop.")
		u.Hint("Undo: hs lessons restore %s", l.ID)
		return lessonData(l), nil
	}
	if l.Status != "archived" {
		u.Out("%s %s is not archived, nothing changed", u.sym("✓"), l.ID)
		return lessonData(l), nil
	}
	l.ArchivedReason = ""
	l.Status = "verified"
	if l.Proof == nil {
		l.Status = "draft"
	}
	if err := r.saveLesson(l); err != nil {
		return nil, repoWriteErr(err)
	}
	u.Out("%s Restored %s as %s", u.sym("✓"), l.ID, l.Status)
	u.Hint("hs compile to put it back in rules files")
	return lessonData(l), nil
}

// --- hs init ---

var agentFiles = []struct {
	target, name string
	paths        []string
}{
	{"claude-code", "Claude Code", []string{".claude", "CLAUDE.md", "~/.claude"}},
	{"codex", "Codex", []string{"AGENTS.md", ".codex", "~/.codex"}},
	{"cursor", "Cursor", []string{".cursor"}},
	{"cline", "Cline", []string{".clinerules"}},
	{"copilot", "Copilot", []string{".github/copilot-instructions.md"}},
}

// detectAgents lists the agents whose files exist in the repo (links followed inside it) or the
// home folder, with display names. A file the layer refuses does not count. hs init and hs hooks
// install both use it.
func detectAgents(root string) (targets, names []string) {
	d, _ := (&Repo{Root: root}).files()
	for _, a := range agentFiles {
		for _, p := range a.paths {
			var err error
			if rel, ok := strings.CutPrefix(p, "~/"); ok {
				_, err = statHome(homeAgent, rel)
			} else {
				_, err = d.statIn(p, inRepoLinks)
			}
			if err == nil {
				targets, names = append(targets, a.target), append(names, a.name)
				break
			}
		}
	}
	return targets, names
}

func cmdInit(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"targets": true, "hooks": true, "no-hooks": false, "import": false,
		"no-import": false, "link": false, "yes": false, "local": false})
	if perr != nil {
		return nil, perr
	}
	if f.has("link") {
		return nil, notBuilt("hs init --link (needs sign-in)")
	}
	u := g.ui
	local := f.has("local")
	// A worktree that borrows its main checkout's home is set up: every worktree uses that home.
	if h, err := findHome(g.dir); err != nil {
		return nil, refusalErr("HS030", "", err)
	} else if h.way == borrowedHome {
		if _, herr := openRepo(g.dir); herr != nil {
			return nil, herr
		}
		u.Out("%s Already set up: %s (this worktree uses it)", u.sym("✓"), visible(tilde(h.home)))
		u.Hint("Missing a hook? hs hooks status")
		return map[string]any{"created": false}, nil
	}
	root, herr := repoRoot(g.dir)
	if herr != nil {
		return nil, herr
	}
	if local {
		// --local in a linked worktree sets up the main checkout, the home every worktree uses.
		if m := mainCheckoutOf(root); m != "" {
			if root, herr = repoRoot(m); herr != nil {
				return nil, herr
			}
		}
	}
	d, _ := (&Repo{Root: root}).files()
	if _, err := d.statIn(".hindsight/config.toml", noLinks); err == nil {
		r, herr := openRepo(root)
		if herr != nil {
			return nil, herr
		}
		files, err := r.lessonFiles()
		if err != nil {
			return nil, refusalErr("HS020", ".hindsight/lessons", err)
		}
		u.Out("%s Already set up: %s has .hindsight/ with %s", u.sym("✓"), visible(tilde(root)), plural(len(files), "lesson", "lessons"))
		u.Hint("Missing a hook? hs hooks status")
		return map[string]any{"created": false}, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, refusalErr("HS020", "", err)
	}
	if local {
		if herr := localOnlyChecks(root, !f.has("no-hooks")); herr != nil {
			return nil, herr
		}
	}
	branch := "" // a detached HEAD has none
	if ref, err := git(root, "symbolic-ref", "--quiet", "HEAD"); err == nil {
		branch = strings.TrimPrefix(ref, "refs/heads/")
	}
	u.Out("%s %-12s %s · %s", u.sym("✓"), "Git repo", visible(tilde(root)), visible(branch))

	var targets, names []string
	if t := f.str("targets", ""); t != "" {
		for _, n := range strings.Split(t, ",") {
			n = strings.TrimSpace(n)
			if _, ok := targetByName(n); !ok {
				return nil, unknownTarget(n)
			}
			targets = append(targets, n)
		}
	} else {
		targets, names = detectAgents(root)
		if len(targets) == 0 {
			targets, names = []string{"claude-code", "codex"}, []string{"none found, using Claude Code and Codex"}
		}
	}
	if names == nil {
		names = targets
	}
	u.Out("%s %-12s %s", u.sym("✓"), "Agents", strings.Join(names, ", "))
	// A local-only repo compiles into its workspace's rules files; with no workspace into none,
	// since its own are what its team reads (section 8 of docs/specs/workspace.md).
	compiled := targets
	if local {
		ws, err := workspaceOf(&Repo{Root: root, Home: root})
		if err != nil {
			return nil, refusalErr("HS030", "", err)
		}
		switch {
		case ws != "":
			u.Out("%s %-12s the workspace's, in %s", u.sym("✓"), "Rules files", visible(tilde(ws)))
		case f.str("targets", "") == "":
			compiled = nil
			u.Out("%s %-12s none: with no workspace, the repo's own rules files stay its team's", u.sym("✓"), "Rules files")
		}
	}

	repoName := filepath.Base(root)
	if url := originURL(root); url != "" {
		if s := hostedSlug(url); s != "" { // the slug hs sync uses; a private host's name stays out of it
			repoName = s
		}
	}
	quoted := make([]string, len(compiled))
	for i, t := range compiled {
		quoted[i] = fmt.Sprintf("%q", t)
	}
	cfg := fmt.Sprintf(`# Hindsight config. Docs: hs config --help
version = 1
repo = %q

[compile]
targets = [%s]
budget = 1500          # tokens for the lessons block in each rules file

[check]
timeout_ms = 3000      # per command check
precommit_commands = false

[hooks]
suggest = "on"         # "off" stops lesson suggestions at the end of agent turns

[guards]
fail = "open"          # "closed" blocks agent commands when hs cannot check them
agent_allow = false
`, repoName, strings.Join(quoted, ", "))
	// Every target is judged before the first write, so a refused one leaves nothing half set up.
	for _, t := range initTargets {
		if err := initTarget(d, t.rel, t.dir); err != nil {
			return nil, refusalErr("HS020", "", err)
		}
	}
	if initSeam != nil {
		initSeam()
	}
	if err := d.mkdirIn(".hindsight/lessons", 0o755); err != nil {
		return nil, repoWriteErr(err)
	}
	d.writeIn(".hindsight/lessons/.gitkeep", nil, 0o644, noLinks)
	if err := d.writeIn(".hindsight/config.toml", []byte(cfg), 0o644, noLinks); err != nil {
		return nil, repoWriteErr(err)
	}
	ignore := "state/\ncache/\nconfig.local.toml\n"
	if local {
		ignore = "*\n" // all of .hindsight/, this file too: nothing in it reaches the team
	}
	if err := d.writeIn(".hindsight/.gitignore", []byte(ignore), 0o644, noLinks); err != nil {
		return nil, repoWriteErr(err) // without it, prompts and commands in state/ could be committed
	}
	if err := ensureDir(&Repo{Root: root}, ".hindsight/state"); err != nil {
		return nil, repoWriteErr(err)
	}
	u.Out("%s %-12s .hindsight/config.toml, .hindsight/lessons/", u.sym("✓"), "Created")
	r, herr := openRepo(root)
	if herr != nil {
		return nil, herr
	}

	// Import bullets you already wrote as drafts. Your files are not changed.
	if !f.has("no-import") {
		found := existingRules(root)
		if len(found) > 0 {
			ok := f.has("import") || f.has("yes")
			if !ok && u.interactive() {
				ok = u.Ask(fmt.Sprintf("Import %s from your rules files as drafts?", plural(len(found), "rule", "rules")))
			}
			if ok {
				n, err := nextLessonNumber(r)
				if err != nil {
					return nil, refusalErr("HS020", "", err)
				}
				if n+len(found)-1 > maxLessonNum {
					return nil, idCapErr()
				}
				// All found rules or none: room for every draft before the first is saved.
				drafts, room := make([]*Lesson, len(found)), map[string]int{}
				for i, fr := range found {
					l := &Lesson{ID: fmt.Sprintf("L-%03d", n+i), Rule: fr.rule, Scope: "repo", Status: "draft", LearnedBy: gitUser(root),
						Body: "Imported from " + fr.where + "."}
					drafts[i], room[l.ID+".md"] = l, len(l.Marshal())
				}
				if err := r.lessonRoom(room); err != nil {
					return nil, refusalErr("HS020", "", err)
				}
				for _, l := range drafts {
					if _, err := createLesson(r, l); err != nil {
						return nil, repoWriteErr(err)
					}
				}
				u.Out("%s %-12s %s · they stay out of rules files until verified", u.sym("✓"), "Imported", plural(len(found), "draft", "drafts"))
			}
		}
	}

	if !f.has("no-hooks") {
		hooks := []string{}
		if h := f.str("hooks", ""); h != "" {
			for _, t := range strings.Split(h, ",") {
				if t = strings.TrimSpace(t); t == "ci" {
					u.Warn("Skipped the ci hook: it is not built yet", "Add hs check --ci to your CI workflow by hand")
				} else if t != "" {
					hooks = append(hooks, t)
				}
			}
		} else {
			for _, t := range targets {
				if t == "claude-code" || t == "codex" {
					hooks = append(hooks, t)
				}
			}
			hooks = append(hooks, "pre-commit")
		}
		if local && slices.Contains(hooks, "codex") {
			// Codex reads hooks from user-scope files only, which a local-only setup does not write.
			hooks = slices.DeleteFunc(hooks, func(t string) bool { return t == "codex" })
			u.Warn("Installed no Codex hooks: Codex reads them from your user folder, which --local does not change", "Install them yourself: hs hooks install codex")
		}
		ok := f.has("yes") || f.str("hooks", "") != ""
		if len(hooks) == 0 {
			ok = false
		} else if !ok && u.interactive() {
			ok = u.Ask("Install hooks for " + strings.Join(hooks, ", ") + "?")
		}
		switch {
		case ok && local:
			// Claude Code at --scope local, and the pre-commit hook only where git runs it and tracks nothing.
			lg := *g
			lg.dir = root
			for _, t := range hooks {
				var herr *HSError
				switch t {
				case "pre-commit":
					herr = installPreCommit(&lg, r, false, true)
				default:
					_, herr = cmdHooks(&lg, []string{"install", t, "--scope", "local"})
				}
				if herr != nil {
					return nil, herr
				}
			}
		case ok:
			if _, herr := cmdHooks(g, append([]string{"install"}, hooks...)); herr != nil {
				return nil, herr
			}
		default:
			later := "hs hooks install " + strings.Join(hooks, " ")
			if local {
				later = "hs hooks install claude-code --scope local, and hs hooks install pre-commit"
			}
			u.Hint("Install hooks later: %s", later)
		}
	}
	u.Line("")
	if local {
		u.Out("%s Local only: git ignores .hindsight/. Its lessons stay on this machine unless you run hs sync.", u.sym("✓"))
		return map[string]any{"created": true, "targets": nonNil(compiled), "repo": repoName, "local": true}, nil
	}
	u.Hint("Commit .hindsight/ so your team gets the same lessons")
	return map[string]any{"created": true, "targets": targets, "repo": repoName}, nil
}

// mainCheckoutOf is the main checkout of the linked worktree at root: the folder that holds its
// common dir .git, when the repo is not bare; "" for any other work tree.
func mainCheckoutOf(root string) string {
	gr, err := gitRepoOf(root)
	if err != nil || sameFile(gr.gitDir, gr.common) || filepath.Base(gr.common) != ".git" {
		return ""
	}
	if bare, _ := git(root, "config", "--get", "core.bare"); bare == "true" {
		return ""
	}
	return filepath.Dir(gr.common)
}

// localOnlyChecks are hs init --local's checks, all before anything is written: git tracks no file
// under .hindsight/, and, when the local Claude Code hooks go in, git ignores the file they go in.
func localOnlyChecks(root string, hooks bool) *HSError {
	out, err := git(root, "ls-files", "-z", "--", ".hindsight")
	if herr := gitHSError(err); herr != nil {
		return herr
	}
	if tracked := zsplit(out); len(tracked) > 0 {
		return &HSError{Code: "HS001", Exit: 2, Message: "This repo shares .hindsight/ through git, so it cannot be local only",
			Why: "git tracks " + visible(tracked[0]) + ".", Fix: []string{"Run hs init without --local"}}
	}
	if !hooks {
		return nil
	}
	if _, err := git(root, "check-ignore", "-q", "--", ".claude/settings.local.json"); exitCode(err) == 1 {
		return &HSError{Code: "HS001", Exit: 2, Message: "git does not ignore .claude/settings.local.json here, so Hindsight would add a file your team sees",
			Why: "hs init --local puts the Claude Code hooks there.", Fix: []string{"Add .claude/settings.local.json to .git/info/exclude, then run this again"}}
	} else if herr := gitHSError(err); herr != nil {
		return herr
	}
	return nil
}

// initSeam is a test seam: called once hs init judged its targets, before its first write.
var initSeam func()

// initTargets are what hs init makes, each a folder or a file.
var initTargets = []struct {
	rel string
	dir bool
}{{".hindsight", true}, {".hindsight/lessons", true}, {".hindsight/lessons/.gitkeep", false}, {".hindsight/config.toml", false},
	{".hindsight/.gitignore", false}, {".hindsight/state", true}, {".hindsight/state/.gitignore", false}}

// initTarget: rel, by noLinks, is missing or already the kind hs init makes there.
func initTarget(d *repoDir, rel string, dir bool) error {
	fi, err := d.statIn(rel, noLinks)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case dir && !fi.IsDir():
		return &fileRefused{rel, reasonOpen(syscall.ENOTDIR)}
	case !dir && !fi.Mode().IsRegular():
		return &fileRefused{rel, reasonNotRegular}
	}
	return nil
}

type foundRule struct{ rule, where string }

// existingRules finds bullet lines in rules files, outside the Hindsight block. Each is read with
// inRepoLinks, up to 1 MB; a folder (.clinerules can be one) is skipped silently, a refused file
// with a warning.
// shortcut: bullets only; upgrade to headings and paragraphs if imports miss real rules.
func existingRules(root string) []foundRule {
	var out []foundRule
	seen := map[string]bool{}
	d, _ := (&Repo{Root: root}).files()
	for _, file := range []string{"CLAUDE.md", "AGENTS.md", ".clinerules", ".github/copilot-instructions.md"} {
		data, err := d.readIn(file, 1<<20, inRepoLinks)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
			continue
		}
		if err != nil {
			noteRefused(err)
			continue
		}
		in := false
		for i, ln := range strings.Split(string(data), "\n") {
			switch {
			case strings.HasPrefix(strings.TrimSpace(ln), "<!-- hindsight:start"):
				in = true
				continue
			case strings.HasPrefix(strings.TrimSpace(ln), endMark):
				in = false
				continue
			}
			t := strings.TrimSpace(ln)
			if in || !(strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")) {
				continue
			}
			rule := ruleFromText(strings.TrimSpace(t[2:]))
			if len(rule) < 12 || seen[rule] {
				continue
			}
			seen[rule] = true
			out = append(out, foundRule{rule, fmt.Sprintf("%s:%d", file, i+1)})
		}
	}
	return out
}
