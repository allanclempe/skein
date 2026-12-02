package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
)

const (
	testDevice = "laptop-7f3a"
	testTask   = "01JDW8H2C5E9QK7M3T1V6R4XNA"

	// envWriter makes the test binary run as a writer process for the
	// concurrency test instead of running tests: its value is the data
	// directory, and envBatches the number of batches to append.
	envWriter  = "SKEIN_STORE_TEST_WRITER"
	envBatches = "SKEIN_STORE_TEST_BATCHES"
)

func TestMain(m *testing.M) {
	if home := os.Getenv(envWriter); home != "" {
		os.Exit(runWriter(home))
	}
	os.Exit(m.Run())
}

// runWriter appends batches of two events to the store in home.
func runWriter(home string) int {
	batches, err := strconv.Atoi(os.Getenv(envBatches))
	if err == nil {
		err = appendBatches(home, batches, "proc"+strconv.Itoa(os.Getpid()))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func appendBatches(home string, batches int, who string) error {
	s, err := Open(home)
	if err != nil {
		return err
	}
	for i := range batches {
		if _, err := s.AppendEvents(context.Background(), []event.Event{
			taskCreated(fmt.Sprintf("%s batch %d", who, i)),
			{Type: event.TaskClosed, Task: testTask},
		}); err != nil {
			return err
		}
	}
	return nil
}

func taskCreated(title string) event.Event {
	data, _ := json.Marshal(event.TaskCreatedData{Title: title})
	return event.Event{Type: event.TaskCreated, Task: testTask, Data: data}
}

// isolateGit points git at empty global and system configs, so no user.name
// or other setting of the machine is available.
func isolateGit(t *testing.T) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
}

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	home := t.TempDir()
	if _, err := InitRepo(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(home, &config.Config{Device: config.Device{ID: testDevice}}); err != nil {
		t.Fatal(err)
	}
	s, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	return s, home
}

// loggedBatch is one commit of the device ref as git log shows it.
type loggedBatch struct {
	commit string
	paths  []string
	events []event.Event
}

// logBatches reads the device ref oldest first, with the blobs each commit
// added.
func logBatches(t *testing.T, home string) []loggedBatch {
	t.Helper()
	out := git(t, RepoPath(home), "-c", "core.quotepath=false", "log", "--reverse", "--format=@commit %H", "-p", DeviceRef(testDevice))
	var batches []loggedBatch
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "@commit "):
			batches = append(batches, loggedBatch{commit: strings.TrimPrefix(line, "@commit ")})
		case strings.HasPrefix(line, "--- ") && line != "--- /dev/null":
			t.Fatalf("commit %s changes an existing file: %s", batches[len(batches)-1].commit, line)
		case strings.HasPrefix(line, "+++ b/"):
			b := &batches[len(batches)-1]
			b.paths = append(b.paths, strings.TrimPrefix(line, "+++ b/"))
		case strings.HasPrefix(line, "+{"):
			e, err := event.ValidateRead([]byte(line[1:]))
			if err != nil {
				t.Fatalf("logged event: %v", err)
			}
			b := &batches[len(batches)-1]
			b.events = append(b.events, e)
		}
	}
	return batches
}

