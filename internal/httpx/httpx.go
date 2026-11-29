// Package httpx is the shared HTTP client for read-only backend calls:
// auth from secret references, timeouts, a concurrency limit and a
// bounded response size.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/internal/version"
)

// MaxBody caps response bodies (64 MiB) so a misbehaving backend cannot
// exhaust memory.
const MaxBody = 64 << 20

// Client wraps http.Client with auth and limits.
type Client struct {
	BaseURL string
	Auth    secret.HTTPAuth
	HTTP    *http.Client
	sem     chan struct{}
}

// New returns a client. maxConcurrency <= 0 means 4.
func New(base string, auth secret.HTTPAuth, timeout time.Duration, maxConcurrency int) *Client {
	if maxConcurrency <= 0 {
		maxConcurrency = 4
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &Client{
		BaseURL: strings.TrimRight(base, "/"),
		Auth:    auth,
		HTTP:    &http.Client{Timeout: timeout},
		sem:     make(chan struct{}, maxConcurrency),
	}
}

// StatusError is returned for non-2xx responses.
type StatusError struct {
	Code int
	URL  string
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("GET %s: HTTP %d: %s", redact(e.URL), e.Code, e.Body)
}

// IsNotFound reports whether err is an HTTP 404.
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusNotFound
}

// Do sends a request with auth applied and returns the body.
func (c *Client) Do(ctx context.Context, method, path string, q url.Values, body io.Reader, contentType string) ([]byte, error) {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "weir/"+version.Version)
	if err := c.apply(req); err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, redact(u), err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := string(data)
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return nil, &StatusError{Code: resp.StatusCode, URL: u, Body: msg}
	}
	return data, nil
}

// GetJSON GETs path and decodes JSON into v.
func (c *Client) GetJSON(ctx context.Context, path string, q url.Values, v any) error {
	data, err := c.Do(ctx, http.MethodGet, path, q, nil, "")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decoding %s: %w", path, err)
	}
	return nil
}

// PostFormJSON POSTs a form (used for long PromQL queries) and decodes JSON.
func (c *Client) PostFormJSON(ctx context.Context, path string, form url.Values, v any) error {
	data, err := c.Do(ctx, http.MethodPost, path, nil, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decoding %s: %w", path, err)
	}
	return nil
}

func (c *Client) apply(req *http.Request) error {
	tok, err := c.Auth.Token()
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if c.Auth.Username != "" {
		pw, err := c.Auth.Password()
		if err != nil {
			return err
		}
		req.SetBasicAuth(c.Auth.Username, pw)
	}
	for k, v := range c.Auth.Headers {
		req.Header.Set(k, v)
	}
	for k, ref := range c.Auth.SecretHeaders {
		v, err := secret.Resolve(ref.Env, ref.File)
		if err != nil {
			return fmt.Errorf("header %s: %w", k, err)
		}
		req.Header.Set(k, v)
	}
	return nil
}

// redact strips credentials from URLs in errors.
func redact(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	p.User = nil
	return p.String()
}
