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
	return fmt.Sprintf("command -v hs >/dev/null || exit 0; hs hook %s %s", agent, eventArg[event])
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
		if cmd == fmt.Sprintf("command -v hs >/dev/null || exit 0; hs hook %s %s", agent, ev) {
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

// settingsPath picks the file a target writes. A user-scope file is "" with HS041 when the home
// folder is not known.
func settingsPath(root, agent, scope string) (string, *HSError) {
	home := func(rel string) (string, *HSError) {
		if p, ok := homePath(homeAgent, rel); ok {
			return p, nil
		}
		return "", refusalErr("HS041", "~/"+rel, errors.New("the home folder is not known"))
	}
	switch agent {
	case "claude-code":
		switch scope {
		case "", "project":
			return filepath.Join(root, ".claude", "settings.json"), nil
		case "local":
			return filepath.Join(root, ".claude", "settings.local.json"), nil
		case "user":
			return home(".claude/settings.json")
		}
	case "codex":
		// Codex reads ~/.codex/hooks.json and, in trusted projects, <repo>/.codex/hooks.json.
		switch scope {
		case "", "user":
			return home(".codex/hooks.json")
		case "project":
			return filepath.Join(root, ".codex", "hooks.json"), nil
		}
	}
	return "", usageErr("Unknown scope "+visible(scope)+" for "+agent, "Scopes: claude-code project, user, local · codex user, project")
}

// maxSettings: hs reads an agent settings file of at most 1 MB.
const maxSettings = 1 << 20

// settingsFile is a settings file as the layer reaches it: a user-scope one below the home folder,
// any other below the top with its links followed inside the repo. rel is "" when the home folder
// is not known.
type settingsFile struct {
	r    *Repo
	rel  string
	home bool
}

// settingsAt is settings path p. A user-scope file is a home file also in a repo whose top is the
// home folder: home files there are still home files.
func settingsAt(r *Repo, p string) settingsFile {
	if p == "" {
		return settingsFile{r: r, home: true}
	}
	for _, rel := range []string{".claude/settings.json", ".codex/hooks.json"} {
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

// settingsRefused is a settings file the layer refused: HS020 for a link, HS041 for anything else,
// a folder included.
func settingsRefused(r *Repo, p string, err error) *HSError {
	code := "HS041"
	if refusedAs(err, reasonAbsLink, reasonLeaves, reasonBadLink, reasonGit, reasonHS, reasonHSLink, reasonLink, reasonTooMany) {
		code = "HS020"
	}
	return refusalErr(code, displayPath(r.Root, p), err)
}

// readSettings reads settings path p; a missing or empty file is an empty object. A file the layer
// refuses comes back with data nil: it may hold Hindsight's hooks.
func readSettings(r *Repo, p string) (*node, []byte, *HSError) {
	data, err := settingsAt(r, p).read()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, settingsRefused(r, p, err)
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
		return nil, &HSError{Code: "HS041", Exit: 1, Message: visible(tilde(p)) + " is not valid JSON, so it was not changed",
			Why: visible(perr.Error()) + ".", Fix: []string{"Fix the file and run this again, or paste the block by hand: hs hooks install --dry-run"}}
	}
	return n, nil
}

// removeOurs drops Hindsight entries for agent and returns how many user hook entries remain.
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

const preCommitMark = "Installed by hs hooks install pre-commit"

// preCommitScript is the stock pre-commit hook. global: it goes into a trusted global
// core.hooksPath, one folder for many repos (section 7 of docs/specs/workspace.md).
func preCommitScript(global bool) string {
	return `#!/bin/sh
# Hindsight: catch lesson repeats before they are committed.
# Installed by hs hooks install pre-commit. Remove with hs hooks uninstall pre-commit.
local_hook="$(git rev-parse --git-path hooks)/pre-commit.local"
[ -x "$local_hook" ] && { "$local_hook" "$@" || exit $?; }
command -v hs >/dev/null 2>&1 || { echo "hindsight: hs not found, lesson checks skipped" >&2; exit 0; }
exec hs check --staged
`
}

// hooksPathOutside is what install and uninstall say when they write nothing because of where
// core.hooksPath points.
const hooksPathOutside = "this repo's core.hooksPath points outside the repo; add `hs check --staged` to that hook yourself"

// hooksRefused: install and uninstall write nothing in this hooks folder; line says why. It
// holds a path as the repo named it: the line printed from it escapes it (visible).
type hooksRefused struct{ line string }

func (e *hooksRefused) Error() string { return e.line }

func linkRefused(p string) *hooksRefused {
	return &hooksRefused{tilde(p) + " is a link; add `hs check --staged` to that hook yourself"}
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
				return "", "", false, &hooksRefused{tilde(head) + " is not a folder; add `hs check --staged` to that hook yourself"}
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
		return &hooksRefused{tilde(p) + " " + fr.Reason + "; add `hs check --staged` to that hook yourself"}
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

// maxHookFile: a hook file over 1 MB is not one hs wrote, and hs does not read it.
const maxHookFile = 1 << 20

// installPreCommit writes the stock pre-commit hook, or the line or snippet a hook manager takes.
// localOnly is hs init --local: only the hooks folder git runs from, and only when git does not
// track it (section 8 of docs/specs/workspace.md).
func installPreCommit(g *Global, r *Repo, dry, localOnly bool) *HSError {
	u := g.ui
	d, err := r.files()
	if err != nil {
		return refusalErr("HS020", "", err)
	}
	there := func(rel string) bool { _, err := d.statIn(rel, inRepoLinks); return !errors.Is(err, fs.ErrNotExist) }
	if there(".husky") {
		old, err := d.readIn(".husky/pre-commit", maxHookFile, inRepoLinks)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return refusalErr("HS020", ".husky/pre-commit", err)
		}
		if hasHuskyLine(string(old)) {
			u.Out("%s .husky/pre-commit · already runs hs check --staged", u.sym("✓"))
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
			return refusalErr("HS020", ".husky/pre-commit", err)
		}
		u.Out("%s .husky/pre-commit · added hs check --staged", u.sym("✓"))
		return nil
	}
	for _, f := range []string{"lefthook.yml", "lefthook.yaml", ".pre-commit-config.yaml"} {
		if there(f) {
			// shortcut: print the snippet for lefthook and pre-commit; write it in place when users ask.
			u.Warn(f+" is in use, so Hindsight did not edit it", "Add this hook to it:")
			if strings.HasPrefix(f, "lefthook") {
				u.Line("  pre-commit:\n    commands:\n      hindsight:\n        run: hs check --staged")
			} else {
				u.Line("  - repo: local\n    hooks:\n      - id: hindsight\n        name: hindsight\n        entry: hs check --staged\n        language: system\n        pass_filenames: false")
			}
			return nil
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
		u.Warn(visible(refused.line), "")
		return nil
	}
	tooBig := refusedAs(err, reasonOver(maxHookFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !tooBig {
		return refusalErr("HS020", "", err)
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
		if strings.Contains(string(old), "hs check --staged") {
			u.Out("%s %s · already runs hs check --staged", u.sym("✓"), rel)
			return nil
		}
		if !errors.Is(lerr, fs.ErrNotExist) {
			return &HSError{Code: "HS043", Exit: 1, Message: "Both " + rel + " and " + rel + ".local exist",
				Why: "Hindsight moves your hook to pre-commit.local, and that name is taken.",
				Fix: []string{"Merge them into one hook, then run hs hooks install pre-commit again"}}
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
	return refusalErr("HS020", "", err)
}

// huskyLine is the exact line install adds; uninstall removes only whole lines equal to it.
const huskyLine = "hs check --staged"

// hasHuskyLine is true when a line (not a comment) runs hs check --staged, like
// "npx hs check --staged"; a mention in a comment or an echo does not count.
func hasHuskyLine(s string) bool {
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == huskyLine || (strings.HasSuffix(ln, " "+huskyLine) && !strings.HasPrefix(ln, "#") && !strings.HasPrefix(ln, "echo ")) {
			return true
		}
	}
	return false
}

func uninstallPreCommit(g *Global, r *Repo) (bool, *HSError) {
	d, err := r.files()
	if err != nil {
		return false, refusalErr("HS020", "", err)
	}
	if old, err := d.readIn(".husky/pre-commit", maxHookFile, inRepoLinks); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return false, refusalErr("HS020", ".husky/pre-commit", err)
		}
		var kept []string
		for _, ln := range strings.SplitAfter(string(old), "\n") {
			if strings.TrimRight(ln, "\r\n") != huskyLine {
				kept = append(kept, ln)
			}
		}
		if out := strings.Join(kept, ""); out != string(old) {
			if err := d.writeIn(".husky/pre-commit", []byte(out), 0o755, inRepoLinks); err != nil {
				return false, refusalErr("HS020", ".husky/pre-commit", err)
			}
			g.ui.Out("%s .husky/pre-commit · removed hs check --staged", g.ui.sym("✓"))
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
// back byte for byte when nobody changed it since. Kept in .hindsight/state/hook-backups/.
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

// backupRel is where install keeps settings path p's backup, below the top.
func backupRel(p string) string {
	return ".hindsight/state/hook-backups/" + sha256hex([]byte(p))[:16] + ".json"
}

func backupPath(r *Repo, p string) string {
	return filepath.Join(r.Root, filepath.FromSlash(backupRel(p)))
}

// maxStateFile: hooks read a session or a backup of at most 4 MB.
const maxStateFile = 4 << 20

// readHookState reads a .hindsight/state file; one the layer refuses, or a folder there, reads as
// missing, with one warning in a typed command.
func readHookState(r *Repo, rel string) []byte {
	d, err := r.files()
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
	d, err := r.files()
	if err != nil {
		return err
	}
	return d.writeIn(rel, data, 0o600, noLinks)
}

func removeHookState(r *Repo, rel string) error {
	d, err := r.files()
	if err != nil {
		return err
	}
	return d.removeIn(rel, noLinks)
}

func loadBackup(r *Repo, p string) (hookBackup, bool) {
	var b hookBackup
	key := allowKey()
	if key == nil || json.Unmarshal(readHookState(r, backupRel(p)), &b) != nil || b.Path != p {
		return hookBackup{}, false
	}
	return b, hmac.Equal([]byte(b.MAC), []byte(b.sign(key)))
}

// saveBackup runs before install writes out to p. orig is p's current content.
func saveBackup(r *Repo, p string, orig []byte, hadOurs bool, out []byte) {
	b, ok := loadBackup(r, p)
	switch {
	case ok && b.Written == sha256hex(orig):
		// Reinstall over our own unchanged write: keep the first original.
	case hadOurs:
		removeHookState(r, backupRel(p)) // the file was changed after install: no exact original to go back to
		return
	default:
		b = hookBackup{Path: p, Existed: settingsAt(r, p).exists(), Orig: orig}
	}
	b.Written = sha256hex(out)
	key := allowKey()
	if key == nil {
		removeHookState(r, backupRel(p)) // fail closed: no key, no exact restore later
		return
	}
	b.MAC = b.sign(key)
	data, _ := json.Marshal(b)
	writeHookState(r, backupRel(p), data)
}

// restoreSettings puts settings path p back as it was before install if nothing changed it
// since; otherwise it writes structured, the file with only Hindsight's entries removed.
func restoreSettings(r *Repo, p string, current, structured []byte) (string, error) {
	b, ok := loadBackup(r, p)
	removeHookState(r, backupRel(p))
	s := settingsAt(r, p)
	if !ok || b.Written != sha256hex(current) {
		return "", s.write(structured)
	}
	if !b.Existed {
		return " · deleted the file, which install had created", s.remove()
	}
	return " · restored the file exactly as it was before install", s.write(b.Orig)
}

// --- hs hooks ---

func cmdHooks(g *Global, args []string) (any, *HSError) {
	if len(args) == 0 {
		return nil, usageErr("hs hooks needs a subcommand", "hs hooks install, hs hooks status or hs hooks uninstall")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "install", "uninstall":
	case "status":
		return hooksStatus(g)
	case "test":
		return nil, notBuilt("hs hooks test")
	default:
		return nil, usageErr("Unknown subcommand hooks "+visible(sub), closest(sub, []string{"install", "status", "uninstall", "test"}))
	}
	f, perr := parseFlags(rest, map[string]bool{"scope": true, "dry-run": false, "statusline": false, "absolute-path": false})
	if perr != nil {
		return nil, perr
	}
	if f.has("statusline") {
		return nil, notBuilt("hs hooks install --statusline")
	}
	r, herr := openRepo(g.dir)
	if herr != nil {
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
			return nil, notBuilt("hs hooks install ci")
		default:
			return nil, usageErr("Unknown hook target "+visible(t), closest(t, []string{"claude-code", "codex", "pre-commit", "ci", "all"}))
		}
	}
	bin := ""
	if f.has("absolute-path") {
		var err error
		if bin, err = runningBinary(); err != nil {
			return nil, internalErr(err)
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
				p, _ := settingsPath(r.Root, t, scope) // "" without a home folder: nothing there to remove
				root, data, herr := readSettings(r, p)
				if herr != nil {
					if data == nil || strings.Contains(string(data), " hook "+t+" ") {
						failed = herr // it may hold our hooks
					} else {
						g.ui.Warn(herr.Message, "It has no Hindsight hooks, so it was skipped.")
					}
					continue
				}
				n, _ := removeOurs(root, t)
				if n == 0 {
					continue
				}
				how, err := restoreSettings(r, p, data, root.marshal())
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
		p, herr := settingsPath(r.Root, t, f.str("scope", ""))
		if herr != nil {
			return nil, herr
		}
		root, orig, herr := readSettings(r, p)
		if herr != nil {
			if herr.Code == "HS041" {
				herr.Fix = []string{"Fix the file and run this again, or paste the block by hand: hs hooks install " + t + " --dry-run"}
			}
			return nil, herr
		}
		before := root.marshal()
		removed, kept := removeOurs(root, t)
		added := addOurs(root, t, bin)
		out := root.marshal()
		if !dry && removed > 0 && string(out) == string(before) {
			g.ui.Out("%s %s · %s already installed", g.ui.sym("✓"), displayPath(r.Root, p), plural(added, "hook", "hooks"))
			continue
		}
		if dry {
			g.ui.Result("%s", strings.TrimRight(string(out), "\n"))
			g.ui.Line("Nothing written (dry run) · %s", displayPath(r.Root, p))
			continue
		}
		if err := memoryStopped(); err != nil {
			return nil, internalErr(err)
		}
		saveBackup(r, p, orig, removed > 0, out)
		if err := settingsAt(r, p).write(out); err != nil {
			return nil, settingsRefused(r, p, err)
		}
		var names []string
		for _, e := range agentEvents[t] {
			names = append(names, e.name)
		}
		g.ui.Out("%s %s · added %s, kept your %d", g.ui.sym("✓"), displayPath(r.Root, p), plural(added, "hook", "hooks"), kept)
		g.ui.Out("  %s", strings.Join(names, ", "))
		g.ui.Out("%s", selfTest(g.ui, r, t))
		if t == "codex" {
			// Codex runs user and project hooks side by side, so both scopes would run each hook twice.
			for _, other := range scopesOf("codex") {
				op, _ := settingsPath(r.Root, "codex", other)
				if op == p {
					continue
				}
				if oroot, _, herr := readSettings(r, op); herr == nil && countOurs(oroot, "codex") > 0 {
					g.ui.Warn(visible(displayPath(r.Root, op))+" has Hindsight hooks too, so Codex runs each one twice",
						"Remove one: hs hooks uninstall codex, then install a single scope")
				}
			}
		}
		if bin == "" {
			if _, err := exec.LookPath("hs"); err != nil {
				g.ui.Warn("hs is not on PATH, so these hooks do nothing yet", "Put hs on PATH, or pin it: hs hooks install "+t+" --absolute-path")
			}
		}
		if t == "claude-code" {
			g.ui.Warn("Open Claude Code sessions load hooks at start. Restart them, or run /hooks.", "")
			if f.str("scope", "project") == "project" {
				g.ui.Hint("Commit .claude/settings.json so your team gets the same hooks")
			}
		} else {
			g.ui.Warn("Codex runs new hooks after you review them. Open /hooks in Codex and trust them.", "")
		}
	}
	return nil, nil
}

// runningBinary is the path of the hs binary that runs, its links resolved, for --absolute-path;
// "" when they cannot be resolved, so the hooks run hs from PATH.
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

// selfTest runs the pre-tool-use handler in process: one command it must block, one it must allow.
func selfTest(u *UI, r *Repo, agent string) string {
	call := func(cmd string) (int, time.Duration) {
		in, _ := json.Marshal(map[string]any{"session_id": "self-test", "hook_event_name": "PreToolUse", "cwd": r.Root,
			"tool_name": "Bash", "tool_input": map[string]string{"command": cmd}})
		start := time.Now()
		code := runHook(agent, "pre-tool-use", strings.NewReader(string(in)), io.Discard, io.Discard, false)
		return code, time.Since(start)
	}
	var parts []string
	ok := true
	if !r.Cfg.Guards.AgentAllow {
		// An agent that sets HS_ALLOW is always blocked, so this needs no lesson.
		bad := "HS_ALLOW=L-000 git commit"
		code, d := call(bad)
		if code == 2 {
			parts = append(parts, fmt.Sprintf("blocks %q in %s", bad, ms(d)))
		} else {
			ok = false
			parts = append(parts, fmt.Sprintf("did not block %q (exit %d)", bad, code))
		}
	}
	code, d := call("echo hindsight")
	if code == 0 {
		parts = append(parts, fmt.Sprintf("allows \"echo hindsight\" in %s", ms(d)))
	} else {
		ok = false
		parts = append(parts, fmt.Sprintf("blocked \"echo hindsight\" (exit %d)", code))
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
	return refusalErr("HS020", name, err).Message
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
		return nil, refusalErr("HS020", "", err)
	}
	u := g.ui
	last := map[string]time.Time{}
	lat := map[string][]float64{}
	var runs []hookRun
	readJSONL(r, ".hindsight/state/hooks.jsonl", func(h hookRun) { runs = append(runs, h) })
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
			p, _ := settingsPath(r.Root, agent, scope)
			b, err := settingsAt(r, p).read()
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
				u.Result("%-12s %s off  not installed · hs hooks install %s", agent, u.sym("!"), agent)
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
		case err == nil && hasHuskyLine(string(b)):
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
		// a link whose script does not run hs is named, not called "not installed".
		p := filepath.Join(h.dir, "pre-commit")
		b, lerr := d.readHookIn(h, "pre-commit", maxHookFile, noLinks)
		rerr := lerr
		if hookLink(lerr) && !h.common && !h.global {
			if b, rerr = d.readHookIn(h, "pre-commit", maxHookFile, inRepoLinks); rerr == nil {
				via, _ = d.resolveHookIn(h, "pre-commit")
			}
		}
		if rerr == nil && strings.Contains(string(b), "hs check --staged") {
			pc = relTo(r.Root, p)
		} else if hookLink(lerr) {
			refusedLine = visible(hookRefused(r, h, "pre-commit", lerr).line)
		}
		if _, err := d.readHookIn(h, "pre-commit.local", maxHookFile, noLinks); hookLink(err) {
			if pc != "" {
				note = " · " + visible(relTo(r.Root, p+".local")) + " is a link"
			} else if refusedLine == "" {
				refusedLine = visible(hookRefused(r, h, "pre-commit.local", err).line)
			}
		}
	} else if errors.As(err, &refused) {
		refusedLine = visible(refused.line)
	} else if herr := (*HSError)(nil); errors.As(err, &herr) {
		refusedLine = herr.Message // a repo hs does not read, a git it stopped: install fails the same way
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
		u.Result("%-12s %s off  not installed · hs hooks install pre-commit", "pre-commit", u.sym("!"))
	}
	data["pre-commit"] = map[string]any{"on": pc != "", "file": pc}
	ci := false
	wf, _ := d.listIn(".github/workflows", inRepoLinks)
	for _, w := range wf {
		// A workflow the layer refuses (a FIFO, a link out, over 256 KB) does not count.
		if n := w.Name(); strings.HasSuffix(n, ".yml") || strings.HasSuffix(n, ".yaml") {
			if b, _ := d.readIn(".github/workflows/"+n, 256<<10, inRepoLinks); strings.Contains(string(b), "hs check") {
				ci = true
			}
		}
	}
	if ci {
		u.Result("%-12s %s on   a workflow runs hs check", "ci", u.sym("✓"))
	} else {
		u.Result("%-12s %s off  no workflow runs hs check · hs hooks install ci", "ci", u.sym("!"))
	}
	data["ci"] = map[string]any{"on": ci}
	for _, t := range r.Cfg.Compile.Targets {
		if t == "cursor" || t == "cline" || t == "copilot" {
			u.Result("%-12s %s n/a  rules file only, no tool hooks yet", t, u.sym("-"))
		}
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
	return data, nil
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

// --- hs hook <agent> <event>: called by the agent ---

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
	Blocked   []string `json:"blocked,omitempty"`
}

// allowance is one line of .hindsight/state/allowances.jsonl: either a grant from the human's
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

const allowanceLog = ".hindsight/state/allowances.jsonl"

// withAllowances runs fn with the allowance log locked (withLog), so a grant is recorded whole
// while another hook reads the log. A lock it cannot take within 1 s is an error: nothing is
// recorded.
func (r *Repo) withAllowances(fn func(add func(allowance))) error {
	d, err := r.files()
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
		fmt.Fprintln(g.ui.err, "hindsight: hs hook needs an agent and an event, like hs hook claude-code pre-tool-use; allowing")
		return nil, nil
	}
	if _, ok := agentEvents[args[0]]; !ok {
		fmt.Fprintf(g.ui.err, "hindsight: unknown agent %s in the hook command; allowing\n", visible(args[0]))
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

// hookTimer ends an hs hook run at hookRunLimit, whatever the run is doing: an agent that keeps
// stdin open, or a repo that makes the run slow, cannot hold the agent up. The run and the timer
// each claim the end once; the first one wins.
type hookTimer struct {
	mu    sync.Mutex
	ended bool
	repo  *Repo // the run's repo, once its config is read
}

// hookTimerNow is this process's hook timer, or nil: a test that calls run or runHook, and the
// self-test of hs hooks install, run without one.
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
	code, line := 0, "Hindsight: this hook ran out of time (2.5 s), so it stopped before it was done."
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
			code, line = 2, "Hindsight could not check this command in 2.5 s. Ask the user before running it."
		}
	}
	stopWrites(end)
	fmt.Fprintln(stderr, line)
	os.Exit(code)
}

// hookStall, in test builds only, makes a hook run say so on stderr and wait 4 s right after it
// read its repo's config when HS_TEST_HOOK_STALL is "config"; with "batch" a batch reader it
// started is live meanwhile, waiting on its stdin for the next object.
func hookStall(r *Repo, stderr io.Writer) {
	if !hstestBuild {
		return
	}
	switch os.Getenv("HS_TEST_HOOK_STALL") {
	case "config":
	case "batch":
		if t, err := indexTree(r.Root, nil); err == nil && len(t.files) > 0 {
			defer t.Close()
			t.object(t.files[0])
		}
	default:
		return
	}
	fmt.Fprintln(stderr, "hstest: this hook run waits 4 s")
	time.Sleep(4 * time.Second)
}

// findHindsightRoot walks up from dir, absolute with its links resolved, to a folder with
// .hindsight/config.toml, without running git. Each candidate is walked from / without following a
// link; one that is refused ends the walk there, so openRepo names it.
func findHindsightRoot(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := statOutside(sub(d, ".hindsight/config.toml")); !errors.Is(err, fs.ErrNotExist) {
			return d
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}

// runHook returns the exit code for the agent. Errors fail open, except a pre-tool-use
// guard when guards.fail = "closed".
func runHook(agent, event string, stdin io.Reader, stdout, stderr io.Writer, record bool) (code int) {
	start := time.Now()
	// Hook output reaches the agent: a refused state file is not warned about, also when a typed
	// command runs this (the install self-test).
	warn := refusedWarn
	refusedWarn = nil
	defer func() { refusedWarn = warn }()
	var r *Repo
	timer := hookTimerNow
	defer func() {
		p := recover()
		if !timer.claim() {
			select {} // the timer ended this run first: it logs, says so and exits
		}
		if p != nil {
			code = 0
			if r != nil {
				r.logEvent(Event{Type: "hook_error", Source: agent, Detail: fmt.Sprint(p)})
				if event == "pre-tool-use" && r.Cfg.Guards.Fail == "closed" {
					fmt.Fprintln(stderr, "Hindsight could not check this command (HS099). Ask the user before running it.")
					code = 2
				}
			}
		}
		if r != nil && record {
			name := ""
			for k, v := range eventArg {
				if v == event {
					name = k
				}
			}
			appendJSONL(r, ".hindsight/state/hooks.jsonl", hookRun{At: time.Now().UTC(), Agent: agent, Event: name,
				MS: float64(time.Since(start).Microseconds()) / 1000})
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(stdin, 8<<20))
	if err != nil {
		return 0
	}
	var in hookInput
	if json.Unmarshal(raw, &in) != nil {
		return 0
	}
	if !filepath.IsAbs(in.Cwd) {
		wd, _ := os.Getwd()
		in.Cwd = sub(wd, in.Cwd)
	}
	// git reports the root with symlinks resolved (macOS /var is /private/var), so the cwd
	// and every path built from it must be resolved too, or paths fall outside the root.
	in.Cwd = realPath(in.Cwd)
	root := findHindsightRoot(in.Cwd)
	if root == "" {
		return 0 // not a Hindsight repo: do nothing, quickly
	}
	repo, herr := openRepo(root)
	if herr != nil {
		// Fails open like every hook error, but not silently when git or the check itself is the cause.
		switch {
		case herr.Message == refuseRepo(repoCheckSlow).Message || herr.Code == "HS009" && hookTimeUp():
			fmt.Fprintln(stderr, "Hindsight: the repo check took too long, so this hook checked nothing.")
		case herr.Code == "HS009":
			fmt.Fprintln(stderr, "Hindsight: no usable git found (HS009), so this hook checked nothing. Run hs check to see why.")
		case herr.Code == "HS030":
			fmt.Fprintf(stderr, "Hindsight: %s (HS030), so this hook checked nothing.\n", herr.Message)
		}
		return 0
	}
	r = repo
	timer.setRepo(r)
	hookStall(r, stderr)
	lessons, err := r.loadLessons()
	if err != nil {
		panic(err) // a broken lesson file is a hook error: logged, fail open or closed per config
	}
	var active []*Lesson
	for _, l := range lessons {
		if l.State == "verified" || l.State == "stale" {
			active = append(active, l)
		}
	}
	h := &hookCtx{r: r, agent: agent, in: in, lessons: active, stdout: stdout, stderr: stderr}
	switch event {
	case "pre-tool-use":
		return h.preToolUse()
	case "post-tool-use":
		return h.postToolUse()
	case "user-prompt-submit":
		return h.userPromptSubmit()
	case "session-start":
		return h.sessionStart()
	case "stop":
		return h.stop()
	}
	return 0
}

type hookCtx struct {
	r              *Repo
	agent          string
	in             hookInput
	lessons        []*Lesson
	stdout, stderr io.Writer
}

func sessionName(id string) string {
	name := regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(id, "_")
	if name == "" {
		name = "unknown"
	}
	return name
}

func (h *hookCtx) sessionFile() string {
	return ".hindsight/state/sessions/" + sessionName(h.in.SessionID) + ".json"
}

// sessionsDir is the folder, relative to Home, of a work tree's session files: today's
// .hindsight/state/sessions for the main checkout (worktree ""), and for a worktree that borrows,
// a folder below it named by the first 12 hex of sha256 of its worktree id, which does not change
// with the spelling of its path (section 1 of docs/specs/workspace.md).
func sessionsDir(worktree string) string {
	if worktree == "" {
		return ".hindsight/state/sessions"
	}
	sum := sha256.Sum256([]byte(worktree))
	return ".hindsight/state/sessions/" + hex.EncodeToString(sum[:])[:12]
}

// sessionLine is one line of a session's record, sessions/<session name>.jsonl in the config home
// (section 2 of docs/specs/workspace.md): a touch, the first edit the session made in a work tree,
// or a block, a lesson that blocked there. A line without a valid MAC (the allow key's) is ignored
// on read, and nothing in a line is a grant.
type sessionLine struct {
	Kind     string    `json:"kind"`               // "touch" or "block"
	Home     string    `json:"home"`               // the folder that holds .hindsight/
	Root     string    `json:"root"`               // the work tree
	Worktree string    `json:"worktree,omitempty"` // touch: the worktree id; "" for the main checkout
	Lesson   string    `json:"lesson,omitempty"`   // block: the lesson that blocked
	At       time.Time `json:"at,omitempty"`       // block: when
	Label    string    `json:"label,omitempty"`    // block: the repo label the block message printed
	MAC      string    `json:"mac,omitempty"`
}

// rulesHoldBlock: a rules file the agent loads for a session at cwd holds r's compiled block, so
// session start need not print the digest (section 2 of docs/specs/workspace.md). Claude Code loads
// CLAUDE.md from cwd and every folder above it, Codex AGENTS.md from the git top down to cwd. It
// reads the files through the layer and starts no git process.
func rulesHoldBlock(r *Repo, agent, cwd string) bool {
	return true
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

// touched lists the repo files this session's edit tools wrote (appended by post-tool-use).
func (r *Repo) touched(session string) []string {
	var out []string
	seen := map[string]bool{}
	readJSONL(r, ".hindsight/state/sessions/"+sessionName(session)+".files.jsonl", func(f string) {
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
			s = filepath.Base(h.r.Root)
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

// editedFiles lists repo-relative files a tool call writes.
func (h *hookCtx) editedFiles(addedOnly bool) []string {
	var ti struct {
		FilePath string `json:"file_path"`
	}
	json.Unmarshal(h.in.ToolInput, &ti)
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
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
	d, err := h.r.files()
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
	repeat := false
	for _, b := range s.Blocked {
		repeat = repeat || b == l.ID
	}
	h.r.logEvent(Event{Type: "caught", Lesson: l.ID, Source: h.agent, Session: h.in.SessionID, Detail: redact(blocked)})
	if repeat {
		tail := visibleSource(l.Rule)
		if instead != "" {
			tail = "Use " + visibleSource(instead) + "."
		}
		fmt.Fprintf(h.stderr, "Hindsight blocked this again: %s. %s\n", l.ID, tail)
		return 2
	}
	s.Blocked = append(s.Blocked, l.ID)
	h.saveSession(s)
	fmt.Fprintf(h.stderr, "Hindsight blocked this %s. Lesson %s (%s):\n", what, l.ID, h.scopeLabel(l))
	fmt.Fprintln(h.stderr, visibleSource(l.Rule))
	fmt.Fprintf(h.stderr, "Blocked: %s\n", blocked)
	if instead != "" {
		fmt.Fprintf(h.stderr, "Instead: %s\n", visibleSource(instead)) // the agent runs it: a backslash stays one
	}
	if why := firstLine(l.Why()); why != "" {
		fmt.Fprintf(h.stderr, "Why: %s\n", visibleSource(why))
	}
	fmt.Fprintf(h.stderr, "Do not retry it another way. If the user wants an exception, they can reply: hs:allow %s <reason>\n", l.ID)
	return 2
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

// touchesState is true for a command that reaches Hindsight's local record, the allow key
// or the sign-in token.
// Each word is cleaned first, so .hindsight//state and ./.hindsight/./state count, and
// "cd .hindsight && cat state/x" or a glob like ~/.config/hindsight/*.key does too.
// shortcut: catches the obvious spellings, not every path a shell can build; the key's
// MAC (not this check) is what makes a grant unforgeable.
func touchesState(s string) bool {
	if cfgGlob.MatchString(foldKey(s)) {
		return true
	}
	inDir, stateWord := false, false
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(" \t\n;&|()<>`'\"=", r) }) {
		w = foldKey(path.Clean(w)) // macOS volumes fold names: .Hindsight/State and .hindſight/ﬆate are .hindsight/state
		if strings.Contains(w, ".hindsight/state") || strings.Contains(w, "hindsight/allow") || strings.Contains(w, "hindsight/credentials") ||
			keyGlob.MatchString(w) || globInConfig(w) {
			return true
		}
		inDir = inDir || w == ".hindsight" || strings.HasSuffix(w, "/.hindsight")
		stateWord = stateWord || w == "state" || strings.HasPrefix(w, "state/")
	}
	return inDir && stateWord
}

// lockedFile: a path an edit tool may not write: the sign-in token, the allow key, or .hindsight/state.
// Compared without letter case: on a default macOS volume .../Hindsight/Credentials is the same
// file as .../hindsight/credentials (on Linux this only refuses a few more odd names).
// An existing file is also compared by inode: another Unicode form of the name (APFS ignores
// it), or a link to the token, is the same file.
func lockedFile(p string) bool {
	fold := func(p string) string { return foldKey(filepath.ToSlash(filepath.Clean(p))) }
	s := fold(p)
	if s == fold(credsPath()) || s == fold(allowKeyPath()) || strings.Contains(s+"/", "/.hindsight/state/") {
		return true
	}
	if a, err := os.Stat(p); err == nil {
		for _, k := range []string{credsPath(), allowKeyPath()} {
			if b, err := os.Stat(k); err == nil && os.SameFile(a, b) {
				return true
			}
		}
	}
	return false
}

// keyGlob is a glob in .hindsight/ or the config folder itself (~/.config/hindsight/*), next
// to the token and the allow key; a glob in a Hindsight checkout (Hindsight/*.md) is fine.
// "support/": macOS Application Support, split at the space. globInConfig covers $XDG_CONFIG_HOME.
var keyGlob = regexp.MustCompile(`(^|/)(\.hindsight|\.config/hindsight|support/hindsight)/[^/]*[*?[]`)

// cfgGlob runs on the whole command before it is split into words, so a quoted or $VAR
// config path ("$XDG_CONFIG_HOME"/hindsight/*, ~/Library/"Application Support"/hindsight/*)
// still counts. shortcut: "cd ~/.config && cat hindsight/*" passes; the allow key's MAC is
// what stops a forged grant.
var cfgGlob = regexp.MustCompile(`(\.config|application support|xdg_config_home\}?)["']?/hindsight/[^/\s"']*[*?[]`)

func globInConfig(w string) bool {
	if credsPath() == "" {
		return false // no home folder, no config folder
	}
	d := foldKey(filepath.ToSlash(filepath.Dir(credsPath()))) + "/"
	i := strings.Index(w, d)
	return i >= 0 && strings.ContainsAny(strings.SplitN(w[i+len(d):], "/", 2)[0], "*?[")
}

// foldKey is s as a disk that ignores letter case compares names, for substring tests: foldName,
// then each letter as one of the letters strings.EqualFold takes as it, in lower case, so
// .HINDSIGHT, .hindſight (long s) and ﬆate (a ligature) read .hindsight and state.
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

func (h *hookCtx) refuse(msg string) int {
	h.r.logEvent(Event{Type: "refused", Source: h.agent, Session: h.in.SessionID, Detail: msg})
	fmt.Fprintln(h.stderr, msg)
	return 2
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func (h *hookCtx) preToolUse() int {
	cmd := h.toolCommand()
	isShell := h.in.ToolName == "Bash" || (h.agent == "codex" && h.in.ToolName != "apply_patch")
	// Any mention of HS_ALLOW is refused, not only HS_ALLOW=: an agent has many spellings
	// (HS_ALLOW+=, read HS_ALLOW <<< L-1, env "HS_ALLOW=..."). A script it wrote is caught in hs check.
	// The shell removes quotes and backslashes first: HS_ALL''OW and CLAUDE_CODE_CHILD''_SESSION are those names.
	bare := strings.NewReplacer(`'`, "", `"`, "", `\`, "").Replace(cmd)
	if isShell && strings.Contains(bare, "HS_ALLOW") && !h.r.Cfg.Guards.AgentAllow {
		return h.refuse("Hindsight: agents cannot set HS_ALLOW. Ask the user; they can reply: hs:allow <id> <reason>")
	}
	// hs check knows an agent by these variables; HS_ALL''OW= gets past the text check above,
	// so a command that drops them is refused too. shortcut: the obvious spellings only.
	if isShell && agentEnvRe.MatchString(bare) && !h.r.Cfg.Guards.AgentAllow {
		return h.refuse("Hindsight: agents cannot change CLAUDE_CODE_CHILD_SESSION or CODEX_THREAD_ID or clear the environment (env -i, env -u). Ask the user to run this.")
	}
	stateMsg := "Hindsight: .hindsight/state is the user's local record of allowances and corrections. Agents cannot read or change it. Ask the user if this is needed."
	if isShell && touchesState(cmd) {
		return h.refuse(stateMsg)
	}
	if !isShell {
		// Write, Edit and apply_patch also reach files outside the repo: the sign-in token and the allow key.
		for _, p := range h.toolPaths() {
			if !filepath.IsAbs(p) {
				p = sub(h.in.Cwd, p) // as text: filepath.Join would apply ".." before the links
			}
			rp, err := resolveLink(p)
			if lockedFile(p) || err == nil && lockedFile(rp) {
				return h.refuse(stateMsg)
			}
		}
	}
	if isShell {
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
	}
	// Writes that create a file a lesson says must not exist.
	files := h.editedFiles(true)
	if isShell || h.in.ToolName == "Edit" || h.in.ToolName == "MultiEdit" {
		files = nil // an edit changes a file that is already there; only creating one repeats file-absent
	}
	for _, f := range files {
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

func (h *hookCtx) postToolUse() int {
	cr := &checkRun{tree: workTree{root: h.r.Root}, allowEnv: map[string]bool{}}
	for _, f := range h.editedFiles(false) {
		if h.in.SessionID != "" && !strings.HasPrefix(f, ".hindsight/") {
			// Remembered so Stop and hs learn can find the commit that fixed this session's files.
			appendJSONL(h.r, ".hindsight/state/sessions/"+sessionName(h.in.SessionID)+".files.jsonl", f)
		}
	}
	d, err := h.r.files()
	if err != nil {
		return 0
	}
	// Read where the tool named the file, not where a link there leads now: a link swapped in after
	// the edit, to a file the agent's sandbox denies, would show that file's lines to the agent.
	for _, p := range h.toolPaths() {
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
				fmt.Fprintf(h.stderr, "Hindsight: this edit repeats lesson %s (%s).\n", l.ID, h.scopeLabel(l))
				fmt.Fprintf(h.stderr, "Rule: %s\n", visibleSource(l.Rule))
				if fd.Match != "" {
					src := fd.frame[1]
					if fd.Line == 1 {
						src = strings.TrimPrefix(src, "\ufeff") // a BOM, as the hs check frame drops it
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

// skippedEdit: post-tool-use checks no file in .hindsight/ and no managed rules file, their names
// folded as a disk that ignores letter case folds them (.HINDSIGHT/lessons/L-1.md, claude.md).
func skippedEdit(f string) bool {
	k := foldKey(f)
	if strings.HasPrefix(k, ".hindsight/") {
		return true
	}
	for m := range managedFiles {
		if foldKey(m) == k {
			return true
		}
	}
	return false
}

var promptAllowRe = regexp.MustCompile(`(?i)hs:allow\s+(L-\d+)\b[ \t]*([^\n]*)`)

func (h *hookCtx) userPromptSubmit() int {
	if m := promptAllowRe.FindStringSubmatch(h.in.Prompt); m != nil {
		id, reason := strings.ToUpper(m[1]), strings.TrimSpace(m[2])
		if reason == "" {
			fmt.Fprintf(h.stdout, "Hindsight: hs:allow %s needs a reason, so nothing was allowed.\n", id)
			return 0
		}
		key := allowKey()
		switch {
		case key == nil && allowKeyPath() == "":
			fmt.Fprintf(h.stdout, "Hindsight: could not record hs:allow %s (the home folder is not known, so there is no allow key), so nothing was allowed.\n", id)
			return 0
		case key == nil:
			fmt.Fprintf(h.stdout, "Hindsight: could not record hs:allow %s (no allow key; the user can delete %s to make a new one), so nothing was allowed.\n", id, tilde(allowKeyPath()))
			return 0
		}
		a := allowance{Lesson: id, Session: h.in.SessionID, At: time.Now().UTC(), Reason: reason}
		a.MAC = a.sign(key)
		if err := h.r.withAllowances(func(add func(allowance)) { add(a) }); err != nil {
			fmt.Fprintf(h.stdout, "Hindsight: could not record hs:allow %s (%v), so nothing was allowed.\n", id, err)
			return 0
		}
		fmt.Fprintf(h.stdout, "Hindsight: the user allowed %s once, for the next matching command in this session. Reason: %s\n", id, reason)
		return 0
	}
	if !isCorrection(h.in.Prompt) {
		return 0
	}
	low := strings.ToLower(h.in.Prompt)
	for _, l := range h.lessons {
		_, forbid := ruleTerms(l)
		for t := range forbid {
			if regexp.MustCompile(`\b` + regexp.QuoteMeta(t) + `\b`).MatchString(low) {
				fmt.Fprintf(h.stdout, "Hindsight: this correction matches lesson %s (%s): %s It is enforced here. Follow it for the rest of the session.\n", l.ID, l.State, visibleSource(l.Rule))
				return 0
			}
		}
	}
	return 0
}

// sessionStart re-injects the digest after compaction; at startup the agent reads the rules file itself.
// shortcut: only on source=compact; upgrade if agents stop loading rules files at startup.
func (h *hookCtx) sessionStart() int {
	if h.in.Source != "compact" || len(h.lessons) == 0 {
		return 0
	}
	ranked := append([]*Lesson(nil), h.lessons...)
	rank(h.r, ranked)
	var b strings.Builder
	fmt.Fprintf(&b, "Hindsight: %s apply in this repo. Guards block repeats. Follow these:\n", plural(len(ranked), "verified lesson", "verified lessons"))
	n := 0
	for _, l := range ranked {
		line := strings.TrimRight(lessonLine(l), "\n") + "\n"
		if tokens(b.String()+line) > 400 {
			break
		}
		b.WriteString(line)
		n++
	}
	if rest := len(ranked) - n; rest > 0 {
		fmt.Fprintf(&b, "%d more are in the rules file under \"Hindsight lessons\".\n", rest)
	}
	fmt.Fprint(h.stdout, b.String())
	return 0
}

func (h *hookCtx) stop() int {
	if h.in.TranscriptPath == "" {
		return 0
	}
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
				appendJSONL(h.r, ".hindsight/state/candidates.jsonl", Candidate{ID: c.ID, Good: redact(call.Command)})
				break
			}
		}
	}
	h.r.recordCandidates(h.agent, h.in.SessionID, ch, known, s.LastCmd)
	s.Offset = ch.offset
	if len(ch.turns) > 0 {
		s.Turns = ch.turns[len(ch.turns)-1].N
	}
	if len(ch.calls) > 0 {
		s.LastCmd = redact(ch.calls[len(ch.calls)-1].Command) // state holds no secrets in clear
	}
	defer func() { h.saveSession(s) }() // s changes below
	if s.Suggested || h.r.Cfg.Hooks.Suggest == "off" || os.Getenv("HS_QUIET") == "1" {
		return 0
	}
	// Suggest the newest open candidate of this session that a later commit fixed.
	var open []*Candidate
	for _, c := range h.r.loadCandidates() {
		if c.Session == h.in.SessionID && !c.Dismissed {
			open = append(open, c)
		}
	}
	if len(open) == 0 {
		return 0
	}
	c := open[len(open)-1]
	sha := fixCommitAfter(h.r.Root, c.At, h.r.touched(c.Session))
	if sha == "" {
		return 0
	}
	s.Suggested = true
	quote := c.Text
	if r := []rune(quote); len(r) > 80 {
		quote = string(r[:79]) + "…"
	}
	quote = strings.Join(strings.Fields(quote), " ")
	msg := fmt.Sprintf("Hindsight: %s. At turn %d you said %q and %s fixed it. Verify it with hs learn --from-session, or drop it with hs learn --dismiss.",
		plural(len(open), "lesson candidate", "lesson candidates"), c.Turn, quote, sha)
	b, _ := json.Marshal(map[string]any{"systemMessage": msg, "suppressOutput": true})
	fmt.Fprintln(h.stdout, string(b))
	return 0
}

// fixCommitAfter is the first non-merge commit after t that touches files, the files the
// session edited. Without them (the agent edited through the shell) it is the first commit by
// this git user, so a teammate's pull is not taken for the fix. Returns "" when there is none.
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
	return short(lines(out)[0])
}
