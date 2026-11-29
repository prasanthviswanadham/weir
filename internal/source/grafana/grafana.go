// Package grafana reads metric references from Grafana dashboards
// (API, JSON files, grafana-operator manifests) including template
// variables (FR-2), and from Grafana-managed alert rules (FR-3).
package grafana

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prasanthviswanadham/weir/internal/httpx"
	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("grafana", New) }

// Options are the plug-in specific fields.
type Options struct {
	// URL of the Grafana API. Optional when Paths is set.
	URL     string          `yaml:"url"`
	Auth    secret.HTTPAuth `yaml:"auth"`
	OrgID   int             `yaml:"orgId"`
	Timeout string          `yaml:"timeout"`
	// Paths are dashboard JSON files or grafana-operator manifests (globs).
	Paths []string `yaml:"paths"`
	// Dashboards / Alerts toggle what is read from the API (default true).
	Dashboards *bool `yaml:"dashboards"`
	Alerts     *bool `yaml:"alerts"`
	// SkipDatasourceTypes skips targets of these datasource types
	// (default: loki, tempo, elasticsearch, ...). Unknown types are kept.
	SkipDatasourceTypes []string `yaml:"skipDatasourceTypes"`
}

// Source implements source.Source.
type Source struct {
	name    string
	opts    Options
	client  *httpx.Client
	baseDir string
	skip    map[string]bool
}

var defaultSkip = []string{"loki", "tempo", "elasticsearch", "jaeger", "zipkin", "cloudwatch", "influxdb", "mysql", "postgres", "grafana-pyroscope-datasource", "__expr__"}

// New is the factory.
func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if o.URL == "" && len(o.Paths) == 0 {
		return nil, fmt.Errorf("source %s: set url or paths", spec.Name)
	}
	timeout := 60 * time.Second
	if o.Timeout != "" {
		d, err := time.ParseDuration(o.Timeout)
		if err != nil {
			return nil, fmt.Errorf("source %s: timeout: %w", spec.Name, err)
		}
		timeout = d
	}
	s := &Source{name: spec.Name, opts: o, baseDir: env.BaseDir, skip: map[string]bool{}}
	if o.URL != "" {
		if o.OrgID > 0 {
			if o.Auth.Headers == nil {
				o.Auth.Headers = map[string]string{}
			}
			o.Auth.Headers["X-Grafana-Org-Id"] = strconv.Itoa(o.OrgID)
		}
		s.client = httpx.New(o.URL, o.Auth, timeout, 4)
		if env.HTTP != nil {
			s.client.HTTP.Transport = env.HTTP.Transport
		}
	}
	skip := o.SkipDatasourceTypes
	if skip == nil {
		skip = defaultSkip
	}
	for _, t := range skip {
		s.skip[t] = true
	}
	return s, nil
}

func (s *Source) Name() string        { return s.name }
func (s *Source) Type() string        { return "grafana" }
func (s *Source) Phase() source.Phase { return source.PhaseSnapshot }

// Collect reads dashboards and alerts.
func (s *Source) Collect(ctx context.Context, _ source.Request) (*source.Batch, error) {
	b := &source.Batch{}
	if len(s.opts.Paths) > 0 {
		files, err := common.ExpandPaths(s.baseDir, s.opts.Paths)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if err := s.readFile(f, b); err != nil {
				b.Warn("%s: %s: %v", s.name, f, err)
			}
		}
	}
	if s.client != nil {
		if s.opts.Dashboards == nil || *s.opts.Dashboards {
			if err := s.readAPIDashboards(ctx, b); err != nil {
				return nil, fmt.Errorf("dashboards: %w", err)
			}
		}
		if s.opts.Alerts == nil || *s.opts.Alerts {
			if err := s.readAlerts(ctx, b); err != nil {
				return nil, fmt.Errorf("alert rules: %w", err)
			}
		}
	}
	return b, nil
}

