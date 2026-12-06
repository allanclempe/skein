package hooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/scanner/agy"
	"github.com/allanclempe/skein/internal/scanner/claude"
	"github.com/allanclempe/skein/internal/scanner/codex"
)

// transcripts is how one harness's sessions are read from disk: the scan
// source sharing the cache, the files of a session, its parse, and how to
// find its transcript when the hook input names none.
type transcripts struct {
	source  string
	version int
	files   func(ctx context.Context, path string) ([]string, error)
	parse   func(ctx context.Context, path string) (scanner.SessionReport, error)
	// parseWorker, when non-nil, is used by recordUsage and may return
	// scanner.ErrNotYet alongside a report to skip caching the file.
	parseWorker func(ctx context.Context, path string) (scanner.SessionReport, error)
	// filesLenient and parseLenient, when non-nil, are used by ReadTranscript
	// for read-only callers (such as turns/split lookup) that never write usage.
	filesLenient func(ctx context.Context, path string) ([]string, error)
	parseLenient func(ctx context.Context, path string) (scanner.SessionReport, error)
	// noSession is the parse error of a transcript with nothing to record
	// yet.
	noSession error
	// find returns the transcript of a session; nil when the harness always
	// names it.
	find func(session string) (string, error)
	// settle is how long a worker waits before reading the transcript, for
	// harnesses that write it after the hook that starts the worker (agy
	// writes it after Stop).
	settle time.Duration
}

var transcriptsOf = map[string]transcripts{
	event.HarnessClaude: {
		source: claude.Source{}.Name(), version: claude.ParserVersion,
		files:     func(_ context.Context, path string) ([]string, error) { return claude.SessionFiles(path) },
		parse:     claude.ParseSession,
		noSession: claude.ErrNoSession,
	},
	event.HarnessCodex: {
		source: codex.Source{}.Name(), version: codex.ParserVersion,
		files:     codex.SessionFiles,
		parse:     codex.ParseSession,
		noSession: codex.ErrNoSession,
		find:      func(session string) (string, error) { return codex.FindRollout(session, nil) },
	},
	event.HarnessAgy: {
		source: agy.Source{}.Name(), version: agy.ParserVersion,
		files:        agy.SessionFiles,
		parse:        agy.ParseSession,
		parseWorker:  agy.ParseSessionForWorker,
		filesLenient: agy.TranscriptFiles,
		parseLenient: agy.ParseTranscript,
		noSession:    agy.ErrNoSession,
		find:         func(session string) (string, error) { return agy.FindTranscript(session, nil) },
		settle:       3 * time.Second,
	},
}

