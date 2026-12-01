package store

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/allanclempe/skein/internal/config"
)

// Names of the files in the data directory that serialise writers
// (ADR 0004).
const (
	// LockFile is the lock every writer holds while it appends a batch.
	LockFile = "store.lock"
	// HLCFile holds the persisted HLC watermark: the latest timestamp the
	// device has issued or observed.
	HLCFile = "hlc"
)

// DeviceRef returns the ref a device writes its events to.
func DeviceRef(device string) string {
	return "refs/skein/dev/" + device
}

// Store is the event log of one data directory. It is safe for concurrent
// use, and any number of processes may write to the same data directory.
type Store struct {
	home   string
	device string
	git    *gitRunner
}

// Open opens the event log in home, which `skein init` has set up. It fails
// with an error wrapping config.ErrNotInitialized when it has not, and when
// no git binary is on PATH.
func Open(home string) (*Store, error) {
	cfg, err := config.Load(home)
	if err != nil {
		return nil, err
	}
	repo := RepoPath(home)
	if fi, err := os.Stat(repo); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("%w: %s has no repository %s; run skein init", config.ErrNotInitialized, home, RepoDir)
	}
	git, err := newGitRunner(repo)
	if err != nil {
		return nil, err
	}
	return &Store{home: home, device: cfg.Device.ID, git: git}, nil
}

// Device returns the id of the device that owns the store.
func (s *Store) Device() string { return s.device }

// Ref returns the ref the store appends to, refs/skein/dev/<device>.
func (s *Store) Ref() string { return DeviceRef(s.device) }

func (s *Store) lockPath() string { return filepath.Join(s.home, LockFile) }
func (s *Store) hlcPath() string  { return filepath.Join(s.home, HLCFile) }