func (s *Source) readFile(path string, b *source.Batch) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var docs []map[string]any
	if strings.HasSuffix(path, ".json") {
		var d map[string]any
		if err := json.Unmarshal(data, &d); err != nil {
			return err
		}
		docs = []map[string]any{d}
	} else {
		docs, err = common.YAMLDocs(data)
		if err != nil {
			return err
		}
	}
	rel, _ := filepath.Rel(s.baseDir, path)
	if rel == "" || strings.HasPrefix(rel, "..") {
		rel = path
	}
	for _, d := range docs {
		dashes, err := s.fileDashboards(d, rel, b)
		if err != nil {
			return err
		}
		for _, fd := range dashes {
			s.dashboard(fd.dash, fd.origin, "", b, nil)
		}
	}
	return nil
}

type fileDashboard struct {
	dash   map[string]any
	origin string
}

// fileDashboards finds the dashboards in one file document: a dashboard (or
// its export wrapper), a grafana-operator GrafanaDashboard, a ConfigMap of
// the kind the Grafana sidecar loads, or a `kubectl get -o yaml` List of those.
func (s *Source) fileDashboards(d map[string]any, origin string, b *source.Batch) ([]fileDashboard, error) {
	kind := common.Str(d, "kind")
	switch {
	case strings.HasSuffix(kind, "List"):
		var out []fileDashboard
		for _, it := range common.Slice(d, "items") {
			if im, ok := it.(map[string]any); ok {
				more, err := s.fileDashboards(im, origin, b)
				if err != nil {
					return nil, err
				}
				out = append(out, more...)
			}
		}
		return out, nil
	case kind == "ConfigMap":
		ns, name := common.Meta(d)
		data := common.Map(d, "data")
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var out []fileDashboard
		for _, k := range keys {
			raw, ok := data[k].(string)
			if !ok || !strings.HasPrefix(strings.TrimSpace(raw), "{") {
				continue
			}
			var inner map[string]any
			if err := json.Unmarshal([]byte(raw), &inner); err != nil {
				b.Warn("%s: %s: ConfigMap %s/%s key %s: %v", s.name, origin, ns, name, k, err)
				continue
			}
			if dash := asDashboard(inner); dash != nil {
				out = append(out, fileDashboard{dash, ns + "/" + name + "/" + k})
			}
		}
		return out, nil
	case kind == "GrafanaDashboard":
		// grafana-operator: spec.json (string) or spec.dashboard.
		spec := common.Map(d, "spec")
		var dash map[string]any
		if js := common.Str(spec, "json"); js != "" {
			if err := json.Unmarshal([]byte(js), &dash); err != nil {
				return nil, fmt.Errorf("spec.json: %w", err)
			}
		} else if m := common.Map(spec, "dashboard"); m != nil {
			dash = m
		} else {
			b.Warn("%s: %s: GrafanaDashboard without inline json (url/configMapRef are not followed)", s.name, origin)
			return nil, nil
		}
		if dash = asDashboard(dash); dash != nil {
			return []fileDashboard{{dash, origin}}, nil
		}
		return nil, nil
	}
	if dash := asDashboard(d); dash != nil {
		return []fileDashboard{{dash, origin}}, nil
	}
	return nil, nil
}

// asDashboard unwraps the export format ({"dashboard": {...}}) and returns
// nil for anything that is not a dashboard.
func asDashboard(d map[string]any) map[string]any {
	if inner := common.Map(d, "dashboard"); inner != nil && d["panels"] == nil {
		d = inner
	}
	if d["panels"] == nil && d["rows"] == nil && d["templating"] == nil {
		return nil
	}
	return d
}

type searchHit struct {
	UID   string `json:"uid"`
	Title string `json:"title"`
	URL   string `json:"url"`
	Type  string `json:"type"`
}

