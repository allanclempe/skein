package config

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestResolveHome(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	env := filepath.Join(t.TempDir(), "env")
	flag := filepath.Join(t.TempDir(), "flag")

	t.Setenv(EnvHome, "")
	if got, _ := ResolveHome(""); got != filepath.Join(userHome, DirName) {
		t.Errorf("default = %q, want %q", got, filepath.Join(userHome, DirName))
	}
	t.Setenv(EnvHome, env)
	if got, _ := ResolveHome(""); got != env {
		t.Errorf("with %s = %q, want %q", EnvHome, got, env)
	}
	if got, _ := ResolveHome(flag); got != flag {
		t.Errorf("with flag = %q, want %q", got, flag)
	}
	got, err := ResolveHome("relative")
	if err != nil || !filepath.IsAbs(got) {
		t.Errorf("relative flag = %q, %v; want an absolute path", got, err)
	}
}

func TestLoadNotInitialized(t *testing.T) {
	_, err := Load(t.TempDir())
	if !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("Load = %v, want ErrNotInitialized", err)
	}
}

func TestSaveLoad(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Device.ID != "laptop-7f3a" {
		t.Errorf("device id = %q", cfg.Device.ID)
	}
	if runtime.GOOS != "windows" {
		assertMode(t, home, 0o700)
		assertMode(t, Path(home), 0o600)
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 1 {
		t.Errorf("data directory holds %d entries, want only %s", len(entries), FileName)
	}
}

func TestSaveRejectsInvalidDevice(t *testing.T) {
	home := t.TempDir()
	if err := Save(home, &Config{Device: Device{ID: "Bad_ID"}}); err == nil {
		t.Fatal("Save accepted an invalid device id")
	}
	if _, err := os.Stat(Path(home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("config written despite invalid device id: %v", err)
	}
}

func TestLoadRejectsInvalidDevice(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(Path(home), []byte("[device]\nid = \"-bad\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home); err == nil || errors.Is(err, ErrNotInitialized) {
		t.Fatalf("Load = %v, want a validation error", err)
	}
}

func TestLoadIgnoresUnknownKeys(t *testing.T) {
	home := t.TempDir()
	data := "future = true\n[device]\nid = \"desk-0001\"\nname = \"x\"\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil || cfg.Device.ID != "desk-0001" {
		t.Fatalf("Load = %+v, %v", cfg, err)
	}
}

func TestValidateDeviceID(t *testing.T) {
	valid := []string{"a", "0", "laptop-7f3a", "a-b-c", strings.Repeat("a", 63)}
	for _, id := range valid {
		if err := ValidateDeviceID(id); err != nil {
			t.Errorf("ValidateDeviceID(%q) = %v, want nil", id, err)
		}
	}
	invalid := []string{"", "-a", "a-", "Laptop", "lap.top", "lap_top", "lap top", "é", strings.Repeat("a", 64)}
	for _, id := range invalid {
		if err := ValidateDeviceID(id); err == nil {
			t.Errorf("ValidateDeviceID(%q) = nil, want an error", id)
		}
	}
}

func TestDeviceID(t *testing.T) {
	tests := []struct{ host, want string }{
		{"laptop", "laptop-7f3a"},
		{"Allans-MacBook-Pro.local", "allans-macbook-pro-7f3a"},
		{"my_host name", "my-host-name-7f3a"},
		{"--odd--", "odd-7f3a"},
		{"", "device-7f3a"},
		{"...", "device-7f3a"},
		{"ÉÉÉ", "device-7f3a"},
		{strings.Repeat("h", 80), strings.Repeat("h", 58) + "-7f3a"},
		{strings.Repeat("h", 57) + "-xyz", strings.Repeat("h", 57) + "-7f3a"},
	}
	for _, tt := range tests {
		got := deviceID(tt.host, "7f3a")
		if got != tt.want {
			t.Errorf("deviceID(%q) = %q, want %q", tt.host, got, tt.want)
		}
		if err := ValidateDeviceID(got); err != nil {
			t.Errorf("deviceID(%q) = %q is invalid: %v", tt.host, got, err)
		}
	}
}

func TestGenerateDeviceID(t *testing.T) {
	id, err := GenerateDeviceID()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateDeviceID(id); err != nil {
		t.Fatal(err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", path, got, want)
	}
}

func TestResolveSettings(t *testing.T) {
	home := t.TempDir()
	if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(Path(home))
	if strings.Contains(string(raw), "tickets") || strings.Contains(string(raw), "resolve") {
		t.Errorf("default settings were written:\n%s", raw)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Resolve.AutoCreateEnabled() {
		t.Error("auto_create is off by default")
	}
	if got := cfg.Resolve.IgnoredBranches(); !slices.Equal(got, DefaultIgnoreBranches) {
		t.Errorf("ignored branches = %v", got)
	}

	data := `[device]
id = "laptop-7f3a"

[tickets]
prefixes = { bla = "linear", OPS = "jira" }

[resolve]
auto_create = false
ignore_branches = []
`
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Resolve.AutoCreateEnabled() {
		t.Error("auto_create = false is ignored")
	}
	if got := cfg.Resolve.IgnoredBranches(); got == nil || len(got) != 0 {
		t.Errorf("ignore_branches = [] gives %#v, want an empty list", got)
	}
	if got := cfg.Tickets.TicketPrefixes(); len(got) != 2 || got["BLA"] != "linear" || got["OPS"] != "jira" {
		t.Errorf("ticket prefixes = %v", got)
	}

	// Saved settings survive a round trip.
	if err := Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	again, err := Load(home)
	if err != nil || again.Resolve.AutoCreateEnabled() || len(again.Tickets.Prefixes) != 2 {
		t.Errorf("round trip = %+v, %v", again, err)
	}
}

func TestValidateSettings(t *testing.T) {
	for name, cfg := range map[string]Config{
		"prefix with a dash":   {Tickets: Tickets{Prefixes: map[string]string{"BL-A": "linear"}}},
		"prefix with a digit":  {Tickets: Tickets{Prefixes: map[string]string{"1BLA": "linear"}}},
		"uppercase tracker":    {Tickets: Tickets{Prefixes: map[string]string{"BLA": "Linear"}}},
		"empty tracker":        {Tickets: Tickets{Prefixes: map[string]string{"BLA": ""}}},
		"prefixes by case":     {Tickets: Tickets{Prefixes: map[string]string{"BLA": "linear", "bla": "jira"}}},
		"empty ignored branch": {Resolve: Resolve{IgnoreBranches: []string{"main", " "}}},
		"bad ignore glob":      {Resolve: Resolve{IgnoreBranches: []string{"wip/[bad"}}},
		"relative prices_url":  {PricesURL: "prices.json"},
		"ftp prices_url":       {PricesURL: "ftp://mirror.example.com/prices.json"},
		"negative price":       {Prices: map[string]ModelPrice{"claude-opus-5-5": {Output: ptr(-1)}}},
		"NaN price":            {Prices: map[string]ModelPrice{"claude-opus-5-5": {Input: ptr(math.NaN())}}},
		"empty price model":    {Prices: map[string]ModelPrice{" ": {Input: ptr(1)}}},
		"unknown summary mode": {Summary: Summary{Mode: "gpt"}},
		"unknown provider":     {Summary: Summary{Mode: "llm", Provider: "gemini"}},
		"bad base_url":         {Summary: Summary{Provider: "openai", BaseURL: "ftp://x"}},
		"base_url credentials": {Summary: Summary{BaseURL: "https://u:p@api.example.com"}},
		"compat without url":   {Summary: Summary{Provider: "openai-compat", Model: "llama3"}},
		"compat without model": {Summary: Summary{Provider: "openai-compat", BaseURL: "http://localhost:11434/v1"}},
		"key as api_key_env":   {Summary: Summary{APIKeyEnv: "sk-ant-FAKE-abc"}},
		"tiny summary":         {Summary: Summary{MaxChars: 10}},
		"negative idle":        {Summary: Summary{IdleMinutes: -1}},
		"negative prompt cost": {Inbox: Inbox{PromptMinCostUSD: ptr(-0.1)}},
		"NaN prompt cost":      {Inbox: Inbox{PromptMinCostUSD: ptr(math.NaN())}},
		"zero prompt turns":    {Inbox: Inbox{PromptMinTurns: intPtr(0)}},
		"unknown ref mode":     {Sync: Sync{RemoteURL: "/srv/data.git", RefMode: "tags"}},
		"remote option":        {Sync: Sync{RemoteURL: "--upload-pack=evil"}},
		"remote with space":    {Sync: Sync{RemoteURL: "git@github.com:me/a b.git"}},
		"negative interval":    {Sync: Sync{MinIntervalSecs: -1}},
	} {
		cfg.Device.ID = "laptop-7f3a"
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: Validate accepted %+v", name, cfg)
		}
	}
}

func ptr(v float64) *float64 { return &v }

func intPtr(v int) *int { return &v }

func TestInboxSettings(t *testing.T) {
	var i Inbox
	if i.MinCostUSD() != 0.25 || i.MinTurns() != 4 {
		t.Errorf("defaults = %v %d", i.MinCostUSD(), i.MinTurns())
	}
	home := t.TempDir()
	if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(Path(home)); strings.Contains(string(raw), "inbox") || strings.Contains(string(raw), "prompt_") {
		t.Errorf("default inbox settings were written:\n%s", raw)
	}
	data := "[device]\nid = \"laptop-7f3a\"\n\n[inbox]\nprompt_min_cost_usd = 0\nprompt_min_turns = 10\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Inbox.MinCostUSD() != 0 || cfg.Inbox.MinTurns() != 10 {
		t.Errorf("inbox = %+v", cfg.Inbox)
	}
	if err := os.WriteFile(Path(home), []byte("[device]\nid = \"laptop-7f3a\"\n\n[inbox]\nprompt_min_turns = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home); err == nil || !strings.Contains(err.Error(), "prompt_min_turns") {
		t.Errorf("Load accepted prompt_min_turns = 0: %v", err)
	}
}

func TestSyncSettings(t *testing.T) {
	var s Sync
	if s.Mode() != RefModeCustom || !s.AutoSyncEnabled() || s.MinInterval() != 30 {
		t.Errorf("defaults = %q %v %d", s.Mode(), s.AutoSyncEnabled(), s.MinInterval())
	}
	home := t.TempDir()
	if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(Path(home)); strings.Contains(string(raw), "sync") {
		t.Errorf("default sync settings were written:\n%s", raw)
	}
	data := "[device]\nid = \"laptop-7f3a\"\n\n[sync]\nremote_url = \"git@github.com:me/skein-data.git\"\nref_mode = \"branch\"\nauto_sync = false\nmin_interval_secs = 120\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sync.RemoteURL != "git@github.com:me/skein-data.git" || cfg.Sync.Mode() != RefModeBranch || cfg.Sync.AutoSyncEnabled() || cfg.Sync.MinInterval() != 120 {
		t.Errorf("sync = %+v", cfg.Sync)
	}
}

func TestSummarySettings(t *testing.T) {
	var s Summary
	if !s.Enabled() || s.Max() != 320 || s.Idle() != 5 {
		t.Errorf("defaults = %v %d %d", s.Enabled(), s.Max(), s.Idle())
	}
	home := t.TempDir()
	data := "[device]\nid = \"laptop-7f3a\"\n\n[summary]\nmode = \"off\"\nmax_chars = 200\nidle_minutes = 10\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Summary.Enabled() || cfg.Summary.Max() != 200 || cfg.Summary.Idle() != 10 {
		t.Errorf("summary = %+v", cfg.Summary)
	}
}

func TestLLMSummarySettings(t *testing.T) {
	var s Summary
	if s.LLM() || s.LLMProvider() != "anthropic" || s.LLMModel() != DefaultAnthropicModel ||
		s.LLMBaseURL() != "https://api.anthropic.com" || s.LLMKeyEnv() != "ANTHROPIC_API_KEY" {
		t.Errorf("anthropic defaults = %v %s %s %s %s", s.LLM(), s.LLMProvider(), s.LLMModel(), s.LLMBaseURL(), s.LLMKeyEnv())
	}
	o := Summary{Mode: "llm", Provider: "openai"}
	if !o.LLM() || o.LLMModel() != DefaultOpenAIModel || o.LLMBaseURL() != "https://api.openai.com/v1" || o.LLMKeyEnv() != "OPENAI_API_KEY" {
		t.Errorf("openai defaults = %s %s %s", o.LLMModel(), o.LLMBaseURL(), o.LLMKeyEnv())
	}
	c := Summary{Mode: "llm", Provider: "openai-compat", BaseURL: "http://localhost:11434/v1/", Model: "llama3"}
	if err := c.validate(); err != nil || c.LLMBaseURL() != "http://localhost:11434/v1" || c.LLMKeyEnv() != "" {
		t.Errorf("compat = %v %s %q", err, c.LLMBaseURL(), c.LLMKeyEnv())
	}

	home := t.TempDir()
	data := "[device]\nid = \"laptop-7f3a\"\n\n[summary]\nmode = \"llm\"\nprovider = \"openai\"\nmodel = \"gpt-x\"\napi_key_env = \"MY_KEY\"\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Summary.LLM() || cfg.Summary.LLMModel() != "gpt-x" || cfg.Summary.LLMKeyEnv() != "MY_KEY" {
		t.Errorf("summary = %+v", cfg.Summary)
	}

	// An API key in config.toml is refused, and never echoed.
	data = "[device]\nid = \"laptop-7f3a\"\n\n[summary]\nmode = \"llm\"\napi_key = \"sk-ant-FAKE-0123456789\"\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home); err == nil || !strings.Contains(err.Error(), "api_key_env") || strings.Contains(err.Error(), "FAKE") {
		t.Errorf("api_key in config = %v", err)
	}
}

