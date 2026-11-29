// Package filestore persists state as a JSON file on local disk (a PVC in
// Kubernetes). Writes are atomic (temp file + rename) and runs are
// serialised with an exclusive lock file.
package filestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/prasanthviswanadham/weir/pkg/state"
)

// Store is a file-backed state.Store.
type Store struct {
	Path string
	// StaleLock is how old a lock file may be before it is taken over
	// (a crashed run). Default 2h.
	StaleLock time.Duration
}

// New returns a store at path.
func New(path string) *Store { return &Store{Path: path, StaleLock: 2 * time.Hour} }

// Lock creates path.lock exclusively.
func (s *Store) Lock(ctx context.Context) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o750); err != nil {
		return nil, err
	}
	lock := s.Path + ".lock"
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + " " + time.Now().UTC().Format(time.RFC3339))
			_ = f.Close()
			return func() error { return os.Remove(lock) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		st, serr := os.Stat(lock)
		if serr == nil && time.Since(st.ModTime()) > s.StaleLock {
			_ = os.Remove(lock)
			continue
		}
		return nil, fmt.Errorf("state is locked by another run (%s); remove it if no run is active", lock)
	}
	return nil, fmt.Errorf("could not take state lock %s", lock)
}

// Load reads state; a missing file yields an empty state.
func (s *Store) Load(ctx context.Context) (*state.State, error) {
	raw, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return state.New(), nil
	}
	if err != nil {
		return nil, err
	}
	st := &state.State{}
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, fmt.Errorf("decoding state %s: %w", s.Path, err)
	}
	if st.Version > state.SchemaVersion {
		return nil, fmt.Errorf("state %s has schema %d, newer than this weir (%d); downgrades are not supported", s.Path, st.Version, state.SchemaVersion)
	}
	if st.Version < state.SchemaVersion {
		// Back up before migrating forward.
		_ = os.WriteFile(fmt.Sprintf("%s.bak-v%d", s.Path, st.Version), raw, 0o600)
	}
	st.Normalize()
	return st, nil
}

// Save writes state atomically.
func (s *Store) Save(ctx context.Context, st *state.State) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o750); err != nil {
		return err
	}
	st.Version = state.SchemaVersion
	raw, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}

// Mem is an in-memory store for `state.type: none` and tests.
type Mem struct{ st *state.State }

// NewMem returns an empty in-memory store.
func NewMem() *Mem { return &Mem{st: state.New()} }

// Lock is a no-op.
func (m *Mem) Lock(context.Context) (func() error, error) { return func() error { return nil }, nil }

// Load returns the in-memory state.
func (m *Mem) Load(context.Context) (*state.State, error) { return m.st, nil }

// Save keeps the state in memory.
func (m *Mem) Save(_ context.Context, s *state.State) error { m.st = s; return nil }
