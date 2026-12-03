// Package pricing holds the model price table skein estimates cost from at
// read time: a snapshot embedded in the binary, the newer table `skein
// prices update` fetched into the data directory, and per-model overrides
// from config.toml (ADR 0014). Estimates are never written into events.
package pricing

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
)

//go:generate go run ./gen -o prices.json

// FileName is the fetched price table's name in the data directory.
const FileName = "prices.json"

//go:embed prices.json
var embedded []byte

// perMillion is the number of tokens prices are given for.
const perMillion = 1_000_000

// Price is one model's prices in USD per million tokens.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
	// CacheWrite1h prices cache writes with a 1 hour TTL; nil when the
	// model has no such price, so 1 hour writes cannot be priced.
	CacheWrite1h *float64 `json:"cache_write_1h,omitempty"`
}

// Tokens is the usage Estimate prices, with the meanings of
// docs/spec/events.md#usage: CacheWrite1h is part of CacheWrite.
type Tokens struct {
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64
}

// Cost returns the USD cost of t at p; ok is false when t holds 1 hour
// cache writes and p has no price for them.
func (p Price) Cost(t Tokens) (usd float64, ok bool) {
	cw5m := t.CacheWrite - t.CacheWrite1h
	sum := float64(t.Input)*p.Input + float64(t.Output)*p.Output +
		float64(t.CacheRead)*p.CacheRead + float64(cw5m)*p.CacheWrite
	if t.CacheWrite1h > 0 {
		if p.CacheWrite1h == nil {
			return 0, false
		}
		sum += float64(t.CacheWrite1h) * *p.CacheWrite1h
	}
	return sum / perMillion, true
}

// Origin names where a model's price comes from.
type Origin string

const (
	// OriginEmbedded is the snapshot built into the binary.
	OriginEmbedded Origin = "embedded"
	// OriginFetched is prices.json in the data directory.
	OriginFetched Origin = "prices.json"
	// OriginConfig is a [prices."<model>"] override in config.toml.
	OriginConfig Origin = "config.toml"
)

// Entry is one model of the table.
type Entry struct {
	Model string `json:"model"`
	Price
	Origin Origin `json:"origin"`
}

// File is the format of prices.json, embedded and fetched alike.
type File struct {
	// Source is the URL the prices were converted from.
	Source string `json:"source"`
	// ETag is the source's entity tag, sent back as If-None-Match.
	ETag string `json:"etag,omitempty"`
	// UpdatedAt is when the prices were fetched; the newer of the embedded
	// and the fetched table wins.
	UpdatedAt time.Time `json:"updated_at"`
	// Models maps a model name, in lower case and without provider prefix,
	// to its prices.
	Models map[string]Price `json:"models"`
}

// Table is the merged price table.
type Table struct {
	entries map[string]Entry
	// Embedded and Fetched describe the files the table was built from;
	// Fetched is nil when the data directory holds none.
	Embedded *File
	Fetched  *File
}

// Embedded returns the snapshot built into the binary.
func Embedded() (*File, error) {
	return parseFile(embedded, "embedded prices")
}

// Load builds the table for the data directory home: the embedded snapshot
// and home's prices.json, the newer of the two winning model by model, then
// overrides (config.toml's [prices]) over both. A field an override leaves
// out keeps the model's price; a model the table lacks needs input and
// output, and its cache prices default to the input price.
func Load(home string, overrides map[string]config.ModelPrice) (*Table, error) {
	emb, err := Embedded()
	if err != nil {
		return nil, err
	}
	t := &Table{entries: map[string]Entry{}, Embedded: emb}
	fetched, err := ReadFile(filepath.Join(home, FileName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	layers := []struct {
		f      *File
		origin Origin
	}{{emb, OriginEmbedded}}
	if fetched != nil {
		t.Fetched = fetched
		layer := struct {
			f      *File
			origin Origin
		}{fetched, OriginFetched}
		if fetched.UpdatedAt.After(emb.UpdatedAt) {
			layers = append(layers, layer)
		} else {
			layers = slices.Insert(layers, 0, layer)
		}
	}
	for _, l := range layers {
		for model, p := range l.f.Models {
			t.entries[model] = Entry{Model: model, Price: p, Origin: l.origin}
		}
	}

	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		o := overrides[name]
		key := strings.ToLower(strings.TrimSpace(name))
		base, found := t.Lookup(key)
		if !found {
			if o.Input == nil || o.Output == nil {
				return nil, fmt.Errorf("prices.%q in config.toml: input and output are required for a model the price table lacks", name)
			}
			base.Price = Price{CacheRead: *o.Input, CacheWrite: *o.Input}
		}
		p := base.Price
		set(&p.Input, o.Input)
		set(&p.Output, o.Output)
		set(&p.CacheRead, o.CacheRead)
		set(&p.CacheWrite, o.CacheWrite)
		if o.CacheWrite1h != nil {
			v := *o.CacheWrite1h
			p.CacheWrite1h = &v
		}
		t.entries[key] = Entry{Model: key, Price: p, Origin: OriginConfig}
	}
	return t, nil
}

// LoadEmbedded builds the table from the embedded snapshot alone: the
// fallback when prices.json or an override cannot be loaded, so reads that
// show cost keep working (ADR 0015).
func LoadEmbedded() (*Table, error) {
	emb, err := Embedded()
	if err != nil {
		return nil, err
	}
	t := &Table{entries: make(map[string]Entry, len(emb.Models)), Embedded: emb}
	for model, p := range emb.Models {
		t.entries[model] = Entry{Model: model, Price: p, Origin: OriginEmbedded}
	}
	return t, nil
}

func set(dst *float64, v *float64) {
	if v != nil {
		*dst = *v
	}
}

// Lookup returns the entry for model, matching its name as harnesses write
// it: in any case, with or without a provider prefix (anthropic/,
// us.anthropic.), a context or mode suffix ([1m], :thinking) or a date
// suffix (-20251101, -2025-11-01, @20251101), trying the exact name first.
func (t *Table) Lookup(model string) (Entry, bool) {
	for _, name := range Candidates(model) {
		if e, ok := t.entries[name]; ok {
			return e, true
		}
	}
	return Entry{}, false
}

// Estimate returns the USD cost of model's usage t; ok is false when the
// table has no price for the model, or none for 1 hour cache writes when t
// holds them. An unknown model is never priced like another.
func (t *Table) Estimate(model string, tokens Tokens) (usd float64, ok bool) {
	e, found := t.Lookup(model)
	if !found {
		return 0, false
	}
	return e.Cost(tokens)
}

// Entries returns every model of the table, sorted by name.
func (t *Table) Entries() []Entry {
	out := make([]Entry, 0, len(t.entries))
	for _, e := range t.entries {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b Entry) int { return strings.Compare(a.Model, b.Model) })
	return out
}

