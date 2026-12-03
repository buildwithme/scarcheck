package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// Agent hooks. Every handler reads local files only and fails open (exit 0) unless
// guards.fail = "closed". Nothing is approved automatically and nothing is sent anywhere.

type hookEvent struct {
	name, matcher string
}

var agentEvents = map[string][]hookEvent{
	"claude-code": {{"SessionStart", ""}, {"UserPromptSubmit", ""}, {"PreToolUse", "Bash|Write|Edit|MultiEdit"},
		{"PostToolUse", "Edit|MultiEdit|Write"}, {"Stop", ""}},
	"codex": {{"SessionStart", ""}, {"UserPromptSubmit", ""}, {"PreToolUse", "Bash|apply_patch"},
		{"PostToolUse", "apply_patch"}, {"Stop", ""}},
}

var eventArg = map[string]string{"SessionStart": "session-start", "UserPromptSubmit": "user-prompt-submit",
	"PreToolUse": "pre-tool-use", "PostToolUse": "post-tool-use", "Stop": "stop"}

func hookCommand(agent, event, bin string) string {
	if bin != "" {
		return fmt.Sprintf("[ -x %s ] || exit 0; %s hook %s %s", shQuote(bin), shQuote(bin), agent, eventArg[event])
	}
	return fmt.Sprintf("command -v scar >/dev/null || exit 0; scar hook %s %s", agent, eventArg[event])
}

func shQuote(s string) string {
	if regexp.MustCompile(`^[A-Za-z0-9_./-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var pinnedHook = regexp.MustCompile(`^\[ -x (.+) \] \|\| exit 0; (.+) hook (\S+) (\S+)$`)

// isOurs is true only for the exact commands hookCommand writes, with or without --absolute-path.
func isOurs(cmd, agent string) bool {
	for _, ev := range eventArg {
		if cmd == fmt.Sprintf("command -v scar >/dev/null || exit 0; scar hook %s %s", agent, ev) {
			return true
		}
	}
	m := pinnedHook.FindStringSubmatch(cmd)
	if m == nil || m[1] != m[2] || m[3] != agent {
		return false
	}
	for _, ev := range eventArg {
		if m[4] == ev {
			return true
		}
	}
	return false
}

// settingsPath picks the file a target writes. A user-scope file is "" with SC041 when the home
// folder is not known.
func settingsPath(root, agent, scope string) (string, *HSError) {
	home := func(rel string) (string, *HSError) {
		if p, ok := homePath(homeAgent, rel); ok {
			return p, nil
		}
		return "", refusalErr("SC041", "~/"+rel, errors.New("the home folder is not known"))
	}
	switch agent {
	case "claude-code":
		switch scope {
		case "", "project":
			return filepath.Join(root, ".claude", "settings.json"), nil
		case "local":
			return filepath.Join(root, ".claude", "settings.local.json"), nil
		case "user":
			return home(agentDirRel(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude") + "/settings.json")
		}
	case "codex":
		// Codex reads ~/.codex/hooks.json and, in trusted projects, <repo>/.codex/hooks.json.
		switch scope {
		case "", "user":
			return home(agentDirRel(os.Getenv("CODEX_HOME"), ".codex") + "/hooks.json")
		case "project":
			return filepath.Join(root, ".codex", "hooks.json"), nil
		}
	}
	return "", usageErr("Unknown scope "+visible(scope)+" for "+agent, "Scopes: claude-code project, user, local · codex user, project")
}

// maxSettings: scar reads an agent settings file of at most 1 MB.
const maxSettings = 1 << 20

// settingsFile is a settings file as the layer reaches it: a user-scope one below the home folder,
// any other below the top with its links followed inside the repo. rel is "" when the home folder
// is not known.
type settingsFile struct {
	r    *Repo
	rel  string
	home bool
	root *repoDir // a workspace root's layer: the file is reached with noLinks (section 3 of docs/specs/workspace.md)
}

// settingsAt is settings path p. A user-scope file is a home file also in a repo whose top is the
// home folder: home files there are still home files.
func settingsAt(r *Repo, p string) settingsFile {
	if p == "" {
		return settingsFile{r: r, home: true}
	}
	for _, rel := range []string{agentDirRel(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude") + "/settings.json", agentDirRel(os.Getenv("CODEX_HOME"), ".codex") + "/hooks.json"} {
		if hp, ok := homePath(homeAgent, rel); ok && p == hp {
			return settingsFile{r: r, rel: rel, home: true}
		}
	}
	return settingsFile{r: r, rel: strings.TrimPrefix(p, r.Root+"/")}
}

func (s settingsFile) read() ([]byte, error) {
	switch {
	case s.rel == "":
		return nil, fs.ErrNotExist
	case s.home:
		return readHome(homeAgent, s.rel, maxSettings)
	case s.root != nil:
		return s.root.readIn(s.rel, maxSettings, noLinks)
	}
	d, err := s.r.files()
	if err != nil {
		return nil, err
	}
	return d.readIn(s.rel, maxSettings, inRepoLinks)
}

func (s settingsFile) write(data []byte) error {
	if s.home {
		return writeHome(homeAgent, s.rel, data, 0o644)
	}
	if s.root != nil {
		return s.root.writeIn(s.rel, data, 0o644, noLinks)
	}
	d, err := s.r.files()
	if err != nil {
		return err
	}
	return d.writeIn(s.rel, data, 0o644, inRepoLinks)
}

// remove deletes the file; in the repo, the file the links lead to, so a link install wrote through stays.
func (s settingsFile) remove() error {
	if s.home {
		return removeHome(homeAgent, s.rel)
	}
	if s.root != nil {
		return s.root.removeIn(s.rel, noLinks)
	}
	d, err := s.r.files()
	if err != nil {
		return err
	}
	return d.removeIn(s.rel, inRepoLinks)
}

func (s settingsFile) exists() bool {
	var err error = fs.ErrNotExist
	switch {
	case s.rel == "":
	case s.home:
		_, err = statHome(homeAgent, s.rel)
	case s.root != nil:
		_, err = s.root.statIn(s.rel, noLinks)
	default:
		var d *repoDir
		if d, err = s.r.files(); err == nil {
			_, err = d.statIn(s.rel, inRepoLinks)
		}
	}
	return !errors.Is(err, fs.ErrNotExist)
}

// refusedAs: err is a layer refusal with one of reasons.
func refusedAs(err error, reasons ...string) bool {
	var fr *fileRefused
	return errors.As(err, &fr) && slices.Contains(reasons, fr.Reason)
}

// settingsRefused is a settings file the layer refused: SC020 for a link, SC041 for anything else,
// a folder included.
func settingsRefused(r *Repo, p string, err error) *HSError {
	return settingsRefusedAs(displayPath(r.Root, p), err)
}

// settingsRefusedAs is settingsRefused for the file shown as name.
func settingsRefusedAs(name string, err error) *HSError {
	code := "SC041"
	if refusedAs(err, reasonAbsLink, reasonLeaves, reasonBadLink, reasonGit, reasonHS, reasonHSLink, reasonLink, reasonTooMany) {
		code = "SC020"
	}
	return refusalErr(code, name, err)
}

// readSettings reads settings path p; a missing or empty file is an empty object. A file the layer
// refuses comes back with data nil: it may hold Scarcheck's hooks.
func readSettings(r *Repo, p string) (*node, []byte, *HSError) {
	return readSettingsAt(settingsAt(r, p), p, displayPath(r.Root, p))
}

// readSettingsAt is readSettings for the file s at p, shown as name.
func readSettingsAt(s settingsFile, p, name string) (*node, []byte, *HSError) {
	data, err := s.read()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, settingsRefusedAs(name, err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return newObj(), nil, nil
	}
	n, herr := settingsNode(p, data)
	return n, data, herr
}

func settingsNode(p string, data []byte) (*node, *HSError) {
	n, perr := parseJSON(data)
	if perr == nil && !n.isObj() {
		perr = fmt.Errorf("the top level is not an object")
	}
	if perr != nil {
		return nil, &HSError{Code: "SC041", Exit: 1, Message: visible(tilde(p)) + " is not valid JSON, so it was not changed",
			Why: visible(perr.Error()) + ".", Fix: []string{"Fix the file and run this again, or paste the block by hand: scar hooks install --dry-run"}}
	}
	return n, nil
}

// removeOurs drops Scarcheck entries for agent and returns how many user hook entries remain.
func removeOurs(root *node, agent string) (removed, kept int) {
	hooks := root.get("hooks")
	if hooks == nil || !hooks.isObj() {
		return 0, 0
	}
	for _, ev := range append([]string(nil), hooks.keys...) {
		groups := hooks.get(ev)
		if groups == nil || !groups.isArr {
			continue
		}
		var keepGroups []*node
		for _, g := range groups.arr {
			hs := g.get("hooks")
			if hs == nil || !hs.isArr {
				keepGroups = append(keepGroups, g)
				continue
			}
			var keep []*node
			for _, h := range hs.arr {
				if c := h.get("command"); c != nil && isOurs(c.str(), agent) {
					removed++
					continue
				}
				keep = append(keep, h)
			}
			kept += len(keep)
			hs.arr = keep
			if len(keep) > 0 {
				keepGroups = append(keepGroups, g)
			}
		}
		groups.arr = keepGroups
		if len(keepGroups) == 0 {
			hooks.del(ev)
		}
	}
	if len(hooks.keys) == 0 {
		root.del("hooks")
	}
	return removed, kept
}

func addOurs(root *node, agent, bin string) int {
	hooks := root.get("hooks")
	if hooks == nil || !hooks.isObj() {
		hooks = newObj()
		root.set("hooks", hooks)
	}
	for _, e := range agentEvents[agent] {
		groups := hooks.get(e.name)
		if groups == nil || !groups.isArr {
			groups = &node{isArr: true}
			hooks.set(e.name, groups)
		}
		h := newObj()
		h.set("type", strNode("command"))
		h.set("command", strNode(hookCommand(agent, e.name, bin)))
		h.set("timeout", numNode(5))
		g := newObj()
		if e.matcher != "" {
			g.set("matcher", strNode(e.matcher))
		}
		g.set("hooks", &node{isArr: true, arr: []*node{h}})
		groups.arr = append(groups.arr, g)
	}
	return len(agentEvents[agent])
}

// --- pre-commit ---

const preCommitMark = "Installed by scar hooks install pre-commit"

// preCommitScript is the stock pre-commit hook. global: it goes into a trusted global
// core.hooksPath, one folder for many repos (section 7 of docs/specs/workspace.md), where a repo
// with no Scarcheck commits with one skip line; in a repo's own folder a missing .scarcheck/ blocks.
func preCommitScript(global bool) string {
	check := "exec scar check --staged"
	if global {
		check += " --" + skipUnsetFlag
	}
	return `#!/bin/sh
# Scarcheck: catch lesson repeats before they are committed.
# Installed by scar hooks install pre-commit. Remove with scar hooks uninstall pre-commit.
local_hook="$(git rev-parse --git-path hooks)/pre-commit.local"
[ -x "$local_hook" ] && { "$local_hook" "$@" || exit $?; }
command -v scar >/dev/null 2>&1 || { echo "scarcheck: scar not found, lesson checks skipped" >&2; exit 0; }
` + check + "\n"
}

// hooksPathOutside is what install and uninstall say when they write nothing because of where
// core.hooksPath points.
const hooksPathOutside = "this repo's core.hooksPath points outside the repo; add `scar check --staged` to that hook yourself"

// hooksRefused: install and uninstall write nothing in this hooks folder; line says why. It
// holds a path as the repo named it: the line printed from it escapes it (visible).
type hooksRefused struct{ line string }

func (e *hooksRefused) Error() string { return e.line }

func linkRefused(p string) *hooksRefused {
	return &hooksRefused{tilde(p) + " is a link; add `scar check --staged` to that hook yourself"}
}

// hooksFolder is the folder git runs hooks from: dir with its links resolved, and gitPath as git
// gave it (joined to root as text when relative, links not resolved). Without core.hooksPath it is
// <common dir>/hooks, which must not be a link. A core.hooksPath the person set in their global or
// system config by an absolute or ~/ path is their own (own): its folder is the value itself, from
// the same call that gave the scope, so a repo config swapped in between cannot pass as theirs. Any
// other (repo scope, or relative) comes from rev-parse and must resolve inside the repo, or the
// result is a *hooksRefused. A part of the path that exists but does not resolve (a link to
// nothing, a file) is refused too: nothing could be written there.
func hooksFolder(root string) (dir, gitPath string, own bool, err error) {
	r, err := gitRepoOf(root)
	if err != nil {
		return "", "", false, err
	}
	out, err := runGit(root, hooksPathArgs...)
	if exitCode(err) == 1 {
		d := sub(r.common, "hooks")
		if isLink(d) {
			return "", "", false, linkRefused(d)
		}
		return d, d, false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	scope, value, _ := strings.Cut(strings.TrimSuffix(string(out), "\x00"), "\x00")
	home := homeDir() // the HOME the runner gives git, which expands ~/ against it
	var d string
	switch {
	case scope != "global" && scope != "system":
	case strings.HasPrefix(value, "/"):
		d, own = value, true
	case strings.HasPrefix(value, "~/") && filepath.IsAbs(home):
		d, own = home+value[1:], true
	}
	if !own {
		if d, err = git(root, "rev-parse", "--git-path", "hooks"); err != nil {
			return "", "", false, err
		}
		if !strings.HasPrefix(d, "/") {
			d = sub(root, d) // git prints it relative to the folder the call ran in
		}
	}
	// A folder that does not exist yet is judged by its nearest existing parent.
	segs := strings.Split(d, "/")
	for i := len(segs); i > 0; i-- {
		head := strings.Join(segs[:i], "/")
		real, err := filepath.EvalSymlinks(head + "/")
		if err != nil {
			if fi, lerr := os.Lstat(head); lerr == nil {
				if fi.Mode()&os.ModeSymlink != 0 {
					return "", "", false, linkRefused(head)
				}
				return "", "", false, &hooksRefused{tilde(head) + " is not a folder; add `scar check --staged` to that hook yourself"}
			}
			continue
		}
		rest := segs[i:]
		dir := strings.Join(append([]string{real}, rest...), "/")
		if !own && (slices.Contains(rest, "..") || !within(real, r.top)) {
			return "", "", false, &hooksRefused{hooksPathOutside}
		}
		return dir, d, own, nil
	}
	return "", "", false, &hooksRefused{hooksPathOutside}
}

// hookLink: the hooks walk refused a link, or a hooks folder of the person's own was opened
// without following one (ELOOP).
func hookLink(err error) bool {
	return refusedAs(err, reasonLink, reasonHSLink) || errors.Is(err, syscall.ELOOP)
}

// hookRefused is the line for a hook the hooks walk refused, or nil when it refused nothing (a
// missing hook, a hook over 1 MB, which is kept). A link is named as piece 1b names it; when a
// folder on the hooks path is the link, that path is named.
func hookRefused(r *Repo, h hooksDir, name string, err error) *hooksRefused {
	p := filepath.Join(h.dir, name)
	var fr *fileRefused
	switch {
	case errors.Is(err, syscall.ELOOP):
		return linkRefused(p)
	case !errors.As(err, &fr) || fr.Reason == reasonOver(maxHookFile):
		return nil
	case !hookLink(err):
		return &hooksRefused{tilde(p) + " " + fr.Reason + "; add `scar check --staged` to that hook yourself"}
	}
	// The walk names the link: a folder on the way, below the top, or name itself.
	if !h.common && !h.global && fr.Rel != strings.Join(append(slices.Clone(h.parts), name), "/") {
		return linkRefused(sub(r.Root, fr.Rel))
	}
	return linkRefused(p)
}

// preCommitRefused is why install and uninstall write nothing in the hooks folder: hooksFolder's
// own refusal, a pre-commit the walk refused, or a link at pre-commit.local. err and local are the
// reads of pre-commit and pre-commit.local.
func preCommitRefused(r *Repo, h hooksDir, err, local error) *hooksRefused {
	var hr *hooksRefused
	if errors.As(err, &hr) {
		return hr
	}
	if hr = hookRefused(r, h, "pre-commit", err); hr != nil || !hookLink(local) {
		return hr
	}
	return hookRefused(r, h, "pre-commit.local", local)
}

// maxHookFile: a hook file over 1 MB is not one scar wrote, and scar does not read it.
const maxHookFile = 1 << 20

// installPreCommit writes the stock pre-commit hook, or the line or snippet a hook manager takes.
// localOnly is scar init --local: only the hooks folder git runs from, and only when git does not
// track it (section 8 of docs/specs/workspace.md).
func installPreCommit(g *Global, r *Repo, dry, localOnly bool) *HSError {
	u := g.ui
	d, err := r.files()
	if err != nil {
		return refusalErr("SC020", "", err)
	}
	there := func(rel string) bool { _, err := d.statIn(rel, inRepoLinks); return !errors.Is(err, fs.ErrNotExist) }
	skipped := func(f, why string) {
		u.Out("%s %s · skipped: %s, and Scarcheck is local only here", u.sym("-"), f, why)
	}
	if localOnly {
		// A hook manager's files are the team's: a local-only repo changes none of them.
		for _, f := range []string{".husky", "lefthook.yml", "lefthook.yaml", ".pre-commit-config.yaml"} {
			if there(f) {
				skipped(f, "your team shares its hooks")
			}
		}
	} else if there(".husky") {
		old, err := d.readIn(".husky/pre-commit", maxHookFile, inRepoLinks)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return refusalErr("SC020", ".husky/pre-commit", err)
		}
		runs, appendOK, _, unproven := stagedHook(string(old))
		if runs {
			u.Out("%s .husky/pre-commit · already runs scar check --staged", u.sym("✓"))
			return nil
		}
		// Open quote, heredoc, or control flow this scan does not prove: a new last line is not a check.
		if len(old) > 0 && (!appendOK || unproven) {
			u.Warn(".husky/pre-commit was not changed: Scarcheck cannot prove a line added at the end would run",
				"Add `scar check --staged` where it always runs, then run scar hooks install pre-commit again")
			return nil
		}
		out := string(old)
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += huskyLine + "\n"
		if dry {
			u.Result("%s", out)
			return nil
		}
		if err := d.writeIn(".husky/pre-commit", []byte(out), 0o755, inRepoLinks); err != nil {
			return refusalErr("SC020", ".husky/pre-commit", err)
		}
		u.Out("%s .husky/pre-commit · added scar check --staged", u.sym("✓"))
		return nil
	}
	for _, f := range []string{"lefthook.yml", "lefthook.yaml", ".pre-commit-config.yaml"} {
		if !localOnly && there(f) {
			// shortcut: print the snippet for lefthook and pre-commit; write it in place when users ask.
			u.Warn(f+" is in use, so Scarcheck did not edit it", "Add this hook to it:")
			if strings.HasPrefix(f, "lefthook") {
				u.Line("  pre-commit:\n    commands:\n      scarcheck:\n        run: scar check --staged")
			} else {
				u.Line("  - repo: local\n    hooks:\n      - id: scarcheck\n        name: scarcheck\n        entry: scar check --staged\n        language: system\n        pass_filenames: false")
			}
			return nil
		}
	}
	h, err := hooksDirOf(r)
	if localOnly && err == nil && !h.common && !h.global {
		// A hooks folder in the work tree: only one git does not track, and never husky's.
		rel := strings.Join(h.parts, "/")
		if rel == "" {
			rel = "."
		}
		if len(h.parts) > 0 && foldKey(h.parts[0]) == ".husky" {
			skipped(visible(rel), "it is husky's hooks folder")
			return nil
		}
		out, gerr := git(r.Root, "ls-files", "-z", "--", rel)
		if herr := gitHSError(gerr); herr != nil {
			return herr
		}
		if out != "" {
			skipped(visible(rel), "git tracks this hooks folder")
			return nil
		}
	}
	var old []byte
	var lerr error
	if err == nil {
		old, err = d.readHookIn(h, "pre-commit", maxHookFile, noLinks)
		_, lerr = d.readHookIn(h, "pre-commit.local", maxHookFile, noLinks)
	}
	if refused := preCommitRefused(r, h, err, lerr); refused != nil {
		u.Warn(visible(refused.line), "")
		return nil
	}
	tooBig := refusedAs(err, reasonOver(maxHookFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !tooBig {
		return refusalErr("SC020", "", err)
	}
	p := filepath.Join(h.dir, "pre-commit")
	rel := visible(relTo(r.Root, p))
	script := preCommitScript(h.global)
	if dry {
		u.Result("%s", script)
		return nil
	}
	note := ""
	// A hook over 1 MB is not ours either: it is kept, never written over.
	if err == nil && !strings.Contains(string(old), preCommitMark) || tooBig {
		runs, _, fail, unproven := stagedHook(string(old))
		if runs && !tooBig {
			u.Out("%s %s · already runs scar check --staged", u.sym("✓"), rel)
			return nil
		}
		// if/while/for/case/{/(, eval, a shell, or a quoted command: a later check is not proven.
		// Moving that script aside would report the check on when the old hook can exit first.
		if unproven && !tooBig {
			u.Warn(rel+" was not changed: Scarcheck cannot prove scar check --staged would run after it",
				"Add `scar check --staged` where it always runs, then run scar hooks install pre-commit again")
			return nil
		}
		// The stock hook runs pre-commit.local and exits with its status before scar.
		// A script proven to exit non-zero would block the commit and never reach the check.
		if fail && !tooBig {
			u.Warn(rel+" was not changed: it exits non-zero, so scar check --staged would not run after it",
				"Add `scar check --staged` where it always runs, then run scar hooks install pre-commit again")
			return nil
		}
		if !errors.Is(lerr, fs.ErrNotExist) {
			return &HSError{Code: "SC043", Exit: 1, Message: "Both " + rel + " and " + rel + ".local exist",
				Why: "Scarcheck moves your hook to pre-commit.local, and that name is taken.",
				Fix: []string{"Merge them into one hook, then run scar hooks install pre-commit again"}}
		}
		note = " · kept your hook as pre-commit.local"
	}
	keep := ""
	if note != "" {
		keep = "pre-commit.local"
	}
	if err := d.writeHookIn(h, "pre-commit", keep, []byte(script), 0o755); err != nil {
		return hookWriteErr(r, d, h, u, err)
	}
	u.Out("%s %s%s", u.sym("✓"), rel, note)
	return nil
}

// hookWriteErr: a hook the walk refuses at the write (changed since the read) is the Warn line
// with nothing written, as at the read; any other error fails the command.
func hookWriteErr(r *Repo, d *repoDir, h hooksDir, u *UI, err error) *HSError {
	if refused := hookRefused(r, h, "pre-commit", err); refused != nil {
		u.Warn(visible(refused.line), "")
		return nil
	}
	return refusalErr("SC020", "", err)
}

// huskyLine is the exact line install adds; uninstall removes only whole lines equal to it.
const huskyLine = "scar check --staged"

// huskyPrelude is the exact line husky writes. It is skipped and not read.
// A husky.sh that exits 0 is outside this grammar and is not verified.
func huskyPrelude(line string) bool {
	return strings.TrimSpace(line) == `. "$(dirname -- "$0")/_/husky.sh"`
}

// stockHook is the exact script install writes. A trailing run of # and newlines still
// counts (the size test pads with #). Any other edit is not this template.
func stockHook(script string) bool {
	for _, s := range []string{preCommitScript(false), preCommitScript(true)} {
		if script == s || (strings.HasPrefix(script, s) && hashPad(script[len(s):])) {
			return true
		}
	}
	return false
}

func hashPad(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '#' && s[i] != '\n' && s[i] != '\r' {
			return false
		}
	}
	return true
}

// runsStagedCheck is true when a hook script runs scar check --staged unconditionally.
// Flags may sit before or after check (scar --offline check --staged). A comment, an echo,
// or a no-op such as ": scar check --staged" does not count. A line with quotes, substitution,
// or a flag this scan does not know is not established. The stock hook is the exact template.
func runsStagedCheck(script string) bool {
	if stockHook(script) {
		return true
	}
	runs, _, _, _ := stagedHook(script)
	return runs
}

// shortcut: allowlist is grammarWord, allowedLead, and one hookWrapper. Anything else is unknown. A shell parser when a hook needs a branch.
// stagedHook reports that proof, whether a line added at the end would itself run,
// whether the script is proven to exit non-zero (so a wrapper that runs it first
// never reaches scar), and whether control flow this scan does not prove was seen.
// runs is the hook exit being the full staged check, not merely that scar was named.
// A pipeline keeps the conditional state of the && or || it sits in.
// A newline after &&, ||, or | continues that list. A \ joins the next line only
// when it is the last byte. A heredoc body and an open quote are not commands.
func stagedHook(script string) (runs, appendOK, provenFail, unproven bool) {
	appendOK = true
	var (
		st          hookState
		heredoc     string
		heredocTabs bool
	)
	lines := strings.Split(script, "\n")
	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		if heredoc != "" {
			line := raw
			if heredocTabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == heredoc {
				heredoc = ""
			}
			continue
		}
		logical, unclosed, unfinished := joinLogical("", lines, &i)
		// An unclosed quote or a trailing \ we cannot join is outside the grammar.
		// An unknown suffix is not protection, even when a check already ran.
		if unclosed || unfinished || strings.Contains(logical, "\r") {
			st.dropIfReached()
			return false, false, false, true
		}
		if logical == "" {
			continue
		}
		if huskyPrelude(logical) {
			continue
		}
		_, delim, tabs, unknown, _ := readHookLine(logical, &st)
		if st.unproven || unknown {
			return false, false, false, true
		}
		heredoc, heredocTabs = delim, tabs
	}
	if heredoc != "" {
		return st.guard == 1, false, false, true
	}
	// A trailing &&, ||, or | is not a script. The check never runs.
	if st.gate != gateRun || st.pipe != 0 {
		return false, false, false, true
	}
	if st.stopped {
		appendOK = false
	}
	return st.guard == 1, appendOK, st.script == stFail, false
}

// shellCode is the line outside a comment. cont is an unquoted trailing backslash.
// unclosed is a quote that reaches the end of the line.
func shellCode(line string) (code string, cont, unclosed bool) {
	var b strings.Builder
	dq, sq, bt := false, false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case dq:
			if c == '\\' && i+1 < len(line) {
				b.WriteByte(c)
				i++
				b.WriteByte(line[i])
				continue
			}
			if c == '"' {
				dq = false
			}
			b.WriteByte(c)
		case sq:
			if c == '\'' {
				sq = false
			}
			b.WriteByte(c)
		case bt:
			if c == '\\' && i+1 < len(line) {
				b.WriteByte(c)
				i++
				b.WriteByte(line[i])
				continue
			}
			if c == '`' {
				bt = false
			}
			b.WriteByte(c)
		default:
			if c == '#' && (b.Len() == 0 || lastSpace(b.String())) {
				return b.String(), false, false
			}
			if c == '\\' && i+1 >= len(line) {
				return b.String(), true, false
			}
			if c == '\\' && i+1 < len(line) {
				b.WriteByte(c)
				i++
				b.WriteByte(line[i])
				continue
			}
			switch c {
			case '"':
				dq = true
			case '\'':
				sq = true
			case '`':
				bt = true
			}
			b.WriteByte(c)
		}
	}
	return b.String(), false, dq || sq || bt
}

