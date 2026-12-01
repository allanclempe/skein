package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/oklog/ulid/v2"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
)

const (
	fileMode = 0o600
	// lockRetry is how often a writer retries a lock another writer holds.
	lockRetry = 2 * time.Millisecond
)

// Batch is what one append wrote: one commit adding one blob.
type Batch struct {
	Commit string        // the new commit, now the tip of the device ref
	Path   string        // the blob's path in the tree
	Events []event.Event // the events, in order, as written
}

// Append writes one batch of events as one commit on the device's ref.
//
// It takes the store lock, loads the persisted HLC watermark into a clock
// for the device and calls build with it; build returns the events to write,
// typically made with event.New(clock, ...). Every event must pass
// event.ValidateWrite, be this device's, and have an HLC later than the
// watermark and than the event before it. An empty batch writes no commit
// and returns a zero Batch.
//
// build runs while the lock is held, so it must be quick and must not call
// a store method that takes the lock (Append, AppendEvents, ObserveHLC);
// reading is fine. It may advance the clock past what it read
// (index.SyncLocked); the watermark is saved with that, even when the batch
// is empty.
func (s *Store) Append(ctx context.Context, build func(*hlc.Clock) ([]event.Event, error)) (Batch, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return Batch{}, err
	}
	defer unlock()

	watermark, err := s.loadWatermark()
	if err != nil {
		return Batch{}, err
	}
	clock := hlc.New(s.device)
	clock.Observe(watermark)

	events, err := build(clock)
	if err != nil {
		return Batch{}, err
	}
	if len(events) == 0 {
		if next := clock.Last(); next.WallMs > watermark.WallMs ||
			(next.WallMs == watermark.WallMs && next.Counter > watermark.Counter) {
			return Batch{}, s.saveWatermark(next)
		}
		return Batch{}, nil
	}
	if err := s.checkBatch(watermark, events); err != nil {
		return Batch{}, err
	}
	last, _ := hlc.Parse(events[len(events)-1].HLC) // checked by checkBatch
	if clockLast := clock.Last(); clockLast.Compare(last) > 0 {
		last = clockLast
	}
	return s.commit(ctx, events, last)
}

// AppendEvents writes events as one batch, like Append. It stamps each event
// under the lock: it sets v, device and a fresh HLC, and an id when the event
// has none, so callers fill in only type, task and data.
func (s *Store) AppendEvents(ctx context.Context, events []event.Event) (Batch, error) {
	if len(events) == 0 {
		return Batch{}, nil
	}
	return s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		stamped := make([]event.Event, len(events))
		for i, e := range events {
			ts := clock.Now()
			e.V, e.HLC, e.Device = event.Version, ts.String(), ts.Device
			if e.ID == "" {
				e.ID = ulid.Make().String()
			}
			stamped[i] = e
		}
		return stamped, nil
	})
}

// lock takes the store lock, waiting for other writers until ctx is done,
// and returns the function that releases it.
func (s *Store) lock(ctx context.Context) (func(), error) {
	lock := flock.New(s.lockPath(), flock.SetPermissions(fileMode))
	locked, err := lock.TryLockContext(ctx, lockRetry)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", s.lockPath(), err)
	}
	if !locked {
		return nil, fmt.Errorf("lock %s: %w", s.lockPath(), ctx.Err())
	}
	return func() { lock.Close() }, nil
}

// checkBatch enforces the write rules on a batch before anything is written.
func (s *Store) checkBatch(watermark hlc.Timestamp, events []event.Event) error {
	prev := watermark
	for i, e := range events {
		if err := e.ValidateWrite(); err != nil {
			return fmt.Errorf("batch event %d: %w", i, err)
		}
		if e.Device != s.device {
			return fmt.Errorf("batch event %d (%s): device %q is not this device %q", i, e.ID, e.Device, s.device)
		}
		ts, _ := hlc.Parse(e.HLC) // checked by ValidateWrite
		if ts.WallMs < prev.WallMs || (ts.WallMs == prev.WallMs && ts.Counter <= prev.Counter) {
			return fmt.Errorf("batch event %d (%s): hlc %s is not after %s", i, e.ID, e.HLC, prev)
		}
		prev = ts
	}
	return nil
}

