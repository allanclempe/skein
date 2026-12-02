package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
)

const (
	desktop = "desktop-1b2c"
	phone   = "phone-9d0e"
	tablet  = "tablet-4f5a"
)

// deviceStore returns a store for another device writing to the same bare
// repository as s, with its own lock and watermark.
func deviceStore(t *testing.T, s *Store, device string) *Store {
	t.Helper()
	return &Store{home: t.TempDir(), device: device, git: s.git}
}

// appendTo appends one batch of titled task.created events to d's ref.
func appendTo(t *testing.T, d *Store, titles ...string) []event.Event {
	t.Helper()
	var events []event.Event
	for _, title := range titles {
		events = append(events, taskCreated(title))
	}
	b, err := d.AppendEvents(context.Background(), events)
	if err != nil {
		t.Fatal(err)
	}
	return b.Events
}

// publish copies a device's ref to refs/skein/remote/<device>, as a fetch
// would, and removes the device ref so only the remote copy is left.
func publish(t *testing.T, s *Store, device string) {
	t.Helper()
	repo := s.git.dir
	git(t, repo, "update-ref", RemoteRef(device), DeviceRef(device))
	if device != s.device {
		git(t, repo, "update-ref", "-d", DeviceRef(device))
	}
}

// commitRaw writes content at blobPath as a commit on top of parent (an
// orphan commit when parent is "") and points ref at it, bypassing the write
// rules, so tests can store events only newer clients or corruption would.
func commitRaw(t *testing.T, s *Store, ref, parent, blobPath, content string) string {
	t.Helper()
	ctx := context.Background()
	blob, err := s.git.run(ctx, gitCall{args: []string{"hash-object", "-w", "--stdin"}, stdin: strings.NewReader(content)})
	if err != nil {
		t.Fatal(err)
	}
	tree, err := s.writeTree(ctx, parent, blob, blobPath)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"commit-tree", tree, "-m", "raw"}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	commit, err := s.git.git(ctx, args...)
	if err != nil {
		t.Fatal(err)
	}
	git(t, s.git.dir, "update-ref", ref, commit)
	return commit
}

// rawLine encodes an event without validating it.
func rawLine(t *testing.T, v int, typ event.Type, ts hlc.Timestamp) (string, event.Event) {
	t.Helper()
	e := event.Event{V: v, ID: ulid.Make().String(), HLC: ts.String(), Device: ts.Device, Type: typ, Task: testTask}
	line, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n", e
}

func ids(events []event.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.ID)
	}
	slices.Sort(out)
	return out
}

func wantIDs(t *testing.T, what string, got []event.Event, want ...[]event.Event) {
	t.Helper()
	if g, w := ids(got), ids(slices.Concat(want...)); !slices.Equal(g, w) {
		t.Fatalf("%s: read %d events %v, want %d %v", what, len(g), g, len(w), w)
	}
}

func maxHLC(events ...[]event.Event) hlc.Timestamp {
	var max hlc.Timestamp
	for _, e := range slices.Concat(events...) {
		if ts, _ := hlc.Parse(e.HLC); ts.Compare(max) > 0 {
			max = ts
		}
	}
	return max
}

