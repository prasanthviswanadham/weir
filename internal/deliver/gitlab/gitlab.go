// Package gitlab implements deliver.Provider for GitLab (merge requests).
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/internal/version"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/emit"
)

// Provider talks to the GitLab v4 API.
type Provider struct {
	api     string
	project string // URL-encoded group/project
	base    string
	auth    secret.GitAuth
	http    *http.Client
}

// New returns a provider for "group/project".
func New(apiURL, name, base string, auth secret.GitAuth, hc *http.Client) (*Provider, error) {
	if name == "" {
		return nil, errors.New("gitlab: repo name (group/project) is required")
	}
	if apiURL == "" {
		apiURL = "https://gitlab.com/api/v4"
	}
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Provider{api: strings.TrimRight(apiURL, "/"), project: url.PathEscape(name), base: base, auth: auth, http: hc}, nil
}

func (p *Provider) Name() string { return "gitlab" }

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("gitlab: HTTP %d: %s", e.Status, e.Message) }

func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == code
}

func (p *Provider) do(ctx context.Context, method, path string, in, v any) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.api+"/projects/"+p.project+path, body)
	if err != nil {
		return nil, err
	}
	tok, err := p.auth.Token()
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, errors.New("gitlab: no credentials: set output.repo.auth.tokenEnv or tokenFile")
	}
	req.Header.Set("PRIVATE-TOKEN", tok)
	req.Header.Set("User-Agent", "weir/"+version.Version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, &apiError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
	}
	if v != nil && len(data) > 0 {
		if err := json.Unmarshal(data, v); err != nil {
			return nil, fmt.Errorf("gitlab: decoding %s: %w", path, err)
		}
	}
	return data, nil
}

