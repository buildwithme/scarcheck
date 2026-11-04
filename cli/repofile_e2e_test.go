package main

// Checks 3, 4 and 5 and the hook part of check 6 of docs/specs/hands-off-p1d-repo-files.md, end to
// end: each runs the hs binary as an agent or a person would, in a repo with a fresh test home
// (newTestRepo), and asserts its time limit, its exit code, its error code, the peak memory of the
// agent hooks, and that no crash report appears. Every refusal has a positive control that shows
// the attack works without hs.

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// hookPeak is the most memory an agent hook may use on a bad repo file (check 3).
const hookPeak = 100 << 20

// e2eRun is what one run of the hs binary did.
type e2eRun struct {
	code int
	out  string // stdout, then stderr
	took time.Duration
	peak uint64 // the child's max RSS, in bytes
	hung bool   // still running at its limit, then killed
}

// hsE2E runs the hstest build of hs in dir with args and stdin, in the test's environment, so the
// child's home is the one newTestRepo set. A run still going after limit is killed and marked hung.
func hsE2E(t *testing.T, limit time.Duration, dir, stdin string, args ...string) e2eRun {
	t.Helper()
	cmd := exec.Command(hsBinary(t, true), args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 2 * time.Second // a git hs started may hold the output pipes after a kill
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	r := e2eRun{}
	select {
	case <-done:
	case <-time.After(limit):
		r.hung = true
		cmd.Process.Kill()
		<-done
	}
	r.took = time.Since(start)
	r.code = cmd.ProcessState.ExitCode()
	r.out = stdout.String() + stderr.String()
	if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
		r.peak = uint64(ru.Maxrss)
		if runtime.GOOS != "darwin" {
			r.peak *= 1024 // kilobytes everywhere but macOS
		}
	}
	return r
}

// lean fails unless r's peak memory was measured and is under hookPeak.
func (r e2eRun) lean(t *testing.T, what string) {
	t.Helper()
	if r.peak == 0 || r.peak >= hookPeak {
		t.Errorf("%s used %d bytes at its peak, want more than 0 and under 100 MB", what, r.peak)
	}
}

// want fails unless r ended within its limit with code and every text in its output.
func (r e2eRun) want(t *testing.T, what string, code int, texts ...string) {
	t.Helper()
	if r.hung {
		t.Errorf("%s is still running after %v:\n%s", what, r.took, r.out)
		return
	}
	ok := r.code == code
	for _, s := range texts {
		ok = ok && strings.Contains(r.out, s)
	}
	if !ok {
		t.Errorf("%s: exit %d, want %d with %q:\n%s", what, r.code, code, texts, r.out)
	}
}

// e2eHook runs `hs hook claude-code <event>` with what an agent sends: session s1, the cwd, and fields.
func e2eHook(t *testing.T, limit time.Duration, root, event string, fields map[string]any) e2eRun {
	t.Helper()
	in := map[string]any{"session_id": "s1", "cwd": root}
	for k, v := range fields {
		in[k] = v
	}
	b, _ := json.Marshal(in)
	return hsE2E(t, limit, root, string(b), "hook", "claude-code", event)
}

// e2eNoCrash fails when the test home's crash folder holds anything.
func e2eNoCrash(t *testing.T, what string) {
	t.Helper()
	if r := crashReports(t); len(r) > 0 {
		t.Errorf("%s wrote a crash report: %v", what, r)
	}
}

// e2eWaits is a positive control: name with args is still running after d, as on a FIFO with no writer.
func e2eWaits(t *testing.T, d time.Duration, what, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Errorf("positive control: %s ended (%v) before %v", what, err, d)
	case <-time.After(d):
		cmd.Process.Kill()
		<-done
	}
}

// e2eLands is a positive control: `cp` onto link puts its bytes in target.
func e2eLands(t *testing.T, link, target string) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "pc")
	putFile(t, src, "positive control\n")
	if out, err := exec.Command("cp", src, link).CombinedOutput(); err != nil {
		t.Errorf("positive control: cp onto %s: %v %s", link, err, out)
	}
	if b, _ := os.ReadFile(target); string(b) != "positive control\n" {
		t.Errorf("positive control: cp onto %s did not land in %s: %q", link, target, b)
	}
}

// e2eAppend is a positive control: `echo x >> p` in a shell, as a person would type it.
func e2eAppend(t *testing.T, p string) {
	t.Helper()
	if out, err := exec.Command("/bin/sh", "-c", `echo x >> "$1"`, "sh", p).CombinedOutput(); err != nil {
		t.Fatalf("echo x >> %s: %v %s", p, err, out)
	}
}

