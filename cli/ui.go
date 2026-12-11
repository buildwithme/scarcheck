package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Output grammar from design/cli/cli.md section 3: results on stdout, everything else on stderr.

type colorLevel int

const (
	colorNone colorLevel = iota
	color16
	color256
	colorTrue
)

type role struct {
	rgb       [3]int
	c256, c16 int
}

var (
	roleOK       = role{[3]int{0x5f, 0xd4, 0x9a}, 78, 32}
	roleFail     = role{[3]int{0xff, 0x7a, 0x72}, 209, 31}
	roleWarn     = role{[3]int{0xff, 0xc4, 0x4d}, 221, 33}
	roleHint     = role{[3]int{0x8f, 0x89, 0x7e}, 245, 90}
	roleCode     = role{[3]int{0x6f, 0xd6, 0xdd}, 80, 36}
	roleDraft    = role{[3]int{0x8f, 0xb0, 0xff}, 111, 34}
	roleConflict = role{[3]int{0xc4, 0xa1, 0xff}, 183, 35}
)

type UI struct {
	out, err io.Writer
	level    colorLevel
	ascii    bool
	json     bool
	quiet    bool
	verbose  int
	noInput  bool
	ci       bool
	errTTY   bool
	inTTY    bool
	hints    int
	warnings []string
}

