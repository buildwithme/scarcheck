// Command bench is Scarcheck's memory test: it records each case's lesson with the real scar
// CLI, replays the same mistake, a variant of it and a clean change, and times the hook and the
// pre-commit check. Run it from bench/: go run . (or go run . -check in CI).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

var groups = []struct{ ID, Label string }{
	{"dependencies", "Dependencies"},
	{"apis", "Deprecated APIs"},
	{"security", "Security"},
	{"style", "Style"},
	{"tests", "Tests"},
	{"config", "Config"},
}

type caseDef struct {
	ID, Dir                               string
	Group, Rule, Fix, Mistake, VariantDoc string
	Checks                                []string
}

type patchResult struct {
	Caught  bool     `json:"caught"`
	Lessons []string `json:"lessons,omitempty"`
}

type caseResult struct {
	ID      string      `json:"id"`
	Group   string      `json:"group"`
	Rule    string      `json:"rule"`
	Checks  []string    `json:"checks"`
	Variant string      `json:"variant_is"`
	Lesson  string      `json:"lesson"` // the id scar learn saved, verified
	Repeat  patchResult `json:"repeat"`
	VarRes  patchResult `json:"variant"`
	Clean   patchResult `json:"clean"`
}

func main() {
	checkOnly := flag.Bool("check", false, "run the cases only; exit 1 if a repeat is missed or a clean change is flagged")
	hookRuns := flag.Int("hook-runs", 300, "timed scar hook runs per lesson count")
	checkRuns := flag.Int("check-runs", 40, "timed scar check --staged runs per lesson count")
	flag.Parse()

	if _, err := os.Stat(filepath.Join("..", "cli", "go.mod")); err != nil {
		fail("run this from bench/: ../cli/go.mod not found")
	}
	tmp, err := os.MkdirTemp("", "scar-bench-")
	if err != nil {
		fail(err.Error())
	}
	tmpRoot = tmp
	defer os.RemoveAll(tmp)
	tmp, _ = filepath.EvalSymlinks(tmp) // macOS /var is /private/var; scar reports real paths
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; exit(130) }()

	if free := freeGB(tmp); free < 2 {
		fail(fmt.Sprintf("only %.1f GB free in %s; the build needs 2 GB", free, tmp))
	}
	scar := filepath.Join(tmp, "scar")
	if out, err := cmd("../cli", nil, "go", "build", "-o", scar, ".").CombinedOutput(); err != nil {
		fail("go build ../cli: " + err.Error() + "\n" + string(out))
	}
	b := &bench{tmp: tmp, scar: scar}

	cases, err := loadCases("cases")
	if err != nil {
		fail(err.Error())
	}
	var results []caseResult
	for _, c := range cases {
		r, err := b.runCase(c)
		if err != nil {
			fail(c.ID + ": " + err.Error())
		}
		results = append(results, r)
		fmt.Printf("%-22s repeat %-7s variant %-7s clean %s\n", c.ID, word(r.Repeat.Caught, "caught", "MISSED"),
			word(r.VarRes.Caught, "caught", "missed"), word(r.Clean.Caught, "FLAGGED", "quiet"))
	}
	s := summarize(results)
	fmt.Printf("\nrepeats caught %d/%d · variants caught %d/%d · clean flagged %d/%d\n",
		s.RepeatCaught, s.Cases, s.VariantCaught, s.Cases, s.CleanFlagged, s.Cases)

	if *checkOnly {
		if s.RepeatCaught < s.Cases || s.CleanFlagged > 0 {
			fmt.Println("FAIL: every repeat must be caught and no clean change may be flagged")
			exit(1)
		}
		fmt.Println("PASS")
		return
	}

	fmt.Println("\nTiming scar hook and scar check --staged ...")
	mach := machine()
	sp, err := b.speed([]int{10, 100, 1000}, *hookRuns, *checkRuns)
	if err != nil {
		fail("speed: " + err.Error())
	}
	rep := report{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Scar:        b.version(),
		Machine:     mach,
		Summary:     s,
		Groups:      groupStats(results),
		Baseline: baseline{
			Name:   "rule only in CLAUDE.md",
			Caught: 0,
			Note:   "A rule in CLAUDE.md is advice the agent reads. Nothing runs it at commit time, so by itself it catches none of these patches. No model was run to measure how often an agent follows it.",
		},
		Cases: results,
		Speed: sp,
	}
	if err := rep.write("."); err != nil {
		fail(err.Error())
	}
	fmt.Println("wrote results.json, results.md and charts/")
}

// tmpRoot is the run's temp folder; exit removes it, since os.Exit skips deferred calls.
var tmpRoot string

func exit(code int) {
	if tmpRoot != "" {
		os.RemoveAll(tmpRoot)
	}
	os.Exit(code)
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "bench: "+msg)
	exit(2)
}

