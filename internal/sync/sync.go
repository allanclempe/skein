package sync

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gofrs/flock"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
)

// LockFile is the lock one sync holds in the data directory, so two syncs
// never push or fetch at once.
const LockFile = "sync.lock"

var (
	// ErrNoRemote is returned when config.toml sets no sync remote_url.
	ErrNoRemote = errors.New("no sync remote is set; run `skein sync remote set <url>`")
	// ErrBusy is returned when another sync holds the sync lock.
	ErrBusy = errors.New("another skein sync is running")
)

// Options choose what Run does. The zero value pushes and fetches.
type Options struct {
	PushOnly  bool // push the device's ref; do not fetch or reindex
	FetchOnly bool // fetch and reindex; do not push
}

// PushState is what happened to the device's ref.
type PushState int

const (
	// PushSkipped: not asked to push.
	PushSkipped PushState = iota
	// PushNothing: the device has written no events yet.
	PushNothing
	// PushUpToDate: the remote already had the device's ref.
	PushUpToDate
	// Pushed: the remote's ref was created or fast-forwarded.
	Pushed
)

// Result is what Run did.
type Result struct {
	Remote  string    // the remote URL
	RefMode string    // the ref mode used
	Push    PushState // what happened to the device's ref
	// RemoteRef is where the device's ref is on the remote.
	RemoteRef string
	// Fetched reports whether a fetch ran.
	Fetched bool
	// Updated lists, sorted, the devices whose fetched ref changed.
	Updated []string
	// Index is what the reindex after the fetch folded.
	Index index.SyncResult
}

// RefRejectedError is a push the remote refused because of the ref itself:
// a host that accepts only branches and tags refuses refs/skein/dev/<id>.
type RefRejectedError struct {
	Ref    string // the custom ref refused
	Branch string // the branch --ref-mode branch would push to
	Output string // what git said
}

func (e *RefRejectedError) Error() string {
	return fmt.Sprintf("the remote rejected %s; it may accept only branches: run `skein sync remote set <url> --ref-mode branch` to push to %s instead (git: %s)",
		e.Ref, e.Branch, e.Output)
}

// DivergedError is a push refused because the remote's copy of the device's
// ref has commits the local one lacks. Only one device writes a ref, so
// another device is using the same device id, or the local store was
// recreated.
type DivergedError struct {
	Ref    string
	Output string
}

func (e *DivergedError) Error() string {
	return fmt.Sprintf("the remote's %s has events this device does not: another device may use the same device id, or this data directory was recreated: %s", e.Ref, e.Output)
}

// Run syncs the data directory home through its configured remote: it pushes
// refs/skein/dev/<me> fast-forward only, fetches every device's ref into
// refs/skein/remote/* (forced, so a compacted ref is taken as it is), and
// folds what was fetched into the index, which also advances the HLC
// watermark past the newest fetched event. It holds sync.lock and fails with
// ErrBusy when another sync does.
func Run(ctx context.Context, home string, opts Options) (Result, error) {
	if opts.PushOnly && opts.FetchOnly {
		return Result{}, errors.New("push-only and fetch-only exclude each other")
	}
	cfg, err := config.Load(home)
	if err != nil {
		return Result{}, err
	}
	if cfg.Sync.RemoteURL == "" {
		return Result{}, ErrNoRemote
	}
	unlock, err := lock(home)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	s, err := store.Open(home)
	if err != nil {
		return Result{}, err
	}
	g, err := newGit(home)
	if err != nil {
		return Result{}, err
	}
	mode := cfg.Sync.Mode()
	res := Result{Remote: cfg.Sync.RemoteURL, RefMode: mode, RemoteRef: RemoteRef(mode, s.Device())}
	pushSpec, fetchSpec := Refspecs(mode, s.Device())

	if !opts.FetchOnly {
		if res.Push, err = push(ctx, g, res.Remote, s.Device(), pushSpec, mode); err != nil {
			return res, err
		}
	}
	if opts.PushOnly {
		return res, nil
	}
	before, err := g.remoteTips(ctx)
	if err != nil {
		return res, err
	}
	if _, err := g.run(ctx, "fetch", "--quiet", "--no-tags", "--", res.Remote, fetchSpec); err != nil {
		return res, fmt.Errorf("fetch from %s: %w", res.Remote, err)
	}
	res.Fetched = true
	after, err := g.remoteTips(ctx)
	if err != nil {
		return res, err
	}
	self := store.RemoteRef(s.Device())
	for name, tip := range after {
		if name != self && before[name] != tip {
			res.Updated = append(res.Updated, strings.TrimPrefix(name, store.RemotePrefix))
		}
	}
	sort.Strings(res.Updated)

	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		return res, err
	}
	defer ix.Close()
	if res.Index, err = ix.Sync(ctx, s); err != nil {
		return res, err
	}
	return res, nil
}

// push pushes device's ref with spec, fast-forward only.
func push(ctx context.Context, g *git, remote, device, spec, mode string) (PushState, error) {
	tip, err := g.tip(ctx, store.DeviceRef(device))
	if err != nil {
		return PushSkipped, err
	}
	if tip == "" {
		return PushNothing, nil
	}
	out, err := g.run(ctx, "push", "--porcelain", "--no-verify", "--", remote, spec)
	if err != nil {
		output := outputOf(err)
		_, dst, _ := strings.Cut(spec, ":")
		switch {
		case isNonFastForward(output):
			return PushSkipped, &DivergedError{Ref: dst, Output: output}
		case mode == config.RefModeCustom && isRejectedRef(output):
			return PushSkipped, &RefRejectedError{Ref: dst, Branch: BranchRef(device), Output: output}
		}
		return PushSkipped, fmt.Errorf("push to %s: %w", remote, err)
	}
	// --porcelain prints one line per ref: a flag, a tab, the refspec;
	// '=' is up to date.
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "=\t") {
			return PushUpToDate, nil
		}
	}
	return Pushed, nil
}

// lock takes sync.lock without waiting.
func lock(home string) (func(), error) {
	path := filepath.Join(home, LockFile)
	l := flock.New(path, flock.SetPermissions(0o600))
	ok, err := l.TryLock()
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	if !ok {
		return nil, ErrBusy
	}
	return func() { l.Close() }, nil
}