// settle waits for the harness's transcript to be written, as long as ctx
// allows.
func settle(ctx context.Context, harness string) error {
	t, ok := transcriptsOf[harness]
	if !ok || t.settle <= 0 {
		return nil
	}
	timer := time.NewTimer(t.settle)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// canFindTranscript reports whether a worker can record in's usage: its
// input names the transcript, or the harness can find it by session id.
func canFindTranscript(in HookInput) bool {
	if in.TranscriptPath != "" {
		return true
	}
	t, ok := transcriptsOf[in.Harness]
	return ok && t.find != nil && in.SessionID != ""
}

// UsageResult is what RecordUsage did.
type UsageResult struct {
	// Unchanged: every file of the session was parsed before in its
	// current state (size and modification time), so nothing was read.
	Unchanged bool `json:"unchanged"`
	// Events counts the events written: thread.seen and usage.reported.
	Events         int `json:"events"`
	ThreadsSeen    int `json:"thread_seen"`
	UsageReported  int `json:"usage_reported"`
	SummaryWritten int `json:"summary_written"`
	// SummaryDeferred: a new summary was held back (debounced); the
	// session's files are left out of the scan cache so a later worker or
	// scan reads them again.
	SummaryDeferred bool `json:"summary_deferred"`
}

// RecordUsage brings the log up to date with the usage of in's session,
// read from its transcript (found by session id when the input names
// none and the harness allows it, as Codex does): per model, split at the thread's
// segment.started boundaries (wall time of their HLC), written as
// usage.reported only for the (segment, model) totals that changed. The
// diff is the scanner runner's, so a hook and `skein scan` never disagree,
// and both share the scan cache: a session whose files all have the size
// and modification time last parsed is skipped without reading them, and
// what the hook parsed is not parsed again by the next scan.
//
// summarize, when not nil, adds the session's handoff summary to the same
// batch (ADR 0020); the transcript is parsed once for both. prepare, when
// not nil, asks the LLM for it before the store lock (ADR 0029).
func RecordUsage(ctx context.Context, d *Data, in HookInput, summarize scanner.SummaryFunc, prepare scanner.SummaryPrepareFunc) (UsageResult, error) {
	return recordUsage(ctx, d, in, summarize, prepare, true)
}

func recordUsage(ctx context.Context, d *Data, in HookInput, summarize scanner.SummaryFunc, prepare scanner.SummaryPrepareFunc, indexPrompts bool) (UsageResult, error) {
	t, ok := transcriptsOf[in.Harness]
	if !ok {
		return UsageResult{}, fmt.Errorf("no transcript parser for harness %q", in.Harness)
	}
	transcript := in.TranscriptPath
	if transcript == "" {
		if t.find == nil || in.SessionID == "" {
			return UsageResult{}, errors.New("no transcript path in the hook input")
		}
		var err error
		if transcript, err = t.find(in.SessionID); err != nil {
			return UsageResult{}, err
		}
	}
	source, version := t.source, t.version

	paths, err := t.files(ctx, transcript)
	switch {
	case errors.Is(err, t.noSession):
		// Nothing to record yet; a later run sees the transcript grow.
		return UsageResult{}, nil
	case err != nil:
		return UsageResult{}, err
	}
	cachePath := filepath.Join(d.Home, scanner.StateFile)
	cache, err := scanner.LoadCursorStore(cachePath)
	if err != nil {
		return UsageResult{}, err
	}
	// Stat before parsing: a file growing in between is parsed further
	// than its recorded state, so the next run parses it again rather than
	// skipping what it missed. Also compare segments_hash so a backdated
	// split re-partitions even when the transcript file itself is unchanged.
	segHash := ""
	if in.SessionID != "" {
		if _, err := d.Index.Sync(ctx, d.Store); err == nil {
			segHash, _ = d.Index.ThreadSegmentsHash(ctx, in.Harness, in.SessionID)
		}
	}
	states := make([]scanner.FileState, len(paths))
	unchanged := true
	for i, p := range paths {
		if states[i], err = scanner.StatFile(p, version); err != nil {
			return UsageResult{}, err
		}
		states[i].Session = in.SessionID
		states[i].SegmentsHash = segHash
		if f, ok := cache.File(source, p); !ok || f.Size != states[i].Size || f.MtimeNs != states[i].MtimeNs || f.ParserVersion != states[i].ParserVersion || f.SegmentsHash != segHash {
			unchanged = false
		}
	}
	if unchanged {
		return UsageResult{Unchanged: true}, nil
	}

	var out UsageResult
	parseFn := t.parse
	if t.parseWorker != nil {
		parseFn = t.parseWorker
	}
	rep, err := parseFn(ctx, transcript)
	notYet := errors.Is(err, scanner.ErrNotYet)
	switch {
	case errors.Is(err, t.noSession):
		// Nothing to record yet; a later run sees the transcript grow.
		return out, nil
	case err != nil && !notYet:
		return out, err
	}
	for _, st := range states {
		if mod := time.Unix(0, st.MtimeNs); mod.After(rep.ModTime) {
			rep.ModTime = mod
		}
	}
	// What the triage nudge (ADR 0024) and local search (ADR 0033) read:
	// turns, edited files, harness title and redacted prompts, kept locally.
	var hasLocal bool
	var localTime time.Time
	if info, err := os.Stat(transcript); err == nil && rep.Digest != nil {
		hasLocal, localTime = true, info.ModTime()
	}
	runner := scanner.NewRunner(d.Store, d.Index, d.Home)
	runner.Summarize, runner.Prepare = summarize, prepare
	res, err := runner.Report(ctx, []scanner.SessionReport{rep})
	if err != nil {
		return out, err
	}
	if hasLocal && rep.Session != "" {
		local := scanner.BuildThreadLocal(in.Harness, rep.Session, transcript, localTime, rep.Digest, indexPrompts)
		if err := d.Index.PutThreadLocal(ctx, local); err != nil {
			return out, err
		}
	}
	out.Events = res.Events
	for _, s := range res.Sources {
		out.ThreadsSeen += s.ThreadsSeen
		out.UsageReported += s.UsageReported
		out.SummaryWritten += s.SummaryWritten
	}
	if out.SummaryDeferred = len(res.Deferred) > 0; out.SummaryDeferred {
		return out, nil
	}
	if notYet {
		return out, nil
	}

	if rep.Session != "" {
		if h, err := d.Index.ThreadSegmentsHash(ctx, in.Harness, rep.Session); err == nil {
			for i := range states {
				states[i].Session = rep.Session
				states[i].SegmentsHash = h
			}
		}
	}
	// Reload the cache so what other workers or a scan saved meanwhile is
	// kept; losing a race only costs a re-parse.
	if cache, err = scanner.LoadCursorStore(cachePath); err != nil {
		return out, err
	}
	for i, p := range paths {
		cache.SetFile(source, p, states[i])
	}
	return out, cache.Save()
}

// ReadSession parses the transcript of harness's session strictly for its
// digest and usage (including subagents), as a worker or re-partitioner
// needs. ModTime is the latest modification time of the session's files.
func ReadSession(ctx context.Context, harness, session, path string) (scanner.SessionReport, error) {
	return readSession(ctx, harness, session, path, false)
}

// ReadTranscript parses the transcript of harness's session leniently for
// read-only callers (such as `skein thread turns` and turn-number lookup)
// that only need turns and timestamps from the transcript itself.
func ReadTranscript(ctx context.Context, harness, session, path string) (scanner.SessionReport, error) {
	return readSession(ctx, harness, session, path, true)
}

func readSession(ctx context.Context, harness, session, path string, lenient bool) (scanner.SessionReport, error) {
	t, ok := transcriptsOf[harness]
	if !ok {
		return scanner.SessionReport{}, fmt.Errorf("no transcript parser for harness %q", harness)
	}
	if path == "" {
		if t.find == nil || session == "" {
			return scanner.SessionReport{}, errors.New("no transcript path known")
		}
		var err error
		if path, err = t.find(session); err != nil {
			return scanner.SessionReport{}, err
		}
	}
	filesFn, parseFn := t.files, t.parse
	if lenient {
		if t.filesLenient != nil {
			filesFn = t.filesLenient
		}
		if t.parseLenient != nil {
			parseFn = t.parseLenient
		}
	}
	paths, err := filesFn(ctx, path)
	if err != nil {
		return scanner.SessionReport{}, err
	}
	rep, err := parseFn(ctx, path)
	if err != nil {
		return rep, err
	}
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && info.ModTime().After(rep.ModTime) {
			rep.ModTime = info.ModTime()
		}
	}
	return rep, nil
}

// IsNoSession reports whether err says a transcript holds no session yet.
func IsNoSession(err error) bool {
	for _, t := range transcriptsOf {
		if errors.Is(err, t.noSession) {
			return true
		}
	}
	return false
}