func lastSpace(s string) bool {
	return s != "" && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t')
}

// joinLogical joins a trailing \ with the next physical line by deleting the \ and
// inserting nothing. The \ counts only when it is the last byte: a space or a CR
// before the newline is not a continuation. first is the tail of a quote that just closed.
func joinLogical(first string, lines []string, i *int) (logical string, unclosed, unfinished bool) {
	var b strings.Builder
	phys := first
	if phys == "" {
		phys = lines[*i]
	}
	for {
		code, cont, open := shellCode(phys)
		b.WriteString(code)
		if open {
			unclosed = true
			break
		}
		if !cont {
			break
		}
		if *i+1 >= len(lines) {
			unfinished = true
			break
		}
		*i++
		phys = lines[*i]
	}
	return strings.Trim(b.String(), " \t"), unclosed, unfinished
}

// readHookLine reads one logical line. st carries whether the next command runs.
func readHookLine(line string, st *hookState) (ran bool, delim string, tabs, unknown, opaque bool) {
	delim, tabs, unknown, opaque = heredocOf(line)
	if unknown {
		st.dropIfReached()
		return false, "", false, true, true
	}
	var cur []string
	cmdStart := true
	neg := false
	take := func(nextOp string) {
		if len(cur) == 0 {
			return
		}
		if st.finish(cur, neg, opaque, nextOp) {
			ran = true
		}
		cur = nil
		neg = false
		cmdStart = true
	}
	for _, f := range hookFields(line) {
		word, semi := f, false
		if strings.HasSuffix(f, ";") && f != ";" {
			word, semi = strings.TrimSuffix(f, ";"), true
		}
		switch word {
		case "&&", "||":
			take(word)
			if len(cur) == 0 && st.pipe == 0 {
				if word == "&&" {
					st.gate, st.prev = gateAnd, st.script
				} else {
					st.gate, st.prev = gateOr, st.script
				}
			}
			cmdStart = true
		case "|":
			take("|")
			cmdStart = true
		case "&":
			// A line that is only & is a syntax error when the shell must still be here.
			if len(cur) == 0 {
				if must, _ := st.reach(); must {
					st.dropIfReached()
					st.unproven = true
					return false, delim, tabs, false, opaque
				}
			}
			take(word)
			st.gate = gateRun
			st.pipe = 0
			cmdStart = true
		case ";":
			take(word)
			st.gate = gateRun
			st.pipe = 0
			cmdStart = true
		default:
			if cmdStart && word == "!" && !semi {
				neg = !neg
				continue
			}
			// A word outside the grammar is not a command we can prove falls through.
			if !grammarWord(word, delim != "") || (cmdStart && !isEnvAssign(word) && !knownLead(baseCmd(word))) {
				st.dropIfReached()
				st.unproven = true
				return false, delim, tabs, false, opaque
			}
			cur = append(cur, word)
			cmdStart = false
			if semi {
				take(";")
				st.gate = gateRun
				st.pipe = 0
			}
		}
	}
	if len(cur) > 0 {
		take("")
	}
	return ran, delim, tabs, false, opaque
}

// A reached exit or exec ends the shell. Only true, :, and false have a known status.
// set counts as success only for a form both dash and bash accept. Anything else is unknown.
const (
	stUnknown = -1
	stZero    = 0
	stFail    = 1
	gateRun   = 0
	gateAnd   = 1
	gateOr    = 2
)

type hookState struct {
	gate         int
	prev         int
	pipe         int // 0 none, 1 runs, 2 skipped, 3 unknown
	pipeN        int
	stopped      bool
	maybeStopped bool // exit or a failure might have ended the shell; a later command is not proven
	errexit      bool
	unproven     bool
	script       int
	guard        int // 1: the check's exit is the hook exit. 2: a later command can replace it.
}

// failureReaches reports that this command still runs when the previous one failed.
// && does not. A stopped shell does not.
func failureReaches(s *hookState) bool {
	if s.stopped {
		return false
	}
	return s.gate != gateAnd
}

func (s *hookState) dropIfReached() {
	if s.guard == 1 && failureReaches(s) {
		s.guard = 2
	}
}

// hookFields splits on space and tab only. A carriage return is not IFS, so it stays
// in the word: --staged followed by one is not the flag.
func hookFields(line string) []string {
	return strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
}

// grammarWord is the allowlist of tokens. Operators are handled before this.
// A heredoc marker is in the grammar only after this scan has accepted the << word.
// shortcut: one wrapper and the names in allowedLead; a shell parser when a hook needs anything else.
func grammarWord(word string, heredoc bool) bool {
	if heredoc && strings.Contains(word, "<<") {
		return true
	}
	if word == "" {
		return false
	}
	for i := 0; i < len(word); i++ {
		switch word[i] {
		case '&', '|', ';', '(', ')', '{', '}', '<', '>', '$', '`', '"', '\'', '\\', '*', '?', '[', ']', '#', '~', '!', '\r':
			return false
		}
	}
	return true
}

// allowedLead is the only command names trusted to run and return.
// A path is trusted only when its base name is on this list (so /bin/sh is not).
func allowedLead(name string) bool {
	switch name {
	case "scar", "echo", "cat", "npm", "test", "true", "false", ":", "set", "exit":
		return true
	}
	return false
}

// knownLead is a command word this scan may start: a trusted name, or one wrapper.
func knownLead(name string) bool {
	return allowedLead(name) || hookWrapper(name)
}

// trustedForm is one plain command, or one known wrapper around one plain command.
// Nested wrappers and unknown flags are not in the grammar.
func trustedForm(lead string, body []string) bool {
	if lead == "" {
		return true
	}
	if !hookWrapper(lead) {
		return allowedLead(lead)
	}
	if len(body) == 0 || hookWrapper(baseCmd(body[0])) {
		return false
	}
	return allowedLead(baseCmd(body[0]))
}

func (s *hookState) reach() (must, might bool) {
	if s.stopped {
		return false, false
	}
	if s.pipe == 2 {
		return false, false
	}
	if s.pipe == 1 {
		must, might = true, true
	} else if s.pipe == 3 {
		might = true
	} else {
		switch s.gate {
		case gateAnd:
			if s.prev == stFail {
				return false, false
			}
			if s.prev == stZero {
				must, might = true, true
			} else {
				might = true
			}
		case gateOr:
			if s.prev == stZero {
				return false, false
			}
			if s.prev == stFail {
				must, might = true, true
			} else {
				might = true
			}
		default:
			must, might = true, true
		}
	}
	if s.maybeStopped && must {
		must, might = false, true
	}
	return must, might
}

func (s *hookState) finish(toks []string, neg bool, opaque bool, nextOp string) (ran bool) {
	if len(toks) == 0 || s.unproven {
		return false
	}
	must, might := s.reach()
	if nextOp == "|" && s.pipe == 0 {
		switch {
		case !might:
			s.pipe = 2
		case must:
			s.pipe = 1
		default:
			s.pipe = 3
		}
	}
	inPipe := s.pipe != 0 || nextOp == "|"
	if inPipe {
		s.pipeN++
	}
	lead, body := splitCmd(toks)
	isCheck := fullStaged(toks)
	if !trustedForm(lead, body) {
		s.dropIfReached()
		s.unproven = true
		return false
	}
	// && keeps a failing check's exit. A trailing ; has no next command, so it does too.
	// ||, |, &, and ! do not. A command after ; is dropped below.
	if must && !opaque && !neg && isCheck && (nextOp == "" || nextOp == "&&" || nextOp == ";") {
		ran = true
		s.guard = 1
	} else {
		s.dropIfReached()
	}
	// exit and exec end this shell only when they must run. One after && might not,
	// and & backgrounds the whole list, so a later command can still replace the exit.
	if nextOp != "&" && s.endsShell(lead, body, inPipe) {
		if must {
			s.stopped = true
		} else if might {
			s.maybeStopped = true
		}
	}
	if setWords := setCommand(lead, body); setWords != nil {
		on, ok := portableSet(setWords)
		if !ok {
			s.unproven = true
			return false
		}
		if must && on != nil {
			s.errexit = *on
		}
	}
	st := stUnknown
	if body != nil {
		st = statusWords(body, s.script)
	}
	if neg {
		st = invertStatus(st)
	}
	if inPipe && (s.pipeN > 1 || nextOp == "|") {
		// A pipeline's status is not one command's, and exit in a pipe does not leave this shell.
		if nextOp == "|" {
			s.gate = gateRun
			return ran
		}
		st = stUnknown
	}
	if must {
		s.script = st
	} else if might {
		s.script = stUnknown
	}
	exempt := nextOp == "&&" || nextOp == "||" || nextOp == "&" || neg
	if s.errexit && !exempt && st != stZero {
		if must {
			s.stopped = true
			if st == stFail {
				s.script = stFail
			}
		} else if might {
			s.maybeStopped = true
		}
	}
	s.pipe = 0
	s.pipeN = 0
	switch nextOp {
	case "&&":
		s.gate, s.prev = gateAnd, s.script
	case "||":
		s.gate, s.prev = gateOr, s.script
	case "|":
		s.gate = gateRun
	default:
		s.gate = gateRun
	}
	if nextOp == "&" && s.guard == 1 {
		s.guard = 2
	}
	return ran
}

func (s *hookState) endsShell(lead string, body []string, inPipe bool) bool {
	if inPipe {
		return false
	}
	return lead == "exit" || lead == "exec" || wrappedName(lead, body, "exit") || wrappedName(lead, body, "exec")
}

func wrappedName(lead string, body []string, name string) bool {
	return hookWrapper(lead) && len(body) > 0 && baseCmd(body[0]) == name
}

func invertStatus(st int) int {
	switch st {
	case stZero:
		return stFail
	case stFail:
		return stZero
	default:
		return stUnknown
	}
}

func statusWords(words []string, prev int) int {
	if len(words) == 0 {
		return stUnknown
	}
	switch baseCmd(words[0]) {
	case "false":
		return stFail
	case "true", ":":
		return stZero
	case "set":
		if _, ok := portableSet(words); ok {
			return stZero
		}
		return stUnknown
	case "exit":
		if len(words) == 1 {
			if prev == stUnknown {
				return stUnknown
			}
			return prev
		}
		if words[1] == "0" {
			return stZero
		}
		return stFail
	default:
		return stUnknown
	}
}

// setCommand is the words of a set builtin, including the leading set.
func setCommand(lead string, body []string) []string {
	if lead == "set" {
		return body
	}
	if hookWrapper(lead) && len(body) > 0 && baseCmd(body[0]) == "set" {
		return body
	}
	return nil
}

