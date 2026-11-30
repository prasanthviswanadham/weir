package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/state/filestore"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

// fakeBackend serves a small but realistic inventory.
func fakeBackend(t *testing.T) *httptest.Server {
	t.Helper()
	series := map[string][]map[string]string{}
	add := func(name string, ls map[string]string) {
		m := map[string]string{"__name__": name}
		for k, v := range ls {
			m[k] = v
		}
		series[name] = append(series[name], m)
	}
	for r := 0; r < 4; r++ {
		for ua := 0; ua < 25; ua++ {
			for p := 0; p < 2; p++ {
				add("http_requests_total", map[string]string{"job": "api", "route": fmt.Sprintf("/r%d", r), "user_agent": fmt.Sprintf("ua%d", ua), "pod": fmt.Sprintf("api-%d", p), "namespace": "shop"})
			}
		}
	}
	for le := 0; le < 10; le++ {
		for p := 0; p < 3; p++ {
			add("grpc_debug_latency_seconds_bucket", map[string]string{"job": "api", "le": fmt.Sprint(le), "pod": fmt.Sprintf("api-%d", p), "namespace": "shop"})
		}
	}
	for p := 0; p < 3; p++ {
		add("grpc_debug_latency_seconds_sum", map[string]string{"job": "api", "pod": fmt.Sprintf("api-%d", p), "namespace": "shop"})
		add("grpc_debug_latency_seconds_count", map[string]string{"job": "api", "pod": fmt.Sprintf("api-%d", p), "namespace": "shop"})
	}
	for c := 0; c < 3; c++ {
		add("payment_errors_total", map[string]string{"job": "pay", "code": fmt.Sprint(c), "namespace": "pay"})
	}
	for k := 0; k < 50; k++ {
		add("cache_hits_total", map[string]string{"job": "api", "key": fmt.Sprintf("k%d", k), "namespace": "shop"})
	}
	add("new_metric", map[string]string{"job": "api", "namespace": "shop"})
	add("new_metric", map[string]string{"job": "api", "namespace": "shop2"})

	names := []string{}
	for n := range series {
		names = append(names, n)
	}
	ok := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/label/__name__/values", func(w http.ResponseWriter, r *http.Request) { ok(w, names) })
	mux.HandleFunc("/api/v1/status/tsdb", func(w http.ResponseWriter, r *http.Request) {
		var out []map[string]any
		for n, s := range series {
			out = append(out, map[string]any{"name": n, "value": len(s)})
		}
		ok(w, map[string]any{"seriesCountByMetricName": out})
	})
	mux.HandleFunc("/api/v1/metadata", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]any{"grpc_debug_latency_seconds": []map[string]string{{"type": "histogram", "unit": "seconds"}}})
	})
	mux.HandleFunc("/api/v1/targets", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	mux.HandleFunc("/api/v1/query", func(w http.ResponseWriter, r *http.Request) {
		var res []map[string]any
		for n := range series {
			if n != "new_metric" {
				res = append(res, map[string]any{"metric": map[string]string{"__name__": n}, "value": []any{1, "1"}})
			}
		}
		ok(w, map[string]any{"resultType": "vector", "result": res})
	})
	mux.HandleFunc("/api/v1/series", func(w http.ResponseWriter, r *http.Request) {
		var out []map[string]string
		for _, m := range r.URL.Query()["match[]"] {
			out = append(out, series[strings.TrimSuffix(strings.TrimPrefix(m, `{__name__="`), `"}`)]...)
		}
		ok(w, out)
	})
	return httptest.NewServer(mux)
}