func (s *Source) readAPIDashboards(ctx context.Context, b *source.Batch) error {
	libCache := map[string]map[string]any{}
	for page := 1; ; page++ {
		q := url.Values{}
		q.Set("type", "dash-db")
		q.Set("limit", "1000")
		q.Set("page", strconv.Itoa(page))
		var hits []searchHit
		if err := s.client.GetJSON(ctx, "/api/search", q, &hits); err != nil {
			return err
		}
		for _, h := range hits {
			var resp struct {
				Dashboard map[string]any `json:"dashboard"`
				Meta      struct {
					URL string `json:"url"`
				} `json:"meta"`
			}
			if err := s.client.GetJSON(ctx, "/api/dashboards/uid/"+url.PathEscape(h.UID), nil, &resp); err != nil {
				b.Warn("%s: dashboard %s: %v", s.name, h.UID, err)
				continue
			}
			link := strings.TrimRight(s.opts.URL, "/") + resp.Meta.URL
			s.dashboard(resp.Dashboard, h.UID, link, b, func(uid string) map[string]any {
				if m, ok := libCache[uid]; ok {
					return m
				}
				var lib struct {
					Result struct {
						Model map[string]any `json:"model"`
					} `json:"result"`
				}
				if err := s.client.GetJSON(ctx, "/api/library-elements/"+url.PathEscape(uid), nil, &lib); err != nil {
					b.Warn("%s: library panel %s: %v", s.name, uid, err)
					libCache[uid] = nil
					return nil
				}
				libCache[uid] = lib.Result.Model
				return lib.Result.Model
			})
		}
		if len(hits) < 1000 {
			return nil
		}
	}
}

// dashboard extracts references from one dashboard model.
func (s *Source) dashboard(d map[string]any, id, link string, b *source.Batch, lib func(uid string) map[string]any) {
	title := common.Str(d, "title")
	if uid := common.Str(d, "uid"); uid != "" && link == "" {
		id = uid // file-based dashboards are identified by uid when present
	}
	ref := model.SourceRef{Kind: model.KindDashboard, Source: s.name, ID: id, Title: title, URL: link}
	b.Count(model.KindDashboard, 1)

	// Template variables.
	opts := promql.Options{VarNameRegex: map[string]string{}}
	varRef := ref
	varRef.Kind = model.KindVariable
	vars := common.Slice(common.Map(d, "templating"), "list")
	for _, v := range vars {
		// Custom and constant variables list their values, so a query that
		// uses one where a metric name goes can only read those names.
		if vm, ok := v.(map[string]any); ok {
			if re, ok := fixedVarNameRegex(vm); ok {
				opts.VarNameRegex[common.Str(vm, "name")] = re
			}
		}
	}
	for _, v := range vars {
		vm, ok := v.(map[string]any)
		if !ok || common.Str(vm, "type") != "query" {
			continue
		}
		if s.skipDatasource(vm["datasource"]) {
			continue
		}
		q := variableQueryString(vm["query"])
		if q == "" {
			q = common.Str(vm, "definition")
		}
		vq := common.ParseVariableQuery(varRef, q, common.Str(vm, "regex"), opts)
		if vq.NameRegex != "" {
			opts.VarNameRegex[common.Str(vm, "name")] = vq.NameRegex
		}
		b.References = append(b.References, vq.Refs...)
	}

	// Panels: walk everything so rows, nested panels and old "rows" schema work.
	var visit func(node any, panelDS any)
	visit = func(node any, panelDS any) {
		switch x := node.(type) {
		case map[string]any:
			ds := panelDS
			if v, ok := x["datasource"]; ok {
				ds = v
			}
			if lp := common.Map(x, "libraryPanel"); lp != nil && x["targets"] == nil && lib != nil {
				if m := lib(common.Str(lp, "uid")); m != nil {
					visit(m, ds)
				}
			}
			if targets, ok := x["targets"].([]any); ok {
				for _, t := range targets {
					tm, ok := t.(map[string]any)
					if !ok {
						continue
					}
					tds := ds
					if v, ok := tm["datasource"]; ok {
						tds = v
					}
					if s.skipDatasource(tds) {
						continue
					}
					expr := common.Str(tm, "expr")
					if expr == "" {
						expr = common.Str(tm, "query")
						if !looksLikePromQL(expr) {
							expr = ""
						}
					}
					b.References = append(b.References, common.FromQuery(ref, expr, opts)...)
				}
			}
			for k, c := range x {
				if k == "targets" || k == "templating" {
					continue
				}
				visit(c, ds)
			}
		case []any:
			for _, c := range x {
				visit(c, panelDS)
			}
		}
	}
	visit(d, nil)
}