var (
	contextSuffix = regexp.MustCompile(`\[[^\]]*\]$`)
	regionPrefix  = regexp.MustCompile(`^(?:[a-z]{2,6}\.)?anthropic\.`)
	bedrockSuffix = regexp.MustCompile(`-v\d+(?::\d+)?$`)
	dateSuffix    = regexp.MustCompile(`(?:-\d{8}|-\d{4}-\d{2}-\d{2}|@\d{8})$`)
	// geminiEffort is the thinking level the Antigravity CLI appends to
	// Gemini models (gemini-4-neon-medium), which does not change the
	// price. It is limited to Gemini: other vendors' -max or -high are
	// models of their own (gpt-5.1-codex-max).
	geminiEffort = regexp.MustCompile(`^(gemini-.+)-(?:minimal|low|medium|high)$`)
)

// Candidates returns the names Lookup tries for model, most specific first:
// the name in lower case, then without provider prefix and suffixes, then
// without its date.
func Candidates(model string) []string {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return nil
	}
	out := []string{name}
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	n := name
	for {
		before := n
		n = contextSuffix.ReplaceAllString(n, "")
		n = strings.TrimSuffix(n, ":thinking")
		if n == before {
			break
		}
	}
	if i := strings.LastIndexByte(n, '/'); i >= 0 {
		n = n[i+1:]
	}
	if regionPrefix.MatchString(n) {
		n = regionPrefix.ReplaceAllString(n, "")
		n = bedrockSuffix.ReplaceAllString(n, "")
	}
	add(n)
	n = dateSuffix.ReplaceAllString(n, "")
	add(n)
	add(geminiEffort.ReplaceAllString(n, "$1"))
	return out
}

// ReadFile reads a price table file. Its error wraps fs.ErrNotExist when
// the file does not exist.
func ReadFile(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read prices: %w", err)
	}
	return parseFile(raw, path)
}

func parseFile(raw []byte, name string) (*File, error) {
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if err := f.Validate(); err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return &f, nil
}

// Validate reports the first invalid price in f.
func (f *File) Validate() error {
	for model, p := range f.Models {
		if model == "" || model != strings.ToLower(strings.TrimSpace(model)) {
			return fmt.Errorf("invalid model name %q: use lower case without surrounding space", model)
		}
		if err := p.Validate(); err != nil {
			return fmt.Errorf("model %s: %w", model, err)
		}
	}
	return nil
}

// Validate reports whether every price of p is a finite number, 0 or more.
func (p Price) Validate() error {
	fields := []struct {
		name string
		v    float64
	}{{"input", p.Input}, {"output", p.Output}, {"cache_read", p.CacheRead}, {"cache_write", p.CacheWrite}}
	if p.CacheWrite1h != nil {
		fields = append(fields, struct {
			name string
			v    float64
		}{"cache_write_1h", *p.CacheWrite1h})
	}
	for _, f := range fields {
		if !(f.v >= 0) || f.v > maxPrice {
			return fmt.Errorf("invalid %s price %v", f.name, f.v)
		}
	}
	return nil
}

// maxPrice bounds a price per million tokens, rejecting infinity and
// values no model costs.
const maxPrice = 1e6
