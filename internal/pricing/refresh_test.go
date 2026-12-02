package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixture is a trimmed LiteLLM price list.
const fixture = `{
  "sample_spec": {"input_cost_per_token": 0.0, "litellm_provider": "one of https://docs.litellm.ai/docs/providers", "mode": "one of: chat, embedding"},
  "claude-opus-5-5": {"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 4e-06, "output_cost_per_token": 2e-05,
    "cache_read_input_token_cost": 2e-07, "cache_creation_input_token_cost": 5e-06, "cache_creation_input_token_cost_above_1hr": 8e-06,
    "input_cost_per_token_batches": 2e-06},
  "anthropic.claude-opus-5-5": {"litellm_provider": "bedrock", "mode": "chat", "input_cost_per_token": 9e-06, "output_cost_per_token": 9e-05},
  "gpt-6-luna": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 1e-07, "output_cost_per_token": 5e-07,
    "cache_read_input_token_cost": 1e-08, "cache_creation_input_token_cost": 1.25e-07},
  "gpt-5-codex": {"litellm_provider": "openai", "mode": "responses", "input_cost_per_token": 1.25e-06, "output_cost_per_token": 1e-05},
  "o3": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 2e-06, "output_cost_per_token": 8e-06},
  "ft:gpt-4o-2024-08-06": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 3.75e-06, "output_cost_per_token": 1.5e-05},
  "gpt-4o-audio-preview": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 2.5e-06, "output_cost_per_token": 1e-05},
  "text-embedding-3-small": {"litellm_provider": "openai", "mode": "embedding", "input_cost_per_token": 2e-08, "output_cost_per_token": 0},
  "dall-e-3": {"litellm_provider": "openai", "mode": "image_generation", "output_cost_per_pixel": 0},
  "gemini/gemini-2.5-pro": {"litellm_provider": "gemini", "mode": "chat", "input_cost_per_token": 1.25e-06, "output_cost_per_token": 1e-05,
    "cache_read_input_token_cost": 1.25e-07},
  "gemini-2.5-pro": {"litellm_provider": "vertex_ai-language-models", "mode": "chat", "input_cost_per_token": 7e-06, "output_cost_per_token": 7e-05},
  "deepseek-chat": {"litellm_provider": "deepseek", "mode": "chat", "input_cost_per_token": 2.7e-07, "output_cost_per_token": 1.1e-06}
}`

