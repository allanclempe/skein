package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/pricing"
	"github.com/allanclempe/skein/internal/store"
)

type costJSON struct {
	Input     int64    `json:"input"`
	RuntimeMs int64    `json:"runtime_ms"`
	CostUSD   *float64 `json:"cost_usd"`
	Estimated bool     `json:"estimated"`
	Unknown   bool     `json:"unknown"`
}

type costReportJSON struct {
	Total   costJSON `json:"total"`
	Buckets struct {
		Tasks    costJSON `json:"tasks"`
		Untasked costJSON `json:"untasked"`
		AdHoc    costJSON `json:"ad_hoc"`
	} `json:"buckets"`
	Tasks []struct {
		ID      string `json:"id"`
		ShortID string `json:"short_id"`
		costJSON
	} `json:"tasks"`
	Untasked []struct {
		Repo    string `json:"repo"`
		Branch  string `json:"branch"`
		Threads int    `json:"threads"`
		costJSON
	} `json:"untasked"`
	AdHoc struct {
		Threads int `json:"threads"`
		costJSON
	} `json:"ad_hoc"`
	Threads []struct {
		Bucket  string `json:"bucket"`
		Task    string `json:"task"`
		Harness string `json:"harness"`
		Session string `json:"session"`
		costJSON
	} `json:"threads"`
	Models []struct {
		Model string `json:"model"`
		costJSON
	} `json:"models"`
}

func eventCount(t *testing.T, home string) int {
	t.Helper()
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	read, err := s.ReadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(read.Events)
}

