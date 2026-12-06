// Package config resolves skein's data directory and reads and writes its
// config.toml, which holds the device identity and settings.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	// EnvHome overrides the data directory when no --home flag is given.
	EnvHome = "SKEIN_HOME"
	// DirName is the data directory's name under the user's home directory.
	DirName = ".skein"
	// FileName is the config file's name in the data directory.
	FileName = "config.toml"

	dirMode  = 0o700
	fileMode = 0o600
)

// ErrNotInitialized is returned by Load when the data directory holds no
// config.toml, that is, `skein init` has not run for it.
var ErrNotInitialized = errors.New("skein is not initialized")

// Config is the content of config.toml.
type Config struct {
	// PricesURL is where `skein prices update` fetches LiteLLM's price
	// list from, for a mirror or proxy; "" means DefaultPricesURL.
	PricesURL string  `toml:"prices_url,omitempty"`
	Device    Device  `toml:"device"`
	Tickets   Tickets `toml:"tickets,omitempty"`
	Resolve   Resolve `toml:"resolve,omitempty"`
	Index     Index   `toml:"index,omitempty"`
	Summary   Summary `toml:"summary,omitempty"`
	Inbox     Inbox   `toml:"inbox,omitempty"`
	Sync      Sync    `toml:"sync,omitempty"`
	// Prices overrides the price table per model ([prices."<model>"]).
	Prices map[string]ModelPrice `toml:"prices,omitempty"`
	// PricesErr is why Load left out the [prices] overrides, which it does
	// rather than fail, so a bad price never stops the commands that only
	// read costs, or the hooks (ADR 0015); nil when they are valid.
	PricesErr error `toml:"-"`
}

// DefaultPricesURL is LiteLLM's price list, the default source of
// `skein prices update`.
const DefaultPricesURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

// ModelPrice overrides one model's prices, in USD per million tokens. A nil
// field keeps the price table's value for the model.
type ModelPrice struct {
	Input        *float64 `toml:"input,omitempty"`
	Output       *float64 `toml:"output,omitempty"`
	CacheRead    *float64 `toml:"cache_read,omitempty"`
	CacheWrite   *float64 `toml:"cache_write,omitempty"`
	CacheWrite1h *float64 `toml:"cache_write_1h,omitempty"`
}

// PricesSource returns the configured prices_url, else DefaultPricesURL.
func (cfg *Config) PricesSource() string {
	if cfg.PricesURL != "" {
		return cfg.PricesURL
	}
	return DefaultPricesURL
}

// ValidatePricesURL reports whether u is an absolute http or https URL.
func ValidatePricesURL(u string) error {
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("invalid prices_url %q: use an http or https URL", u)
	}
	return nil
}

// Tickets configures how ticket keys are recognised.
type Tickets struct {
	// Prefixes maps a ticket key prefix (BLA, for BLA-733) to the tracker
	// its tickets live in (linear). Only keys with a configured prefix are
	// detected in branch names. Prefixes match in any case.
	Prefixes map[string]string `toml:"prefixes,omitempty"`
}

// Resolve configures how a session's task is resolved.
type Resolve struct {
	// AutoCreate creates a task for a ticket key found in the branch when
	// no open task is linked to it; nil means the default, true.
	AutoCreate *bool `toml:"auto_create,omitempty"`
	// IgnoreBranches are branches that never map to a task, by name or
	// ticket key; nil means DefaultIgnoreBranches, an empty list none.
	IgnoreBranches []string `toml:"ignore_branches,omitempty"`
}

// DefaultIgnoreBranches are the branches resolution ignores unless
// [resolve] ignore_branches says otherwise: shared trunks and a detached
// HEAD, which many unrelated tasks pass through.
var DefaultIgnoreBranches = []string{"main", "master", "develop", "trunk", "HEAD"}

// AutoCreateEnabled reports whether auto_create is on (the default).
func (r Resolve) AutoCreateEnabled() bool {
	return r.AutoCreate == nil || *r.AutoCreate
}