// portableSet is a set both dash (/bin/sh here) and bash accept, and that still runs
// the next command. -n does not. pipefail, a bare -o, and any other name are not on
// the list: dash exits 2 before the next command. The last -e or errexit wins.
func portableSet(words []string) (errexit *bool, ok bool) {
	if len(words) == 0 || baseCmd(words[0]) != "set" {
		return nil, false
	}
	var er *bool
	note := func(on bool) {
		v := on
		er = &v
	}
	for i := 1; i < len(words); i++ {
		a := words[i]
		if a == "--" {
			return er, true
		}
		if len(a) < 2 || (a[0] != '-' && a[0] != '+') || a[1] == '-' {
			return nil, false
		}
		on := a[0] == '-'
		for j := 1; j < len(a); j++ {
			c := a[j]
			if c == 'o' {
				i++
				if i >= len(words) || !portableOpt(words[i]) {
					return nil, false
				}
				if words[i] == "errexit" {
					note(on)
				}
				continue
			}
			if !portableLetter(c) {
				return nil, false
			}
			if c == 'e' {
				note(on)
			}
		}
	}
	return er, true
}

func portableLetter(c byte) bool {
	switch c {
	case 'a', 'b', 'e', 'f', 'm', 'p', 'u', 'v', 'x', 'C':
		return true
	}
	return false
}

func portableOpt(name string) bool {
	switch name {
	case "errexit", "nounset", "noclobber", "noglob", "xtrace", "verbose", "notify", "ignoreeof", "allexport", "monitor":
		return true
	}
	return false
}

func splitCmd(toks []string) (lead string, body []string) {
	i := 0
	for i < len(toks) && isEnvAssign(toks[i]) {
		i++
	}
	if i >= len(toks) {
		return "", nil
	}
	lead = baseCmd(toks[i])
	if !hookWrapper(lead) {
		return lead, toks[i:]
	}
	name := lead
	i++
	var ok bool
	i, ok = wrapperFlags(name, toks, i)
	if !ok {
		return name, nil
	}
	for i < len(toks) && isEnvAssign(toks[i]) {
		i++
	}
	if i >= len(toks) {
		return name, nil
	}
	return name, toks[i:]
}

// heredocOf is the one heredoc a line starts, read outside quotes. unknown means the
// operator is there and its word is not one this scan can follow. opaque means the
// line is not a plain command (quotes, a redirect, a here-string, a backslash).
func heredocOf(line string) (delim string, tabs, unknown, opaque bool) {
	dq, sq, bt := false, false, false
	found := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case dq:
			if c == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if c == '"' {
				dq = false
			}
			continue
		case sq:
			if c == '\'' {
				sq = false
			}
			continue
		case bt:
			if c == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if c == '`' {
				bt = false
			}
			continue
		}
		if c == '\\' && i+1 < len(line) {
			opaque = true
			i++
			continue
		}
		if c == '<' && i+1 < len(line) && line[i+1] == '<' {
			if i+2 < len(line) && line[i+2] == '<' {
				opaque = true
				i += 2
				continue
			}
			if found {
				return "", false, true, true
			}
			word, tb, rel, ok := parseHeredocWord(line[i+2:])
			if !ok {
				return "", false, true, true
			}
			delim, tabs, found = word, tb, true
			i = i + 2 + rel - 1
			continue
		}
		switch c {
		case '<', '>', '$':
			opaque = true
		case '"':
			dq, opaque = true, true
		case '\'':
			sq, opaque = true, true
		case '`':
			bt, opaque = true, true
		}
	}
	return delim, tabs, false, opaque
}

func parseHeredocWord(s string) (word string, tabs bool, next int, ok bool) {
	i := 0
	if strings.HasPrefix(s, "-") {
		tabs = true
		i++
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) {
		return "", false, 0, false
	}
	if s[i] == '\'' || s[i] == '"' {
		q := s[i]
		j := strings.IndexByte(s[i+1:], q)
		if j < 0 {
			return "", false, 0, false
		}
		word = s[i+1 : i+1+j]
		next = i + 1 + j + 1
	} else if s[i] == '\\' {
		i++
		start := i
		for i < len(s) && !heredocEnd(s[i]) {
			i++
		}
		word = s[start:i]
		next = i
	} else {
		start := i
		for i < len(s) && !heredocEnd(s[i]) {
			i++
		}
		word = s[start:i]
		next = i
	}
	if word == "" || strings.ContainsAny(word, "$`") {
		return "", false, 0, false
	}
	return word, tabs, next, true
}

func heredocEnd(c byte) bool {
	switch c {
	case ' ', '\t', ';', '&', '|', '<', '>', '(', ')', '#', '`', '"', '\'':
		return true
	}
	return false
}

// fullStaged is scar check --staged with only flags that do not narrow the files or the lessons.
// A path, --lesson, --base, --all, --ci, --allow-skip, --timeout, --fix, or -C is not that check.
func fullStaged(toks []string) bool {
	i := 0
	for i < len(toks) && isEnvAssign(toks[i]) {
		i++
	}
	for i < len(toks) && hookWrapper(baseCmd(toks[i])) {
		name := baseCmd(toks[i])
		i++
		var ok bool
		i, ok = wrapperFlags(name, toks, i)
		if !ok {
			return false
		}
		for i < len(toks) && isEnvAssign(toks[i]) {
			i++
		}
	}
	if i >= len(toks) || baseCmd(toks[i]) != "scar" {
		return false
	}
	i++
	seenCheck, seenStaged := false, false
	for i < len(toks) {
		f := toks[i]
		if f == "check" && !seenCheck {
			seenCheck = true
			i++
			continue
		}
		n, ok := protectiveArg(toks, i)
		if !ok {
			return false
		}
		if f == "--staged" {
			seenStaged = true
		}
		i = n
	}
	return seenCheck && seenStaged
}

func protectiveArg(toks []string, i int) (int, bool) {
	f := toks[i]
	switch f {
	case "--staged", "--offline", "--no-input", "--json", "--quiet", "--verbose", "-q", "-v", "-vv":
		return i + 1, true
	case "--format", "--color":
		if i+1 >= len(toks) || !protectiveValue(f, toks[i+1]) {
			return i, false
		}
		return i + 2, true
	}
	if v, ok := strings.CutPrefix(f, "--format="); ok && protectiveValue("--format", v) {
		return i + 1, true
	}
	if v, ok := strings.CutPrefix(f, "--color="); ok && protectiveValue("--color", v) {
		return i + 1, true
	}
	return i, false
}

func protectiveValue(flag, v string) bool {
	switch flag {
	case "--format":
		return v == "text" || v == "json" || v == "github"
	case "--color":
		return v == "auto" || v == "always" || v == "never"
	}
	return false
}

func baseCmd(f string) string {
	if i := strings.LastIndex(f, "/"); i >= 0 {
		return f[i+1:]
	}
	return f
}

func isEnvAssign(t string) bool {
	return strings.Contains(t, "=") && !strings.HasPrefix(t, "-")
}

// wrapperFlags skips flags that still run the next command. Any other flag is not established.
func wrapperFlags(name string, toks []string, i int) (int, bool) {
	allow := map[string]bool{}
	switch name {
	case "exec":
		if i < len(toks) && toks[i] == "--" {
			return i + 1, true
		}
	case "npx", "pnpm", "yarn", "bunx":
		allow["--yes"], allow["-y"] = true, true
	case "command", "env", "nice", "time", "sudo":
	default:
		return i, false
	}
	for i < len(toks) && strings.HasPrefix(toks[i], "-") {
		if name == "exec" || !allow[toks[i]] {
			return i, false
		}
		i++
	}
	return i, true
}

// hookWrapper is a word that can precede scar and still run it. ":" and "true" do not.
func hookWrapper(f string) bool {
	switch f {
	case "exec", "command", "npx", "pnpm", "yarn", "bunx", "env", "nice", "time", "sudo":
		return true
	}
	return false
}

func uninstallPreCommit(g *Global, r *Repo) (bool, *HSError) {
	d, err := r.files()
	if err != nil {
		return false, refusalErr("SC020", "", err)
	}
	if old, err := d.readIn(".husky/pre-commit", maxHookFile, inRepoLinks); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return false, refusalErr("SC020", ".husky/pre-commit", err)
		}
		var kept []string
		for _, ln := range strings.SplitAfter(string(old), "\n") {
			if strings.TrimRight(ln, "\r\n") != huskyLine {
				kept = append(kept, ln)
			}
		}
		if out := strings.Join(kept, ""); out != string(old) {
			if err := d.writeIn(".husky/pre-commit", []byte(out), 0o755, inRepoLinks); err != nil {
				return false, refusalErr("SC020", ".husky/pre-commit", err)
			}
			g.ui.Out("%s .husky/pre-commit · removed scar check --staged", g.ui.sym("✓"))
			return true, nil
		}
	}
	h, err := hooksDirOf(r)
	var old []byte
	var lerr error
	if err == nil {
		old, err = d.readHookIn(h, "pre-commit", maxHookFile, noLinks)
		_, lerr = d.readHookIn(h, "pre-commit.local", maxHookFile, noLinks)
	}
	if refused := preCommitRefused(r, h, err, lerr); refused != nil {
		g.ui.Warn(visible(refused.line), "")
		return false, nil
	}
	if err != nil || !strings.Contains(string(old), preCommitMark) {
		return false, nil
	}
	if err := d.removeHookIn(h, "pre-commit"); err != nil {
		return false, hookWriteErr(r, d, h, g.ui, err)
	}
	p := filepath.Join(h.dir, "pre-commit")
	msg := ""
	if !errors.Is(lerr, fs.ErrNotExist) {
		if err := d.renameHookIn(h, "pre-commit.local", "pre-commit"); err != nil {
			return false, hookWriteErr(r, d, h, g.ui, err)
		}
		msg = " · restored your hook"
	}
	g.ui.Out("%s Removed %s%s", g.ui.sym("✓"), visible(relTo(r.Root, p)), msg)
	return true, nil
}

// hookBackup is a settings file as it was before the first install, so uninstall can put it
// back byte for byte when nobody changed it since. Kept in .scarcheck/state/hook-backups/.
// It is signed with this user's allow key: a backup committed to git or planted by someone
// else restores nothing, so it cannot write their bytes into ~/.claude or ~/.codex.
type hookBackup struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
	Orig    []byte `json:"orig,omitempty"`
	Written string `json:"written"` // sha256 of what install wrote
	MAC     string `json:"mac,omitempty"`
}

func (b hookBackup) sign(key []byte) string {
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "%s\x00%t\x00%s\x00", b.Path, b.Existed, b.Written)
	m.Write(b.Orig)
	return hex.EncodeToString(m.Sum(nil))
}

func sha256hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// backupRel is where install keeps settings path p's backup, below the home.
func backupRel(p string) string {
	return ".scarcheck/state/hook-backups/" + sha256hex([]byte(p))[:16] + ".json"
}

func backupPath(r *Repo, p string) string {
	return filepath.Join(r.home(), filepath.FromSlash(backupRel(p)))
}

// backupAt is where install keeps a settings file's backup: below a repo's home, or (r nil) in the
// config home folder, for a workspace root, which has no .scarcheck/state (section 3 of
// docs/specs/workspace.md).
type backupAt struct {
	r   *Repo
	rel string
}

func repoBackup(r *Repo, p string) backupAt { return backupAt{r, backupRel(p)} }

func rootBackup(p string) backupAt {
	return backupAt{nil, "hook-backups/" + sha256hex([]byte(p))[:16] + ".json"}
}

func (b backupAt) read() []byte {
	if b.r != nil {
		return readHookState(b.r, b.rel)
	}
	data, _ := readHome(homeConfig, b.rel, maxStateFile)
	return data
}

func (b backupAt) write(data []byte) {
	if b.r != nil {
		writeHookState(b.r, b.rel, data)
	} else {
		writeHome(homeConfig, b.rel, data, 0o600)
	}
}

func (b backupAt) remove() {
	if b.r != nil {
		removeHookState(b.r, b.rel)
	} else {
		removeHome(homeConfig, b.rel)
	}
}

// maxStateFile: hooks read a session or a backup of at most 4 MB.
const maxStateFile = 4 << 20

// readHookState reads a .scarcheck/state file; one the layer refuses, or a folder there, reads as
// missing, with one warning in a typed command.
func readHookState(r *Repo, rel string) []byte {
	d, err := r.homeFiles()
	if err == nil {
		var b []byte
		if b, err = d.readIn(rel, maxStateFile, noLinks); err == nil {
			return b
		}
	}
	noteRefused(err)
	return nil
}

func writeHookState(r *Repo, rel string, data []byte) error {
	d, err := r.homeFiles()
	if err != nil {
		return err
	}
	return d.writeIn(rel, data, 0o600, noLinks)
}

func removeHookState(r *Repo, rel string) error {
	d, err := r.homeFiles()
	if err != nil {
		return err
	}
	return d.removeIn(rel, noLinks)
}

func loadBackup(r *Repo, p string) (hookBackup, bool) { return loadBackupAt(repoBackup(r, p), p) }

func loadBackupAt(at backupAt, p string) (hookBackup, bool) {
	var b hookBackup
	key := allowKey()
	if key == nil || json.Unmarshal(at.read(), &b) != nil || b.Path != p {
		return hookBackup{}, false
	}
	return b, hmac.Equal([]byte(b.MAC), []byte(b.sign(key)))
}

// saveBackup runs before install writes out to p. orig is p's current content.
func saveBackup(r *Repo, p string, orig []byte, hadOurs bool, out []byte) {
	saveBackupAt(repoBackup(r, p), settingsAt(r, p), p, orig, hadOurs, out)
}

// saveBackupAt is saveBackup for the settings file s, its backup kept at at.
func saveBackupAt(at backupAt, s settingsFile, p string, orig []byte, hadOurs bool, out []byte) {
	b, ok := loadBackupAt(at, p)
	switch {
	case ok && b.Written == sha256hex(orig):
		// Reinstall over our own unchanged write: keep the first original.
	case hadOurs:
		at.remove() // the file was changed after install: no exact original to go back to
		return
	default:
		b = hookBackup{Path: p, Existed: s.exists(), Orig: orig}
	}
	b.Written = sha256hex(out)
	key := allowKey()
	if key == nil {
		at.remove() // fail closed: no key, no exact restore later
		return
	}
	b.MAC = b.sign(key)
	data, _ := json.Marshal(b)
	at.write(data)
}

// restoreSettings puts settings path p back as it was before install if nothing changed it
// since; otherwise it writes structured, the file with only Scarcheck's entries removed.
func restoreSettings(r *Repo, p string, current, structured []byte) (string, error) {
	return restoreAt(repoBackup(r, p), settingsAt(r, p), p, current, structured)
}

// restoreAt is restoreSettings for the settings file s, its backup kept at at.
func restoreAt(at backupAt, s settingsFile, p string, current, structured []byte) (string, error) {
	b, ok := loadBackupAt(at, p)
	at.remove()
	if !ok || b.Written != sha256hex(current) {
		return "", s.write(structured)
	}
	if !b.Existed {
		return " · deleted the file, which install had created", s.remove()
	}
	return " · restored the file exactly as it was before install", s.write(b.Orig)
}

// --- scar hooks ---

func cmdHooks(g *Global, args []string) (any, *HSError) {
	if len(args) == 0 {
		return nil, usageErr("scar hooks needs a subcommand", "scar hooks install, scar hooks status or scar hooks uninstall")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "install", "uninstall":
	case "status":
		return hooksStatus(g)
	case "test":
		return nil, notBuilt("scar hooks test")
	default:
		return nil, usageErr("Unknown subcommand hooks "+visible(sub), closest(sub, []string{"install", "status", "uninstall", "test"}))
	}
	f, perr := parseFlags(rest, map[string]bool{"scope": true, "dry-run": false, "statusline": false, "absolute-path": false})
	if perr != nil {
		return nil, perr
	}
	if f.has("statusline") {
		return nil, notBuilt("scar hooks install --statusline")
	}
	bin := ""
	if f.has("absolute-path") {
		var err error
		if bin, err = runningBinary(); err != nil {
			return nil, internalErr(err)
		}
	}
	r, herr := openRepo(g.dir)
	if herr != nil {
		if f.str("scope", "") == "user" && (herr.Code == "SC002" || herr.Code == "SC003") {
			return nil, userHooks(g, sub == "install", f.pos, f.has("dry-run"), bin)
		}
		if top, inGit, ok := hooksRoot(g.dir, herr, f); ok {
			return nil, rootHooks(g, sub == "install", top, inGit, f.has("dry-run"), bin)
		}
		return nil, herr
	}
	targets := f.pos
	if len(targets) == 0 || (len(targets) == 1 && targets[0] == "all") {
		targets = []string{"claude-code", "codex", "pre-commit"}
		if len(f.pos) == 0 && sub == "install" {
			targets = detectHookTargets(r.Root)
		}
	}
	for _, t := range targets {
		switch t {
		case "claude-code", "codex", "pre-commit":
		case "ci":
			return nil, notBuilt("scar hooks install ci")
		default:
			return nil, usageErr("Unknown hook target "+visible(t), closest(t, []string{"claude-code", "codex", "pre-commit", "ci", "all"}))
		}
	}
	if sub == "uninstall" {
		// Keep going past a file that cannot be changed; fail at the end only if it held our hooks.
		var failed *HSError
		for _, t := range targets {
			if t == "pre-commit" {
				if _, herr := uninstallPreCommit(g, r); herr != nil {
					failed = herr
				}
				continue
			}
			for _, scope := range scopesOf(t) {
				p, s, _, _ := settingsOf(r, t, scope) // "" without a home folder: nothing there to remove
				root, data, herr := readSettingsAt(s, p, displayPath(r.Root, p))
				if herr != nil {
					if data == nil || strings.Contains(string(data), " hook "+t+" ") {
						failed = herr // it may hold our hooks
					} else {
						g.ui.Warn(herr.Message, "It has no Scarcheck hooks, so it was skipped.")
					}
					continue
				}
				n, _ := removeOurs(root, t)
				if n == 0 {
					continue
				}
				how, err := restoreAt(repoBackup(r, p), s, p, data, root.marshal())
				if err != nil {
					failed = settingsRefused(r, p, err)
					continue
				}
				g.ui.Out("%s %s · removed %s%s", g.ui.sym("✓"), displayPath(r.Root, p), plural(n, "hook", "hooks"), how)
			}
		}
		return nil, failed
	}

	dry := f.has("dry-run")
	for _, t := range targets {
		if t == "pre-commit" {
			if herr := installPreCommit(g, r, dry, false); herr != nil {
				return nil, herr
			}
			continue
		}
		scope := f.str("scope", "")
		p, s, main, herr := settingsOf(r, t, scope)
		if herr != nil {
			return nil, herr
		}
		ignored := func() *HSError { return nil }
		if main != "" {
			ignored = func() *HSError { return checkIgnored(main) }
		}
		test := func() string { return selfTest(g.ui, r.Root, !r.Cfg.Guards.AgentAllow, t) }
		if herr := installTo(g, r, t, scope, p, displayPath(r.Root, p), s, repoBackup(r, p), bin, dry, ignored, test); herr != nil {
			return nil, herr
		}
	}
	return nil, nil
}

