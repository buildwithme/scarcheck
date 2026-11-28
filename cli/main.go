// Command hs is the Hindsight CLI: lessons, not memories, for AI coding agents.
// Spec: design/cli/cli.md. Everything runs locally; only login, logout, whoami and sync
// use the network (package cloud), and only when you run them.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"
)

type Global struct {
	ui      *UI
	dir     string
	verbose bool
}

type command func(g *Global, args []string) (any, *HSError)

var commands = map[string]command{
	"init": cmdInit, "learn": cmdLearn, "check": cmdCheck, "compile": cmdCompile,
	"lessons": cmdLessons, "hooks": cmdHooks, "hook": cmdHook,
	"login": cmdLogin, "logout": cmdLogout, "whoami": cmdWhoami, "sync": cmdSync, "status": cmdStatus, "doctor": cmdDoctor,
}

var later = []string{"review", "config", "upgrade"}

// mainRun: main started this run, so this is the hs process itself. Only there the hook timer
// may end an hs hook run (cmdHook); a test that calls run never starts it.
var mainRun bool

func main() {
	mainRun = true
	code := run(os.Args[1:], os.Stdout, os.Stderr)
	afterCancel()
	os.Exit(code)
}

// afterCancel blocks once a signal cancelled the run: only the signal handler ends hs then, with 130.
func afterCancel() {
	if cancelled() {
		select {}
	}
}

