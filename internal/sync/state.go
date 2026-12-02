package sync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// StateFile is where the data directory keeps what the last syncs did, for
// the background sync's debounce and `skein sync status` (ADR 0026). It is
// this device's own bookkeeping, like hook.log: never an event, never synced.
const StateFile = "sync.state"

// State is the content of sync.state. It is written only while sync.lock is
// held.
type State struct {
	// LastAttemptAt is when the last sync, background or not, started.
	LastAttemptAt time.Time `json:"last_attempt_at,omitzero"`
	// LastSuccessAt is when the last sync that succeeded started.
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	// LastError is why the last sync failed; "" when it succeeded.
	LastError string `json:"last_error,omitempty"`
}

// StatePath is sync.state in the data directory home.
func StatePath(home string) string { return filepath.Join(home, StateFile) }

// LoadState reads sync.state in home. A missing file is the zero State.
func LoadState(home string) (State, error) {
	var st State
	b, err := os.ReadFile(StatePath(home))
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return State{}, fmt.Errorf("read %s: %w", StatePath(home), err)
	}
	return st, nil
}

// saveState writes st to sync.state in home atomically, mode 0600.
func saveState(home string, st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(home, "."+StateFile+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), StatePath(home))
}

// Due reports whether a background sync may start at now: no sync started
// within the last minInterval seconds. A last attempt in the future (a
// clock set back) does not hold syncs off.
func (st State) Due(minInterval int, now time.Time) bool {
	if st.LastAttemptAt.IsZero() {
		return true
	}
	since := now.Sub(st.LastAttemptAt)
	return since < 0 || since >= time.Duration(minInterval)*time.Second
}