func TestCostMixesReportedEstimatedAndUnknown(t *testing.T) {
	home := initHome(t)
	const task = "01JDW8H2C5E9QK7M3T1V6R4XNA"
	reported := 1.5
	appendEvents(t, home,
		newEvent(t, task, event.TaskCreatedData{Title: "Invoice export"}),
		newEvent(t, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/work/app", StartedAt: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}),
		newEvent(t, "", event.ThreadSeenData{Harness: "codex", Session: "s2", Cwd: "/work/app", StartedAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)}),
	)
	appendEvents(t, home,
		newEvent(t, task, event.SegmentStartedData{Harness: "claude", Session: "s1", Retroactive: true}),
		// Reported unattached; adopted retroactively below.
		newEvent(t, "", event.UsageReportedData{Harness: "codex", Session: "s2", Model: "gpt-5", Input: 1_000_000, Output: 100_000, RuntimeMs: 60_000}),
		newEvent(t, "", event.UsageReportedData{Harness: "codex", Session: "s2", Model: "gpt-7-nova", Input: 1_000_000, RuntimeMs: 1000}),
		newEvent(t, "", event.UsageReportedData{Harness: "codex", Session: "s2", Model: "my-model", Input: 1_000_000, RuntimeMs: 1000}),
		newEvent(t, "", event.UsageReportedData{Harness: "codex", Session: "s3", Model: "gpt-5", Input: 800_000}),
	)
	appendEvents(t, home,
		newEvent(t, "", event.UsageReportedData{Harness: "claude", Session: "s1", Model: "claude-opus-5-5", Input: 1000, Output: 500, RuntimeMs: 30_000, CostUSD: &reported}),
		newEvent(t, task, event.SegmentStartedData{Harness: "codex", Session: "s2", Retroactive: true}),
	)
	events := eventCount(t, home)

	// claude-opus-5-5: $1.50 reported. gpt-5: 1.25 + 1.00 estimated from the
	// embedded table. gpt-7-nova and my-model: unknown.
	rep := decodeJSON[costReportJSON](t, mustRun(t, home, "cost", "--json"))
	if rep.Total.CostUSD == nil || *rep.Total.CostUSD != 4.75 || !rep.Total.Estimated || !rep.Total.Unknown || rep.Total.RuntimeMs != 92_000 {
		t.Errorf("total = %+v", rep.Total)
	}
	if len(rep.Tasks) != 1 || rep.Tasks[0].ID != task || rep.Tasks[0].ShortID != "1v6r4xna" || *rep.Tasks[0].CostUSD != 3.75 {
		t.Errorf("tasks = %+v", rep.Tasks)
	}
	if len(rep.Untasked) != 1 || *rep.Untasked[0].CostUSD != 1 || !rep.Untasked[0].Estimated || rep.Untasked[0].Unknown || rep.Untasked[0].Threads != 1 {
		t.Errorf("untasked = %+v", rep.Untasked)
	}
	if *rep.Buckets.Tasks.CostUSD != 3.75 || *rep.Buckets.Untasked.CostUSD != 1 || rep.Buckets.AdHoc.CostUSD != nil {
		t.Errorf("buckets = %+v", rep.Buckets)
	}
	if len(rep.Threads) != 3 || rep.Threads[0].Session != "s2" || rep.Threads[0].Task != task || *rep.Threads[0].CostUSD != 2.25 ||
		!rep.Threads[0].Unknown || rep.Threads[1].Session != "s1" || rep.Threads[1].Estimated || rep.Threads[2].Session != "s3" {
		t.Errorf("threads = %+v", rep.Threads)
	}
	if len(rep.Models) != 4 || rep.Models[0].Model != "gpt-5" || *rep.Models[0].CostUSD != 3.25 || !rep.Models[0].Estimated ||
		rep.Models[1].Model != "claude-opus-5-5" || rep.Models[1].Estimated || rep.Models[2].CostUSD != nil || !rep.Models[3].Unknown {
		t.Errorf("models = %+v", rep.Models)
	}

	out := mustRun(t, home, "cost")
	for _, want := range []string{"TASK", "1v6r4xna", "~$3.75 + ?", "Invoice export", "(untasked)", "~$1.00", "BUCKET", "tasks", "untasked", "ad-hoc", "total", "~$4.75 + ?", "100%"} {
		if !strings.Contains(out, want) {
			t.Errorf("cost lacks %q:\n%s", want, out)
		}
	}
	out = mustRun(t, home, "cost", "--task", "4XNA")
	for _, want := range []string{"THREAD", "codex s2", "~$2.25 + ?", "claude s1", "$1.50", "total", "~$3.75 + ?"} {
		if !strings.Contains(out, want) {
			t.Errorf("cost --task lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3") {
		t.Errorf("cost --task lists another task's thread:\n%s", out)
	}
	out = mustRun(t, home, "cost", "--by", "model", "--since", "7d")
	for _, want := range []string{"MODEL", "gpt-5", "1.8M", "1m 00s", "~$3.25", "gpt-7-nova", "my-model"} {
		if !strings.Contains(out, want) {
			t.Errorf("cost --by model lacks %q:\n%s", want, out)
		}
	}
	if r := run(t, home, "cost", "--since", "1h", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"since"`) {
		t.Errorf("cost --since 1h = %d %q %q", r.code, r.stdout, r.stderr)
	}

	show := mustRun(t, home, "show", task)
	for _, want := range []string{"Cost:     ~$3.75 + ?", "Runtime:  1m 32s", "gpt-7-nova", "~$2.25 + ?"} {
		if !strings.Contains(show, want) {
			t.Errorf("show lacks %q:\n%s", want, show)
		}
	}
	list := mustRun(t, home, "list")
	if !strings.Contains(list, "COST") || !strings.Contains(list, "~$3.75 + ?") || !strings.Contains(list, "1m 32s") {
		t.Errorf("list = %q", list)
	}
	type listed struct {
		Cost costJSON `json:"cost"`
	}
	if l := decodeJSON[[]listed](t, mustRun(t, home, "list", "--json")); len(l) != 1 || *l[0].Cost.CostUSD != 3.75 || !l[0].Cost.Unknown {
		t.Errorf("list --json = %+v", l)
	}

	// A price in config.toml resolves my-model's "?" on the next read.
	raw, err := os.ReadFile(config.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, []byte("\n[prices.my-model]\ninput = 1\noutput = 2\n")...)
	if err := os.WriteFile(config.Path(home), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rep = decodeJSON[costReportJSON](t, mustRun(t, home, "cost", "--task", task, "--json"))
	if *rep.Total.CostUSD != 4.75 || !rep.Total.Unknown {
		t.Errorf("total with my-model priced = %+v", rep.Total)
	}

	// skein prices update fetching gpt-7-nova resolves the last "?".
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"gpt-7-nova": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 2e-06, "output_cost_per_token": 8e-06}}`))
	}))
	defer ts.Close()
	mustRun(t, home, "prices", "update", "--url", ts.URL)
	show = mustRun(t, home, "show", task)
	if !strings.Contains(show, "Cost:     ~$6.75\n") || strings.Contains(show, "?") {
		t.Errorf("show with every model priced:\n%s", show)
	}

	if n := eventCount(t, home); n != events {
		t.Errorf("reading cost wrote %d events", n-events)
	}

	for _, args := range [][]string{{"cost", "--by", "day"}, {"cost", "--since", "-1d"}, {"cost", "--since", "soon"}, {"cost", "--task", "zzzzzz"}} {
		if r := run(t, home, args...); r.code == 0 {
			t.Errorf("%v succeeded", args)
		}
	}
}

