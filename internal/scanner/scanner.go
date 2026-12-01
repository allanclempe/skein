// Package scanner backfills harness sessions from what harnesses leave on
// disk (ADR 0011): sources parse transcripts into session reports, and the
// runner turns them into the thread.seen and usage.reported events the log
// is missing, in one batch, without duplicates.
package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// StateFile is the scan cache's name in the data directory. It is local
// to the device and never synced.
const StateFile = "scan-state.json"

// Source reads one harness's sessions. Sources only parse: deciding what
// to write is the runner's job.
type Source interface {
	// Name is the source's name on the command line, usually its harness.
	Name() string
	// DefaultRoots are the directories scanned when no --path is given;
	// ones that do not exist are skipped by the source.
	DefaultRoots() []string
	// Scan reads sc.Roots and reports every session it finds with
	// sc.Report. It skips inputs sc says are unchanged and marks the ones it
	// parsed (WalkFiles does both for file sources).
	Scan(ctx context.Context, sc *Scope) error
}

// SessionReport is everything a source read about one session. It is
// whole: Usage holds every usage point of the session, not only new ones,
// since the runner derives cumulative totals from it.
type SessionReport struct {
	Harness   string    // a registered harness
	Session   string    // the harness's session id
	Cwd       string    // absolute working directory
	StartedAt time.Time // when the session started
	Branch    string    // optional
	Path      string    // optional absolute transcript path
	Repo      string    // optional canonical repo
	Worktree  string    // optional absolute worktree root
	Usage     []UsagePoint
}

// UsagePoint is the usage of one model call: an increment, not a running
// total. Sources report each call once.
type UsagePoint struct {
	At           time.Time // when the call happened; places it in a segment
	Model        string
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64
	RuntimeMs    int64
	// CostUSD is set only when the harness itself reports a cost; skein
	// never estimates one here.
	CostUSD *float64
}

// FileState is what the cache remembers about a parsed file.
type FileState struct {
	Size          int64 `json:"size"`
	MtimeNs       int64 `json:"mtime_ns"`
	ParserVersion int   `json:"parser_version"`
}

type sourceState struct {
	Files   map[string]FileState `json:"files,omitempty"`
	Cursors map[string]string    `json:"cursors,omitempty"`
}

type stateDoc struct {
	Version int                     `json:"version"`
	Sources map[string]*sourceState `json:"sources"`
}

const stateVersion = 1

// CursorStore is the scan cache, scan-state.json: per source, the size,
// mtime and parser version of each file parsed, and opaque string cursors
// for sources that are not files. It only saves work: losing it makes the
// next scan re-parse everything and write nothing new.
type CursorStore struct {
	path string
	mu   sync.Mutex
	doc  stateDoc
}

// LoadCursorStore reads the cache at path. A missing file, or one that is
// not a cache this version reads, is an empty cache.
func LoadCursorStore(path string) (*CursorStore, error) {
	c := &CursorStore{path: path, doc: stateDoc{Version: stateVersion, Sources: map[string]*sourceState{}}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan cache: %w", err)
	}
	var doc stateDoc
	if json.Unmarshal(raw, &doc) == nil && doc.Version == stateVersion && doc.Sources != nil {
		c.doc = doc
	}
	return c, nil
}

func (c *CursorStore) source(name string) *sourceState {
	s := c.doc.Sources[name]
	if s == nil {
		s = &sourceState{}
		c.doc.Sources[name] = s
	}
	if s.Files == nil {
		s.Files = map[string]FileState{}
	}
	if s.Cursors == nil {
		s.Cursors = map[string]string{}
	}
	return s
}

// File returns what the cache holds for source's file at path.
func (c *CursorStore) File(source, path string) (FileState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.source(source).Files[path]
	return f, ok
}

// SetFile records that source parsed the file at path in state f.
func (c *CursorStore) SetFile(source, path string, f FileState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.source(source).Files[path] = f
}

// Cursor returns source's cursor named key, "" when it has none.
func (c *CursorStore) Cursor(source, key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.source(source).Cursors[key]
}

// SetCursor sets source's cursor named key.
func (c *CursorStore) SetCursor(source, key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.source(source).Cursors[key] = value
}