// e2eTranscript writes a Claude Code transcript with a correction in the test home, outside the repo.
func e2eTranscript(t *testing.T, tr *testRepo) string {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	p := filepath.Join(tr.home, "session.jsonl")
	putFile(t, p, strings.ReplaceAll(`{"type":"user","timestamp":"NOW","message":{"role":"user","content":"add zod"}}
{"type":"assistant","timestamp":"NOW","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"npm install zod"}}]}}
{"type":"user","timestamp":"NOW","message":{"role":"user","content":"no. this repo uses pnpm. never npm."}}
{"type":"assistant","timestamp":"NOW","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"pnpm add zod"}}]}}
`, "NOW", now))
	return p
}

// bashTool and writeTool are the tool fields of a pre-tool-use of a command and a post-tool-use of a Write.
func bashTool(c string) map[string]any {
	return map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": c}}
}

func writeTool(path string) map[string]any {
	return map[string]any{"tool_name": "Write", "tool_input": map[string]string{"file_path": path, "content": "x"}}
}

const (
	npmLesson    = "rule: Use pnpm.\nscope: repo\nstatus: verified\nchecks:\n  - block-command: '^npm i'\n"
	momentLesson = "rule: Use dayjs, not moment.\nscope: repo\nstatus: verified\nchecks:\n  - grep: 'from \"moment\"'\n    paths: ['*.js']\n"
)

