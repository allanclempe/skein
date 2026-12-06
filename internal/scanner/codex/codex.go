// Package codex reads Codex CLI sessions from the rollouts it writes under
// $CODEX_HOME/sessions and $CODEX_HOME/archived_sessions (ADR 0013): one
// JSONL file per thread, subagent threads in rollouts of their own.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/scanner"
)

// ParserVersion is bumped whenever parsing changes what a rollout reports,
// so the next scan re-parses every file.
const ParserVersion = 3

// unknownModel names the model of usage logged before any turn named one.
const unknownModel = "unknown"

// ErrNoSession is returned by ParseSession for a rollout without a session
// in it: no session_meta, nothing but session_meta, no absolute working
// directory or no timestamp.
var ErrNoSession = errors.New("no Codex session in rollout")

func init() { scanner.Sources.Register(Source{}) }

// Source is the "codex" scan source.
type Source struct{}

// Name implements scanner.Source.
func (Source) Name() string { return "codex" }

// DefaultRoots are $CODEX_HOME/sessions and $CODEX_HOME/archived_sessions,
// with $CODEX_HOME defaulting to ~/.codex.
func (Source) DefaultRoots() []string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		home = filepath.Join(h, ".codex")
	}
	return []string{filepath.Join(home, "sessions"), filepath.Join(home, "archived_sessions")}
}

