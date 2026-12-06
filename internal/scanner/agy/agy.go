// Package agy reads Antigravity CLI (agy) conversations (ADR 0039): the
// JSONL transcript agy writes for each one under
// ~/.gemini/antigravity-cli/brain/<conversation>/.system_generated/logs,
// and, for where it ran, agy's conversation summaries database and prompt
// history beside it.
package agy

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

// ParserVersion is bumped whenever parsing changes what a transcript
// reports, so the next scan re-parses every file.
const ParserVersion = 1

// unknownModel names the model of usage logged without one.
const unknownModel = "unknown"

// Transcript file names in a conversation's logs directory: the full one
// is preferred, the other (tool arguments encoded twice) read when it is
// the only one.
const (
	FullTranscript = "transcript_full.jsonl"
	Transcript     = "transcript.jsonl"
)

// ErrNoSession is returned by ParseSession for a transcript without a
// conversation in it: no step, no timestamp, or no known absolute working
// directory.
var ErrNoSession = errors.New("no Antigravity CLI conversation in transcript")

func init() { scanner.Sources.Register(Source{}) }

// Source is the "agy" scan source.
type Source struct{}

// Name implements scanner.Source.
func (Source) Name() string { return event.HarnessAgy }

// AppDataDir is the Antigravity CLI's data directory,
// ~/.gemini/antigravity-cli; agy has no variable that moves it.
func AppDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "antigravity-cli"), nil
}

// DefaultRoots is the brain directory of AppDataDir, which holds one
// directory per conversation.
func (Source) DefaultRoots() []string {
	app, err := AppDataDir()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(app, "brain")}
}

