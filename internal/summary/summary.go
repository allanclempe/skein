// Package summary writes the offline handoff summary of a session when it
// ends (ADR 0020): a short, redacted text built by a heuristic from what
// the session said, recorded as summary.written for the next session to
// pick up and for search.
package summary

import (
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/redact"
	"github.com/allanclempe/skein/internal/scanner"
)

// SourceHeuristic is the source of the summaries this package writes.
const SourceHeuristic = "heuristic"

// Debounce is how long after a summary the Stop worker waits before
// writing another one for the same session.
const Debounce = time.Minute

// Text is the summary of d in at most max characters, redacted: the
// digest's parts are redacted before they are put together and cut, and
// the result again, so a secret cut in half by truncation never leaks.
// It is "" when d says nothing to summarize.
func Text(d *scanner.Digest, max int) string {
	dg := Extract(d)
	dg.Title = redact.Text(dg.Title)
	for i, t := range dg.Last {
		dg.Last[i] = redact.Text(t)
	}
	for i, f := range dg.Files {
		dg.Files[i] = redact.Text(f)
	}
	return redact.Text(heuristic(dg, max))
}

// Trigger is what asks for a summary.
type Trigger int

// Triggers.
const (
	// Stop is the Stop hook's worker, after each turn: debounced.
	Stop Trigger = iota
	// End is the SessionEnd hook's worker.
	End
	// Scan is `skein scan`: only for sessions idle long enough.
	Scan
)

// Policy decides when a summary is written, from the [summary] settings.
type Policy struct {
	Config config.Summary
	// Now is time.Now, replaced in tests.
	Now func() time.Time
}

// Func returns the scanner.SummaryFunc of t, or nil when summaries are
// off. The function writes a heuristic summary when the text differs from
// the thread's current one, unless the current one is not a heuristic
// summary (an LLM's is never overwritten), and defers it when the Stop
// worker wrote one less than Debounce ago or, on a scan, while the
// session's files changed less than idle_minutes ago.
func (p Policy) Func(t Trigger) scanner.SummaryFunc {
	if !p.Config.Enabled() {
		return nil
	}
	return func(rep scanner.SessionReport, have *index.Summary) scanner.SummaryDecision {
		return p.decide(t, rep, have)
	}
}

func (p Policy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p Policy) decide(t Trigger, rep scanner.SessionReport, have *index.Summary) scanner.SummaryDecision {
	if rep.Digest == nil || (have != nil && have.Source != SourceHeuristic) {
		return scanner.SummaryDecision{}
	}
	text := Text(rep.Digest, p.Config.Max())
	if text == "" || (have != nil && have.Text == text) {
		return scanner.SummaryDecision{}
	}
	now := p.now()
	switch t {
	case Stop:
		if have != nil {
			if ts, err := hlc.Parse(have.HLC); err == nil && now.Sub(time.UnixMilli(ts.WallMs)) < Debounce {
				return scanner.SummaryDecision{Defer: true}
			}
		}
	case Scan:
		idle := time.Duration(p.Config.Idle()) * time.Minute
		if !rep.ModTime.IsZero() && now.Sub(rep.ModTime) < idle {
			return scanner.SummaryDecision{Defer: true}
		}
	}
	return scanner.SummaryDecision{Write: &event.SummaryWrittenData{
		Harness: rep.Harness, Session: rep.Session, Text: text, Source: SourceHeuristic,
	}}
}