// Scan implements scanner.Source. The rollouts of one session (its own and
// its subagents') are one group, parsed together when any of them changed.
// A rollout's identity is read from its first record once and kept in the
// scan cache, since it never changes.
func (Source) Scan(ctx context.Context, sc *scanner.Scope) error {
	metas := map[string]meta{}
	for _, root := range sc.Roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) && path == root {
					return fs.SkipDir
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !d.Type().IsRegular() || !isRollout(path) {
				return nil
			}
			m, err := cachedMeta(ctx, sc, path)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if m.ID != "" {
				metas[path] = m
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	keys := groupKeys(metas)
	group := func(path string) (string, error) { return keys[path], nil }
	return scanner.WalkGroups(ctx, sc, ParserVersion, group, func(key string, paths []string) ([]scanner.SessionReport, error) {
		rep, err := parse(ctx, key, paths, metas)
		if errors.Is(err, ErrNoSession) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []scanner.SessionReport{rep}, nil
	})
}

// ParseSession reads the session of the rollout at rolloutPath, for hooks
// that know the rollout. Its subagents are looked for among the rollouts
// of its directory and, in the dated sessions/YYYY/MM/DD layout, of the
// days after it.
func ParseSession(ctx context.Context, rolloutPath string) (scanner.SessionReport, error) {
	key, paths, metas, err := sessionGroup(ctx, rolloutPath)
	if err != nil {
		return scanner.SessionReport{}, err
	}
	return parse(ctx, key, paths, metas)
}

// SessionFiles returns the rollouts ParseSession reads for the session of
// the rollout at rolloutPath, in lexical order: its own and its
// subagents'.
func SessionFiles(ctx context.Context, rolloutPath string) ([]string, error) {
	_, paths, _, err := sessionGroup(ctx, rolloutPath)
	return paths, err
}

// sessionGroup finds the session of the rollout at rolloutPath: its key,
// its rollouts in lexical order and their identities.
func sessionGroup(ctx context.Context, rolloutPath string) (string, []string, map[string]meta, error) {
	abs, err := filepath.Abs(rolloutPath)
	if err != nil {
		return "", nil, nil, err
	}
	target, err := readMeta(ctx, abs)
	if err != nil {
		return "", nil, nil, err
	}
	if target.ID == "" {
		return "", nil, nil, fmt.Errorf("%s: %w", abs, ErrNoSession)
	}
	metas := map[string]meta{abs: target}
	for _, p := range candidates(abs) {
		if p == abs {
			continue
		}
		m, err := readMeta(ctx, p)
		if err != nil {
			return "", nil, nil, fmt.Errorf("%s: %w", p, err)
		}
		if m.ID != "" {
			metas[p] = m
		}
	}
	keys := groupKeys(metas)
	key := keys[abs]
	var paths []string
	for p, k := range keys {
		if k == key {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return key, paths, metas, nil
}

// ErrNoRollout is returned by FindRollout when no rollout is named after
// the session.
var ErrNoRollout = errors.New("no Codex rollout for the session")

// FindRollout returns the rollout of the thread with id session, for hooks
// whose input names no transcript: the newest rollout-*-<session>.jsonl in
// the dated layout of roots (DefaultRoots when nil), or directly in them,
// as archived rollouts are.
func FindRollout(session string, roots []string) (string, error) {
	if session == "" || strings.ContainsAny(session, `*?[]\/`) {
		return "", fmt.Errorf("%w %q", ErrNoRollout, session)
	}
	if roots == nil {
		roots = Source{}.DefaultRoots()
	}
	name := "rollout-*-" + session + ".jsonl"
	for _, root := range roots {
		for _, pattern := range []string{filepath.Join(root, "*", "*", "*", name), filepath.Join(root, name)} {
			found, err := filepath.Glob(pattern)
			if err != nil {
				return "", err
			}
			if len(found) > 0 {
				sort.Strings(found)
				return found[len(found)-1], nil
			}
		}
	}
	return "", fmt.Errorf("%w %q", ErrNoRollout, session)
}

// candidates are the rollouts that may belong to the session of the
// rollout at path: those of its directory and, when it is a day directory
// of the dated layout, those of later days in the same tree.
func candidates(path string) []string {
	dir := filepath.Dir(path)
	day, month, year := filepath.Base(dir), filepath.Base(filepath.Dir(dir)), filepath.Base(filepath.Dir(filepath.Dir(dir)))
	if !digits(day, 2) || !digits(month, 2) || !digits(year, 4) {
		out, _ := filepath.Glob(filepath.Join(dir, "rollout-*.jsonl"))
		return out
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(dir)))
	from := filepath.Join(year, month, day)
	all, _ := filepath.Glob(filepath.Join(root, "*", "*", "*", "rollout-*.jsonl"))
	var out []string
	for _, p := range all {
		rel, err := filepath.Rel(root, filepath.Dir(p))
		if err == nil && rel >= from {
			out = append(out, p)
		}
	}
	return out
}

func digits(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isRollout(path string) bool {
	base := filepath.Base(path)
	return strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, ".jsonl")
}

// meta is a rollout's identity, from its first record: the thread's id,
// the session id it was logged under, and the thread that spawned it when
// it is a subagent. A rollout whose first record is not a session_meta has
// an empty ID and belongs to no session.
type meta struct {
	ID      string `json:"id,omitempty"`
	Session string `json:"session,omitempty"`
	Parent  string `json:"parent,omitempty"`
}

// cachedMeta is readMeta through the scan cache.
func cachedMeta(ctx context.Context, sc *scanner.Scope, path string) (meta, error) {
	key := "meta:" + path
	var m meta
	if v := sc.Cursor(key); v != "" && json.Unmarshal([]byte(v), &m) == nil {
		return m, nil
	}
	m, err := readMeta(ctx, path)
	if err != nil {
		return m, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	sc.SetCursor(key, string(raw))
	return m, nil
}

func readMeta(ctx context.Context, path string) (meta, error) {
	var m meta
	err := eachRecord(ctx, path, func(r *record) bool {
		if r.Type != "session_meta" {
			return false
		}
		var p sessionMeta
		if json.Unmarshal(r.Payload, &p) == nil {
			m = meta{ID: or(p.ID, p.SessionID), Session: p.SessionID, Parent: p.parent()}
		}
		return false
	})
	return m, err
}

// groupKeys names the session each rollout belongs to: a subagent's is its
// parent's, up to the thread no other thread spawned; a thread's own is
// its session id, else its id.
func groupKeys(metas map[string]meta) map[string]string {
	byID := map[string]meta{}
	for _, m := range metas {
		byID[m.ID] = m
	}
	var keyOf func(m meta, depth int) string
	keyOf = func(m meta, depth int) string {
		if m.Parent == "" || m.Parent == m.ID {
			return or(m.Session, m.ID)
		}
		parent, ok := byID[m.Parent]
		if !ok || depth > len(byID) {
			return m.Parent
		}
		return keyOf(parent, depth+1)
	}
	out := make(map[string]string, len(metas))
	for p, m := range metas {
		out[p] = keyOf(m, 0)
	}
	return out
}

// record is a rollout line: its payload is decoded only for the types
// skein reads, so message content is never decoded.
type record struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

func (r *record) time() time.Time {
	t, err := time.Parse(time.RFC3339Nano, r.Timestamp)
	if err != nil {
		return time.Time{}
	}
	return t
}

type sessionMeta struct {
	ID        string          `json:"id"`
	SessionID string          `json:"session_id"`
	Timestamp string          `json:"timestamp"`
	Cwd       string          `json:"cwd"`
	Source    json.RawMessage `json:"source"`
	Git       *struct {
		Branch        string `json:"branch"`
		RepositoryURL string `json:"repository_url"`
	} `json:"git"`
}

// parent is the thread that spawned a subagent: source is a string
// ("cli", "vscode", "exec") for a thread the user started, and
// {"subagent": {"thread_spawn": {"parent_thread_id": ...}}} for one an
// agent spawned.
func (p *sessionMeta) parent() string {
	var src struct {
		Subagent json.RawMessage `json:"subagent"`
	}
	if len(p.Source) == 0 || p.Source[0] != '{' || json.Unmarshal(p.Source, &src) != nil {
		return ""
	}
	var sub struct {
		ThreadSpawn struct {
			ParentThreadID string `json:"parent_thread_id"`
		} `json:"thread_spawn"`
	}
	if len(src.Subagent) == 0 || src.Subagent[0] != '{' || json.Unmarshal(src.Subagent, &sub) != nil {
		return ""
	}
	return sub.ThreadSpawn.ParentThreadID
}

type turnContext struct {
	Model string `json:"model"`
}

type worldState struct {
	State struct {
		Model             string `json:"model"`
		CollaborationMode struct {
			Model string `json:"model"`
		} `json:"collaboration_mode"`
	} `json:"state"`
}

type tokenUsageRecord struct {
	ThreadID   string      `json:"thread_id"`
	ResponseID string      `json:"response_id"`
	Usage      *tokenUsage `json:"usage"`
}

type eventMsg struct {
	Type string `json:"type"`
	Info *struct {
		Total *tokenUsage `json:"total_token_usage"`
		Last  *tokenUsage `json:"last_token_usage"`
	} `json:"info"`
	DurationMs *int64 `json:"duration_ms"`
	// Changes are the files of patch_apply_begin and patch_apply_end, by
	// path.
	Changes map[string]json.RawMessage `json:"changes"`
}

// responseItem is a response_item: a message, or a tool call; its content
// is decoded only for messages.
type responseItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Name      string          `json:"name"`
	Input     string          `json:"input"`
	Arguments string          `json:"arguments"`
	Content   json.RawMessage `json:"content"`
}

// texts returns the text of a message's content blocks of type kind.
func (it *responseItem) texts(kind string) []string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(it.Content, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if b.Type == kind {
			out = append(out, b.Text)
		}
	}
	return out
}

// patchFiles returns the files an apply_patch patch adds, updates, deletes
// or moves to.
func patchFiles(patch string) []string {
	var out []string
	for _, line := range strings.Split(patch, "\n") {
		line = strings.TrimSpace(line)
		for _, marker := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
			if f, ok := strings.CutPrefix(line, marker); ok {
				out = append(out, strings.TrimSpace(f))
			}
		}
	}
	return out
}

