package rules

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/prasanthviswanadham/weir/internal/kube"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func TestRuleFiles(t *testing.T) {
	dir, _ := filepath.Abs("testdata")
	spec, _ := source.NewSpec("type: rulefiles\npaths: [\"*.yaml\"]\n")
	src, err := newFiles(spec, source.Env{BaseDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if b.Coverage[model.KindAlert] != 2 || b.Coverage[model.KindRecording] != 1 {
		t.Fatalf("coverage %+v", b.Coverage)
	}
	kinds := map[string]model.SourceKind{}
	for _, r := range b.References {
		kinds[r.Source.Title+"|"+r.Metric] = r.Source.Kind
	}
	if kinds["HighErrorRate|http_requests_total"] != model.KindAlert {
		t.Fatalf("alert ref missing: %v", kinds)
	}
	if kinds["route:http_requests:rate5m|http_requests_total"] != model.KindRecording {
		t.Fatalf("recording ref missing: %v", kinds)
	}
	if kinds["PaymentErrorsHigh|payment_errors_total"] != model.KindAlert {
		t.Fatalf("PrometheusRule ref missing: %v", kinds)
	}
}

func TestOperator(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/monitoring.coreos.com/v1/prometheusrules" {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{
			"metadata": map[string]any{"name": "r", "namespace": "ns"},
			"spec": map[string]any{"groups": []any{map[string]any{"name": "g", "rules": []any{
				map[string]any{"alert": "A", "expr": "up == 0"},
			}}}},
		}}})
	}))
	defer srv.Close()
	src := NewOperatorWithClient("k8s", kube.NewForServer(srv.URL, srv.Client()), nil)
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.References) != 1 || b.References[0].Metric != "up" || b.References[0].Source.ID != "ns/r#g/A" {
		t.Fatalf("refs %+v", b.References)
	}
}

func TestRuleFilesKubectlList(t *testing.T) {
	dir, _ := filepath.Abs("testdata/list")
	spec, _ := source.NewSpec("type: rulefiles\npaths: [\"*.yaml\"]\n")
	src, err := newFiles(spec, source.Env{BaseDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if b.Coverage[model.KindAlert] != 1 || b.Coverage[model.KindRecording] != 1 {
		t.Fatalf("coverage %+v", b.Coverage)
	}
	found := false
	for _, r := range b.References {
		if r.Metric == "node_cpu_seconds_total" && r.Source.ID != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("recording rule ref missing: %+v", b.References)
	}
}