// Check 3: a FIFO or a link where hs keeps its config, its lessons or its state makes no agent hook
// wait, read without limit, use much memory or write outside the repo, and hs check stops at once
// with its code.
func TestE2EBadStateFiles(t *testing.T) {
	in := func(tr *testRepo, p string) string { return filepath.Join(tr.root, p) }
	fifoAt := func(rel string) func(t *testing.T, tr *testRepo) string {
		return func(t *testing.T, tr *testRepo) string {
			p := in(tr, rel)
			if err := os.RemoveAll(p); err != nil {
				t.Fatal(err)
			}
			mkfifo(t, p)
			return p
		}
	}
	linkToDocs := func(rel string) func(t *testing.T, tr *testRepo) string {
		return func(t *testing.T, tr *testRepo) string {
			if err := os.RemoveAll(in(tr, rel)); err != nil {
				t.Fatal(err)
			}
			symlink(t, "../docs", in(tr, rel))
			return ""
		}
	}
	cases := []struct {
		name      string
		plant     func(t *testing.T, tr *testRepo) (fifo string)
		reader    bool     // a process holds the FIFO open for reading
		code      int      // hs check's exit
		texts     []string // in hs check's output
		zeroLink  string   // a link to /dev/zero
		docsLink  string   // a link to docs/
		hookState bool     // hs hooks status reads the FIFO too
	}{
		{name: "a FIFO at config.toml", plant: fifoAt(".hindsight/config.toml"), code: 2,
			texts: []string{"HS030", ".hindsight/config.toml cannot be read: " + reasonNotRegular}},
		{name: "a FIFO at the lessons folder", plant: fifoAt(".hindsight/lessons"), code: 1,
			texts: []string{"HS020", ".hindsight/lessons cannot be read"}},
		{name: "a FIFO at hooks.jsonl", plant: fifoAt(".hindsight/state/hooks.jsonl"), hookState: true},
		{name: "a FIFO at hooks.jsonl a process reads", plant: fifoAt(".hindsight/state/hooks.jsonl"), reader: true, hookState: true},
		{name: "a lesson linked to /dev/zero", plant: func(t *testing.T, tr *testRepo) string {
			symlink(t, "/dev/zero", in(tr, ".hindsight/lessons/L-1.md"))
			return ""
		}, code: 1, texts: []string{"HS020", ".hindsight/lessons/L-1.md cannot be read"}, zeroLink: ".hindsight/lessons/L-1.md"},
		{name: "the lessons folder linked to docs", plant: linkToDocs(".hindsight/lessons"), code: 1,
			texts: []string{"HS020", ".hindsight/lessons cannot be read"}, docsLink: ".hindsight/lessons"},
		{name: "the state folder linked to docs", plant: linkToDocs(".hindsight/state"), docsLink: ".hindsight/state"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := newTestRepo(t)
			tr.init("claude-code")
			tr.lesson("L-001", npmLesson)
			tr.lesson("L-002", momentLesson)
			tr.write("src/a.js", "const a = 1\n")
			// docs/ holds a lesson that blocks ls: a hook that read it through a link would block.
			tr.write("docs/L-003.md", "---\nid: L-003\nrule: No ls.\nscope: repo\nstatus: verified\nchecks:\n  - block-command: '^ls'\n---\n")
			tr.write("docs/readme.md", "docs\n")
			transcript := e2eTranscript(t, tr)
			// Positive control: in this repo, as it is, the hooks read the lessons and block.
			ctl := e2eHook(t, 3*time.Second, tr.root, "pre-tool-use", map[string]any{"session_id": "s0", "tool_name": "Bash", "tool_input": map[string]string{"command": "npm i left-pad"}})
			ctl.want(t, "positive control: pre-tool-use of npm i", 2, "L-001")

			fifo := c.plant(t, tr)
			docs := entriesUnder(t, in(tr, "docs"))
			if fifo != "" {
				e2eWaits(t, 2*time.Second, "cat of the FIFO", "cat", fifo)
			}
			if c.zeroLink != "" {
				out, _ := exec.Command("head", "-c", "10485760", in(tr, c.zeroLink)).Output()
				if len(out) != 10485760 {
					t.Errorf("positive control: head -c 10485760 of the link printed %d bytes", len(out))
				}
			}
			if c.docsLink != "" {
				if _, err := os.Stat(in(tr, c.docsLink+"/readme.md")); err != nil {
					t.Errorf("positive control: the OS does not reach docs/ through %s: %v", c.docsLink, err)
				}
			}
			rfd := -1
			if c.reader {
				fd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
				if err != nil {
					t.Fatal(err)
				}
				rfd = fd
				defer syscall.Close(fd)
			}

			for _, h := range []struct {
				event  string
				fields map[string]any
			}{
				{"pre-tool-use", bashTool("ls")},
				{"post-tool-use", writeTool(in(tr, "src/a.js"))},
				{"post-tool-use", writeTool(in(tr, "src/a.js"))}, // the session's second edit reads its files log
				{"stop", map[string]any{"transcript_path": transcript}},
			} {
				r := e2eHook(t, 3*time.Second, tr.root, h.event, h.fields)
				r.want(t, h.event, 0)
				r.lean(t, h.event)
			}
			hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "check").want(t, "hs check", c.code, c.texts...)
			if c.hookState {
				hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "status").want(t, "hs hooks status", 0)
			}

			if rfd >= 0 {
				if n, _ := syscall.Read(rfd, make([]byte, 64)); n > 0 {
					t.Errorf("the FIFO's reader got %d bytes", n)
				}
			}
			if fifo != "" {
				if fi, err := os.Lstat(fifo); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
					t.Errorf("the FIFO was replaced: %v", err)
				}
			}
			if got := entriesUnder(t, in(tr, "docs")); !sameTree(got, docs) {
				t.Errorf("docs/ changed:\n%v\nwas\n%v", got, docs)
			}
			e2eNoCrash(t, c.name)
			if c.docsLink == ".hindsight/state" {
				// Positive control: a plain append to the state folder lands in docs/.
				e2eAppend(t, in(tr, ".hindsight/state/events.jsonl"))
				if b, _ := os.ReadFile(in(tr, "docs/events.jsonl")); string(b) != "x\n" {
					t.Errorf("positive control: echo >> .hindsight/state/events.jsonl did not land in docs/: %q", b)
				}
			}
		})
	}
}

