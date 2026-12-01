package pr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// StateFile is where the data directory keeps when pull requests were last
// refreshed and until when the forge's rate limit holds requests off. It is
// this device's bookkeeping, like sync.state: never an event, never synced.
const StateFile = "pr.state"

// TTL is how long a refresh started by `skein sync` waits after the last
// refresh before another one runs.
const TTL = 5 * time.Minute

// State is the content of pr.state.
type State struct {
	// LastAttemptAt is when the last refresh that asked the forge started.
	LastAttemptAt time.Time `json:"last_attempt_at,omitzero"`
	// RateLimitedUntil is when the forge's rate limit resets; no request is
	// sent before it.
	RateLimitedUntil time.Time `json:"rate_limited_until,omitzero"`
	// LastError is why the last refresh stopped short; "" when it did not.
	LastError string `json:"last_error,omitempty"`
}

// StatePath is pr.state in the data directory home.
func StatePath(home string) string { return filepath.Join(home, StateFile) }

// LoadState reads pr.state in home. A missing file is the zero State.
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

// SaveState writes st to pr.state in home atomically, mode 0600.
func SaveState(home string, st State) error {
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

// RateLimited reports whether the rate limit still holds requests off at
// now.
func (st State) RateLimited(now time.Time) bool { return now.Before(st.RateLimitedUntil) }

// Due reports whether a refresh started by sync may run at now: the rate
// limit does not hold it off and no refresh started within TTL. A last
// attempt in the future (a clock set back) does not hold refreshes off.
func (st State) Due(now time.Time) bool {
	if st.RateLimited(now) {
		return false
	}
	if st.LastAttemptAt.IsZero() {
		return true
	}
	since := now.Sub(st.LastAttemptAt)
	return since < 0 || since >= TTL
}

// Due reports whether a refresh of home started by sync may run at now. An
// unreadable pr.state is due.
func Due(home string, now time.Time) bool {
	st, _ := LoadState(home)
	return st.Due(now)
}