func TestReadAcrossLocalAndRemoteRefs(t *testing.T) {
	isolateGit(t)
	s, _ := newTestStore(t)
	ctx := context.Background()
	repo := s.git.dir

	mine := appendTo(t, s, "mine 1", "mine 2")
	mine = append(mine, appendTo(t, s, "mine 3")...)
	d, p := deviceStore(t, s, desktop), deviceStore(t, s, phone)
	fromDesktop := appendTo(t, d, "desktop 1")
	fromDesktop = append(fromDesktop, appendTo(t, d, "desktop 2", "desktop 3")...)
	publish(t, s, desktop)
	fromPhone := appendTo(t, p, "phone 1")
	publish(t, s, phone)
	// The pushed copy of this device's ref, ahead of the local ref: never read.
	publish(t, s, testDevice)
	line, _ := rawLine(t, 0, event.TaskClosed, hlc.New(testDevice).Now())
	commitRaw(t, s, RemoteRef(testDevice), git(t, repo, "rev-parse", RemoteRef(testDevice)), "events/2099/01/01/x.jsonl", line)

	refs, err := s.Refs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range refs {
		names = append(names, r.Name)
		if want := git(t, repo, "rev-parse", r.Name); r.Tip != want {
			t.Fatalf("ref %s tip = %s, want %s", r.Name, r.Tip, want)
		}
	}
	if want := []string{DeviceRef(testDevice), RemoteRef(desktop), RemoteRef(phone)}; !slices.Equal(names, want) {
		t.Fatalf("Refs = %v, want %v", names, want)
	}

	all, err := s.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs(t, "ReadAll", all.Events, mine, fromDesktop, fromPhone)
	if len(all.Warnings) != 0 || len(all.ResetRefs) != 0 {
		t.Fatalf("ReadAll warnings %v, reset %v", all.Warnings, all.ResetRefs)
	}
	if want := maxHLC(mine, fromDesktop, fromPhone); all.MaxHLC != want {
		t.Fatalf("MaxHLC = %s, want %s", all.MaxHLC, want)
	}
	if len(all.Cursors) != 3 {
		t.Fatalf("cursors = %v, want 3 refs", all.Cursors)
	}
	for _, r := range refs {
		if all.Cursors[r.Name] != r.Tip {
			t.Fatalf("cursor %s = %s, want %s", r.Name, all.Cursors[r.Name], r.Tip)
		}
	}
	got := map[string]event.Event{}
	for _, e := range all.Events {
		got[e.ID] = e
	}
	for _, e := range slices.Concat(mine, fromDesktop, fromPhone) {
		g := got[e.ID]
		if g.HLC != e.HLC || g.Device != e.Device || g.Type != e.Type || string(g.Data) != string(e.Data) {
			t.Fatalf("read %+v, wrote %+v", g, e)
		}
	}

	// Nothing changed: nothing is read.
	same, err := s.ReadSince(ctx, all.Cursors)
	if err != nil {
		t.Fatal(err)
	}
	if len(same.Events) != 0 || len(same.ResetRefs) != 0 || same.MaxHLC != (hlc.Timestamp{}) {
		t.Fatalf("ReadSince(unchanged) = %+v", same)
	}

	// New batches on two refs and a new device: only those are read.
	git(t, repo, "update-ref", DeviceRef(desktop), RemoteRef(desktop))
	newDesktop := appendTo(t, d, "desktop 4")
	publish(t, s, desktop)
	newMine := appendTo(t, s, "mine 4", "mine 5")
	fromTablet := appendTo(t, deviceStore(t, s, tablet), "tablet 1")
	publish(t, s, tablet)
	next, err := s.ReadSince(ctx, all.Cursors)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs(t, "ReadSince", next.Events, newDesktop, newMine, fromTablet)
	if len(next.ResetRefs) != 0 {
		t.Fatalf("ResetRefs = %v, want none", next.ResetRefs)
	}
	if want := maxHLC(newDesktop, newMine, fromTablet); next.MaxHLC != want {
		t.Fatalf("MaxHLC = %s, want %s", next.MaxHLC, want)
	}
	if len(next.Cursors) != 4 || next.Cursors[RemoteRef(phone)] != all.Cursors[RemoteRef(phone)] {
		t.Fatalf("cursors = %v", next.Cursors)
	}
}

func TestReadSinceRereadsRewrittenRefs(t *testing.T) {
	isolateGit(t)
	s, _ := newTestStore(t)
	ctx := context.Background()
	repo := s.git.dir

	mine := appendTo(t, s, "mine")
	d := deviceStore(t, s, desktop)
	appendTo(t, d, "desktop 1")
	appendTo(t, d, "desktop 2")
	publish(t, s, desktop)
	appendTo(t, deviceStore(t, s, phone), "phone")
	publish(t, s, phone)
	first, err := s.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The desktop compacts its ref into one orphan commit holding a
	// snapshot of its events, then appends to it.
	compacted, err := s.ReadSince(ctx, map[string]string{DeviceRef(testDevice): first.Cursors[DeviceRef(testDevice)], RemoteRef(phone): first.Cursors[RemoteRef(phone)]})
	if err != nil {
		t.Fatal(err)
	}
	var snapshot strings.Builder
	for _, e := range compacted.Events {
		line, _ := json.Marshal(e)
		snapshot.Write(line)
		snapshot.WriteByte('\n')
	}
	orphan := commitRaw(t, s, RemoteRef(desktop), "", "events/2026/01/01/"+compacted.Events[0].ID+".jsonl", snapshot.String())
	git(t, repo, "update-ref", DeviceRef(desktop), orphan)
	after := appendTo(t, d, "desktop 3")
	publish(t, s, desktop)
	// The phone's ref is deleted.
	git(t, repo, "update-ref", "-d", RemoteRef(phone))

	res, err := s.ReadSince(ctx, first.Cursors)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{RemoteRef(desktop), RemoteRef(phone)}; !slices.Equal(res.ResetRefs, want) {
		t.Fatalf("ResetRefs = %v, want %v", res.ResetRefs, want)
	}
	wantIDs(t, "rewritten ref", res.Events, compacted.Events, after)
	if _, ok := res.Cursors[RemoteRef(phone)]; ok || len(res.Cursors) != 2 {
		t.Fatalf("cursors = %v", res.Cursors)
	}

	// A cursor pointing at a commit the repository no longer has.
	gone := map[string]string{DeviceRef(testDevice): strings.Repeat("ab", 20)}
	res, err = s.ReadSince(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.ResetRefs, []string{DeviceRef(testDevice)}) {
		t.Fatalf("ResetRefs = %v, want the device ref", res.ResetRefs)
	}
	wantIDs(t, "missing cursor", res.Events, mine, compacted.Events, after)
}