func TestAppendWritesOneCommitPerBatch(t *testing.T) {
	isolateGit(t)
	s, home := newTestStore(t)
	ctx := context.Background()

	first, err := s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		var events []event.Event
		for _, title := range []string{"a", "b", "c"} {
			data := event.TaskCreatedData{Title: title}
			e, err := event.New(clock, event.TaskCreated, testTask, data)
			if err != nil {
				return nil, err
			}
			events = append(events, e)
		}
		return events, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Events) != 3 {
		t.Fatalf("batch has %d events, want 3", len(first.Events))
	}
	wantPath, err := BlobPath(first.Events[0])
	if err != nil {
		t.Fatal(err)
	}
	ts, _ := hlc.Parse(first.Events[0].HLC)
	day := time.UnixMilli(ts.WallMs).UTC().Format("2006/01/02")
	if want := "events/" + day + "/" + first.Events[0].ID + ".jsonl"; wantPath != want || first.Path != want {
		t.Fatalf("path = %q (BlobPath %q), want %q", first.Path, wantPath, want)
	}

	repo := RepoPath(home)
	if got := git(t, repo, "rev-parse", s.Ref()); got != first.Commit {
		t.Fatalf("ref = %s, want %s", got, first.Commit)
	}
	if got := git(t, repo, "ls-tree", "-r", "--name-only", first.Commit); got != first.Path {
		t.Fatalf("tree = %q, want only %q", got, first.Path)
	}
	var want strings.Builder
	for _, e := range first.Events {
		line, _ := json.Marshal(e)
		want.Write(line)
		want.WriteByte('\n')
	}
	if got := git(t, repo, "cat-file", "blob", first.Commit+":"+first.Path) + "\n"; got != want.String() {
		t.Fatalf("blob =\n%s\nwant\n%s", got, want.String())
	}
	if got := git(t, repo, "log", "-1", "--format=%an <%ae>|%cn <%ce>|%s", first.Commit); got != "skein <skein@localhost>|skein <skein@localhost>|Append 3 events" {
		t.Fatalf("commit metadata = %q", got)
	}
	if got := git(t, repo, "rev-parse", "--is-bare-repository"); got != "true" {
		t.Fatalf("repository is not bare")
	}

	second, err := s.AppendEvents(ctx, []event.Event{taskCreated("d")})
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, repo, "rev-parse", second.Commit+"^"); got != first.Commit {
		t.Fatalf("parent of second commit = %s, want %s", got, first.Commit)
	}
	if got := git(t, repo, "ls-tree", "-r", "--name-only", second.Commit); !strings.Contains(got, first.Path) || !strings.Contains(got, second.Path) {
		t.Fatalf("second tree = %q, want both blobs", got)
	}
	if second.Events[0].HLC <= first.Events[2].HLC {
		t.Fatalf("second batch hlc %s not after %s", second.Events[0].HLC, first.Events[2].HLC)
	}
	raw, err := os.ReadFile(filepath.Join(home, HLCFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(raw)); got != second.Events[0].HLC {
		t.Fatalf("watermark = %s, want %s", got, second.Events[0].HLC)
	}
	if entries, _ := filepath.Glob(filepath.Join(home, ".index-*")); len(entries) != 0 {
		t.Fatalf("temporary index left behind: %v", entries)
	}
}

