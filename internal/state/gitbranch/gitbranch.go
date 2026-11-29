// Package gitbranch stores state as gzipped JSON on a branch of the config
// repo, for CI runs that have no persistent disk. Run CI jobs with a
// concurrency group: this store has no cross-run lock.
package gitbranch

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/prasanthviswanadham/weir/internal/engine"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/state"
)

// File is the state file name on the branch.
const File = "weir-state.json.gz"

func init() {
	engine.GitBranchStoreFactory = func(p deliver.Provider, branch string) state.Store { return New(p, branch) }
}

// Store implements state.Store on a git branch.
type Store struct {
	p      deliver.Provider
	branch string
}

// New returns a store.
func New(p deliver.Provider, branch string) *Store { return &Store{p: p, branch: branch} }

// Lock is a no-op; use CI concurrency groups.
func (s *Store) Lock(context.Context) (func() error, error) { return func() error { return nil }, nil }

// Load reads and decompresses the state; a missing branch or file is empty state.
func (s *Store) Load(ctx context.Context) (*state.State, error) {
	data, ok, err := s.p.ReadFile(ctx, s.branch, File)
	if err != nil {
		return nil, fmt.Errorf("reading state from branch %s: %w", s.branch, err)
	}
	if !ok {
		return state.New(), nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("state on %s is not gzip: %w", s.branch, err)
	}
	raw, err := io.ReadAll(io.LimitReader(zr, 256<<20))
	if err != nil {
		return nil, err
	}
	st := &state.State{}
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, err
	}
	if st.Version > state.SchemaVersion {
		return nil, fmt.Errorf("state schema %d is newer than this weir (%d)", st.Version, state.SchemaVersion)
	}
	st.Normalize()
	return st, nil
}

// Save compresses and commits the state.
func (s *Store) Save(ctx context.Context, st *state.State) error {
	st.Version = state.SchemaVersion
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return s.p.CommitFiles(ctx, s.branch, []emit.File{{Path: File, Content: buf.Bytes(), Mode: emit.ModeManaged}}, "weir: update state")
}
