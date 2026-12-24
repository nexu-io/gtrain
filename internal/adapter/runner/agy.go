package runner

// agy sessions: the Antigravity CLI driven over the Agent Client Protocol
// (`agy acp`, newline-delimited JSON-RPC 2.0 on stdio).
//
// agy runs its own tools (no fs or terminal capability is offered to it).
// It starts in a data directory of its own whose settings make it ask
// before every tool call (toolPermission "strict"), so a read-only session
// can allow reads, searches and an allow-list of read-only commands and
// deny everything else; a writable session allows every call. The report
// is the agent's last message.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nexu-io/gtrain/internal/proc"
)

// AgyAppDataDir is the agy data directory of gtrain sessions, under
// ~/.gemini. Keeping it apart from the user's leaves their settings,
// history and tool permissions alone; the login is shared.
const AgyAppDataDir = "gtrain-acp"

// agySettings are written to the data directory before each session:
// every tool call asks the client, plans and artifacts never wait for a
// human.
var agySettings = map[string]any{
	"toolPermission":       "strict",
	"agentMode":            "",
	"artifactReviewPolicy": "always-proceed",
}

// agySetupTimeout bounds each handshake call (initialize, session/new,
// model selection); the prompt is bounded by the request's timeout.
var agySetupTimeout = 2 * time.Minute

func agyArgv() []string {
	return []string{"agy", "acp", "--app-data-dir", AgyAppDataDir, "--disable-telemetry"}
}

// ensureAgySettings writes the gtrain data directory's settings.json
// unless it already holds these values (other keys agy saved are kept).
func ensureAgySettings(env []string) error {
	home, ok := proc.Getenv(env, "HOME")
	if !ok || home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return errors.New("agy: HOME is not set")
	}
	p := filepath.Join(home, ".gemini", AgyAppDataDir, "settings.json")
	cur := map[string]any{}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &cur)
	}
	changed := false
	for k, v := range agySettings {
		if cur[k] != v {
			cur[k], changed = v, true
		}
	}
	if !changed {
		return nil
	}
	b, err := json.MarshalIndent(cur, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0o600)
}

// rpcMsg is any JSON-RPC message.
type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

// acpToolCall is the part of an ACP tool call the permission policy reads.
type acpToolCall struct {
	Kind     string          `json:"kind"`
	Title    string          `json:"title"`
	Name     string          `json:"name"`
	RawInput json.RawMessage `json:"rawInput"`
}

// command is the command line of an execute call.
func (tc acpToolCall) command() string {
	var in map[string]any
	if json.Unmarshal(tc.RawInput, &in) == nil {
		for _, k := range []string{"CommandLine", "commandLine", "command", "cmd"} {
			if s, ok := in[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return tc.Title
}

// acpSession is one client connection to `agy acp`.
type acpSession struct {
	readOnly bool
	log      io.Writer

	wmu sync.Mutex
	w   io.Writer

	mu       sync.Mutex
	nextID   int
	pending  map[string]chan rpcMsg
	closed   error
	segments []string // agent messages, split at tool calls
	inTool   bool
	// deniedLast: the last thing in the turn was a denied tool call. agy
	// ends its turn after a denial without a word.
	deniedLast bool
}

func newACPSession(w io.Writer, log io.Writer, readOnly bool) *acpSession {
	return &acpSession{w: w, log: log, readOnly: readOnly, pending: map[string]chan rpcMsg{}}
}

func (s *acpSession) logf(format string, a ...any) {
	fmt.Fprintf(s.log, "[gtrain] "+format+"\n", a...)
}

func (s *acpSession) send(m rpcMsg) error {
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err = s.w.Write(append(b, '\n'))
	return err
}

// call sends a request and waits for its response (timeout 0: none).
func (s *acpSession) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	ch := make(chan rpcMsg, 1)
	s.mu.Lock()
	if s.closed != nil {
		s.mu.Unlock()
		return nil, s.closed
	}
	s.nextID++
	id := fmt.Sprint(s.nextID)
	s.pending[id] = ch
	s.mu.Unlock()
	if err := s.send(rpcMsg{ID: json.RawMessage(id), Method: method, Params: raw}); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	select {
	case m, ok := <-ch:
		if !ok {
			s.mu.Lock()
			err := s.closed
			s.mu.Unlock()
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %w", method, m.Error)
		}
		return m.Result, nil
	case <-timer:
		return nil, fmt.Errorf("%s: no answer within %s", method, timeout)
	}
}

// readLoop handles everything agy sends until its stdout ends.
func (s *acpSession) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var m rpcMsg
			if jerr := json.Unmarshal(line, &m); jerr != nil {
				s.logf("unparsed output: %s", strings.TrimSpace(string(line)))
			} else {
				s.handle(m)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("agy acp exited")
			}
			s.mu.Lock()
			s.closed = err
			for id, ch := range s.pending {
				close(ch)
				delete(s.pending, id)
			}
			s.mu.Unlock()
			return
		}
	}
}

