package main

import (
	"bufio"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Transcripts are read locally, from where the agent wrote them. Nothing here touches the network.

type Turn struct {
	N    int // 1-based count of human messages in the session
	Text string
	At   time.Time
}

type ToolCall struct {
	Command   string
	At        time.Time
	AfterTurn int // the human turn this call followed
}

type transcriptChunk struct {
	turns  []Turn
	calls  []ToolCall
	offset int64 // where the next read starts
}

// parseTranscript reads a Claude Code or Codex JSONL transcript from offset.
// turnsSoFar continues the turn count from earlier reads.
func parseTranscript(path string, offset int64, turnsSoFar int) (transcriptChunk, error) {
	ch := transcriptChunk{offset: offset}
	f, err := openOutside(path)
	if err != nil {
		return ch, err
	}
	defer f.Close()
	if s, ok := f.(io.Seeker); ok {
		_, err = s.Seek(offset, io.SeekStart)
	} else {
		_, err = io.CopyN(io.Discard, f, offset)
	}
	if err != nil {
		return ch, err
	}
	rd := bufio.NewReaderSize(f, 256*1024)
	var codexEvents, codexItems []Turn
	n := turnsSoFar
	for {
		line, size, err := transcriptLine(rd, f)
		if err != nil {
			break // a partial last line is read again next time
		}
		ch.offset += size
		var raw map[string]json.RawMessage
		if json.Unmarshal(line, &raw) != nil {
			continue
		}
		at := parseTime(raw["timestamp"])
		if p, ok := raw["payload"]; ok {
			// Codex rollout line.
			text, kind, cmd := codexLine(str(raw["type"]), p)
			switch kind {
			case "event":
				codexEvents = append(codexEvents, Turn{Text: text, At: at})
			case "item":
				codexItems = append(codexItems, Turn{Text: text, At: at})
			case "call":
				ch.calls = append(ch.calls, ToolCall{Command: cmd, At: at})
			}
			continue
		}
		// Claude Code line.
		if b := str(raw["isSidechain"]); b == "true" {
			continue
		}
		if str(raw["isMeta"]) == "true" {
			continue
		}
		var msg struct {
			Content json.RawMessage `json:"content"`
		}
		json.Unmarshal(raw["message"], &msg)
		switch str(raw["type"]) {
		case "user":
			if text, ok := claudeHumanText(msg.Content); ok {
				n++
				ch.turns = append(ch.turns, Turn{N: n, Text: text, At: at})
			}
		case "assistant":
			for _, c := range claudeBash(msg.Content) {
				ch.calls = append(ch.calls, ToolCall{Command: c, At: at, AfterTurn: n})
			}
		}
	}
	// Codex writes the human message twice (an event and a response item); prefer events.
	codex := codexEvents
	if len(codex) == 0 {
		codex = codexItems
	}
	if len(codex) > 0 {
		for _, t := range codex {
			n++
			t.N = n
			ch.turns = append(ch.turns, t)
		}
		// Calls follow the latest turn before them, by time.
		for i := range ch.calls {
			for _, t := range ch.turns {
				if !t.At.After(ch.calls[i].At) {
					ch.calls[i].AfterTurn = t.N
				}
			}
		}
	}
	return ch, nil
}

// maxTranscriptLine: the agent writes the transcript, so a line is held only up to 16 MB, as readJSONL does.
const maxTranscriptLine = 16 << 20

// transcriptLine is the next whole line of rd, which reads f, its newline included, and its
// length. A line past maxTranscriptLine is read to its newline without being held and comes back
// as nil, so the offset moves past it and the next stop goes on after it. openOutside's reader
// ends the read inside such a line; a seek starts it again there.
func transcriptLine(rd *bufio.Reader, f io.Reader) ([]byte, int64, error) {
	var line []byte
	var n, since int64 // since: bytes read since the reader last started
	for {
		frag, err := rd.ReadSlice('\n')
		n += int64(len(frag))
		since += int64(len(frag))
		if n <= maxTranscriptLine {
			line = append(line, frag...)
		} else {
			line = nil
		}
		if s, ok := f.(io.Seeker); ok && err == io.EOF && n > maxTranscriptLine && since > 0 {
			if _, err := s.Seek(0, io.SeekCurrent); err == nil {
				rd.Reset(f)
				since = 0
				continue
			}
		}
		if err != bufio.ErrBufferFull {
			return line, n, err
		}
	}
}

func str(m json.RawMessage) string {
	var s string
	if json.Unmarshal(m, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(m))
}

func parseTime(m json.RawMessage) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, str(m))
	return t
}