func TestCostWithoutUsage(t *testing.T) {
	home := initHome(t)
	if r := run(t, home, "cost"); r.code != 0 || r.stdout != "" || !strings.Contains(r.stderr, "No usage.") {
		t.Errorf("cost without usage = %d %q %q", r.code, r.stdout, r.stderr)
	}
	if out := mustRun(t, home, "cost", "--json"); !strings.Contains(out, `"tasks": []`) || !strings.Contains(out, `"cost_usd": null`) {
		t.Errorf("cost --json without usage = %q", out)
	}
}

func TestParseSince(t *testing.T) {
	for in, want := range map[string]time.Duration{"90m": 90 * time.Minute, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "2w": 14 * 24 * time.Hour} {
		if got, err := parseSince(in); err != nil || got != want {
			t.Errorf("parseSince(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0d", "-1h", "d", "7dd", "1.5d"} {
		if _, err := parseSince(in); err == nil {
			t.Errorf("parseSince(%q) succeeded", in)
		}
	}
}

// A broken price table never fails a command that shows cost, or the
// hooks: it falls back to the embedded snapshot (ADR 0015).
func TestBrokenPricesDegrade(t *testing.T) {
	for name, breakIt := range map[string]func(t *testing.T, home string){
		"corrupt prices.json": func(t *testing.T, home string) {
			if err := os.WriteFile(filepath.Join(home, pricing.FileName), []byte(`{"models": {"gpt-5": {"input": -1`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"invalid override": func(t *testing.T, home string) {
			appendConfig(t, home, "\n[prices.gpt-5]\ninput = -1\n")
		},
		"override of the wrong type": func(t *testing.T, home string) {
			appendConfig(t, home, "\n[prices.gpt-5]\ninput = \"cheap\"\n")
		},
		"override lacking a price": func(t *testing.T, home string) {
			appendConfig(t, home, "\n[prices.brand-new-model]\noutput = 2\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := initHome(t)
			const task = "01JDW8H2C5E9QK7M3T1V6R4XNA"
			appendEvents(t, home,
				newEvent(t, task, event.TaskCreatedData{Title: "Invoice export"}),
				newEvent(t, task, event.SegmentStartedData{Harness: "codex", Session: "s1", Retroactive: true}),
				newEvent(t, "", event.UsageReportedData{Harness: "codex", Session: "s1", Model: "gpt-5", Input: 1_000_000, Output: 100_000}),
				newEvent(t, "", event.UsageReportedData{Harness: "codex", Session: "s1", Model: "gpt-7-nova", Input: 10}),
			)
			breakIt(t, home)

			// Estimates come from the embedded snapshot: gpt-5 1.25 + 1.00.
			for _, args := range [][]string{{"show", task}, {"list"}, {"cost"}} {
				r := run(t, home, args...)
				if r.code != 0 || !strings.Contains(r.stdout, "~$2.25 + ?") {
					t.Errorf("%v = %d, stdout %q, stderr %q", args, r.code, r.stdout, r.stderr)
				}
				if strings.Count(r.stderr, "skein: warning:") != 1 || !strings.Contains(r.stderr, "built-in price table") {
					t.Errorf("%v warning = %q, want one", args, r.stderr)
				}
			}

			// Hooks stay silent; the JSON says what went wrong.
			r := run(t, home, "resolve", "--cwd", t.TempDir(), "--harness", "codex", "--session", "s1", "--read-only")
			if r.code != 0 || r.stderr != "" {
				t.Fatalf("resolve = %d, stderr %q", r.code, r.stderr)
			}
			rep := decodeJSON[struct {
				Context      string `json:"context"`
				PricingError string `json:"pricing_error"`
			}](t, r.stdout)
			if !strings.Contains(rep.Context, "~$2.25 + ? so far") || rep.PricingError == "" {
				t.Errorf("resolve = %+v", rep)
			}
			r = run(t, home, "resolve", "--cwd", t.TempDir(), "--harness", "codex", "--session", "s1", "--read-only", "--format", "context")
			if r.code != 0 || r.stderr != "" || !strings.Contains(r.stdout, "~$2.25 + ? so far") {
				t.Errorf("resolve --format context = %d, %q, stderr %q", r.code, r.stdout, r.stderr)
			}

			// The prices commands stay strict.
			for _, args := range [][]string{{"prices", "list"}, {"prices", "show", "gpt-5"}} {
				if r := run(t, home, args...); r.code == 0 {
					t.Errorf("%v succeeded with a broken price table", args)
				}
			}
		})
	}
}

func appendConfig(t *testing.T, home, extra string) {
	t.Helper()
	raw, err := os.ReadFile(config.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.Path(home), append(raw, []byte(extra)...), 0o600); err != nil {
		t.Fatal(err)
	}
}