// IgnoredBranches returns the configured ignore_branches, or
// DefaultIgnoreBranches when none is configured.
func (r Resolve) IgnoredBranches() []string {
	if r.IgnoreBranches == nil {
		return slices.Clone(DefaultIgnoreBranches)
	}
	return r.IgnoreBranches
}

// Index configures the local search index (~/.skein/index.db).
type Index struct {
	// IndexPrompts indexes redacted typed prompts from local transcripts in
	// thread_local / prompts_fts for unified search (ADR 0033); nil means the
	// default, true. Prompts are never written into events or synced.
	IndexPrompts *bool `toml:"index_prompts,omitempty"`
}

// IndexPromptsEnabled reports whether local prompt indexing is on (the default).
func (i Index) IndexPromptsEnabled() bool {
	return i.IndexPrompts == nil || *i.IndexPrompts
}

// Summary configures the handoff summaries written when sessions end
// (ADR 0020), and the optional LLM summarizer (ADR 0029).
type Summary struct {
	// Mode is SummaryHeuristic (the default when ""), SummaryLLM or
	// SummaryOff. Only SummaryLLM ever calls an LLM: an API key in the
	// environment alone never does.
	Mode string `toml:"mode,omitempty"`
	// MaxChars caps a summary's length in characters; 0 means
	// DefaultSummaryMaxChars.
	MaxChars int `toml:"max_chars,omitempty"`
	// IdleMinutes is how long a session's transcript must be unchanged
	// before `skein scan` summarizes it; 0 means DefaultSummaryIdleMinutes.
	IdleMinutes int `toml:"idle_minutes,omitempty"`
	// Provider is the LLM API: ProviderAnthropic (the default when ""),
	// ProviderOpenAI or ProviderOpenAICompat.
	Provider string `toml:"provider,omitempty"`
	// Model is the LLM model; "" means the provider's default.
	Model string `toml:"model,omitempty"`
	// BaseURL is the API's base URL; "" means the provider's default.
	// It is required for ProviderOpenAICompat.
	BaseURL string `toml:"base_url,omitempty"`
	// APIKeyEnv names the environment variable holding the API key; ""
	// means the provider's default. The key itself is never stored here.
	APIKeyEnv string `toml:"api_key_env,omitempty"`
}

// Summary modes.
const (
	SummaryHeuristic = "heuristic"
	SummaryLLM       = "llm"
	SummaryOff       = "off"
)

// LLM providers of the summarizer.
const (
	// ProviderAnthropic is Anthropic's Messages API.
	ProviderAnthropic = "anthropic"
	// ProviderOpenAI is OpenAI's Chat Completions API.
	ProviderOpenAI = "openai"
	// ProviderOpenAICompat is any Chat Completions compatible API at
	// base_url (Ollama, OpenRouter, a gateway).
	ProviderOpenAICompat = "openai-compat"
)

// Summary defaults.
const (
	DefaultSummaryMaxChars    = 320
	DefaultSummaryIdleMinutes = 5

	DefaultAnthropicModel   = "claude-haiku-5-5"
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	DefaultAnthropicKeyEnv  = "ANTHROPIC_API_KEY"
	DefaultOpenAIModel      = "gpt-6-luna"
	DefaultOpenAIBaseURL    = "https://api.openai.com/v1"
	DefaultOpenAIKeyEnv     = "OPENAI_API_KEY"
)

// Enabled reports whether summaries are written.
func (s Summary) Enabled() bool { return s.Mode != SummaryOff }

// LLM reports whether summaries are asked of an LLM (mode = "llm").
func (s Summary) LLM() bool { return s.Mode == SummaryLLM }

// Max returns max_chars, or its default.
func (s Summary) Max() int {
	if s.MaxChars <= 0 {
		return DefaultSummaryMaxChars
	}
	return s.MaxChars
}

// Idle returns idle_minutes, or its default.
func (s Summary) Idle() int {
	if s.IdleMinutes <= 0 {
		return DefaultSummaryIdleMinutes
	}
	return s.IdleMinutes
}

// LLMProvider returns provider, or its default.
func (s Summary) LLMProvider() string {
	if s.Provider == "" {
		return ProviderAnthropic
	}
	return s.Provider
}