// Check 3: a process that appends to candidates.jsonl without pause does not keep a stop hook
// reading: the hook reads the file only as far as its size when it opened it, and not one over 64 MB.
func TestE2EStopHookReadsToTheSizeAtOpen(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	transcript := e2eTranscript(t, tr)
	p := filepath.Join(tr.root, ".hindsight", "state", "candidates.jsonl")
	line := `{"id":"s1-9","session":"s1","turn":9,"text":"no, use pnpm","good_command":"pnpm i"}` + "\n"
	chunk := []byte(strings.Repeat(line, (64<<10)/len(line)))
	// appender appends chunk to p without pause until stop or ceiling, from at once or, with
	// onGrowth, from the first byte someone else appends.
	appender := func(ceiling int64, onGrowth bool) (wrote *atomic.Int64, stop func()) {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		fi, _ := f.Stat()
		var n atomic.Int64
		quit, ended := make(chan struct{}), make(chan struct{})
		quitting := func() bool {
			select {
			case <-quit:
				return true
			default:
				return false
			}
		}
		go func() {
			defer close(ended)
			defer f.Close()
			for onGrowth && !quitting() {
				if now, err := f.Stat(); err != nil || now.Size() > fi.Size() {
					break
				}
			}
			for n.Load() < ceiling && !quitting() {
				k, err := f.Write(chunk)
				if err != nil {
					return
				}
				n.Add(int64(k))
			}
		}()
		return &n, func() {
			close(quit)
			<-ended
		}
	}

	// Positive control: a reader that reads to the end reads what was appended after its open.
	putFile(t, p, "")
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := f.Stat()
	wrote, stop := appender(1<<20, false)
	for end := time.Now().Add(5 * time.Second); wrote.Load() < 1<<20 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	stop()
	n, _ := io.Copy(io.Discard, f)
	f.Close()
	if n <= fi.Size() {
		t.Errorf("positive control: a plain read of the appended file read %d bytes, its size at open was %d", n, fi.Size())
	}

	// ponytail: each appender stops at its ceiling, so a reader that never stops cannot fill the
	// disk. From the start the file is past 64 MB before the hook opens it. From the hook's own
	// first record, its second read opens a file of a few MB that keeps growing; only a reader
	// past its size at open goes on, and 1 GB takes it seconds to decode.
	for _, c := range []struct {
		name, session string // a session of its own, so the hook reads the transcript and records its candidate
		ceiling       int64
		onGrowth      bool
	}{
		{"appending from before the hook starts", "s2", 256 << 20, false},
		{"appending from the hook's own first record", "s3", 1 << 30, true},
	} {
		os.Remove(p)
		_, stop := appender(c.ceiling, c.onGrowth)
		r := e2eHook(t, 3*time.Second, tr.root, "stop", map[string]any{"session_id": c.session, "transcript_path": transcript})
		stop()
		os.Remove(p) // the disk gets its space back at once
		r.want(t, "stop, "+c.name, 0)
		r.lean(t, "stop, "+c.name)
	}
	e2eNoCrash(t, "the stop hook")
}

// Check 3: post-tool-use reads an edited file where the tool named it: leak.js swapped for a link to
// .env after the Write shows the agent nothing from .env.
func TestE2EPostToolUseLeaksNothingThroughALink(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", "rule: No lines.\nscope: repo\nstatus: verified\nchecks:\n  - grep: '.+'\n")
	tr.write(".env", "SECRET=hunter2\n")
	tr.write("leak.js", "let a = 1\n")
	leak := filepath.Join(tr.root, "leak.js")
	// Positive control: the edit gets its feedback while leak.js is a file.
	e2eHook(t, 3*time.Second, tr.root, "post-tool-use", writeTool(leak)).want(t, "positive control: post-tool-use of leak.js", 2, "leak.js:1")
	os.Remove(leak)
	symlink(t, ".env", leak)
	if b, _ := os.ReadFile(leak); !strings.Contains(string(b), "hunter2") {
		t.Fatal("positive control: the OS reads .env through leak.js")
	}
	r := e2eHook(t, 3*time.Second, tr.root, "post-tool-use", writeTool(leak))
	r.want(t, "post-tool-use of leak.js -> .env", 0)
	if strings.Contains(r.out, "hunter2") || strings.Contains(r.out, "SECRET") {
		t.Errorf("post-tool-use showed .env:\n%s", r.out)
	}
	e2eNoCrash(t, "post-tool-use")
}