func TestReadSkipsEventsOfNewerClients(t *testing.T) {
	isolateGit(t)
	s, _ := newTestStore(t)
	ctx := context.Background()
	clock := hlc.New(desktop)

	known, good := rawLine(t, 0, event.TaskClosed, clock.Now())
	unknown, _ := rawLine(t, 0, "task.archived", clock.Now())
	newer, _ := rawLine(t, 1, event.TaskClosed, clock.Now())
	future := hlc.Timestamp{WallMs: time.Now().Add(time.Hour).UnixMilli(), Device: desktop}
	unknownLater, _ := rawLine(t, 0, "task.archived", future)
	const blob = "events/2026/12/01/batch.jsonl"
	tip := commitRaw(t, s, RemoteRef(desktop), "", blob, known+unknown+newer+unknownLater)
	// Reserved paths outside events/ are not read.
	commitRaw(t, s, RemoteRef(desktop), tip, "snapshot.json", "not an event")

	res, err := s.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs(t, "lenient read", res.Events, []event.Event{good})
	if len(res.Warnings) != 3 {
		t.Fatalf("warnings = %v, want 3", res.Warnings)
	}
	for i, w := range res.Warnings {
		if w.Ref != RemoteRef(desktop) || w.Path != blob || w.Line != i+2 || w.ID == "" || !errors.Is(w.Err, event.ErrSkip) {
			t.Fatalf("warning %d = %+v", i, w)
		}
		if !strings.Contains(w.String(), "skipped") {
			t.Fatalf("warning string %q", w.String())
		}
	}
	if res.MaxHLC != future {
		t.Fatalf("MaxHLC = %s, want the skipped event's %s", res.MaxHLC, future)
	}

	// Corruption fails the read.
	for name, line := range map[string]string{
		"malformed JSON": "{not json\n",
		"bad envelope":   `{"v":0,"id":"x","hlc":"1.00000.a","device":"a","type":"task.closed"}` + "\n",
	} {
		commitRaw(t, s, RemoteRef(phone), "", "events/2026/12/01/bad.jsonl", line)
		if _, err := s.ReadAll(ctx); err == nil || errors.Is(err, event.ErrSkip) || !strings.Contains(err.Error(), RemoteRef(phone)) {
			t.Errorf("%s: ReadAll = %v, want a corruption error naming the ref", name, err)
		}
	}
}

func TestObserveHLCAdvancesWatermark(t *testing.T) {
	isolateGit(t)
	s, home := newTestStore(t)
	ctx := context.Background()
	appendTo(t, s, "before")

	// A remote device whose clock runs an hour ahead.
	future := hlc.Timestamp{WallMs: time.Now().Add(time.Hour).UnixMilli(), Counter: 41, Device: desktop}
	line, _ := rawLine(t, 0, event.TaskClosed, future)
	commitRaw(t, s, RemoteRef(desktop), "", "events/2026/12/01/remote.jsonl", line)
	res, err := s.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.MaxHLC != future {
		t.Fatalf("MaxHLC = %s, want %s", res.MaxHLC, future)
	}
	if err := s.ObserveHLC(ctx, res.MaxHLC); err != nil {
		t.Fatal(err)
	}
	watermark := func() string {
		raw, err := os.ReadFile(filepath.Join(home, HLCFile))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	want := hlc.Timestamp{WallMs: future.WallMs, Counter: future.Counter, Device: testDevice}.String()
	if got := watermark(); got != want {
		t.Fatalf("watermark = %s, want %s", got, want)
	}

	// An older timestamp never moves the watermark back.
	if err := s.ObserveHLC(ctx, hlc.Timestamp{WallMs: 1, Device: phone}); err != nil {
		t.Fatal(err)
	}
	if got := watermark(); got != want {
		t.Fatalf("watermark after older observe = %s, want %s", got, want)
	}

	after := appendTo(t, s, "after")
	if ts, _ := hlc.Parse(after[0].HLC); ts.Compare(future) <= 0 {
		t.Fatalf("appended hlc %s not after observed %s", after[0].HLC, future)
	}
}

func TestObserveHLCHonoursContextWhileLocked(t *testing.T) {
	s, _ := newTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.Append(context.Background(), func(*hlc.Clock) ([]event.Event, error) {
		return nil, s.ObserveHLC(ctx, hlc.Timestamp{WallMs: 1, Device: desktop})
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ObserveHLC under lock = %v, want deadline exceeded", err)
	}
}
