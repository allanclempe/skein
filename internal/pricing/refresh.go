package pricing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// Timeout bounds one fetch of the price list.
	Timeout = 60 * time.Second
	// maxBody bounds the price list's size; LiteLLM's is about 5 MB.
	maxBody = 64 << 20

	fileMode = 0o600
)

// LiteLLM's field names, in USD per token.
const (
	llmInput        = "input_cost_per_token"
	llmOutput       = "output_cost_per_token"
	llmCacheRead    = "cache_read_input_token_cost"
	llmCacheWrite   = "cache_creation_input_token_cost"
	llmCacheWrite1h = "cache_creation_input_token_cost_above_1hr"
)

// litellmModel is the part of a LiteLLM entry skein reads. Prices are
// pointers so a missing price differs from a free one.
type litellmModel struct {
	Provider     string   `json:"litellm_provider"`
	Mode         string   `json:"mode"`
	Input        *float64 `json:"input_cost_per_token"`
	Output       *float64 `json:"output_cost_per_token"`
	CacheRead    *float64 `json:"cache_read_input_token_cost"`
	CacheWrite   *float64 `json:"cache_creation_input_token_cost"`
	CacheWrite1h *float64 `json:"cache_creation_input_token_cost_above_1hr"`
}

// Convert turns LiteLLM's model_prices_and_context_window.json into prices
// per million tokens for the models coding harnesses run: Anthropic's
// Claude, OpenAI's GPT, o-series and codex models and Google's Gemini, as
// chat or responses models with an input and an output price. A missing
// cache price is the input price. It fails when a kept model has a
// negative or non-finite price, or when no model is kept.
func Convert(raw []byte) (map[string]Price, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, fmt.Errorf("parse price list: %w", err)
	}
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	// Unprefixed keys first, so that a name given both ways keeps the
	// unprefixed entry.
	slices.SortFunc(keys, func(a, b string) int {
		if pa, pb := strings.Contains(a, "/"), strings.Contains(b, "/"); pa != pb {
			if pa {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	})
	out := map[string]Price{}
	for _, key := range keys {
		var m litellmModel
		if err := json.Unmarshal(all[key], &m); err != nil {
			continue // sample_spec and other non-model entries
		}
		name, ok := codingModel(key, m)
		if !ok {
			continue
		}
		if _, dup := out[name]; dup {
			continue
		}
		p, err := m.price()
		if err != nil {
			return nil, fmt.Errorf("price list: model %s: %w", key, err)
		}
		out[name] = p
	}
	if len(out) == 0 {
		return nil, errors.New("price list holds no coding model prices")
	}
	return out, nil
}

// codingModel returns the table name of a LiteLLM entry and whether skein
// keeps it.
func codingModel(key string, m litellmModel) (string, bool) {
	if m.Mode != "chat" && m.Mode != "responses" {
		return "", false
	}
	if m.Input == nil || m.Output == nil {
		return "", false
	}
	name := strings.ToLower(key)
	for _, skip := range []string{"audio", "search", "tts", "image", "realtime", "live"} {
		if strings.Contains(name, skip) {
			return "", false
		}
	}
	switch m.Provider {
	case "anthropic":
		return name, strings.HasPrefix(name, "claude-")
	case "openai":
		return name, strings.HasPrefix(name, "gpt-") || strings.HasPrefix(name, "codex") ||
			(len(name) > 1 && name[0] == 'o' && name[1] >= '0' && name[1] <= '9')
	case "gemini":
		name = strings.TrimPrefix(name, "gemini/")
		return name, strings.HasPrefix(name, "gemini-")
	}
	return "", false
}

func (m litellmModel) price() (Price, error) {
	fields := []struct {
		name string
		v    *float64
	}{{llmInput, m.Input}, {llmOutput, m.Output}, {llmCacheRead, m.CacheRead}, {llmCacheWrite, m.CacheWrite}, {llmCacheWrite1h, m.CacheWrite1h}}
	for _, f := range fields {
		if f.v != nil && !(*f.v >= 0 && !math.IsInf(*f.v, 0)) {
			return Price{}, fmt.Errorf("invalid %s %v", f.name, *f.v)
		}
	}
	p := Price{Input: million(*m.Input), Output: million(*m.Output)}
	p.CacheRead, p.CacheWrite = p.Input, p.Input
	if m.CacheRead != nil {
		p.CacheRead = million(*m.CacheRead)
	}
	if m.CacheWrite != nil {
		p.CacheWrite = million(*m.CacheWrite)
	}
	if m.CacheWrite1h != nil {
		v := million(*m.CacheWrite1h)
		p.CacheWrite1h = &v
	}
	return p, p.Validate()
}

// million converts a price per token to one per million tokens, rounded to
// 1e-9 USD to drop the float error of the conversion (2e-07 → 0.2).
func million(perToken float64) float64 {
	return math.Round(perToken*perMillion*1e9) / 1e9
}

// FetchResult is what Fetch got.
type FetchResult struct {
	// NotModified is true when the source answered 304 to the ETag given.
	NotModified bool
	ETag        string
	Models      map[string]Price
}

// Fetch gets the price list at url and converts it. A non-empty etag is
// sent as If-None-Match; a 304 answer gives NotModified and no models.
// client nil uses a client with Timeout.
func Fetch(ctx context.Context, client *http.Client, url, etag string) (FetchResult, error) {
	if client == nil {
		client = &http.Client{Timeout: Timeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return FetchResult{}, fmt.Errorf("fetch prices: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := client.Do(req)
	if err != nil {
		return FetchResult{}, fmt.Errorf("fetch prices: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotModified:
		if etag == "" {
			return FetchResult{}, fmt.Errorf("fetch prices from %s: %s to a request without If-None-Match", url, resp.Status)
		}
		return FetchResult{NotModified: true, ETag: etag}, nil
	case http.StatusOK:
	default:
		return FetchResult{}, fmt.Errorf("fetch prices from %s: %s", url, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return FetchResult{}, fmt.Errorf("fetch prices from %s: %w", url, err)
	}
	if len(raw) > maxBody {
		return FetchResult{}, fmt.Errorf("fetch prices from %s: larger than %d MB", url, maxBody>>20)
	}
	models, err := Convert(raw)
	if err != nil {
		return FetchResult{}, fmt.Errorf("fetch prices from %s: %w", url, err)
	}
	return FetchResult{ETag: resp.Header.Get("ETag"), Models: models}, nil
}

// UpdateResult is what Update did.
type UpdateResult struct {
	URL  string `json:"url"`
	Path string `json:"path"`
	// NotModified is true when the source had not changed since the last
	// update; the file was left as it was.
	NotModified bool `json:"not_modified"`
	Models      int  `json:"models"`
}

// Update fetches the price list at url into home's prices.json, written
// atomically. When the file was fetched from the same url, its ETag is
// sent, and a 304 answer leaves it untouched. now stamps the file.
func Update(ctx context.Context, client *http.Client, home, url string, now time.Time) (UpdateResult, error) {
	path := filepath.Join(home, FileName)
	res := UpdateResult{URL: url, Path: path}
	var etag string
	// A file skein cannot read is replaced, so its error is dropped.
	old, err := ReadFile(path)
	if err == nil && old.Source == url {
		etag = old.ETag
	}
	got, err := Fetch(ctx, client, url, etag)
	if err != nil {
		return res, err
	}
	if got.NotModified {
		res.NotModified, res.Models = true, len(old.Models)
		return res, nil
	}
	f := &File{Source: url, ETag: got.ETag, UpdatedAt: now.UTC().Truncate(time.Second), Models: got.Models}
	if err := WriteFile(path, f); err != nil {
		return res, err
	}
	res.Models = len(f.Models)
	return res, nil
}

// WriteFile writes f to path atomically (temporary file in the same
// directory, then rename) with mode 0600.
func WriteFile(path string, f *File) error {
	if err := f.Validate(); err != nil {
		return fmt.Errorf("write prices: %w", err)
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("write prices: %w", err)
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("write prices: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(fileMode); err != nil {
		tmp.Close()
		return fmt.Errorf("write prices: %w", err)
	}
	if _, err := io.Copy(tmp, bytes.NewReader(raw)); err != nil {
		tmp.Close()
		return fmt.Errorf("write prices: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write prices: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write prices: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write prices: %w", err)
	}
	return nil
}
