package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/pricing"
)

const litellmFixture = `{
  "sample_spec": {"litellm_provider": "one of", "mode": "one of"},
  "claude-opus-5-5": {"litellm_provider": "anthropic", "mode": "chat", "input_cost_per_token": 3e-06, "output_cost_per_token": 1.5e-05,
    "cache_read_input_token_cost": 3e-07, "cache_creation_input_token_cost": 3.75e-06, "cache_creation_input_token_cost_above_1hr": 6e-06},
  "gpt-6-luna": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 1e-07, "output_cost_per_token": 5e-07},
  "text-embedding-3-small": {"litellm_provider": "openai", "mode": "embedding", "input_cost_per_token": 2e-08, "output_cost_per_token": 0}
}`

// pricesHome is a data directory with a config.toml holding extra, without
// the event store: the prices commands do not need it.
func pricesHome(t *testing.T, extra string) string {
	t.Helper()
	home := t.TempDir()
	if err := config.Save(home, &config.Config{Device: config.Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	if extra != "" {
		raw, err := os.ReadFile(config.Path(home))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config.Path(home), []byte(extra+"\n"+string(raw)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

type litellmServer struct {
	requests int
	ifNone   string
}

func (s *litellmServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests++
	s.ifNone = r.Header.Get("If-None-Match")
	if s.ifNone == `"v1"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", `"v1"`)
	w.Write([]byte(litellmFixture))
}

func TestPricesUpdate(t *testing.T) {
	srv := &litellmServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	home := pricesHome(t, "")

	r := run(t, home, "prices", "update", "--url", ts.URL)
	if r.code != 0 || !strings.Contains(r.stdout, "Updated 2 model prices from "+ts.URL) {
		t.Fatalf("update = %d, %q, %q", r.code, r.stdout, r.stderr)
	}
	f, err := pricing.ReadFile(filepath.Join(home, pricing.FileName))
	if err != nil || len(f.Models) != 2 || f.Source != ts.URL {
		t.Fatalf("prices.json = %+v, %v", f, err)
	}

	r = run(t, home, "prices", "update", "--url", ts.URL)
	if r.code != 0 || !strings.Contains(r.stdout, "up to date") || srv.ifNone != `"v1"` {
		t.Errorf("second update = %d, %q, %q, If-None-Match %q", r.code, r.stdout, r.stderr, srv.ifNone)
	}

	r = run(t, home, "prices", "show", "Claude-Opus-5-5[1m]")
	for _, want := range []string{"claude-opus-5-5", "prices.json", "$3", "$15", "$0.3", "$3.75", "$6"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("show lacks %q:\n%s", want, r.stdout)
		}
	}

	if r = run(t, home, "prices", "update", "--url", "file:///etc/passwd"); r.code == 0 {
		t.Error("update accepted a file URL")
	}
}

func TestPricesUpdateUsesConfiguredURL(t *testing.T) {
	srv := &litellmServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	home := pricesHome(t, `prices_url = "`+ts.URL+`/mirror.json"`)

	r := run(t, home, "prices", "update", "--json")
	if r.code != 0 || srv.requests != 1 {
		t.Fatalf("update = %d, %q, %q, %d requests", r.code, r.stdout, r.stderr, srv.requests)
	}
	var res pricing.UpdateResult
	if err := json.Unmarshal([]byte(r.stdout), &res); err != nil || res.URL != ts.URL+"/mirror.json" || res.Models != 2 {
		t.Errorf("update --json = %+v, %v", res, err)
	}
}

func TestPricesShowAndList(t *testing.T) {
	home := pricesHome(t, "")
	raw, _ := os.ReadFile(config.Path(home))
	raw = append(raw, []byte("\n[prices.\"gpt-6-luna\"]\noutput = 0.75\n\n[prices.my-model]\ninput = 1\noutput = 2\n")...)
	if err := os.WriteFile(config.Path(home), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	r := run(t, home, "prices", "show", "openai/gpt-6-luna", "--json")
	var shown shownPrice
	if err := json.Unmarshal([]byte(r.stdout), &shown); err != nil {
		t.Fatalf("show --json = %q, %q: %v", r.stdout, r.stderr, err)
	}
	if shown.Model != "gpt-6-luna" || shown.Output != 0.75 || shown.Origin != pricing.OriginConfig || shown.Input <= 0 {
		t.Errorf("show --json = %+v", shown)
	}

	if r = run(t, home, "prices", "show", "claude-unknown-9"); r.code == 0 || !strings.Contains(r.stderr, "no price for model") {
		t.Errorf("show of an unknown model = %d, %q", r.code, r.stderr)
	}

	r = run(t, home, "prices", "list", "--filter", "OPUS-5")
	if r.code != 0 || !strings.Contains(r.stdout, "claude-opus-5-5") || strings.Contains(r.stdout, "gpt-") || !strings.HasPrefix(r.stdout, "MODEL") {
		t.Errorf("list --filter = %d, %q, %q", r.code, r.stdout, r.stderr)
	}
	r = run(t, home, "prices", "list", "--filter", "my-model", "--json")
	var entries []pricing.Entry
	if err := json.Unmarshal([]byte(r.stdout), &entries); err != nil || len(entries) != 1 || entries[0].Origin != pricing.OriginConfig {
		t.Errorf("list --json = %q, %v", r.stdout, err)
	}
	if r = run(t, home, "prices", "list", "--filter", "nothing-like-this"); !strings.Contains(r.stdout, "No models match") {
		t.Errorf("empty list = %q", r.stdout)
	}
}