func injected(s string) bool {
	s = strings.TrimSpace(s)
	return s == "" || strings.HasPrefix(s, "<") || strings.HasPrefix(s, "# AGENTS.md")
}

// claudeHumanText returns typed text; tool results and injected blocks are not human.
func claudeHumanText(content json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, !injected(s)
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &items) != nil {
		return "", false
	}
	var parts []string
	for _, it := range items {
		if it.Type == "tool_result" {
			return "", false
		}
		if it.Type == "text" && !injected(it.Text) {
			parts = append(parts, it.Text)
		}
	}
	return strings.Join(parts, "\n"), len(parts) > 0
}

func claudeBash(content json.RawMessage) []string {
	var items []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Input struct {
			Command string `json:"command"`
		} `json:"input"`
	}
	if json.Unmarshal(content, &items) != nil {
		return nil
	}
	var out []string
	for _, it := range items {
		if it.Type == "tool_use" && it.Name == "Bash" && it.Input.Command != "" {
			out = append(out, it.Input.Command)
		}
	}
	return out
}

// codexLine classifies one rollout line. Codex says this format is not stable, so every field is optional.
func codexLine(typ string, payload json.RawMessage) (text, kind, cmd string) {
	var p struct {
		Type      string          `json:"type"`
		Message   string          `json:"message"`
		Role      string          `json:"role"`
		Name      string          `json:"name"`
		Arguments string          `json:"arguments"`
		Content   json.RawMessage `json:"content"`
		Action    struct {
			Command []string `json:"command"`
		} `json:"action"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return "", "", ""
	}
	switch {
	case typ == "event_msg" && p.Type == "user_message":
		if !injected(p.Message) {
			return p.Message, "event", ""
		}
	case typ == "response_item" && p.Type == "message" && p.Role == "user":
		var items []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		json.Unmarshal(p.Content, &items)
		var parts []string
		for _, it := range items {
			if (it.Type == "input_text" || it.Type == "text") && !injected(it.Text) {
				parts = append(parts, it.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n"), "item", ""
		}
	case typ == "response_item" && p.Type == "function_call":
		if c := codexArgsCommand(p.Arguments); c != "" {
			return "", "call", c
		}
	case typ == "response_item" && p.Type == "local_shell_call":
		if c := shellArgv(p.Action.Command); c != "" {
			return "", "call", c
		}
	}
	return "", "", ""
}

func codexArgsCommand(args string) string {
	var a struct {
		Command json.RawMessage `json:"command"`
		Cmd     json.RawMessage `json:"cmd"`
	}
	if json.Unmarshal([]byte(args), &a) != nil {
		return ""
	}
	for _, raw := range []json.RawMessage{a.Command, a.Cmd} {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
		var argv []string
		if json.Unmarshal(raw, &argv) == nil {
			if c := shellArgv(argv); c != "" {
				return c
			}
		}
	}
	return ""
}

// shellArgv turns ["bash","-lc","npm i"] into "npm i".
func shellArgv(argv []string) string {
	if len(argv) >= 3 && (argv[1] == "-lc" || argv[1] == "-c") {
		return argv[len(argv)-1]
	}
	return strings.Join(argv, " ")
}

// --- correction classifier ---

var (
	negRe   = regexp.MustCompile(`(?i)^\s*(no|nope|wrong|stop)\b|\b(don'?t|do not|never|stop|not|wrong|told you|instead|shouldn'?t|should not|isn'?t|didn'?t)\b`)
	instrRe = regexp.MustCompile(`(?i)\b(use|uses|using|run|never|don'?t|do not|always|stop|remove|revert|instead|should|must|need|keep|put)\b`)
)

// isCorrection is a local, deterministic test for "negation plus instruction".
// shortcut: keyword rules in English; upgrade to a small local model if precision on real sessions is poor.
func isCorrection(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > 600 || injected(t) {
		return false
	}
	return negRe.MatchString(t) && instrRe.MatchString(t)
}

// --- candidates: .scarcheck/state/candidates.jsonl, local only ---

type Candidate struct {
	ID        string    `json:"id"` // <session id>-<turn>
	Agent     string    `json:"agent,omitempty"`
	Session   string    `json:"session,omitempty"`
	Turn      int       `json:"turn,omitempty"`
	Text      string    `json:"text,omitempty"`
	At        time.Time `json:"at,omitempty"`
	Bad       string    `json:"bad_command,omitempty"`  // the last command before the correction
	Good      string    `json:"good_command,omitempty"` // the first command after it
	Dismissed bool      `json:"dismissed,omitempty"`
	Tree      string    `json:"tree,omitempty"` // the worktree id of the work tree the session ran in; "" for the main checkout
}

// shortSession is for display only; ids and evidence keep the full session id.
func shortSession(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// secretRes match obvious secrets in captured commands and prompts. Candidates and lesson
// text keep the match's label and drop the value, so a token never lands in a lesson file.
// shortcut: a fixed list of common shapes; upgrade to an entropy check if real secrets slip through.
var secretRes = []*regexp.Regexp{
	regexp.MustCompile(`\b([A-Za-z0-9_]*(?i:token|secret|passw(?:or)?d|pwd|api_?key|access_?key|private_?key|auth|credential)[A-Za-z0-9_]*=)("[^"]*"|'[^']*'|\S+)`),
	regexp.MustCompile(`(?i)(--(?:token|password|passwd|secret|api-key|auth)[= ])("[^"]*"|'[^']*'|\S+)`),
	regexp.MustCompile(`(?i)(\bBearer\s+)(\S+)`),
	regexp.MustCompile(`(://[^/\s:@]+:)([^@\s/]+)(@)`),
	regexp.MustCompile(`()\b(sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|glpat-[A-Za-z0-9_-]{20,})`),
}

func redact(s string) string {
	for _, re := range secretRes {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			g := re.FindStringSubmatch(m)
			out := g[1] + "***"
			if len(g) > 3 {
				out += g[3]
			}
			return out
		})
	}
	return s
}

// loadCandidates merges the append-only log: later records fill in or override earlier ones.
func (r *Repo) loadCandidates() []*Candidate {
	byID := map[string]*Candidate{}
	var order []string
	readJSONL(r, ".scarcheck/state/candidates.jsonl", func(c Candidate) {
		cur, ok := byID[c.ID]
		if !ok {
			cc := c
			byID[c.ID] = &cc
			order = append(order, c.ID)
			return
		}
		if c.Good != "" && cur.Good == "" {
			cur.Good = c.Good
		}
		if c.Dismissed {
			cur.Dismissed = true
		}
	})
	out := make([]*Candidate, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out
}

// recordCandidates finds corrections in a chunk and appends new candidates, each with tree, the
// work tree the session ran in (Candidate.Tree).
func (r *Repo) recordCandidates(agent, session, tree string, ch transcriptChunk, known map[string]bool, prevCmd string) []*Candidate {
	var added []*Candidate
	ci := 0
	for _, t := range ch.turns {
		for ci < len(ch.calls) && ch.calls[ci].AfterTurn < t.N {
			prevCmd = ch.calls[ci].Command
			ci++
		}
		if t.N == 1 || !isCorrection(t.Text) {
			continue // the first prompt is a request, not a correction
		}
		c := &Candidate{ID: session + "-" + strconv.Itoa(t.N), Agent: agent, Session: session, Turn: t.N,
			Text: redact(strings.TrimSpace(t.Text)), At: t.At, Bad: redact(prevCmd), Tree: tree}
		for _, call := range ch.calls {
			if call.AfterTurn == t.N {
				c.Good = redact(call.Command)
				break
			}
		}
		if known[c.ID] {
			continue
		}
		known[c.ID] = true
		appendJSONL(r, ".scarcheck/state/candidates.jsonl", c)
		added = append(added, c)
	}
	return added
}