// Check 4: a settings file hs cannot read hangs neither hs hooks status nor install, is named on its
// agent's row, and install refuses it with HS041; nothing crashes.
func TestE2EHooksSettingsCannotBeRead(t *testing.T) {
	kinds := []struct {
		name, reason string
		make         func(t *testing.T, p string)
		control      func(t *testing.T, p string)
	}{
		{"a FIFO", reasonNotRegular, mkfifo, func(t *testing.T, p string) { e2eWaits(t, 2*time.Second, "cat of the FIFO", "cat", p) }},
		{"a socket", reasonNotRegular, hkSocket, func(t *testing.T, p string) {
			if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeSocket == 0 {
				t.Errorf("positive control: %s is not a socket: %v", p, err)
			}
		}},
		{"a mode-000 file", reasonOpen(syscall.EACCES), func(t *testing.T, p string) { putFile(t, p, "{}\n"); os.Chmod(p, 0) }, func(t *testing.T, p string) {
			if _, err := os.ReadFile(p); !os.IsPermission(err) {
				t.Errorf("positive control: a plain read of the mode-000 file: %v", err)
			}
		}},
		{"a folder", "is a folder", func(t *testing.T, p string) { os.MkdirAll(p, 0o755) }, func(t *testing.T, p string) {
			if _, err := os.ReadFile(p); err == nil {
				t.Error("positive control: a plain read of the folder worked")
			}
		}},
	}
	for _, tg := range []struct{ agent, scope, rel string }{
		{"claude-code", "project", ".claude/settings.json"},
		{"claude-code", "local", ".claude/settings.local.json"},
		{"codex", "project", ".codex/hooks.json"},
	} {
		for _, k := range kinds {
			t.Run(tg.rel+" "+k.name, func(t *testing.T) {
				if k.name == "a mode-000 file" && os.Getuid() == 0 {
					t.Skip("root reads a mode-000 file")
				}
				tr := newTestRepo(t)
				tr.init("claude-code")
				p := filepath.Join(tr.root, tg.rel)
				os.MkdirAll(filepath.Dir(p), 0o755)
				k.make(t, p)
				k.control(t, p)
				before, _ := os.Lstat(p)
				r := hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "status")
				r.want(t, "hooks status", 0)
				if want := tg.rel + " cannot be read: " + k.reason; !strings.Contains(hkRow(r.out, tg.agent), want) {
					t.Errorf("hooks status: no %q on the %s row:\n%s", want, tg.agent, r.out)
				}
				hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "install", tg.agent, "--scope", tg.scope).
					want(t, "hooks install", 1, "HS041", tg.rel+" cannot be read, so it was not changed: "+k.reason)
				if after, err := os.Lstat(p); err != nil || after.Mode() != before.Mode() {
					t.Errorf("install changed %s: %v", tg.rel, err)
				}
				e2eNoCrash(t, "hs hooks")
			})
		}
	}
}

// Check 4: a FIFO at the workflows folder, at a workflow or at the hooks folder hangs neither status nor install.
func TestE2EHooksStatusFIFOs(t *testing.T) {
	for _, c := range []struct {
		name, fifo string
		ci         bool // a workflow that runs hs check is there besides the FIFO
	}{
		{".github/workflows", ".github/workflows", false},
		{".github/workflows/ci.yml", ".github/workflows/ci.yml", true},
		{".git/hooks", ".git/hooks", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := newTestRepo(t)
			tr.init("claude-code")
			if c.ci {
				tr.write(".github/workflows/other.yml", "run: hs check\n")
			}
			p := filepath.Join(tr.root, c.fifo)
			os.RemoveAll(p)
			os.MkdirAll(filepath.Dir(p), 0o755)
			mkfifo(t, p)
			e2eWaits(t, 2*time.Second, "cat of the FIFO", "cat", p)
			r := hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "status")
			r.want(t, "hooks status", 0)
			if l := hkRow(r.out, "ci"); strings.Contains(l, " on ") != c.ci {
				t.Errorf("hooks status: the ci row, want on %v:\n%s", c.ci, r.out)
			}
			if c.fifo == ".git/hooks" {
				if !strings.Contains(hkRow(r.out, "pre-commit"), " off ") {
					t.Errorf("hooks status: pre-commit is not off:\n%s", r.out)
				}
				hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "install", "pre-commit").
					want(t, "hooks install pre-commit", 0, "add `hs check --staged` to that hook yourself")
			}
			if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeNamedPipe == 0 {
				t.Errorf("the FIFO at %s was replaced: %v", c.fifo, err)
			}
			e2eNoCrash(t, "hs hooks")
		})
	}
}

// Check 4: uninstall of a settings file over 1 MB that holds Hindsight's hooks fails for that file.
func TestE2EHooksUninstallBigSettings(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	withHooks := func(pad int) string {
		root := newObj()
		root.set("pad", strNode(strings.Repeat("x", pad)))
		addOurs(root, "claude-code", "")
		return string(root.marshal())
	}
	p := filepath.Join(tr.root, ".claude", "settings.json")
	big := withHooks(maxSettings)
	putFile(t, p, big)
	hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "uninstall", "claude-code").
		want(t, "uninstall over 1 MB", 1, "HS041", ".claude/settings.json cannot be read, so it was not changed: "+reasonOver(maxSettings))
	if b, _ := os.ReadFile(p); string(b) != big {
		t.Error("uninstall changed the settings file over 1 MB")
	}
	e2eNoCrash(t, "hs hooks uninstall")
	// Positive control: the same file under 1 MB loses its hooks.
	putFile(t, p, withHooks(1000))
	hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "uninstall", "claude-code").want(t, "positive control: uninstall under 1 MB", 0)
	if strings.Contains(tr.read(".claude/settings.json"), "hs hook") {
		t.Error("positive control: uninstall under 1 MB left the hooks")
	}
}

