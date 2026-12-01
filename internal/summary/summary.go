// Package summary writes the handoff summary of a session when it ends
// (ADR 0020): a short, redacted text built by a heuristic from what the
// session said, or, with [summary] mode = "llm", by an LLM from the same
// redacted digest (ADR 0029), recorded as summary.written for the next
// session to pick up and for search.
package summary

import (
	"context"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/redact"
	"github.com/allanclempe/skein/internal/scanner"
)

// Sources of the summaries this package writes.
const (
	SourceHeuristic = "heuristic"
	SourceLLM       = "llm"
)

// Debounce is how long after a summary the Stop worker waits before
// writing another one for the same session.
const Debounce = time.Minute

// Generator writes a summary of at most max characters from a digest that
// is already redacted.
type Generator interface {
	// Source is the summary.written source of what it writes.
	Source() string
	// Generate returns the summary; an error leaves the session to the
	// heuristic.
	Generate(ctx context.Context, d Digest, max int) (string, error)
}

// Heuristic is the offline Generator of ADR 0020.
type Heuristic struct{}

// Source is SourceHeuristic.
func (Heuristic) Source() string { return SourceHeuristic }

// Generate composes the summary from d; it never fails.
func (Heuristic) Generate(_ context.Context, d Digest, max int) (string, error) {
	return redact.Text(heuristic(d, max)), nil
}

// Redacted is the digest of d with every part redacted: what a Generator
// is given, and the only part of a session an LLM is ever sent.
func Redacted(d *scanner.Digest) Digest {
	dg := Extract(d)
	dg.Title = redact.Text(dg.Title)
	for i, t := range dg.Last {
		dg.Last[i] = redact.Text(t)
	}
	for i, f := range dg.Files {
		dg.Files[i] = redact.Text(f)
	}
	return dg
}

// Text is the heuristic summary of d in at most max characters, redacted:
// the digest's parts are redacted before they are put together and cut,
// and the result again, so a secret cut in half by truncation never leaks.
// It is "" when d says nothing to summarize.
func Text(d *scanner.Digest, max int) string {
	s, _ := Heuristic{}.Generate(context.Background(), Redacted(d), max)
	return s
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
	// Manual is `skein summarize`: whenever the summary is missing or
	// out of date, idle or not.
	Manual
)

// usesLLM reports whether t may ask the LLM: never on Stop, which runs
// after every turn of a live session.
func (t Trigger) usesLLM() bool { return t != Stop }

// Policy decides when a summary is written, from the [summary] settings.
type Policy struct {
	Config config.Summary
	// LLM writes the summaries of mode "llm"; nil writes only heuristic
	// ones. New sets it from Config.
	LLM Generator
	// Log receives why an LLM summary fell back to the heuristic; never
	// the digest or the summary. nil logs nothing.
	Log func(format string, args ...any)
	// Now is time.Now, replaced in tests.
	Now func() time.Time
}

// New returns the policy of cfg: with an LLM generator only when mode is
// "llm" (an API key in the environment alone never enables one).
func New(cfg config.Summary, log func(format string, args ...any)) Policy {
	p := Policy{Config: cfg, Log: log}
	if cfg.LLM() {
		p.LLM = NewLLM(cfg, nil)
	}
	return p
}

// Func returns the scanner.SummaryFunc of t, or nil when summaries are
// off. It writes only heuristic summaries: Funcs adds the LLM's.
func (p Policy) Func(t Trigger) scanner.SummaryFunc {
	f, _ := Policy{Config: p.Config, Now: p.Now}.Funcs(t)
	return f
}