// tokenUsage is OpenAI's: input_tokens includes cached_input_tokens, and
// output_tokens includes reasoning_output_tokens.
type tokenUsage struct {
	Input      int64 `json:"input_tokens"`
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
}

func (u tokenUsage) sub(b tokenUsage) tokenUsage {
	return tokenUsage{u.Input - b.Input, u.Cached - b.Cached, u.CacheWrite - b.CacheWrite, u.Output - b.Output}
}

func (u tokenUsage) negative() bool {
	return u.Input < 0 || u.Cached < 0 || u.CacheWrite < 0 || u.Output < 0
}

// point is u as skein's usage, whose input excludes cache reads.
func (u tokenUsage) point(at time.Time, model string) scanner.UsagePoint {
	return scanner.UsagePoint{At: at, Model: model, Input: max(0, u.Input-u.Cached), Output: u.Output,
		CacheRead: u.Cached, CacheWrite: u.CacheWrite}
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

// session accumulates what the rollouts of one session say.
type session struct {
	started      time.Time
	conversation bool
	responses    map[string]bool
	usage        []scanner.UsagePoint
}

// thread is what one rollout says about its thread.
type thread struct {
	path        string
	id          string
	sub         bool
	cwd, branch string
	repo        string
	started     time.Time
	ctxModel    string // the latest turn_context's model
	worldModel  string // the latest world_state's model
	firstModel  string
	pending     []int // usage points logged before any model was known
	records     bool  // a token_usage_record was seen
	total       tokenUsage
	turnStart   time.Time
	turnOpen    bool
	lastAt      time.Time
	// digest is what the thread said, for the session's digest; only the
	// main thread's is reported.
	digest scanner.Digest
	turns  []scanner.Turn
}

func (t *thread) model() string { return or(t.ctxModel, t.worldModel) }

// parse reads the session named key from paths, its rollouts.
func parse(ctx context.Context, key string, paths []string, metas map[string]meta) (scanner.SessionReport, error) {
	paths = distinct(paths, metas)
	s := &session{responses: map[string]bool{}}
	var threads []*thread
	for _, p := range paths {
		t, err := s.read(ctx, p, metas[p])
		if err != nil {
			return scanner.SessionReport{}, err
		}
		threads = append(threads, t)
	}
	// The main thread is the one named by the key, else one no thread
	// spawned, else a subagent whose parent's rollout is gone.
	var main *thread
	for _, t := range threads {
		if main == nil || (!t.sub && (main.sub || t.id == key)) {
			main = t
		}
	}
	cwd := ""
	if main != nil {
		cwd = main.cwd
		for _, t := range threads {
			cwd = or(cwd, t.cwd)
		}
	}
	if main == nil || !s.conversation || s.started.IsZero() || !filepath.IsAbs(cwd) {
		return scanner.SessionReport{}, fmt.Errorf("%s: %w", key, ErrNoSession)
	}
	rep := scanner.SessionReport{
		Harness: event.HarnessCodex, Session: key, Cwd: cwd, StartedAt: s.started,
		Branch: main.branch, Repo: main.repo, Usage: s.usage, Turns: main.turns,
	}
	if !main.sub {
		rep.Path = main.path
	}
	d := main.digest
	rep.Digest = &d
	return rep, nil
}

// distinct keeps one rollout per thread: a copy of a rollout (archived
// while a copy stayed in sessions/) would count its usage twice. The
// largest wins, then the last path.
func distinct(paths []string, metas map[string]meta) []string {
	best := map[string]string{}
	size := map[string]int64{}
	for _, p := range paths {
		id := metas[p].ID
		var n int64
		if info, err := os.Stat(p); err == nil {
			n = info.Size()
		}
		if b, ok := best[id]; !ok || n > size[b] || (n == size[b] && p > b) {
			best[id] = p
		}
		size[p] = n
	}
	var out []string
	for _, p := range paths {
		if best[metas[p].ID] == p {
			out = append(out, p)
		}
	}
	return out
}

// read reads the rollout at path into s and returns what it says about
// its thread.
func (s *session) read(ctx context.Context, path string, m meta) (*thread, error) {
	t := &thread{path: path, id: m.ID, sub: m.Parent != ""}
	metaSeen := false
	err := eachRecord(ctx, path, func(r *record) bool {
		at := r.time()
		switch r.Type {
		case "session_meta":
			var p sessionMeta
			if json.Unmarshal(r.Payload, &p) != nil || or(p.ID, p.SessionID) != t.id {
				return true
			}
			metaSeen = true
			if ts, err := time.Parse(time.RFC3339Nano, p.Timestamp); err == nil {
				at = ts
			}
			if t.started.IsZero() || (!at.IsZero() && at.Before(t.started)) {
				t.started = at
			}
			if p.Cwd != "" {
				t.cwd = p.Cwd
			}
			if p.Git != nil {
				if p.Git.Branch != "" && p.Git.Branch != "HEAD" {
					t.branch = p.Git.Branch
				}
				if repo, ok := gitrepo.NormalizeRemote(p.Git.RepositoryURL); ok {
					t.repo = repo
				}
			}
			return true
		case "turn_context":
			var p turnContext
			if json.Unmarshal(r.Payload, &p) == nil && p.Model != "" {
				t.setModel(&t.ctxModel, p.Model)
			}
		case "world_state":
			var p worldState
			if json.Unmarshal(r.Payload, &p) == nil {
				if m := or(p.State.Model, p.State.CollaborationMode.Model); m != "" {
					t.setModel(&t.worldModel, m)
				}
			}
		case "token_usage_record":
			var p tokenUsageRecord
			if json.Unmarshal(r.Payload, &p) == nil && p.Usage != nil && (p.ThreadID == "" || p.ThreadID == t.id) {
				t.records = true
				if p.ResponseID == "" || !s.responses[p.ResponseID] {
					if p.ResponseID != "" {
						s.responses[p.ResponseID] = true
					}
					s.add(t, p.Usage.point(at, t.model()))
				}
			}
		case "event_msg":
			var p eventMsg
			if json.Unmarshal(r.Payload, &p) == nil {
				s.event(t, at, &p)
				if p.Type == "patch_apply_begin" || p.Type == "patch_apply_end" {
					files := make([]string, 0, len(p.Changes))
					for f := range p.Changes {
						files = append(files, f)
					}
					sort.Strings(files)
					for _, f := range files {
						t.digest.AddFile(f)
					}
				}
			}
		case "response_item":
			var p responseItem
			if json.Unmarshal(r.Payload, &p) == nil {
				t.item(at, &p)
			}
		}
		s.conversation = true
		if at.After(t.lastAt) {
			t.lastAt = at
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	t.closeTurn(s, t.lastAt, nil)
	model := or(t.firstModel, unknownModel)
	for _, i := range t.pending {
		s.usage[i].Model = model
	}
	if metaSeen && !t.started.IsZero() && (s.started.IsZero() || t.started.Before(s.started)) {
		s.started = t.started
	}
	return t, nil
}

// item adds a response_item to the thread's digest: the first prompt the
// user typed, assistant texts, and the files apply_patch edits.
func (t *thread) item(at time.Time, it *responseItem) {
	switch {
	case it.Type == "message" && it.Role == "user":
		var typedTexts []string
		for _, text := range it.texts("input_text") {
			if typed(text) {
				t.digest.AddPrompt(text)
				typedTexts = append(typedTexts, strings.TrimSpace(text))
			}
		}
		if len(typedTexts) > 0 {
			t.digest.Turns++
			t.turns = append(t.turns, scanner.Turn{
				Number: len(t.turns) + 1,
				At:     at.UTC(),
				Prompt: scanner.FormatTurnPrompt(strings.Join(typedTexts, " ")),
				Branch: t.branch,
			})
		}
	case it.Type == "message" && it.Role == "assistant":
		for _, text := range it.texts("output_text") {
			t.digest.AddText(text)
		}
	case it.Name == "apply_patch":
		patch := it.Input
		if it.Type == "function_call" {
			var args struct {
				Input string `json:"input"`
			}
			if json.Unmarshal([]byte(it.Arguments), &args) == nil {
				patch = args.Input
			}
		}
		for _, f := range patchFiles(patch) {
			t.digest.AddFile(f)
		}
	}
}

// typed reports whether a user message is what the user typed, not the
// environment context or instructions Codex sends as user messages.
func typed(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && !strings.HasPrefix(text, "<") && !strings.HasPrefix(text, "# AGENTS.md")
}

// setModel sets *slot, remembering the thread's first model for usage
// logged before it.
func (t *thread) setModel(slot *string, m string) {
	*slot = m
	if t.firstModel == "" {
		t.firstModel = m
	}
}

func (s *session) add(t *thread, p scanner.UsagePoint) {
	if p.Model == "" {
		t.pending = append(t.pending, len(s.usage))
	}
	s.usage = append(s.usage, p)
}

// event reads an event_msg: token_count ticks (only until the rollout has
// a token_usage_record, which logs the same responses) and turn bounds.
func (s *session) event(t *thread, at time.Time, p *eventMsg) {
	switch p.Type {
	case "token_count":
		if p.Info == nil || p.Info.Total == nil {
			return
		}
		total := *p.Info.Total
		if total == t.total {
			return
		}
		delta := total.sub(t.total)
		if delta.negative() {
			// The running total was reset: the tick's own usage is the
			// response's.
			delta = total
			if p.Info.Last != nil {
				delta = *p.Info.Last
			}
		}
		t.total = total
		if !t.records {
			s.add(t, delta.point(at, t.model()))
		}
	case "task_started":
		t.closeTurn(s, t.lastAt, nil)
		t.turnStart, t.turnOpen = at, true
	case "task_complete":
		t.closeTurn(s, at, p.DurationMs)
	case "turn_aborted":
		t.closeTurn(s, at, nil)
	}
}

// closeTurn ends the open turn at end: its runtime is the harness's
// duration when given, else the span since it started, and counts toward
// the model it ran on. Subagents add no runtime: they run within their
// parent's turns.
func (t *thread) closeTurn(s *session, end time.Time, duration *int64) {
	open := t.turnOpen
	t.turnOpen = false
	if t.sub || (!open && duration == nil) {
		return
	}
	var ms int64
	switch {
	case duration != nil:
		ms = *duration
	case !t.turnStart.IsZero() && !end.IsZero():
		ms = end.Sub(t.turnStart).Milliseconds()
	}
	if ms <= 0 {
		return
	}
	s.add(t, scanner.UsagePoint{At: end, Model: t.model(), RuntimeMs: ms})
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
