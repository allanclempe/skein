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
	appendEvents(t, me, taskA, event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/w", StartedAt: time.Now()})
	sync(t, ix, me)

	turns := 3
	mtime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	want := ThreadLocal{Harness: "claude", Session: "s1", Files: []string{"a.go"}, Turns: &turns, SourceMtime: mtime}
	if err := ix.PutThreadLocal(ctx, want); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		rows, err := ix.ThreadLocals(ctx)
		got := rows[ThreadKey{"claude", "s1"}]
		if err != nil || len(rows) != 1 || len(got.Files) != 1 || got.Files[0] != "a.go" || got.Turns == nil || *got.Turns != 3 || !got.SourceMtime.Equal(mtime) {
			t.Fatalf("thread_local %s = %+v, %v", what, rows, err)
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
	appendEvents(t, me, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/w", StartedAt: time.Now()})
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