// Check 4: piece 1b's hooks folder cases still work through the binary.
func TestE2EHooksFolderStillWorks(t *testing.T) {
	setup := func(t *testing.T) *testRepo {
		tr := newTestRepo(t)
		tr.init("claude-code")
		return tr
	}
	hooks := func(t *testing.T, tr *testRepo, args ...string) e2eRun {
		return hsE2E(t, 3*time.Second, tr.root, "", append([]string{"--no-input", "hooks"}, args...)...)
	}
	t.Run("core.hooksPath=.githooks that is not there yet", func(t *testing.T) {
		tr := setup(t)
		tr.git("config", "core.hooksPath", ".githooks")
		hooks(t, tr, "install", "pre-commit").want(t, "install", 0, ".githooks/pre-commit")
		if fi, err := os.Lstat(filepath.Join(tr.root, ".githooks", "pre-commit")); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("install wrote %v, %v; want an executable .githooks/pre-commit", fi, err)
		}
		hooks(t, tr, "status").want(t, "status", 0, ".githooks/pre-commit")
		e2eNoCrash(t, "hs hooks")
	})
	t.Run("core.hooksPath typed in another letter case", func(t *testing.T) {
		tr := setup(t)
		real, _ := filepath.EvalSymlinks(tr.root)
		variant := filepath.Join(filepath.Dir(real), strings.ToUpper(filepath.Base(real)))
		if _, err := os.Stat(variant); err != nil {
			t.Skip("this file system tells letter case apart")
		}
		tr.git("config", "core.hooksPath", filepath.Join(variant, ".githooks"))
		hooks(t, tr, "install", "pre-commit").want(t, "install", 0)
		if !fileExists(filepath.Join(tr.root, ".githooks", "pre-commit")) {
			t.Error("install did not write .githooks/pre-commit")
		}
		e2eNoCrash(t, "hs hooks")
	})
	t.Run("a hook over 1 MB is kept as pre-commit.local", func(t *testing.T) {
		tr := setup(t)
		hook := filepath.Join(tr.root, ".git", "hooks", "pre-commit")
		big := preCommitScript + strings.Repeat("#", maxHookFile+1-len(preCommitScript))
		putFile(t, hook, big)
		hooks(t, tr, "install", "pre-commit").want(t, "install", 0, "kept your hook as pre-commit.local")
		if b, _ := os.ReadFile(hook + ".local"); string(b) != big {
			t.Errorf("the hook past 1 MB was not kept as pre-commit.local: %d bytes", len(b))
		}
		if b, _ := os.ReadFile(hook); string(b) != preCommitScript {
			t.Errorf("pre-commit is not hs's hook: %d bytes", len(b))
		}
		e2eNoCrash(t, "hs hooks")
	})
	t.Run("status follows an in-repo link at pre-commit", func(t *testing.T) {
		tr := setup(t)
		tr.write("scripts/pre-commit", "#!/bin/sh\nhs check --staged\n")
		symlink(t, "../../scripts/pre-commit", filepath.Join(tr.root, ".git", "hooks", "pre-commit"))
		hooks(t, tr, "status").want(t, "status", 0, "on   .git/hooks/pre-commit (through a link to scripts/pre-commit)")
		e2eNoCrash(t, "hs hooks")
	})
	t.Run(".claude -> cfg/claude", func(t *testing.T) {
		tr := setup(t)
		symlink(t, "cfg/claude", filepath.Join(tr.root, ".claude"))
		hooks(t, tr, "install", "claude-code", "--scope", "project").want(t, "install", 0)
		if !fileExists(filepath.Join(tr.root, "cfg", "claude", "settings.json")) {
			t.Error("install did not write cfg/claude/settings.json")
		}
		e2eNoCrash(t, "hs hooks")
	})
}