func TestPriceSettings(t *testing.T) {
	home := t.TempDir()
	if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(Path(home))
	if strings.Contains(string(raw), "prices") {
		t.Errorf("default price settings were written:\n%s", raw)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.PricesSource(); got != DefaultPricesURL {
		t.Errorf("default prices source = %q", got)
	}

	data := `prices_url = "https://mirror.example.com/litellm.json"

[device]
id = "laptop-7f3a"

[prices."claude-opus-5-5"]
output = 18.5

[prices.my-model]
input = 1
output = 2
cache_write_1h = 0
`
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.PricesSource(); got != "https://mirror.example.com/litellm.json" {
		t.Errorf("prices source = %q", got)
	}
	opus := cfg.Prices["claude-opus-5-5"]
	if opus.Output == nil || *opus.Output != 18.5 || opus.Input != nil {
		t.Errorf("opus override = %+v", opus)
	}
	mine := cfg.Prices["my-model"]
	if mine.CacheWrite1h == nil || *mine.CacheWrite1h != 0 || mine.CacheRead != nil {
		t.Errorf("my-model override = %+v", mine)
	}

	// Saved settings survive a round trip, with prices_url before any table.
	if err := Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	again, err := Load(home)
	if err != nil || again.PricesURL != cfg.PricesURL || len(again.Prices) != 2 || *again.Prices["claude-opus-5-5"].Output != 18.5 {
		t.Errorf("round trip = %+v, %v", again, err)
	}
}

func TestLoadLeavesOutBadPrices(t *testing.T) {
	for name, prices := range map[string]string{
		"negative price": "[prices.my-model]\ninput = -1\noutput = 2\n",
		"wrong type":     "[prices.my-model]\ninput = \"cheap\"\noutput = 2\n",
		"not a table":    "[prices]\nmy-model = 3\n",
	} {
		home := t.TempDir()
		if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}, PricesURL: "https://mirror.example.com/p.json"}); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(Path(home))
		if err := os.WriteFile(Path(home), append(raw, []byte("\n"+prices)...), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(home)
		if err != nil {
			t.Errorf("%s: Load = %v, want the prices left out", name, err)
			continue
		}
		if cfg.PricesErr == nil || !strings.Contains(cfg.PricesErr.Error(), "[prices]") || cfg.Prices != nil ||
			cfg.Device.ID != "laptop-7f3a" || cfg.PricesURL != "https://mirror.example.com/p.json" {
			t.Errorf("%s: Load = %+v", name, cfg)
		}
		if err := Save(home, cfg); err == nil {
			t.Errorf("%s: Save of a config with its prices left out succeeded", name)
		}
	}

	// A file that is broken outside [prices] still fails.
	home := t.TempDir()
	if err := os.WriteFile(Path(home), []byte("[device]\nid = 3\n[prices.x]\ninput = 1\noutput = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home); err == nil {
		t.Error("Load of a config with a bad device id succeeded")
	}
}

