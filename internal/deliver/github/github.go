// Package github implements deliver.Provider for GitHub and GitHub
// Enterprise, with a static token or GitHub App credentials (recommended:
// PRs opened with the workflow GITHUB_TOKEN do not trigger CI).
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/internal/version"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/emit"
)

// Provider talks to the GitHub REST and GraphQL APIs.
type Provider struct {
	api   string // https://api.github.com or https://host/api/v3
	owner string
	repo  string
	base  string
	auth  secret.GitAuth
	http  *http.Client

	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

// New returns a provider for "owner/repo".
func New(apiURL, name, base string, auth secret.GitAuth, hc *http.Client) (*Provider, error) {
	parts := strings.SplitN(name, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("github: repo name must be owner/repo, got %q", name)
	}
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Provider{api: strings.TrimRight(apiURL, "/"), owner: parts[0], repo: parts[1], base: base, auth: auth, http: hc}, nil
}

func (p *Provider) Name() string { return "github" }

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("github: HTTP %d: %s", e.Status, e.Message) }

func isStatus(err error, codes ...int) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	for _, c := range codes {
		if ae.Status == c {
			return true
		}
	}
	return false
}

func (p *Provider) repoPath(format string, args ...any) string {
	return fmt.Sprintf("/repos/%s/%s", url.PathEscape(p.owner), url.PathEscape(p.repo)) + fmt.Sprintf(format, args...)
}

// do sends a request; v may be nil. raw returns the body bytes.
func (p *Provider) do(ctx context.Context, method, path string, in, v any, accept string) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	u := path
	if !strings.HasPrefix(u, "http") {
		u = p.api + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	tok, err := p.authToken(ctx)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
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
		var m struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &m)
		if m.Message == "" {
			m.Message = strings.TrimSpace(string(data))
		}
		return nil, &apiError{Status: resp.StatusCode, Message: m.Message}
	}
	if v != nil && len(data) > 0 {
		if err := json.Unmarshal(data, v); err != nil {
			return nil, fmt.Errorf("github: decoding %s: %w", path, err)
		}
	}
	return data, nil
}