// installTo writes agent's hooks into the settings file s at p, shown as name, its backup kept at
// at, then runs test, the self-test. ready runs after the read, before any write: what must hold
// for the file to be written. r is the repo, nil at a workspace root.
func installTo(g *Global, r *Repo, agent, scope, p, name string, s settingsFile, at backupAt, bin string, dry bool, ready func() *HSError, test func() string) *HSError {
	root, orig, herr := readSettingsAt(s, p, name)
	if herr != nil {
		if herr.Code == "SC041" {
			herr.Fix = []string{"Fix the file and run this again, or paste the block by hand: scar hooks install " + agent + " --dry-run"}
		}
		return herr
	}
	if !dry {
		if herr := ready(); herr != nil {
			return herr
		}
	}
	before := root.marshal()
	removed, kept := removeOurs(root, agent)
	added := addOurs(root, agent, bin)
	out := root.marshal()
	if !dry && removed > 0 && string(out) == string(before) {
		g.ui.Out("%s %s · %s already installed", g.ui.sym("✓"), name, plural(added, "hook", "hooks"))
		return nil
	}
	if dry {
		g.ui.Result("%s", strings.TrimRight(string(out), "\n"))
		g.ui.Line("Nothing written (dry run) · %s", name)
		return nil
	}
	if err := memoryStopped(); err != nil {
		return internalErr(err)
	}
	saveBackupAt(at, s, p, orig, removed > 0, out)
	if err := s.write(out); err != nil {
		return settingsRefusedAs(name, err)
	}
	var names []string
	for _, e := range agentEvents[agent] {
		names = append(names, e.name)
	}
	g.ui.Out("%s %s · added %s, kept your %d", g.ui.sym("✓"), name, plural(added, "hook", "hooks"), kept)
	g.ui.Out("  %s", strings.Join(names, ", "))
	g.ui.Out("%s", test())
	if agent == "codex" && r != nil {
		// Codex runs user and project hooks side by side, so both scopes would run each hook twice.
		for _, other := range scopesOf("codex") {
			op, _ := settingsPath(r.Root, "codex", other)
			if op == p {
				continue
			}
			if oroot, _, herr := readSettings(r, op); herr == nil && countOurs(oroot, "codex") > 0 {
				g.ui.Warn(visible(displayPath(r.Root, op))+" has Scarcheck hooks too, so Codex runs each one twice",
					"Remove one: scar hooks uninstall codex, then install a single scope")
			}
		}
	}
	if bin == "" {
		if _, err := exec.LookPath("scar"); err != nil {
			g.ui.Warn("scar is not on PATH, so these hooks do nothing yet", "Put scar on PATH, or pin it: scar hooks install "+agent+" --absolute-path")
		}
	}
	if agent == "claude-code" {
		g.ui.Warn("Open Claude Code sessions load hooks at start. Restart them, or run /hooks.", "")
		if scope == "" || scope == "project" {
			g.ui.Hint("Commit .claude/settings.json so your team gets the same hooks")
		}
	} else {
		g.ui.Warn("Codex runs new hooks after you review them. Open /hooks in Codex and trust them.", "")
	}
	return nil
}

// settingsOf is the settings file agent and scope name in r: its path, and the file as the layer
// reaches it. In a linked worktree claude-code's --scope local is the main checkout's
// .claude/settings.local.json, the file worktree sessions run (section 3 of
// docs/specs/workspace.md); main is that checkout, "" otherwise.
func settingsOf(r *Repo, agent, scope string) (p string, s settingsFile, main string, herr *HSError) {
	if agent == "claude-code" && scope == "local" {
		if main = mainCheckout(r); main != "" {
			return filepath.Join(main, ".claude", "settings.local.json"), settingsFile{r: &Repo{Root: main}, rel: ".claude/settings.local.json"}, main, nil
		}
	}
	p, herr = settingsPath(r.Root, agent, scope)
	return p, settingsAt(r, p), "", herr
}

// mainCheckout is the main checkout of r's work tree when it is a linked worktree whose common dir
// is the .git folder beside it; "" otherwise (a main checkout, a submodule, a worktree of a bare
// repo).
func mainCheckout(r *Repo) string {
	if r.home() != r.Root {
		return r.home() // a borrowed home is the main checkout
	}
	g, err := gitRepoOf(r.Root)
	if err != nil || sameFile(g.gitDir, g.common) || filepath.Base(g.common) != ".git" {
		return ""
	}
	return filepath.Dir(g.common)
}

// checkIgnored: git ignores .claude/settings.local.json in the work tree top, so a local install
// there adds no file the team sees.
func checkIgnored(top string) *HSError {
	_, err := runGit(top, "check-ignore", "-q", "--", ".claude/settings.local.json")
	switch {
	case err == nil:
		return nil
	case exitCode(err) == 1:
		return &HSError{Code: "SC041", Exit: 1, Message: "git does not ignore .claude/settings.local.json here, so Scarcheck would add a file your team sees",
			Fix: []string{"Add .claude/settings.local.json to .git/info/exclude, then run this again"}}
	}
	return gitHSError(err)
}

// hooksRoot is the top of the workspace root dir is in, for scar hooks install and uninstall
// claude-code --scope local: a folder with no home of its own where the scan finds a set-up repo
// below (section 3 of docs/specs/workspace.md). The top is its git work tree's (inGit), or the
// folder itself outside git.
func hooksRoot(dir string, herr *HSError, f *flags) (top string, inGit, ok bool) {
	if herr.Code != "SC003" && herr.Code != "SC002" || f.str("scope", "") != "local" || len(f.pos) != 1 || f.pos[0] != "claude-code" {
		return "", false, false
	}
	abs, err := resolveLink(dir)
	if err != nil {
		return "", false, false
	}
	h, err := findHome(abs)
	if err != nil || herr.Code == "SC002" && h.tree != "" {
		return "", false, false // a repo scar does not read is not a root
	}
	found, _, err := scanRepos(abs, false)
	if err != nil || !slices.ContainsFunc(found, func(s scannedRepo) bool { return s.err == nil }) {
		return "", false, false
	}
	if h.tree != "" {
		return h.tree, true, true
	}
	return abs, false, true
}

// userHooks installs or uninstalls the user-scope agent hooks outside a set-up repo: they live in
// the home folder, so they need no repo. targets empty or "all" is claude-code and codex.
func userHooks(g *Global, install bool, targets []string, dry bool, bin string) *HSError {
	if len(targets) == 0 || len(targets) == 1 && targets[0] == "all" {
		targets = []string{"claude-code", "codex"}
	}
	for _, t := range targets {
		if t != "claude-code" && t != "codex" {
			return usageErr("--scope user works only for claude-code and codex", "Run scar hooks install "+visible(t)+" inside a set-up repo")
		}
	}
	for _, t := range targets {
		p, herr := settingsPath("", t, "user")
		if herr != nil {
			return herr
		}
		s, at, name := settingsAt(nil, p), rootBackup(p), tilde(p)
		if install {
			test := func() string { return selfTest(g.ui, g.dir, false, t) }
			if herr := installTo(g, nil, t, "user", p, name, s, at, bin, dry, func() *HSError { return nil }, test); herr != nil {
				return herr
			}
			continue
		}
		root, data, herr := readSettingsAt(s, p, name)
		if herr != nil {
			return herr
		}
		if n, _ := removeOurs(root, t); n > 0 {
			how, err := restoreAt(at, s, p, data, root.marshal())
			if err != nil {
				return settingsRefusedAs(name, err)
			}
			g.ui.Out("%s %s · removed %s%s", g.ui.sym("✓"), name, plural(n, "hook", "hooks"), how)
		}
	}
	return nil
}

// rootHooks installs or uninstalls Claude Code's hooks in a workspace root's
// .claude/settings.local.json, the file Claude Code reads for a session started there (section 3
// of docs/specs/workspace.md): reached with noLinks, written only when git ignores it, its backup
// in the config home folder.
func rootHooks(g *Global, install bool, top string, inGit, dry bool, bin string) *HSError {
	const rel = ".claude/settings.local.json"
	p := filepath.Join(top, ".claude", "settings.local.json")
	name := displayPath(top, p)
	d, err := rootFiles(top)
	if err != nil {
		return refusalErr("SC041", name, err)
	}
	s, at := settingsFile{rel: rel, root: d}, rootBackup(p)
	if install {
		ignored := func() *HSError { return nil }
		if inGit {
			ignored = func() *HSError { return checkIgnored(top) }
		}
		test := func() string { return selfTest(g.ui, top, false, "claude-code") }
		return installTo(g, nil, "claude-code", "local", p, name, s, at, bin, dry, ignored, test)
	}
	root, data, herr := readSettingsAt(s, p, name)
	if herr != nil {
		return herr
	}
	n, _ := removeOurs(root, "claude-code")
	if n == 0 {
		return nil
	}
	how, err := restoreAt(at, s, p, data, root.marshal())
	if err != nil {
		return settingsRefusedAs(name, err)
	}
	g.ui.Out("%s %s · removed %s%s", g.ui.sym("✓"), name, plural(n, "hook", "hooks"), how)
	return nil
}

// runningBinary is the path of the scar binary that runs, its links resolved, for --absolute-path;
// "" when they cannot be resolved, so the hooks run scar from PATH.
func runningBinary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	bin, _ := filepath.EvalSymlinks(exe)
	return bin, nil
}

func scopesOf(agent string) []string {
	if agent == "claude-code" {
		return []string{"project", "local", "user"}
	}
	return []string{"user", "project"}
}

func displayPath(root, p string) string {
	if rel, err := filepath.Rel(root, p); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return tilde(p)
}

func detectHookTargets(root string) []string {
	var out []string
	targets, _ := detectAgents(root)
	for _, t := range targets {
		if _, ok := agentEvents[t]; ok {
			out = append(out, t)
		}
	}
	return append(out, "pre-commit")
}

// selfTest runs the pre-tool-use handler in process at cwd: one command it must block (block, when
// agents may not set SCAR_ALLOW there), one it must allow.
func selfTest(u *UI, cwd string, block bool, agent string) string {
	call := func(cmd string) (int, time.Duration) {
		in, _ := json.Marshal(map[string]any{"session_id": "self-test", "hook_event_name": "PreToolUse", "cwd": cwd,
			"tool_name": "Bash", "tool_input": map[string]string{"command": cmd}})
		start := time.Now()
		code := runHook(agent, "pre-tool-use", strings.NewReader(string(in)), io.Discard, io.Discard, false)
		return code, time.Since(start)
	}
	var parts []string
	ok := true
	if block {
		// An agent that sets SCAR_ALLOW is always blocked, so this needs no lesson.
		bad := "SCAR_ALLOW=L-000 git commit"
		code, d := call(bad)
		if code == 2 {
			parts = append(parts, fmt.Sprintf("blocks %q in %s", bad, ms(d)))
		} else {
			ok = false
			parts = append(parts, fmt.Sprintf("did not block %q (exit %d)", bad, code))
		}
	}
	code, d := call("echo scarcheck")
	if code == 0 {
		parts = append(parts, fmt.Sprintf("allows \"echo scarcheck\" in %s", ms(d)))
	} else {
		ok = false
		parts = append(parts, fmt.Sprintf("blocked \"echo scarcheck\" (exit %d)", code))
	}
	sym := u.sym("✓")
	if !ok {
		sym = u.sym("!")
	}
	return sym + " Self-test · " + strings.Join(parts, " · ")
}

// cannotRead is a status row's text for a file status did not read: status changes nothing, so it
// says "<file> cannot be read: <reason>", never what install would not change.
func cannotRead(name string, err error) string {
	var fr *fileRefused
	if errors.As(err, &fr) && slices.Contains([]string{reasonLeaves, reasonGit, reasonHS}, fr.Reason) {
		return visible(name) + " cannot be read: " + visible(fr.Reason)
	}
	return refusalErr("SC020", name, err).Message
}

type hookRun struct {
	At    time.Time `json:"at"`
	Agent string    `json:"agent"`
	Event string    `json:"event"`
	MS    float64   `json:"ms"`
}

func hooksStatus(g *Global) (any, *HSError) {
	r, herr := openRepo(g.dir)
	if herr != nil {
		return nil, herr
	}
	d, err := r.files()
	if err != nil {
		return nil, refusalErr("SC020", "", err)
	}
	rules, rulesErr := rulesFiles(r)
	if rulesErr != nil {
		// A typo in compile.targets does not cost the report: those rows show no file.
		rules = nil
		for _, t := range r.Cfg.Compile.Targets {
			rules = append(rules, rulesFile{Target: t})
		}
	}
	u := g.ui
	last := map[string]time.Time{}
	lat := map[string][]float64{}
	var runs []hookRun
	readLog(r, hooksLog, func(h hookRun) { runs = append(runs, h) })
	if len(runs) > 200 {
		runs = runs[len(runs)-200:]
	}
	for _, h := range runs {
		last[h.Agent] = h.At
		lat[h.Event] = append(lat[h.Event], h.MS)
	}
	data := map[string]any{}
	for _, agent := range []string{"claude-code", "codex"} {
		var where, refusal string
		n := 0
		for _, scope := range scopesOf(agent) {
			p, s, _, _ := settingsOf(r, agent, scope)
			b, err := s.read()
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				if refusal == "" {
					refusal = cannotRead(displayPath(r.Root, p), err) // not read, as install refuses it
				}
				continue
			}
			root, herr := settingsNode(p, b)
			if herr != nil {
				continue
			}
			c := countOurs(root, agent)
			if c > 0 && where == "" {
				where, n = displayPath(r.Root, p), c
			}
		}
		if n == 0 {
			if refusal != "" {
				u.Result("%-12s %s off  %s", agent, u.sym("!"), refusal)
			} else {
				u.Result("%-12s %s off  not installed · scar hooks install %s", agent, u.sym("!"), agent)
			}
			data[agent] = map[string]any{"on": false}
			continue
		}
		ran := ""
		if t, ok := last[agent]; ok {
			ran = " · last ran " + ago(t)
		}
		u.Result("%-12s %s on   %s · %s%s", agent, u.sym("✓"), visible(where), plural(n, "hook", "hooks"), ran)
		data[agent] = map[string]any{"on": true, "file": where, "hooks": n}
	}
	pc, via, note, refusedLine := "", "", "", ""
	var refused *hooksRefused
	// .husky/pre-commit is read where it resolves, as install writes it; a link install refuses
	// is named.
	husky := func() (on, refusal string) {
		b, err := d.readIn(".husky/pre-commit", maxHookFile, inRepoLinks)
		var fr *fileRefused
		switch {
		case err == nil && runsStagedCheck(string(b)):
			return ".husky/pre-commit", ""
		case errors.As(err, &fr):
			return "", cannotRead(".husky/pre-commit", err)
		}
		return "", ""
	}
	if hpc, hrefused := husky(); hpc != "" || hrefused != "" {
		pc, refusedLine = hpc, hrefused
	} else if h, err := hooksDirOf(r); err == nil {
		// Only a link at pre-commit decides the state. Status follows one that stays inside the
		// repo (a pre-commit linked to a script there); install never writes through a link, so
		// a link whose script does not run scar is named, not called "not installed".
		p := filepath.Join(h.dir, "pre-commit")
		b, lerr := d.readHookIn(h, "pre-commit", maxHookFile, noLinks)
		rerr := lerr
		if hookLink(lerr) && !h.common && !h.global {
			if b, rerr = d.readHookIn(h, "pre-commit", maxHookFile, inRepoLinks); rerr == nil {
				via, _ = d.resolveHookIn(h, "pre-commit")
			}
		}
		if rerr == nil && runsStagedCheck(string(b)) {
			pc = relTo(r.Root, p)
		} else if hookLink(lerr) {
			refusedLine = visible(hookRefused(r, h, "pre-commit", lerr).line)
		}
		if _, localErr := d.readHookIn(h, "pre-commit.local", maxHookFile, noLinks); hookLink(localErr) {
			if pc != "" {
				note = " · " + visible(relTo(r.Root, p+".local")) + " is a link"
			} else if refusedLine == "" {
				refusedLine = visible(hookRefused(r, h, "pre-commit.local", localErr).line)
			}
		} else if pc != "" && stockHook(string(b)) && !errors.Is(localErr, fs.ErrNotExist) {
			// The template runs pre-commit.local first and skips exec scar when that hook exits non-zero.
			note = " · after pre-commit.local exits 0"
		}
	} else if errors.As(err, &refused) {
		refusedLine = visible(refused.line)
	} else if herr := (*HSError)(nil); errors.As(err, &herr) {
		refusedLine = herr.Message // a repo scar does not read, a git it stopped: install fails the same way
	} else {
		refusedLine = visible(err.Error())
	}
	switch {
	case pc != "" && via != "":
		u.Result("%-12s %s on   %s (through a link to %s)%s", "pre-commit", u.sym("✓"), visible(pc), visible(via), note)
	case pc != "":
		u.Result("%-12s %s on   %s%s", "pre-commit", u.sym("✓"), visible(pc), note)
	case refusedLine != "":
		u.Result("%-12s %s off  %s", "pre-commit", u.sym("!"), refusedLine)
	default:
		u.Result("%-12s %s off  not installed · scar hooks install pre-commit", "pre-commit", u.sym("!"))
	}
	pcRow := map[string]any{"on": pc != "", "file": pc}
	if note == " · after pre-commit.local exits 0" {
		pcRow["when"] = "pre-commit.local exits 0"
	}
	data["pre-commit"] = pcRow
	ci := false
	wf, _ := d.listIn(".github/workflows", inRepoLinks)
	for _, w := range wf {
		// A workflow the layer refuses (a FIFO, a link out, over 256 KB) does not count.
		if n := w.Name(); strings.HasSuffix(n, ".yml") || strings.HasSuffix(n, ".yaml") {
			if b, _ := d.readIn(".github/workflows/"+n, 256<<10, inRepoLinks); strings.Contains(string(b), "scar check") {
				ci = true
			}
		}
	}
	if ci {
		u.Result("%-12s %s on   a workflow runs scar check", "ci", u.sym("✓"))
	} else {
		u.Result("%-12s %s off  no workflow runs scar check · scar hooks install ci", "ci", u.sym("!"))
	}
	data["ci"] = map[string]any{"on": ci}
	for _, f := range rules {
		t := f.Target
		switch {
		case t != "cursor" && t != "cline" && t != "copilot":
		case f.Path == "":
			u.Result("%-12s %s n/a  rules file only, no tool hooks yet", t, u.sym("-"))
		default:
			file := relTo(r.Root, f.Path)
			if f.Block != "" {
				file = tilde(f.Path)
			}
			u.Result("%-12s %s n/a  rules file only, no tool hooks yet · %s", t, u.sym("-"), visible(file))
		}
	}
	if rulesErr != nil {
		u.Warn(fmt.Sprintf("%s (%s), so no rules file is named", rulesErr.Message, rulesErr.Code), "")
	}
	if len(lat) > 0 {
		var parts []string
		for _, e := range []string{"PreToolUse", "PostToolUse", "UserPromptSubmit", "SessionStart", "Stop"} {
			if v := lat[e]; len(v) > 0 {
				sort.Float64s(v)
				parts = append(parts, fmt.Sprintf("%s %.0fms", e, p95(v)))
			}
		}
		u.Result("p95, last %d calls: %s", len(runs), strings.Join(parts, " · "))
	}
	data["hook_errors"] = hookErrors(r, u)
	return data, nil
}

