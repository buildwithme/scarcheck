package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// --- hs status ---

// cmdStatus is one offline screen: lessons by state, catches, rules files, hooks and sync. It reads
// what hs lessons, hs compile --check and hs hooks status read, through them, and writes nothing.
// With -q only the items that need you print, and nothing when there are none.
func cmdStatus(g *Global, args []string) (any, *HSError) {
	f, perr := parseFlags(args, map[string]bool{})
	if perr != nil {
		return nil, perr
	}
	if len(f.pos) > 0 {
		return nil, usageErr("hs status takes no arguments", "")
	}
	r, herr := openRepo(g.dir)
	if herr != nil {
		return nil, herr
	}
	ls, err := r.loadLessons()
	if err != nil {
		return nil, lessonErr(err)
	}
	markFailing(r, ls)
	u := g.ui
	// The parts run with a silent UI: status prints its own one line for each.
	silent := &Global{ui: &UI{out: io.Discard, err: io.Discard, json: true, noInput: true}, dir: g.dir}
	var needs []string

	counts := map[string]int{}
	for _, l := range ls {
		counts[l.State]++
		switch l.State {
		case "conflict":
			needs = append(needs, l.ID+" conflicts · hs lessons show "+l.ID)
		case "failing":
			needs = append(needs, l.ID+" fails its check · hs lessons show "+l.ID)
		case "stale":
			needs = append(needs, l.ID+" is stale · hs lessons verify "+l.ID)
		}
	}
	apply := len(ls) - counts["archived"]
	parts := []string{fmt.Sprintf("%d apply here", apply)}
	for _, s := range []string{"verified", "conflict", "failing", "stale", "draft"} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d %s", u.sym(stateSym[s]), counts[s], s))
		}
	}

	caught := 0
	for _, c := range r.catches() {
		caught += c.N
	}

	rules, rulesState := "", "ok"
	files, ferr := rulesFiles(r)
	switch {
	case ferr != nil:
		rules, rulesState = u.sym("!")+" "+ferr.Message, "error"
		needs = append(needs, "rules: "+ferr.Message)
	case len(files) == 0:
		rules, rulesState = "no compile targets", "none"
	default:
		n := plural(len(files), "file", "files")
		if cerr := runCompile(silent, r, compileOpts{check: true}); cerr == nil {
			rules = u.sym("✓") + " " + n + " up to date"
		} else if cerr.Code == "" && cerr.Exit == 1 {
			rules, rulesState = u.sym("!")+" "+n+", not all up to date · hs compile --check", "stale"
			needs = append(needs, "rules files are out of date · hs compile")
		} else {
			rules, rulesState = u.sym("!")+" cannot check: "+cerr.Message, "error"
		}
	}

	hookData := map[string]any{}
	var hookParts []string
	if d, herr := hooksStatus(silent); herr == nil {
		hookData, _ = d.(map[string]any)
	}
	for _, name := range []string{"claude-code", "codex", "pre-commit", "ci"} {
		on := false
		if m, ok := hookData[name].(map[string]any); ok {
			on, _ = m["on"].(bool)
		}
		sym := "!"
		if on {
			sym = "✓"
		}
		hookParts = append(hookParts, u.sym(sym)+" "+name)
	}

	signedIn := loadCreds() != nil || strings.TrimSpace(os.Getenv("HS_TOKEN")) != ""
	synced := 0
	if d, err := r.homeFiles(); err == nil {
		if b, err := d.readIn(syncFile, maxSyncFile, noLinks); err == nil {
			var st syncState
			if json.Unmarshal(b, &st) == nil {
				synced = len(st.Lessons)
			}
		}
	}
	sync := u.sym("-") + " off · hs login to sync (paid plans)"
	switch {
	case signedIn && synced > 0:
		sync = u.sym("✓") + " signed in · " + plural(synced, "lesson", "lessons") + " synced here · hs sync"
	case signedIn:
		sync = u.sym("✓") + " signed in · nothing synced here yet · hs sync"
	}

	u.Out("%s · %s", visible(r.Cfg.Repo), plural(apply, "lesson", "lessons"))
	u.Out("%-8s %s", "lessons", strings.Join(parts, " · "))
	u.Out("%-8s %s", "caught", plural(caught, "repeat", "repeats")+" here")
	u.Out("%-8s %s", "rules", rules)
	u.Out("%-8s %s", "hooks", strings.Join(hookParts, " · "))
	u.Out("%-8s %s", "sync", sync)
	if len(needs) > 0 {
		u.Result("%s %s: %s", u.sym("!"), plural(len(needs), "needs you", "need you"), strings.Join(needs, "; "))
	}
	if needs == nil {
		needs = []string{}
	}
	return map[string]any{"repo": r.Cfg.Repo, "lessons": counts, "apply": apply, "caught": caught,
		"rules": rulesState, "hooks": hookData, "signed_in": signedIn, "synced": synced, "needs_you": needs}, nil
}