func TestConvert(t *testing.T) {
	models, err := Convert([]byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Price{
		"claude-opus-5-5": {Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5, CacheWrite1h: ptr(8)},
		"gpt-6-luna":      {Input: 0.1, Output: 0.5, CacheRead: 0.01, CacheWrite: 0.125},
		"gpt-5-codex":     {Input: 1.25, Output: 10, CacheRead: 1.25, CacheWrite: 1.25},
		"o3":              {Input: 2, Output: 8, CacheRead: 2, CacheWrite: 2},
		"gemini-2.5-pro":  {Input: 1.25, Output: 10, CacheRead: 0.125, CacheWrite: 1.25},
	}
	if len(models) != len(want) {
		t.Errorf("Convert kept %d models, want %d: %v", len(models), len(want), models)
	}
	for name, w := range want {
		got, ok := models[name]
		if !ok {
			t.Errorf("%s missing", name)
			continue
		}
		if got.Input != w.Input || got.Output != w.Output || got.CacheRead != w.CacheRead || got.CacheWrite != w.CacheWrite ||
			(got.CacheWrite1h == nil) != (w.CacheWrite1h == nil) || (w.CacheWrite1h != nil && *got.CacheWrite1h != *w.CacheWrite1h) {
			t.Errorf("%s = %+v, want %+v", name, got, w)
		}
	}
}

func TestConvertRejects(t *testing.T) {
	for name, raw := range map[string]string{
		"negative price": `{"claude-opus-5-5": {"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 4e-06, "output_cost_per_token": -2e-05}}`,
		"negative cache": `{"gpt-6-luna": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 1e-07, "output_cost_per_token": 5e-07, "cache_read_input_token_cost": -1e-08}}`,
		"no models":      `{"deepseek-chat": {"litellm_provider": "deepseek", "mode": "chat", "input_cost_per_token": 2.7e-07, "output_cost_per_token": 1.1e-06}}`,
		"not json":       `<html>`,
	} {
		if _, err := Convert([]byte(raw)); err == nil {
			t.Errorf("%s: Convert accepted %s", name, raw)
		}
	}
}

// server serves body with an ETag and answers 304 to a matching
// If-None-Match; requests counts the calls and lastIfNoneMatch records the
// header of the last.
type server struct {
	body, etag      string
	status          int
	requests        int
	lastIfNoneMatch string
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests++
	s.lastIfNoneMatch = r.Header.Get("If-None-Match")
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	if s.etag != "" && s.lastIfNoneMatch == s.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", s.etag)
	w.Write([]byte(s.body))
}

func TestUpdate(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	srv := &server{body: fixture, etag: `"v1"`}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	now := time.Date(2030, 1, 2, 3, 4, 5, 6, time.UTC)

	res, err := Update(ctx, nil, home, ts.URL, now)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, FileName)
	if res.NotModified || res.Models != 5 || res.Path != path || srv.lastIfNoneMatch != "" {
		t.Errorf("first update = %+v, If-None-Match %q", res, srv.lastIfNoneMatch)
	}
	f, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if f.Source != ts.URL || f.ETag != `"v1"` || !f.UpdatedAt.Equal(now.Truncate(time.Second)) || len(f.Models) != 5 {
		t.Errorf("written file = %+v", f)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != fileMode {
		t.Errorf("mode = %o", info.Mode().Perm())
	}
	// The fetched table is newer than the snapshot, so it is used.
	tbl, err := Load(home, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := tbl.Lookup("gpt-6-luna"); e.Origin != OriginFetched || e.CacheRead != 0.01 {
		t.Errorf("gpt-6-luna = %+v", e)
	}

	// Unchanged: the ETag is sent, the 304 leaves the file as it was.
	before, _ := os.ReadFile(path)
	res, err = Update(ctx, nil, home, ts.URL, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if !res.NotModified || res.Models != 5 || srv.lastIfNoneMatch != `"v1"` || string(before) != string(after) {
		t.Errorf("304 update = %+v, If-None-Match %q, file changed %v", res, srv.lastIfNoneMatch, string(before) != string(after))
	}

	// Another URL: no ETag sent.
	other := &server{body: fixture, etag: `"v1"`}
	ts2 := httptest.NewServer(other)
	defer ts2.Close()
	if res, err = Update(ctx, nil, home, ts2.URL, now); err != nil || res.NotModified || other.lastIfNoneMatch != "" {
		t.Errorf("update from another URL = %+v, %v, If-None-Match %q", res, err, other.lastIfNoneMatch)
	}

	// A failed fetch or a rejected list leaves the file untouched.
	before, _ = os.ReadFile(path)
	for name, s := range map[string]*server{
		"server error":   {status: http.StatusInternalServerError},
		"negative price": {body: `{"o3": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": -2e-06, "output_cost_per_token": 8e-06}}`, etag: `"bad"`},
		"bare 304":       {status: http.StatusNotModified},
	} {
		bad := httptest.NewServer(s)
		if _, err := Update(ctx, nil, home, bad.URL, now); err == nil || !strings.Contains(err.Error(), bad.URL) {
			t.Errorf("%s: Update = %v", name, err)
		}
		bad.Close()
		if after, _ := os.ReadFile(path); string(before) != string(after) {
			t.Errorf("%s: file changed", name)
		}
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 1 {
		t.Errorf("data directory holds %d files, want prices.json alone", len(entries))
	}
}