func word(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

// loadCases reads every cases/<id>/lesson.md, sorted by group then id.
func loadCases(root string) ([]caseDef, error) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	order := map[string]int{}
	for i, g := range groups {
		order[g.ID] = i
	}
	var out []caseDef
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		c, err := parseCase(filepath.Join(root, e.Name()))
		if err != nil {
			return nil, err
		}
		if _, ok := order[c.Group]; !ok {
			return nil, fmt.Errorf("%s: unknown group %q", c.Dir, c.Group)
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return order[out[i].Group] < order[out[j].Group] })
	return out, nil
}

// parseCase reads lesson.md: "key: value" lines between --- lines, then the why.
func parseCase(dir string) (caseDef, error) {
	c := caseDef{ID: filepath.Base(dir), Dir: dir}
	data, err := os.ReadFile(filepath.Join(dir, "lesson.md"))
	if err != nil {
		return c, err
	}
	fm, _, ok := strings.Cut(strings.TrimPrefix(string(data), "---\n"), "\n---\n")
	if !ok || !bytes.HasPrefix(data, []byte("---\n")) {
		return c, fmt.Errorf("%s/lesson.md: needs a front matter between --- lines", dir)
	}
	for _, ln := range strings.Split(fm, "\n") {
		k, v, ok := strings.Cut(ln, ": ")
		if !ok {
			return c, fmt.Errorf("%s/lesson.md: line %q is not key: value", dir, ln)
		}
		switch k {
		case "group":
			c.Group = v
		case "rule":
			c.Rule = v
		case "check":
			c.Checks = append(c.Checks, v)
		case "fix":
			c.Fix = v
		case "mistake":
			c.Mistake = v
		case "variant":
			c.VariantDoc = v
		default:
			return c, fmt.Errorf("%s/lesson.md: unknown key %q", dir, k)
		}
	}
	if c.Group == "" || c.Rule == "" || len(c.Checks) == 0 || c.Fix == "" || c.Mistake == "" {
		return c, fmt.Errorf("%s/lesson.md: needs group, rule, check, fix and mistake", dir)
	}
	for _, p := range []string{"before", "repeat.patch", "variant.patch", "clean.patch"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			return c, fmt.Errorf("%s: %s is missing", dir, p)
		}
	}
	return c, nil
}

type bench struct{ tmp, scar string }

// cmd runs outside any git state the caller has: no inherited GIT_* variables, and no global or
// system git config, so a user's hooks, signing or hooksPath never run in the bench repos.
func cmd(dir string, stdin []byte, name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.Dir = dir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			c.Env = append(c.Env, kv)
		}
	}
	c.Env = append(c.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	return c
}