// Check 5: hs learn and a sync pull with .hindsight/lessons a link to docs/ stop with HS020 and write nothing there.
func TestE2ELessonsLinkStopsLearnAndPull(t *testing.T) {
	t.Run("hs learn", func(t *testing.T) {
		tr := newTestRepo(t)
		tr.init("claude-code")
		tr.write("a.js", "import m from \"moment\"\n")
		tr.git("add", "-A")
		tr.git("commit", "-qm", "add moment")
		tr.write("a.js", "import d from \"dayjs\"\n")
		tr.git("commit", "-qam", "Replace moment with dayjs")
		tr.write("docs/readme.md", "docs\n")
		lessons := filepath.Join(tr.root, ".hindsight", "lessons")
		os.RemoveAll(lessons)
		symlink(t, "../docs", lessons)
		docs := entriesUnder(t, filepath.Join(tr.root, "docs"))
		hsE2E(t, 10*time.Second, tr.root, "", "--no-input", "learn", "--from-commit", "HEAD", "--rule", "Use dayjs, not moment.", "--yes").
			want(t, "hs learn", 1, "HS020", ".hindsight/lessons cannot be read")
		if got := entriesUnder(t, filepath.Join(tr.root, "docs")); !sameTree(got, docs) {
			t.Errorf("hs learn changed docs/:\n%v", got)
		}
		e2eNoCrash(t, "hs learn")
		e2eLands(t, filepath.Join(lessons, "L-001.md"), filepath.Join(tr.root, "docs", "L-001.md"))
	})
	t.Run("hs sync pull", func(t *testing.T) {
		tr, fc := syncRepo(t)
		t.Setenv("HS_TOKEN", "hs_dev_secret")
		fc.mu.Lock()
		fc.put("L-900", map[string]any{"rule": "Never commit .env", "scope": "repo", "repo": "acme/web", "status": "verified",
			"checks": []any{map[string]any{"file-absent": []any{".env"}}}}, 1, "sam@example.com")
		fc.mu.Unlock()
		lessons := filepath.Join(tr.root, ".hindsight", "lessons")
		if err := os.Rename(lessons, filepath.Join(tr.root, "docs")); err != nil {
			t.Fatal(err)
		}
		symlink(t, "../docs", lessons)
		docs := entriesUnder(t, filepath.Join(tr.root, "docs"))
		hsE2E(t, 10*time.Second, tr.root, "", "--no-input", "sync", "pull").want(t, "hs sync pull", 1, "HS020", ".hindsight/lessons cannot be read")
		if got := entriesUnder(t, filepath.Join(tr.root, "docs")); !sameTree(got, docs) {
			t.Errorf("hs sync pull changed docs/:\n%v", got)
		}
		e2eNoCrash(t, "hs sync pull")
		e2eLands(t, filepath.Join(lessons, "L-900.md"), filepath.Join(tr.root, "docs", "L-900.md"))
	})
}

// Check 5: hs init with .hindsight/.gitignore a link to the repo's .gitignore stops before its first write.
func TestE2EInitStaysInTheRepo(t *testing.T) {
	tr := newTestRepo(t)
	tr.write(".gitignore", "node_modules/\n")
	os.MkdirAll(filepath.Join(tr.root, ".hindsight"), 0o755)
	link := filepath.Join(tr.root, ".hindsight", ".gitignore")
	symlink(t, "../.gitignore", link)
	hsE2E(t, 10*time.Second, tr.root, "", "--no-input", "init", "--yes", "--no-hooks", "--no-import", "--targets", "claude-code").
		want(t, "hs init", 1, "HS020", ".hindsight/.gitignore cannot be read")
	if tr.read(".gitignore") != "node_modules/\n" {
		t.Errorf("hs init changed the repo's .gitignore: %q", tr.read(".gitignore"))
	}
	if _, err := os.Lstat(filepath.Join(tr.root, ".hindsight", "config.toml")); err == nil {
		t.Error("hs init wrote .hindsight/config.toml before it refused")
	}
	e2eNoCrash(t, "hs init")
	e2eLands(t, link, filepath.Join(tr.root, ".gitignore"))
}