// Save writes the cache atomically: a temporary file renamed over it.
func (c *CursorStore) Save() error {
	c.mu.Lock()
	raw, err := json.MarshalIndent(c.doc, "", "  ")
	c.mu.Unlock()
	if err != nil {
		return fmt.Errorf("scan cache: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), StateFile+".*.tmp")
	if err != nil {
		return fmt.Errorf("scan cache: %w", err)
	}
	_, werr := tmp.Write(append(raw, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("scan cache: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("scan cache: %w", err)
	}
	if err := os.Rename(tmp.Name(), c.path); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("scan cache: %w", err)
	}
	return nil
}

// Scope is one source's view of a scan: the roots to read, the cache, and
// where sessions are reported. Cache updates are saved only once what the
// scan found is in the log.
type Scope struct {
	// Roots are the directories to scan.
	Roots []string

	source  string
	full    bool
	cache   *CursorStore
	reports []SessionReport
	parsed  int
	skipped int
}

// Unchanged reports whether the file at path, with info, was parsed by
// this parser version already and has not changed since (same size and
// modification time). It is false for every file on a --full scan.
func (s *Scope) Unchanged(path string, info fs.FileInfo, parserVersion int) bool {
	if s.cached(path, info, parserVersion) {
		s.skipped++
		return true
	}
	return false
}

func (s *Scope) cached(path string, info fs.FileInfo, parserVersion int) bool {
	if s.full {
		return false
	}
	f, ok := s.cache.File(s.source, path)
	return ok && f == fileState(info, parserVersion)
}

// Parsed records that the file at path, in state info, has been parsed and
// its sessions reported.
func (s *Scope) Parsed(path string, info fs.FileInfo, parserVersion int) {
	s.parsed++
	s.cache.SetFile(s.source, path, fileState(info, parserVersion))
}

// Cursor returns the source's cursor named key, for inputs that are not
// files; "" when it has none or on a --full scan.
func (s *Scope) Cursor(key string) string {
	if s.full {
		return ""
	}
	return s.cache.Cursor(s.source, key)
}

// SetCursor sets the source's cursor named key.
func (s *Scope) SetCursor(key, value string) { s.cache.SetCursor(s.source, key, value) }

// Report hands over one session the source read.
func (s *Scope) Report(r SessionReport) { s.reports = append(s.reports, r) }

// StatFile returns the state of the file at path as the cache records it
// once parsed by parserVersion, for callers that parse files outside a
// scan and keep the cache current (hook workers).
func StatFile(path string, parserVersion int) (FileState, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileState{}, err
	}
	return fileState(info, parserVersion), nil
}

func fileState(info fs.FileInfo, parserVersion int) FileState {
	return FileState{Size: info.Size(), MtimeNs: info.ModTime().UnixNano(), ParserVersion: parserVersion}
}

// WalkFiles is the scan of a file source: it walks sc.Roots (skipping ones
// that do not exist), and for each regular file match accepts that is not
// unchanged, reports the sessions parse returns and marks the file parsed.
// v1 re-parses a changed file from its start.
func WalkFiles(ctx context.Context, sc *Scope, parserVersion int, match func(path string) bool,
	parse func(path string) ([]SessionReport, error)) error {
	group := func(path string) (string, error) {
		if match(path) {
			return path, nil
		}
		return "", nil
	}
	return WalkGroups(ctx, sc, parserVersion, group, func(_ string, paths []string) ([]SessionReport, error) {
		return parse(paths[0])
	})
}

// WalkGroups is WalkFiles for sources whose sessions span several files: group
// names the group a file belongs to ("" leaves the file out). A group is
// parsed whole, with its files in lexical order, when any of them is not
// unchanged; all of them are then marked parsed. Groups are parsed in order
// of their names.
func WalkGroups(ctx context.Context, sc *Scope, parserVersion int, group func(path string) (string, error),
	parse func(name string, paths []string) ([]SessionReport, error)) error {
	type file struct {
		path string
		info fs.FileInfo
	}
	groups := map[string][]file{}
	for _, root := range sc.Roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) && path == root {
					return fs.SkipDir
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			name, err := group(path)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if name == "" {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			groups[name] = append(groups[name], file{path, info})
			return nil
		})
		if err != nil {
			return err
		}
	}

	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		files := groups[name]
		sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
		changed := false
		for _, f := range files {
			if !sc.cached(f.path, f.info, parserVersion) {
				changed = true
				break
			}
		}
		if !changed {
			sc.skipped += len(files)
			continue
		}
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.path
		}
		reports, err := parse(name, paths)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, r := range reports {
			sc.Report(r)
		}
		for _, f := range files {
			sc.Parsed(f.path, f.info, parserVersion)
		}
	}
	return nil
}

// Registry holds the sources skein scan can run, by name.
type Registry struct {
	mu      sync.Mutex
	sources map[string]Source
}

// Sources is the registry of the sources built into skein. It starts
// empty; harness parsers register themselves here.
var Sources = &Registry{}

// Register adds s. It panics when a source of the same name is registered.
func (r *Registry) Register(s Source) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sources == nil {
		r.sources = map[string]Source{}
	}
	if _, dup := r.sources[s.Name()]; dup {
		panic("scanner: source " + s.Name() + " registered twice")
	}
	r.sources[s.Name()] = s
}

// All returns every registered source, by name.
func (r *Registry) All() []Source {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Source, 0, len(r.sources))
	for _, s := range r.sources {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Select returns the sources named in names, in that order, or every
// source when names is empty. It fails on a name nothing registered.
func (r *Registry) Select(names []string) ([]Source, error) {
	all := r.All()
	if len(names) == 0 {
		return all, nil
	}
	known := make([]string, len(all))
	byName := map[string]Source{}
	for i, s := range all {
		known[i] = s.Name()
		byName[s.Name()] = s
	}
	var out []Source
	seen := map[string]bool{}
	for _, n := range names {
		s, ok := byName[n]
		if !ok {
			k := strings.Join(known, ", ")
			if k == "" {
				k = "none"
			}
			return nil, fmt.Errorf("unknown source %q (registered: %s)", n, k)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, s)
		}
	}
	return out, nil
}
