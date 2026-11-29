// Package local is a provider for a local checkout (output.repo.local). It
// writes the proposed files and the PR body into the directory and never
// runs git: the user reviews and commits the change themselves.
package local

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/emit"
)

// BodyFile is where the PR body is written.
const BodyFile = "PULL_REQUEST.md"

// Provider writes into Dir.
type Provider struct {
	Dir    string
	Subdir string // output.dir, where the PR body goes
}

func (p *Provider) Name() string { return "local" }

// ReadFile reads a file from the directory.
func (p *Provider) ReadFile(_ context.Context, _ string, path string) ([]byte, bool, error) {
	data, err := os.ReadFile(filepath.Join(p.Dir, filepath.FromSlash(path)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

// FindOpenPR is not tracked locally.
func (p *Provider) FindOpenPR(context.Context, string) (*deliver.PRRef, error) { return nil, nil }

// UpsertPR writes the files and the PR body.
func (p *Provider) UpsertPR(ctx context.Context, spec deliver.PRSpec) (deliver.PRRef, bool, error) {
	changed := false
	for _, f := range spec.Files {
		cur, ok, err := p.ReadFile(ctx, "", f.Path)
		if err != nil {
			return deliver.PRRef{}, false, err
		}
		if !ok || string(cur) != string(f.Content) {
			changed = true
		}
	}
	if !changed {
		return deliver.PRRef{}, false, deliver.ErrNoChanges
	}
	files := append([]emit.File(nil), spec.Files...)
	files = append(files, emit.File{Path: filepath.ToSlash(filepath.Join(p.Subdir, BodyFile)), Content: []byte("# " + spec.Title + "\n\n" + spec.Body)})
	for _, f := range files {
		full := filepath.Join(p.Dir, filepath.FromSlash(f.Path))
		// Files in the user's repo checkout: normal repo permissions, like git.
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { //nolint:gosec // G301: repo checkout
			return deliver.PRRef{}, false, err
		}
		if err := os.WriteFile(full, f.Content, 0o644); err != nil { // #nosec G306 -- config files
			return deliver.PRRef{}, false, err
		}
	}
	abs, _ := filepath.Abs(filepath.Join(p.Dir, p.Subdir, BodyFile))
	return deliver.PRRef{Number: 0, URL: "file://" + abs, State: "open", Branch: spec.Branch}, true, nil
}

// MergedPRs cannot be known locally.
func (p *Provider) MergedPRs(context.Context, string, time.Time) ([]deliver.PRRef, error) {
	return nil, nil
}

// GetPR is not supported.
func (p *Provider) GetPR(_ context.Context, n int) (*deliver.PRRef, error) {
	return nil, fmt.Errorf("local provider does not track PR #%d; use a GitHub or GitLab provider", n)
}

// Comment appends to the PR body file.
func (p *Provider) Comment(_ context.Context, _ deliver.PRRef, body string) error {
	f, err := os.OpenFile(filepath.Join(p.Dir, p.Subdir, BodyFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // G302: file in the repo checkout
	if err != nil {
		return err
	}
	if _, err := f.WriteString("\n\n---\n\n" + body + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// OpenRevert is not supported locally: use git revert.
func (p *Provider) OpenRevert(context.Context, deliver.PRRef, string, string) (deliver.PRRef, error) {
	return deliver.PRRef{}, errors.New("local provider: run `git revert <merge commit>` in your checkout")
}

// CommitFiles writes files under .weir/<branch>/ (state for local runs).
func (p *Provider) CommitFiles(_ context.Context, branch string, files []emit.File, _ string) error {
	for _, f := range files {
		full := filepath.Join(p.Dir, ".weir", branch, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(full, f.Content, 0o600); err != nil {
			return err
		}
	}
	return nil
}
