package main

import (
	"io"
	"os/exec"
	"slices"
)

// --- hs doctor ---

// cmdDoctor runs the offline checks: hs on PATH, git, lessons, rules files, hooks and hook errors.
// It writes nothing. Each problem or warning prints with its fix. A problem exits 1, a warning does not.
// shortcut: no network checks, --fix or --report yet; build them with sync's launch.
func cmdDoctor(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{"fix": false, "offline": false, "report": false})
	if perr != nil {
		return nil, perr
	}
	if len(f.pos) > 0 {
		return nil, usageErr("hs doctor takes no arguments", "hs doctor --help")
	}
	for _, n := range []string{"fix", "report"} {
		if f.has(n) {
			return nil, notBuilt("hs doctor --" + n)
		}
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
	found := []finding{}
	passed := 0
	add := func(check, level, text, fix string) { found = append(found, finding{check, level, text, fix}) }

	if p, err := exec.LookPath("hs"); err != nil {
		add("hs", "warning", "hs is not on PATH, so hooks that are not pinned cannot start it", "hs hooks install claude-code --absolute-path")
	} else if self, err := runningBinary(); err == nil && !sameFile(p, self) {
		add("hs", "warning", "PATH finds "+visible(p)+", not this hs ("+visible(self)+")", "")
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
		add("lessons", "problem", lessonErr(err).Message, "hs lessons")
	} else {
		markFailing(r, ls)
		before := len(found)
		for _, l := range ls {
			switch l.State {
			case "conflict":
				add("lessons", "problem", l.ID+" conflicts with another lesson", "hs lessons show "+l.ID)
			case "failing":
				add("lessons", "problem", l.ID+" fails its check", "hs lessons show "+l.ID)
			case "stale":
				add("lessons", "warning", l.ID+" is stale", "hs lessons verify "+l.ID)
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
			add("rules", "warning", "the rules files are behind the lessons", "hs compile")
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
			add("hooks", "warning", "no agent or commit hook is installed, so nothing checks a repeat", "hs hooks install claude-code")
		} else {
			passed++
		}
		if e, ok := data["hook_errors"].(map[string]any); ok && e["count"] != 0 {
			add("hooks", "warning", "hooks failed in the last 7 days", "hs hooks status")
		}
	} else {
		add("hooks", "warning", "cannot read the hooks: "+herr.Message, "hs hooks status")
	}

	// The layout of design/cli/cli.md "hs doctor": findings, the passed count, a summary, the fixes.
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
	if problems > 0 {
		return data, &HSError{Exit: 1}
	}
	return data, nil
}
