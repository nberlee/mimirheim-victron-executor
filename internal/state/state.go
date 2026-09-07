// Package state persists the small amount of state the executor must survive
// a restart with: when the battery last reached a full charge, whether a full
// charge is running, and whether an operator disabled the executor.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// State is the on-disk state document.
type State struct {
	// LastFullChargeSuccess is when the measured SOC last reached the
	// configured success threshold.
	LastFullChargeSuccess *time.Time `json:"last_full_charge_success_utc,omitempty"`
	// FullChargeInProgressSince is the start of the window of the current
	// full-charge attempt. It is kept so that the injected window does not
	// move on every cycle; when a cheapest window was chosen it can lie in
	// the future.
	FullChargeInProgressSince *time.Time `json:"full_charge_in_progress_since_utc,omitempty"`
	// FullChargeSocReached is when the measured SOC first reached the success
	// threshold during the running full charge. The window is kept in the
	// schedule until the hold duration after this moment has passed.
	FullChargeSocReached *time.Time `json:"full_charge_soc_reached_utc,omitempty"`
	// FullChargeLastAbandoned is when an attempt was given up because the
	// measured SOC never reached the success threshold. It throttles the
	// retry: without it a battery that reports at most 97% while the
	// threshold is 98% would make the executor override every optimiser plan
	// forever.
	FullChargeLastAbandoned *time.Time `json:"full_charge_last_abandoned_utc,omitempty"`
	// FullChargeHoldEnds is the end of the full-charge window that was last
	// written to the GX.
	//
	// It exists because clearing the attempt is not the same as replacing
	// what the GX is executing. Once this moment has passed, the plan in the
	// settings holds the battery at the target for no reason, so it must be
	// replaced or switched off even while it is otherwise still fresh.
	FullChargeHoldEnds *time.Time `json:"full_charge_hold_ends_utc,omitempty"`
	// FullChargeForced is set by the HTTP endpoint to request a full charge
	// before it is due.
	FullChargeForced bool `json:"full_charge_forced"`
	// LastScheduleSolve is the solve time of the last accepted schedule.
	// WriteInFlight records that a schedule was about to be written to the
	// GX. It is set before the D-Bus writes and cleared once the result is
	// known, so a process that dies in between leaves it behind. A successor
	// that finds it knows the GX may be executing something no record
	// describes, whatever the timestamps below say, and switches Dynamic ESS
	// off before writing anything new. It is the only thing that makes
	// recovery after a crash sound: a fresh process remembers nothing, so
	// what it must not trust has to be on disk.
	WriteInFlight *time.Time `json:"write_in_flight_utc,omitempty"`

	// PartiallyWrittenSolve is the solve time of a schedule whose write
	// failed after it had already changed part of what is on the GX. Writing
	// the same one again immediately is what turns a D-Bus that keeps losing
	// replies into a Dynamic ESS that switches on and off every cycle, so it
	// is left alone until the optimiser publishes a new solve.
	PartiallyWrittenSolve *time.Time `json:"partially_written_solve_utc,omitempty"`

	LastScheduleSolve *time.Time `json:"last_schedule_solve_utc,omitempty"`
	// LastSuccessfulWrite is when a schedule was last written to the GX.
	// After a restart it is the reference for "how stale is what the GX is
	// currently executing".
	LastSuccessfulWrite *time.Time `json:"last_successful_write_utc,omitempty"`
	// LastError is the last failure, kept for the status endpoint.
	LastError string `json:"last_error,omitempty"`
	// OverrideDisabled stops the executor from writing anything. It is the
	// manual override an operator can set over HTTP, and it survives a
	// restart on purpose.
	OverrideDisabled bool `json:"override_disabled"`
	// UpdatedAt is when this document was last written.
	UpdatedAt time.Time `json:"updated_utc"`
}

// Store reads and writes the state document.
type Store struct {
	path string
	log  *slog.Logger

	mu    sync.Mutex
	state State
}

// Open loads the state from path. A missing file yields an empty state, which
// is the correct starting point for a fresh installation.
func Open(path string, log *slog.Logger) (*Store, error) {
	if path == "" {
		return nil, errors.New("state path is empty")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Store{path: path, log: log}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.state); err != nil {
			return nil, fmt.Errorf("parse state file %s: %w", path, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		// Fresh installation.
	default:
		return nil, fmt.Errorf("read state file %s: %w", path, err)
	}
	return s, nil
}

// Path returns the file the state lives in.
func (s *Store) Path() string { return s.path }

// Get returns a copy of the current state.
func (s *Store) Get() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Update applies fn to the state and persists the result atomically.
//
// The change is applied to a copy first and only becomes the in-memory state
// once it is on disk. A caller that is told the update failed can rely on
// nothing having changed: an override that could not be persisted but took
// effect anyway would be the worst of both worlds. See saveState for the one
// failure that is reported as a warning instead, precisely to keep that true.
func (s *Store) Update(fn func(*State)) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.state
	fn(&next)
	next.UpdatedAt = time.Now().UTC()
	if err := s.saveState(next); err != nil {
		return s.state, err
	}
	s.state = next
	return s.state, nil
}

// saveState writes a state document via a temporary file and a rename, so
// that a power cut in the middle of a write cannot leave a truncated document
// behind. The GX writes to flash, where that is a real risk.
// saveState writes the state atomically.
//
// Everything that can leave the file unchanged is an error. The one thing that
// cannot is the directory sync after the rename: by then the new state is what
// every reader sees, and only its survival of a power cut is in question. That
// is reported as a warning rather than an error, because telling the caller
// the update failed when the state has already changed is what makes an
// override or a full-charge request take effect while its operator is told it
// did not.
func (s *Store) saveState(st State) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create state directory %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temporary state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temporary state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary state file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("replace state file: %w", err)
	}
	// The rename is only durable once the directory entry is on the medium.
	// A failure here is reported as a warning rather than an error, because
	// the state file already holds the new state: every reader sees it, and
	// only its survival of a power cut is in doubt. Calling that a failed
	// update would be worse - it is what makes an override or a full-charge
	// request take effect while its operator is told it did not.
	if err := syncDir(dir); err != nil {
		s.log.Warn("the state file was replaced but the directory entry could not be synced; the last update may not survive a power cut",
			"state_file", s.path, "error", err)
	}
	return nil
}

// syncDir puts the directory entry created by the rename on the medium.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
