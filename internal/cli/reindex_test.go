package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
)

func appendEvents(t *testing.T, home string, events ...event.Event) {
	t.Helper()
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvents(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

func newEvent(t *testing.T, task string, p event.Payload) event.Event {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return event.Event{Type: p.EventType(), Task: task, Data: raw}
}

func TestReindex(t *testing.T) {
	requireGit(t)
	home := filepath.Join(t.TempDir(), "skein")

	if r := run(t, home, "reindex"); r.code == 0 || !strings.Contains(r.stderr, "skein init") {
		t.Fatalf("reindex before init = %d, stderr %q", r.code, r.stderr)
	}
	if r := run(t, home, "init"); r.code != 0 {
		t.Fatalf("init = %d, stderr %q", r.code, r.stderr)
	}
	if r := run(t, home, "reindex"); r.code != 0 || !strings.Contains(r.stdout, "0 events, 0 tasks, 0 threads") {
		t.Fatalf("reindex of an empty log = %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}

	const taskA, taskB = "01JDW8H2C5E9QK7M3T1V6R4XNA", "01JDW8H2C5E9QK7M3T1V6R4XNB"
	appendEvents(t, home,
		newEvent(t, taskA, event.TaskCreatedData{Title: "Invoice export"}),
		newEvent(t, taskA, event.TicketLinkedData{Provider: "linear", Key: "BLA-733"}),
		newEvent(t, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/work", StartedAt: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}),
		newEvent(t, taskA, event.SegmentStartedData{Harness: "claude", Session: "s1"}),
		newEvent(t, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "timezone fixed"}),
	)
	appendEvents(t, home, newEvent(t, taskB, event.TaskCreatedData{Title: "Reports"}))

	path := index.Path(home)
	check := func(what string) {
		t.Helper()
		r := run(t, home, "reindex")
		if r.code != 0 || !strings.Contains(r.stdout, "6 events, 2 tasks, 1 threads") || !strings.Contains(r.stdout, path) {
			t.Fatalf("reindex %s = %d, stdout %q, stderr %q", what, r.code, r.stdout, r.stderr)
		}
		ix, err := index.Open(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		hits, err := ix.Search(context.Background(), "BLA-733 timezone", 0)
		if err != nil || len(hits) != 1 || hits[0].Task != taskA {
			t.Fatalf("search after reindex %s = %+v, %v", what, hits, err)
		}
	}
	check("of a new index")
	check("again")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("after deleting index.db")

	for _, suffix := range []string{"-wal", "-shm"} {
		os.Remove(path + suffix)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("corrupt "), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	check("after corrupting index.db")
}