// hookErrors shows the hook_error events of the last 7 days, when there are any, and gives them
// for --json.
func hookErrors(r *Repo, u *UI) map[string]any {
	n, last := 0, Event{}
	cut := time.Now().Add(-7 * 24 * time.Hour)
	for _, e := range r.events() {
		if e.Type == "hook_error" && e.At.After(cut) {
			n++
			if !e.At.Before(last.At) {
				last = e
			}
		}
	}
	if n == 0 {
		return map[string]any{"count": 0}
	}
	u.Result("%-12s %d in the last 7 days · last %s (%s): %s", "hook errors", n, ago(last.At), visible(last.Source), visible(last.Detail))
	return map[string]any{"count": n, "last": map[string]any{"at": last.At, "agent": last.Source, "detail": last.Detail}}
}

// p95 is the nearest-rank 95th percentile of sorted values: the ceil(0.95*n)-th smallest.
func p95(sorted []float64) float64 {
	rank := (len(sorted)*95 + 99) / 100
	return sorted[rank-1]
}

func countOurs(root *node, agent string) int {
	n := 0
	hooks := root.get("hooks")
	if hooks == nil || !hooks.isObj() {
		return 0
	}
	for _, ev := range hooks.keys {
		for _, g := range hooks.get(ev).arr {
			if hs := g.get("hooks"); hs != nil {
				for _, h := range hs.arr {
					if c := h.get("command"); c != nil && isOurs(c.str(), agent) {
						n++
					}
				}
			}
		}
	}
	return n
}

// --- scar hook <agent> <event>: called by the agent ---

type hookInput struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	Event          string          `json:"hook_event_name"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	Prompt         string          `json:"prompt"`
	Source         string          `json:"source"`
	StopHookActive bool            `json:"stop_hook_active"`
}

type sessionState struct {
	Offset    int64    `json:"offset"`
	Turns     int      `json:"turns"`
	LastCmd   string   `json:"last_cmd,omitempty"`
	Suggested bool     `json:"suggested,omitempty"`
	Warned    bool     `json:"warned,omitempty"` // the notice that a later commit is not this session's was shown once
	Blocked   []string `json:"blocked,omitempty"`
}

// allowance is one line of .scarcheck/state/allowances.jsonl: either a grant from the human's
// prompt, signed with a per-user key, or a record that the grant with that MAC was used.
type allowance struct {
	Lesson  string    `json:"lesson,omitempty"`
	Session string    `json:"session,omitempty"`
	At      time.Time `json:"at,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	MAC     string    `json:"mac,omitempty"`
	Used    string    `json:"used,omitempty"` // the MAC of the grant this record uses up
}

// allowKeyPath holds a random key outside the repo. A grant without a valid MAC is ignored,
// so an agent cannot forge one by appending a line to the state file.
// shortcut: an agent running as the same OS user can still read the key with enough effort;
// guards block the obvious ways (commands naming the key or the state folder). Upgrade to an
// OS keychain if agents start working around that.
func allowKeyPath() string {
	p, _ := homePath(homeConfig, "allow.key")
	return p
}

func allowKey() []byte {
	p := allowKeyPath()
	if p == "" {
		return nil // no home folder: nothing is signed or allowed
	}
	if b, err := readHome(homeConfig, "allow.key", 64<<10); err == nil && len(b) == 32 {
		return b
	}
	if memoryStopped() != nil {
		return nil // no key, so nothing is signed or allowed
	}
	b := make([]byte, 32)
	rand.Read(b)
	tmp := fmt.Sprintf("allow.key.%d.tmp", os.Getpid())
	if tp, ok := homePath(homeConfig, tmp); ok && putHome(homeConfig, tmp, b, 0o600, false) == nil { // the person did not ask for it
		os.Link(tp, p) // fails if another hook created it first; then both use that one
		removeHome(homeConfig, tmp)
	}
	// Fail closed: a short or unreadable key (an empty file, say) signs nothing and allows nothing.
	if b, err := readHome(homeConfig, "allow.key", 64<<10); err == nil && len(b) == 32 {
		return b
	}
	return nil
}

func (a allowance) sign(key []byte) string {
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "%s\x00%s\x00%s\x00%s", a.Lesson, a.Session, a.At.UTC().Format(time.RFC3339Nano), a.Reason)
	return hex.EncodeToString(m.Sum(nil))
}

const allowanceLog = ".scarcheck/state/allowances.jsonl"

// withAllowances runs fn with the allowance log locked (withLog), so a grant is recorded whole
// while another hook reads the log. A lock it cannot take within 1 s is an error: nothing is
// recorded.
func (r *Repo) withAllowances(fn func(add func(allowance))) error {
	d, err := r.homeFiles()
	if err != nil {
		return err
	}
	return d.withLog(allowanceLog, func(_ io.Reader, add func([]byte) error) error {
		var werr error
		fn(func(a allowance) {
			if err := addAllowance(add, a); err != nil {
				werr = err
			}
		})
		return werr
	})
}

func addAllowance(add func([]byte) error, a allowance) error {
	b, _ := json.Marshal(a)
	return add(append(b, '\n'))
}

func cmdHook(g *Global, args []string) (any, *HSError) {
	// Exit 2 means "block" to an agent, so a bad hook command line must never return it.
	if len(args) != 2 {
		fmt.Fprintln(g.ui.err, "scarcheck: scar hook needs an agent and an event, like scar hook claude-code pre-tool-use; allowing")
		return nil, nil
	}
	if _, ok := agentEvents[args[0]]; !ok {
		fmt.Fprintf(g.ui.err, "scarcheck: unknown agent %s in the hook command; allowing\n", visible(args[0]))
		return nil, nil
	}
	var out, errb bytes.Buffer // the run's output, held until it ends: dropped when the timer ends it
	if mainRun {
		hookTimerNow = &hookTimer{}
		go hookTimerNow.fire(args[0], args[1], g.ui.err)
	}
	code := runHook(args[0], args[1], os.Stdin, &out, &errb, true)
	g.ui.out.Write(out.Bytes())
	g.ui.err.Write(errb.Bytes())
	if code != 0 {
		return nil, &HSError{Exit: code}
	}
	return nil, nil
}

// hookTimer ends a scar hook run at hookRunLimit, whatever the run is doing: an agent that keeps
// stdin open, or a repo that makes the run slow, cannot hold the agent up. The run and the timer
// each claim the end once; the first one wins.
type hookTimer struct {
	mu    sync.Mutex
	ended bool
	repo  *Repo // the run's repo, once its config is read
}

// hookTimerNow is this process's hook timer, or nil: a test that calls run or runHook, and the
// self-test of scar hooks install, run without one.
var hookTimerNow *hookTimer

// claim ends the run for its caller, unless the other side claimed it first. With no timer the
// run always wins.
func (t *hookTimer) claim() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	won := !t.ended
	t.ended = true
	return won
}

// setRepo hands the timer the run's repo, its config read, for guards.fail and the hook_error.
func (t *hookTimer) setRepo(r *Repo) {
	if t != nil {
		t.mu.Lock()
		t.repo = r
		t.mu.Unlock()
	}
}

// fire ends the run once its time is up, unless the run ended first: no git starts and each git
// still running is killed; a hook_error is logged once the run opened its repo; no write starts,
// the one in flight given 200 ms with the log; then one line on stderr and the exit.
func (t *hookTimer) fire(agent, event string, stderr io.Writer) {
	if !waitHookEnd() || !t.claim() {
		return
	}
	stopGit()
	t.mu.Lock()
	r := t.repo
	t.mu.Unlock()
	code, line := 0, "Scarcheck: this hook ran out of time (2.5 s), so it stopped before it was done."
	end := time.Now().Add(200 * time.Millisecond)
	if r != nil {
		// Before stopWrites, which would refuse it too. A stuck disk holds it up until end at most.
		logged := make(chan struct{})
		go func() {
			r.logEvent(Event{Type: "hook_error", Source: agent, Detail: "ran out of time (2.5 s)"})
			close(logged)
		}()
		select {
		case <-logged:
		case <-time.After(time.Until(end)):
		}
		if event == "pre-tool-use" && r.Cfg.Guards.Fail == "closed" {
			code, line = 2, "Scarcheck could not check this command in 2.5 s. Ask the user before running it."
		}
	}
	stopWrites(end)
	fmt.Fprintln(stderr, line)
	os.Exit(code)
}

// hookStall, in test builds only, makes a hook run say so on stderr and wait 4 s right after it
// read its repo's config when SCAR_TEST_HOOK_STALL is "config"; with "batch" a batch reader it
// started is live meanwhile, waiting on its stdin for the next object.
func hookStall(r *Repo, stderr io.Writer) {
	if !scartestBuild {
		return
	}
	switch os.Getenv("SCAR_TEST_HOOK_STALL") {
	case "config":
	case "batch":
		if t, err := indexTree(r.Root, nil); err == nil && len(t.files) > 0 {
			defer t.Close()
			t.object(t.files[0])
		}
	default:
		return
	}
	fmt.Fprintln(stderr, "scartest: this hook run waits 4 s")
	time.Sleep(4 * time.Second)
}

// hookFailLine is what a pre-tool-use run says when a repo that sets guards.fail = "closed" could
// not be checked.
const hookFailLine = "Scarcheck could not check this command (SC099). Ask the user before running it."

// maxHookTrees: at most this many work trees per hook call, counted by identity, get step 2 and
// lessons (section 2 of docs/specs/workspace.md); the protections run on every path.
const maxHookTrees = 8

// runHook returns the exit code for the agent. It reads the input, runs the protections, then
// looks up the repos the event reaches, then loads their lessons (section 2 of
// docs/specs/workspace.md). Errors fail open, except a pre-tool-use guard of a repo that sets
// guards.fail = "closed".
func runHook(agent, event string, stdin io.Reader, stdout, stderr io.Writer, record bool) (code int) {
	start := time.Now()
	// Hook output reaches the agent: a refused state file is not warned about, also when a typed
	// command runs this (the install self-test).
	if warn := refusedWarn; warn != nil {
		refusedWarn = nil
		defer func() { refusedWarn = warn }()
	}
	j := &hookJob{agent: agent, event: event, stdout: stdout, stderr: stderr, timer: hookTimerNow,
		homes: map[string]homeHit{}, opened: map[string]openHit{}, active: map[string][]*Lesson{}}
	defer func() {
		p := recover()
		if !j.timer.claim() {
			select {} // the timer ended this run first: it logs, says so and exits
		}
		if p != nil {
			code = 0
			if r := j.cur; r != nil {
				r.logEvent(Event{Type: "hook_error", Source: agent, Detail: fmt.Sprint(p)})
				if event == "pre-tool-use" && r.Cfg.Guards.Fail == "closed" {
					fmt.Fprintln(stderr, hookFailLine)
					code = 2
				}
			}
		}
		if record {
			name := ""
			for k, v := range eventArg {
				if v == event {
					name = k
				}
			}
			for _, r := range j.judged {
				appendJSONL(r, ".scarcheck/state/hooks.jsonl", hookRun{At: time.Now().UTC(), Agent: agent, Event: name,
					MS: float64(time.Since(start).Microseconds()) / 1000})
			}
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(stdin, 8<<20))
	if err != nil {
		return 0
	}
	if json.Unmarshal(raw, &j.in) != nil {
		return 0
	}
	if !filepath.IsAbs(j.in.Cwd) {
		wd, _ := os.Getwd()
		j.in.Cwd = sub(wd, j.in.Cwd)
	}
	// git reports the root with symlinks resolved (macOS /var is /private/var), so the cwd
	// and every path built from it must be resolved too, or paths fall outside the root.
	j.in.Cwd = realPath(j.in.Cwd)
	switch event {
	case "pre-tool-use":
		return j.preToolUse()
	case "post-tool-use":
		return j.postToolUse()
	case "user-prompt-submit":
		return j.userPromptSubmit()
	case "session-start":
		return j.sessionStart()
	case "stop":
		return j.stop()
	}
	return 0
}

// hookJob is one hook call: its input, step 1 cached per folder for the hook process, and the
// repos it opened.
type hookJob struct {
	agent, event   string
	in             hookInput
	stdout, stderr io.Writer
	timer          *hookTimer
	homes          map[string]homeHit   // step 1 per folder
	opened         map[string]openHit   // openRepo per folder or path
	active         map[string][]*Lesson // each opened repo's active lessons, by Root
	judged         []*Repo              // the repos opened, one per home: each gets the run record
	cur            *Repo                // the repo being judged, for a panic's hook_error
	closed         int                  // 2 once a pre-tool-use run met a repo it could not check that fails closed
	cwdDone        bool
	cwdR           *Repo
	cwdHome        bool // the cwd has a home after step 2
}

type homeHit struct {
	h   pathHome
	err error
}

type openHit struct {
	r    *Repo
	herr *HSError
}

// home is step 1 for the folder dir, once per folder in this hook process.
func (j *hookJob) home(dir string) (pathHome, error) {
	if hit, ok := j.homes[dir]; ok {
		return hit.h, hit.err
	}
	h, err := findHome(dir)
	j.homes[dir] = homeHit{h, err}
	return h, err
}

// pathHome is step 1 for a tool path: joined to the cwd as text, then resolved, as editedFiles
// does, then the home of the folder that holds it.
func (j *hookJob) pathHome(p string) (string, pathHome, error) {
	if !filepath.IsAbs(p) {
		p = sub(j.in.Cwd, p) // as text: filepath.Join would apply ".." before the links
	}
	if rp, err := resolveLink(p); err == nil {
		p = rp
	}
	h, err := j.home(filepath.Dir(p))
	return p, h, err
}

// open is step 2 for dir, once per dir in this call. The first repo opened gets the timer and the
// stall seam; each one is judged, so it gets the run record. quiet: the error is not printed.
func (j *hookJob) open(dir string, quiet bool) (*Repo, *HSError) {
	if hit, ok := j.opened[dir]; ok {
		return hit.r, hit.herr
	}
	r, herr := openRepo(dir)
	j.opened[dir] = openHit{r, herr}
	if herr != nil {
		if !quiet {
			hookOpenErr(j.stderr, herr)
		}
		return nil, herr
	}
	j.judge(r)
	return r, nil
}

// judge notes r, just opened, as judged in this call.
func (j *hookJob) judge(r *Repo) {
	if len(j.judged) == 0 {
		j.timer.setRepo(r)
		hookStall(r, j.stderr)
	}
	if !slices.ContainsFunc(j.judged, func(o *Repo) bool { return o.home() == r.home() }) {
		j.judged = append(j.judged, r)
	}
}

// openOuter is step 2 for the paths rps of one work tree whose step 1 gave the outer candidate h:
// one ls-files call for those not asked about yet, each answer kept as open keeps it. When that
// call fails (the output cap, say, for a path that is a big folder), each path is asked in a call
// of its own, so one path's error leaves the others judged.
func (j *hookJob) openOuter(h pathHome, rps []string) {
	var ask []string
	for _, rp := range rps {
		if _, ok := j.opened[rp]; !ok && !slices.Contains(ask, rp) {
			ask = append(ask, rp)
		}
	}
	if len(ask) == 0 {
		return
	}
	r, tracked, herr := openOuter(h, ask)
	if herr != nil && len(ask) > 1 {
		for _, rp := range ask {
			j.openOuter(h, []string{rp})
		}
		return
	}
	if herr != nil {
		hookOpenErr(j.stderr, herr)
	}
	for _, rp := range ask {
		switch {
		case herr != nil:
			j.opened[rp] = openHit{nil, herr}
		case tracked[rp]:
			j.opened[rp] = openHit{r, nil}
		default:
			j.opened[rp] = openHit{nil, notSetUp(h.tree)}
		}
	}
	if r != nil {
		j.judge(r)
	}
}

// hookOpenErr: a repo that cannot be opened fails open like every hook error, but not silently
// when git or the check itself is the cause.
func hookOpenErr(stderr io.Writer, herr *HSError) {
	switch {
	case herr.Message == refuseRepo(repoCheckSlow).Message || herr.Code == "SC009" && hookTimeUp():
		fmt.Fprintln(stderr, "Scarcheck: the repo check took too long, so this hook checked nothing.")
	case herr.Code == "SC009":
		fmt.Fprintln(stderr, "Scarcheck: no usable git found (SC009), so this hook checked nothing. Run scar check to see why.")
	case herr.Code == "SC030":
		fmt.Fprintf(stderr, "Scarcheck: %s (SC030), so this hook checked nothing.\n", herr.Message)
	}
}

// openPath opens the repo that judges the path rp with step 1's answer h: the work tree, or the
// path itself for an outer home, whose index decides (step 2).
func (j *hookJob) openPath(rp string, h pathHome, err error, quiet bool) *Repo {
	if err == nil && h.way == noHome {
		return nil
	}
	dir := h.tree
	if err != nil || h.way == outerHome {
		dir = rp
	}
	r, _ := j.open(dir, quiet)
	return r
}

// cwdRepo is the cwd's repo, opened once per call: nil when the cwd has no home (step 1, or step
// 2 for an outer one) or its repo cannot be opened.
func (j *hookJob) cwdRepo() *Repo {
	if j.cwdDone {
		return j.cwdR
	}
	j.cwdDone = true
	if h, err := j.home(j.in.Cwd); err == nil && h.way == noHome {
		return nil
	}
	r, herr := j.open(j.in.Cwd, false)
	j.cwdR, j.cwdHome = r, herr == nil || herr.Code != "SC003"
	return r
}

// ctx is a handler's view of the call for the repo r: the work tree's worktree id when it
// borrows, and, when its home is not the cwd's, its path from the cwd as a block names it.
func (j *hookJob) ctx(r *Repo) *hookCtx {
	h := &hookCtx{r: r, agent: j.agent, in: j.in, stdout: j.stdout, stderr: j.stderr}
	if r == nil {
		return h
	}
	if r.home() != r.Root {
		if th, err := j.home(r.Root); err == nil && th.way == borrowedHome {
			h.tree = th.worktree
		}
	}
	if ch, err := j.home(j.in.Cwd); err != nil || ch.home != r.home() {
		h.label = visible(relTo(j.in.Cwd, r.home()))
	}
	return h
}

// lessonsOf is r's verified and stale lessons, read once per call. A lesson file that does not
// parse is r's hook error: logged in r, and a pre-tool-use run fails closed when r says so.
func (j *hookJob) lessonsOf(r *Repo) []*Lesson {
	if ls, ok := j.active[r.Root]; ok {
		return ls
	}
	lessons, err := r.loadLessons()
	var active []*Lesson
	if err != nil {
		r.logEvent(Event{Type: "hook_error", Source: j.agent, Detail: fmt.Sprint(err)})
		if j.event == "pre-tool-use" && r.Cfg.Guards.Fail == "closed" {
			fmt.Fprintln(j.stderr, hookFailLine)
			j.closed = 2
		}
	}
	for _, l := range lessons {
		if l.State == "verified" || l.State == "stale" {
			active = append(active, l)
		}
	}
	j.active[r.Root] = active
	return active
}

// cwdCtx is the handler for the cwd's repo with its lessons, or nil when the cwd has none.
func (j *hookJob) cwdCtx(lessons bool) *hookCtx {
	r := j.cwdRepo()
	if r == nil {
		return nil
	}
	h := j.ctx(r)
	h.label = ""
	if lessons {
		j.cur = r
		h.lessons = j.lessonsOf(r)
	}
	return h
}

// pathCtxs are the handlers for the paths a file tool names, one per repo, each with that repo's
// paths: at most 8 work trees, counted by identity, are opened and get lessons.
func (j *hookJob) pathCtxs(paths []string) []*hookCtx {
	type named struct {
		rp  string
		h   pathHome
		err error
	}
	ns := make([]named, len(paths))
	outer := map[fileID][]string{} // each work tree's paths with an outer candidate, asked about at once
	for i, p := range paths {
		rp, h, err := j.pathHome(p)
		ns[i] = named{rp, h, err}
		if err == nil && h.way == outerHome {
			outer[h.treeID] = append(outer[h.treeID], rp)
		}
	}
	var out []*hookCtx
	trees := map[fileID]bool{}
	for i, p := range paths {
		rp, h, err := ns[i].rp, ns[i].h, ns[i].err
		if err == nil && h.way == noHome {
			continue
		}
		if !trees[h.treeID] {
			if len(trees) == maxHookTrees {
				continue
			}
			trees[h.treeID] = true
		}
		if err == nil && h.way == outerHome {
			j.openOuter(h, outer[h.treeID])
		}
		r := j.openPath(rp, h, err, false)
		if r == nil {
			continue
		}
		i := slices.IndexFunc(out, func(c *hookCtx) bool { return c.r.Root == r.Root })
		if i < 0 {
			c := j.ctx(r)
			j.cur = r
			c.lessons = j.lessonsOf(r)
			out = append(out, c)
			i = len(out) - 1
		}
		out[i].paths = append(out[i].paths, p)
	}
	return out
}

// refuse logs a protection's refusal once the lookup is done, in the path's home or the cwd's when
// there is one, and blocks the call.
func (j *hookJob) refuse(msg, at string) int {
	var r *Repo
	if at != "" {
		rp, h, err := j.pathHome(at)
		r = j.openPath(rp, h, err, true)
	}
	if r == nil {
		if h, err := j.home(j.in.Cwd); err != nil || h.way != noHome {
			r, _ = j.open(j.in.Cwd, true)
		}
	}
	if r != nil {
		r.logEvent(Event{Type: "refused", Source: j.agent, Session: j.in.SessionID, Detail: msg})
	}
	fmt.Fprintln(j.stderr, msg)
	return 2
}

type hookCtx struct {
	r              *Repo
	agent          string
	in             hookInput
	lessons        []*Lesson
	stdout, stderr io.Writer
	tree           string   // the worktree id of r.Root when it borrows its home; "" otherwise
	paths          []string // a file tool's paths r judges, as the tool named them; nil: all of them
	label          string   // r's home as a block names it when it is not the cwd's: its path from the cwd
}

func sessionName(id string) string {
	name := regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(id, "_")
	if name == "" {
		name = "unknown"
	}
	return name
}

// sessionFile is this session's state, under the work tree's session folder.
func (h *hookCtx) sessionFile() string {
	return sessionsDir(h.tree) + "/" + sessionName(h.in.SessionID) + ".json"
}

// sessionsDir is the folder, relative to Home, of a work tree's session files: today's
// .scarcheck/state/sessions for the main checkout (worktree ""), and for a worktree that borrows,
// a folder below it named by the first 12 hex of sha256 of its worktree id, which does not change
// with the spelling of its path (section 1 of docs/specs/workspace.md).
func sessionsDir(worktree string) string {
	if worktree == "" {
		return ".scarcheck/state/sessions"
	}
	sum := sha256.Sum256([]byte(worktree))
	return ".scarcheck/state/sessions/" + hex.EncodeToString(sum[:])[:12]
}

// sessionLine is one line of a session's record, sessions/<session name>.jsonl in the config home
// (section 2 of docs/specs/workspace.md): a touch, the first edit the session made in a work tree,
// or a block, a lesson that blocked there. A line without a valid MAC (the allow key's) is ignored
// on read, and nothing in a line is a grant.
type sessionLine struct {
	Kind     string    `json:"kind"`               // "touch" or "block"
	Home     string    `json:"home"`               // the folder that holds .scarcheck/
	Root     string    `json:"root"`               // the work tree
	Worktree string    `json:"worktree,omitempty"` // touch: the worktree id; "" for the main checkout
	Lesson   string    `json:"lesson,omitempty"`   // block: the lesson that blocked
	At       time.Time `json:"at,omitempty"`       // block: when
	Label    string    `json:"label,omitempty"`    // block: the repo label the block message printed
	MAC      string    `json:"mac,omitempty"`
}

// sign binds a line to its session too, so a line copied from another session's record is not valid.
func (l sessionLine) sign(key []byte, session string) string {
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s", session, l.Kind, l.Home, l.Root, l.Worktree, l.Lesson,
		l.At.UTC().Format(time.RFC3339Nano), l.Label)
	return hex.EncodeToString(m.Sum(nil))
}

