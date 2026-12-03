package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type timing struct {
	Lessons int     `json:"lessons"`
	Runs    int     `json:"runs"`
	P50     float64 `json:"p50_ms"`
	P95     float64 `json:"p95_ms"`
	Min     float64 `json:"min_ms"`
	Max     float64 `json:"max_ms"`
}

type speedResult struct {
	HookInput   string   `json:"hook_input"`
	StagedFiles int      `json:"staged_files"`
	Hook        []timing `json:"hook_pre_tool_use"`
	Check       []timing `json:"check_staged"`
	Note        string   `json:"note"`
}

const srcFiles, stagedFiles = 40, 5

// speed times scar hook claude-code pre-tool-use (a Bash call no guard matches) and scar check
// --staged (5 staged files) in one repo holding n synthetic lessons, for each n.
func (b *bench) speed(counts []int, hookRuns, checkRuns int) (speedResult, error) {
	sp := speedResult{
		HookInput:   "Claude Code PreToolUse, tool Bash, command \"pnpm run build\"",
		StagedFiles: stagedFiles,
		Note:        "Wall time of the whole scar process, start to exit, as the agent or git waits for it. Synthetic lessons each hold one grep check on src/**/*.ts and one block-command guard.",
	}
	repo := filepath.Join(b.tmp, "speed")
	if err := newRepo(repo); err != nil {
		return sp, err
	}
	for i := 0; i < srcFiles; i++ {
		if err := writeFile(filepath.Join(repo, "src", "modules", fmt.Sprintf("m%02d.ts", i)), moduleSource(i)); err != nil {
			return sp, err
		}
	}
	if err := gitSeq(repo, []string{"add", "-A"}, []string{"commit", "-q", "-m", "Initial state"}); err != nil {
		return sp, err
	}
	if _, _, err := b.runScar(repo, "init", "--targets", "claude-code", "--no-hooks", "--yes"); err != nil {
		return sp, err
	}
	lessonDir := filepath.Join(repo, ".scarcheck", "lessons")
	hookIn := func(command string) []byte {
		in, _ := json.Marshal(map[string]any{
			"session_id": "bench-session", "transcript_path": "", "cwd": repo,
			"hook_event_name": "PreToolUse", "tool_name": "Bash",
			"tool_input": map[string]string{"command": command},
		})
		return in
	}
	for _, n := range counts {
		old, _ := filepath.Glob(filepath.Join(lessonDir, "L-*.md"))
		for _, f := range old {
			os.Remove(f)
		}
		for i := 1; i <= n; i++ {
			if err := writeFile(filepath.Join(lessonDir, fmt.Sprintf("L-%03d.md", i)), syntheticLesson(i)); err != nil {
				return sp, err
			}
		}
		if err := gitSeq(repo, []string{"add", "-A"}, []string{"commit", "-q", "-m", fmt.Sprintf("%d lessons", n)}); err != nil {
			return sp, err
		}
		// The lessons must be loaded, or the timing measures nothing: the last guard has to block.
		if code := b.hook(repo, hookIn(fmt.Sprintf("legacy-deploy-%d --env prod", n))); code != 2 {
			return sp, fmt.Errorf("%d lessons: the hook did not block a guarded command (exit %d)", n, code)
		}
		in := hookIn("pnpm run build")
		hook, err := sample(hookRuns, func() error {
			if code := b.hook(repo, in); code != 0 {
				return fmt.Errorf("hook exit %d for an unguarded command", code)
			}
			return nil
		})
		if err != nil {
			return sp, err
		}
		hook.Lessons = n
		sp.Hook = append(sp.Hook, hook)

		for i := 0; i < stagedFiles; i++ {
			f := filepath.Join(repo, "src", "modules", fmt.Sprintf("m%02d.ts", i))
			if err := appendFile(f, fmt.Sprintf("\nexport const touched%d = %d;\n", i, n)); err != nil {
				return sp, err
			}
		}
		if err := git(repo, "add", "-A"); err != nil {
			return sp, err
		}
		check, err := sample(checkRuns, func() error {
			_, code, err := b.runScar(repo, "check", "--staged", "-q")
			if err == nil && code != 0 {
				err = fmt.Errorf("check found repeats in clean files (exit %d)", code)
			}
			return err
		})
		if err != nil {
			return sp, err
		}
		check.Lessons = n
		sp.Check = append(sp.Check, check)
		if err := gitSeq(repo, []string{"reset", "-q", "--hard"}); err != nil {
			return sp, err
		}
		fmt.Printf("  %4d lessons: hook p50 %.1f ms p95 %.1f ms · check p50 %.1f ms p95 %.1f ms\n",
			n, hook.P50, hook.P95, check.P50, check.P95)
	}
	return sp, nil
}

func (b *bench) hook(repo string, in []byte) int {
	c := cmd(repo, in, b.scar, "hook", "claude-code", "pre-tool-use")
	c.Run()
	return c.ProcessState.ExitCode()
}

// sample runs fn a few times to warm the page cache, then times runs calls of it.
func sample(runs int, fn func() error) (timing, error) {
	for i := 0; i < 5; i++ {
		if err := fn(); err != nil {
			return timing{}, err
		}
	}
	ms := make([]float64, 0, runs)
	for i := 0; i < runs; i++ {
		t := time.Now()
		if err := fn(); err != nil {
			return timing{}, err
		}
		ms = append(ms, float64(time.Since(t).Microseconds())/1000)
	}
	sort.Float64s(ms)
	return timing{Runs: runs, P50: pct(ms, 50), P95: pct(ms, 95), Min: ms[0], Max: ms[len(ms)-1]}, nil
}

// pct is the nearest-rank percentile of sorted values.
func pct(sorted []float64, p float64) float64 {
	i := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	return math.Round(sorted[max(i, 0)]*10) / 10
}

func syntheticLesson(i int) string {
	return fmt.Sprintf(`---
id: L-%03d
rule: Synthetic speed-test lesson %d. Call fetchOrders%d through the api client.
scope: repo
status: verified
checks:
  - grep: \bfetchOrders%dLegacy\s*\(
    paths: ['src/**/*.ts']
  - block-command: ^legacy-deploy-%d\b
    instead: pnpm deploy
learned_by: bench@example.test
---
Synthetic lesson written by the bench to time lesson parsing; it has no proof.

Fix: Use the api client.
`, i, i, i, i, i)
}

func moduleSource(i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "import { api } from \"../api\";\n\nexport interface Row%d {\n  id: string;\n  total: number;\n  createdAt: string;\n}\n\n", i)
	for f := 0; f < 12; f++ {
		fmt.Fprintf(&b, "export async function load%d_%d(teamId: string): Promise<Row%d[]> {\n  const res = await api.get(`/teams/${teamId}/rows?page=%d`);\n  return (res.items as Row%d[]).filter((r) => r.total > 0);\n}\n\n", i, f, i, f, i)
	}
	return b.String()
}

func writeFile(path, s string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(s), 0o644)
}

func appendFile(path, s string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(s)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