func TestAppendEmptyBatchIsANoOp(t *testing.T) {
	s, home := newTestStore(t)
	ctx := context.Background()
	b, err := s.Append(ctx, func(*hlc.Clock) ([]event.Event, error) { return nil, nil })
	if err != nil || b.Commit != "" {
		t.Fatalf("Append(empty) = %+v, %v", b, err)
	}
	if b, err := s.AppendEvents(ctx, nil); err != nil || b.Commit != "" {
		t.Fatalf("AppendEvents(nil) = %+v, %v", b, err)
	}
	if got, err := s.git.resolve(ctx, s.Ref()); err != nil || got != "" {
		t.Fatalf("ref after empty batches = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(home, HLCFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("watermark written for an empty batch: %v", err)
	}
}

func TestAppendEmptyBatchSavesObservedClock(t *testing.T) {
	s, home := newTestStore(t)
	seen := hlc.Timestamp{WallMs: time.Now().Add(time.Hour).UnixMilli(), Counter: 3, Device: "other"}
	_, err := s.Append(context.Background(), func(c *hlc.Clock) ([]event.Event, error) {
		c.Observe(seen)
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(home, HLCFile))
	want := hlc.Timestamp{WallMs: seen.WallMs, Counter: seen.Counter, Device: testDevice}.String()
	if err != nil || strings.TrimSpace(string(raw)) != want {
		t.Fatalf("watermark after an empty batch that observed %s = %q, %v; want %s", seen, raw, err, want)
	}
	if got, err := s.git.resolve(context.Background(), s.Ref()); err != nil || got != "" {
		t.Fatalf("ref after an empty batch = %q, %v", got, err)
	}
}

func TestAppendStampsAfterPersistedWatermark(t *testing.T) {
	s, home := newTestStore(t)
	future := hlc.Timestamp{WallMs: time.Now().Add(time.Hour).UnixMilli(), Counter: 7, Device: "other"}
	if err := os.WriteFile(filepath.Join(home, HLCFile), []byte(future.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := s.AppendEvents(context.Background(), []event.Event{taskCreated("a"), taskCreated("b")})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		hlc.Timestamp{WallMs: future.WallMs, Counter: 8, Device: testDevice}.String(),
		hlc.Timestamp{WallMs: future.WallMs, Counter: 9, Device: testDevice}.String(),
	}
	for i, e := range b.Events {
		if e.HLC != want[i] || e.Device != testDevice || e.V != event.Version || e.ID == "" {
			t.Fatalf("event %d = %+v, want hlc %s", i, e, want[i])
		}
	}
}

func TestAppendRejectsInvalidBatches(t *testing.T) {
	s, home := newTestStore(t)
	ctx := context.Background()
	other := hlc.New("desktop-1b2c")
	valid := func(clock *hlc.Clock) event.Event {
		e, err := event.New(clock, event.TaskClosed, testTask, nil)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	cases := map[string]func(*hlc.Clock) ([]event.Event, error){
		"build error": func(*hlc.Clock) ([]event.Event, error) { return nil, errors.New("boom") },
		"invalid event": func(clock *hlc.Clock) ([]event.Event, error) {
			e := valid(clock)
			e.Task = ""
			return []event.Event{e}, nil
		},
		"other device": func(*hlc.Clock) ([]event.Event, error) { return []event.Event{valid(other)}, nil },
		"out of order": func(clock *hlc.Clock) ([]event.Event, error) {
			a, b := valid(clock), valid(clock)
			return []event.Event{b, a}, nil
		},
		"before watermark": func(*hlc.Clock) ([]event.Event, error) {
			return []event.Event{valid(hlc.New(testDevice))}, nil
		},
	}
	// A watermark in the future, so a free-standing clock stamps before it.
	future := hlc.Timestamp{WallMs: time.Now().Add(time.Hour).UnixMilli(), Device: testDevice}
	if err := os.WriteFile(filepath.Join(home, HLCFile), []byte(future.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, build := range cases {
		if _, err := s.Append(ctx, build); err == nil {
			t.Errorf("%s: Append succeeded", name)
		}
	}
	if got, err := s.git.resolve(ctx, s.Ref()); err != nil || got != "" {
		t.Fatalf("ref after rejected batches = %q, %v", got, err)
	}
}

func TestAppendHonoursContextWhileLocked(t *testing.T) {
	s, _ := newTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.Append(context.Background(), func(*hlc.Clock) ([]event.Event, error) {
		// The lock is held here; a second writer must wait and give up.
		_, err := s.AppendEvents(ctx, []event.Event{taskCreated("a")})
		return nil, err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("nested append = %v, want deadline exceeded", err)
	}
}

func TestOpenNeedsInit(t *testing.T) {
	if _, err := Open(t.TempDir()); !errors.Is(err, config.ErrNotInitialized) {
		t.Fatalf("Open = %v, want ErrNotInitialized", err)
	}
	home := t.TempDir()
	if err := config.Save(home, &config.Config{Device: config.Device{ID: testDevice}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(home); !errors.Is(err, config.ErrNotInitialized) {
		t.Fatalf("Open without repository = %v, want ErrNotInitialized", err)
	}
}

// TestConcurrentWriters runs writer processes and goroutines against one
// store at once: every batch must land as its own commit, in a linear
// history, with strictly increasing HLCs.
func TestConcurrentWriters(t *testing.T) {
	isolateGit(t)
	s, home := newTestStore(t)
	const (
		procs      = 10
		goroutines = 8
		batches    = 5
	)

	errs := make(chan error, procs+goroutines)
	var wg sync.WaitGroup
	for range procs {
		wg.Go(func() {
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), envWriter+"="+home, envBatches+"="+strconv.Itoa(batches))
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("writer process: %w: %s", err, out)
			}
		})
	}
	for i := range goroutines {
		wg.Go(func() {
			// Half share the test's store, half open their own.
			if i%2 == 0 {
				for j := range batches {
					if _, err := s.AppendEvents(context.Background(), []event.Event{
						taskCreated(fmt.Sprintf("goroutine %d batch %d", i, j)),
						{Type: event.TaskClosed, Task: testTask},
					}); err != nil {
						errs <- err
						return
					}
				}
				return
			}
			if err := appendBatches(home, batches, "goroutine"+strconv.Itoa(i)); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	logged := logBatches(t, home)
	if want := (procs + goroutines) * batches; len(logged) != want {
		t.Fatalf("ref has %d commits, want %d", len(logged), want)
	}
	if merges := git(t, RepoPath(home), "rev-list", "--merges", "--count", s.Ref()); merges != "0" {
		t.Fatalf("history has %s merges", merges)
	}
	var prev string
	ids := map[string]bool{}
	for _, b := range logged {
		if len(b.paths) != 1 || len(b.events) != 2 {
			t.Fatalf("commit %s adds %v with %d events, want one blob of 2", b.commit, b.paths, len(b.events))
		}
		if want, _ := BlobPath(b.events[0]); b.paths[0] != want {
			t.Fatalf("commit %s blob %s, want %s", b.commit, b.paths[0], want)
		}
		for _, e := range b.events {
			if e.HLC <= prev {
				t.Fatalf("hlc %s not after %s", e.HLC, prev)
			}
			if ids[e.ID] {
				t.Fatalf("duplicate event id %s", e.ID)
			}
			prev, ids[e.ID] = e.HLC, true
		}
	}
	raw, err := os.ReadFile(filepath.Join(home, HLCFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(raw)); got != prev {
		t.Fatalf("watermark = %s, want the last hlc %s", got, prev)
	}
}
