package store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
)

// RemotePrefix is the namespace other devices' refs are fetched into.
const RemotePrefix = "refs/skein/remote/"

// RemoteRef returns the ref another device's events are fetched into.
func RemoteRef(device string) string {
	return RemotePrefix + device
}

// Ref is one ref a reader reads and the commit at its tip.
type Ref struct {
	Name string
	Tip  string
}

// Warning is an event a read skipped because a newer client wrote it (a
// newer v or an unknown type). The event stays in the log untouched.
type Warning struct {
	Ref  string // the ref the event was read from
	Path string // the blob holding it
	Line int    // its line in the blob, from 1
	ID   string // the event's id
	Err  error  // why it was skipped; wraps event.ErrSkip
}

func (w Warning) String() string {
	return fmt.Sprintf("%s:%s:%d: skipped: %v", w.Ref, w.Path, w.Line, w.Err)
}

// ReadResult is what one read found.
type ReadResult struct {
	// Events are the events read, ref by ref (in ref name order), blob by
	// blob (in path order) and in order within a blob. Fold them by HLC;
	// their order here carries no meaning.
	Events []event.Event
	// Warnings are the events skipped because a newer client wrote them.
	Warnings []Warning
	// Cursors maps every ref read to its tip: pass it to the next ReadSince
	// to read only what is new.
	Cursors map[string]string
	// ResetRefs lists, sorted, the refs whose cursor is no longer an
	// ancestor of their tip (the device compacted or rewrote its ref) or
	// that no longer exist. Their events may have changed or gone, so an
	// index built from earlier reads must be rebuilt; a rewritten ref has
	// been read in full.
	ResetRefs []string
	// MaxHLC is the latest HLC among the events read, skipped ones included;
	// zero when none were read. Pass it to ObserveHLC.
	MaxHLC hlc.Timestamp
}

// Refs returns the refs a reader reads, sorted by name: the device's own ref
// refs/skein/dev/<me> and every fetched refs/skein/remote/* except
// refs/skein/remote/<me>, the pushed copy of the device's own ref. A ref
// that does not exist yet is left out.
func (s *Store) Refs(ctx context.Context) ([]Ref, error) {
	out, err := s.git.git(ctx, "for-each-ref", "--format=%(objecttype) %(objectname) %(refname)", s.Ref(), RemotePrefix)
	if err != nil {
		return nil, err
	}
	var refs []Ref
	self := RemoteRef(s.device)
	for line := range strings.Lines(out) {
		typ, rest, _ := strings.Cut(strings.TrimRight(line, "\n"), " ")
		tip, name, _ := strings.Cut(rest, " ")
		if name == self || (name != s.Ref() && !strings.HasPrefix(name, RemotePrefix)) {
			continue // for-each-ref also matches refs below the device ref
		}
		if typ != "commit" {
			return nil, fmt.Errorf("ref %s points at a %s, not a commit", name, typ)
		}
		refs = append(refs, Ref{Name: name, Tip: tip})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

// ReadAll reads every event of every ref Refs returns.
func (s *Store) ReadAll(ctx context.Context) (ReadResult, error) {
	return s.ReadSince(ctx, nil)
}

// ReadSince reads the events added since cursors, which map ref names to the
// tip read last time (ReadResult.Cursors of the previous read).
//
// A ref whose tip equals its cursor is not read. A ref whose cursor is an
// ancestor of its tip is read incrementally: only the blobs its commits
// added since the cursor. A ref without a cursor is read in full, and so is
// a ref whose cursor is no longer an ancestor of its tip, which is also
// listed in ResetRefs, as is a ref with a cursor that no longer exists.
//
// Reads are lenient (docs/spec/events.md): an event of a newer version or of
// an unknown type is skipped and reported in Warnings; a malformed line is
// corruption and fails the read. Only blobs at events/**.jsonl are read.
// ReadSince does not take the store lock: refs move atomically, so it sees
// each ref either before or after a concurrent append.
func (s *Store) ReadSince(ctx context.Context, cursors map[string]string) (ReadResult, error) {
	refs, err := s.Refs(ctx)
	if err != nil {
		return ReadResult{}, err
	}
	res := ReadResult{Cursors: make(map[string]string, len(refs))}
	present := make(map[string]bool, len(refs))
	for _, ref := range refs {
		present[ref.Name] = true
		res.Cursors[ref.Name] = ref.Tip
		cursor := cursors[ref.Name]
		if cursor == ref.Tip {
			continue
		}
		var blobs []blobEntry
		incremental := false
		if cursor != "" {
			if incremental, err = s.isAncestor(ctx, cursor, ref.Tip); err != nil {
				return ReadResult{}, fmt.Errorf("read %s: %w", ref.Name, err)
			}
			if !incremental {
				res.ResetRefs = append(res.ResetRefs, ref.Name)
			}
		}
		if incremental {
			blobs, err = s.addedBlobs(ctx, cursor, ref.Tip)
		} else {
			blobs, err = s.allBlobs(ctx, ref.Tip)
		}
		if err == nil {
			err = s.readBlobs(ctx, ref.Name, blobs, &res)
		}
		if err != nil {
			return ReadResult{}, fmt.Errorf("read %s: %w", ref.Name, err)
		}
	}
	for name := range cursors {
		if !present[name] {
			res.ResetRefs = append(res.ResetRefs, name)
		}
	}
	sort.Strings(res.ResetRefs)
	return res, nil
}

// ObserveHLC advances the persisted HLC watermark to ts when ts is later, so
// that events appended afterwards are stamped after it. Call it with
// ReadResult.MaxHLC after reading other devices' events. It holds the store
// lock, like Append.
func (s *Store) ObserveHLC(ctx context.Context, ts hlc.Timestamp) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	watermark, err := s.loadWatermark()
	if err != nil {
		return err
	}
	clock := hlc.New(s.device)
	clock.Observe(watermark)
	clock.Observe(ts)
	next := clock.Last()
	if next.WallMs == watermark.WallMs && next.Counter == watermark.Counter {
		return nil
	}
	return s.saveWatermark(next)
}

// blobEntry is one event blob of a tree.
type blobEntry struct {
	oid  string
	path string
}

// isEventBlob reports whether a tree path holds a batch of events; other
// paths are reserved and not read.
func isEventBlob(p string) bool {
	return strings.HasPrefix(p, "events/") && path.Ext(p) == ".jsonl"
}

// isAncestor reports whether commit is an ancestor of (or equal to) tip. A
// commit that is no longer in the repository, as after a rewritten ref was
// pruned, is not an ancestor.
func (s *Store) isAncestor(ctx context.Context, commit, tip string) (bool, error) {
	_, err := s.git.git(ctx, "merge-base", "--is-ancestor", commit, tip)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	}
	if found, rerr := s.git.resolve(ctx, commit); rerr == nil && found == "" {
		return false, nil
	}
	return false, err
}

