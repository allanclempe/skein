package index

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/store"
)

// isolateGit keeps the user's git configuration out of the tests.
func isolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// newDevice sets up a data directory for device, as skein init does.
func newDevice(t *testing.T, device string) (*store.Store, string) {
	t.Helper()
	home := t.TempDir()
	if _, err := store.InitRepo(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(home, &config.Config{Device: config.Device{ID: device}}); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	return s, home
}

// fetch copies device's ref from the home it was written in into home's
// refs/skein/remote/<device>, forcing it as a sync of a rewritten ref would.
func fetch(t *testing.T, home, from, device string) {
	t.Helper()
	gitIn(t, home, "fetch", "--quiet", store.RepoPath(from), "+"+store.DeviceRef(device)+":"+store.RemoteRef(device))
}

func gitIn(t *testing.T, home string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"--git-dir", store.RepoPath(home)}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// appendEvents writes one batch to s; data are payloads, task the task of
// every event that needs one.
func appendEvents(t *testing.T, s *store.Store, task string, data ...event.Payload) []event.Event {
	t.Helper()
	var events []event.Event
	for _, d := range data {
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		e := event.Event{Type: d.EventType(), Data: raw}
		if needsTask(e.Type) {
			e.Task = task
		}
		events = append(events, e)
	}
	b, err := s.AppendEvents(context.Background(), events)
	if err != nil {
		t.Fatal(err)
	}
	return b.Events
}

func sync(t *testing.T, ix *Index, s *store.Store) SyncResult {
	t.Helper()
	res, err := ix.Sync(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rejected) > 0 {
		t.Fatalf("rejected: %v", res.Rejected)
	}
	return res
}

// rebuilt returns the dump of a new index rebuilt from s.
func rebuilt(t *testing.T, s *store.Store) string {
	t.Helper()
	ix := openTemp(t)
	if _, err := ix.Rebuild(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	return dump(t, ix)
}

func titles(t *testing.T, ix *Index) []string {
	t.Helper()
	tasks, err := ix.Tasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, task := range tasks {
		out = append(out, task.Title)
	}
	slices.Sort(out)
	return out
}

func TestSyncIsIncrementalAndEqualsRebuild(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	me, home := newDevice(t, laptop)
	other, otherHome := newDevice(t, phone)
	ix := openTemp(t)

	if res := sync(t, ix, me); res.Events != 0 || res.Rebuilt {
		t.Fatalf("empty sync = %+v", res)
	}
	link := appendEvents(t, me, taskA,
		event.TaskCreatedData{Title: "Draft"},
		event.TicketLinkedData{Provider: "linear", Key: "BLA-1"},
	)[1]
	if res := sync(t, ix, me); res.Events != 2 || res.Rebuilt {
		t.Fatalf("first sync = %+v, want 2 events", res)
	}
	if res := sync(t, ix, me); res.Events != 0 {
		t.Fatalf("sync without changes = %+v, want nothing read", res)
	}

	appendEvents(t, me, taskA,
		event.TaskRenamedData{Title: "Final"},
		event.TicketUnlinkedData{Link: link.ID},
	)
	appendEvents(t, other, taskB, event.TaskCreatedData{Title: "Phone task"})
	remote := appendEvents(t, other, taskB, event.SegmentStartedData{Harness: "claude", Session: "s1", Retroactive: true})
	appendEvents(t, other, "", event.UsageReportedData{Harness: "claude", Session: "s1", Model: "opus", Input: 10, Output: 5})
	fetch(t, home, otherHome, phone)

	res := sync(t, ix, me)
	if res.Events != 5 || res.Rebuilt {
		t.Fatalf("second sync = %+v, want the 5 new events, incrementally", res)
	}
	if got := titles(t, ix); !slices.Equal(got, []string{"Final", "Phone task"}) {
		t.Errorf("titles = %v", got)
	}
	if links, _ := ix.TicketLinks(ctx, taskA); len(links) != 0 {
		t.Errorf("ticket links = %+v, want none", links)
	}
	if u, _ := ix.TaskUsage(ctx, taskB); len(u) != 1 || u[0].Input != 10 {
		t.Errorf("task B usage = %+v", u)
	}
	if got := dump(t, ix); got != rebuilt(t, me) {
		t.Errorf("incremental index differs from a rebuild:\n%s\nrebuild:\n%s", got, rebuilt(t, me))
	}

	// Sync observed the phone's clock: the next local event sorts after it.
	maxHLC, err := ix.MaxHLC(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if maxHLC <= remote[0].HLC {
		t.Errorf("max hlc %s is not past the phone's %s", maxHLC, remote[0].HLC)
	}
	next := appendEvents(t, me, taskA, event.TaskClosedData{})
	if next[0].HLC <= maxHLC {
		t.Errorf("local event %s sorts before the synced %s", next[0].HLC, maxHLC)
	}
}

func TestSyncRebuildsResetRefs(t *testing.T) {
	isolateGit(t)
	me, home := newDevice(t, laptop)
	other, otherHome := newDevice(t, phone)
	ix := openTemp(t)

	appendEvents(t, me, taskA, event.TaskCreatedData{Title: "Mine"})
	appendEvents(t, other, taskB, event.TaskCreatedData{Title: "Phone old"})
	fetch(t, home, otherHome, phone)
	sync(t, ix, me)

	// The phone rewrites its ref (a compaction, or a reinstall with the
	// same id): its earlier events are gone.
	rewritten, rewrittenHome := newDevice(t, phone)
	appendEvents(t, rewritten, taskC, event.TaskCreatedData{Title: "Phone new"})
	fetch(t, home, rewrittenHome, phone)
	res := sync(t, ix, me)
	if !res.Rebuilt || !slices.Equal(res.Reset, []string{store.RemoteRef(phone)}) {
		t.Fatalf("sync after rewrite = %+v, want a rebuild for the phone's ref", res)
	}
	if got := titles(t, ix); !slices.Equal(got, []string{"Mine", "Phone new"}) {
		t.Errorf("titles after rewrite = %v", got)
	}
	if got := dump(t, ix); got != rebuilt(t, me) {
		t.Error("index after rewrite differs from a rebuild")
	}

	// The phone's ref is removed: its events go too.
	gitIn(t, home, "update-ref", "-d", store.RemoteRef(phone))
	res = sync(t, ix, me)
	if !res.Rebuilt || !slices.Equal(res.Reset, []string{store.RemoteRef(phone)}) {
		t.Fatalf("sync after removal = %+v, want a rebuild", res)
	}
	if got := titles(t, ix); !slices.Equal(got, []string{"Mine"}) {
		t.Errorf("titles after removal = %v", got)
	}
}

func TestSyncRebuildsOnSchemaVersionChange(t *testing.T) {
	isolateGit(t)
	me, _ := newDevice(t, laptop)
	ix := openTemp(t)
	appendEvents(t, me, taskA, event.TaskCreatedData{Title: "Draft"})
	sync(t, ix, me)

	// An index written by another version, with a table this one does
	// not know.
	if _, err := ix.db.Exec(`UPDATE meta SET schema_version = 999; CREATE TABLE legacy (x); DELETE FROM tasks`); err != nil {
		t.Fatal(err)
	}
	res := sync(t, ix, me)
	if !res.Rebuilt || res.Events != 1 {
		t.Fatalf("sync = %+v, want a rebuild", res)
	}
	if got := dump(t, ix); got != rebuilt(t, me) {
		t.Errorf("index after schema change differs from a rebuild:\n%s", got)
	}
}

func TestCorruptIndexIsReplaced(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	me, _ := newDevice(t, laptop)
	appendEvents(t, me, taskA, event.TaskCreatedData{Title: "Draft"})
	appendEvents(t, me, taskB, event.TaskCreatedData{Title: "Other"})
	want := rebuilt(t, me)

	t.Run("not a database", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), FileName)
		if err := os.WriteFile(path, bytes.Repeat([]byte("not sqlite "), 1000), 0o600); err != nil {
			t.Fatal(err)
		}
		ix, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		sync(t, ix, me)
		if got := dump(t, ix); got != want {
			t.Errorf("index differs from a rebuild:\n%s", got)
		}
	})

	t.Run("damaged pages", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), FileName)
		ix, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		sync(t, ix, me)
		if _, err := ix.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			t.Fatal(err)
		}
		ix.Close()
		// Keep the header and schema page, overwrite every other page.
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		const page = 4096
		if len(data) <= page {
			t.Fatalf("index is only %d bytes", len(data))
		}
		copy(data[page:], bytes.Repeat([]byte{0xa5}, len(data)-page))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}

		ix, err = Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		defer ix.Close()
		sync(t, ix, me)
		if got := dump(t, ix); got != want {
			t.Errorf("index differs from a rebuild:\n%s", got)
		}
	})
}

