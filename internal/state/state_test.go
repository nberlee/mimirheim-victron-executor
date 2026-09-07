package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json")
	store, err := Open(path, nil)
	if err != nil {
		t.Fatalf("a missing state file is a fresh installation, not an error: %v", err)
	}
	st := store.Get()
	if st.LastFullChargeSuccess != nil || st.OverrideDisabled {
		t.Errorf("a fresh state must be empty: %+v", st)
	}
}

func TestUpdatePersistsAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	store, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	if _, err := store.Update(func(s *State) {
		s.LastFullChargeSuccess = &now
		s.OverrideDisabled = true
		s.LastError = "something went wrong"
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	reopened, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	st := reopened.Get()
	if st.LastFullChargeSuccess == nil || !st.LastFullChargeSuccess.Equal(now) {
		t.Errorf("last full charge = %v, want %s", st.LastFullChargeSuccess, now)
	}
	if !st.OverrideDisabled {
		t.Error("the override must survive a restart")
	}
	if st.LastError != "something went wrong" {
		t.Errorf("last error = %q", st.LastError)
	}
	if st.UpdatedAt.IsZero() {
		t.Error("updated_utc was not set")
	}

	// No temporary files may be left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory holds %d entries, want only the state file", len(entries))
	}
}

func TestOpenRejectsBrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, nil); err == nil {
		t.Fatal("a corrupt state file must be reported, not silently ignored")
	}
}

func TestOpenRequiresPath(t *testing.T) {
	if _, err := Open("", nil); err == nil {
		t.Fatal("an empty path must be rejected")
	}
}

func TestUpdateDoesNotCommitWhenTheSaveFails(t *testing.T) {
	// A caller told that the update failed must be able to rely on nothing
	// having changed: an override that could not be persisted but took
	// effect anyway would be the worst of both worlds.
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	store, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(func(s *State) { s.OverrideDisabled = true }); err != nil {
		t.Fatal(err)
	}

	// Make the directory unwritable so the temporary file cannot be created.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Skipf("cannot make the directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if _, err := store.Update(func(s *State) { s.OverrideDisabled = false }); err == nil {
		t.Skip("the filesystem still allowed the write")
	}
	if !store.Get().OverrideDisabled {
		t.Error("the in-memory state changed although the save failed")
	}
}