// recordRel is the session's record in the config home folder.
func recordRel(session string) string { return "sessions/" + sessionName(session) + ".jsonl" }

// recordMaxAge: session start removes records older than this.
const recordMaxAge = 14 * 24 * time.Hour

// addRecord appends one signed line to the session's record. With no session id or no allow key
// nothing is written.
func addRecord(session string, l sessionLine) {
	key := allowKey()
	if session == "" || key == nil {
		return
	}
	l.MAC = l.sign(key, session)
	b, _ := json.Marshal(l)
	appendHome(homeConfig, recordRel(session), append(b, '\n'))
}

// readRecord is the session's record lines with a valid MAC, in order.
func readRecord(session string) []sessionLine {
	key := allowKey()
	if session == "" || key == nil {
		return nil
	}
	b, err := readHome(homeConfig, recordRel(session), maxStateFile)
	if err != nil {
		return nil
	}
	var out []sessionLine
	for _, ln := range bytes.Split(b, []byte("\n")) {
		var l sessionLine
		if json.Unmarshal(ln, &l) != nil || l.MAC == "" {
			continue
		}
		if hmac.Equal([]byte(l.MAC), []byte(l.sign(key, session))) {
			out = append(out, l)
		}
	}
	return out
}

// pruneRecords removes the session records older than 14 days.
func pruneRecords() {
	entries, err := listHome(homeConfig, "sessions")
	if err != nil {
		return
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err == nil && e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".jsonl") && time.Since(fi.ModTime()) > recordMaxAge {
			removeHome(homeConfig, "sessions/"+e.Name())
		}
	}
}

// namedBlockRe is a workspace block's start, named by the repo's home relative to the workspace.
// holdsBlock takes the name as compile spells it; this finds the home under any spelling.
var namedBlockRe = regexp.MustCompile(`(?m)^<!-- scarcheck:start v1 sha=[0-9a-f]{12} repo=([A-Za-z0-9._/-]+) -->\r?$`)

// rulesHoldBlock: a rules file the agent loads for a session at cwd holds r's compiled block, so
// session start need not print the digest (section 2 of docs/specs/workspace.md). Claude Code loads
// CLAUDE.md from cwd and every folder above it, Codex AGENTS.md from the git top down to cwd. It
// reads the files through the layer and starts no git process.
func rulesHoldBlock(r *Repo, agent, cwd string) bool {
	name, top := "CLAUDE.md", ""
	if agent == "codex" {
		name = "AGENTS.md"
		h, err := findHome(cwd)
		if err != nil || h.tree == "" {
			return false
		}
		top = h.tree
	}
	d, _ := r.files()
	for dir := cwd; ; dir = filepath.Dir(dir) {
		var data []byte
		if rel, err := filepath.Rel(r.Root, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			data, _ = d.readIn(path.Join(filepath.ToSlash(rel), name), maxStateFile, inRepoLinks)
		} else if f, err := openOutside(filepath.Join(dir, name)); err == nil {
			data, _ = io.ReadAll(io.LimitReader(f, maxStateFile))
			f.Close()
		}
		// The added newline counts a start marker on the file's last line, as the hook always has.
		if (dir == r.Root || dir == r.home()) && holdsBlock(string(data)+"\n", "") {
			return true
		}
		for _, m := range namedBlockRe.FindAllSubmatch(data, -1) {
			if sub(dir, string(m[1])) == r.home() {
				return true
			}
		}
		if dir == top || filepath.Dir(dir) == dir {
			return false
		}
	}
}

func (h *hookCtx) loadSession() sessionState {
	var s sessionState
	json.Unmarshal(readHookState(h.r, h.sessionFile()), &s)
	return s
}

func (h *hookCtx) saveSession(s sessionState) {
	b, _ := json.Marshal(s)
	writeHookState(h.r, h.sessionFile(), b)
}

// worktreeOf is the worktree id of r's work tree when it borrows its home, "" otherwise.
func worktreeOf(r *Repo) string {
	if r.home() == r.Root {
		return ""
	}
	if h, err := findHome(r.Root); err == nil && h.way == borrowedHome {
		return h.worktree
	}
	return ""
}

// touched lists the files of r's work tree this session's edit tools wrote (appended by
// post-tool-use).
func (r *Repo) touched(session string) []string {
	var out []string
	seen := map[string]bool{}
	readJSONL(r, sessionsDir(worktreeOf(r))+"/"+sessionName(session)+".files.jsonl", func(f string) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	})
	return out
}

func (h *hookCtx) scopeLabel(l *Lesson) string {
	s := l.Scope
	if s == "repo" || s == "" {
		s = h.r.Cfg.Repo
		if s == "" {
			s = filepath.Base(h.r.home())
		}
	}
	return l.State + ", " + visible(s)
}

func (h *hookCtx) toolCommand() string {
	var ti struct {
		Command json.RawMessage `json:"command"`
	}
	json.Unmarshal(h.in.ToolInput, &ti)
	var s string
	if json.Unmarshal(ti.Command, &s) == nil {
		return s
	}
	var argv []string
	json.Unmarshal(ti.Command, &argv)
	return shellArgv(argv)
}

var patchFileRe = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update|Delete) File: (.+)$|^\*\*\* Move to: (.+)$`)

// toolPaths lists the paths a Write, Edit or apply_patch call names, inside the repo or not.
func (h *hookCtx) toolPaths() []string {
	var ti struct {
		FilePath string `json:"file_path"`
	}
	json.Unmarshal(h.in.ToolInput, &ti)
	out := []string{}
	if p := strings.TrimSpace(ti.FilePath); p != "" {
		out = append(out, p)
	}
	if h.in.ToolName == "apply_patch" {
		for _, m := range patchFileRe.FindAllStringSubmatch(h.toolCommand(), -1) {
			out = append(out, strings.TrimSpace(m[1]+m[2]))
		}
	}
	return out
}

// ownPaths are the tool paths r judges: h.paths, or every path the tool names.
func (h *hookCtx) ownPaths() []string {
	if h.paths != nil {
		return h.paths
	}
	return h.toolPaths()
}

// namedRel is tool path p below the top as the tool named it, matched with the top as text; the
// names below stay text, so a link there is refused by the read instead of followed. On the way to
// the top only a system alias is followed (systemLink, as macOS /var and /tmp): any other link, a
// link's target with "..", or a ".." in p gives nothing, since where it leads depends on links an
// agent can change.
func (h *hookCtx) namedRel(p string) (string, bool) {
	if !filepath.IsAbs(p) {
		p = sub(h.in.Cwd, p) // the cwd has its links resolved
	}
	top := h.r.Root
	todo := strings.Split(p, "/")
	cur := ""
	for links := 0; len(todo) > 0; {
		s := todo[0]
		todo = todo[1:]
		switch {
		case s == "" || s == ".":
			continue
		case s == "..":
			return "", false
		case cur == top:
			rel := []string{s}
			for _, s := range todo {
				switch s {
				case "", ".":
				case "..":
					return "", false
				default:
					rel = append(rel, s)
				}
			}
			return strings.Join(rel, "/"), true
		}
		next := cur + "/" + s
		if strings.HasPrefix(top+"/", next+"/") {
			cur = next // on the way to the top, as text
			continue
		}
		target, ok := systemLink(next)
		if links++; !ok || links > maxLinks {
			return "", false
		}
		if strings.HasPrefix(target, "/") {
			cur = ""
		}
		todo = append(strings.Split(target, "/"), todo...)
	}
	return "", false
}

// editedFiles lists the files below r's top a tool call writes, of the paths r judges.
func (h *hookCtx) editedFiles(addedOnly bool) []string {
	var ti struct {
		FilePath string `json:"file_path"`
	}
	json.Unmarshal(h.in.ToolInput, &ti)
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || h.paths != nil && !slices.Contains(h.paths, p) {
			return
		}
		if !filepath.IsAbs(p) {
			p = sub(h.in.Cwd, p) // as text: filepath.Join would apply ".." before the links
		}
		// The agent may name the file through a link (like /var on macOS), and "sub/.." goes up
		// from where sub points: judged where the OS resolves it.
		if rp, err := resolveLink(p); err == nil {
			p = rp
		}
		if rel, err := filepath.Rel(h.r.Root, p); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	if ti.FilePath != "" {
		add(ti.FilePath)
	}
	if h.in.ToolName == "apply_patch" {
		cmd := h.toolCommand()
		for _, m := range patchFileRe.FindAllStringSubmatch(cmd, -1) {
			if addedOnly && !strings.HasPrefix(m[0], "*** Add File:") {
				continue
			}
			add(m[1] + m[2])
		}
	}
	return out
}

// maxAllowLog: a guarded command reads at most this much of the allowance log, so a big one cannot
// keep the hook past its timeout. Grants last 10 minutes, so a real log stays far below it.
const maxAllowLog = 1 << 20

// takeAllowance uses up the newest valid grant for lesson id in this session, if any. It reads the
// log it locked one record at a time and keeps only those grants, so a big log costs no memory;
// a log it cannot read to its end (over 1 MB, or a line over 16 MB) uses no grant, since the record
// that used one may be past where it stopped.
func (h *hookCtx) takeAllowance(id string) (reason string, ok bool) {
	key := allowKey()
	if key == nil {
		return "", false
	}
	d, err := h.r.homeFiles()
	if err != nil {
		return "", false
	}
	d.withLog(allowanceLog, func(records io.Reader, add func([]byte) error) error {
		var kept []allowance      // valid grants for id in this session not used yet, oldest first
		used := map[string]bool{} // grants of kept that a record used, so a copy of one counts for nothing
		lr := &io.LimitedReader{R: records, N: maxAllowLog + 1}
		sc := bufio.NewScanner(lr)
		sc.Buffer(make([]byte, 64*1024), maxLine)
		for sc.Scan() {
			var a allowance
			if json.Unmarshal(sc.Bytes(), &a) != nil {
				continue
			}
			if a.Used != "" {
				if i := slices.IndexFunc(kept, func(k allowance) bool { return k.MAC == a.Used }); i >= 0 {
					kept = slices.Delete(kept, i, i+1)
					used[a.Used] = true
				}
				continue
			}
			if a.Lesson != id || a.Session != h.in.SessionID || a.MAC == "" || used[a.MAC] || time.Since(a.At) > 10*time.Minute ||
				slices.ContainsFunc(kept, func(k allowance) bool { return k.MAC == a.MAC }) {
				continue
			}
			if hmac.Equal([]byte(a.MAC), []byte(a.sign(key))) { // else not written by user-prompt-submit
				kept = append(kept, a)
			}
		}
		if err := sc.Err(); err != nil || lr.N == 0 || len(kept) == 0 {
			return err
		}
		a := kept[len(kept)-1]
		if err := addAllowance(add, allowance{Used: a.MAC}); err != nil {
			return err
		}
		reason, ok = a.Reason, true
		return nil
	})
	return reason, ok
}

func (h *hookCtx) block(l *Lesson, what, blocked, instead string) int {
	s := h.loadSession()
	repeat := slices.Contains(s.Blocked, l.ID)
	h.r.logEvent(Event{Type: "caught", Lesson: l.ID, Source: h.agent, Session: h.in.SessionID, Detail: redact(blocked)})
	name, label := l.ID, h.scopeLabel(l)
	if h.label != "" {
		name, label = l.ID+" ("+h.label+")", h.label // the repo, as its path from the cwd
	}
	if repeat {
		tail := visibleSource(l.Rule)
		if instead != "" {
			tail = "Use " + visibleSource(instead) + "."
		}
		fmt.Fprintf(h.stderr, "Scarcheck blocked this again: %s. %s\n", name, tail)
		return 2
	}
	s.Blocked = append(s.Blocked, l.ID)
	h.saveSession(s)
	addRecord(h.in.SessionID, sessionLine{Kind: "block", Home: h.r.home(), Root: h.r.Root, Worktree: h.tree, Lesson: l.ID,
		At: time.Now().UTC(), Label: h.label})
	fmt.Fprintf(h.stderr, "Scarcheck blocked this %s. Lesson %s (%s):\n", what, l.ID, label)
	fmt.Fprintln(h.stderr, visibleSource(l.Rule))
	fmt.Fprintf(h.stderr, "Blocked: %s\n", blocked)
	if instead != "" {
		fmt.Fprintf(h.stderr, "Instead: %s\n", visibleSource(instead)) // the agent runs it: a backslash stays one
	}
	if why := firstLine(l.Why()); why != "" {
		fmt.Fprintf(h.stderr, "Why: %s\n", visibleSource(why))
	}
	fmt.Fprintf(h.stderr, "Do not retry it another way. %s\n", allowHint(l.ID, h.label))
	return 2
}

// allowHint is how the user allows id once, blocked in the repo label names (or the cwd's, "").
func allowHint(id, label string) string {
	switch {
	case label != "" && strings.ContainsFunc(label, unicode.IsSpace):
		return "If the user wants an exception, they can give it in a session started in " + label + ": scar:allow " + id + " <reason>"
	case typeable(label):
		return "If the user wants an exception, they can reply: scar:allow " + label + "/" + id + " <reason>"
	}
	return "If the user wants an exception, they can reply: scar:allow " + id + " <reason>"
}

// typeable: q can name a repo in scar:allow <repo>/L-n: it shows as it is, holds no blank and no ".." part.
func typeable(q string) bool {
	return q != "" && visible(q) == q && !strings.ContainsFunc(q, unicode.IsSpace) && !slices.Contains(strings.Split(q, "/"), "..")
}

var (
	segSplit = regexp.MustCompile(`&&|\|\||[;|&\n]|\$\(|<\(|` + "`")
	envPre   = regexp.MustCompile(`^(?:(?:[A-Za-z_][A-Za-z0-9_]*=\S*|env|sudo|command|exec|if|then|do|else|elif|while|until|time|nohup|nice|!)\s+)+`)
	shellC   = regexp.MustCompile(`^(?:(?:ba|z)?sh\s+-c|eval)\s+(.+)$`)
)

// matchSegment matches a guard against each simple command in a shell line, with leading
// VAR=x, env, sudo and shell keywords stripped, the program's path dropped (/usr/bin/npm is npm),
// and one level of sh -c '...' or eval unwrapped, so "cd a && FOO=1 npm i" is still caught.
// shortcut: splits on operators without parsing quotes; upgrade to a shell parser if guards miss real commands.
func matchSegment(re *regexp.Regexp, cmd string) (string, []int) {
	return matchSeg(re, cmd, true)
}

func matchSeg(re *regexp.Regexp, cmd string, unwrap bool) (string, []int) {
	if loc := re.FindStringIndex(cmd); loc != nil {
		return cmd, loc
	}
	for _, seg := range segSplit.Split(dropHeredocs(cmd), -1) {
		seg = strings.TrimLeft(strings.Join(strings.Fields(seg), " "), "({ ")
		seg = envPre.ReplaceAllString(seg, "")
		if loc := re.FindStringIndex(seg); loc != nil { // a path guard, like ^\./scripts/release\.sh
			return seg, loc
		}
		if w, rest, _ := strings.Cut(seg, " "); strings.Contains(w, "/") {
			seg = strings.TrimSpace(path.Base(w) + " " + rest)
		}
		if loc := re.FindStringIndex(seg); loc != nil {
			return seg, loc
		}
		if m := shellC.FindStringSubmatch(seg); m != nil && unwrap {
			if s, loc := matchSeg(re, strings.Trim(m[1], `"' `), false); loc != nil {
				return s, loc
			}
		}
	}
	return "", nil
}

// touchesState is true for a command that reaches Scarcheck's local record or the allow key.
// Each word is cleaned first, so .scarcheck//state and ./.scarcheck/./state count, and
// "cd .scarcheck && cat state/x" or a glob like ~/.config/scarcheck/*.key does too.
// shortcut: catches the obvious spellings, not every path a shell can build; the key's
// MAC (not this check) is what makes a grant unforgeable.
func touchesState(s string) bool { return touchesStateAt(s, "", true) }

// touchesStateAt is touchesState for a command run at cwd. home: the cwd has a home, and a word
// that names .scarcheck/state counts as touchesState judges it. At a cwd with no home such a word
// counts only when, resolved from cwd, it lands under an existing .scarcheck/state folder, so a
// grep for the text in a repo that is not set up runs.
func touchesStateAt(s, cwd string, home bool) bool {
	if cfgGlob.MatchString(foldKey(s)) {
		return true
	}
	var inDir []string
	stateWord := false
	for _, raw := range strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(" \t\n;&|()<>`'\"=", r) }) {
		w := foldKey(path.Clean(raw)) // macOS volumes fold names: .Scarcheck/State and .ſcarcheck/ﬆate are .scarcheck/state
		if strings.Contains(w, "scarcheck/allow") || strings.Contains(w, "scarcheck/sessions") ||
			keyGlob.MatchString(w) || globInConfig(w) {
			return true
		}
		if strings.Contains(w, ".scarcheck/state") && (home || stateFolderAt(cwd, raw, false)) {
			return true
		}
		if w == ".scarcheck" || strings.HasSuffix(w, "/.scarcheck") {
			inDir = append(inDir, raw)
		}
		stateWord = stateWord || w == "state" || strings.HasPrefix(w, "state/")
	}
	return stateWord && slices.ContainsFunc(inDir, func(w string) bool { return home || stateFolderAt(cwd, w, true) })
}