// addedBlobs lists the event blobs added between from and to.
func (s *Store) addedBlobs(ctx context.Context, from, to string) ([]blobEntry, error) {
	out, err := s.git.git(ctx, "diff-tree", "-r", "--no-commit-id", "--diff-filter=A", from, to)
	if err != nil {
		return nil, err
	}
	// :000000 100644 <zero oid> <oid> A\t<path>
	return parseEntries(out, func(meta string) (string, bool) {
		f := strings.Fields(meta)
		return f[len(f)-2], len(f) == 5
	})
}

// allBlobs lists every event blob of tip's tree.
func (s *Store) allBlobs(ctx context.Context, tip string) ([]blobEntry, error) {
	out, err := s.git.git(ctx, "ls-tree", "-r", tip)
	if err != nil {
		return nil, err
	}
	// <mode> blob <oid>\t<path>
	return parseEntries(out, func(meta string) (string, bool) {
		f := strings.Fields(meta)
		return f[len(f)-1], len(f) == 3 && f[1] == "blob"
	})
}

// parseEntries reads lines of "<meta>\t<path>", where oid extracts the
// blob's id from meta, keeping event blobs.
func parseEntries(out string, oid func(meta string) (string, bool)) ([]blobEntry, error) {
	var blobs []blobEntry
	for line := range strings.Lines(out) {
		meta, p, ok := strings.Cut(strings.TrimRight(line, "\n"), "\t")
		if !ok || len(strings.Fields(meta)) == 0 {
			return nil, fmt.Errorf("unexpected git output %q", line)
		}
		id, isBlob := oid(meta)
		if isBlob && isEventBlob(p) {
			blobs = append(blobs, blobEntry{oid: id, path: p})
		}
	}
	return blobs, nil
}

// readBlobs streams blobs through one git cat-file --batch and adds their
// events to res.
func (s *Store) readBlobs(ctx context.Context, ref string, blobs []blobEntry, res *ReadResult) error {
	if len(blobs) == 0 {
		return nil
	}
	var in strings.Builder
	for _, b := range blobs {
		in.WriteString(b.oid)
		in.WriteByte('\n')
	}
	call := gitCall{args: []string{"cat-file", "--batch"}, stdin: strings.NewReader(in.String())}
	return s.git.stream(ctx, call, func(out io.Reader) error {
		r := bufio.NewReader(out)
		for _, b := range blobs {
			content, err := readBatchObject(r, b.oid)
			if err != nil {
				return fmt.Errorf("%s: %w", b.path, err)
			}
			if err := readEvents(ref, b.path, content, res); err != nil {
				return err
			}
		}
		return nil
	})
}

// readBatchObject reads one object of git cat-file --batch output:
// "<oid> <type> <size>\n<content>\n".
func readBatchObject(r *bufio.Reader, want string) ([]byte, error) {
	header, err := r.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", want, err)
	}
	f := strings.Fields(header)
	if len(f) != 3 || f[0] != want || f[1] != "blob" {
		return nil, fmt.Errorf("read blob %s: unexpected header %q", want, strings.TrimSpace(header))
	}
	size, err := strconv.Atoi(f[2])
	if err != nil || size < 0 {
		return nil, fmt.Errorf("read blob %s: unexpected header %q", want, strings.TrimSpace(header))
	}
	content := make([]byte, size+1)
	if _, err := io.ReadFull(r, content); err != nil {
		return nil, fmt.Errorf("read blob %s: %w", want, err)
	}
	return content[:size], nil
}

// readEvents validates each line of a blob with the lenient read rules.
func readEvents(ref, blobPath string, content []byte, res *ReadResult) error {
	lines := bytes.Split(content, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1] // the final newline
	}
	for i, line := range lines {
		e, err := event.ValidateRead(line)
		if err != nil && !errors.Is(err, event.ErrSkip) {
			return fmt.Errorf("%s line %d: %w", blobPath, i+1, err)
		}
		ts, _ := hlc.Parse(e.HLC) // checked by ValidateRead
		if ts.Compare(res.MaxHLC) > 0 {
			res.MaxHLC = ts
		}
		if err != nil {
			res.Warnings = append(res.Warnings, Warning{Ref: ref, Path: blobPath, Line: i + 1, ID: e.ID, Err: err})
			continue
		}
		res.Events = append(res.Events, e)
	}
	return nil
}