// commit writes the batch blob, a commit adding it on top of the ref's tip,
// the watermark, and finally moves the ref with a compare-and-swap. The
// watermark is saved before the ref moves, so a failure in between leaves it
// ahead of the log, never behind.
func (s *Store) commit(ctx context.Context, events []event.Event, last hlc.Timestamp) (Batch, error) {
	var blob bytes.Buffer
	for _, e := range events {
		line, err := json.Marshal(e)
		if err != nil {
			return Batch{}, fmt.Errorf("encode event %s: %w", e.ID, err)
		}
		blob.Write(line)
		blob.WriteByte('\n')
	}
	blobPath, err := BlobPath(events[0])
	if err != nil {
		return Batch{}, err
	}

	ref := s.Ref()
	parent, err := s.git.resolve(ctx, ref)
	if err != nil {
		return Batch{}, err
	}
	blobID, err := s.git.run(ctx, gitCall{args: []string{"hash-object", "-w", "--stdin"}, stdin: &blob})
	if err != nil {
		return Batch{}, err
	}
	tree, err := s.writeTree(ctx, parent, blobID, blobPath)
	if err != nil {
		return Batch{}, err
	}

	args := []string{"commit-tree", tree, "-m", commitMessage(len(events))}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	date := fmt.Sprintf("GIT_AUTHOR_DATE=@%d +0000", last.WallMs/1000)
	commit, err := s.git.run(ctx, gitCall{
		args: args,
		env:  []string{date, "GIT_COMMITTER_" + strings.TrimPrefix(date, "GIT_AUTHOR_")},
	})
	if err != nil {
		return Batch{}, err
	}

	if err := s.saveWatermark(last); err != nil {
		return Batch{}, err
	}
	// An empty old value makes git require that the ref does not exist yet.
	if _, err := s.git.git(ctx, "update-ref", ref, commit, parent); err != nil {
		return Batch{}, err
	}
	return Batch{Commit: commit, Path: blobPath, Events: events}, nil
}

// writeTree returns the tree of parent (empty when parent is "") with the
// blob added at blobPath, built in a temporary index so no working tree or
// shared index is involved.
func (s *Store) writeTree(ctx context.Context, parent, blobID, blobPath string) (string, error) {
	tmp, err := os.CreateTemp(s.home, ".index-*")
	if err != nil {
		return "", fmt.Errorf("create temporary index: %w", err)
	}
	index := tmp.Name()
	// git refuses an empty file as an index; it creates the file itself.
	tmp.Close()
	os.Remove(index)
	defer os.Remove(index)
	defer os.Remove(index + ".lock")
	env := []string{"GIT_INDEX_FILE=" + index}

	if parent != "" {
		if _, err := s.git.run(ctx, gitCall{args: []string{"read-tree", parent + "^{tree}"}, env: env}); err != nil {
			return "", err
		}
	}
	cacheinfo := "100644," + blobID + "," + blobPath
	if _, err := s.git.run(ctx, gitCall{args: []string{"update-index", "--add", "--cacheinfo", cacheinfo}, env: env}); err != nil {
		return "", err
	}
	return s.git.run(ctx, gitCall{args: []string{"write-tree"}, env: env})
}

// BlobPath returns where a batch starting with first is stored:
// events/YYYY/MM/DD/<id>.jsonl, dated by the UTC date of its HLC wall time.
func BlobPath(first event.Event) (string, error) {
	ts, err := hlc.Parse(first.HLC)
	if err != nil {
		return "", err
	}
	day := time.UnixMilli(ts.WallMs).UTC().Format("2006/01/02")
	return path.Join("events", day, first.ID+".jsonl"), nil
}

func commitMessage(n int) string {
	if n == 1 {
		return "Append 1 event"
	}
	return "Append " + strconv.Itoa(n) + " events"
}

// loadWatermark reads the persisted HLC watermark; it is zero before the
// first write.
func (s *Store) loadWatermark() (hlc.Timestamp, error) {
	raw, err := os.ReadFile(s.hlcPath())
	if errors.Is(err, fs.ErrNotExist) {
		return hlc.Timestamp{Device: s.device}, nil
	}
	if err != nil {
		return hlc.Timestamp{}, fmt.Errorf("read hlc watermark: %w", err)
	}
	ts, err := hlc.Parse(strings.TrimSpace(string(raw)))
	if err != nil {
		return hlc.Timestamp{}, fmt.Errorf("read hlc watermark %s: %w", s.hlcPath(), err)
	}
	return ts, nil
}

// saveWatermark replaces the persisted watermark atomically (temporary file,
// then rename).
func (s *Store) saveWatermark(ts hlc.Timestamp) error {
	tmp, err := os.CreateTemp(s.home, "."+HLCFile+"-*")
	if err != nil {
		return fmt.Errorf("write hlc watermark: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	_, err = tmp.WriteString(ts.String() + "\n")
	if err == nil {
		err = tmp.Chmod(fileMode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.hlcPath())
	}
	if err != nil {
		return fmt.Errorf("write hlc watermark: %w", err)
	}
	return nil
}