func (s *Source) skipDatasource(ds any) bool {
	switch x := ds.(type) {
	case map[string]any:
		return s.skip[common.Str(x, "type")]
	case string:
		// Old dashboards name the datasource; "-- Grafana --" and expression
		// datasources never query Prometheus.
		return x == "-- Grafana --" || x == "__expr__"
	}
	return false
}

var metricNameRe = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// matchNothing is a name regex no metric can match.
const matchNothing = `[^\x00-\x{10FFFF}]`

// fixedVarNameRegex returns the metric names a custom or constant
// variable can stand for. Values that are not metric names (numbers,
// flags like the Tempo dashboards' 1/-1 switches) match nothing.
func fixedVarNameRegex(vm map[string]any) (string, bool) {
	var vals []string
	switch common.Str(vm, "type") {
	case "custom":
		for _, o := range common.Slice(vm, "options") {
			if om, ok := o.(map[string]any); ok {
				if v := fmt.Sprint(om["value"]); v != "$__all" {
					vals = append(vals, v)
				}
			}
		}
		if len(vals) == 0 {
			for _, part := range strings.Split(variableQueryString(vm["query"]), ",") {
				// "text : value" or "value".
				if i := strings.LastIndex(part, " : "); i >= 0 {
					part = part[i+3:]
				}
				if part = strings.TrimSpace(part); part != "" {
					vals = append(vals, part)
				}
			}
		}
	case "constant":
		vals = []string{strings.TrimSpace(variableQueryString(vm["query"]))}
	default:
		return "", false
	}
	if len(vals) == 0 {
		return "", false
	}
	var names []string
	for _, v := range vals {
		if metricNameRe.MatchString(v) {
			names = append(names, regexp.QuoteMeta(v))
		}
	}
	if len(names) == 0 {
		return matchNothing, true
	}
	sort.Strings(names)
	return strings.Join(names, "|"), true
}

func variableQueryString(q any) string {
	switch x := q.(type) {
	case string:
		return x
	case map[string]any:
		return common.Str(x, "query")
	}
	return ""
}

func looksLikePromQL(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && !strings.HasPrefix(s, "{") && !strings.Contains(strings.ToLower(s), "select ")
}

type alertRule struct {
	UID       string `json:"uid"`
	Title     string `json:"title"`
	RuleGroup string `json:"ruleGroup"`
	FolderUID string `json:"folderUID"`
	Data      []struct {
		RefID         string         `json:"refId"`
		DatasourceUID string         `json:"datasourceUid"`
		Model         map[string]any `json:"model"`
	} `json:"data"`
}

func (s *Source) readAlerts(ctx context.Context, b *source.Batch) error {
	var rules []alertRule
	if err := s.client.GetJSON(ctx, "/api/v1/provisioning/alert-rules", nil, &rules); err != nil {
		if httpx.IsNotFound(err) {
			return nil // Grafana without unified alerting
		}
		return err
	}
	for _, r := range rules {
		ref := model.SourceRef{
			Kind: model.KindAlert, Source: s.name, ID: r.FolderUID + "/" + r.RuleGroup + "/" + r.UID, Title: r.Title,
			URL: strings.TrimRight(s.opts.URL, "/") + "/alerting/grafana/" + r.UID + "/view",
		}
		b.Count(model.KindAlert, 1)
		for _, d := range r.Data {
			if d.DatasourceUID == "__expr__" || d.DatasourceUID == "-100" {
				continue
			}
			b.References = append(b.References, common.FromQuery(ref, common.Str(d.Model, "expr"), promql.Options{})...)
		}
	}
	return nil
}
