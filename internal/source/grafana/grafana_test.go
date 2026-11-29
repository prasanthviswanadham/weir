package grafana

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func refsByMetric(refs []model.Reference) map[string][]model.Reference {
	out := map[string][]model.Reference{}
	for _, r := range refs {
		k := r.Metric
		if k == "" {
			k = "re:" + r.NameRegex
		}
		if r.Unparsed {
			k = "unparsed"
		}
		out[k] = append(out[k], r)
	}
	return out
}

func TestDashboardFile(t *testing.T) {
	dir, _ := filepath.Abs("testdata")
	spec, _ := source.NewSpec("type: grafana\npaths: [\"*.json\"]\n")
	src, err := New(spec, source.Env{BaseDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if b.Coverage[model.KindDashboard] != 1 {
		t.Fatalf("coverage %+v", b.Coverage)
	}
	m := refsByMetric(b.References)

	rps := m["http_requests_total"]
	if len(rps) != 1 || rps[0].Labels.All || !rps[0].Labels.Uses("route") || !rps[0].Labels.Uses("namespace") || rps[0].Labels.Uses("pod") {
		t.Fatalf("rps ref wrong: %+v", rps)
	}
	if rps[0].Source.ID != "api-overview" || rps[0].Source.Title != "API overview" {
		t.Fatalf("ref source: %+v", rps[0].Source)
	}
	if v := m["kube_pod_info"]; len(v) != 1 || v[0].Source.Kind != model.KindVariable || !v[0].Labels.Uses("namespace") {
		t.Fatalf("variable ref wrong: %+v", v)
	}
	if v := m["re:http_server_.*"]; len(v) != 1 {
		t.Fatalf("dynamic metric var not resolved: %+v", m)
	}
	if v := m["unparsed"]; len(v) != 1 {
		t.Fatalf("broken query should yield one unparsed ref: %+v", v)
	}
	for k := range m {
		if k == "app" {
			t.Fatal("loki query must be skipped")
		}
	}
	if _, ok := m["http_request_duration_seconds_bucket"]; !ok {
		t.Fatal("latency ref missing")
	}
}

func TestAPIAndAlerts(t *testing.T) {
	raw, _ := os.ReadFile("testdata/api.json")
	var dash map[string]any
	_ = json.Unmarshal(raw, &dash)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/search", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]string{{"uid": "api-overview", "title": "API overview"}})
	})
	mux.HandleFunc("/api/dashboards/uid/api-overview", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"dashboard": dash, "meta": map[string]string{"url": "/d/api-overview/api"}})
	})
	mux.HandleFunc("/api/v1/provisioning/alert-rules", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"uid": "a1", "title": "High errors", "ruleGroup": "api", "folderUID": "f",
			"data": []map[string]any{
				{"refId": "A", "datasourceUid": "prom", "model": map[string]any{"expr": "sum(rate(errors_total[5m])) > 1"}},
				{"refId": "B", "datasourceUid": "__expr__", "model": map[string]any{"expression": "A"}},
			},
		}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	t.Setenv("GRAFANA_TOKEN", "s3cret")
	spec, _ := source.NewSpec("type: grafana\nurl: " + srv.URL + "\nauth: { tokenEnv: GRAFANA_TOKEN }\n")
	src, err := New(spec, source.Env{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	m := refsByMetric(b.References)
	if len(m["http_requests_total"]) != 1 || m["http_requests_total"][0].Source.URL != srv.URL+"/d/api-overview/api" {
		t.Fatalf("api dashboard refs: %+v", m["http_requests_total"])
	}
	al := m["errors_total"]
	if len(al) != 1 || al[0].Source.Kind != model.KindAlert {
		t.Fatalf("alert refs: %+v", al)
	}
	if b.Coverage[model.KindAlert] != 1 || b.Coverage[model.KindDashboard] != 1 {
		t.Fatalf("coverage: %+v", b.Coverage)
	}
}

func TestDashboardConfigMapList(t *testing.T) {
	dir, _ := filepath.Abs("testdata/configmaps")
	spec, _ := source.NewSpec("type: grafana\npaths: [\"*.yaml\"]\n")
	src, err := New(spec, source.Env{BaseDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if b.Coverage[model.KindDashboard] != 1 {
		t.Fatalf("coverage %+v, warnings %v", b.Coverage, b.Warnings)
	}
	refs := refsByMetric(b.References)["node_cpu_seconds_total"]
	if len(refs) != 1 || !refs[0].Labels.Uses("instance") || refs[0].Labels.Uses("cpu") {
		t.Fatalf("configmap dashboard ref wrong: %+v", refs)
	}
}

// A dashboards path that matches nothing must fail the source, not report
// zero dashboards as a clean read.
func TestDashboardPathNoMatch(t *testing.T) {
	dir := t.TempDir()
	spec, _ := source.NewSpec("type: grafana\npaths: [\"export/dashboards-*.yaml\"]\n")
	src, err := New(spec, source.Env{BaseDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Collect(context.Background(), source.Request{}); err == nil {
		t.Fatal("want an error for a path that matches no files")
	}
}

// Custom variables list their values: numeric switches like Tempo's
// $latency_metrics are not metric names and must not match every metric.
func TestCustomVariableNames(t *testing.T) {
	dir, _ := filepath.Abs("testdata/customvars")
	spec, _ := source.NewSpec("type: grafana\npaths: [\"*.json\"]\n")
	src, err := New(spec, source.Env{BaseDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, r := range b.References {
		if r.NameRegex != "" {
			patterns = append(patterns, r.NameRegex)
		}
	}
	if len(patterns) != 2 {
		t.Fatalf("name patterns = %q", patterns)
	}
	for _, p := range patterns {
		re := regexp.MustCompile("^(?:" + p + ")$")
		if re.MatchString("apiserver_request_duration_seconds_bucket") {
			t.Errorf("pattern %q matches an unrelated metric", p)
		}
	}
	if !regexp.MustCompile("^(?:" + patterns[1] + ")$").MatchString("up") && !regexp.MustCompile("^(?:" + patterns[0] + ")$").MatchString("up") {
		t.Errorf("$family should match up: %q", patterns)
	}
	if refs := refsByMetric(b.References)["tempodb_blocklist_poll_duration_seconds_bucket"]; len(refs) != 1 {
		t.Errorf("tempodb ref missing: %+v", refs)
	}
}