// LLMModel returns model, or the provider's default ("" for
// openai-compat, which has none).
func (s Summary) LLMModel() string {
	if s.Model != "" {
		return s.Model
	}
	switch s.LLMProvider() {
	case ProviderAnthropic:
		return DefaultAnthropicModel
	case ProviderOpenAI:
		return DefaultOpenAIModel
	}
	return ""
}

// LLMBaseURL returns base_url without a trailing slash, or the
// provider's default ("" for openai-compat).
func (s Summary) LLMBaseURL() string {
	if s.BaseURL != "" {
		return strings.TrimRight(s.BaseURL, "/")
	}
	switch s.LLMProvider() {
	case ProviderAnthropic:
		return DefaultAnthropicBaseURL
	case ProviderOpenAI:
		return DefaultOpenAIBaseURL
	}
	return ""
}

// LLMKeyEnv returns api_key_env, or the provider's default ("" for
// openai-compat: a local server needs no key).
func (s Summary) LLMKeyEnv() string {
	if s.APIKeyEnv != "" {
		return s.APIKeyEnv
	}
	switch s.LLMProvider() {
	case ProviderAnthropic:
		return DefaultAnthropicKeyEnv
	case ProviderOpenAI:
		return DefaultOpenAIKeyEnv
	}
	return ""
}

// envNamePattern is an environment variable's name.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validate reports the first invalid [summary] setting.
func (s Summary) validate() error {
	switch s.Mode {
	case "", SummaryHeuristic, SummaryLLM, SummaryOff:
	default:
		return fmt.Errorf("invalid summary mode %q: use %q, %q or %q", s.Mode, SummaryHeuristic, SummaryLLM, SummaryOff)
	}
	if s.MaxChars < 0 || (s.MaxChars > 0 && s.MaxChars < 40) {
		return fmt.Errorf("invalid summary max_chars %d: use 40 or more", s.MaxChars)
	}
	if s.IdleMinutes < 0 {
		return fmt.Errorf("invalid summary idle_minutes %d: use 1 or more", s.IdleMinutes)
	}
	switch s.Provider {
	case "", ProviderAnthropic, ProviderOpenAI, ProviderOpenAICompat:
	default:
		return fmt.Errorf("invalid summary provider %q: use %q, %q or %q", s.Provider, ProviderAnthropic, ProviderOpenAI, ProviderOpenAICompat)
	}
	if s.BaseURL != "" {
		if u, err := url.Parse(s.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return fmt.Errorf("invalid summary base_url %q: use an http or https URL without credentials", s.BaseURL)
		}
	}
	if s.Provider == ProviderOpenAICompat && (s.BaseURL == "" || strings.TrimSpace(s.Model) == "") {
		return fmt.Errorf("summary provider %q needs base_url and model", ProviderOpenAICompat)
	}
	if s.Model != "" && strings.TrimSpace(s.Model) == "" {
		return errors.New("invalid summary model: empty")
	}
	if s.APIKeyEnv != "" && !envNamePattern.MatchString(s.APIKeyEnv) {
		return fmt.Errorf("invalid summary api_key_env %q: name an environment variable, such as %s; never put the key itself in config.toml", s.APIKeyEnv, DefaultAnthropicKeyEnv)
	}
	return nil
}

// Inbox configures triage of unattached threads (ADR 0023) and the
// one-time nudge to attach a substantial one when a session stops
// (ADR 0024).
type Inbox struct {
	// PromptMinCostUSD is the unclaimed cost in USD from which a stopping
	// unattached session is asked once to attach; nil means
	// DefaultPromptMinCostUSD.
	PromptMinCostUSD *float64 `toml:"prompt_min_cost_usd,omitempty"`
	// PromptMinTurns is the number of prompts from which it is asked,
	// whatever its cost; nil means DefaultPromptMinTurns.
	PromptMinTurns *int `toml:"prompt_min_turns,omitempty"`
}

// Inbox defaults.
const (
	DefaultPromptMinCostUSD = 0.25
	DefaultPromptMinTurns   = 4
)