func (s *acpSession) handle(m rpcMsg) {
	switch {
	case m.Method == "" && len(m.ID) > 0: // a response
		id := strings.Trim(string(m.ID), `"`)
		s.mu.Lock()
		ch := s.pending[id]
		delete(s.pending, id)
		s.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	case m.Method == "session/update":
		s.update(m.Params)
	case m.Method == "session/request_permission" && len(m.ID) > 0:
		s.permission(m)
	case len(m.ID) > 0: // a request we offer no capability for
		s.logf("refused agent request %s", m.Method)
		_ = s.send(rpcMsg{ID: m.ID, Error: &rpcError{Code: -32601, Message: "method not supported by gtrain"}})
	}
}

func (s *acpSession) update(params json.RawMessage) {
	var p struct {
		Update struct {
			Kind    string `json:"sessionUpdate"`
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			acpToolCall
			Status string `json:"status"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	u := p.Update
	switch u.Kind {
	case "agent_message_chunk":
		if u.Content.Type != "text" && u.Content.Type != "" {
			return
		}
		s.mu.Lock()
		if s.inTool || len(s.segments) == 0 {
			s.segments = append(s.segments, "")
			s.inTool = false
		}
		s.segments[len(s.segments)-1] += u.Content.Text
		if strings.TrimSpace(u.Content.Text) != "" {
			s.deniedLast = false
		}
		s.mu.Unlock()
	case "tool_call":
		s.mu.Lock()
		s.inTool = true
		s.mu.Unlock()
		s.logf("tool %s: %s", u.acpToolCall.Kind, u.Title)
	case "tool_call_update":
		if u.Status == "failed" {
			s.logf("tool failed: %s", u.Title)
		}
	}
}

func (s *acpSession) permission(m rpcMsg) {
	var p struct {
		ToolCall acpToolCall `json:"toolCall"`
		Options  []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(m.Params, &p)
	allow := agyAllows(s.readOnly, p.ToolCall)
	want := []string{"reject_once", "reject_always"}
	verb := "denied"
	if allow {
		want, verb = []string{"allow_once", "allow_always"}, "allowed"
	}
	outcome := map[string]any{"outcome": "cancelled"}
	for _, k := range want {
		found := false
		for _, o := range p.Options {
			if o.Kind == k {
				outcome = map[string]any{"outcome": "selected", "optionId": o.OptionID}
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	what := p.ToolCall.Title
	if p.ToolCall.Kind == "execute" {
		what = p.ToolCall.command()
	}
	s.logf("%s %s: %s", verb, p.ToolCall.Kind, what)
	s.mu.Lock()
	s.deniedLast = !allow
	s.mu.Unlock()
	_ = s.send(rpcMsg{ID: m.ID, Result: mustJSON(map[string]any{"outcome": outcome})})
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// report is the agent's last message, or, when that carries no verdict
// line, the last one that does.
func (s *acpSession) report() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := ""
	for i := len(s.segments) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(s.segments[i])
		if seg == "" {
			continue
		}
		if last == "" {
			last = seg
		}
		if strings.Contains(seg, "VERDICT:") {
			if strings.Contains(last, "VERDICT:") {
				return last
			}
			return seg
		}
	}
	return last
}

// agyAllows is the permission policy: a writable session may do anything;
// a read-only one reads, searches and thinks, and runs only commands
// readOnlyCommand accepts.
func agyAllows(readOnly bool, tc acpToolCall) bool {
	if !readOnly {
		return true
	}
	switch tc.Kind {
	case "read", "search", "think":
		return true
	case "execute":
		return readOnlyCommand(tc.command())
	}
	return false
}

var (
	// harmless redirections, removed before the metacharacter check
	quietRedirect = regexp.MustCompile(`\s[12]?>\s*/dev/null|\s2>&1`)
	commandSep    = regexp.MustCompile(`&&|\|\||;`)
	sedPrint      = regexp.MustCompile(`^sed -n '?\d+(,(\d+|\$))?p'?( [^-'"]\S*)*$`)
	readOnlyTools = map[string]bool{
		"rg": true, "grep": true, "egrep": true, "fgrep": true, "ls": true, "cat": true, "head": true, "tail": true,
		"wc": true, "sort": true, "uniq": true, "cut": true, "nl": true, "tr": true, "pwd": true, "echo": true,
		"jq": true, "tree": true, "file": true, "stat": true, "diff": true, "comm": true, "basename": true,
		"dirname": true, "realpath": true, "which": true, "true": true, "column": true,
	}
	readOnlyGit = map[string]bool{
		"log": true, "show": true, "diff": true, "status": true, "blame": true, "annotate": true, "grep": true,
		"rev-parse": true, "ls-files": true, "ls-tree": true, "cat-file": true, "merge-base": true, "rev-list": true,
		"shortlog": true, "describe": true, "name-rev": true, "for-each-ref": true, "show-ref": true,
		"whatchanged": true, "range-diff": true, "cherry": true, "diff-tree": true, "count-objects": true,
	}
)

// readOnlyCommand accepts pipelines and lists (`|`, `&&`, `||`, `;`) of
// read-only tools, git subcommands and `cd`: no redirection (but to
// /dev/null), background jobs, substitutions or environment assignments.
func readOnlyCommand(cmd string) bool {
	cmd = quietRedirect.ReplaceAllString(" "+strings.TrimSpace(cmd), "")
	cmd = commandSep.ReplaceAllString(cmd, "|")
	if strings.TrimSpace(cmd) == "" || strings.ContainsAny(cmd, "&<>`\n\r") || strings.Contains(cmd, "$(") || strings.Contains(cmd, "${") {
		return false
	}
	for _, seg := range strings.Split(cmd, "|") {
		if !readOnlySegment(strings.TrimSpace(seg)) {
			return false
		}
	}
	return true
}

func readOnlySegment(seg string) bool {
	f := strings.Fields(seg)
	if len(f) == 0 {
		return false
	}
	tool := filepath.Base(f[0])
	switch {
	case tool == "cd":
		return len(f) <= 2
	case tool == "git":
		return readOnlyGitArgs(f[1:])
	case tool == "sed":
		return sedPrint.MatchString(strings.Join(append([]string{"sed"}, f[1:]...), " "))
	case tool == "find":
		for _, a := range f[1:] {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
				return false
			}
		}
		return true
	}
	return readOnlyTools[tool]
}

func readOnlyGitArgs(args []string) bool {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch a := args[i]; {
		case a == "-C" && i+1 < len(args):
			i += 2
		case a == "--no-pager" || a == "-P" || strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree="):
			i++
		default: // -c and friends may run configured commands
			return false
		}
	}
	if i >= len(args) || !readOnlyGit[args[i]] {
		return false
	}
	for _, a := range args[i+1:] {
		if strings.HasPrefix(a, "--output") || a == "-O" || strings.HasPrefix(a, "--open-files-in-pager") || a == "--ext-diff" {
			return false
		}
	}
	return true
}

// runAgy runs one ACP session: it starts `agy acp` in req.Dir, opens a
// session there, selects the model and sends the prompt, then stops agy.
// The result's Code is 0 when the turn ended normally and 1 otherwise; a
// timeout or a canceled ctx is reported as proc reports it.
func runAgy(ctx context.Context, req Request, env []string) (string, proc.Result, error) {
	if err := ensureAgySettings(env); err != nil {
		return "", proc.Result{}, err
	}
	var logw io.Writer = io.Discard
	if req.LogPath != "" {
		if err := os.MkdirAll(filepath.Dir(req.LogPath), 0o755); err != nil {
			return "", proc.Result{}, err
		}
		f, err := os.OpenFile(req.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return "", proc.Result{}, err
		}
		defer f.Close()
		logw = f
	}
	logw = &lockedWriter{w: logw}

	// Real pipes, not io.Pipe: exec hands them to agy as they are, so no
	// copying goroutine can keep Wait from returning once agy is gone.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return "", proc.Result{}, err
	}
	defer stdinW.Close()
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		return "", proc.Result{}, err
	}
	defer stdoutR.Close()
	closeChildEnds := func() { stdinR.Close(); stdoutW.Close() }
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	type ran struct {
		res proc.Result
		err error
	}
	done := make(chan ran, 1)
	argv := agyArgv()
	fmt.Fprintf(logw, "[gtrain] $ %s (cwd %s, model %s, read-only %v)\n", strings.Join(argv, " "), req.Dir, req.Backend.Model, req.ReadOnly)
	go func() {
		res, err := proc.Run(runCtx, proc.Cmd{Argv: argv, Dir: req.Dir, Env: env, Stdin: stdinR, Stdout: stdoutW, Stderr: logw,
			Timeout: req.Timeout, OnStart: func(pid int) {
				// agy holds its own copies now; ours would keep its
				// stdout open after it exits.
				closeChildEnds()
				if req.OnStart != nil {
					req.OnStart(pid)
				}
			}})
		closeChildEnds() // when agy never started
		done <- ran{res, err}
	}()

	s := newACPSession(stdinW, logw, req.ReadOnly)
	go s.readLoop(stdoutR)
	turnErr := s.converse(req)
	if turnErr != nil {
		s.logf("session failed: %v", turnErr)
	}
	stop()
	r := <-done
	if r.err != nil {
		return "", r.res, r.err
	}
	res := r.res
	if res.TimedOut || ctx.Err() != nil {
		return "", res, nil
	}
	res.Canceled = false // we stopped agy ourselves
	res.Code = 0
	if turnErr != nil {
		res.Code = 1
	}
	body := s.report()
	if turnErr == nil {
		s.logf("report: %d bytes", len(body))
	}
	return body, res, nil
}