func TestMatchBranch(t *testing.T) {
	tests := []struct {
		pattern, branch string
		want            bool
	}{
		{"main", "main", true},
		{"main", "main-2", false},
		{"wip*", "wip", true},
		{"wip*", "wip-123", true},
		{"wip*", "wip/foo", false},
		{"wip/*", "wip/foo", true},
		{"wip/*", "wip/a/b", false},
		{"wip/**", "wip/foo", true},
		{"wip/**", "wip/a/b", true},
		{"wip/**", "wip", false},
		{"*/working", "allan/working", true},
		{"*/working", "working", false},
		{"**/working", "working", true},
		{"**/working", "allan/working", true},
		{"**/working", "team/allan/working", true},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/x/c", false},
		{"release/[0-9]*", "release/1.0", true},
		{"release/[0-9]*", "release/v1", false},
		{"**", "anything/at/all", true},
		{"**", "", false},
		{"", "main", false},
		{"[bad", "a", false},
	}
	for _, tc := range tests {
		if got := MatchBranch(tc.pattern, tc.branch); got != tc.want {
			t.Errorf("MatchBranch(%q, %q) = %v, want %v", tc.pattern, tc.branch, got, tc.want)
		}
	}
	if !BranchIgnored("allan/working", []string{"main", "*/working"}) {
		t.Error("BranchIgnored missed glob")
	}
	if BranchIgnored("feat/bla-1", []string{"main", "*/working"}) {
		t.Error("BranchIgnored matched non-ignored branch")
	}
}

func TestIndexSettings(t *testing.T) {
	var ix Index
	if !ix.IndexPromptsEnabled() {
		t.Error("index_prompts is off by default")
	}
	home := t.TempDir()
	if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(Path(home)); strings.Contains(string(raw), "index_prompts") {
		t.Errorf("default index settings were written:\n%s", raw)
	}
	data := "[device]\nid = \"laptop-7f3a\"\n\n[index]\nindex_prompts = false\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Index.IndexPromptsEnabled() {
		t.Error("index_prompts = false was ignored")
	}
}