// MinCostUSD returns prompt_min_cost_usd, or its default.
func (i Inbox) MinCostUSD() float64 {
	if i.PromptMinCostUSD == nil {
		return DefaultPromptMinCostUSD
	}
	return *i.PromptMinCostUSD
}

// MinTurns returns prompt_min_turns, or its default.
func (i Inbox) MinTurns() int {
	if i.PromptMinTurns == nil {
		return DefaultPromptMinTurns
	}
	return *i.PromptMinTurns
}

// Sync configures syncing the event log through a git remote (ADR 0002,
// ADR 0025).
type Sync struct {
	// RemoteURL is the git remote the device's ref is pushed to and other
	// devices' refs are fetched from; "" means sync is off.
	RemoteURL string `toml:"remote_url,omitempty"`
	// RefMode is RefModeCustom (the default when "") or RefModeBranch.
	RefMode string `toml:"ref_mode,omitempty"`
	// AutoSync lets sessions start a sync in the background when they end;
	// nil means the default, true.
	AutoSync *bool `toml:"auto_sync,omitempty"`
	// MinIntervalSecs is the least time between two automatic syncs; 0
	// means DefaultSyncMinIntervalSecs.
	MinIntervalSecs int `toml:"min_interval_secs,omitempty"`
}

// Sync ref modes: where a device's ref lives on the remote.
const (
	// RefModeCustom pushes to refs/skein/dev/<device> on the remote.
	RefModeCustom = "custom"
	// RefModeBranch pushes to the branch skein/dev/<device>, for hosts
	// that refuse refs outside refs/heads and refs/tags.
	RefModeBranch = "branch"
)

// DefaultSyncMinIntervalSecs is the default min_interval_secs.
const DefaultSyncMinIntervalSecs = 30

// Mode returns ref_mode, or its default.
func (s Sync) Mode() string {
	if s.RefMode == "" {
		return RefModeCustom
	}
	return s.RefMode
}

// AutoSyncEnabled reports whether auto_sync is on (the default).
func (s Sync) AutoSyncEnabled() bool { return s.AutoSync == nil || *s.AutoSync }

// MinInterval returns min_interval_secs, or its default.
func (s Sync) MinInterval() int {
	if s.MinIntervalSecs <= 0 {
		return DefaultSyncMinIntervalSecs
	}
	return s.MinIntervalSecs
}

// ValidateRefMode reports whether mode is a ref mode.
func ValidateRefMode(mode string) error {
	switch mode {
	case RefModeCustom, RefModeBranch:
		return nil
	}
	return fmt.Errorf("invalid sync ref_mode %q: use %q or %q", mode, RefModeCustom, RefModeBranch)
}

// ValidateRemoteURL reports whether u can be a sync remote: not empty, no
// whitespace or control characters, and not an option git would parse.
func ValidateRemoteURL(u string) error {
	if strings.TrimSpace(u) == "" {
		return errors.New("empty sync remote_url")
	}
	if strings.HasPrefix(u, "-") || strings.ContainsFunc(u, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return fmt.Errorf("invalid sync remote_url %q", u)
	}
	return nil
}

// TicketPrefixes returns the configured prefixes in upper case, each with
// its tracker.
func (t Tickets) TicketPrefixes() map[string]string {
	out := make(map[string]string, len(t.Prefixes))
	for prefix, provider := range t.Prefixes {
		out[strings.ToUpper(prefix)] = provider
	}
	return out
}

