// Package claude reads Claude Code sessions from the transcripts it writes
// under $CLAUDE_CONFIG_DIR/projects (ADR 0012): one JSONL file per session,
// its subagents beside it, and periodic cost-state snapshots.
package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/scanner"
)

// ParserVersion is bumped whenever parsing changes what a transcript
// reports, so the next scan re-parses every file.
const ParserVersion = 4

// ErrNoSession is returned by ParseSession for a transcript without a
// session in it: no user or assistant record, no working directory or no
// timestamp.
var ErrNoSession = errors.New("no Claude Code session in transcript")

func init() { scanner.Sources.Register(Source{}) }

// Source is the "claude" scan source.
type Source struct{}

// Name implements scanner.Source.
func (Source) Name() string { return "claude" }

// DefaultRoots is $CLAUDE_CONFIG_DIR/projects, or ~/.claude/projects.
func (Source) DefaultRoots() []string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return []string{filepath.Join(dir, "projects")}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(home, ".claude", "projects")}
}

// Scan implements scanner.Source. The files of one session (its transcript,
// subagents/agent-*.jsonl beside it and legacy agent-*.jsonl files naming
// it) are one group, parsed together when any of them changed. Directories
// without a session in them are skipped.
func (Source) Scan(ctx context.Context, sc *scanner.Scope) error {
	return scanner.WalkGroups(ctx, sc, ParserVersion, sessionKey, func(key string, paths []string) ([]scanner.SessionReport, error) {
		rep, err := parse(ctx, key, paths)
		if errors.Is(err, ErrNoSession) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []scanner.SessionReport{rep}, nil
	})
}

// ParseSession reads the session of the transcript at transcriptPath, with
// its subagents, for hooks that know the transcript.
func ParseSession(ctx context.Context, transcriptPath string) (scanner.SessionReport, error) {
	paths, err := SessionFiles(transcriptPath)
	if err != nil {
		return scanner.SessionReport{}, err
	}
	return parse(ctx, strings.TrimSuffix(paths[0], ".jsonl"), paths)
}