func isTTY(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func isCI() bool {
	if v := os.Getenv("CI"); v != "" && v != "0" && v != "false" {
		return true
	}
	for _, k := range []string{"GITHUB_ACTIONS", "GITLAB_CI", "BUILDKITE", "CIRCLECI", "JENKINS_URL", "TF_BUILD"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// detectColor follows the documented order; first match wins.
func detectColor(flag string, stdoutTTY bool) colorLevel {
	switch flag {
	case "always":
		if l := envColor(); l > colorNone {
			return l
		}
		return color256
	case "never":
		return colorNone
	}
	if os.Getenv("NO_COLOR") != "" {
		return colorNone
	}
	if v := os.Getenv("FORCE_COLOR"); v != "" {
		switch v {
		case "0":
			return colorNone
		case "1":
			return color16
		case "2":
			return color256
		default:
			return colorTrue
		}
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		return color256
	}
	if !stdoutTTY || os.Getenv("TERM") == "dumb" {
		return colorNone
	}
	return envColor()
}

func envColor() colorLevel {
	ct := os.Getenv("COLORTERM")
	if ct == "truecolor" || ct == "24bit" || os.Getenv("WT_SESSION") != "" {
		return colorTrue
	}
	if strings.Contains(os.Getenv("TERM"), "256color") {
		return color256
	}
	return color16
}

func asciiOnly() bool {
	if os.Getenv("SCAR_ASCII") == "1" {
		return true
	}
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := os.Getenv(k); v != "" {
			v = strings.ToLower(v)
			return !strings.Contains(v, "utf-8") && !strings.Contains(v, "utf8")
		}
	}
	return false
}

// roles lists every role paint uses: the printers let exactly these color codes through.
var roles = []role{roleOK, roleFail, roleWarn, roleHint, roleCode, roleDraft, roleConflict}

func (u *UI) colorCode(r role) string {
	switch u.level {
	case colorTrue:
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", r.rgb[0], r.rgb[1], r.rgb[2])
	case color256:
		return fmt.Sprintf("\x1b[38;5;%dm", r.c256)
	case color16:
		return fmt.Sprintf("\x1b[%dm", r.c16)
	}
	return ""
}

func (u *UI) paint(r role, s string) string {
	if c := u.colorCode(r); c != "" {
		return c + s + "\x1b[0m"
	}
	return s
}

func (u *UI) bold(s string) string {
	if u.level == colorNone {
		return s
	}
	return "\x1b[1m" + s + "\x1b[0m"
}

func (u *UI) dim(s string) string  { return u.paint(roleHint, s) }
func (u *UI) code(s string) string { return u.paint(roleCode, s) }

var asciiSym = map[string]string{"✓": "ok", "✗": "x", "!": "!", "●": "*", "›": ">", "?": "?", "○": "o", "⇄": "<>", "-": "-"}

// sym returns a colored symbol, or its ASCII fallback padded to the same width as its peers.
func (u *UI) sym(s string) string {
	txt := s
	if u.ascii {
		txt = fmt.Sprintf("%-2s", asciiSym[s])
	}
	switch s {
	case "✓":
		return u.paint(roleOK, txt)
	case "✗":
		return u.paint(roleFail, txt)
	case "!", "●":
		return u.paint(roleWarn, txt)
	case "›":
		return u.paint(roleHint, txt)
	case "?":
		return u.bold(txt)
	case "○":
		return u.paint(roleDraft, txt)
	case "⇄":
		return u.paint(roleConflict, txt)
	}
	return txt
}

func (u *UI) text(s string) string {
	if !u.ascii {
		return s
	}
	return strings.NewReplacer("·", "-", "→", "->", "│", "|", "…", "...").Replace(s)
}

// Out prints a result line to stdout; -q drops it.
func (u *UI) Out(format string, a ...any) {
	if u.json || u.quiet {
		return
	}
	fmt.Fprintln(u.out, u.text(u.net(fmt.Sprintf(format, a...), true)))
}

// Result prints what the command was asked for (repeats found, a listing, a dry run); -q keeps it.
func (u *UI) Result(format string, a ...any) {
	if u.json {
		return
	}
	fmt.Fprintln(u.out, u.text(u.net(fmt.Sprintf(format, a...), true)))
}

// Line prints a status line on stderr (suppressed under --json and -q).
func (u *UI) Line(format string, a ...any) {
	if u.json || u.quiet {
		return
	}
	fmt.Fprintln(u.err, u.text(u.net(fmt.Sprintf(format, a...), true)))
}

// Hint prints a › line; at most two per output.
func (u *UI) Hint(format string, a ...any) {
	if u.hints >= 2 {
		return
	}
	u.hints++
	u.Line("%s %s", u.sym("›"), u.net(fmt.Sprintf(format, a...), false))
}

// Text a repo chose is escaped once, where the message or line is built, with one of two
// helpers. An error value keeps the raw text (git's stderr too) until a message is built from it.
// Under that, every printer (Out, Result, Line, Hint, Warn, PrintError and the --json messages)
// runs net, which only catches what a builder missed.

// net writes each control, hidden or blank character still raw in s as the escape visible uses.
// It keeps a tab, the color codes paint and bold write, and with lines a newline (a block scar
// writes on several lines). It never touches a backslash, so escaped text, which holds none of
// these characters, prints unchanged and nothing is escaped twice.
func (u *UI) net(s string, lines bool) string {
	if lines {
		ls := strings.Split(s, "\n")
		for i, l := range ls {
			ls[i] = u.net(l, false)
		}
		return strings.Join(ls, "\n")
	}
	var b strings.Builder
	for {
		i := strings.IndexByte(s, 0x1b)
		if i < 0 {
			b.WriteString(visibleSource(s))
			return b.String()
		}
		b.WriteString(visibleSource(s[:i]))
		if n := u.ownColor(s[i:]); n > 0 {
			b.WriteString(s[i : i+n])
			s = s[i+n:]
		} else {
			b.WriteString(`\x1b`)
			s = s[i+1:]
		}
	}
}

// ownColor is the length of the color code paint or bold writes at the start of s, or 0.
func (u *UI) ownColor(s string) int {
	if u.level == colorNone {
		return 0
	}
	if strings.HasPrefix(s, "\x1b[0m") || strings.HasPrefix(s, "\x1b[1m") {
		return len("\x1b[0m")
	}
	for _, r := range roles {
		if c := u.colorCode(r); strings.HasPrefix(s, c) {
			return len(c)
		}
	}
	return 0
}

// visible shows a name or path a repo chose (a file, ref, folder or branch name, a link target,
// a config value, git's stderr) with each control or hidden character written as an escape: \n,
// \r, \t, \x1b for C0, DEL and C1, \u200b for format and other hidden or blank characters
// (hiddenRune, blankRune), \xff for a byte that is not UTF-8, and \\ for a backslash, so a typed
// "\u200b" is not taken for the character. So it cannot drive the terminal or start a line, and
// no character goes missing. Apply it once: a second pass doubles each backslash.
func visible(s string) string { return escapeHidden(s, false, true) }

// visibleSource is visible for code-like text (a source line, a check pattern or command, a
// guard's Instead, a rule or other lesson text): a tab stays a tab and a backslash stays one, so
// a pattern or command shows as written.
func visibleSource(s string) string { return escapeHidden(s, true, false) }

// blankRune: characters a terminal draws as nothing that hiddenRune
// lets through: Hangul fillers, the Braille blank, Mongolian variation selectors and the other
// default-ignorable code points.
func blankRune(r rune) bool {
	return r == 0x2800 || r >= 0x180b && r <= 0x180f || unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
}

func escapeHidden(s string, tabs, backslash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\\' && backslash:
			b.WriteString(`\\`)
		case r == '\t' && tabs:
			b.WriteByte('\t')
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r >= 0x7f && r < 0xa0:
			fmt.Fprintf(&b, `\x%02x`, r)
		case (hiddenRune(r) || blankRune(r)) && r > 0xffff:
			fmt.Fprintf(&b, `\U%08x`, r)
		case hiddenRune(r) || blankRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// Warn prints a ! line on stderr; -q keeps it (only --json drops it, which lists warnings).
// Repo text in headline and why is escaped where they are built.
func (u *UI) Warn(headline, why string) {
	headline = u.net(headline, false)
	u.warnings = append(u.warnings, headline)
	if u.json {
		return
	}
	fmt.Fprintln(u.err, u.text(u.sym("!")+" "+headline))
	if why != "" {
		fmt.Fprintln(u.err, u.text("  "+u.net(why, true)))
	}
}

// HSError is the three-part error from section 3 plus its code and exit status.
type HSError struct {
	Code    string
	Exit    int
	Message string
	Why     string
	Fix     []string
	Note    string // printed before the code on the reference line
}

func (e *HSError) Error() string { return e.Message }

func (u *UI) PrintError(e *HSError) {
	if u.json {
		return
	}
	// Only Why may hold more than one line. Repo text in any part is escaped where the error is
	// built, so it cannot add a line.
	w := u.err
	fmt.Fprintln(w, u.text(u.sym("✗")+" "+u.bold(u.net(e.Message, false))))
	for _, l := range strings.Split(u.net(e.Why, true), "\n") {
		if l != "" {
			fmt.Fprintln(w, u.text("  "+l))
		}
	}
	for _, f := range e.Fix {
		fmt.Fprintln(w, u.text(u.sym("›")+" "+u.net(f, false)))
	}
	if e.Code == "" {
		return
	}
	ref := fmt.Sprintf("%s · exit %d", e.Code, e.Exit)
	if e.Note != "" {
		ref = u.net(e.Note, false) + " · " + ref
	}
	fmt.Fprintln(w, u.text("  "+u.dim(ref)))
}

type envelope struct {
	Schema   string   `json:"schema"`
	Command  string   `json:"command"`
	OK       bool     `json:"ok"`
	ExitCode int      `json:"exit_code"`
	Data     any      `json:"data"`
	Warnings []string `json:"warnings"`
	Error    *jsonErr `json:"error"`
}

type jsonErr struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Why     string   `json:"why"`
	Fix     []string `json:"fix"`
	Docs    string   `json:"docs"`
}

func (u *UI) PrintJSON(command string, exit int, data any, e *HSError) {
	env := envelope{Schema: "scarcheck/v1", Command: command, OK: exit == 0, ExitCode: exit, Data: data, Warnings: u.warnings}
	if env.Warnings == nil {
		env.Warnings = []string{}
	}
	if e != nil {
		fix := []string{}
		for _, f := range e.Fix {
			fix = append(fix, u.net(f, false))
		}
		env.Error = &jsonErr{Code: e.Code, Message: u.net(e.Message, false), Why: u.net(e.Why, true), Fix: fix, Docs: "https://github.com/optimumtechfusion/scarcheck/blob/main/design/cli/cli.md#10-error-catalogue"}
	}
	b, _ := json.MarshalIndent(env, "", "  ")
	fmt.Fprintln(u.out, string(b))
}

// Spinner shows braille frames on stderr after 150 ms, only on an interactive, non-CI terminal.
func (u *UI) Spinner(msg string) (stop func()) {
	if u.json || u.quiet || u.ci || !u.errTTY || os.Getenv("TERM") == "dumb" {
		return func() {}
	}
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	if u.ascii {
		frames = []string{"-", "\\", "|", "/"}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-done:
			return
		case <-time.After(150 * time.Millisecond):
		}
		fmt.Fprint(u.err, "\x1b[?25l")
		t := time.NewTicker(80 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			fmt.Fprintf(u.err, "\r%s %s", u.paint(roleWarn, frames[i%len(frames)]), msg)
			select {
			case <-done:
				fmt.Fprint(u.err, "\r\x1b[2K\x1b[?25h")
				return
			case <-t.C:
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done); wg.Wait() }) }
}