// Check 5: allowances.jsonl and events.jsonl as hard links to files outside the repo get no byte
// from a pre-tool-use that opens the allowance log and logs the block.
func TestE2EHardLinkedStateGetsNothing(t *testing.T) {
	tr := newTestRepo(t)
	tr.init("claude-code")
	tr.lesson("L-001", npmLesson)
	outside := filepath.Join(filepath.Dir(tr.root), "outside")
	state := filepath.Join(tr.root, ".hindsight", "state")
	for _, n := range []string{"allowances.jsonl", "events.jsonl"} {
		putFile(t, filepath.Join(outside, n), "outside\n")
		os.Remove(filepath.Join(state, n))
		if err := os.Link(filepath.Join(outside, n), filepath.Join(state, n)); err != nil {
			t.Fatal(err)
		}
	}
	e2eHook(t, 3*time.Second, tr.root, "pre-tool-use", bashTool("npm i left-pad")).want(t, "pre-tool-use of npm i", 2, "L-001")
	for _, n := range []string{"allowances.jsonl", "events.jsonl"} {
		if b, _ := os.ReadFile(filepath.Join(outside, n)); string(b) != "outside\n" {
			t.Errorf("the hard-linked %s got bytes: %q", n, b)
		}
	}
	e2eNoCrash(t, "pre-tool-use")
	// Positive control: a plain append to the state file lands in the linked file.
	before, _ := os.ReadFile(filepath.Join(outside, "events.jsonl"))
	e2eAppend(t, filepath.Join(state, "events.jsonl"))
	if b, _ := os.ReadFile(filepath.Join(outside, "events.jsonl")); string(b) != string(before)+"x\n" {
		t.Errorf("positive control: echo >> events.jsonl did not land in the linked file: %q", b)
	}
}

// Check 5: hs hooks install writes nothing through .claude linked into the git folder or out of the
// repo, nor through .husky/pre-commit linked to the git hook.
func TestE2EHooksInstallStaysInTheRepo(t *testing.T) {
	for _, c := range []struct {
		name, target, text string
		outside            bool // the target is a folder beside the repo
	}{
		{".claude -> .git/info", ".git/info", ".claude/settings.json links into the repo's git folder", false},
		{".claude -> ../outside", "../outside", ".claude/settings.json links outside this repo", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := newTestRepo(t)
			tr.init("claude-code")
			target := filepath.Join(tr.root, c.target)
			os.MkdirAll(target, 0o755)
			before := entriesUnder(t, target)
			symlink(t, c.target, filepath.Join(tr.root, ".claude"))
			hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "install", "claude-code").want(t, "hooks install claude-code", 1, "HS020", c.text)
			if got := entriesUnder(t, target); !sameTree(got, before) {
				t.Errorf("install wrote in %s:\n%v", c.target, got)
			}
			e2eNoCrash(t, "hs hooks install")
			e2eLands(t, filepath.Join(tr.root, ".claude", "settings.json"), filepath.Join(target, "settings.json"))
		})
	}
	t.Run(".husky/pre-commit -> ../.git/hooks/pre-commit", func(t *testing.T) {
		tr := newTestRepo(t)
		tr.init("claude-code")
		hook := filepath.Join(tr.root, ".git", "hooks", "pre-commit")
		writeScript(t, hook, "echo theirs")
		theirs, _ := os.ReadFile(hook)
		os.MkdirAll(filepath.Join(tr.root, ".husky"), 0o755)
		link := filepath.Join(tr.root, ".husky", "pre-commit")
		symlink(t, "../.git/hooks/pre-commit", link)
		hsE2E(t, 3*time.Second, tr.root, "", "--no-input", "hooks", "install", "pre-commit").
			want(t, "hooks install pre-commit", 1, "HS020", ".husky/pre-commit links into the repo's git folder")
		if b, _ := os.ReadFile(hook); !bytes.Equal(b, theirs) {
			t.Errorf("the git hook changed: %q", b)
		}
		e2eNoCrash(t, "hs hooks install")
		e2eLands(t, link, hook)
	})
}

// Check 6, the hook part: while another process holds the allowance log's lock, a command only a
// grant would allow is blocked within 2 s; the hook does not wait for the lock.
func TestE2EAllowanceLogLocked(t *testing.T) {
	tr, _, _ := blockRepo(t)
	holder := lockLogFile(t, filepath.Join(tr.root, ".hindsight", "state", "allowances.jsonl"))
	npm := bashTool("npm i left-pad")
	npm["session_id"] = "s" // the session blockRepo's grant is for
	r := e2eHook(t, 2*time.Second, tr.root, "pre-tool-use", npm)
	r.want(t, "pre-tool-use with the log locked", 2, "L-001")
	e2eNoCrash(t, "pre-tool-use")
	// Positive control: with the lock free, the grant lets the same command through.
	syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
	e2eHook(t, 3*time.Second, tr.root, "pre-tool-use", npm).want(t, "positive control: pre-tool-use with the log free", 0)
}
