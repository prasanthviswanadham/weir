// Package querylog reads ad-hoc query executions (FR-4) from the
// Prometheus query log, either from the file ("querylog") or from a log
// backend that already collects it ("querylog-loki"). Rule evaluations in
// the log are skipped: rules are read directly by the rules sources.
package querylog

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prasanthviswanadham/weir/internal/httpx"
	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() {
	source.Register("querylog", newFile)
	source.Register("querylog-loki", newLoki)
}

// entry is one line of the Prometheus query log. Mimir/Thanos/proxies
// can be mapped with UserField.
type entry struct {
	Params struct {
		Query string `json:"query"`
	} `json:"params"`
	TS          string          `json:"ts"`
	RuleGroup   json.RawMessage `json:"ruleGroup"`
	HTTPRequest map[string]any  `json:"httpRequest"`
}

// Common options shared by both query-log sources.
type Common struct {
	// UserField is a dotted path into the log line holding a user identity
	// (for example "httpRequest.headers.X-Grafana-User"). Hashed before use.
	UserField string `yaml:"userField"`
	// IncludeRuleEvaluations counts rule evaluations as executions.
	IncludeRuleEvaluations bool `yaml:"includeRuleEvaluations"`
}

// FileOptions configure the querylog source.
type FileOptions struct {
	Common `yaml:",inline"`
	Path   string `yaml:"path"`
}

type fileSrc struct {
	name string
	opts FileOptions
}

func newFile(spec source.Spec, env source.Env) (source.Source, error) {
	var o FileOptions
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if o.Path == "" {
		return nil, fmt.Errorf("source %s: path is required", spec.Name)
	}
	if !strings.HasPrefix(o.Path, "/") && env.BaseDir != "" {
		o.Path = env.BaseDir + "/" + o.Path
	}
	return &fileSrc{name: spec.Name, opts: o}, nil
}

func (f *fileSrc) Name() string        { return f.name }
func (f *fileSrc) Type() string        { return "querylog" }
func (f *fileSrc) Phase() source.Phase { return source.PhaseIncremental }

func (f *fileSrc) Collect(ctx context.Context, req source.Request) (*source.Batch, error) {
	fh, err := os.Open(f.opts.Path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	since := req.Since
	if since.IsZero() {
		since = req.Now.Add(-req.Window)
	}
	b := &source.Batch{}
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	bad := 0
	for sc.Scan() {
		ev, ok, err := parseLine(sc.Bytes(), f.opts.Common)
		if err != nil {
			bad++
			continue
		}
		if ok && ev.Time.After(since) && !ev.Time.After(req.Now) {
			b.QueryEvents = append(b.QueryEvents, ev)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if bad > 0 {
		b.Warn("%s: skipped %d unparseable lines", f.name, bad)
	}
	b.Count(model.KindAdhoc, len(b.QueryEvents))
	return b, nil
}

// parseLine decodes one log line. ok is false for lines to skip.
func parseLine(line []byte, o Common) (model.QueryEvent, bool, error) {
	line = []byte(strings.TrimSpace(string(line)))
	if len(line) == 0 {
		return model.QueryEvent{}, false, nil
	}
	var e entry
	if err := json.Unmarshal(line, &e); err != nil {
		return model.QueryEvent{}, false, err
	}
	if e.Params.Query == "" {
		return model.QueryEvent{}, false, nil
	}
	if len(e.RuleGroup) > 0 && string(e.RuleGroup) != "null" && !o.IncludeRuleEvaluations {
		return model.QueryEvent{}, false, nil
	}
	ts, err := time.Parse(time.RFC3339Nano, e.TS)
	if err != nil {
		return model.QueryEvent{}, false, err
	}
	ev := model.QueryEvent{Query: e.Params.Query, Time: ts}
	if o.UserField != "" {
		var raw map[string]any
		_ = json.Unmarshal(line, &raw)
		if u := lookup(raw, o.UserField); u != "" {
			ev.UserHash = HashUser(u)
		}
	}
	return ev, true, nil
}

// HashUser hashes a user identity so state never stores it in clear.
func HashUser(u string) string {
	sum := sha256.Sum256([]byte("weir-user:" + u))
	return hex.EncodeToString(sum[:8])
}

func lookup(m map[string]any, path string) string {
	cur := any(m)
	for _, p := range strings.Split(path, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = mm[p]
	}
	switch x := cur.(type) {
	case string:
		return x
	case []any:
		if len(x) > 0 {
			s, _ := x[0].(string)
			return s
		}
	}
	return ""
}

// LokiOptions configure the querylog-loki source.
type LokiOptions struct {
	Common `yaml:",inline"`
	URL    string          `yaml:"url"`
	Auth   secret.HTTPAuth `yaml:"auth"`
	// Selector selects the Prometheus query-log lines, for example
	// '{container="prometheus"} |= "params"'.
	Selector string `yaml:"selector"`
	// PageSize is the number of lines per request (default 5000).
	PageSize int    `yaml:"pageSize"`
	Timeout  string `yaml:"timeout"`
}

type lokiSrc struct {
	name   string
	opts   LokiOptions
	client *httpx.Client
}

func newLoki(spec source.Spec, env source.Env) (source.Source, error) {
	var o LokiOptions
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if o.URL == "" || o.Selector == "" {
		return nil, fmt.Errorf("source %s: url and selector are required", spec.Name)
	}
	if o.PageSize <= 0 {
		o.PageSize = 5000
	}
	timeout := 120 * time.Second
	if o.Timeout != "" {
		if d, err := time.ParseDuration(o.Timeout); err == nil {
			timeout = d
		}
	}
	return &lokiSrc{name: spec.Name, opts: o, client: httpx.New(o.URL, o.Auth, timeout, 2)}, nil
}

func (l *lokiSrc) Name() string        { return l.name }
func (l *lokiSrc) Type() string        { return "querylog-loki" }
func (l *lokiSrc) Phase() source.Phase { return source.PhaseIncremental }

func (l *lokiSrc) Collect(ctx context.Context, req source.Request) (*source.Batch, error) {
	start := req.Since
	if start.IsZero() {
		start = req.Now.Add(-req.Window)
	}
	b := &source.Batch{}
	bad := 0
	for page := 0; page < 10000; page++ {
		q := url.Values{}
		q.Set("query", l.opts.Selector)
		q.Set("start", strconv.FormatInt(start.UnixNano()+1, 10))
		q.Set("end", strconv.FormatInt(req.Now.UnixNano(), 10))
		q.Set("limit", strconv.Itoa(l.opts.PageSize))
		q.Set("direction", "forward")
		var r struct {
			Status string `json:"status"`
			Data   struct {
				Result []struct {
					Values [][2]string `json:"values"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := l.client.GetJSON(ctx, "/loki/api/v1/query_range", q, &r); err != nil {
			return nil, err
		}
		n := 0
		last := start
		for _, st := range r.Data.Result {
			for _, v := range st.Values {
				n++
				ns, _ := strconv.ParseInt(v[0], 10, 64)
				if t := time.Unix(0, ns); t.After(last) {
					last = t
				}
				ev, ok, err := parseLine([]byte(v[1]), l.opts.Common)
				if err != nil {
					bad++
					continue
				}
				if ok {
					b.QueryEvents = append(b.QueryEvents, ev)
				}
			}
		}
		if n < l.opts.PageSize || !last.After(start) {
			break
		}
		start = last
	}
	if bad > 0 {
		b.Warn("%s: skipped %d unparseable lines", l.name, bad)
	}
	b.Count(model.KindAdhoc, len(b.QueryEvents))
	return b, nil
}