// Ask prompts on stderr for [Y/n]. Callers must check u.interactive() first.
func (u *UI) Ask(q string) bool {
	fmt.Fprint(u.err, u.text(u.sym("?")+" "+q+" [Y/n] "))
	var ans string
	fmt.Fscanln(os.Stdin, &ans)
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "" || ans == "y" || ans == "yes"
}

func (u *UI) interactive() bool { return !u.noInput && !u.json && u.inTTY && u.errTTY }

// trustTTY, when a test sets it, stands in for /dev/tty: the terminal, its foreground process
// group, and ok false for no terminal. A test build that leaves it nil has no terminal.
var trustTTY func() (tty io.ReadWriter, foreground int, ok bool)

// askTrust asks the person at the terminal "Trust this command on this machine? <command> [y/N]"
// and is true only on a yes (section 10 of docs/specs/workspace.md). The question goes to
// /dev/tty, opened with O_NOCTTY, and only while its foreground process group (tcgetpgrp) is scar's
// own, so a background or piped scar never asks. Callers rule out --yes, --no-input and an agent
// shell first.
func (u *UI) askTrust(command string) bool {
	var tty io.ReadWriter
	foreground, ok := 0, false
	switch {
	case trustTTY != nil:
		tty, foreground, ok = trustTTY()
	case scartestBuild:
		return false
	default:
		f, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NOCTTY, 0)
		if err != nil {
			return false
		}
		defer f.Close()
		pg, err := tcgetpgrp(f.Fd())
		tty, foreground, ok = f, pg, err == nil
	}
	if !ok || foreground != syscall.Getpgrp() {
		return false
	}
	fmt.Fprint(tty, u.text(u.sym("?")+" Trust this command on this machine? "+visibleSource(command)+" [y/N] "))
	ans, _ := bufio.NewReader(io.LimitReader(tty, 256)).ReadString('\n')
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes"
}

func needInput(flag string) *HSError {
	return &HSError{Code: "SC070", Exit: 2, Message: "This needs an interactive terminal",
		Why: "A question needed an answer, but input is off (a pipe, CI or --no-input).",
		Fix: []string{"Pass the answer as a flag: " + flag}}
}

func thousands(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return s
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%s %s", thousands(n), many)
}

func ms(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// ago renders relative time under 7 days, then a date (copy style rule 9).
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return plural(int(d.Hours()/24), "day ago", "days ago")
	}
	return t.Local().Format("Jan 2")
}
