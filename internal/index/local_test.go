package index

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
)

func TestThreadLocalSurvivesRebuilds(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	me, _ := newDevice(t, laptop)
	path := filepath.Join(t.TempDir(), FileName)
	ix, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { ix.Close() }()
	appendEvents(t, me, taskA, event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/w", StartedAt: time.Now().UTC()})
	sync(t, ix, me)

	turns := 3
	mtime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	want := ThreadLocal{
		Harness: "claude", Session: "s1", Files: []string{"a.go"}, Turns: &turns, SourceMtime: mtime,
		Title: "Fix invoice CSV", Prompts: []string{"fix flaky sync test", "add timezone flag"}, SourcePath: "/tmp/s1.jsonl",
	}
	if err := ix.PutThreadLocal(ctx, want); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		rows, err := ix.ThreadLocals(ctx)
		got := rows[ThreadKey{"claude", "s1"}]
		if err != nil || len(rows) != 1 || len(got.Files) != 1 || got.Files[0] != "a.go" ||
			got.Turns == nil || *got.Turns != 3 || !got.SourceMtime.Equal(mtime) ||
			got.Title != "Fix invoice CSV" || len(got.Prompts) != 2 || got.Prompts[0] != "fix flaky sync test" ||
			got.SourcePath != "/tmp/s1.jsonl" {
			t.Fatalf("thread_local %s = %+v, %v", what, rows, err)
		}
		hits, err := ix.SearchPrompts(ctx, "flaky sync", 10, true)
		if err != nil || len(hits) != 1 || hits[0].Session != "s1" {
			t.Fatalf("SearchPrompts %s = %+v, %v", what, hits, err)
		}
	}
	check("as written")

	if _, err := ix.Rebuild(ctx, me); err != nil {
		t.Fatal(err)
	}
	check("after a rebuild")

	if _, err := ix.db.Exec(`UPDATE meta SET schema_version = 999`); err != nil {
		t.Fatal(err)
	}
	if res := sync(t, ix, me); !res.Rebuilt {
		t.Fatal("no rebuild on a schema change")
	}
	check("after a schema change")

	// An index created before thread_local existed gets the table when
	// opened.
	if _, err := ix.db.Exec(`DROP TABLE thread_local`); err != nil {
		t.Fatal(err)
	}
	ix.Close()
	if ix, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	if rows, err := ix.ThreadLocals(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("thread_local of an older index = %+v, %v", rows, err)
	}
}

