package pricing

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
)

func ptr(v float64) *float64 { return &v }

func TestEmbeddedSnapshot(t *testing.T) {
	emb, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	if emb.Source != config.DefaultPricesURL || emb.UpdatedAt.IsZero() {
		t.Errorf("snapshot source %q, updated %v", emb.Source, emb.UpdatedAt)
	}
	tbl, err := Load(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Models seen in real transcripts, as harnesses name them.
	for _, model := range []string{"claude-opus-5-5", "claude-opus-5-5[1m]", "gpt-6-luna", "gpt-5-codex", "o3", "gemini-2.5-pro", "claude-sonnet-4-5"} {
		e, ok := tbl.Lookup(model)
		if !ok || e.Origin != OriginEmbedded || e.Input <= 0 || e.Output <= 0 {
			t.Errorf("Lookup(%q) = %+v, %v", model, e, ok)
		}
	}
	if e, _ := tbl.Lookup("claude-opus-5-5"); e.CacheWrite1h == nil {
		t.Error("claude-opus-5-5 has no 1 hour cache write price")
	}
}

func TestCandidates(t *testing.T) {
	for model, want := range map[string][]string{
		"claude-opus-5-5":                            {"claude-opus-5-5"},
		"Claude-Opus-5-5[1m]":                        {"claude-opus-5-5[1m]", "claude-opus-5-5"},
		"anthropic/claude-sonnet-4-5-20250929":       {"anthropic/claude-sonnet-4-5-20250929", "claude-sonnet-4-5-20250929", "claude-sonnet-4-5"},
		"claude-3-7-sonnet:thinking":                 {"claude-3-7-sonnet:thinking", "claude-3-7-sonnet"},
		"openrouter/anthropic/claude-opus-5-5":       {"openrouter/anthropic/claude-opus-5-5", "claude-opus-5-5"},
		"us.anthropic.claude-opus-4-5-20251101-v1:0": {"us.anthropic.claude-opus-4-5-20251101-v1:0", "claude-opus-4-5-20251101", "claude-opus-4-5"},
		"claude-opus-4-5@20251101":                   {"claude-opus-4-5@20251101", "claude-opus-4-5"},
		"gpt-4o-2024-08-06":                          {"gpt-4o-2024-08-06", "gpt-4o"},
		"gemini/gemini-2.5-pro":                      {"gemini/gemini-2.5-pro", "gemini-2.5-pro"},
		"  ":                                         nil,
	} {
		if got := Candidates(model); !slices.Equal(got, want) {
			t.Errorf("Candidates(%q) = %q, want %q", model, got, want)
		}
	}
}

// testTable builds a table from models alone.
func testTable(models map[string]Price) *Table {
	t := &Table{entries: map[string]Entry{}}
	for m, p := range models {
		t.entries[m] = Entry{Model: m, Price: p, Origin: OriginEmbedded}
	}
	return t
}

func TestLookupPrefersExactNames(t *testing.T) {
	tbl := testTable(map[string]Price{
		"gpt-4o":            {Input: 2.5, Output: 10},
		"gpt-4o-2024-05-13": {Input: 5, Output: 15},
	})
	if e, _ := tbl.Lookup("gpt-4o-2024-05-13"); e.Input != 5 {
		t.Errorf("dated model priced as %+v", e)
	}
	if e, _ := tbl.Lookup("openai/gpt-4o-2024-11-20"); e.Model != "gpt-4o" {
		t.Errorf("unknown date priced as %+v", e)
	}
	if _, ok := tbl.Lookup("gpt-4o-mini"); ok {
		t.Error("gpt-4o-mini matched gpt-4o")
	}
	// Gemini thinking-level suffixes (agy) strip to the base model; other
	// vendors' suffixes do not.
	g := testTable(map[string]Price{
		"gemini-4-neon": {Input: 1.5, Output: 6},
		"gpt-5.1-codex": {Input: 2, Output: 8},
	})
	for _, m := range []string{"gemini-4-neon-minimal", "gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-high"} {
		if e, ok := g.Lookup(m); !ok || e.Model != "gemini-4-neon" {
			t.Errorf("Lookup(%q) = %+v, %v; want gemini-4-neon", m, e, ok)
		}
	}
	if _, ok := g.Lookup("gpt-5.1-codex-high"); ok {
		t.Error("non-gemini -high suffix should not strip")
	}
}

func TestEstimate(t *testing.T) {
	tbl := testTable(map[string]Price{
		"claude-opus-5-5": {Input: 4, Output: 20, CacheRead: 0.25, CacheWrite: 5, CacheWrite1h: ptr(8)},
		"gpt-6-luna":      {Input: 0.125, Output: 0.5, CacheRead: 0.0625, CacheWrite: 0.125},
	})
	tokens := Tokens{Input: 1_000_000, Output: 2_000_000, CacheRead: 4_000_000, CacheWrite: 3_000_000, CacheWrite1h: 1_000_000}
	// 4 + 40 + 1 + 2*5 (5 minute writes) + 8 (1 hour writes).
	if usd, ok := tbl.Estimate("claude-opus-5-5[1m]", tokens); !ok || usd != 63 {
		t.Errorf("Estimate(opus) = %v, %v, want 63", usd, ok)
	}
	small := Tokens{Input: 1000, Output: 500, CacheRead: 2000}
	// (1000*4 + 500*20 + 2000*0.25) / 1e6.
	if usd, ok := tbl.Estimate("claude-opus-5-5", small); !ok || usd != 0.0145 {
		t.Errorf("Estimate(small) = %v, %v, want 0.0145", usd, ok)
	}
	// No 1 hour price: 1 hour writes cannot be priced, 5 minute ones can.
	if _, ok := tbl.Estimate("gpt-6-luna", tokens); ok {
		t.Error("1 hour cache writes were priced without a 1 hour price")
	}
	tokens.CacheWrite1h = 0
	// 0.125 + 1 + 0.25 + 0.375.
	if usd, ok := tbl.Estimate("gpt-6-luna", tokens); !ok || usd != 1.75 {
		t.Errorf("Estimate(luna) = %v, %v, want 1.75", usd, ok)
	}
	if usd, ok := tbl.Estimate("claude-unknown-9", tokens); ok || usd != 0 {
		t.Errorf("unknown model priced: %v, %v", usd, ok)
	}
	if usd, ok := tbl.Estimate("gpt-6-luna", Tokens{}); !ok || usd != 0 {
		t.Errorf("no usage = %v, %v", usd, ok)
	}
}

func writeFetched(t *testing.T, home string, updated time.Time, models map[string]Price) {
	t.Helper()
	if err := WriteFile(filepath.Join(home, FileName), &File{Source: "https://example.com/p.json", UpdatedAt: updated, Models: models}); err != nil {
		t.Fatal(err)
	}
}

func TestLoadPrecedence(t *testing.T) {
	emb, err := Embedded()
	if err != nil {
		t.Fatal(err)
	}
	embOpus := emb.Models["claude-opus-5-5"]

	// A fetched table newer than the snapshot wins model by model and
	// adds its models; the snapshot keeps the rest.
	home := t.TempDir()
	writeFetched(t, home, emb.UpdatedAt.Add(time.Hour), map[string]Price{
		"claude-opus-5-5": {Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4},
		"new-model":       {Input: 5, Output: 6, CacheRead: 5, CacheWrite: 5},
	})
	tbl, err := Load(home, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := tbl.Lookup("claude-opus-5-5"); e.Input != 1 || e.Origin != OriginFetched {
		t.Errorf("newer fetched table lost: %+v", e)
	}
	if e, ok := tbl.Lookup("new-model"); !ok || e.Origin != OriginFetched {
		t.Errorf("fetched model missing: %+v", e)
	}
	if e, _ := tbl.Lookup("gpt-6-luna"); e.Origin != OriginEmbedded {
		t.Errorf("embedded model lost: %+v", e)
	}
	if tbl.Fetched == nil || tbl.Embedded == nil {
		t.Error("table does not describe its files")
	}

	// A fetched table older than the snapshot loses where both have the
	// model, and still adds the models only it has.
	writeFetched(t, home, emb.UpdatedAt.Add(-time.Hour), map[string]Price{
		"claude-opus-5-5": {Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4},
		"new-model":       {Input: 5, Output: 6, CacheRead: 5, CacheWrite: 5},
	})
	if tbl, err = Load(home, nil); err != nil {
		t.Fatal(err)
	}
	if e, _ := tbl.Lookup("claude-opus-5-5"); e.Input != embOpus.Input || e.Origin != OriginEmbedded {
		t.Errorf("older fetched table won: %+v", e)
	}
	if _, ok := tbl.Lookup("new-model"); !ok {
		t.Error("model only the older table has is missing")
	}

	// config.toml overrides both, field by field.
	writeFetched(t, home, emb.UpdatedAt.Add(time.Hour), map[string]Price{
		"claude-opus-5-5": {Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4},
	})
	tbl, err = Load(home, map[string]config.ModelPrice{
		"Claude-Opus-5-5": {Output: ptr(30), CacheWrite1h: ptr(9)},
		"my-model":        {Input: ptr(2), Output: ptr(8)},
	})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := tbl.Lookup("claude-opus-5-5[1m]")
	if e.Origin != OriginConfig || e.Input != 1 || e.Output != 30 || e.CacheRead != 3 || e.CacheWrite1h == nil || *e.CacheWrite1h != 9 {
		t.Errorf("override = %+v", e)
	}
	mine, _ := tbl.Lookup("my-model")
	if mine.Input != 2 || mine.Output != 8 || mine.CacheRead != 2 || mine.CacheWrite != 2 || mine.CacheWrite1h != nil {
		t.Errorf("new model override = %+v", mine)
	}

	// A new model needs input and output.
	if _, err := Load(home, map[string]config.ModelPrice{"my-model": {Input: ptr(2)}}); err == nil {
		t.Error("Load accepted a new model without an output price")
	}
}

func TestLoadRejectsBadFetchedTable(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, FileName), []byte(`{"models":{"m":{"input":-1}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, nil); err == nil {
		t.Error("Load accepted a negative price")
	}
	if err := os.WriteFile(filepath.Join(home, FileName), []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, nil); err == nil {
		t.Error("Load accepted a corrupt prices.json")
	}
}

func TestLoadEmbedded(t *testing.T) {
	tbl, err := LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := tbl.Lookup("gpt-5")
	if !ok || e.Origin != OriginEmbedded || tbl.Fetched != nil || len(tbl.Entries()) == 0 {
		t.Errorf("embedded table: gpt-5 = %+v, %v", e, ok)
	}
}