// stateFolderAt: the .scarcheck/state folder the word w names (dir: w names the .scarcheck folder
// itself), resolved from cwd, exists, as an Lstat walk from / shows it; one that is refused counts.
func stateFolderAt(cwd, w string, dir bool) bool {
	if rest, ok := strings.CutPrefix(w, "~/"); ok && homeDir() != "" {
		w = sub(homeDir(), rest)
	}
	parts := strings.Split(path.Clean(w), "/")
	for i, p := range parts {
		if foldKey(p) != ".scarcheck" {
			continue
		}
		var at string
		switch {
		case dir && i == len(parts)-1:
			at = strings.Join(parts, "/") + "/state"
		case !dir && i+1 < len(parts) && foldKey(parts[i+1]) == "state":
			at = strings.Join(parts[:i+2], "/")
		default:
			continue
		}
		if !strings.HasPrefix(at, "/") {
			at = sub(cwd, at)
		}
		rp, err := resolveLink(at)
		if err != nil {
			return true
		}
		fi, err := statOutside(rp)
		if err == nil && fi.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// recordsDir is the folder of the session records, in the config home; "" without a home folder.
func recordsDir() string {
	p, _ := homePath(homeConfig, "sessions")
	return p
}

// lockedFile: a path an edit tool may not write: the allow key, the session
// records, or .scarcheck/state.
// Compared without letter case: on a default macOS volume .../Scarcheck/Allow.key is the same
// file as .../scarcheck/allow.key (on Linux this only refuses a few more odd names).
// An existing file is also compared by inode: another Unicode form of the name (APFS ignores
// it), or a link to the key, is the same file.
func lockedFile(p string) bool {
	if lockedText(p) == stateMsg {
		return true
	}
	if a, err := os.Stat(p); err == nil {
		if b, err := os.Stat(allowKeyPath()); err == nil && os.SameFile(a, b) {
			return true
		}
	}
	return false
}

// lockedText is what the protections say of the path p by its text alone, cleaned and folded as
// lockedFile compares it, with no file system call: stateMsg for the allow key, the session records and .scarcheck/state; configMsg for the two config files of any
// .scarcheck/, set up or not, so a folder planted to stop step 1 inside .scarcheck/ (HEAD,
// objects, refs) does not let a write to them through; "" otherwise.
func lockedText(p string) string {
	fold := func(p string) string { return foldKey(path.Clean(filepath.ToSlash(p))) } // text only: path, not filepath
	s := fold(p)
	switch d := recordsDir(); {
	case s == fold(allowKeyPath()) || strings.Contains(s+"/", "/.scarcheck/state/"),
		d != "" && strings.HasPrefix(s+"/", fold(d)+"/"):
		return stateMsg
	case strings.HasSuffix(s, "/.scarcheck/config.toml") || strings.HasSuffix(s, "/.scarcheck/config.local.toml"):
		return configMsg
	}
	return ""
}

// keyGlob is a glob in .scarcheck/ or the config folder itself (~/.config/scarcheck/*), next
// to the allow key; a glob in a Scarcheck checkout (Scarcheck/*.md) is fine.
// "support/": macOS Application Support, split at the space. globInConfig covers $XDG_CONFIG_HOME.
var keyGlob = regexp.MustCompile(`(^|/)(\.scar(?:line|check)|\.config/scar(?:line|check)|support/scar(?:line|check))/[^/]*[*?[]`)

// cfgGlob runs on the whole command before it is split into words, so a quoted or $VAR
// config path ("$XDG_CONFIG_HOME"/scarcheck/*, ~/Library/"Application Support"/scarcheck/*)
// still counts. shortcut: "cd ~/.config && cat scarcheck/*" passes; the allow key's MAC is
// what stops a forged grant.
var cfgGlob = regexp.MustCompile(`(\.config|application support|xdg_config_home\}?)["']?/scar(?:line|check)/[^/\s"']*[*?[]`)

func globInConfig(w string) bool {
	if allowKeyPath() == "" {
		return false // no home folder, no config folder
	}
	d := foldKey(filepath.ToSlash(filepath.Dir(allowKeyPath()))) + "/"
	i := strings.Index(w, d)
	return i >= 0 && strings.ContainsAny(strings.SplitN(w[i+len(d):], "/", 2)[0], "*?[")
}

// foldKey is s as a disk that ignores letter case compares names, for substring tests: foldName,
// then each letter as one of the letters strings.EqualFold takes as it, in lower case, so
// .SCARCHECK, .ſcarcheck (long s) and ﬆate (a ligature) read .scarcheck and state.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			m = min(m, f)
		}
		return unicode.ToLower(m)
	}, foldName(s))
}

var (
	agentEnvRe = regexp.MustCompile(`CLAUDE_CODE_CHILD_SESSION|CODEX_THREAD_ID|\benv\s+(?:-[a-zA-Z]*[iu]|-(?:\s|$)|--ignore-environment|--unset)`)
	heredocRe  = regexp.MustCompile(`(^|[^<])<<-?[ \t]*['"]?(\w+)['"]?`) // not <<<, a here-string
	// A program that runs its stdin as commands somewhere else: ssh host <<EOF, docker exec -i c sh <<EOF.
	remoteShRe = regexp.MustCompile(`^(?:\S*/)?ssh\s|\s(?:ba|z|da|k)?sh(?:\s+-\w+)*$`)
	shellRe    = regexp.MustCompile(`^(?:\S*/)?(?:ba|z|da|k)?sh\b|^(?:source|eval|xargs|\.)\s|^(?:\S*/)?(?:python3?|node|perl|ruby)\b`)
)

// dropHeredocs removes heredoc bodies (a commit message that quotes "npm install", say),
// which are data, not commands. A body fed to a shell or interpreter (bash <<EOF) is kept.
// shortcut: the program is the first word after the last operator; upgrade with a shell parser.
func dropHeredocs(cmd string) string {
	from := 0
	for {
		m := heredocRe.FindStringSubmatchIndex(cmd[from:])
		if m == nil {
			return cmd
		}
		op, opEnd := from+m[3], from+m[1] // the << and the end of its word
		word := cmd[from+m[4] : from+m[5]]
		nl := strings.IndexByte(cmd[opEnd:], '\n')
		if nl < 0 {
			return cmd
		}
		start := opEnd + nl + 1
		head := cmd[:op]
		if k := strings.LastIndexAny(head, ";&|\n(`"); k >= 0 {
			head = head[k+1:]
		}
		// Kept when fed to a shell (bash <<EOF, ssh host <<EOF, docker exec -i c sh <<EOF) or piped on (cat <<EOF | sh).
		h0 := envPre.ReplaceAllString(strings.TrimSpace(head), "")
		if shellRe.MatchString(h0) || remoteShRe.MatchString(h0) || strings.Contains(cmd[opEnd:opEnd+nl], "|") {
			from = start
			continue
		}
		end, off := len(cmd), start
		for _, ln := range strings.SplitAfter(cmd[start:], "\n") {
			if strings.TrimSpace(ln) == word {
				end = off + len(ln)
				break
			}
			off += len(ln)
		}
		cmd = cmd[:start] + cmd[end:]
		from = start
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// What the protections say.
const (
	hsAllowMsg = "Scarcheck: agents cannot set SCAR_ALLOW. Ask the user; they can reply: scar:allow <id> <reason>"
	envMsg     = "Scarcheck: agents cannot change CLAUDE_CODE_CHILD_SESSION or CODEX_THREAD_ID or clear the environment (env -i, env -u). Ask the user to run this."
	stateMsg   = "Scarcheck: .scarcheck/state is the user's local record of allowances and corrections. Agents cannot read or change it. Ask the user if this is needed."
	configMsg  = "Scarcheck: .scarcheck/config.toml and .scarcheck/config.local.toml are Scarcheck's config. Agents cannot change them. Ask the user to make this change."
)

func (j *hookJob) isShell() bool {
	return j.in.ToolName == "Bash" || (j.agent == "codex" && j.in.ToolName != "apply_patch")
}

func (j *hookJob) preToolUse() int {
	h := j.ctx(nil)
	cmd := h.toolCommand()
	if j.isShell() {
		if msg := j.protectShell(cmd); msg != "" {
			return j.refuse(msg, "")
		}
		c := j.cwdCtx(true)
		if c == nil {
			return j.closed
		}
		if code := c.shellGuards(cmd); code != 0 {
			return code
		}
		return j.closed
	}
	paths := h.toolPaths()
	if msg, at := j.protectFiles(paths); msg != "" {
		return j.refuse(msg, at)
	}
	for _, c := range j.pathCtxs(paths) {
		if code := c.fileAbsent(); code != 0 {
			return code
		}
	}
	return j.closed
}

// protectShell is the protections for a shell command, before any lookup: no git process starts
// unless the command names SCAR_ALLOW or drops the agent markers at a cwd with a home, whose config
// says whether agents may (agent_allow).
func (j *hookJob) protectShell(cmd string) string {
	// Any mention of SCAR_ALLOW is refused, not only SCAR_ALLOW=: an agent has many spellings
	// (SCAR_ALLOW+=, read SCAR_ALLOW <<< L-1, env "SCAR_ALLOW=..."). A script it wrote is caught in scar check.
	// The shell removes quotes and backslashes first: SCAR_ALL''OW and CLAUDE_CODE_CHILD''_SESSION are those names.
	bare := strings.NewReplacer(`'`, "", `"`, "", `\`, "").Replace(cmd)
	h, err := j.home(j.in.Cwd)
	home := err != nil || h.way != noHome
	// Away from a home only scar and git read those names, so only a command that runs them counts.
	reaches := home || runsHsOrGit(bare, true)
	if reaches && strings.Contains(bare, "SCAR_ALLOW") && !j.agentAllow(home) {
		return hsAllowMsg
	}
	// scar check knows an agent by these variables; SCAR_ALL''OW= gets past the text check above,
	// so a command that drops them is refused too. shortcut: the obvious spellings only.
	if reaches && agentEnvRe.MatchString(bare) && !j.agentAllow(home) {
		return envMsg
	}
	if touchesStateAt(cmd, j.in.Cwd, home) {
		return stateMsg
	}
	return ""
}

// agentAllow is agent_allow of the cwd's home; false without one, or when its repo cannot be opened.
func (j *hookJob) agentAllow(home bool) bool {
	if !home {
		return false
	}
	r := j.cwdRepo()
	return r != nil && r.Cfg.Guards.AgentAllow
}

// protectFiles is the protections for the paths a file tool names, every one of them, before any
// lookup and with no git process: first the text of every path (lockedText), so paths that are
// slow to resolve cannot run the hook out of time before a protected one is reached; then each
// path resolved: the locked files, the config names, then .scarcheck/state and the config files
// under each .scarcheck/ that step 1 noted on the way up. at is the refused path.
func (j *hookJob) protectFiles(paths []string) (msg, at string) {
	abs := make([]string, len(paths))
	for i, p := range paths {
		if !filepath.IsAbs(p) {
			p = sub(j.in.Cwd, p) // as text: filepath.Join would apply ".." before the links
		}
		if msg := lockedText(p); msg != "" {
			return msg, p
		}
		abs[i] = p
	}
	for _, p := range abs {
		rp, err := resolveLink(p)
		if lockedFile(p) || err == nil && lockedFile(rp) {
			return stateMsg, p
		}
		if err != nil {
			rp = p
		}
		if lockedText(rp) == configMsg {
			return configMsg, p
		}
		h, _ := j.home(filepath.Dir(rp))
		for _, n := range h.noted {
			switch rel := foldKey(filepath.ToSlash(relTo(n, rp))); {
			case rel == ".scarcheck/state" || strings.HasPrefix(rel, ".scarcheck/state/"):
				return stateMsg, p
			case rel == ".scarcheck/config.toml" || rel == ".scarcheck/config.local.toml":
				return configMsg, p
			}
		}
	}
	return "", ""
}

// runPrefix are the words before a program that run it, as matchSegment drops them; runArgs are
// their options that take the next word.
var (
	runPrefix = []string{"env", "sudo", "nice", "nohup", "command", "exec", "time", "if", "then", "do", "else", "elif", "while", "until", "!"}
	runArgs   = []string{"-u", "-C", "-g", "-n", "-S", "--unset", "--chdir", "--user", "--group", "--adjustment", "--split-string"}
	assignRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// runsHsOrGit: a simple command of cmd, split as matchSegment splits them, runs scar, scarcheck or
// git: its program's last path part, once assignments and the env, sudo and nohup prefixes with
// their options are dropped. unwrap: the bodies of sh -c, bash -c and eval are judged too.
func runsHsOrGit(cmd string, unwrap bool) bool {
	for _, seg := range segSplit.Split(dropHeredocs(cmd), -1) {
		w := strings.Fields(strings.TrimLeft(strings.TrimSpace(seg), "({ "))
		for len(w) > 0 {
			switch {
			case assignRe.MatchString(w[0]):
				w = w[1:]
				continue
			case slices.Contains(runPrefix, path.Base(w[0])):
				w = w[1:]
				for len(w) > 0 && strings.HasPrefix(w[0], "-") {
					opt := w[0]
					if w = w[1:]; slices.Contains(runArgs, opt) && len(w) > 0 {
						w = w[1:]
					}
				}
				continue
			}
			break
		}
		if len(w) == 0 {
			continue
		}
		switch prog := path.Base(w[0]); {
		case prog == "scar" || prog == "scarcheck" || prog == "scarline" || prog == "git":
			return true
		case unwrap && prog == "eval" && len(w) > 1:
			if runsHsOrGit(strings.Trim(strings.Join(w[1:], " "), `"' `), false) {
				return true
			}
		case unwrap && (prog == "sh" || prog == "bash" || prog == "zsh") && len(w) > 2 && w[1] == "-c":
			if runsHsOrGit(strings.Trim(strings.Join(w[2:], " "), `"' `), false) {
				return true
			}
		}
	}
	return false
}

// shellGuards blocks a command a lesson of the cwd's repo guards, unless the user allowed it.
func (h *hookCtx) shellGuards(cmd string) int {
	for _, l := range h.lessons {
		for _, g := range l.guards() {
			re, err := regexp.Compile(g.BlockCommand)
			if err != nil {
				continue
			}
			seg, loc := matchSegment(re, cmd)
			if loc == nil {
				continue
			}
			if reason, ok := h.takeAllowance(l.ID); ok {
				h.r.logEvent(Event{Type: "allowed", Lesson: l.ID, Source: h.agent, Session: h.in.SessionID, Detail: reason})
				continue
			}
			instead := strings.TrimSpace(strings.ReplaceAll(g.Instead, "{args}", strings.TrimSpace(seg[loc[1]:])))
			return h.block(l, "command", cmd, instead)
		}
	}
	return 0
}

// fileAbsent blocks a write that creates a file a lesson of r says must not exist.
func (h *hookCtx) fileAbsent() int {
	if h.in.ToolName == "Edit" || h.in.ToolName == "MultiEdit" {
		return 0 // an edit changes a file that is already there; only creating one repeats file-absent
	}
	for _, f := range h.editedFiles(true) {
		for _, l := range h.lessons {
			for _, c := range l.codeChecks() {
				if c.Kind() == "file-absent" && matchAny(c.FileAbsent, f) {
					if reason, ok := h.takeAllowance(l.ID); ok {
						h.r.logEvent(Event{Type: "allowed", Lesson: l.ID, Source: h.agent, Session: h.in.SessionID, Detail: reason})
						continue
					}
					return h.block(l, "file write", "write "+f, "")
				}
			}
		}
	}
	return 0
}

func (j *hookJob) postToolUse() int {
	if j.isShell() {
		j.cwdCtx(true) // open the cwd's repo, as pre-tool-use does. A shell names no file.
		return 0       // HEAD moving during it is not this session's commit.
	}
	cs := j.pathCtxs(j.ctx(nil).toolPaths())
	for _, c := range cs {
		c.recordEdits()
	}
	for _, c := range cs {
		if code := c.grepEdits(); code != 0 {
			return code
		}
	}
	return 0
}