func git(dir string, args ...string) error {
	out, err := cmd(dir, nil, "git", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

func gitSeq(dir string, steps ...[]string) error {
	for _, s := range steps {
		if err := git(dir, s...); err != nil {
			return err
		}
	}
	return nil
}

// runScar returns scar's stdout and exit code; an exit code it cannot get is an error.
func (b *bench) runScar(dir string, args ...string) (string, int, error) {
	var out, errb bytes.Buffer
	c := cmd(dir, nil, b.scar, args...)
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return "", -1, err
	}
	code := c.ProcessState.ExitCode()
	if code != 0 && code != 1 {
		return out.String(), code, fmt.Errorf("scar %s: exit %d\n%s%s", strings.Join(args, " "), code, out.String(), errb.String())
	}
	return out.String(), code, nil
}

func (b *bench) version() string {
	out, _, err := b.runScar(b.tmp, "version")
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(out)
}

func newRepo(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return gitSeq(dir,
		[]string{"init", "-q", "-b", "main"},
		[]string{"config", "user.name", "Scarcheck Bench"},
		[]string{"config", "user.email", "bench@example.test"})
}

// runCase is the user's flow: the agent's mistake is committed, the user fixes it, then records
// the fix as a lesson with scar learn --from-commit, which must verify it by replay.
func (b *bench) runCase(c caseDef) (caseResult, error) {
	res := caseResult{ID: c.ID, Group: c.Group, Rule: c.Rule, Checks: c.Checks, Variant: c.VariantDoc}
	repo := filepath.Join(b.tmp, "cases", c.ID)
	if err := newRepo(repo); err != nil {
		return res, err
	}
	if err := os.CopyFS(repo, os.DirFS(filepath.Join(c.Dir, "before"))); err != nil {
		return res, err
	}
	patch := func(name string) string { abs, _ := filepath.Abs(filepath.Join(c.Dir, name)); return abs }
	if err := gitSeq(repo,
		[]string{"add", "-A"},
		[]string{"commit", "-q", "-m", "Initial state"},
		[]string{"apply", "--index", patch("repeat.patch")},
		[]string{"commit", "-q", "-m", c.Mistake},
		[]string{"apply", "-R", "--index", patch("repeat.patch")},
		[]string{"commit", "-q", "-m", c.Fix},
	); err != nil {
		return res, err
	}
	if _, _, err := b.runScar(repo, "init", "--targets", "claude-code", "--no-hooks", "--yes"); err != nil {
		return res, err
	}
	args := []string{"learn", "--from-commit", "HEAD", "--rule", c.Rule}
	for _, ch := range c.Checks {
		args = append(args, "--check", ch)
	}
	out, code, err := b.runScar(repo, append(args, "--yes")...)
	if err != nil {
		return res, err
	}
	if code != 0 {
		return res, fmt.Errorf("scar learn did not verify the lesson (exit %d):\n%s", code, out)
	}
	lessons, _ := filepath.Glob(filepath.Join(repo, ".scarcheck", "lessons", "L-*.md"))
	if len(lessons) != 1 {
		return res, fmt.Errorf("scar learn saved %d lessons, want 1", len(lessons))
	}
	res.Lesson = strings.TrimSuffix(filepath.Base(lessons[0]), ".md")
	if err := gitSeq(repo, []string{"add", ".scarcheck"}, []string{"commit", "-q", "-m", "Add lesson " + res.Lesson}); err != nil {
		return res, err
	}
	for _, p := range []struct {
		file string
		dst  *patchResult
	}{{"repeat.patch", &res.Repeat}, {"variant.patch", &res.VarRes}, {"clean.patch", &res.Clean}} {
		r, err := b.checkPatch(repo, patch(p.file))
		if err != nil {
			return res, fmt.Errorf("%s: %w", p.file, err)
		}
		*p.dst = r
	}
	return res, nil
}

// checkPatch stages the patch as the agent's next commit would, runs the pre-commit check and
// resets the repo.
func (b *bench) checkPatch(repo, patch string) (patchResult, error) {
	var r patchResult
	if err := git(repo, "apply", "--index", patch); err != nil {
		return r, err
	}
	out, code, err := b.runScar(repo, "check", "--staged", "--format", "json")
	if err != nil {
		return r, err
	}
	var doc struct {
		Data struct {
			Repeats []struct {
				Lesson string `json:"lesson"`
			} `json:"repeats"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return r, fmt.Errorf("scar check --format json: %v", err)
	}
	seen := map[string]bool{}
	for _, f := range doc.Data.Repeats {
		if !seen[f.Lesson] {
			seen[f.Lesson] = true
			r.Lessons = append(r.Lessons, f.Lesson)
		}
	}
	r.Caught = code == 1
	if r.Caught != (len(r.Lessons) > 0) {
		return r, fmt.Errorf("scar check exit %d disagrees with its %d repeats", code, len(r.Lessons))
	}
	return r, gitSeq(repo, []string{"reset", "-q", "--hard"}, []string{"clean", "-fdq"})
}

// freeGB is the space free for an unprivileged user on dir's disk.
// shortcut: syscall.Statfs is macOS and Linux only, like scar's own disk checks; port it if the bench runs on Windows.
func freeGB(dir string) float64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return float64(uint64(st.Bavail)*uint64(st.Bsize)) / (1 << 30)
}

type machineInfo struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
	CPUs int    `json:"cpus"`
	CPU  string `json:"cpu"`
	Go   string `json:"go"`
	Git  string `json:"git"`
	Load string `json:"load_avg_1m"` // when the speed test started; other work on the machine moves p95
}

func machine() machineInfo {
	m := machineInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Go: runtime.Version()}
	if out, err := exec.Command("git", "version").Output(); err == nil {
		m.Git = strings.TrimPrefix(strings.TrimSpace(string(out)), "git version ")
	}
	switch runtime.GOOS {
	case "darwin":
		if out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output(); err == nil {
			if f := strings.Fields(strings.Trim(strings.TrimSpace(string(out)), "{}")); len(f) > 0 {
				m.Load = f[0]
			}
		}
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			m.CPU = strings.TrimSpace(string(out))
		}
		if out, err := exec.Command("sw_vers", "-productVersion").Output(); err == nil {
			m.OS = "macOS " + strings.TrimSpace(string(out))
		}
	case "linux":
		if data, err := os.ReadFile("/proc/loadavg"); err == nil {
			if f := strings.Fields(string(data)); len(f) > 0 {
				m.Load = f[0]
			}
		}
		if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, ln := range strings.Split(string(data), "\n") {
				if k, v, ok := strings.Cut(ln, ":"); ok && strings.TrimSpace(k) == "model name" {
					m.CPU = strings.TrimSpace(v)
					break
				}
			}
		}
	}
	return m
}