func setup(t *testing.T, extra string) (*Engine, string) {
	t.Helper()
	srv := fakeBackend(t)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	write := func(p, s string) {
		full := filepath.Join(dir, p)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("dashboards/api.json", `{"uid":"api","title":"API","panels":[
	  {"title":"RPS","targets":[{"expr":"sum by (route) (rate(http_requests_total[5m]))"}]},
	  {"title":"Cache","targets":[{"expr":"count(cache_hits_total)"}]},
	  {"title":"Per pod","targets":[{"expr":"sum by (route, pod) (rate(http_requests_total[5m]))"}]}
	]}`)
	write("rules/alerts.yaml", "groups:\n- name: pay\n  rules:\n  - alert: PaymentErrors\n    expr: sum(rate(payment_errors_total[5m])) > 0\n")
	write("repo/.keep", "")
	write("repo/values.yaml", "kubeApiServer:\n  serviceMonitor:\n    metricRelabelings:\n      - { action: drop, regex: chart_default, sourceLabels: [__name__] }\n      # weir:begin kubeApiServer.serviceMonitor.metricRelabelings\n      # weir:end\n")
	output := "output: { emitter: otelcol, repo: { local: repo } }"
	if strings.Contains(extra, "output:") {
		output = ""
	}
	cfgYAML := fmt.Sprintf(`
mode: plan
sources:
  - { type: prometheus, url: %q, required: true }
  - { type: grafana, paths: ["dashboards/*.json"] }
  - { type: rulefiles, paths: ["rules/*.yaml"] }
pricing: { perSeriesMonth: 1 }
%s
state: { path: state.json }
%s`, srv.URL, output, extra)
	write("weir.yaml", cfgYAML)
	cfg, err := config.Load(filepath.Join(dir, "weir.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	e := New(cfg, filestore.New(filepath.Join(dir, "state.json")), slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.Now = func() time.Time { return time.Date(2026, 11, 27, 6, 0, 0, 0, time.UTC) }
	return e, dir
}

func findings(p *Plan) map[string]*model.Finding {
	out := map[string]*model.Finding{}
	for _, f := range p.Findings {
		k := f.Metric + "|" + string(f.Action.Kind)
		if len(f.Action.Remove) > 0 {
			k += "|" + strings.Join(f.Action.Remove, ",")
		}
		out[k] = f
	}
	return out
}

func TestPipeline(t *testing.T) {
	e, _ := setup(t, "limits: { maxSeriesPercentPerPR: 100 }\n")
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)
	col, err := e.Collect(ctx, st, Both)
	if err != nil {
		t.Fatal(err)
	}
	if !col.Coverage.Complete() {
		t.Fatalf("coverage incomplete: %+v", col.Coverage)
	}
	p := e.Analyze(col, st)
	fs := findings(p)

	drop := fs["grpc_debug_latency_seconds|drop"]
	if drop == nil || !drop.Proposed || drop.Series != 36 || len(drop.SeriesNames) != 3 {
		t.Fatalf("histogram family drop: %+v", drop)
	}
	agg := fs["http_requests_total|aggregate|user_agent"]
	if agg == nil || !agg.Proposed || agg.SeriesAfter != 8 || agg.Risk != model.RiskMedium {
		t.Fatalf("aggregate user_agent: %+v", agg)
	}
	if f := fs["http_requests_total|aggregate|pod"]; f != nil {
		t.Fatalf("pod is used by a dashboard and must not be removed: %+v", f)
	}
	cache := fs["cache_hits_total|aggregate|key"]
	if cache == nil || !cache.Blocked() || cache.BlockedBy[0].Guardrail != "invariance" {
		t.Fatalf("count() query must block aggregation of key: %+v", cache)
	}
	if pay := fs["payment_errors_total|none"]; pay == nil || pay.Class != model.ClassProtected {
		t.Fatalf("alerted metric must be protected: %+v", pay)
	}
	if nm := fs["new_metric|none"]; nm == nil || nm.Class != model.ClassTooNew || nm.Proposed {
		t.Fatalf("new metric must be too new to judge: %+v", nm)
	}

	if err := e.Render(ctx, p); err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 1 {
		t.Fatalf("files: %+v", p.Files)
	}
	out := string(p.Files[0].Content)
	for _, want := range []string{
		`name == "grpc_debug_latency_seconds" or name == "grpc.debug.latency"`,
		`aggregate_on_attributes("sum", ["job", "namespace", "pod", "route"]) where name == "http_requests_total"`,
		drop.ID, agg.ID,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered config missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "user_agent\"") {
		t.Errorf("user_agent must not be kept:\n%s", out)
	}
	if !strings.Contains(p.Diff, "+++ b/weir/otelcol-processors.yaml") {
		t.Errorf("diff: %s", p.Diff)
	}
}

func TestSizeCap(t *testing.T) {
	e, _ := setup(t, "limits: { maxSeriesPercentPerPR: 20 }\n")
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)
	col, err := e.Collect(ctx, st, Both)
	if err != nil {
		t.Fatal(err)
	}
	p := e.Analyze(col, st)
	fs := findings(p)
	// 291 series total, 20% = 58: the 36-series drop fits, the 192-series aggregation does not.
	if !fs["grpc_debug_latency_seconds|drop"].Proposed {
		t.Fatal("drop should fit the cap")
	}
	agg := fs["http_requests_total|aggregate|user_agent"]
	if agg.Proposed || !agg.Deferred {
		t.Fatalf("aggregation should be deferred by the size cap: %+v", agg)
	}
}

func TestFailClosedRequiredSource(t *testing.T) {
	e, _ := setup(t, "")
	e.Cfg.Sources[0].Required = true
	// Point the required source at a dead backend.
	spec := e.Cfg.Sources[0]
	_ = spec
	e.Cfg.Sources = append(e.Cfg.Sources[:0:0], e.Cfg.Sources...)
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)
	srvDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	srvDown.Close()
	doc := fmt.Sprintf("type: prometheus\nurl: %s\nrequired: true\n", srvDown.URL)
	var s = e.Cfg.Sources
	ns, err := newSpec(doc)
	if err != nil {
		t.Fatal(err)
	}
	s[0] = ns
	col, err := e.Collect(ctx, st, Both)
	if err != nil {
		t.Fatal(err)
	}
	if col.Coverage.Complete() {
		t.Fatal("coverage must be incomplete when a required source fails")
	}
}

