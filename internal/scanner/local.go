package scanner

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/redact"
)

const maxLocalTitleRunes = 160

// BuildThreadLocal turns a parsed session digest into the local-only facts
// stored in index.thread_local (ADR 0023, ADR 0033): edited files, turn
// count, redacted single-line harness title, and (when indexPrompts is
// true) redacted typed user prompts. Prompts and titles are always
// redacted before they are written to SQLite.
func BuildThreadLocal(harness, session, sourcePath string, mtime time.Time, d *Digest, indexPrompts bool) index.ThreadLocal {
	l := index.ThreadLocal{
		Harness:     harness,
		Session:     session,
		SourcePath:  sourcePath,
		SourceMtime: mtime,
	}
	if d == nil {
		return l
	}
	turns := d.Turns
	l.Files = slices.Clone(d.Files)
	l.Turns = &turns
	l.Title = sanitizeLocalText(d.Title, maxLocalTitleRunes)
	if indexPrompts {
		src := d.Prompts
		if len(src) == 0 && d.FirstPrompt != "" {
			src = []string{d.FirstPrompt}
		}
		for _, p := range src {
			if clean := sanitizeLocalText(p, digestPromptRunes); clean != "" {
				l.Prompts = append(l.Prompts, clean)
			}
		}
	}
	return l
}

// sanitizeLocalText redacts credentials on the raw text first (preserving
// newline boundaries for PEM blocks and quoted assignments), then collapses
// whitespace to a single line and caps the result at maxRunes.
func sanitizeLocalText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.Join(strings.Fields(redact.Text(s)), " ")
	if s == "" {
		return ""
	}
	return capRunes(s, maxRunes)
}

// PruneDeletedPrompts removes locally indexed prompts that should no longer
// be kept: when indexPrompts is false every stored prompt is cleared; when
// true, any thread whose source transcript file no longer exists on disk
// has its prompts cleared so local search never outlives a purged
// transcript.
func PruneDeletedPrompts(ctx context.Context, ix *index.Index, indexPrompts bool) (int, error) {
	if !indexPrompts {
		return 0, ix.ClearAllPrompts(ctx)
	}
	locals, err := ix.ThreadLocals(ctx)
	if err != nil {
		return 0, err
	}
	var stale []index.ThreadKey
	for k, l := range locals {
		if len(l.Prompts) == 0 {
			continue
		}
		p := l.SourcePath
		if p == "" {
			if th, ok, err := ix.Thread(ctx, k.Harness, k.Session); err == nil && ok {
				p = th.Path
			}
		}
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			stale = append(stale, k)
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}
	return len(stale), ix.ClearThreadPrompts(ctx, stale)
}