// ReadFile reads a file at ref (empty = base branch).
func (p *Provider) ReadFile(ctx context.Context, ref, path string) ([]byte, bool, error) {
	if ref == "" {
		ref = p.base
	}
	q := url.Values{"ref": {ref}}
	data, err := p.do(ctx, http.MethodGet, p.repoPath("/contents/%s?%s", escapePath(path), q.Encode()), nil, nil, "application/vnd.github.raw+json")
	if isStatus(err, http.StatusNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func escapePath(p string) string {
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

type pull struct {
	Number         int        `json:"number"`
	HTMLURL        string     `json:"html_url"`
	State          string     `json:"state"`
	Body           string     `json:"body"`
	MergedAt       *time.Time `json:"merged_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	NodeID         string     `json:"node_id"`
	Head           struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

func (pl pull) ref() deliver.PRRef {
	state := pl.State
	if pl.MergedAt != nil {
		state = "merged"
	}
	return deliver.PRRef{Number: pl.Number, URL: pl.HTMLURL, State: state, Branch: pl.Head.Ref, Body: pl.Body, MergedAt: pl.MergedAt, MergeCommitSHA: pl.MergeCommitSHA, NodeID: pl.NodeID}
}

// FindOpenPR returns the open PR from branch.
func (p *Provider) FindOpenPR(ctx context.Context, branch string) (*deliver.PRRef, error) {
	q := url.Values{"head": {p.owner + ":" + branch}, "state": {"open"}, "base": {p.base}}
	var pulls []pull
	if _, err := p.do(ctx, http.MethodGet, p.repoPath("/pulls?%s", q.Encode()), nil, &pulls, ""); err != nil {
		return nil, err
	}
	if len(pulls) == 0 {
		return nil, nil
	}
	r := pulls[0].ref()
	return &r, nil
}

// GetPR returns one PR.
func (p *Provider) GetPR(ctx context.Context, number int) (*deliver.PRRef, error) {
	var pl pull
	if _, err := p.do(ctx, http.MethodGet, p.repoPath("/pulls/%d", number), nil, &pl, ""); err != nil {
		return nil, err
	}
	r := pl.ref()
	return &r, nil
}

// MergedPRs lists PRs from branch merged since a time.
func (p *Provider) MergedPRs(ctx context.Context, branch string, since time.Time) ([]deliver.PRRef, error) {
	q := url.Values{"head": {p.owner + ":" + branch}, "state": {"closed"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"50"}}
	var pulls []pull
	if _, err := p.do(ctx, http.MethodGet, p.repoPath("/pulls?%s", q.Encode()), nil, &pulls, ""); err != nil {
		return nil, err
	}
	var out []deliver.PRRef
	for _, pl := range pulls {
		if pl.MergedAt != nil && pl.MergedAt.After(since) {
			out = append(out, pl.ref())
		}
	}
	return out, nil
}

func (p *Provider) branchSHA(ctx context.Context, branch string) (string, error) {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if _, err := p.do(ctx, http.MethodGet, p.repoPath("/git/ref/heads/%s", escapePath(branch)), nil, &ref, ""); err != nil {
		return "", err
	}
	return ref.Object.SHA, nil
}

// commitOnto creates a commit with files on top of parent (or an orphan
// commit when parent is empty) and returns its sha and whether it changed
// the tree.
func (p *Provider) commitOnto(ctx context.Context, parent string, files []emit.File, message string) (string, bool, error) {
	baseTree := ""
	if parent != "" {
		var c struct {
			Tree struct {
				SHA string `json:"sha"`
			} `json:"tree"`
		}
		if _, err := p.do(ctx, http.MethodGet, p.repoPath("/git/commits/%s", parent), nil, &c, ""); err != nil {
			return "", false, err
		}
		baseTree = c.Tree.SHA
	}
	type entry struct {
		Path    string `json:"path"`
		Mode    string `json:"mode"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	req := map[string]any{}
	var entries []entry
	for _, f := range files {
		entries = append(entries, entry{Path: strings.TrimPrefix(f.Path, "/"), Mode: "100644", Type: "blob", Content: string(f.Content)})
	}
	req["tree"] = entries
	if baseTree != "" {
		req["base_tree"] = baseTree
	}
	var tree struct {
		SHA string `json:"sha"`
	}
	if _, err := p.do(ctx, http.MethodPost, p.repoPath("/git/trees"), req, &tree, ""); err != nil {
		return "", false, err
	}
	if tree.SHA == baseTree {
		return parent, false, nil
	}
	parents := []string{}
	if parent != "" {
		parents = []string{parent}
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if _, err := p.do(ctx, http.MethodPost, p.repoPath("/git/commits"), map[string]any{"message": message, "tree": tree.SHA, "parents": parents}, &commit, ""); err != nil {
		return "", false, err
	}
	return commit.SHA, true, nil
}

func (p *Provider) setBranch(ctx context.Context, branch, sha string) error {
	_, err := p.do(ctx, http.MethodPatch, p.repoPath("/git/refs/heads/%s", escapePath(branch)), map[string]any{"sha": sha, "force": true}, nil, "")
	if isStatus(err, http.StatusNotFound, http.StatusUnprocessableEntity) {
		_, err = p.do(ctx, http.MethodPost, p.repoPath("/git/refs"), map[string]any{"ref": "refs/heads/" + branch, "sha": sha}, nil, "")
	}
	return err
}

// UpsertPR resets branch to base plus one commit, then creates or updates the PR.
func (p *Provider) UpsertPR(ctx context.Context, spec deliver.PRSpec) (deliver.PRRef, bool, error) {
	base := spec.Base
	if base == "" {
		base = p.base
	}
	baseSHA, err := p.branchSHA(ctx, base)
	if err != nil {
		return deliver.PRRef{}, false, fmt.Errorf("reading base branch %s: %w", base, err)
	}
	sha, changed, err := p.commitOnto(ctx, baseSHA, spec.Files, spec.Message)
	if err != nil {
		return deliver.PRRef{}, false, err
	}
	existing, err := p.FindOpenPR(ctx, spec.Branch)
	if err != nil {
		return deliver.PRRef{}, false, err
	}
	if !changed && existing == nil {
		return deliver.PRRef{}, false, deliver.ErrNoChanges
	}
	if err := p.setBranch(ctx, spec.Branch, sha); err != nil {
		return deliver.PRRef{}, false, fmt.Errorf("updating branch %s: %w", spec.Branch, err)
	}
	var pl pull
	created := false
	if existing != nil {
		if _, err := p.do(ctx, http.MethodPatch, p.repoPath("/pulls/%d", existing.Number), map[string]any{"title": spec.Title, "body": spec.Body}, &pl, ""); err != nil {
			return deliver.PRRef{}, false, err
		}
	} else {
		in := map[string]any{"title": spec.Title, "head": spec.Branch, "base": base, "body": spec.Body, "maintainer_can_modify": true}
		if _, err := p.do(ctx, http.MethodPost, p.repoPath("/pulls"), in, &pl, ""); err != nil {
			return deliver.PRRef{}, false, err
		}
		created = true
	}
	if len(spec.Labels) > 0 {
		_, _ = p.do(ctx, http.MethodPost, p.repoPath("/issues/%d/labels", pl.Number), map[string]any{"labels": spec.Labels}, nil, "")
	}
	return pl.ref(), created, nil
}

// Comment posts a PR comment.
func (p *Provider) Comment(ctx context.Context, pr deliver.PRRef, body string) error {
	_, err := p.do(ctx, http.MethodPost, p.repoPath("/issues/%d/comments", pr.Number), map[string]any{"body": body}, nil, "")
	return err
}

// OpenRevert uses the GraphQL revertPullRequest mutation, which creates a
// revert branch and PR on GitHub's side.
func (p *Provider) OpenRevert(ctx context.Context, pr deliver.PRRef, title, body string) (deliver.PRRef, error) {
	if pr.NodeID == "" {
		full, err := p.GetPR(ctx, pr.Number)
		if err != nil {
			return deliver.PRRef{}, err
		}
		pr = *full
	}
	if pr.State != "merged" {
		return deliver.PRRef{}, fmt.Errorf("PR #%d is not merged", pr.Number)
	}
	q := `mutation($id: ID!, $title: String, $body: String) {
  revertPullRequest(input: {pullRequestId: $id, title: $title, body: $body}) {
    revertPullRequest { number url }
  }
}`
	var out struct {
		Data struct {
			RevertPullRequest struct {
				RevertPullRequest struct {
					Number int    `json:"number"`
					URL    string `json:"url"`
				} `json:"revertPullRequest"`
			} `json:"revertPullRequest"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	in := map[string]any{"query": q, "variables": map[string]any{"id": pr.NodeID, "title": title, "body": body}}
	if _, err := p.do(ctx, http.MethodPost, p.graphqlURL(), in, &out, ""); err != nil {
		return deliver.PRRef{}, err
	}
	if len(out.Errors) > 0 {
		return deliver.PRRef{}, fmt.Errorf("github: revert: %s", out.Errors[0].Message)
	}
	r := out.Data.RevertPullRequest.RevertPullRequest
	return deliver.PRRef{Number: r.Number, URL: r.URL, State: "open"}, nil
}

func (p *Provider) graphqlURL() string {
	if strings.HasSuffix(p.api, "/api/v3") {
		return strings.TrimSuffix(p.api, "/v3") + "/graphql"
	}
	return p.api + "/graphql"
}

// CommitFiles commits files to branch; a missing branch is created as an orphan.
func (p *Provider) CommitFiles(ctx context.Context, branch string, files []emit.File, message string) error {
	parent, err := p.branchSHA(ctx, branch)
	if isStatus(err, http.StatusNotFound) {
		parent, err = "", nil
	}
	if err != nil {
		return err
	}
	sha, changed, err := p.commitOnto(ctx, parent, files, message)
	if err != nil || !changed {
		return err
	}
	return p.setBranch(ctx, branch, sha)
}

// authToken returns a static token or a cached GitHub App installation token.
func (p *Provider) authToken(ctx context.Context) (string, error) {
	if !p.auth.UsesApp() {
		tok, err := p.auth.Token()
		if err != nil {
			return "", err
		}
		if tok == "" {
			return "", errors.New("github: no credentials: set output.repo.auth.tokenEnv/tokenFile or GitHub App fields")
		}
		return tok, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" && time.Until(p.tokenExp) > 2*time.Minute {
		return p.token, nil
	}
	appID, instID, key, err := p.auth.AppCredentials()
	if err != nil {
		return "", err
	}
	jwt, err := appJWT(appID, key, time.Now())
	if err != nil {
		return "", err
	}
	call := func(method, path string, v any) error {
		req, err := http.NewRequestWithContext(ctx, method, p.api+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "weir/"+version.Version)
		resp, err := p.http.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 300 {
			return &apiError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
		}
		return json.Unmarshal(data, v)
	}
	if instID == "" {
		var inst struct {
			ID int64 `json:"id"`
		}
		if err := call(http.MethodGet, p.repoPath("/installation"), &inst); err != nil {
			return "", fmt.Errorf("github app: finding installation: %w", err)
		}
		instID = fmt.Sprint(inst.ID)
	}
	var tok struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := call(http.MethodPost, "/app/installations/"+url.PathEscape(instID)+"/access_tokens", &tok); err != nil {
		return "", fmt.Errorf("github app: installation token: %w", err)
	}
	p.token, p.tokenExp = tok.Token, tok.ExpiresAt
	return p.token, nil
}

// appJWT signs a GitHub App JWT (RS256).
func appJWT(appID string, keyPEM []byte, now time.Time) (string, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return "", errors.New("github app: private key is not PEM")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if k8, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k8.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("github app: private key is not RSA")
		}
		key = rk
	} else {
		return "", fmt.Errorf("github app: parsing private key: %w", err)
	}
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": appID})
	signing := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}