// Scan implements scanner.Source. Each root is a brain directory, whose
// parent holds the summaries database. A conversation and the subagents
// it spawned are one group, parsed together when any transcript changed.
func (Source) Scan(ctx context.Context, sc *scanner.Scope) error {
	for _, root := range sc.Roots {
		found, err := transcripts(root)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			continue
		}
		convos, read, err := readConvos(ctx, filepath.Dir(root))
		if err != nil {
			return err
		}
		groups := map[string][]string{}
		for id, path := range found {
			key := rootOf(id, convos)
			groups[key] = append(groups[key], path)
		}
		err = scanner.ParseGroups(ctx, sc, ParserVersion, groups, func(key string, paths []string) ([]scanner.SessionReport, error) {
			rep, err := parse(ctx, key, paths, convos)
			return groupResult(rep, err, read, convos[key].Known)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// groupResult is what a scan does with a session's parse: read is whether
// agy's database could be read, known whether it has the conversation.
// The session is read again next scan while the database may still place
// it (it lacks the conversation yet, or could not be read); one it has
// without a workspace is left as it is.
func groupResult(rep scanner.SessionReport, err error, read, known bool) ([]scanner.SessionReport, error) {
	switch {
	case errors.Is(err, ErrNoSession) && (!read || !known):
		return nil, scanner.ErrNotYet
	case errors.Is(err, ErrNoSession):
		return nil, nil
	case err != nil:
		return nil, err
	case !read || !known:
		return []scanner.SessionReport{rep}, scanner.ErrNotYet
	}
	return []scanner.SessionReport{rep}, nil
}

// transcripts returns the transcript of each conversation in the brain
// directory root, by conversation id. A missing root, or one that is not
// a directory (a --path naming a file), holds none.
func transcripts(root string) (map[string]string, error) {
	if info, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil, nil
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if p, ok := transcriptOf(filepath.Join(root, e.Name())); ok {
			out[e.Name()] = p
		}
	}
	return out, nil
}

// transcriptOf returns the transcript in the conversation directory dir.
func transcriptOf(dir string) (string, bool) {
	logs := filepath.Join(dir, ".system_generated", "logs")
	for _, name := range []string{FullTranscript, Transcript} {
		p := filepath.Join(logs, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p, true
		}
	}
	return "", false
}

// layout splits the path of a transcript into its conversation id and its
// brain directory, and returns the transcript skein reads for it: the full
// one when it exists.
func layout(path string) (id, brain, transcript string, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", "", err
	}
	logs := filepath.Dir(abs)
	gen := filepath.Dir(logs)
	conv := filepath.Dir(gen)
	if filepath.Base(logs) != "logs" || filepath.Base(gen) != ".system_generated" {
		return "", "", "", fmt.Errorf("%s: %w: not in a conversation's .system_generated/logs", abs, ErrNoSession)
	}
	transcript = abs
	if full := filepath.Join(logs, FullTranscript); full != abs {
		if info, err := os.Stat(full); err == nil && info.Mode().IsRegular() {
			transcript = full
		}
	}
	return filepath.Base(conv), filepath.Dir(conv), transcript, nil
}

// ParseSession reads the conversation of the transcript at path (either
// file of its logs directory), with the subagents it spawned, for callers
// that need complete usage. When agy's database cannot be read it reports
// no session (ErrNoSession), so nothing records partial subagent usage.
func ParseSession(ctx context.Context, path string) (scanner.SessionReport, error) {
	return parseSession(ctx, path, true)
}

// ParseSessionForWorker is ParseSession for the detached hook worker: when
// agy's database is readable but does not have a row for the conversation
// yet (cwd came only from history.jsonl), it returns the report together
// with scanner.ErrNotYet so the worker records usage without caching the
// transcript in scan-state.json.
func ParseSessionForWorker(ctx context.Context, path string) (scanner.SessionReport, error) {
	key, paths, convos, err := sessionGroup(ctx, path, true)
	if err != nil {
		return scanner.SessionReport{}, err
	}
	rep, err := parse(ctx, key, paths, convos)
	if err != nil {
		return scanner.SessionReport{}, err
	}
	if !convos[key].Known {
		return rep, scanner.ErrNotYet
	}
	return rep, nil
}

// ParseTranscript is ParseSession for callers that want what the
// transcripts say (turns, edited files) whatever the state of agy's
// database, as the inbox does: an unreadable database only leaves out
// what it would have added.
func ParseTranscript(ctx context.Context, path string) (scanner.SessionReport, error) {
	return parseSession(ctx, path, false)
}

func parseSession(ctx context.Context, path string, strict bool) (scanner.SessionReport, error) {
	key, paths, convos, err := sessionGroup(ctx, path, strict)
	if err != nil {
		return scanner.SessionReport{}, err
	}
	return parse(ctx, key, paths, convos)
}

// SessionFiles returns the transcripts ParseSession reads for the
// conversation of the transcript at path, in lexical order.
func SessionFiles(ctx context.Context, path string) ([]string, error) {
	_, paths, _, err := sessionGroup(ctx, path, true)
	return paths, err
}

// TranscriptFiles is SessionFiles for lenient callers (such as turns and
// split inspection) that read transcripts even when agy's database cannot
// be read.
func TranscriptFiles(ctx context.Context, path string) ([]string, error) {
	_, paths, _, err := sessionGroup(ctx, path, false)
	return paths, err
}

// sessionGroup finds the session of the transcript at path: its key, its
// transcripts in lexical order and agy's records. strict fails it with
// ErrNoSession when agy's database cannot be read.
func sessionGroup(ctx context.Context, path string, strict bool) (string, []string, map[string]convo, error) {
	id, brain, transcript, err := layout(path)
	if err != nil {
		return "", nil, nil, err
	}
	if _, err := os.Stat(transcript); errors.Is(err, fs.ErrNotExist) {
		// agy writes it after the hook: nothing to record yet.
		return "", nil, nil, fmt.Errorf("%s: %w", transcript, ErrNoSession)
	} else if err != nil {
		return "", nil, nil, err
	}
	found, err := transcripts(brain)
	if err != nil {
		return "", nil, nil, err
	}
	if found == nil {
		found = map[string]string{}
	}
	found[id] = transcript
	convos, read, err := readConvos(ctx, filepath.Dir(brain))
	if err != nil {
		return "", nil, nil, err
	}
	if strict && !read {
		// Without agy's database the session's subagents and branch are
		// unknown: leave it to the next worker or scan rather than cache
		// a partial read.
		return "", nil, nil, fmt.Errorf("%s: %w: agy's %s could not be read", transcript, ErrNoSession, SummariesFile)
	}
	key := rootOf(id, convos)
	var paths []string
	for cid, p := range found {
		if rootOf(cid, convos) == key {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return key, paths, convos, nil
}

// ErrNoTranscript is returned by FindTranscript when no conversation
// directory holds a transcript for the session.
var ErrNoTranscript = errors.New("no Antigravity CLI transcript for the conversation")

// FindTranscript returns the transcript of the conversation with id
// session in the brain directories roots (DefaultRoots when nil), for
// hooks whose input names none.
func FindTranscript(session string, roots []string) (string, error) {
	if session == "" || session == "." || session == ".." || strings.ContainsAny(session, `/\`) {
		return "", fmt.Errorf("%w %q", ErrNoTranscript, session)
	}
	if roots == nil {
		roots = Source{}.DefaultRoots()
	}
	for _, root := range roots {
		if p, ok := transcriptOf(filepath.Join(root, session)); ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w %q", ErrNoTranscript, session)
}

// rootOf is the conversation id's session: the conversation no other
// spawned, up its parents.
func rootOf(id string, convos map[string]convo) string {
	seen := map[string]bool{}
	for {
		c, ok := convos[id]
		if !ok || c.Parent == "" || c.Parent == id || seen[c.Parent] {
			return id
		}
		seen[id] = true
		id = c.Parent
	}
}

// step is one line of a transcript; content is decoded only for the steps
// skein reads.
type step struct {
	Index      *int64          `json:"step_index"`
	Source     string          `json:"source"`
	Type       string          `json:"type"`
	CreatedAt  string          `json:"created_at"`
	Content    json.RawMessage `json:"content"`
	Model      string          `json:"model"`
	Input      int64           `json:"input_tokens"`
	CacheRead  int64           `json:"cache_read_tokens"`
	Output     int64           `json:"output_tokens"`
	ToolCalls  []toolCall      `json:"tool_calls"`
	createdAt  time.Time
	hasCreated bool
}

type toolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// Step types skein reads.
const (
	stepUser    = "USER_INPUT"
	stepPlanner = "PLANNER_RESPONSE"
	// sourceUser is the source of what the user typed, as opposed to steps
	// agy queued itself.
	sourceUser = "USER_EXPLICIT"
)

// thread is what one transcript says about its conversation.
type thread struct {
	id      string
	path    string
	sub     bool
	started time.Time
	steps   int
	model   string // the latest planner response's model
	usage   []scanner.UsagePoint
	turns   []scanner.Turn
	// the open turn: from a prompt to the last step before the next one.
	turnStart, turnEnd time.Time
	turnOpen           bool
	digest             scanner.Digest
}

// parse reads the session named key from paths, the transcripts of it and
// its subagents.
func parse(ctx context.Context, key string, paths []string, convos map[string]convo) (scanner.SessionReport, error) {
	var (
		main    *thread
		threads []*thread
	)
	for _, p := range paths {
		id, _, _, err := layout(p)
		if err != nil {
			return scanner.SessionReport{}, err
		}
		t := &thread{id: id, path: p, sub: id != key}
		if err := t.read(ctx); err != nil {
			return scanner.SessionReport{}, fmt.Errorf("%s: %w", p, err)
		}
		threads = append(threads, t)
		if !t.sub {
			main = t
		}
	}
	if main == nil || main.steps == 0 {
		return scanner.SessionReport{}, fmt.Errorf("%s: %w", key, ErrNoSession)
	}
	c := convos[key]
	started := main.started
	if started.IsZero() {
		started = c.Created
	}
	cwd := c.Cwd
	if !filepath.IsAbs(cwd) || started.IsZero() {
		return scanner.SessionReport{}, fmt.Errorf("%s: %w", key, ErrNoSession)
	}
	rep := scanner.SessionReport{
		Harness: event.HarnessAgy, Session: key, Cwd: cwd, StartedAt: started,
		Path: main.path,
	}
	if c.Branch != "" && c.Branch != "HEAD" {
		rep.Branch = c.Branch
	}
	if repo, ok := gitrepo.NormalizeRemote(c.Remote); ok {
		rep.Repo = repo
	}
	for _, t := range threads {
		rep.Usage = append(rep.Usage, t.usage...)
	}
	sort.SliceStable(rep.Usage, func(i, j int) bool { return rep.Usage[i].At.Before(rep.Usage[j].At) })
	if len(main.turns) > 0 {
		turns := make([]scanner.Turn, len(main.turns))
		copy(turns, main.turns)
		if rep.Branch != "" {
			for i := range turns {
				if turns[i].Branch == "" {
					turns[i].Branch = rep.Branch
				}
			}
		}
		rep.Turns = turns
	}
	d := main.digest
	if d.Title == "" {
		d.Title = c.Title
	}
	rep.Digest = &d
	return rep, nil
}

// read reads the thread's transcript: per-call usage from planner
// responses, once per step index, and turns from prompt to prompt.
func (t *thread) read(ctx context.Context) error {
	seen := map[int64]bool{}
	err := eachStep(ctx, t.path, func(s *step) {
		t.steps++
		if s.hasCreated && (t.started.IsZero() || s.createdAt.Before(t.started)) {
			t.started = s.createdAt
		}
		switch s.Type {
		case stepUser:
			if s.Source == sourceUser {
				t.closeTurn()
				if s.hasCreated {
					t.turnStart, t.turnEnd, t.turnOpen = s.createdAt, s.createdAt, true
				}
				if text := prompt(s.Content); text != "" {
					t.digest.AddPrompt(text)
					t.digest.Turns++
					if !t.sub {
						var at time.Time
						if s.hasCreated {
							at = s.createdAt
						}
						t.turns = append(t.turns, scanner.Turn{
							Number: len(t.turns) + 1,
							At:     at,
							Prompt: scanner.FormatTurnPrompt(text),
						})
					}
				}
			}
		case stepPlanner:
			if s.Model != "" {
				t.model = s.Model
			}
			if s.Index != nil && seen[*s.Index] {
				break
			}
			// A step is spent once it records usage, so a copy logged
			// before its tokens were known does not hide them.
			if s.Input > 0 || s.Output > 0 || s.CacheRead > 0 {
				if s.Index != nil {
					seen[*s.Index] = true
				}
				t.usage = append(t.usage, scanner.UsagePoint{
					At: s.createdAt, Model: or(s.Model, t.model, unknownModel),
					Input: max(0, s.Input), Output: max(0, s.Output), CacheRead: max(0, s.CacheRead),
				})
			}
			var text string
			if json.Unmarshal(s.Content, &text) == nil {
				t.digest.AddText(text)
			}
			for _, tc := range s.ToolCalls {
				if f := editedFile(tc); f != "" {
					t.digest.AddFile(f)
				}
			}
		}
		if t.turnOpen && s.hasCreated && s.createdAt.After(t.turnEnd) {
			t.turnEnd = s.createdAt
		}
	})
	if err != nil {
		return err
	}
	t.closeTurn()
	return nil
}

// closeTurn ends the open turn: its runtime is the span from the prompt
// to the turn's last step, on the model of the turn's last response.
// Subagents add no runtime: they run within their parent's turns.
func (t *thread) closeTurn() {
	open := t.turnOpen
	t.turnOpen = false
	if !open || t.sub {
		return
	}
	if ms := t.turnEnd.Sub(t.turnStart).Milliseconds(); ms > 0 {
		t.usage = append(t.usage, scanner.UsagePoint{At: t.turnEnd, Model: or(t.model, unknownModel), RuntimeMs: ms})
	}
}

// prompt returns what the user typed in a USER_INPUT's content: the text
// of its <USER_REQUEST>, without the metadata agy appends.
func prompt(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return UserRequest(text)
}

// UserRequest returns the text inside a <USER_REQUEST> element of text,
// or text itself when it has none.
func UserRequest(text string) string {
	if _, rest, ok := strings.Cut(text, "<USER_REQUEST>"); ok {
		if req, _, ok := strings.Cut(rest, "</USER_REQUEST>"); ok {
			return strings.TrimSpace(req)
		}
	}
	return strings.TrimSpace(text)
}

// editedFile returns the file a write_file or edit_file call edits.
func editedFile(tc toolCall) string {
	if tc.Name != "write_file" && tc.Name != "edit_file" {
		return ""
	}
	var args struct {
		Path       string `json:"Path"`
		TargetFile string `json:"TargetFile"`
	}
	if json.Unmarshal(tc.Args, &args) != nil {
		return ""
	}
	p := or(args.Path, args.TargetFile)
	// transcript.jsonl encodes arguments twice: "\"/path\"".
	var inner string
	if strings.HasPrefix(p, `"`) && json.Unmarshal([]byte(p), &inner) == nil {
		p = inner
	}
	return strings.TrimSpace(p)
}

// eachStep calls fn with each step of the transcript at path, in order.
// Lines of any length are read whole; lines that are not a JSON step (a
// truncated last line) are skipped.
func eachStep(ctx context.Context, path string, fn func(*step)) error {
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
			var s step
			if json.Unmarshal(line, &s) == nil && s.Type != "" {
				if at, perr := time.Parse(time.RFC3339Nano, s.CreatedAt); perr == nil {
					s.createdAt, s.hasCreated = at.UTC(), true
				}
				fn(&s)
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

func or(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
