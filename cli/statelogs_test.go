package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Check 10 of docs/specs/hands-off-p1e-budgets.md: hooks.jsonl and events.jsonl rotate at
// logRotateAt to one .1, under the file's flock with an inode check; caught.json keeps the catches
// of a dropped .1; readers read each file in its last logTail bytes; scar hooks status shows the hook
// errors of 7 days.

func stateFile(tr *testRepo, name string) string {
	return filepath.Join(tr.root, ".scarcheck", "state", name)
}

func readState(t *testing.T, tr *testRepo, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(stateFile(tr, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sizeOf(t *testing.T, p string) int64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func inodeOf(t *testing.T, p string) uint64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(fi.Sys().(*syscall.Stat_t).Ino)
}

// stateLogChild runs in a child test process, in the repo SCAR_STATELOG_ROOT. "hold:<step>" and
// "plain" each append 1000 hook runs, the agent "hold" or "plain" and the event their number;
// "hold:<step>" waits at its first rotation's step ("lock": after the size check, before the lock;
// "rename": with the lock held, after the inode check) until SCAR_STATELOG_DIR/go exists. "cut" logs
// events with the sizes at 64 KB and 128 KB until a rotation of events.jsonl reaches its rename,
// and exits there, printing the catches it logged in full.
func stateLogChild(mode string) {
	dir := os.Getenv("SCAR_STATELOG_DIR")
	r, herr := openRepo(os.Getenv("SCAR_STATELOG_ROOT"))
	if herr != nil {
		fmt.Println(herr.Message)
		os.Exit(1)
	}
	agent, at, _ := strings.Cut(mode, ":")
	switch agent {
	case "hold", "plain":
		held := false
		if agent == "hold" {
			logRotateSeam = func(rel, step string) {
				if held || step != at {
					return
				}
				held = true
				os.WriteFile(filepath.Join(dir, "held"), nil, 0o600)
				for end := time.Now().Add(time.Minute); !fileExists(filepath.Join(dir, "go")); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(end) {
						fmt.Println("no go")
						os.Exit(1)
					}
				}
			}
		}
		for i := range 1000 {
			if err := appendJSONL(r, hooksLog, hookRun{At: time.Now().UTC(), Agent: agent, Event: strconv.Itoa(i)}); err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
		}
		if agent == "hold" && !held {
			fmt.Println("never held")
			os.Exit(1)
		}
	case "cut":
		logRotateAt, logTail = 64<<10, 128<<10
		n := 0
		logRotateSeam = func(rel, step string) {
			if rel == eventsLog && step == "rename" {
				fmt.Printf("cut %d\n", n)
				os.Exit(0)
			}
		}
		for i := range 10000 {
			if catchEvent(r, i, "claude-code") {
				n++
			}
		}
		fmt.Println("no rotation")
		os.Exit(1)
	}
	fmt.Println("done")
	os.Exit(0)
}

// runStateChild runs stateLogChild(mode) for tr through test, and gives its output once it ends.
func runStateChild(t *testing.T, test, mode string, tr *testRepo, dir string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^"+test+"$")
	cmd.Env = append(os.Environ(), "SCAR_STATELOG_CHILD="+mode, "SCAR_STATELOG_ROOT="+tr.root, "SCAR_STATELOG_DIR="+dir)
	cmd.Stdout = new(strings.Builder)
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func waitStateChild(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	timer := time.AfterFunc(2*time.Minute, func() { cmd.Process.Kill() })
	defer timer.Stop()
	err := cmd.Wait()
	out := cmd.Stdout.(*strings.Builder).String()
	if err != nil {
		t.Fatalf("child %v: %v\n%s", cmd.Env[len(cmd.Env)-3:], err, out)
	}
	return out
}

// catchEvent logs event i: every fourth a catch of L-001 from source, the others an allowed
// event with a 1 KB detail, so the log grows fast. It says whether it logged a catch.
func catchEvent(r *Repo, i int, source string) bool {
	if i%4 == 0 {
		r.logEvent(Event{Type: "caught", Lesson: "L-001", Source: source, Detail: "src/a.js:1"})
		return true
	}
	r.logEvent(Event{Type: "allowed", Lesson: "L-001", Source: "claude-code", Detail: strings.Repeat("x", 1000)})
	return false
}

// records counts the records of a state file that decode as T, by f.
func records[T any](t *testing.T, b []byte, f func(T)) int {
	t.Helper()
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var v T
		if json.Unmarshal(sc.Bytes(), &v) != nil {
			t.Fatalf("a line that does not decode: %q", sc.Text())
		}
		f(v)
		n++
	}
	return n
}

// 200 000 hook runs appended in this process: hooks.jsonl and .1 each stay under logRotateAt plus
// one record, so the two under 8 MB plus two records, and scar hooks status shows the newest run's
// agent and time. Three real scar hook runs after them append to the new file.
func TestStateLogsHookRuns(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.hs(0, "hooks", "install", "claude-code", "codex")
	r := tr.repo()
	// A fixed length per record: 2 days ago, its nanoseconds with no trailing zero.
	old := hookRun{At: time.Now().Add(-50 * time.Hour).UTC().Truncate(time.Second).Add(123456789), Agent: "claude-code", Event: "PreToolUse", MS: 1.5}
	b, _ := json.Marshal(old)
	rec := int64(len(b) + 1)
	for i := range 200000 - 1 {
		if err := appendJSONL(r, hooksLog, old); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := appendJSONL(r, hooksLog, hookRun{At: time.Now().Add(-3 * time.Minute).UTC(), Agent: "codex", Event: "Stop", MS: 2}); err != nil {
		t.Fatal(err)
	}
	cur, one := sizeOf(t, stateFile(tr, "hooks.jsonl")), sizeOf(t, stateFile(tr, "hooks.jsonl.1"))
	if cur >= logRotateAt+rec || one >= logRotateAt+rec || cur+one >= 2*logRotateAt+2*rec {
		t.Errorf("hooks.jsonl %d bytes and .1 %d after 200000 runs of %d bytes: want each under %d", cur, one, rec, logRotateAt+rec)
	}
	so, _ := tr.hs(0, "hooks", "status")
	if !strings.Contains(so, "· last ran 3 min ago") || !strings.Contains(so, "· last ran 2 days ago") ||
		!regexp.MustCompile(`(?m)^codex .* last ran 3 min ago$`).MatchString(so) || !regexp.MustCompile(`(?m)^claude-code .* last ran 2 days ago$`).MatchString(so) {
		t.Errorf("scar hooks status after 200000 runs: want codex last ran 3 min ago, claude-code 2 days ago:\n%s", so)
	}

	before := readState(t, tr, "hooks.jsonl.1")
	n := records(t, readState(t, tr, "hooks.jsonl"), func(hookRun) {})
	for i := range 3 {
		run := e2eHook(t, 5*time.Second, tr.root, "pre-tool-use", bashTool("ls"))
		run.want(t, fmt.Sprintf("hook run %d", i), 0, "")
	}
	var mine int
	after := records(t, readState(t, tr, "hooks.jsonl"), func(h hookRun) {
		if h.Agent == "claude-code" && time.Since(h.At) < time.Minute {
			mine++
		}
	})
	if after != n+3 || mine != 3 || !bytes.Equal(readState(t, tr, "hooks.jsonl.1"), before) {
		t.Errorf("three hook runs: hooks.jsonl went from %d to %d records (%d new runs), .1 unchanged %v; want 3 more there and .1 as it was",
			n, after, mine, bytes.Equal(readState(t, tr, "hooks.jsonl.1"), before))
	}
}

// Two processes rotate at once, each appending 1000 records to a hooks.jsonl just over the size.
// Held after its size check, the first finds, once it has the lock, that the second rotated:
// hooks.jsonl is another file, so it appends there. Held after its lock and inode check, it keeps
// the second from rotating: the second's tries of the lock fail and it appends to the old file,
// which the first then renames. Either way .1 starts with the old file whole, and the two files
// hold all 2000 records once each.
func TestStateLogsTwoRotations(t *testing.T) {
	if mode := os.Getenv("SCAR_STATELOG_CHILD"); mode != "" {
		stateLogChild(mode)
		return
	}
	// where: the file each child's records land in, 1 for .1 and 2 for hooks.jsonl.
	for _, c := range []struct {
		step  string
		where map[string]int
	}{{"lock", map[string]int{"hold": 2, "plain": 2}}, {"rename", map[string]int{"hold": 2, "plain": 1}}} {
		t.Run(c.step, func(t *testing.T) {
			tr := newTestRepo(t)
			tr.init("claude-code")
			var old bytes.Buffer
			line, _ := json.Marshal(hookRun{At: time.Now().Add(-time.Hour).UTC(), Agent: "old", Event: "PreToolUse"})
			for old.Len() <= int(logRotateAt) {
				old.Write(line)
				old.WriteByte('\n')
			}
			os.MkdirAll(filepath.Dir(stateFile(tr, "hooks.jsonl")), 0o700)
			if err := os.WriteFile(stateFile(tr, "hooks.jsonl"), old.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			hold := runStateChild(t, "TestStateLogsTwoRotations", "hold:"+c.step, tr, dir)
			for end := time.Now().Add(time.Minute); !fileExists(filepath.Join(dir, "held")); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					hold.Process.Kill()
					t.Fatalf("the held child never reached its %s step: %s", c.step, waitStateChild(t, hold))
				}
			}
			if out := waitStateChild(t, runStateChild(t, "TestStateLogsTwoRotations", "plain", tr, dir)); out != "done\n" {
				t.Fatalf("the second child: %q", out)
			}
			os.WriteFile(filepath.Join(dir, "go"), nil, 0o600)
			if out := waitStateChild(t, hold); out != "done\n" {
				t.Fatalf("the held child: %q", out)
			}

			one := readState(t, tr, "hooks.jsonl.1")
			if !bytes.HasPrefix(one, old.Bytes()) {
				t.Fatalf("hooks.jsonl.1 does not start with the old file whole: %d bytes, the old file %d", len(one), old.Len())
			}
			seen := map[string]int{}
			where := map[string]int{}
			count := func(file int) func(hookRun) {
				return func(h hookRun) { seen[h.Agent+" "+h.Event]++; where[h.Agent] |= file }
			}
			n := records(t, one[old.Len():], count(1)) + records(t, readState(t, tr, "hooks.jsonl"), count(2))
			for _, agent := range []string{"hold", "plain"} {
				for i := range 1000 {
					if k := seen[agent+" "+strconv.Itoa(i)]; k != 1 {
						t.Fatalf("the two files hold %s's record %d %d times (%d records there)", agent, i, k, n)
					}
				}
			}
			if n != 2000 || !maps.Equal(where, c.where) {
				t.Errorf("the two files hold %d records, by file %v (1 .1, 2 hooks.jsonl); want the 2000 of the two children, by file %v", n, where, c.where)
			}
		})
	}
}

// lessonCaught is what scar lessons show and scar lessons list --json say of L-001's catches.
func lessonCaught(t *testing.T, tr *testRepo) (shown, listed int, line string) {
	t.Helper()
	so, _ := tr.hs(0, "lessons", "show", "L-001", "--json")
	var show struct {
		Data struct {
			Caught int `json:"caught"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(so), &show); err != nil {
		t.Fatalf("scar lessons show --json: %v\n%s", err, so)
	}
	so, _ = tr.hs(0, "lessons", "--json")
	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Caught int    `json:"caught"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(so), &list); err != nil {
		t.Fatalf("scar lessons --json: %v\n%s", err, so)
	}
	for _, l := range list.Data {
		if l.ID == "L-001" {
			listed = l.Caught
		}
	}
	so, _ = tr.hs(0, "lessons", "show", "L-001")
	for _, ln := range strings.Split(so, "\n") {
		if strings.Contains(ln, "repeat") {
			line = strings.TrimSpace(ln)
		}
	}
	return show.Data.Caught, listed, line
}

// catchesInFiles counts the catches the two files of events.jsonl hold.
func catchesInFiles(t *testing.T, tr *testRepo) int {
	n := 0
	for _, f := range []string{"events.jsonl", "events.jsonl.1"} {
		if b, err := os.ReadFile(stateFile(tr, f)); err == nil {
			records(t, b, func(e Event) {
				if e.Type == "caught" {
					n++
				}
			})
		}
	}
	return n
}

// With the sizes at 64 KB and 128 KB: three rotations of events.jsonl with N catches of one
// lesson, then a run cut after its totals write and before its rename, then the next rotation.
// scar lessons show and list count N each time, show names the last catch's agent, and the two
// files alone hold fewer.
func TestStateLogsCatchCounts(t *testing.T) {
	if mode := os.Getenv("SCAR_STATELOG_CHILD"); mode != "" {
		stateLogChild(mode)
		return
	}
	limitSeam(t, &logRotateAt, 64<<10)
	limitSeam(t, &logTail, 128<<10)
	renames := 0
	limitSeam(t, &logRotateSeam, func(rel, step string) {
		if rel == eventsLog && step == "rename" {
			renames++
		}
	})
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	r := tr.repo()
	n, i := 0, 0
	logUntil := func(rotations int) {
		t.Helper()
		for renames < rotations {
			if catchEvent(r, i, "claude-code") {
				n++
			}
			if i++; i > 100000 {
				t.Fatalf("%d rotations after %d events, want %d", renames, i, rotations)
			}
		}
		for range 9 { // a few after the rotation, in the new file
			if catchEvent(r, i, "claude-code") {
				n++
			}
			i++
		}
	}
	logUntil(3)
	r.logEvent(Event{Type: "caught", Lesson: "L-001", Source: "codex", Detail: "src/a.js:2"})
	n++
	if files := catchesInFiles(t, tr); files >= n {
		t.Fatalf("after three rotations the two files hold %d of %d catches: the test needs dropped ones", files, n)
	}
	shown, listed, line := lessonCaught(t, tr)
	if shown != n || listed != n || line != fmt.Sprintf("caught    %d repeats · last just now, Codex", n) {
		t.Errorf("after three rotations: show %d (%q), list %d; want %d, last just now, Codex", shown, line, listed, n)
	}

	// A run cut after its totals write: caught.json has the .1's catches, the .1 is still there.
	totals := readState(t, tr, "caught.json")
	out := waitStateChild(t, runStateChild(t, "TestStateLogsCatchCounts", "cut", tr, t.TempDir()))
	var cut int
	if _, err := fmt.Sscanf(out, "cut %d\n", &cut); err != nil {
		t.Fatalf("the cut child: %q", out)
	}
	n += cut
	if bytes.Equal(readState(t, tr, "caught.json"), totals) {
		t.Fatal("the cut child did not write caught.json before its rename")
	}
	if shown, listed, _ := lessonCaught(t, tr); shown != n || listed != n {
		t.Errorf("after the cut run: show %d, list %d; want %d", shown, listed, n)
	}
	logUntil(4)
	if shown, listed, _ := lessonCaught(t, tr); shown != n || listed != n {
		t.Errorf("after the rotation that follows the cut run: show %d, list %d; want %d, not the cut .1 twice", shown, listed, n)
	}
}

// A caught.json that is a link: the rotation it would need does not happen, the append goes on
// into events.jsonl, and the counts stay those of the two files, which a link-following read
// would not give.
func TestStateLogsCaughtLink(t *testing.T) {
	limitSeam(t, &logRotateAt, 64<<10)
	limitSeam(t, &logTail, 128<<10)
	renames := 0
	limitSeam(t, &logRotateSeam, func(rel, step string) {
		if rel == eventsLog && step == "rename" {
			renames++
		}
	})
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	r := tr.repo()
	n, i := 0, 0
	for renames < 1 {
		if catchEvent(r, i, "claude-code") {
			n++
		}
		i++
	}
	tr.write("docs/caught.json", `{"through":"2000-01-01T00:00:00Z","lessons":{"L-001":{"count":1000}}}`)
	symlink(t, "../../docs/caught.json", stateFile(tr, "caught.json"))
	if b, err := os.ReadFile(stateFile(tr, "caught.json")); err != nil || !strings.Contains(string(b), "1000") {
		t.Fatalf("positive control: a read through the link does not reach docs/caught.json: %v", err)
	}
	for sizeOf(t, stateFile(tr, "events.jsonl")) < logRotateAt {
		if catchEvent(r, i, "claude-code") {
			n++
		}
		i++
	}
	one, ino := readState(t, tr, "events.jsonl.1"), inodeOf(t, stateFile(tr, "events.jsonl"))
	size := sizeOf(t, stateFile(tr, "events.jsonl"))
	r.logEvent(Event{Type: "caught", Lesson: "L-001", Source: "codex"})
	n++
	if renames != 1 || !bytes.Equal(readState(t, tr, "events.jsonl.1"), one) || inodeOf(t, stateFile(tr, "events.jsonl")) != ino ||
		sizeOf(t, stateFile(tr, "events.jsonl")) <= size {
		t.Errorf("with caught.json a link: %d rotations, .1 unchanged %v, events.jsonl the same file %v and grown %v; want no rotation and the append in events.jsonl",
			renames, bytes.Equal(readState(t, tr, "events.jsonl.1"), one), inodeOf(t, stateFile(tr, "events.jsonl")) == ino, sizeOf(t, stateFile(tr, "events.jsonl")) > size)
	}
	if shown, listed, _ := lessonCaught(t, tr); shown != n || listed != n {
		t.Errorf("with caught.json a link: show %d, list %d; want %d, the catches of the two files", shown, listed, n)
	}
}

// A 20 MB hooks.jsonl from before rotation: scar hooks status reads at most logTail of it and shows
// its newest run; the next append renames it to .1.
func TestStateLogsBigOldFile(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.hs(0, "hooks", "install", "claude-code")
	var big bytes.Buffer
	line, _ := json.Marshal(hookRun{At: time.Now().Add(-50 * time.Hour).UTC(), Agent: "claude-code", Event: "PreToolUse", MS: 1})
	for big.Len() < 20<<20 {
		big.Write(line)
		big.WriteByte('\n')
	}
	last, _ := json.Marshal(hookRun{At: time.Now().Add(-3 * time.Minute).UTC(), Agent: "claude-code", Event: "Stop", MS: 1})
	big.Write(append(last, '\n'))
	os.MkdirAll(filepath.Dir(stateFile(tr, "hooks.jsonl")), 0o700)
	if err := os.WriteFile(stateFile(tr, "hooks.jsonl"), big.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	read := 0
	limitSeam(t, &logReadSeam, func(rel string, n int) {
		if rel == hooksLog {
			read += n
		}
	})
	so, _ := tr.hs(0, "hooks", "status")
	if read > int(logTail) || read < int(logTail)-len(line)-1 || !regexp.MustCompile(`(?m)^claude-code .* last ran 3 min ago$`).MatchString(so) {
		t.Errorf("scar hooks status on a 20 MB hooks.jsonl read %d bytes of it, want at most %d; its newest run 3 min ago:\n%s", read, logTail, so)
	}
	ino := inodeOf(t, stateFile(tr, "hooks.jsonl"))
	if err := appendJSONL(tr.repo(), hooksLog, hookRun{At: time.Now().UTC(), Agent: "codex", Event: "Stop"}); err != nil {
		t.Fatal(err)
	}
	if inodeOf(t, stateFile(tr, "hooks.jsonl.1")) != ino || sizeOf(t, stateFile(tr, "hooks.jsonl.1")) != int64(big.Len()) ||
		records(t, readState(t, tr, "hooks.jsonl"), func(hookRun) {}) != 1 {
		t.Error("the append after the 20 MB hooks.jsonl did not rename it to .1 and start a new file with its record")
	}
}

// A rotation between a reader's two opens shows one file at both names: it is read once.
func TestStateLogsOneFileReadOnce(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", mistakeLesson)
	r := tr.repo()
	for range 3 {
		r.logEvent(Event{Type: "caught", Lesson: "L-001", Source: "claude-code"})
	}
	if err := os.Link(stateFile(tr, "events.jsonl"), stateFile(tr, "events.jsonl.1")); err != nil {
		t.Fatal(err)
	}
	if n := len(r.events()); n != 3 {
		t.Errorf("events.jsonl and .1 one file: %d events read, want its 3 once", n)
	}
	if shown, listed, _ := lessonCaught(t, tr); shown != 3 || listed != 3 {
		t.Errorf("events.jsonl and .1 one file: show %d, list %d; want 3", shown, listed)
	}
}

// Two hook_error events in the last 7 days and one older: scar hooks status says 2 and the newest,
// its detail through visible; --json has the count and the last one. With none, no line and 0.
func TestStateLogsHookErrors(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	type hookErrorsJSON struct {
		Data struct {
			HookErrors struct {
				Count int `json:"count"`
				Last  *struct {
					At     time.Time `json:"at"`
					Agent  string    `json:"agent"`
					Detail string    `json:"detail"`
				} `json:"last"`
			} `json:"hook_errors"`
		} `json:"data"`
	}
	status := func() (string, hookErrorsJSON) {
		so, _ := tr.hs(0, "hooks", "status")
		js, _ := tr.hs(0, "hooks", "status", "--json")
		var j hookErrorsJSON
		if err := json.Unmarshal([]byte(js), &j); err != nil {
			t.Fatalf("scar hooks status --json: %v\n%s", err, js)
		}
		return so, j
	}
	tr.repo().logEvent(Event{Type: "caught", Lesson: "L-001"})
	so, j := status()
	if strings.Contains(so, "hook errors") || j.Data.HookErrors.Count != 0 || j.Data.HookErrors.Last != nil {
		t.Errorf("no hook_error: want no line and a count of 0 with no last:\n%s%+v", so, j.Data.HookErrors)
	}

	newest := time.Now().Add(-time.Hour).UTC()
	detail := "boom \x1b[31mB \\ \nnext" // visible escapes all three; the printers' own net only the ESC
	var b bytes.Buffer
	for _, e := range []Event{
		{At: time.Now().Add(-10 * 24 * time.Hour).UTC(), Type: "hook_error", Source: "claude-code", Detail: "too old"},
		{At: time.Now().Add(-48 * time.Hour).UTC(), Type: "hook_error", Source: "claude-code", Detail: "boom A"},
		{At: newest, Type: "hook_error", Source: "codex", Detail: detail},
		{At: time.Now().UTC(), Type: "caught", Lesson: "L-001"},
	} {
		line, _ := json.Marshal(e)
		b.Write(append(line, '\n'))
	}
	if err := os.WriteFile(stateFile(tr, "events.jsonl"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	so, j = status()
	want := "hook errors  2 in the last 7 days · last 1 h ago (codex): " + visible(detail)
	if !strings.Contains(so, want+"\n") || strings.Contains(so, "\x1b") {
		t.Errorf("two hook errors in 7 days: want the line %q:\n%s", want, so)
	}
	if l := j.Data.HookErrors.Last; j.Data.HookErrors.Count != 2 || l == nil || l.Agent != "codex" || l.Detail != detail || !l.At.Equal(newest) {
		t.Errorf("scar hooks status --json: hook_errors %+v, last %+v; want a count of 2 and the codex error", j.Data.HookErrors, l)
	}
}
