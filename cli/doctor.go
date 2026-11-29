package main

import (
	"io"
	"os/exec"
	"slices"
)

// --- scar doctor ---

// cmdDoctor runs the offline checks: scar on PATH, git, lessons, rules files, hooks and hook errors.
// Each problem or warning prints with its fix. A problem exits 1, a warning does not. It writes
// nothing unless --fix, which compiles stale rules files and, on a yes or with --yes, installs the
// Claude Code hooks in the project, then runs the checks again. It never edits a lesson.
// shortcut: no --report yet.
func cmdDoctor(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"fix": false, "offline": false, "report": false, "yes": false})
	if perr != nil {
		return nil, perr
	}
	if len(f.pos) > 0 {
		return nil, usageErr("scar doctor takes no arguments", "scar doctor --help")
	}
	if f.has("report") {
		return nil, notBuilt("scar doctor --report")
	}
	if f.has("yes") && !f.has("fix") {
		return nil, usageErr("--yes goes with --fix", "scar doctor --fix --yes")
	}
	r, herr := openRepo(g.dir)
	if herr != nil {
		return nil, herr
	}
	u := g.ui
	silent := &Global{ui: &UI{out: io.Discard, err: io.Discard, json: true, noInput: true}, dir: g.dir}
	type finding struct {
		Check string `json:"check"`
		Level string `json:"level"` // problem or warning
		Text  string `json:"text"`
		Fix   string `json:"fix,omitempty"`
	}
	var found []finding
	var passed int
	add := func(check, level, text, fix string) { found = append(found, finding{check, level, text, fix}) }
	checks := func() {
		found, passed = []finding{}, 0

		if p, err := exec.LookPath("scar"); err != nil {
			add("scar", "warning", "scar is not on PATH, so hooks that are not pinned cannot start it", "scar hooks install claude-code --absolute-path")
		} else if self, err := runningBinary(); err == nil && !sameFile(p, self) {
			add("scar", "warning", "PATH finds "+visible(p)+", not this scar ("+visible(self)+")", "")
		} else {
			passed++
		}

		if _, err := gitBinary(); err != nil {
			add("git", "problem", "no usable git: "+visible(err.Error()), "Install git")
		} else {
			passed++
		}

		ls, err := r.loadLessons()
		if err != nil {
			add("lessons", "problem", lessonErr(err).Message, "scar lessons")
		} else {
			markFailing(r, ls)
			before := len(found)
			for _, l := range ls {
				switch l.State {
				case "conflict":
					add("lessons", "problem", l.ID+" conflicts with another lesson", "scar lessons show "+l.ID)
				case "failing":
					add("lessons", "problem", l.ID+" fails its check", "scar lessons show "+l.ID)
				case "stale":
					add("lessons", "warning", l.ID+" is stale", "scar lessons verify "+l.ID)
				}
			}
			if len(found) == before {
				passed++
			}
		}

		if files, ferr := rulesFiles(r); ferr != nil {
			add("rules", "warning", ferr.Message, "")
		} else if len(files) > 0 {
			if cerr := runCompile(silent, r, compileOpts{check: true}); cerr == nil {
				passed++
			} else if cerr.Code == "" && cerr.Exit == 1 {
				add("rules", "warning", "the rules files are behind the lessons", "scar compile")
			} else {
				add("rules", "warning", "cannot check the rules files: "+cerr.Message, "")
			}
		}

		if d, herr := hooksStatus(silent); herr == nil {
			data, _ := d.(map[string]any)
			on := 0
			for _, name := range []string{"claude-code", "codex", "pre-commit"} {
				if m, ok := data[name].(map[string]any); ok && m["on"] == true {
					on++
				}
			}
			if on == 0 {
				add("hooks", "warning", "no agent or commit hook is installed, so nothing checks a repeat", "scar hooks install claude-code")
			} else {
				passed++
			}
			if e, ok := data["hook_errors"].(map[string]any); ok && e["count"] != 0 {
				add("hooks", "warning", "hooks failed in the last 7 days", "scar hooks status")
			}
		} else {
			add("hooks", "warning", "cannot read the hooks: "+herr.Message, "scar hooks status")
		}
	}
	checks()

	fixed := []string{}
	if f.has("fix") {
		for _, x := range found {
			switch x.Fix {
			case "scar compile":
				if cerr := runCompile(g, r, compileOpts{}); cerr != nil {
					return nil, cerr
				}
				fixed = append(fixed, x.Fix)
			case "scar hooks install claude-code":
				if !f.has("yes") && !(u.interactive() && u.Ask("Install the Claude Code hooks in this project?")) {
					u.Line("%s Hooks not installed. To install them: scar hooks install claude-code", u.sym("!"))
					continue
				}
				if _, herr := cmdHooks(g, []string{"install", "claude-code", "--scope", "project"}); herr != nil {
					return nil, herr
				}
				fixed = append(fixed, x.Fix+" --scope project")
			}
		}
		checks()
	}

	// The layout of design/cli/cli.md "scar doctor": findings, the passed count, a summary, the fixes.
	problems := 0
	var fixes []string
	for _, x := range found {
		sym := "!"
		if x.Level == "problem" {
			sym, problems = "✗", problems+1
		}
		u.Result("%s %-10s %s", u.sym(sym), x.Check, x.Text)
		if x.Fix != "" && !slices.Contains(fixes, x.Fix) {
			fixes = append(fixes, x.Fix)
		}
	}
	if len(found) == 0 {
		u.Out("No problems · %s · network checks are not built yet", plural(passed, "check", "checks"))
	} else {
		u.Out("%s %s passed · network checks are not built yet", u.sym("✓"), plural(passed, "more check", "more checks"))
		u.Result("%s, %s. Fix:", plural(problems, "problem", "problems"), plural(len(found)-problems, "warning", "warnings"))
		for _, x := range fixes {
			u.Result("%s %s", u.sym("›"), x)
		}
	}
	data := map[string]any{"repo": r.Cfg.Repo, "passed": passed, "problems": problems, "findings": found}
	if f.has("fix") {
		data["fixed"] = fixed
	}
	if problems > 0 {
		return data, &HSError{Exit: 1}
	}
	return data, nil
}
