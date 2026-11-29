// Package deliver defines the Git hosting interface used to open, update,
// verify and revert Weir pull requests (FR-35 to FR-41).
package deliver

import (
	"context"
	"errors"
	"time"

	"github.com/prasanthviswanadham/weir/pkg/emit"
)

// PRSpec describes the pull request Weir wants to exist.
type PRSpec struct {
	Branch  string
	Base    string
	Title   string
	Body    string
	Files   []emit.File
	Labels  []string
	Message string // commit message
}

// PRRef identifies a pull/merge request.
type PRRef struct {
	Number         int        `json:"number"`
	URL            string     `json:"url"`
	State          string     `json:"state"` // open | closed | merged
	Branch         string     `json:"branch"`
	Body           string     `json:"-"`
	MergedAt       *time.Time `json:"mergedAt,omitempty"`
	MergeCommitSHA string     `json:"mergeCommitSha,omitempty"`
	NodeID         string     `json:"-"` // GitHub GraphQL id
}

// Provider is a Git host.
type Provider interface {
	Name() string
	// ReadFile reads path at ref (empty ref = default/base branch).
	ReadFile(ctx context.Context, ref, path string) (data []byte, ok bool, err error)
	// FindOpenPR returns the open PR whose head is branch, or nil.
	FindOpenPR(ctx context.Context, branch string) (*PRRef, error)
	// UpsertPR resets branch to base, writes files as one commit, and
	// creates or updates the PR. created is true for a new PR.
	UpsertPR(ctx context.Context, spec PRSpec) (pr PRRef, created bool, err error)
	// MergedPRs lists PRs from branch merged since the given time.
	MergedPRs(ctx context.Context, branch string, since time.Time) ([]PRRef, error)
	// GetPR returns one PR by number.
	GetPR(ctx context.Context, number int) (*PRRef, error)
	// Comment posts a comment on a PR.
	Comment(ctx context.Context, pr PRRef, body string) error
	// OpenRevert opens a PR that reverts a merged PR (FR-39).
	OpenRevert(ctx context.Context, pr PRRef, title, body string) (PRRef, error)
	// CommitFiles commits files to branch, creating it when missing
	// (from base, or as an orphan where the host supports it). Used by the
	// git-branch state store.
	CommitFiles(ctx context.Context, branch string, files []emit.File, message string) error
}

// ErrNoChanges is returned by UpsertPR when the files already match the
// base branch and no PR is open.
var ErrNoChanges = errors.New("no changes to propose")