func run(args []string, stdout, stderr io.Writer) (exit int) {
	resetNetwork()
	takeMemoryHit() // a test's earlier command in this process must not end this one
	hookCall := false
	defer func() {
		if hookCall && exit != 2 {
			exit = 0 // to an agent, any exit but 0 and 2 is an error; hooks fail open
		}
	}()
	u := &UI{out: stdout, err: stderr, ascii: asciiOnly(), noInput: isCI(), ci: isCI(),
		errTTY: isTTY(os.Stderr), inTTY: isTTY(os.Stdin)}
	g := &Global{ui: u, dir: "."}
	colorFlag := "auto"
	var rest []string
	// Global flags may come before or after the command.
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			rest = append(rest, args[i:]...)
			i = len(args)
		case a == "-C" || a == "--color":
			if i+1 >= len(args) {
				return finish(u, "", nil, usageErr(a+" needs a value", "hs --help"))
			}
			if a == "-C" {
				g.dir = args[i+1]
			} else {
				colorFlag = args[i+1]
			}
			i++
		case strings.HasPrefix(a, "--color="):
			colorFlag = strings.TrimPrefix(a, "--color=")
		case a == "--json":
			u.json = true
		case a == "--no-input":
			u.noInput = true
		case a == "--offline":
			offline = true // only login, logout, whoami and sync would use the network
		case a == "-q" || a == "--quiet":
			u.quiet = true
		case a == "-v" || a == "--verbose":
			u.verbose++
		case a == "-vv":
			u.verbose += 2
		case a == "-V" || a == "--version":
			fmt.Fprintf(stdout, "hindsight %s\n", version)
			return 0
		default:
			rest = append(rest, a)
		}
	}
	if colorFlag != "auto" && colorFlag != "always" && colorFlag != "never" {
		return finish(u, "", nil, usageErr("Unknown --color value "+visible(colorFlag), "--color takes auto, always or never"))
	}
	u.level = detectColor(colorFlag, isTTY(os.Stdout) && stdout == io.Writer(os.Stdout))
	g.verbose = u.verbose > 0
	if abs, err := filepath.Abs(g.dir); err == nil {
		g.dir = abs
	}

	help := len(rest) == 0
	var name string
	var cmdArgs []string
	for _, a := range rest {
		if a == "-h" || a == "--help" {
			help = true
		} else if name == "" && !strings.HasPrefix(a, "-") {
			name = a
		} else {
			cmdArgs = append(cmdArgs, a)
		}
	}
	hookCall = name == "hook"
	setHookRun(hookCall) // git is looked up only when a hook needs it, with this clock paused (gitBinary)
	defer setHookRun(false)
	if !hookCall {
		typedLine, typedWarn = withoutDirFlag(args), u.Warn
	}
	defer func() { typedLine, typedWarn = nil, nil }()
	if name == "version" {
		fmt.Fprintf(stdout, "hindsight %s\n", version)
		return 0
	}
	if name == "help" {
		help, name = true, ""
		if len(cmdArgs) > 0 {
			name, cmdArgs = cmdArgs[0], cmdArgs[1:]
		}
	}
	if help {
		key := name
		if key == "" {
			key = "root"
		}
		if t, ok := helpTexts[key]; ok {
			fmt.Fprint(stdout, strings.ReplaceAll(t, "%VERSION%", version))
			return 0
		}
	}
	cmd, ok := commands[name]
	if !ok {
		for _, l := range later {
			if l == name {
				return finish(u, name, nil, notBuilt("hs "+name))
			}
		}
		names := append([]string{}, later...)
		for n := range commands {
			if n != "hook" {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		return finish(u, visible(name), nil, usageErr("Unknown command "+visible(name), closest(name, names), "Every command: hs --help"))
	}

	defer func() {
		if p := recover(); p != nil {
			exit = finish(u, name, nil, crash(name, fmt.Sprint(p), debug.Stack()))
		}
	}()
	stopSig := handleInterrupt(u, hookCall)
	defer stopSig()
	gitCancelKill.Store(false) // a test's earlier command in this process must not hold this one up
	sigs := watchSignals()
	defer signal.Stop(sigs)
	refusedWarn = nil // a hook's output belongs to the agent that runs it
	if !hookCall {
		refusedWarn = warnOnce(u)
	}
	defer func() { refusedWarn = nil }()
	data, herr := cmd(g, cmdArgs)
	if len(sigs) > 0 || gitCancelKill.Load() {
		awaitHandler() // the terminal's Ctrl-C can kill git, and fail the command, before the handler sets the flag
	}
	afterCancel() // an error a cancel caused is never printed
	if merr := takeMemoryHit(); merr != nil {
		// The memory guard killed git: the command ends with that error, whatever its code did
		// with it. A hook run fails open, as on any git error.
		if name == "hook" {
			return 0
		}
		return finish(u, name, nil, merr)
	}
	if name == "hook" {
		// Hooks own their stdout and exit code; nothing else is printed.
		if herr != nil {
			return herr.Exit
		}
		return 0
	}
	return finish(u, name, data, herr)
}

// withoutDirFlag is the typed args without a typed -C and its value, which run reads as the
// global flag anywhere before --: the line a Fix repeats with -C <repo> in its place. Never nil.
func withoutDirFlag(args []string) []string {
	out := []string{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--":
			return append(out, args[i:]...)
		case "-C":
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// warnOnce is a typed command's refusedWarn: one warning per refused file, however often it is read.
// For a link the layer does not follow, rel is the link itself, maybe a folder above the file read.
func warnOnce(u *UI) func(rel, reason string) {
	warned := map[string]bool{}
	return func(rel, reason string) {
		if !warned[rel] {
			warned[rel] = true
			fix := "Hindsight read it as missing. Delete it or make it a regular file inside the repo."
			if reason == reasonHSLink || reason == reasonLink {
				fix = "Hindsight read it as missing. Delete the link, then run this again."
			}
			u.Warn(visible(rel)+" was not read: it "+visible(reason), fix)
		}
	}
}

func finish(u *UI, name string, data any, herr *HSError) int {
	exit := 0
	if herr != nil {
		exit = herr.Exit
	}
	if u.json {
		if herr != nil && herr.Message == "" {
			herr = nil // a failing result (exit 1) that is not an error
		}
		u.PrintJSON(name, exit, data, herr)
	} else if herr != nil && herr.Message != "" {
		u.PrintError(herr)
	}
	return exit
}

// --- flags ---

type flags struct {
	vals map[string][]string
	pos  []string
}

func (f *flags) has(n string) bool { _, ok := f.vals[n]; return ok }
func (f *flags) str(n, def string) string {
	if v := f.vals[n]; len(v) > 0 && v[len(v)-1] != "" {
		return v[len(v)-1]
	}
	return def
}
func (f *flags) list(n string) []string {
	var out []string
	for _, v := range f.vals[n] {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parseFlags reads --name, --name value and --name=value anywhere in args.
// spec maps each known flag to whether it takes a value. -y is --yes.
func parseFlags(args []string, spec map[string]bool) (*flags, *HSError) {
	f := &flags{vals: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			f.pos = append(f.pos, args[i+1:]...)
			break
		}
		if a == "-y" {
			a = "--yes"
		}
		if !strings.HasPrefix(a, "--") || a == "--" {
			f.pos = append(f.pos, a)
			continue
		}
		name, val, hasVal := strings.Cut(a[2:], "=")
		takes, known := spec[name]
		if !known {
			var names []string
			for n := range spec {
				names = append(names, "--"+n)
			}
			sort.Strings(names)
			return nil, usageErr("Unknown flag --"+visible(name), closest("--"+name, names))
		}
		switch {
		case takes && !hasVal:
			if i+1 >= len(args) {
				return nil, usageErr("--"+name+" needs a value", "")
			}
			val = args[i+1]
			i++
		case !takes && hasVal:
			return nil, usageErr("--"+name+" takes no value", "")
		}
		f.vals[name] = append(f.vals[name], val)
	}
	return f, nil
}

// --- errors ---

func usageErr(msg string, fix ...string) *HSError {
	var fx []string
	for _, s := range fix {
		if s != "" {
			fx = append(fx, s)
		}
	}
	return &HSError{Code: "HS001", Exit: 2, Message: msg, Fix: fx}
}

func notBuilt(what string) *HSError {
	return &HSError{Code: "HS001", Exit: 2, Message: what + " is not built yet",
		Why: "This version (" + version + ") ships init, learn, check, compile, lessons, hooks, status, doctor, login, logout, whoami and sync.",
		Fix: []string{"See what works: hs --help"}}
}

func internalErr(err error) *HSError {
	var herr *HSError
	if errors.As(err, &herr) && herr.Code != "" {
		return herr // the git runner's own errors (no usable git, a repo it does not read) are not crashes
	}
	return crash("", err.Error(), debug.Stack())
}

// crash writes a local report, 0600 in the cache folder (0700) of the home of the user record, and
// returns HS099. Nothing is sent. With no known home it writes none. After a memory stop it writes
// nothing and returns the memory error, which is what ended the command.
func crash(where, msg string, stack []byte) *HSError {
	if memoryStopped() != nil {
		return memoryErr()
	}
	name := "crash-" + time.Now().Format("2006-01-02T150405") + ".txt"
	report := fmt.Sprintf("hindsight %s\ncommand: %s\nerror: %s\n\n%s", version, where, msg, stack)
	why := visible(msg)
	if where != "" {
		why = where + ": " + why
	}
	if p, ok := homePath(homeCache, name); ok && writeHome(homeCache, name, []byte(report), 0o600) == nil {
		why += "\nA report is at " + tilde(p) + ". Nothing was sent."
	}
	return &HSError{Code: "HS099", Exit: 10, Message: "Something broke inside hs. This is a bug, not something you did.",
		Why: why, Fix: []string{"Attach it to an issue: github.com/hindsight-dev/hindsight/issues/new"}}
}

// closest returns "Did you mean X?" for a near match, else "".
func closest(s string, cands []string) string {
	best, bestD := "", 3
	for _, c := range cands {
		if d := editDistance(s, c); d < bestD || (d == bestD && best == "" && strings.HasPrefix(c, s)) {
			best, bestD = c, d
		}
	}
	if best == "" {
		return ""
	}
	return "Did you mean " + best + "?"
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// --- Signals ---

// pipeSink keeps SIGPIPE caught once a cancel began; never stopped and never read, since a caught SIGPIPE only needs a taker.
var pipeSink = make(chan os.Signal, 1)

// handleInterrupt cancels on SIGINT, SIGTERM, SIGHUP, SIGQUIT and SIGPIPE: commands' groups killed, fills removed, exit 130.
func handleInterrupt(u *UI, hook bool) func() {
	ch := make(chan os.Signal, 2)
	// Twice: quit at once. Its own channel, since stopSig stops and closes ch once run returns; registered now, so no signal falls between the two.
	again := make(chan os.Signal, 2)
	var sigs, twice []os.Signal
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE} {
		if !signal.Ignored(s) { // under nohup SIGHUP stays ignored, which Notify would undo
			sigs = append(sigs, s)
			if s != syscall.SIGPIPE {
				twice = append(twice, s)
			}
		}
	}
	notifyCancel(ch, sigs) // with SIGPIPE caught, a write to a closed pipe returns EPIPE instead of killing hs past its cleanup
	notifyCancel(again, twice)
	idle := make(chan struct{})
	go func() {
		first := waitCancel(ch, true)
		if first == nil {
			close(idle)
			return
		}
		// From here hs's own writes to a closed pipe, the cancel line too, return EPIPE even once stopSig has stopped ch.
		// Not Ignore, which drops the catch a moment before it ignores, so a write then dies of SIGPIPE.
		// Notify waits for the signal relay's pass, so again already holds its copy of the first signal: take it out.
		signal.Notify(pipeSink, syscall.SIGPIPE)
		if first != syscall.SIGPIPE {
			select {
			case <-again:
			default:
			}
		}
		go func() {
			if waitCancel(again, false) != nil {
				killGroups()
				os.Exit(130)
			}
		}()
		writeMu.Lock() // let a write in flight finish; no further write starts
		dones, wait := cancelAll()
		wait()
		for _, fn := range dones {
			fn()
		}
		if hook {
			os.Exit(130) // a hook's output belongs to the agent that runs it
		}
		if u.errTTY {
			fmt.Fprint(u.err, "\r\x1b[2K\x1b[?25h") // clear a spinner line and show the cursor it hid
		}
		if wrote == 0 {
			fmt.Fprintln(u.err, "Cancelled. Nothing was written.")
		} else {
			fmt.Fprintf(u.err, "Cancelled after %s. Run the command again to finish.\n", plural(wrote, "file was written", "files were written"))
		}
		os.Exit(130)
	}()
	// Stop hands every signal raised so far to ch; waiting for the handler to read them all means a cancel that hs's own last output raised still ends hs with 130.
	return func() { signal.Stop(ch); close(ch); <-idle; signal.Stop(again) }
}

// notifyCancel relays sigs to ch; with none it relays nothing, where Notify would relay every signal.
func notifyCancel(ch chan<- os.Signal, sigs []os.Signal) {
	if len(sigs) > 0 {
		signal.Notify(ch, sigs...)
	}
}

// waitCancel waits for a signal that cancels and returns it, nil once ch is closed. A SIGPIPE cancels only with pipe set and hs's own output broken: on Linux a git that died under the batch reader raises it too.
func waitCancel(ch <-chan os.Signal, pipe bool) os.Signal {
	for s := range ch {
		if s != syscall.SIGPIPE || pipe && stdioBroken() {
			return s
		}
	}
	return nil
}