// SessionFiles returns the files of the session of the transcript at
// transcriptPath, the ones a scan groups together: the transcript first
// (made absolute), then its subagents and the legacy agent files beside it
// that name it.
func SessionFiles(transcriptPath string) ([]string, error) {
	abs, err := filepath.Abs(transcriptPath)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSuffix(abs, ".jsonl")
	paths := []string{abs}
	subs, err := filepath.Glob(filepath.Join(key, "subagents", "agent-*.jsonl"))
	if err != nil {
		return nil, err
	}
	paths = append(paths, subs...)
	legacy, err := filepath.Glob(filepath.Join(filepath.Dir(abs), "agent-*.jsonl"))
	if err != nil {
		return nil, err
	}
	for _, p := range legacy {
		k, err := sessionKey(p)
		if err != nil {
			return nil, err
		}
		if k == key {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// sessionKey names the session a file belongs to: its transcript's path
// without .jsonl. A legacy agent-*.jsonl file names its session in its
// records; one that names none, and files that are not transcripts, belong
// to no session.
func sessionKey(path string) (string, error) {
	if !strings.HasSuffix(path, ".jsonl") {
		return "", nil
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	if !strings.HasPrefix(base, "agent-") {
		return strings.TrimSuffix(path, ".jsonl"), nil
	}
	if filepath.Base(dir) == "subagents" {
		return filepath.Dir(dir), nil
	}
	sid, err := firstSessionID(path)
	if sid == "" || err != nil {
		return "", err
	}
	return filepath.Join(dir, sid), nil
}

// firstSessionID is the session id of the first record that has one.
func firstSessionID(path string) (string, error) {
	var sid string
	err := eachRecord(context.Background(), path, func(r *record) bool {
		sid = r.SessionID
		return sid == ""
	})
	return sid, err
}

// record is what skein reads of a transcript line: usage, and the text and
// edited files of message content for the session's digest; everything
// else is skipped by the decoder.
type record struct {
	Type             string   `json:"type"`
	Subtype          string   `json:"subtype"`
	SessionID        string   `json:"sessionId"`
	UUID             string   `json:"uuid"`
	RequestID        string   `json:"requestId"`
	Timestamp        string   `json:"timestamp"`
	Cwd              string   `json:"cwd"`
	GitBranch        string   `json:"gitBranch"`
	IsMeta           bool     `json:"isMeta"`
	IsCompactSummary bool     `json:"isCompactSummary"`
	DurationMs       int64    `json:"durationMs"`
	Message          *message `json:"message"`

	// cost-state
	ModelUsage          map[string]modelCost `json:"modelUsage"`
	HasUnknownModelCost bool                 `json:"hasUnknownModelCost"`

	// custom-title and ai-title
	CustomTitle string `json:"customTitle"`
	AITitle     string `json:"aiTitle"`
}

type message struct {
	ID      string       `json:"id"`
	Model   string       `json:"model"`
	Usage   *usage       `json:"usage"`
	Content contentKinds `json:"content"`
}

type usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheCreation            *struct {
		Ephemeral1h *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

type modelCost struct {
	CostUSD *float64 `json:"costUSD"`
}

// contentKinds is what skein reads of message content: whether it holds a
// tool result, its text, and the files its tool calls edit.
type contentKinds struct {
	toolResult bool
	texts      []string
	files      []string
}

// editTools are the tools that edit a file, with the input field naming it.
var editTools = map[string]string{
	"Write": "file_path", "Edit": "file_path", "MultiEdit": "file_path", "NotebookEdit": "notebook_path",
}

func (c *contentKinds) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return nil
	}
	if b[0] == '"' {
		var text string
		if err := json.Unmarshal(b, &text); err != nil {
			return err
		}
		c.texts = append(c.texts, text)
		return nil
	}
	if b[0] != '[' {
		return nil
	}
	var blocks []struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(b, &blocks); err != nil {
		return err
	}
	for _, bl := range blocks {
		switch bl.Type {
		case "tool_result":
			c.toolResult = true
		case "text":
			c.texts = append(c.texts, bl.Text)
		case "tool_use":
			field, ok := editTools[bl.Name]
			if !ok || len(bl.Input) == 0 {
				continue
			}
			var input map[string]json.RawMessage
			var path string
			if json.Unmarshal(bl.Input, &input) == nil && json.Unmarshal(input[field], &path) == nil && path != "" {
				c.files = append(c.files, path)
			}
		}
	}
	return nil
}

func (r *record) time() time.Time {
	t, err := time.Parse(time.RFC3339Nano, r.Timestamp)
	if err != nil {
		return time.Time{}
	}
	return t
}

// model is the model of an assistant record, "" when it carries no usage
// to count.
func (r *record) model() string {
	if r.Type != "assistant" || r.Message == nil || r.Message.Usage == nil {
		return ""
	}
	if m := r.Message.Model; m != "<synthetic>" {
		return m
	}
	return ""
}

// callKey identifies the model call an assistant record belongs to: Claude
// Code writes one record per content block, each with the call's usage.
func (r *record) callKey() string {
	switch {
	case r.Message != nil && r.Message.ID != "":
		return "id:" + r.Message.ID
	case r.RequestID != "":
		return "req:" + r.RequestID
	default:
		return "uuid:" + r.UUID
	}
}

// prompt reports whether r is a prompt that starts a turn, not a tool
// result, a meta record or a compaction summary.
func (r *record) prompt() bool {
	return r.Type == "user" && !r.IsMeta && !r.IsCompactSummary && (r.Message == nil || !r.Message.Content.toolResult)
}

// eachRecord calls fn with each record of the file at path, in order, until
// fn returns false. Lines of any length are read whole; lines that are not
// a JSON record (a truncated last line, a corrupt one) are skipped.
func eachRecord(ctx context.Context, path string, fn func(*record) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<16)
	for n := 0; ; n++ {
		if n%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var r record
			if json.Unmarshal(line, &r) == nil && !fn(&r) {
				return nil
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// session accumulates what the files of one session say.
type session struct {
	id      string
	started time.Time
	// cwd and branch are the latest of the main transcript, and of
	// subagents when it has none.
	cwd, branch       string
	subCwd, subBranch string
	conversation      bool

	calls map[string]*call
	order []string

	// The latest cost-state of the main transcript, its position, and the
	// time of the latest record before it.
	cost       *record
	costLine   int
	costAfter  time.Time
	lastByLine map[string]int       // model -> line of its latest main assistant record
	lastSubAt  map[string]time.Time // model -> time of its latest subagent assistant record

	// digest is what the main transcript said; customTitle, set by the
	// user, wins over the generated aiTitle.
	digest               scanner.Digest
	customTitle, aiTitle string
	turns                []scanner.Turn
	branches             []scanner.BranchChange
}

// call is one model call: its latest record's usage.
type call struct {
	at      time.Time
	model   string
	u       usage
	runtime int64
}

// turn is a prompt and the calls answering it in the main transcript.
type turn struct {
	start       time.Time
	last        string // key of its last call
	lastAt      time.Time
	duration    int64
	hasDuration bool
}

// parse reads the session named key (its transcript path without .jsonl)
// from paths: the transcript key+".jsonl" and its agent files.
func parse(ctx context.Context, key string, paths []string) (scanner.SessionReport, error) {
	s := &session{id: filepath.Base(key), calls: map[string]*call{},
		lastByLine: map[string]int{}, lastSubAt: map[string]time.Time{}}
	main := key + ".jsonl"
	var transcript string
	for _, p := range paths {
		var err error
		if p == main {
			transcript = p
			err = s.readMain(ctx, p)
		} else {
			err = s.readAgent(ctx, p)
		}
		if err != nil {
			return scanner.SessionReport{}, err
		}
	}
	return s.report(transcript)
}

// keep reports whether r belongs to the session: a transcript forked from
// another session starts with copies of that session's records, which are
// counted in their own transcript.
func (s *session) keep(r *record) bool {
	if r.SessionID != "" && r.SessionID != s.id {
		return false
	}
	if at := r.time(); !at.IsZero() && (s.started.IsZero() || at.Before(s.started)) {
		s.started = at
	}
	if r.Type == "user" || r.Type == "assistant" {
		s.conversation = true
	}
	return true
}

// addCall records an assistant record's usage; the last record of a call
// wins, since earlier blocks may carry partial usage.
func (s *session) addCall(r *record) string {
	k := r.callKey()
	c, ok := s.calls[k]
	if !ok {
		c = &call{}
		s.calls[k] = c
		s.order = append(s.order, k)
	}
	c.at, c.model, c.u = r.time(), r.model(), *r.Message.Usage
	return k
}

func (s *session) readMain(ctx context.Context, path string) error {
	var cur *turn
	var latest time.Time
	closeTurn := func() {
		if cur == nil || cur.last == "" {
			return
		}
		ms := cur.lastAt.Sub(cur.start).Milliseconds()
		if cur.hasDuration {
			ms = cur.duration
		}
		if ms > 0 {
			s.calls[cur.last].runtime += ms
		}
	}
	line := 0
	err := eachRecord(ctx, path, func(r *record) bool {
		line++
		if !s.keep(r) {
			return true
		}
		at := r.time()
		if r.Cwd != "" {
			s.cwd = r.Cwd
		}
		if r.GitBranch != "" && r.GitBranch != "HEAD" {
			s.branch = r.GitBranch
			if !at.IsZero() && (len(s.branches) == 0 || s.branches[len(s.branches)-1].Branch != r.GitBranch) {
				s.branches = append(s.branches, scanner.BranchChange{At: at.UTC(), Branch: r.GitBranch})
			}
		}
		s.digestOf(r)
		switch {
		case r.prompt():
			closeTurn()
			cur = &turn{start: at}
		case r.model() != "":
			k := s.addCall(r)
			s.lastByLine[r.model()] = line
			if cur == nil {
				cur = &turn{start: at}
			}
			cur.last, cur.lastAt = k, at
		case r.Type == "system" && r.Subtype == "turn_duration" && cur != nil:
			cur.duration, cur.hasDuration = r.DurationMs, true
		case r.Type == "cost-state":
			s.cost, s.costLine, s.costAfter = r, line, latest
		}
		if at.After(latest) {
			latest = at
		}
		return true
	})
	closeTurn()
	return err
}

// digestOf adds what a main transcript record says to the session's
// digest: the first typed prompt, assistant texts, edited files, titles.
func (s *session) digestOf(r *record) {
	switch r.Type {
	case "custom-title":
		if t := strings.TrimSpace(r.CustomTitle); t != "" {
			s.customTitle = t
		}
	case "ai-title":
		if t := strings.TrimSpace(r.AITitle); t != "" {
			s.aiTitle = t
		}
	}
	if r.Message == nil {
		return
	}
	c := r.Message.Content
	switch {
	case r.prompt():
		var typedTexts []string
		for _, t := range c.texts {
			if typed(t) {
				s.digest.AddPrompt(t)
				typedTexts = append(typedTexts, strings.TrimSpace(t))
			}
		}
		if len(typedTexts) > 0 {
			s.digest.Turns++
			branch := r.GitBranch
			if branch == "" || branch == "HEAD" {
				branch = s.branch
			}
			s.turns = append(s.turns, scanner.Turn{
				Number: len(s.turns) + 1,
				At:     r.time().UTC(),
				Prompt: scanner.FormatTurnPrompt(strings.Join(typedTexts, " ")),
				Branch: branch,
			})
		}
	case r.Type == "assistant" && r.Message.Model != "<synthetic>":
		for _, t := range c.texts {
			s.digest.AddText(t)
		}
		for _, f := range c.files {
			s.digest.AddFile(f)
		}
	}
}

// typed reports whether a prompt's text is what the user typed, not a
// command's output, a reminder or an interruption Claude Code wrote.
func typed(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && !strings.HasPrefix(text, "<") && !strings.HasPrefix(text, "[Request interrupted")
}

// readAgent reads a subagent's records: its calls roll into the session's
// models, adding no runtime.
func (s *session) readAgent(ctx context.Context, path string) error {
	return eachRecord(ctx, path, func(r *record) bool {
		if !s.keep(r) {
			return true
		}
		if r.Cwd != "" {
			s.subCwd = r.Cwd
		}
		if r.GitBranch != "" && r.GitBranch != "HEAD" {
			s.subBranch = r.GitBranch
		}
		if m := r.model(); m != "" {
			s.addCall(r)
			if at := r.time(); at.After(s.lastSubAt[m]) {
				s.lastSubAt[m] = at
			}
		}
		return true
	})
}

// report turns what was read into the session's report. The cost of a
// model in the latest cost-state is kept only when the harness knew every
// model's cost and nothing called that model after the snapshot; it is
// set on the model's last call, since it covers all of them.
func (s *session) report(transcript string) (scanner.SessionReport, error) {
	cwd := or(s.cwd, s.subCwd)
	if !s.conversation || s.started.IsZero() || !filepath.IsAbs(cwd) {
		return scanner.SessionReport{}, fmt.Errorf("%s: %w", s.id, ErrNoSession)
	}
	rep := scanner.SessionReport{
		Harness: event.HarnessClaude, Session: s.id, Cwd: cwd, StartedAt: s.started,
		Branch: or(s.branch, s.subBranch), Path: transcript,
		Turns: s.turns, BranchTimeline: s.branches,
	}
	d := s.digest
	d.Title = or(s.customTitle, s.aiTitle)
	rep.Digest = &d
	lastOf := map[string]int{}
	for _, k := range s.order {
		c := s.calls[k]
		p := scanner.UsagePoint{
			At: c.at, Model: c.model, Input: c.u.InputTokens, Output: c.u.OutputTokens,
			CacheRead: c.u.CacheReadInputTokens, CacheWrite: c.u.CacheCreationInputTokens, RuntimeMs: c.runtime,
		}
		if cc := c.u.CacheCreation; cc != nil && cc.Ephemeral1h != nil {
			p.CacheWrite1h = min(*cc.Ephemeral1h, p.CacheWrite)
		}
		if i, ok := lastOf[c.model]; !ok || !p.At.Before(rep.Usage[i].At) {
			lastOf[c.model] = len(rep.Usage)
		}
		rep.Usage = append(rep.Usage, p)
	}
	if s.cost != nil && !s.cost.HasUnknownModelCost {
		models := make([]string, 0, len(s.cost.ModelUsage))
		for m := range s.cost.ModelUsage {
			models = append(models, m)
		}
		sort.Strings(models)
		for _, m := range models {
			cost := s.cost.ModelUsage[m].CostUSD
			i, ok := lastOf[m]
			if cost == nil || !ok || s.lastByLine[m] > s.costLine || s.lastSubAt[m].After(s.costAfter) {
				continue
			}
			c := *cost
			rep.Usage[i].CostUSD = &c
		}
	}
	return rep, nil
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
