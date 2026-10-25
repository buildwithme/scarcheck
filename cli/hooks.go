package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Agent hooks. Every handler reads local files only and fails open (exit 0) unless
// guards.fail = "closed". Nothing is approved automatically and nothing is sent anywhere.

type hookEvent struct {
	name, matcher string
}

var agentEvents = map[string][]hookEvent{
	"claude-code": {{"SessionStart", ""}, {"UserPromptSubmit", ""}, {"PreToolUse", "Bash|Write"},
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

func isOurs(cmd, agent string) bool { return strings.Contains(cmd, " hook "+agent+" ") }

// settingsPath picks the file a target writes.
func settingsPath(root, agent, scope string) (string, *HSError) {
	home, _ := os.UserHomeDir()
	switch agent {
	case "claude-code":
		switch scope {
		case "", "project":
			return filepath.Join(root, ".claude", "settings.json"), nil
		case "local":
			return filepath.Join(root, ".claude", "settings.local.json"), nil
		case "user":
			return filepath.Join(home, ".claude", "settings.json"), nil
		}
	case "codex":
		// Codex reads ~/.codex/hooks.json and, in trusted projects, <repo>/.codex/hooks.json.
		switch scope {
		case "", "user":
			return filepath.Join(home, ".codex", "hooks.json"), nil
		case "project":
			return filepath.Join(root, ".codex", "hooks.json"), nil
		}
	}
	return "", usageErr("Unknown scope "+scope+" for "+agent, "Scopes: claude-code project, user, local · codex user, project")
}

func readSettings(path string) (*node, []byte, *HSError) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && strings.TrimSpace(string(data)) == "") {
		return newObj(), nil, nil
	}
	if err != nil {
		return nil, nil, internalErr(err)
	}
	n, perr := parseJSON(data)
	if perr == nil && !n.isObj() {
		perr = fmt.Errorf("the top level is not an object")
	}
	if perr != nil {
		return nil, data, &HSError{Code: "HS041", Exit: 1, Message: tilde(path) + " is not valid JSON, so it was not changed",
			Why: perr.Error() + ".", Fix: []string{"Fix the file and run this again, or paste the block by hand:\n  hs hooks install --dry-run"}}
	}
	return n, data, nil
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

const preCommitScript = `#!/bin/sh
# Hindsight: catch lesson repeats before they are committed.
# Installed by hs hooks install pre-commit. Remove with hs hooks uninstall pre-commit.
local_hook="$(git rev-parse --git-path hooks)/pre-commit.local"
[ -x "$local_hook" ] && { "$local_hook" "$@" || exit $?; }
command -v hs >/dev/null 2>&1 || { echo "hindsight: hs not found, lesson checks skipped" >&2; exit 0; }
exec hs check --staged
`

func gitHooksDir(root string) (string, error) {
	d, err := git(root, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(d) {
		d = filepath.Join(root, d)
	}
	return d, nil
}

func installPreCommit(g *Global, r *Repo, dry bool) *HSError {
	u := g.ui
	if fileExists(filepath.Join(r.Root, ".husky")) {
		p := filepath.Join(r.Root, ".husky", "pre-commit")
		old, _ := os.ReadFile(p)
		if strings.Contains(string(old), "hs check --staged") {
			u.Out("%s .husky/pre-commit · already runs hs check --staged", u.sym("✓"))
			return nil
		}
		out := string(old)
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		out += "hs check --staged\n"
		if dry {
			u.Out("%s", out)
			return nil
		}
		if err := writeAtomic(p, []byte(out), 0o755); err != nil {
			return internalErr(err)
		}
		u.Out("%s .husky/pre-commit · added hs check --staged", u.sym("✓"))
		return nil
	}
	for _, f := range []string{"lefthook.yml", "lefthook.yaml", ".pre-commit-config.yaml"} {
		if fileExists(filepath.Join(r.Root, f)) {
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
	dir, err := gitHooksDir(r.Root)
	if err != nil {
		return internalErr(err)
	}
	p := filepath.Join(dir, "pre-commit")
	rel := relTo(r.Root, p)
	if dry {
		u.Out("%s", preCommitScript)
		return nil
	}
	note := ""
	if old, err := os.ReadFile(p); err == nil && !strings.Contains(string(old), preCommitMark) {
		if strings.Contains(string(old), "hs check --staged") {
			u.Out("%s %s · already runs hs check --staged", u.sym("✓"), rel)
			return nil
		}
		if fileExists(p + ".local") {
			return &HSError{Exit: 1, Message: "Both " + rel + " and " + rel + ".local exist",
				Why: "Hindsight moves your hook to pre-commit.local, and that name is taken.",
				Fix: []string{"Merge them into one hook, then run hs hooks install pre-commit again"}}
		}
		if err := os.Rename(p, p+".local"); err != nil {
			return internalErr(err)
		}
		note = " · kept your hook as pre-commit.local"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return internalErr(err)
	}
	if err := writeAtomic(p, []byte(preCommitScript), 0o755); err != nil {
		return internalErr(err)
	}
	os.Chmod(p, 0o755)
	u.Out("%s %s%s", u.sym("✓"), rel, note)
	return nil
}

func uninstallPreCommit(g *Global, r *Repo) bool {
	if p := filepath.Join(r.Root, ".husky", "pre-commit"); fileExists(p) {
		old, _ := os.ReadFile(p)
		if strings.Contains(string(old), "hs check --staged") {
			out := strings.ReplaceAll(string(old), "hs check --staged\n", "")
			writeAtomic(p, []byte(out), 0o755)
			g.ui.Out("%s .husky/pre-commit · removed hs check --staged", g.ui.sym("✓"))
			return true
		}
	}
	dir, err := gitHooksDir(r.Root)
	if err != nil {
		return false
	}
	p := filepath.Join(dir, "pre-commit")
	old, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(old), preCommitMark) {
		return false
	}
	os.Remove(p)
	msg := ""
	if fileExists(p + ".local") {
		os.Rename(p+".local", p)
		msg = " · restored your hook"
	}
	g.ui.Out("%s Removed %s%s", g.ui.sym("✓"), relTo(r.Root, p), msg)
	return true
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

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
		return nil, usageErr("Unknown subcommand hooks "+sub, closest(sub, []string{"install", "status", "uninstall", "test"}))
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
			return nil, usageErr("Unknown hook target "+t, closest(t, []string{"claude-code", "codex", "pre-commit", "ci", "all"}))
		}
	}
	bin := ""
	if f.has("absolute-path") {
		exe, err := os.Executable()
		if err != nil {
			return nil, internalErr(err)
		}
		bin, _ = filepath.EvalSymlinks(exe)
	}
	if sub == "uninstall" {
		for _, t := range targets {
			if t == "pre-commit" {
				uninstallPreCommit(g, r)
				continue
			}
			for _, scope := range scopesOf(t) {
				p, _ := settingsPath(r.Root, t, scope)
				root, _, herr := readSettings(p)
				if herr != nil {
					return nil, herr
				}
				n, _ := removeOurs(root, t)
				if n == 0 {
					continue
				}
				if err := writeAtomic(p, root.marshal(), 0o644); err != nil {
					return nil, internalErr(err)
				}
				g.ui.Out("%s %s · removed %s", g.ui.sym("✓"), displayPath(r.Root, p), plural(n, "hook", "hooks"))
			}
		}
		return nil, nil
	}

	dry := f.has("dry-run")
	for _, t := range targets {
		if t == "pre-commit" {
			if herr := installPreCommit(g, r, dry); herr != nil {
				return nil, herr
			}
			continue
		}
		p, herr := settingsPath(r.Root, t, f.str("scope", ""))
		if herr != nil {
			return nil, herr
		}
		root, _, herr := readSettings(p)
		if herr != nil {
			herr.Fix = []string{"Fix the file and run this again, or paste the block by hand:\n  hs hooks install " + t + " --dry-run"}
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
			g.ui.Out("%s", strings.TrimRight(string(out), "\n"))
			g.ui.Line("Nothing written (dry run) · %s", displayPath(r.Root, p))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, internalErr(err)
		}
		if err := writeAtomic(p, out, 0o644); err != nil {
			return nil, internalErr(err)
		}
		var names []string
		for _, e := range agentEvents[t] {
			names = append(names, e.name)
		}
		g.ui.Out("%s %s · added %s, kept your %d", g.ui.sym("✓"), displayPath(r.Root, p), plural(added, "hook", "hooks"), kept)
		g.ui.Out("  %s", strings.Join(names, ", "))
		g.ui.Out("%s", selfTest(r, t))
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
	home, _ := os.UserHomeDir()
	if fileExists(filepath.Join(root, ".claude")) || fileExists(filepath.Join(root, "CLAUDE.md")) || fileExists(filepath.Join(home, ".claude")) {
		out = append(out, "claude-code")
	}
	if fileExists(filepath.Join(root, ".codex")) || fileExists(filepath.Join(home, ".codex")) {
		out = append(out, "codex")
	}
	return append(out, "pre-commit")
}

// selfTest runs the pre-tool-use handler in process with a harmless command.
func selfTest(r *Repo, agent string) string {
	in := fmt.Sprintf(`{"session_id":"self-test","hook_event_name":"PreToolUse","cwd":%q,"tool_name":"Bash","tool_input":{"command":"echo hindsight"}}`, r.Root)
	start := time.Now()
	code := runHook(agent, "pre-tool-use", strings.NewReader(in), io.Discard, io.Discard, false)
	d := time.Since(start)
	if code == 0 {
		return fmt.Sprintf("✓ Self-test · allows \"echo hindsight\" in %s", ms(d))
	}
	return fmt.Sprintf("! Self-test · \"echo hindsight\" was blocked (exit %d)", code)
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
	u := g.ui
	last := map[string]time.Time{}
	lat := map[string][]float64{}
	var runs []hookRun
	readJSONL(r.dir("state", "hooks.jsonl"), func(h hookRun) { runs = append(runs, h) })
	if len(runs) > 200 {
		runs = runs[len(runs)-200:]
	}
	for _, h := range runs {
		last[h.Agent] = h.At
		lat[h.Event] = append(lat[h.Event], h.MS)
	}
	data := map[string]any{}
	for _, agent := range []string{"claude-code", "codex"} {
		var where string
		n := 0
		for _, scope := range scopesOf(agent) {
			p, _ := settingsPath(r.Root, agent, scope)
			root, _, herr := readSettings(p)
			if herr != nil {
				continue
			}
			c := countOurs(root, agent)
			if c > 0 && where == "" {
				where, n = displayPath(r.Root, p), c
			}
		}
		if n == 0 {
			u.Out("%-12s %s off  not installed · hs hooks install %s", agent, u.sym("!"), agent)
			data[agent] = map[string]any{"on": false}
			continue
		}
		ran := ""
		if t, ok := last[agent]; ok {
			ran = " · last ran " + ago(t)
		}
		u.Out("%-12s %s on   %s · %s%s", agent, u.sym("✓"), where, plural(n, "hook", "hooks"), ran)
		data[agent] = map[string]any{"on": true, "file": where, "hooks": n}
	}
	pc := ""
	if b, err := os.ReadFile(filepath.Join(r.Root, ".husky", "pre-commit")); err == nil && strings.Contains(string(b), "hs check --staged") {
		pc = ".husky/pre-commit"
	} else if d, err := gitHooksDir(r.Root); err == nil {
		if b, err := os.ReadFile(filepath.Join(d, "pre-commit")); err == nil && strings.Contains(string(b), "hs check --staged") {
			pc = relTo(r.Root, filepath.Join(d, "pre-commit"))
		}
	}
	if pc != "" {
		u.Out("%-12s %s on   %s", "pre-commit", u.sym("✓"), pc)
	} else {
		u.Out("%-12s %s off  not installed · hs hooks install pre-commit", "pre-commit", u.sym("!"))
	}
	data["pre-commit"] = map[string]any{"on": pc != "", "file": pc}
	ci := false
	wf, _ := filepath.Glob(filepath.Join(r.Root, ".github", "workflows", "*.y*ml"))
	for _, w := range wf {
		if b, _ := os.ReadFile(w); strings.Contains(string(b), "hs check") {
			ci = true
		}
	}
	if ci {
		u.Out("%-12s %s on   a workflow runs hs check", "ci", u.sym("✓"))
	} else {
		u.Out("%-12s %s off  no workflow runs hs check · hs hooks install ci", "ci", u.sym("!"))
	}
	data["ci"] = map[string]any{"on": ci}
	for _, t := range r.Cfg.Compile.Targets {
		if t == "cursor" || t == "cline" || t == "copilot" {
			u.Out("%-12s %s n/a  rules file only, no tool hooks yet", t, u.sym("-"))
		}
	}
	if len(lat) > 0 {
		var parts []string
		for _, e := range []string{"PreToolUse", "PostToolUse", "UserPromptSubmit", "SessionStart", "Stop"} {
			if v := lat[e]; len(v) > 0 {
				sort.Float64s(v)
				parts = append(parts, fmt.Sprintf("%s %.0fms", e, v[(len(v)*95)/100-boolInt(len(v)*95%100 == 0)]))
			}
		}
		u.Out("p95, last %d calls: %s", len(runs), strings.Join(parts, " · "))
	}
	return data, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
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

type allowance struct {
	Lesson  string    `json:"lesson"`
	Session string    `json:"session"`
	At      time.Time `json:"at"`
	Reason  string    `json:"reason"`
	Used    bool      `json:"used,omitempty"`
}

func cmdHook(g *Global, args []string) (any, *HSError) {
	if len(args) != 2 {
		return nil, usageErr("hs hook needs an agent and an event", "Agents call this: hs hook claude-code pre-tool-use")
	}
	if _, ok := agentEvents[args[0]]; !ok {
		return nil, usageErr("Unknown agent "+args[0], closest(args[0], []string{"claude-code", "codex"}))
	}
	code := runHook(args[0], args[1], os.Stdin, os.Stdout, os.Stderr, true)
	if code != 0 {
		return nil, &HSError{Exit: code}
	}
	return nil, nil
}

// findHindsightRoot walks up from dir to a folder with .hindsight/config.toml, without running git.
func findHindsightRoot(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if fileExists(filepath.Join(d, ".hindsight", "config.toml")) {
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
	var r *Repo
	defer func() {
		if p := recover(); p != nil {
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
			appendJSONL(r.dir("state", "hooks.jsonl"), hookRun{At: time.Now().UTC(), Agent: agent, Event: name,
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
	if in.Cwd == "" {
		in.Cwd, _ = os.Getwd()
	}
	root := findHindsightRoot(in.Cwd)
	if root == "" {
		return 0 // not a Hindsight repo: do nothing, quickly
	}
	repo, herr := openRepo(root)
	if herr != nil {
		return 0
	}
	r = repo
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

func (h *hookCtx) sessionFile() string {
	name := regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(h.in.SessionID, "_")
	if name == "" {
		name = "unknown"
	}
	return h.r.dir("state", "sessions", name+".json")
}

func (h *hookCtx) loadSession() sessionState {
	var s sessionState
	b, _ := os.ReadFile(h.sessionFile())
	json.Unmarshal(b, &s)
	return s
}

func (h *hookCtx) saveSession(s sessionState) {
	b, _ := json.Marshal(s)
	os.MkdirAll(filepath.Dir(h.sessionFile()), 0o755)
	writeAtomic(h.sessionFile(), b, 0o644)
}

func (h *hookCtx) scopeLabel(l *Lesson) string {
	s := l.Scope
	if s == "repo" || s == "" {
		s = h.r.Cfg.Repo
		if s == "" {
			s = filepath.Base(h.r.Root)
		}
	}
	return l.State + ", " + s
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

var patchFileRe = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update) File: (.+)$|^\*\*\* Move to: (.+)$`)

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
			p = filepath.Join(h.in.Cwd, p)
		}
		if rel, err := filepath.Rel(h.r.Root, p); err == nil && !strings.HasPrefix(rel, "..") {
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

// shortcut: allowances live in a plain state file an agent could write to; sign them or move them out of the repo if agents start forging them.
func (h *hookCtx) takeAllowance(id string) (string, bool) {
	p := h.r.dir("state", "allowances.jsonl")
	var all []allowance
	readJSONL(p, func(a allowance) { all = append(all, a) })
	for i := len(all) - 1; i >= 0; i-- {
		a := all[i]
		if a.Lesson == id && a.Session == h.in.SessionID && !a.Used && time.Since(a.At) < 10*time.Minute {
			all[i].Used = true
			var b strings.Builder
			for _, x := range all {
				j, _ := json.Marshal(x)
				b.Write(append(j, '\n'))
			}
			writeAtomic(p, []byte(b.String()), 0o644)
			return a.Reason, true
		}
	}
	return "", false
}

func (h *hookCtx) block(l *Lesson, what, blocked, instead string) int {
	s := h.loadSession()
	repeat := false
	for _, b := range s.Blocked {
		repeat = repeat || b == l.ID
	}
	h.r.logEvent(Event{Type: "caught", Lesson: l.ID, Source: h.agent, Session: h.in.SessionID, Detail: blocked})
	if repeat {
		tail := l.Rule
		if instead != "" {
			tail = "Use " + instead + "."
		}
		fmt.Fprintf(h.stderr, "Hindsight blocked this again: %s. %s\n", l.ID, tail)
		return 2
	}
	s.Blocked = append(s.Blocked, l.ID)
	h.saveSession(s)
	fmt.Fprintf(h.stderr, "Hindsight blocked this %s. Lesson %s (%s):\n", what, l.ID, h.scopeLabel(l))
	fmt.Fprintln(h.stderr, l.Rule)
	fmt.Fprintf(h.stderr, "Blocked: %s\n", blocked)
	if instead != "" {
		fmt.Fprintf(h.stderr, "Instead: %s\n", instead)
	}
	if why := firstLine(l.Why()); why != "" {
		fmt.Fprintf(h.stderr, "Why: %s\n", why)
	}
	fmt.Fprintf(h.stderr, "Do not retry it another way. If the user wants an exception, they can reply: hs:allow %s <reason>\n", l.ID)
	return 2
}

var (
	segSplit = regexp.MustCompile(`&&|\|\||[;|\n]|\$\(|` + "`")
	envPre   = regexp.MustCompile(`^(?:\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*|env|sudo|command|exec)\s+)+`)
)

// matchSegment matches a guard against each simple command in a shell line, with
// leading VAR=x, env and sudo stripped, so "cd a && FOO=1 npm i" is still caught.
// shortcut: splits on operators without parsing quotes; upgrade to a shell parser if guards miss real commands.
func matchSegment(re *regexp.Regexp, cmd string) (string, []int) {
	if loc := re.FindStringIndex(cmd); loc != nil {
		return cmd, loc
	}
	for _, seg := range segSplit.Split(cmd, -1) {
		seg = strings.TrimLeft(strings.TrimSpace(seg), "({ ")
		seg = envPre.ReplaceAllString(seg, "")
		if loc := re.FindStringIndex(seg); loc != nil {
			return seg, loc
		}
	}
	return "", nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func (h *hookCtx) preToolUse() int {
	cmd := h.toolCommand()
	if h.in.ToolName == "Bash" || (h.agent == "codex" && h.in.ToolName != "apply_patch") {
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
	if h.in.ToolName == "Bash" {
		files = nil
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
		data, err := os.ReadFile(filepath.Join(h.r.Root, f))
		if err != nil || managedFiles[f] || skipPath(f) {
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
				fmt.Fprintf(h.stderr, "Rule: %s\n", l.Rule)
				if fd.Match != "" {
					fmt.Fprintf(h.stderr, "At: %s:%d  %s\n", f, fd.Line, strings.TrimSpace(fd.frame[1]))
				} else {
					fmt.Fprintf(h.stderr, "At: %s:%d  %s\n", f, fd.Line, fd.Message)
				}
				if fix := l.Fix(); fix != "" {
					fmt.Fprintf(h.stderr, "Fix: %s\n", fix)
				}
				fmt.Fprintln(h.stderr, "The edit was applied. Change this line before you continue.")
				return 2
			}
		}
	}
	return 0
}

var promptAllowRe = regexp.MustCompile(`(?i)hs:allow\s+(L-\d+)\b[ \t]*([^\n]*)`)

func (h *hookCtx) userPromptSubmit() int {
	if m := promptAllowRe.FindStringSubmatch(h.in.Prompt); m != nil {
		id, reason := strings.ToUpper(m[1]), strings.TrimSpace(m[2])
		if reason == "" {
			fmt.Fprintf(h.stdout, "Hindsight: hs:allow %s needs a reason, so nothing was allowed.\n", id)
			return 0
		}
		appendJSONL(h.r.dir("state", "allowances.jsonl"), allowance{Lesson: id, Session: h.in.SessionID, At: time.Now().UTC(), Reason: reason})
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
				fmt.Fprintf(h.stdout, "Hindsight: this correction matches lesson %s: %s Follow it for the rest of the session.\n", l.ID, l.Rule)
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
		line := lessonLine(l)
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
				appendJSONL(h.r.dir("state", "candidates.jsonl"), Candidate{ID: c.ID, Good: call.Command})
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
		s.LastCmd = ch.calls[len(ch.calls)-1].Command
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
	sha := fixCommitAfter(h.r.Root, c.At)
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

// fixCommitAfter is the first commit made after t, or "".
func fixCommitAfter(root string, t time.Time) string {
	if t.IsZero() || !hasHead(root) {
		return ""
	}
	out, err := git(root, "log", "--reverse", "--format=%H", "--since="+t.UTC().Format(time.RFC3339), "HEAD")
	if err != nil || out == "" {
		return ""
	}
	return short(lines(out)[0])
}