func TestSyncLockedFoldsAndAdvancesTheAppendClock(t *testing.T) {
	isolateGit(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	me, home := newDevice(t, laptop)
	other, otherHome := newDevice(t, phone)
	ix := openTemp(t)

	// Another process of this device, and another device whose clock runs
	// an hour ahead.
	again, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	appendEvents(t, again, "01JDW8H2C5E9QK7M3T1V6R4XNA", event.TaskCreatedData{Title: "local"})
	ahead := hlc.Timestamp{WallMs: time.Now().Add(time.Hour).UnixMilli(), Device: phone}
	_, err = other.Append(ctx, func(*hlc.Clock) ([]event.Event, error) {
		raw, _ := json.Marshal(event.TaskCreatedData{Title: "remote"})
		return []event.Event{{
			V: event.Version, ID: "01JDXQ5V9K2M8T3R7N4P6W1ZBC", HLC: ahead.String(), Device: phone,
			Type: event.TaskCreated, Task: "01JDW8H2C5E9QK7M3T1V6R4XNB", Data: raw,
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fetch(t, home, otherHome, phone)

	b, err := me.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		if _, err := ix.SyncLocked(ctx, me, clock); err != nil {
			return nil, err
		}
		if got := titles(t, ix); !slices.Equal(got, []string{"local", "remote"}) {
			t.Errorf("titles under the lock = %v", got)
		}
		e, err := event.New(clock, event.TaskCreated, "01JDW8H2C5E9QK7M3T1V6R4XNC", event.TaskCreatedData{Title: "mine"})
		return []event.Event{e}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if mine, _ := hlc.Parse(b.Events[0].HLC); mine.WallMs != ahead.WallMs || mine.Counter != 1 {
		t.Errorf("event appended after SyncLocked has hlc %s, want right after %s", b.Events[0].HLC, ahead)
	}
}