var (
	prefixPattern   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
	providerPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

// Validate reports the first invalid setting in cfg, price overrides
// included.
func (cfg *Config) Validate() error {
	if err := cfg.validateSettings(); err != nil {
		return err
	}
	return cfg.ValidatePrices()
}

// validateSettings reports the first invalid setting in cfg but the price
// overrides.
func (cfg *Config) validateSettings() error {
	if err := ValidateDeviceID(cfg.Device.ID); err != nil {
		return err
	}
	seen := map[string]string{}
	for prefix, provider := range cfg.Tickets.Prefixes {
		if !prefixPattern.MatchString(prefix) {
			return fmt.Errorf("invalid ticket prefix %q: use a letter followed by letters and digits", prefix)
		}
		if !providerPattern.MatchString(provider) {
			return fmt.Errorf("invalid tracker %q for ticket prefix %s: use a lowercase name such as linear or jira", provider, prefix)
		}
		upper := strings.ToUpper(prefix)
		if other, ok := seen[upper]; ok {
			return fmt.Errorf("ticket prefixes %q and %q differ only in case", other, prefix)
		}
		seen[upper] = prefix
	}
	for _, b := range cfg.Resolve.IgnoreBranches {
		if err := ValidateBranchPattern(b); err != nil {
			return err
		}
	}
	if err := cfg.Summary.validate(); err != nil {
		return err
	}
	if v := cfg.Inbox.PromptMinCostUSD; v != nil && (*v < 0 || math.IsNaN(*v) || math.IsInf(*v, 0)) {
		return fmt.Errorf("invalid inbox prompt_min_cost_usd %v: use a number of USD, 0 or more", *v)
	}
	if v := cfg.Inbox.PromptMinTurns; v != nil && *v < 1 {
		return fmt.Errorf("invalid inbox prompt_min_turns %d: use 1 or more", *v)
	}
	if cfg.Sync.RemoteURL != "" {
		if err := ValidateRemoteURL(cfg.Sync.RemoteURL); err != nil {
			return err
		}
	}
	if cfg.Sync.RefMode != "" {
		if err := ValidateRefMode(cfg.Sync.RefMode); err != nil {
			return err
		}
	}
	if cfg.Sync.MinIntervalSecs < 0 {
		return fmt.Errorf("invalid sync min_interval_secs %d: use 1 or more", cfg.Sync.MinIntervalSecs)
	}
	if cfg.PricesURL != "" {
		if err := ValidatePricesURL(cfg.PricesURL); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePrices reports the first invalid price override in cfg.
func (cfg *Config) ValidatePrices() error {
	for model, p := range cfg.Prices {
		if strings.TrimSpace(model) == "" {
			return errors.New("prices holds an empty model name")
		}
		for _, f := range []struct {
			name string
			v    *float64
		}{{"input", p.Input}, {"output", p.Output}, {"cache_read", p.CacheRead}, {"cache_write", p.CacheWrite}, {"cache_write_1h", p.CacheWrite1h}} {
			if f.v != nil && (*f.v < 0 || math.IsNaN(*f.v) || math.IsInf(*f.v, 0)) {
				return fmt.Errorf("invalid price %s for model %q: use a number of USD per million tokens, 0 or more", f.name, model)
			}
		}
	}
	return nil
}

// Device identifies this machine. Its id names the device's git ref and is
// part of every HLC timestamp it issues.
type Device struct {
	ID string `toml:"id"`
}

// ResolveHome returns the absolute data directory: flag when set, else
// $SKEIN_HOME when set, else ~/.skein. It is the same on every OS.
func ResolveHome(flag string) (string, error) {
	dir := flag
	if dir == "" {
		dir = os.Getenv(EnvHome)
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		dir = filepath.Join(home, DirName)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve data directory %q: %w", dir, err)
	}
	return abs, nil
}

// Path returns the path of config.toml in home.
func Path(home string) string {
	return filepath.Join(home, FileName)
}

// EnsureHome creates home with mode 0700 when it does not exist.
func EnsureHome(home string) error {
	if err := os.MkdirAll(home, dirMode); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	return nil
}

// Load reads config.toml from home. It returns an error wrapping
// ErrNotInitialized when the file does not exist, and an error when the
// device id or another setting is invalid. Unknown keys are ignored.
//
// Invalid [prices] overrides, values of the wrong type included, do not fail
// it: they are left out and PricesErr says why.
func Load(home string) (*Config, error) {
	raw, err := os.ReadFile(Path(home))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w in %s", ErrNotInitialized, home)
		}
		return nil, fmt.Errorf("read %s: %w", Path(home), err)
	}
	if err := checkNoAPIKey(raw); err != nil {
		return nil, fmt.Errorf("%s: %w", Path(home), err)
	}
	var cfg Config
	if _, err := toml.Decode(string(raw), &cfg); err != nil {
		cfg, err = decodeWithoutPrices(raw, err)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", Path(home), err)
		}
	}
	if err := cfg.validateSettings(); err != nil {
		return nil, fmt.Errorf("%s: %w", Path(home), err)
	}
	if cfg.PricesErr == nil {
		cfg.PricesErr = cfg.ValidatePrices()
	}
	if cfg.PricesErr != nil {
		cfg.PricesErr = fmt.Errorf("%s: [prices]: %w", Path(home), cfg.PricesErr)
		cfg.Prices = nil
	}
	return &cfg, nil
}

