package redact

import (
	"strings"
	"testing"
)

// Every secret below is fake: made up for these tests, in the shape of a
// real one.

func TestScrubsSecrets(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"anthropic key", "export ANTHROPIC=sk-ant-FAKE0api03-abcdefghijklmnop done",
			"export ANTHROPIC=[REDACTED] done"},
		{"openai key", "used sk-proj-FAKEabcdefghijklmnopqrstu here", "used [REDACTED] here"},
		{"github token", "token ghp_FAKEabcdefghijklmnopqrstuvwxyz0123 leaked", "token [REDACTED] leaked"},
		{"github pat", "github_pat_FAKE11ABCDEFGHIJ_klmnopqrstuvwxyz", "[REDACTED]"},
		{"gitlab", "glpat-FAKEabcdefghijklmnop", "[REDACTED]"},
		{"slack", "xoxb-FAKE-1234567890-abcdef", "[REDACTED]"},
		{"aws access key id", "AKIAFAKE0123456789AB in env", "[REDACTED] in env"},
		{"google", "key AIzaFAKE0123456789abcdefghijklmnopqrstu", "key [REDACTED]"},
		{"stripe", "sk_live_FAKE0123456789abcdef", "[REDACTED]"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJGQUtFIn0.FAKEsignature0123", "[REDACTED]"},
		{"bearer", "curl -H 'Authorization: Bearer FAKEabc.def-123'", "curl -H 'Authorization: Bearer [REDACTED]'"},
		{"password assignment", `password=hunter2FAKE and more`, `password=[REDACTED] and more`},
		{"json api key", `{"api_key": "FAKE-not-a-real-key"}`, `{"api_key": [REDACTED]}`},
		{"env secret", "DB_SECRET: s3cr3tFAKE", "DB_SECRET: [REDACTED]"},
		{"flag", "run --token FAKEtok3n123 now", "run --token [REDACTED] now"},
		{"url userinfo", "cloned https://alice:FAKEpass@git.example.com/x.git", "cloned https://[REDACTED]@git.example.com/x.git"},
		{"pem", "key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIFAKE\nabc\n-----END RSA PRIVATE KEY-----\nafter",
			"key:\n[REDACTED PEM]\nafter"},
		{"cut pem", "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaFAKE", "[REDACTED PEM]"},
		{"high entropy", "the value Zx9FAKEq2Lm8Rt4Vb7Nc1Kw3 is set", "the value [REDACTED] is set"},
		{"hex api key", "key 0f3a9c1e5b7d2f4a6c8e0b1d3f5a7c9e here", "key [REDACTED] here"},
		{"base64 secret", "aws secret FAKEwJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "aws secret [REDACTED]"},
	}
	for _, c := range cases {
		if got := Text(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
		if again := Text(Text(c.in)); again != Text(c.in) {
			t.Errorf("%s: not idempotent: %q", c.name, again)
		}
	}
}

func TestKeepsIdentifiersAndProse(t *testing.T) {
	keep := []string{
		"fixed in 3f2a9c1 and 4b1d9e07c2a4f6e8b0d2c4a6e8f0b2d4c6e8a0b2",
		"sha256 e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"session 20be32c1-5d04-47dd-8bce-3dc1b9c89e33 resumed",
		"task 01JDXQ5V9K2M8T3R7N4P6W1ZBC created",
		"BLA-733 and SKE-13 are linked",
		"edited internal/scanner/claude/claude.go and docs/adr/0020-handoff-summaries.md",
		"/home/me/.codex/sessions/2026/12/01/rollout-2026-12-01T10-15-06-01a23119-d585-7e00-8531-66ebc83e69f4.jsonl",
		"events/2026/11/28/01JDXQ5V9K2M8T3R7N4P6W1ZBC.jsonl",
		"the token expired, so the auth flow retries; max_tokens=4096 and input_tokens: 20",
		"path: internal/auth/token.go",
		"git@github.com:allanclempe/skein.git",
		"TestCodexWorkerRecordsUsage passes",
		"a basic understanding of the bearer of bad news",
		"password=$DB_PASSWORD from the environment",
	}
	for _, s := range keep {
		if got := Text(s); got != s {
			t.Errorf("mangled:\n got %q\nwant %q", got, s)
		}
	}
}

func TestNothingLeaks(t *testing.T) {
	in := "Deployed with sk-ant-FAKEabcdefghijkl, ghp_FAKEabcdefghijklmnopqrstuvwxyz0123 and https://u:FAKEpw@h.example/"
	out := Text(in)
	for _, s := range []string{"sk-ant-FAKE", "ghp_FAKE", "FAKEpw"} {
		if strings.Contains(out, s) {
			t.Errorf("%q left in %q", s, out)
		}
	}
}
