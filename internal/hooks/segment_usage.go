package hooks

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/scanner/claude"
)

// UsageResult is what RecordUsage did.
type UsageResult struct {
	// Unchanged: every file of the session was parsed before in its
	// current state (size and modification time), so nothing was read.
	Unchanged bool `json:"unchanged"`
	// Events counts the events written: thread.seen and usage.reported.
	Events        int `json:"events"`
	ThreadsSeen   int `json:"thread_seen"`
	UsageReported int `json:"usage_reported"`
}

// RecordUsage brings the log up to date with the usage of in's session,
// read from its transcript: per model, split at the thread's
// segment.started boundaries (wall time of their HLC), written as
// usage.reported only for the (segment, model) totals that changed. The
// diff is the scanner runner's, so a hook and `skein scan` never disagree,
// and both share the scan cache: a session whose files all have the size
// and modification time last parsed is skipped without reading them, and
// what the hook parsed is not parsed again by the next scan.
func RecordUsage(ctx context.Context, d *Data, in HookInput) (UsageResult, error) {
	if in.TranscriptPath == "" {
		return UsageResult{}, errors.New("no transcript path in the hook input")
	}
	if in.Harness != event.HarnessClaude {
		return UsageResult{}, fmt.Errorf("no transcript parser for harness %q", in.Harness)
	}
	source, version := claude.Source{}.Name(), claude.ParserVersion

	paths, err := claude.SessionFiles(in.TranscriptPath)
	if err != nil {
		return UsageResult{}, err
	}
	cachePath := filepath.Join(d.Home, scanner.StateFile)
	cache, err := scanner.LoadCursorStore(cachePath)
	if err != nil {
		return UsageResult{}, err
	}
	// Stat before parsing: a file growing in between is parsed further
	// than its recorded state, so the next run parses it again rather than
	// skipping what it missed.
	states := make([]scanner.FileState, len(paths))
	unchanged := true
	for i, p := range paths {
		if states[i], err = scanner.StatFile(p, version); err != nil {
			return UsageResult{}, err
		}
		if f, ok := cache.File(source, p); !ok || f != states[i] {
			unchanged = false
		}
	}
	if unchanged {
		return UsageResult{Unchanged: true}, nil
	}

	var out UsageResult
	rep, err := claude.ParseSession(ctx, in.TranscriptPath)
	switch {
	case errors.Is(err, claude.ErrNoSession):
		// Nothing to record yet; a later run sees the transcript grow.
		return out, nil
	case err != nil:
		return out, err
	}
	res, err := scanner.NewRunner(d.Store, d.Index, d.Home).Report(ctx, []scanner.SessionReport{rep})
	if err != nil {
		return out, err
	}
	out.Events = res.Events
	for _, s := range res.Sources {
		out.ThreadsSeen += s.ThreadsSeen
		out.UsageReported += s.UsageReported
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
