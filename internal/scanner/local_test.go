package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
)

func TestDigestAddPrompt(t *testing.T) {
	var d Digest
	d.AddPrompt("  ")
	d.AddPrompt("first prompt")
	d.AddPrompt("first prompt") // duplicate consecutive skipped
	if d.FirstPrompt != "first prompt" || len(d.Prompts) != 1 {
		t.Fatalf("after first = %q, %q", d.FirstPrompt, d.Prompts)
	}
	for i := 1; i <= DigestPrompts+5; i++ {
		d.AddPrompt(fmt.Sprintf("prompt %d", i))
	}
	if len(d.Prompts) != DigestPrompts {
		t.Fatalf("len(Prompts) = %d, want %d", len(d.Prompts), DigestPrompts)
	}
	if d.Prompts[0] != "first prompt" {
		t.Errorf("initial prompt lost: got %q", d.Prompts[0])
	}
	if got := d.Prompts[DigestPrompts-1]; got != fmt.Sprintf("prompt %d", DigestPrompts+5) {
		t.Errorf("latest prompt = %q", got)
	}
	d.AddPrompt(strings.Repeat("x", digestPromptRunes+50))
	if got := len([]rune(d.Prompts[DigestPrompts-1])); got != digestPromptRunes {
		t.Errorf("prompt runes = %d, want %d", got, digestPromptRunes)
	}

	// Secret straddling the 500-rune cap boundary is redacted before truncation.
	var boundary Digest
	boundary.AddPrompt(strings.Repeat("a ", 243) + "ghp_1234567890abcdef1234567890abcdef1234")
	if len(boundary.Prompts) != 1 || strings.Contains(boundary.Prompts[0], "ghp_") || !strings.Contains(boundary.Prompts[0], "[REDACTED]") {
		t.Errorf("boundary secret not redacted before cap: %q", boundary.Prompts)
	}
}

func TestBuildThreadLocalRedactsAndRespectsFlag(t *testing.T) {
	mtime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	d := &Digest{
		Title:   "Fix auth with sk-ant-api03-SECRETSECRETSECRET1234567890\nnow",
		Prompts: []string{"use token ghp_1234567890abcdef1234567890abcdef1234 for test", "second\n\tprompt"},
		Files:   []string{"a.go"},
		Turns:   2,
	}
	got := BuildThreadLocal(event.HarnessClaude, "s1", "/tmp/s1.jsonl", mtime, d, true)
	if strings.Contains(got.Title, "SECRET") || strings.Contains(got.Title, "\n") {
		t.Errorf("title not redacted/single-line: %q", got.Title)
	}
	if len(got.Prompts) != 2 || strings.Contains(got.Prompts[0], "ghp_") || got.Prompts[1] != "second prompt" {
		t.Errorf("prompts = %q", got.Prompts)
	}
	if got.SourcePath != "/tmp/s1.jsonl" || got.Turns == nil || *got.Turns != 2 {
		t.Errorf("local = %+v", got)
	}

	off := BuildThreadLocal(event.HarnessClaude, "s1", "/tmp/s1.jsonl", mtime, d, false)
	if len(off.Prompts) != 0 {
		t.Errorf("indexPrompts=false still kept prompts: %q", off.Prompts)
	}
	if off.Title == "" {
		t.Error("indexPrompts=false dropped harness title")
	}

	// Multiline PEM block is redacted before collapsing newlines.
	pem := "check key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234567890\n-----END RSA PRIVATE KEY-----\nplease"
	gotPEM := sanitizeLocalText(pem, 160)
	if strings.Contains(gotPEM, "MIIEp") || !strings.Contains(gotPEM, "[REDACTED PEM]") {
		t.Errorf("multiline PEM leaked: %q", gotPEM)
	}
}

func TestPruneDeletedPrompts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ix, err := index.Open(ctx, filepath.Join(dir, index.FileName))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	keepFile := filepath.Join(dir, "keep.jsonl")
	goneFile := filepath.Join(dir, "gone.jsonl")
	if err := os.WriteFile(keepFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ix.PutThreadLocal(ctx, index.ThreadLocal{
		Harness: event.HarnessClaude, Session: "keep", SourcePath: keepFile,
		Title: "Keep title", Prompts: []string{"keep prompt alpha"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ix.PutThreadLocal(ctx, index.ThreadLocal{
		Harness: event.HarnessClaude, Session: "gone", SourcePath: goneFile,
		Title: "Gone title", Prompts: []string{"deleted prompt beta"},
	}); err != nil {
		t.Fatal(err)
	}

	pruned, err := PruneDeletedPrompts(ctx, ix, true)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneDeletedPrompts = %d, %v; want 1", pruned, err)
	}
	if hits, err := ix.SearchPrompts(ctx, "beta", 10, true); err != nil || len(hits) != 0 {
		t.Fatalf("deleted transcript prompt still searchable: %+v, %v", hits, err)
	}
	if hits, err := ix.SearchPrompts(ctx, "alpha", 10, true); err != nil || len(hits) != 1 {
		t.Fatalf("existing transcript prompt lost: %+v, %v", hits, err)
	}

	// Disabling indexPrompts clears all stored prompts.
	if _, err := PruneDeletedPrompts(ctx, ix, false); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.SearchPrompts(ctx, "alpha", 10, true); err != nil || len(hits) != 0 {
		t.Fatalf("prompts left after disable: %+v, %v", hits, err)
	}
}