// converse is the session's request sequence.
func (s *acpSession) converse(req Request) error {
	if _, err := s.call("initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]string{"name": "gtrain", "version": "1"},
	}, agySetupTimeout); err != nil {
		return err
	}
	raw, err := s.call("session/new", map[string]any{"cwd": req.Dir, "mcpServers": []any{}}, agySetupTimeout)
	if err != nil {
		return err
	}
	var sess struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &sess); err != nil || sess.SessionID == "" {
		return fmt.Errorf("session/new: no session id in %s", string(raw))
	}
	if m := strings.TrimSpace(req.Backend.Model); m != "" {
		if _, err := s.call("session/set_config_option", map[string]any{"sessionId": sess.SessionID, "configId": "model", "value": m}, agySetupTimeout); err != nil {
			return fmt.Errorf("model '%s' is not available in agy: %w", m, err)
		}
	}
	prompt := req.Prompt
	if req.ReadOnly {
		prompt = agyReadOnlyNote + "\n\n" + prompt
	}
	for nudge := 0; ; nudge++ {
		s.mu.Lock()
		s.deniedLast = false
		s.mu.Unlock()
		raw, err = s.call("session/prompt", map[string]any{
			"sessionId": sess.SessionID,
			"prompt":    []any{map[string]string{"type": "text", "text": prompt}},
		}, 0)
		if err != nil {
			return err
		}
		var turn struct {
			StopReason string `json:"stopReason"`
		}
		_ = json.Unmarshal(raw, &turn)
		s.logf("turn ended: %s", turn.StopReason)
		if turn.StopReason != "end_turn" {
			return fmt.Errorf("turn stopped: %s", turn.StopReason)
		}
		s.mu.Lock()
		denied := s.deniedLast
		s.mu.Unlock()
		if !denied {
			break
		}
		if nudge == agyMaxNudges {
			return fmt.Errorf("turn ended on a denied tool call %d times", nudge+1)
		}
		s.logf("turn ended on a denied tool call; asking agy to go on (%d/%d)", nudge+1, agyMaxNudges)
		prompt = agyNudge
	}
	if s.report() == "" {
		return errors.New("agy ended the turn without a message")
	}
	return nil
}

// agyReadOnlyNote heads the prompt of a read-only session.
const agyReadOnlyNote = "This session is read-only. Read and search files freely and run read-only commands only " +
	"(git log/show/diff/status/blame/grep, rg, grep, cat, head, tail, sed -n 'A,Bp', ls, find, wc); " +
	"file edits and any other command are denied. Do not create, change or delete files."

// agyNudge continues a turn agy ended on a denied tool call.
const agyNudge = "That tool call was denied because this session is read-only. Do not retry it in another form. " +
	"Continue the task with reads, searches and read-only commands, and finish with your complete answer in the format asked for."

// agyMaxNudges bounds how often a turn ended on a denial is continued.
const agyMaxNudges = 3

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