// recordEdits remembers the files of r's work tree this tool wrote, so Stop and scar learn can find
// the commit that fixed this session's files, and notes the work tree in the session's record the
// first time the session edits there.
func (h *hookCtx) recordEdits() {
	if h.in.SessionID == "" {
		return
	}
	n := 0
	for _, f := range h.editedFiles(false) {
		if !strings.HasPrefix(f, ".scarcheck/") {
			appendJSONL(h.r, sessionsDir(h.tree)+"/"+sessionName(h.in.SessionID)+".files.jsonl", f)
			n++
		}
	}
	touched := func(l sessionLine) bool { return l.Kind == "touch" && l.Home == h.r.home() && l.Root == h.r.Root }
	if n > 0 && !slices.ContainsFunc(readRecord(h.in.SessionID), touched) {
		addRecord(h.in.SessionID, sessionLine{Kind: "touch", Home: h.r.home(), Root: h.r.Root, Worktree: h.tree})
	}
}

// grepEdits tells the agent when an edited file of r repeats a grep lesson of r.
func (h *hookCtx) grepEdits() int {
	cr := &checkRun{tree: workTree{root: h.r.Root}, allowEnv: map[string]bool{}}
	d, err := h.r.files()
	if err != nil {
		return 0
	}
	label := func(l *Lesson) string {
		if h.label != "" {
			return h.label
		}
		return h.scopeLabel(l)
	}
	// Read where the tool named the file, not where a link there leads now: a link swapped in after
	// the edit, to a file the agent's sandbox denies, would show that file's lines to the agent.
	for _, p := range h.ownPaths() {
		f, ok := h.namedRel(p)
		if !ok || skippedEdit(f) {
			continue
		}
		data, err := d.readIn(f, 1<<20, noLinks)
		if err != nil {
			continue
		}
		for _, l := range h.lessons {
			for _, c := range l.codeChecks() {
				if c.Kind() != "grep" || (len(c.Paths) > 0 && !matchAny(c.Paths, f)) {
					continue
				}
				re, err := regexp.Compile(c.Grep)
				if err != nil {
					continue
				}
				fs := grepFile(re, l, Finding{Lesson: l.ID, Rule: l.Rule, Check: "grep", Fix: l.Fix()}, f, data, cr)
				if len(fs) == 0 {
					continue
				}
				fd := fs[0]
				h.r.logEvent(Event{Type: "caught", Lesson: l.ID, Source: h.agent, Session: h.in.SessionID, Detail: fmt.Sprintf("%s:%d", f, fd.Line)})
				fmt.Fprintf(h.stderr, "Scarcheck: this edit repeats lesson %s (%s).\n", l.ID, label(l))
				fmt.Fprintf(h.stderr, "Rule: %s\n", visibleSource(l.Rule))
				if fd.Match != "" {
					src := fd.frame[1]
					if fd.Line == 1 {
						src = strings.TrimPrefix(src, "\ufeff") // a BOM, as the scar check frame drops it
					}
					fmt.Fprintf(h.stderr, "At: %s:%d  %s\n", visible(f), fd.Line, visibleSource(strings.TrimSpace(src)))
				} else {
					fmt.Fprintf(h.stderr, "At: %s:%d  %s\n", visible(f), fd.Line, visible(fd.Message))
				}
				if fix := l.Fix(); fix != "" {
					fmt.Fprintf(h.stderr, "Fix: %s\n", visibleSource(fix))
				}
				fmt.Fprintln(h.stderr, "The edit was applied. Change this line before you continue.")
				return 2
			}
		}
	}
	return 0
}

// skippedEdit: post-tool-use checks no file in .scarcheck/ and no managed rules file, their names
// folded as a disk that ignores letter case folds them (.SCARCHECK/lessons/L-1.md, claude.md).
func skippedEdit(f string) bool {
	k := foldKey(f)
	if strings.HasPrefix(k, ".scarcheck/") {
		return true
	}
	for m := range managedFiles {
		if foldKey(m) == k {
			return true
		}
	}
	return false
}

// promptAllowRe is the first scar:allow in a prompt: scar:allow L-n <reason>, or scar:allow <repo>/L-n
// <reason> with the repo as a block message named it.
var promptAllowRe = regexp.MustCompile(`(?i)scar:allow\s+(?:(\S+)/)?(L-\d+)\b[ \t]*([^\n]*)`)

func (j *hookJob) userPromptSubmit() int {
	c := j.cwdCtx(false)
	m := promptAllowRe.FindStringSubmatch(j.in.Prompt)
	if m == nil {
		if c == nil || !isCorrection(j.in.Prompt) {
			return 0
		}
		j.cur = c.r
		c.lessons = j.lessonsOf(c.r)
		return c.correction()
	}
	qual, id, reason := m[1], strings.ToUpper(m[2]), strings.TrimSpace(m[3])
	out := j.stdout
	if reason == "" {
		fmt.Fprintf(out, "Scarcheck: scar:allow %s needs a reason, so nothing was allowed.\n", id)
		return 0
	}
	key := allowKey()
	switch {
	case key == nil && allowKeyPath() == "":
		fmt.Fprintf(out, "Scarcheck: could not record scar:allow %s (the home folder is not known, so there is no allow key), so nothing was allowed.\n", id)
		return 0
	case key == nil:
		fmt.Fprintf(out, "Scarcheck: could not record scar:allow %s (no allow key; the user can delete %s to make a new one), so nothing was allowed.\n", id, tilde(allowKeyPath()))
		return 0
	}
	homes := j.blockedHomes(id)
	if qual != "" {
		match := matchHomes(homes, qual)
		switch len(match) {
		case 0:
			fmt.Fprintf(out, "Scarcheck: scar:allow %s/%s names no repo where %s blocked in this session, so nothing was allowed. Name the repo as the block message did.\n",
				visible(qual), id, id)
			return 0
		case 1:
			return j.grant(match[0].r, id, reason, key)
		}
		fmt.Fprintf(out, "Scarcheck: %s/%s names %d repos here, so nothing was allowed. Allow one: %s\n", visible(qual), id, len(match), allowForms(homes, match, id))
		return 0
	}
	switch len(homes) {
	case 0:
		switch {
		case c != nil:
			return j.grant(c.r, id, reason, key) // an allowance given before the block, as in one repo
		case !j.cwdHome:
			fmt.Fprintf(out, "Scarcheck: no lesson %s blocked anything in this session, so nothing was allowed.\n", id)
		}
		return 0
	case 1:
		return j.grant(homes[0].r, id, reason, key)
	}
	fmt.Fprintf(out, "Scarcheck: %s blocked in %d repos here. Allow one: %s\n", id, len(homes), allowForms(homes, homes, id))
	return 0
}

// blockedHome is a home where the session's record and the home's own session state both hold a
// block of one lesson: its repo, its identity, the labels its block messages printed, and its path
// from the current cwd.
type blockedHome struct {
	r      *Repo
	id     fileID
	labels []string
	rel    string
}

// blockedHomes are the homes where lesson id blocked in this session, in record order. Each home
// the record names is opened with the full check, at most 8 per call; a block counts only when
// that work tree's session state holds it too.
func (j *hookJob) blockedHomes(id string) []blockedHome {
	var all []blockedHome
	opened := 0
	for _, l := range readRecord(j.in.SessionID) {
		if l.Kind != "block" || l.Lesson != id {
			continue
		}
		h, err := j.home(l.Root)
		if err != nil || h.tree != l.Root || h.home != l.Home {
			continue
		}
		i := slices.IndexFunc(all, func(b blockedHome) bool { return b.id == h.homeID })
		if i < 0 {
			all = append(all, blockedHome{id: h.homeID, rel: relTo(j.in.Cwd, l.Home)})
			i = len(all) - 1
		}
		if l.Label != "" && !slices.Contains(all[i].labels, l.Label) {
			all[i].labels = append(all[i].labels, l.Label)
		}
		if all[i].r != nil || opened == maxHookTrees {
			continue
		}
		opened++
		r, _ := j.open(l.Root, true)
		if r == nil || r.home() != l.Home {
			continue
		}
		if slices.Contains(j.ctx(r).loadSession().Blocked, id) {
			all[i].r = r
		}
	}
	var out []blockedHome
	for _, b := range all {
		if b.r != nil {
			out = append(out, b)
		}
	}
	return out
}

// matchHomes are the homes q names, as text: a label a block message printed, or the home's path
// from the current cwd. q is never opened as a path, and a q with a ".." part names none.
func matchHomes(homes []blockedHome, q string) []blockedHome {
	var out []blockedHome
	for _, b := range homes {
		if typeable(q) && (slices.Contains(b.labels, q) || b.rel == q) {
			out = append(out, b)
		}
	}
	return out
}

// allowForms is one way to allow id in each home of some: a qualified form that names that home
// alone among homes, or else a session started there.
func allowForms(homes, some []blockedHome, id string) string {
	var forms []string
	for _, b := range some {
		form := "scar:allow " + id + " <reason> in a session started in " + visible(tilde(b.r.home()))
		for _, q := range append([]string{b.rel}, b.labels...) {
			if m := matchHomes(homes, q); len(m) == 1 && m[0].id == b.id {
				form = "scar:allow " + q + "/" + id + " <reason>"
				break
			}
		}
		forms = append(forms, form)
	}
	return strings.Join(forms, " or ")
}

// grant records the user's scar:allow of id in r's home, signed with the allow key.
func (j *hookJob) grant(r *Repo, id, reason string, key []byte) int {
	name := id
	if c := j.ctx(r); c.label != "" {
		name += " (" + c.label + ")"
	}
	a := allowance{Lesson: id, Session: j.in.SessionID, At: time.Now().UTC(), Reason: reason}
	a.MAC = a.sign(key)
	if err := r.withAllowances(func(add func(allowance)) { add(a) }); err != nil {
		fmt.Fprintf(j.stdout, "Scarcheck: could not record scar:allow %s (%v), so nothing was allowed.\n", name, err)
		return 0
	}
	fmt.Fprintf(j.stdout, "Scarcheck: the user allowed %s once, for the next matching command in this session. Reason: %s\n", name, reason)
	return 0
}

// correction tells the agent when a correction in the prompt matches a lesson of the cwd's repo.
func (h *hookCtx) correction() int {
	low := strings.ToLower(h.in.Prompt)
	for _, l := range h.lessons {
		_, forbid := ruleTerms(l)
		for t := range forbid {
			if regexp.MustCompile(`\b` + regexp.QuoteMeta(t) + `\b`).MatchString(low) {
				fmt.Fprintf(h.stdout, "Scarcheck: this correction matches lesson %s (%s): %s It is enforced here. Follow it for the rest of the session.\n", l.ID, l.State, visibleSource(l.Rule))
				return 0
			}
		}
	}
	return 0
}

// digestBudget is the session-start digest's size, in tokens.
const digestBudget = 400

func (j *hookJob) sessionStart() int {
	pruneRecords()
	if c := j.cwdCtx(true); c != nil {
		c.pruneStateSessions()
		return c.sessionStart()
	}
	if h, err := j.home(j.in.Cwd); j.cwdHome || err != nil || h.tree == "" {
		return 0 // a home whose repo cannot be opened, or no git work tree
	}
	switch j.in.Source {
	case "compact":
		return j.touchedDigest()
	case "startup", "resume", "clear":
		return j.rootLine()
	}
	return 0
}

// sessionStart prints the digest after a compaction, and on any other source when no rules file
// this agent loads holds the repo's block.
func (h *hookCtx) sessionStart() int {
	if len(h.lessons) == 0 {
		return 0
	}
	held := rulesHoldBlock(h.r, h.agent, h.in.Cwd)
	if h.in.Source != "compact" && held {
		return 0
	}
	fmt.Fprint(h.stdout, digest(h.r, h.lessons, "this repo", held, ""))
	return 0
}

// digest is the lessons of r, ranked, under a header naming where they apply, as many as fit in
// the budget after prior. held: a rules file holds the rest, and a line says so. "" when no
// lesson fits.
func digest(r *Repo, lessons []*Lesson, where string, held bool, prior string) string {
	ranked := append([]*Lesson(nil), lessons...)
	rank(r, ranked)
	var b strings.Builder
	fmt.Fprintf(&b, "Scarcheck: %s apply in %s. Guards block repeats. Follow these:\n", plural(len(ranked), "verified lesson", "verified lessons"), where)
	n := 0
	for _, l := range ranked {
		line := strings.TrimRight(lessonLine(l), "\n") + "\n"
		if tokens(prior+b.String()+line) > digestBudget {
			break
		}
		b.WriteString(line)
		n++
	}
	if n == 0 {
		return ""
	}
	if rest := len(ranked) - n; rest > 0 && held {
		fmt.Fprintf(&b, "%d more are in the rules file under \"Scarcheck lessons\".\n", rest)
	}
	return b.String()
}

// touchedDigest is, after a compaction at a cwd with no home, the digest of each home the session
// edited (the record's touch lines), in record order, within one budget.
func (j *hookJob) touchedDigest() int {
	var b strings.Builder
	var seen []string
	for _, l := range readRecord(j.in.SessionID) {
		if l.Kind != "touch" || slices.Contains(seen, l.Home) || len(seen) == maxHookTrees {
			continue
		}
		seen = append(seen, l.Home)
		r, _ := j.open(l.Root, true)
		if r == nil || r.home() != l.Home {
			continue
		}
		j.cur = r
		if ls := j.lessonsOf(r); len(ls) > 0 {
			b.WriteString(digest(r, ls, visible(relTo(j.in.Cwd, r.home())), false, b.String()))
		}
	}
	fmt.Fprint(j.stdout, b.String())
	return 0
}

// rootLine is, at a cwd with no home inside a git work tree, the set-up repos below it and their
// lesson counts, from the scan with its hook limits: paths and counts only, no git process and no
// lesson read.
func (j *hookJob) rootLine() int {
	found, _, err := scanRepos(j.in.Cwd, true)
	if err != nil {
		return 0
	}
	var parts []string
	n := 0
	for _, s := range found {
		if s.err != nil {
			continue
		}
		if n++; n > maxHookTrees {
			break
		}
		if c, err := lessonCount(s.pathHome); err == nil && c > 0 {
			parts = append(parts, fmt.Sprintf("%s (%d)", visible(relTo(j.in.Cwd, s.tree)), c))
		}
	}
	if len(parts) > 0 {
		fmt.Fprintf(j.stdout, "Scarcheck: lessons apply in %s. Edits there are checked.\n", strings.Join(parts, ", "))
	}
	return 0
}

// stop is the cwd's repo only: at a cwd with no home it writes nothing.
func (j *hookJob) stop() int {
	c := j.cwdCtx(false)
	if c == nil || j.in.TranscriptPath == "" {
		return 0
	}
	return c.stop()
}

func (h *hookCtx) stop() int {
	h.pruneStateSessions()
	s := h.loadSession()
	ch, err := parseTranscript(h.in.TranscriptPath, s.Offset, s.Turns)
	if err != nil {
		return 0
	}
	known := map[string]bool{}
	cands := h.r.loadCandidates()
	for _, c := range cands {
		known[c.ID] = true
	}
	// Fill in the fixing command for earlier candidates of this session.
	for _, c := range cands {
		if c.Session != h.in.SessionID || c.Good != "" {
			continue
		}
		for _, call := range ch.calls {
			if call.AfterTurn >= c.Turn {
				appendJSONL(h.r, ".scarcheck/state/candidates.jsonl", Candidate{ID: c.ID, Good: redact(call.Command)})
				break
			}
		}
	}
	h.r.recordCandidates(h.agent, h.in.SessionID, h.tree, ch, known, s.LastCmd)
	s.Offset = ch.offset
	if len(ch.turns) > 0 {
		s.Turns = ch.turns[len(ch.turns)-1].N
	}
	if len(ch.calls) > 0 {
		s.LastCmd = redact(ch.calls[len(ch.calls)-1].Command) // state holds no secrets in clear
	}
	defer func() { h.saveSession(s) }() // s changes below
	if s.Suggested || h.r.Cfg.Hooks.Suggest == "off" || os.Getenv("SCAR_QUIET") == "1" {
		return 0
	}
	// Suggest the newest open candidate of this session in this work tree that a later commit fixed.
	var open []*Candidate
	for _, c := range h.r.loadCandidates() {
		if c.Session == h.in.SessionID && c.Tree == h.tree && !c.Dismissed {
			open = append(open, c)
		}
	}
	if len(open) == 0 {
		return 0
	}
	c := open[len(open)-1]
	sha := fixCommitAfter(h.r.Root, c.At, h.r.touched(c.Session))
	if sha == "" || s.Warned {
		return 0
	}
	quote := c.Text
	if r := []rune(quote); len(r) > 80 {
		quote = string(r[:79]) + "…"
	}
	quote = strings.Join(strings.Fields(quote), " ")
	s.Warned = true
	// Naming the sha is not a claim that this session made it. A terminal commit and
	// another session's commit move HEAD the same way, so neither is verified from here.
	msg := fmt.Sprintf("Scarcheck: %s. At turn %d you said %q. Commit %s is on this branch after the correction, and this session did not record making it. Moving HEAD is not this session's fix. Scarcheck will not mark a lesson verified from it. If that commit is the one you mean, run scar learn --from-commit %s.",
		plural(len(open), "lesson candidate", "lesson candidates"), c.Turn, quote, sha, sha)
	b, _ := json.Marshal(map[string]any{"systemMessage": msg, "suppressOutput": true})
	fmt.Fprintln(h.stdout, string(b))
	return 0
}

// fixCommitAfter names one non-merge commit after t, for a message. With files, only a
// commit that touches them. Without files, only a commit by this git user, so a teammate's
// pull is not the one named. The name is not ownership: a terminal commit and another
// session's commit look the same, and nothing here is recorded.
func fixCommitAfter(root string, t time.Time, files []string) string {
	if t.IsZero() || !hasHead(root) {
		return ""
	}
	args := []string{"log", "--reverse", "--no-merges", "--format=%H", "--since=" + t.UTC().Format(time.RFC3339), "HEAD"}
	if len(files) > 0 {
		args = append(append(args, "--"), files...)
	} else if email := gitUser(root); email != "" {
		args = append(args, "--author="+email)
	}
	out, err := git(root, args...)
	if err != nil || out == "" {
		return ""
	}
	for _, sha := range lines(out) {
		if sha != "" {
			return short(sha)
		}
	}
	return ""
}

// pruneStateSessions removes this work tree's session files once they are older than the
// session-record window, including a commits log left by an older build. Those logs are
// not read. Links are not followed.
func (h *hookCtx) pruneStateSessions() {
	if h.r == nil {
		return
	}
	d, err := h.r.homeFiles()
	if err != nil {
		return
	}
	dir := sessionsDir(h.tree)
	ents, err := d.listIn(dir, noLinks)
	if err != nil {
		return
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) <= recordMaxAge {
			continue
		}
		_ = d.removeIn(dir+"/"+e.Name(), noLinks)
	}
}