// ReadFile reads a file at ref (empty = base).
func (p *Provider) ReadFile(ctx context.Context, ref, path string) ([]byte, bool, error) {
	if ref == "" {
		ref = p.base
	}
	data, err := p.do(ctx, http.MethodGet, "/repository/files/"+url.PathEscape(strings.TrimPrefix(path, "/"))+"/raw?ref="+url.QueryEscape(ref), nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

type mr struct {
	IID             int        `json:"iid"`
	WebURL          string     `json:"web_url"`
	State           string     `json:"state"`
	Description     string     `json:"description"`
	MergedAt        *time.Time `json:"merged_at"`
	MergeCommitSHA  string     `json:"merge_commit_sha"`
	SquashCommitSHA string     `json:"squash_commit_sha"`
	SourceBranch    string     `json:"source_branch"`
}

func (m mr) ref() deliver.PRRef {
	state := m.State
	switch state {
	case "opened":
		state = "open"
	}
	sha := m.MergeCommitSHA
	if sha == "" {
		sha = m.SquashCommitSHA
	}
	return deliver.PRRef{Number: m.IID, URL: m.WebURL, State: state, Branch: m.SourceBranch, Body: m.Description, MergedAt: m.MergedAt, MergeCommitSHA: sha}
}

// FindOpenPR returns the open MR from branch.
func (p *Provider) FindOpenPR(ctx context.Context, branch string) (*deliver.PRRef, error) {
	var mrs []mr
	if _, err := p.do(ctx, http.MethodGet, "/merge_requests?state=opened&source_branch="+url.QueryEscape(branch), nil, &mrs); err != nil {
		return nil, err
	}
	if len(mrs) == 0 {
		return nil, nil
	}
	r := mrs[0].ref()
	return &r, nil
}

// GetPR returns one MR.
func (p *Provider) GetPR(ctx context.Context, number int) (*deliver.PRRef, error) {
	var m mr
	if _, err := p.do(ctx, http.MethodGet, "/merge_requests/"+strconv.Itoa(number), nil, &m); err != nil {
		return nil, err
	}
	r := m.ref()
	return &r, nil
}

// MergedPRs lists MRs from branch merged since a time.
func (p *Provider) MergedPRs(ctx context.Context, branch string, since time.Time) ([]deliver.PRRef, error) {
	var mrs []mr
	q := "/merge_requests?state=merged&source_branch=" + url.QueryEscape(branch) + "&updated_after=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	if _, err := p.do(ctx, http.MethodGet, q, nil, &mrs); err != nil {
		return nil, err
	}
	var out []deliver.PRRef
	for _, m := range mrs {
		if m.MergedAt != nil && m.MergedAt.After(since) {
			out = append(out, m.ref())
		}
	}
	return out, nil
}

// commit writes files to branch, overwriting it from startBranch.
func (p *Provider) commit(ctx context.Context, branch, startBranch string, files []emit.File, message string, force bool) error {
	var actions []map[string]any
	for _, f := range files {
		_, exists, err := p.ReadFile(ctx, startBranch, f.Path)
		if err != nil {
			return err
		}
		act := "create"
		if exists {
			act = "update"
		}
		actions = append(actions, map[string]any{"action": act, "file_path": strings.TrimPrefix(f.Path, "/"), "content": string(f.Content)})
	}
	in := map[string]any{"branch": branch, "commit_message": message, "actions": actions}
	if startBranch != "" && startBranch != branch {
		in["start_branch"] = startBranch
	}
	if force {
		in["force"] = true
	}
	_, err := p.do(ctx, http.MethodPost, "/repository/commits", in, nil)
	return err
}

// UpsertPR overwrites branch with base plus one commit and creates or updates the MR.
func (p *Provider) UpsertPR(ctx context.Context, spec deliver.PRSpec) (deliver.PRRef, bool, error) {
	base := spec.Base
	if base == "" {
		base = p.base
	}
	changed := false
	for _, f := range spec.Files {
		cur, ok, err := p.ReadFile(ctx, base, f.Path)
		if err != nil {
			return deliver.PRRef{}, false, err
		}
		if !ok || !bytes.Equal(cur, f.Content) {
			changed = true
		}
	}
	existing, err := p.FindOpenPR(ctx, spec.Branch)
	if err != nil {
		return deliver.PRRef{}, false, err
	}
	if !changed && existing == nil {
		return deliver.PRRef{}, false, deliver.ErrNoChanges
	}
	if err := p.commit(ctx, spec.Branch, base, spec.Files, spec.Message, true); err != nil {
		return deliver.PRRef{}, false, fmt.Errorf("committing to %s: %w", spec.Branch, err)
	}
	var m mr
	if existing != nil {
		in := map[string]any{"title": spec.Title, "description": spec.Body}
		if len(spec.Labels) > 0 {
			in["add_labels"] = strings.Join(spec.Labels, ",")
		}
		if _, err := p.do(ctx, http.MethodPut, "/merge_requests/"+strconv.Itoa(existing.Number), in, &m); err != nil {
			return deliver.PRRef{}, false, err
		}
		return m.ref(), false, nil
	}
	in := map[string]any{"source_branch": spec.Branch, "target_branch": base, "title": spec.Title, "description": spec.Body, "remove_source_branch": true}
	if len(spec.Labels) > 0 {
		in["labels"] = strings.Join(spec.Labels, ",")
	}
	if _, err := p.do(ctx, http.MethodPost, "/merge_requests", in, &m); err != nil {
		return deliver.PRRef{}, false, err
	}
	return m.ref(), true, nil
}

// Comment adds a note to the MR.
func (p *Provider) Comment(ctx context.Context, pr deliver.PRRef, body string) error {
	_, err := p.do(ctx, http.MethodPost, "/merge_requests/"+strconv.Itoa(pr.Number)+"/notes", map[string]any{"body": body}, nil)
	return err
}

// OpenRevert creates a revert branch from base, reverts the merge commit
// onto it, and opens an MR.
func (p *Provider) OpenRevert(ctx context.Context, pr deliver.PRRef, title, body string) (deliver.PRRef, error) {
	if pr.MergeCommitSHA == "" {
		full, err := p.GetPR(ctx, pr.Number)
		if err != nil {
			return deliver.PRRef{}, err
		}
		pr = *full
	}
	if pr.State != "merged" || pr.MergeCommitSHA == "" {
		return deliver.PRRef{}, fmt.Errorf("MR !%d is not merged", pr.Number)
	}
	branch := fmt.Sprintf("weir/revert-%d", pr.Number)
	if _, err := p.do(ctx, http.MethodPost, "/repository/branches", map[string]any{"branch": branch, "ref": p.base}, nil); err != nil && !isStatus(err, http.StatusBadRequest) {
		return deliver.PRRef{}, err
	}
	if _, err := p.do(ctx, http.MethodPost, "/repository/commits/"+pr.MergeCommitSHA+"/revert", map[string]any{"branch": branch}, nil); err != nil {
		return deliver.PRRef{}, err
	}
	var m mr
	in := map[string]any{"source_branch": branch, "target_branch": p.base, "title": title, "description": body, "remove_source_branch": true}
	if _, err := p.do(ctx, http.MethodPost, "/merge_requests", in, &m); err != nil {
		return deliver.PRRef{}, err
	}
	return m.ref(), nil
}

// CommitFiles commits files to branch, creating it from base when missing.
func (p *Provider) CommitFiles(ctx context.Context, branch string, files []emit.File, message string) error {
	_, err := p.do(ctx, http.MethodGet, "/repository/branches/"+url.PathEscape(branch), nil, nil)
	start := branch
	if isStatus(err, http.StatusNotFound) {
		start = p.base
	} else if err != nil {
		return err
	}
	if start == branch {
		return p.commit(ctx, branch, branch, files, message, false)
	}
	return p.commit(ctx, branch, start, files, message, false)
}