// Funcs returns the scanner.SummaryFunc of t and, when an LLM may write
// t's summaries, the scanner.SummaryPrepareFunc that asks it before the
// store lock is taken; both nil when summaries are off.
//
// The decision writes a heuristic summary when the text differs from the
// thread's current one, unless the current one is not a heuristic summary
// (an LLM's is never overwritten by the heuristic), and defers it when
// the Stop worker wrote one less than Debounce ago or, on a scan, while
// the session's files changed less than idle_minutes ago. When the LLM
// answered for the session, its summary is written instead, over no
// summary, a heuristic one, or an LLM one older than the session's last
// change; when it failed, the heuristic decides.
func (p Policy) Funcs(t Trigger) (scanner.SummaryFunc, scanner.SummaryPrepareFunc) {
	if !p.Config.Enabled() {
		return nil, nil
	}
	if p.LLM == nil || !t.usesLLM() {
		return func(rep scanner.SessionReport, have *index.Summary) scanner.SummaryDecision {
			return p.decide(t, rep, have, "")
		}, nil
	}
	asked := map[[2]string]string{}
	decide := func(rep scanner.SessionReport, have *index.Summary) scanner.SummaryDecision {
		return p.decide(t, rep, have, asked[[2]string{rep.Harness, rep.Session}])
	}
	prepare := func(ctx context.Context, rep scanner.SessionReport, have *index.Summary) {
		k := [2]string{rep.Harness, rep.Session}
		if _, ok := asked[k]; ok || !p.wantsLLM(t, rep, have) {
			return
		}
		text, err := p.LLM.Generate(ctx, Redacted(rep.Digest), p.Config.Max())
		if err != nil {
			p.logf("summary of %s session %s: %s failed, the heuristic writes it: %v", rep.Harness, rep.Session, p.LLM.Source(), err)
			return
		}
		asked[k] = text
	}
	return decide, prepare
}

func (p Policy) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log(format, args...)
	}
}

func (p Policy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// wantsLLM reports whether t asks the LLM for rep's summary, given the
// thread's current one: t may, the session is idle on a scan, and its
// summary is not an up-to-date LLM one (needsLLM).
func (p Policy) wantsLLM(t Trigger, rep scanner.SessionReport, have *index.Summary) bool {
	return t.usesLLM() && !p.held(t, rep, have) && needsLLM(rep, have)
}

// needsLLM reports whether an LLM summary of rep is still to be written:
// the session has a digest, and no summary, a heuristic one, or an LLM one
// older than its files.
func needsLLM(rep scanner.SessionReport, have *index.Summary) bool {
	switch {
	case rep.Digest == nil:
		return false
	case have == nil || have.Source == SourceHeuristic:
		return true
	case have.Source == SourceLLM:
		return stale(have, rep)
	}
	return false
}

// stale reports whether have was written before rep's files last changed.
func stale(have *index.Summary, rep scanner.SessionReport) bool {
	ts, err := hlc.Parse(have.HLC)
	return err == nil && !rep.ModTime.IsZero() && time.UnixMilli(ts.WallMs).Before(rep.ModTime.Truncate(time.Millisecond))
}

// held reports whether t holds a new summary back: a Stop within
// Debounce of the last one, or a scan of a session active within
// idle_minutes.
func (p Policy) held(t Trigger, rep scanner.SessionReport, have *index.Summary) bool {
	now := p.now()
	switch t {
	case Stop:
		if have != nil {
			if ts, err := hlc.Parse(have.HLC); err == nil && now.Sub(time.UnixMilli(ts.WallMs)) < Debounce {
				return true
			}
		}
	case Scan:
		idle := time.Duration(p.Config.Idle()) * time.Minute
		if !rep.ModTime.IsZero() && now.Sub(rep.ModTime) < idle {
			return true
		}
	}
	return false
}

// decide is t's decision on rep, given the thread's current summary and
// the LLM's text for it ("" when it was not asked or failed).
func (p Policy) decide(t Trigger, rep scanner.SessionReport, have *index.Summary, llm string) scanner.SummaryDecision {
	if llm != "" && p.wantsLLM(t, rep, have) {
		if have != nil && have.Text == llm {
			return scanner.SummaryDecision{}
		}
		return scanner.SummaryDecision{Write: &event.SummaryWrittenData{
			Harness: rep.Harness, Session: rep.Session, Text: llm, Source: p.LLM.Source(),
		}}
	}
	// With an LLM, a Stop whose session still needs its LLM summary keeps
	// the transcript out of the scan cache, so SessionEnd or the next scan
	// reads it again, even with no turn since.
	var dec scanner.SummaryDecision
	dec.Defer = p.LLM != nil && !t.usesLLM() && needsLLM(rep, have)
	if rep.Digest == nil || (have != nil && have.Source != SourceHeuristic) {
		return dec
	}
	text := Text(rep.Digest, p.Config.Max())
	if text == "" || (have != nil && have.Text == text) {
		return dec
	}
	if p.held(t, rep, have) {
		return scanner.SummaryDecision{Defer: true}
	}
	dec.Write = &event.SummaryWrittenData{
		Harness: rep.Harness, Session: rep.Session, Text: text, Source: SourceHeuristic,
	}
	return dec
}