func TestMarkAttachPrompted(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	me, _ := newDevice(t, laptop)
	ix, err := Open(ctx, filepath.Join(t.TempDir(), FileName))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	appendEvents(t, me, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/w", StartedAt: time.Now().UTC()})
	sync(t, ix, me)
	if th, ok, err := ix.UnattachedThread(ctx, "claude", "s1"); err != nil || !ok || th.Session != "s1" {
		t.Fatalf("UnattachedThread = %+v, %v, %v", th, ok, err)
	}
	if _, ok, err := ix.UnattachedThread(ctx, "claude", "s9"); err != nil || ok {
		t.Fatalf("unknown thread unattached: %v, %v", ok, err)
	}
	if _, ok, err := ix.ThreadLocalOf(ctx, "claude", "s1"); err != nil || ok {
		t.Fatalf("ThreadLocalOf before = %v, %v", ok, err)
	}

	// The first mark wins, even without a row yet; later ones change nothing.
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i, want := range []bool{true, false} {
		if ok, err := ix.MarkAttachPrompted(ctx, "claude", "s1", at.Add(time.Duration(i)*time.Hour)); err != nil || ok != want {
			t.Fatalf("mark %d = %v, %v", i, ok, err)
		}
	}
	// Recording what a transcript holds keeps the mark.
	turns := 4
	if err := ix.PutThreadLocal(ctx, ThreadLocal{Harness: "claude", Session: "s1", Turns: &turns}); err != nil {
		t.Fatal(err)
	}
	l, ok, err := ix.ThreadLocalOf(ctx, "claude", "s1")
	if err != nil || !ok || !l.AttachPromptedAt.Equal(at) || l.Turns == nil || *l.Turns != 4 {
		t.Fatalf("ThreadLocalOf = %+v, %v, %v", l, ok, err)
	}
}

func TestSearchAndPrunePrompts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), FileName)
	ix, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { ix.Close() }()

	if err := ix.PutThreadLocal(ctx, ThreadLocal{
		Harness: "claude", Session: "s1", Title: "Invoice export",
		Prompts: []string{"fix timezone offset in csv writer", "add unit tests for BLA-733"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ix.PutThreadLocal(ctx, ThreadLocal{
		Harness: "codex", Session: "s2", Title: "Resolver refactor",
		Prompts: []string{"handle glob patterns in ignore_branches"},
	}); err != nil {
		t.Fatal(err)
	}

	// Prompt match finds s1 when prompts are included, not when excluded.
	if hits, err := ix.SearchPrompts(ctx, "timezone offset", 10, true); err != nil || len(hits) != 1 || hits[0].Session != "s1" {
		t.Fatalf("SearchPrompts(true) = %+v, %v", hits, err)
	}
	if hits, err := ix.SearchPrompts(ctx, "timezone offset", 10, false); err != nil || len(hits) != 0 {
		t.Fatalf("SearchPrompts(false) on prompt text = %+v, %v", hits, err)
	}
	// Title still matches even when prompts are excluded.
	if hits, err := ix.SearchPrompts(ctx, "Invoice export", 10, false); err != nil || len(hits) != 1 || hits[0].Session != "s1" {
		t.Fatalf("SearchPrompts(false) on title = %+v, %v", hits, err)
	}
	// Prefix and punctuation-separated tokens work safely.
	if hits, err := ix.SearchPrompts(ctx, "BLA-733", 10, true); err != nil || len(hits) != 1 || hits[0].Session != "s1" {
		t.Fatalf("SearchPrompts(BLA-733) = %+v, %v", hits, err)
	}
	if hits, err := ix.SearchPrompts(ctx, "ignore_bran*", 10, true); err != nil || len(hits) != 1 || hits[0].Session != "s2" {
		t.Fatalf("SearchPrompts(prefix) = %+v, %v", hits, err)
	}

	// Clearing s1's prompts removes prompt hits while keeping s1's title searchable.
	if err := ix.ClearThreadPrompts(ctx, []ThreadKey{{"claude", "s1"}}); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.SearchPrompts(ctx, "timezone", 10, true); err != nil || len(hits) != 0 {
		t.Fatalf("after ClearThreadPrompts = %+v, %v", hits, err)
	}
	if hits, err := ix.SearchPrompts(ctx, "Invoice", 10, true); err != nil || len(hits) != 1 || hits[0].Session != "s1" {
		t.Fatalf("title after ClearThreadPrompts = %+v, %v", hits, err)
	}

	// ClearAllPrompts removes every prompt across all threads.
	if err := ix.ClearAllPrompts(ctx); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.SearchPrompts(ctx, "glob", 10, true); err != nil || len(hits) != 0 {
		t.Fatalf("after ClearAllPrompts = %+v, %v", hits, err)
	}

	// An older thread_local without the new columns migrates cleanly on Open.
	if _, err := ix.db.Exec(`DROP TABLE prompts_fts; DROP TABLE thread_local;
		CREATE TABLE thread_local (
			harness TEXT NOT NULL, session TEXT NOT NULL,
			touched_files_json TEXT NOT NULL DEFAULT '[]', turn_count INTEGER,
			source_mtime TEXT NOT NULL DEFAULT '', attach_prompted_at TEXT,
			PRIMARY KEY (harness, session)
		);
		INSERT INTO thread_local (harness, session, touched_files_json, turn_count) VALUES ('claude', 'old', '["x.go"]', 2);`); err != nil {
		t.Fatal(err)
	}
	ix.Close()
	if ix, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	l, ok, err := ix.ThreadLocalOf(ctx, "claude", "old")
	if err != nil || !ok || len(l.Files) != 1 || l.Files[0] != "x.go" || l.Title != "" || len(l.Prompts) != 0 {
		t.Fatalf("migrated row = %+v, %v, %v", l, ok, err)
	}

	// Batch PutThreadLocals updates by rowid without leaving stale FTS entries.
	if err := ix.PutThreadLocals(ctx, []ThreadLocal{
		{Harness: "claude", Session: "b1", Title: "Alpha", Prompts: []string{"old phrase alpha"}},
		{Harness: "codex", Session: "b2", Title: "Beta", Prompts: []string{"second phrase beta"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ix.PutThreadLocal(ctx, ThreadLocal{
		Harness: "claude", Session: "b1", Title: "Alpha", Prompts: []string{"new phrase gamma"},
	}); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.SearchPrompts(ctx, "old phrase", 10, true); err != nil || len(hits) != 0 {
		t.Fatalf("stale prompt survived rowid update: %+v, %v", hits, err)
	}
	if hits, err := ix.SearchPrompts(ctx, "gamma", 10, true); err != nil || len(hits) != 1 || hits[0].Session != "b1" {
		t.Fatalf("updated prompt missing: %+v, %v", hits, err)
	}

	// Dropping prompts_fts (e.g. an older binary rebuilding index.db) while
	// thread_local stays populated refills prompts_fts with aligned rowids on
	// the next Open.
	if _, err := ix.db.Exec(`DROP TABLE prompts_fts`); err != nil {
		t.Fatal(err)
	}
	ix.Close()
	if ix, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.SearchPrompts(ctx, "gamma", 10, true); err != nil || len(hits) != 1 || hits[0].Session != "b1" {
		t.Fatalf("refilled prompts_fts missing b1: %+v, %v", hits, err)
	}
	// Updating b1 after refill deletes the old rowid cleanly (no stale duplicate).
	if err := ix.PutThreadLocal(ctx, ThreadLocal{
		Harness: "claude", Session: "b1", Title: "Alpha", Prompts: []string{"delta phrase"},
	}); err != nil {
		t.Fatal(err)
	}
	if hits, err := ix.SearchPrompts(ctx, "gamma", 10, true); err != nil || len(hits) != 0 {
		t.Fatalf("stale row survived post-refill update: %+v, %v", hits, err)
	}
	if hits, err := ix.SearchPrompts(ctx, "delta", 10, true); err != nil || len(hits) != 1 || hits[0].Session != "b1" {
		t.Fatalf("updated row missing post-refill: %+v, %v", hits, err)
	}

	// Open on an already-migrated DB takes no write lock (succeeds even
	// while another connection holds a BEGIN IMMEDIATE write transaction).
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	openCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	ix2, err := Open(openCtx, path)
	if err != nil {
		t.Fatalf("Open blocked on write lock: %v", err)
	}
	ix2.Close()
}