// checkNoAPIKey rejects an API key written into [summary]: it belongs in
// the environment variable api_key_env names, never in config.toml.
func checkNoAPIKey(raw []byte) error {
	var doc struct {
		Summary map[string]any `toml:"summary"`
	}
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return nil // the full decode reports it
	}
	for _, k := range []string{"api_key", "apikey", "key", "token"} {
		if _, ok := doc.Summary[k]; ok {
			return fmt.Errorf("[summary] %s: never store an API key in config.toml; set api_key_env to the name of the environment variable holding it", k)
		}
	}
	return nil
}

// decodeWithoutPrices decodes raw, which failed to decode with decodeErr,
// again without its prices table. It succeeds only when the table was the
// problem, recording decodeErr as PricesErr.
func decodeWithoutPrices(raw []byte, decodeErr error) (Config, error) {
	var doc map[string]any
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return Config{}, decodeErr
	}
	if _, ok := doc["prices"]; !ok {
		return Config{}, decodeErr
	}
	delete(doc, "prices")
	rest, err := toml.Marshal(doc)
	if err != nil {
		return Config{}, decodeErr
	}
	var cfg Config
	if _, err := toml.Decode(string(rest), &cfg); err != nil {
		return Config{}, decodeErr
	}
	cfg.PricesErr = decodeErr
	return cfg, nil
}

// Save writes cfg to config.toml in home atomically (temporary file, then
// rename) with mode 0600, creating home when needed.
func Save(home string, cfg *Config) error {
	if cfg.PricesErr != nil {
		return fmt.Errorf("not saving a config whose price overrides were left out: %w", cfg.PricesErr)
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := EnsureHome(home); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(home, "."+FileName+"-*")
	if err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(fileMode); err != nil {
		tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := toml.NewEncoder(tmp).Encode(cfg); err != nil {
		tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmp.Name(), Path(home)); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// deviceIDPattern is a lowercase DNS label: 1 to 63 characters of a-z, 0-9
// and '-', not starting or ending with '-'. It has no '.', which separates
// the parts of an HLC timestamp.
var deviceIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

const maxDeviceIDLen = 63

// ValidateDeviceID reports whether id is a valid device id.
func ValidateDeviceID(id string) error {
	if len(id) > maxDeviceIDLen || !deviceIDPattern.MatchString(id) {
		return fmt.Errorf("invalid device id %q: use 1 to 63 lowercase letters, digits and '-', not starting or ending with '-'", id)
	}
	return nil
}

// GenerateDeviceID returns a default device id, "<short-host>-<4 hex>", from
// the machine's host name and a random suffix.
func GenerateDeviceID() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate device id: %w", err)
	}
	return deviceID(host, hex.EncodeToString(b[:])), nil
}

// deviceID builds "<short-host>-<suffix>": the host name up to its first '.',
// lowercased, with runs of other characters turned into '-', trimmed to fit
// a DNS label, or "device" when nothing usable is left.
func deviceID(host, suffix string) string {
	short, _, _ := strings.Cut(strings.ToLower(host), ".")
	var sb strings.Builder
	dash := false
	for _, r := range short {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			dash = false
		} else if !dash {
			sb.WriteByte('-')
			dash = true
		}
	}
	name := strings.Trim(sb.String(), "-")
	if limit := maxDeviceIDLen - len(suffix) - 1; len(name) > limit {
		name = strings.TrimRight(name[:limit], "-")
	}
	if name == "" {
		name = "device"
	}
	return name + "-" + suffix
}
