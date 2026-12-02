package summary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/redact"
)

// LLMTimeout bounds one LLM call, the whole request included.
const LLMTimeout = 8 * time.Second

// MaxDigestBytes caps the digest sent to an LLM.
const MaxDigestBytes = 6 << 10

// maxResponseBytes caps what is read of an LLM's response.
const maxResponseBytes = 1 << 20

// anthropicVersion is the Messages API version skein speaks.
const anthropicVersion = "2023-06-01"

// LLM is the Generator of mode "llm" (ADR 0029): it sends the redacted
// digest, and nothing else of the session, to an Anthropic Messages or
// OpenAI Chat Completions compatible API over plain net/http, and
// redacts the answer again.
type LLM struct {
	Provider string
	Model    string
	BaseURL  string
	// KeyEnv names the environment variable the API key is read from at
	// each call; "" sends none (a local openai-compat server).
	KeyEnv string
	// Client sends the requests; nil means a client with LLMTimeout.
	Client *http.Client
	// Timeout bounds one call; 0 means LLMTimeout.
	Timeout time.Duration
}

// NewLLM returns the LLM generator of cfg's provider, model, base URL and
// key variable, defaults filled in.
func NewLLM(cfg config.Summary, client *http.Client) *LLM {
	return &LLM{
		Provider: cfg.LLMProvider(), Model: cfg.LLMModel(), BaseURL: cfg.LLMBaseURL(),
		KeyEnv: cfg.LLMKeyEnv(), Client: client,
	}
}

// Source is SourceLLM.
func (*LLM) Source() string { return SourceLLM }

// Errors an LLM call fails with; the heuristic writes the summary then.
var (
	ErrNoAPIKey    = errors.New("no API key")
	ErrEmptyAnswer = errors.New("empty answer")
)

// Generate asks the LLM for a summary of d, which must be redacted, in at
// most max characters. The answer is made one line, cut to max and
// redacted again. Errors never quote the digest or the answer.
func (l *LLM) Generate(ctx context.Context, d Digest, max int) (string, error) {
	key := ""
	if l.KeyEnv != "" {
		if key = strings.TrimSpace(os.Getenv(l.KeyEnv)); key == "" {
			return "", fmt.Errorf("%w in $%s", ErrNoAPIKey, l.KeyEnv)
		}
	}
	timeout := l.Timeout
	if timeout <= 0 {
		timeout = LLMTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	system := systemPrompt(max)
	user := digestText(d)
	var (
		req *http.Request
		err error
	)
	switch l.Provider {
	case config.ProviderAnthropic:
		req, err = l.anthropicRequest(ctx, key, system, user, max)
	case config.ProviderOpenAI, config.ProviderOpenAICompat:
		req, err = l.openAIRequest(ctx, key, system, user, max)
	default:
		return "", fmt.Errorf("unknown provider %q", l.Provider)
	}
	if err != nil {
		return "", err
	}
	client := l.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		// The URL holds no secret: base_url refuses user info.
		return "", fmt.Errorf("%s: %w", l.Provider, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", fmt.Errorf("%s: read response: %w", l.Provider, err)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%s: HTTP %d", l.Provider, resp.StatusCode)
	}
	var text string
	if l.Provider == config.ProviderAnthropic {
		text, err = anthropicText(body)
	} else {
		text, err = openAIText(body)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", l.Provider, err)
	}
	text = redact.Text(clip(strings.Join(strings.Fields(text), " "), max))
	if text == "" {
		return "", fmt.Errorf("%s: %w", l.Provider, ErrEmptyAnswer)
	}
	return text, nil
}

func systemPrompt(max int) string {
	return "You write handoff notes for software development sessions, for the next session to resume the work. " +
		"From the digest of a session, say in one plain-text line of at most " + strconv.Itoa(max) +
		" characters what the session got done and what it left open. " +
		"No preamble, no Markdown, no quotes; never repeat secrets or [REDACTED] markers."
}

// digestText renders d for the LLM in at most MaxDigestBytes: the title,
// the latest texts newest first, then the files.
func digestText(d Digest) string {
	var b strings.Builder
	if d.Title != "" {
		b.WriteString("Title or first prompt: " + clip(d.Title, 500) + "\n")
	}
	files := ""
	if len(d.Files) > 0 {
		files = "Files edited: " + clip(strings.Join(d.Files, ", "), 800) + "\n"
	}
	if len(d.Last) > 0 {
		if d.LastTrivial {
			b.WriteString("The session ended on a short reply. ")
		}
		b.WriteString("Latest assistant messages, newest first:\n")
		room := MaxDigestBytes - b.Len() - len(files) - 8*len(d.Last)
		each := room / len(d.Last)
		for _, t := range d.Last {
			b.WriteString("- " + clipBytes(t, each) + "\n")
		}
	}
	b.WriteString(files)
	return redact.Text(clipBytes(b.String(), MaxDigestBytes))
}

// clipBytes shortens s to at most n bytes, on a rune boundary.
func clipBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// maxTokens is the answer's token budget for max characters.
func maxTokens(max int) int { return max/2 + 64 }

func (l *LLM) anthropicRequest(ctx context.Context, key, system, user string, max int) (*http.Request, error) {
	body, err := json.Marshal(map[string]any{
		"model":      l.Model,
		"max_tokens": maxTokens(max),
		"system":     system,
		"messages":   []map[string]string{{"role": "user", "content": user}},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: invalid base_url", l.Provider)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", anthropicVersion)
	req.Header.Set("x-api-key", key)
	return req, nil
}

func (l *LLM) openAIRequest(ctx context.Context, key, system, user string, max int) (*http.Request, error) {
	payload := map[string]any{
		"model": l.Model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
	}
	// OpenAI's current models take max_completion_tokens; compatible
	// servers (Ollama, OpenRouter) still read max_tokens.
	if l.Provider == config.ProviderOpenAI {
		payload["max_completion_tokens"] = maxTokens(max)
	} else {
		payload["max_tokens"] = maxTokens(max)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: invalid base_url", l.Provider)
	}
	req.Header.Set("content-type", "application/json")
	if key != "" {
		req.Header.Set("authorization", "Bearer "+key)
	}
	return req, nil
}

func anthropicText(body []byte) (string, error) {
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", errors.New("unreadable response")
	}
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, " "), nil
}

func openAIText(body []byte) (string, error) {
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", errors.New("unreadable response")
	}
	if len(r.Choices) == 0 {
		return "", nil
	}
	return r.Choices[0].Message.Content, nil
}