func newSpec(doc string) (sourceSpec, error) { return source.NewSpec(doc) }

type sourceSpec = source.Spec

// Metrics scraped by kube-prometheus-stack go into its values file, others
// follow output.routes, and what an emitter cannot express is report-only.
func TestKPSValuesWithRoutes(t *testing.T) {
	e, _ := setup(t, `limits: { maxSeriesPercentPerPR: 100 }
output:
  emitter: kps-values
  repo: { local: repo }
  options:
    valuesFile: values.yaml
    jobs: { api: kubeApiServer.serviceMonitor.metricRelabelings }
  routes:
    - emitter: otelcol
      match: { job: pay }
`)
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)
	col, err := e.Collect(ctx, st, Both)
	if err != nil {
		t.Fatal(err)
	}
	p := e.Analyze(col, st)
	fs := findings(p)
	drop := fs["grpc_debug_latency_seconds|drop"]
	if drop == nil || !drop.Proposed || drop.Emitter != "kps-values" || drop.Placement != model.PlacePrometheus {
		t.Fatalf("drop: %+v", drop)
	}
	agg := fs["http_requests_total|aggregate|user_agent"]
	if agg == nil || agg.Proposed || agg.Placement != model.PlaceReportOnly {
		t.Fatalf("kps-values cannot aggregate; want report-only: %+v", agg)
	}
	if pay := fs["payment_errors_total|none"]; pay == nil || pay.Emitter != "otelcol" {
		t.Fatalf("pay metric should route to otelcol: %+v", pay)
	}
	if err := e.Render(ctx, p); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, f := range p.Files {
		paths[f.Path] = string(f.Content)
	}
	if len(paths) != 3 {
		t.Fatalf("want kps snippet, values.yaml and otelcol file; got %v", p.Files)
	}
	v := paths["values.yaml"]
	if !strings.Contains(v, "regex: chart_default") || !strings.Contains(v, drop.ID) ||
		!strings.Contains(v, "regex: 'grpc_debug_latency_seconds_bucket|grpc_debug_latency_seconds_count|grpc_debug_latency_seconds_sum'") {
		t.Errorf("values.yaml:\n%s", v)
	}
	if o := paths["weir/otelcol-processors.yaml"]; strings.Contains(o, drop.ID) {
		t.Errorf("kps drop leaked into the collector config:\n%s", o)
	}
	if !strings.Contains(p.Diff, "+++ b/values.yaml") {
		t.Errorf("diff: %s", p.Diff)
	}
}

func TestPreviewDeferredFinding(t *testing.T) {
	e, _ := setup(t, "limits: { maxSeriesPercentPerPR: 20 }\n")
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)
	col, err := e.Collect(ctx, st, Both)
	if err != nil {
		t.Fatal(err)
	}
	p := e.Analyze(col, st)
	if err := e.Render(ctx, p); err != nil {
		t.Fatal(err)
	}
	if len(p.FileDiffs) != 1 || p.FileDiffs[0].Emitter != "otelcol" {
		t.Fatalf("file diffs: %+v", p.FileDiffs)
	}
	fs := findings(p)
	agg := fs["http_requests_total|aggregate|user_agent"]
	drop := fs["grpc_debug_latency_seconds|drop"]
	ds, err := e.Preview(ctx, p, agg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || !strings.Contains(ds[0].Diff, agg.ID) || addedLineWith(ds[0].Diff, drop.ID) {
		t.Fatalf("preview should show only the deferred aggregation:\n%+v", ds)
	}
	if agg.Proposed {
		t.Fatal("preview must not change the plan")
	}
	if _, err := e.Preview(ctx, p, fs["cache_hits_total|aggregate|key"].ID); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("blocked finding has no preview: %v", err)
	}
}

func addedLineWith(d, s string) bool {
	for _, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") && strings.Contains(l, s) {
			return true
		}
	}
	return false
}
