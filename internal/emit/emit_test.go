package emitters

import (
	"context"
	"strings"
	"testing"

	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func drop() *model.Finding {
	return &model.Finding{ID: "WEIR-abc123", Metric: "grpc_debug_seconds", SeriesNames: []string{"grpc_debug_seconds_bucket", "grpc_debug_seconds_count", "grpc_debug_seconds_sum"},
		CollectorNames: []string{"grpc_debug_seconds", "grpc.debug"}, Action: model.Action{Kind: model.ActionDrop}, Proposed: true,
		Series: 1200, Saving: 2400, Placement: model.PlaceAgent, Evidence: model.Evidence{SourcesChecked: map[model.SourceKind]int{model.KindDashboard: 412}}}
}

func TestPromRelabelMarkers(t *testing.T) {
	prom := "scrape_configs:\n  - job_name: api\n    metric_relabel_configs:\n      # weir:begin\n      - old: rule\n      # weir:end\n      - source_labels: [keep]\n        action: keep\n"
	em, _ := emit.New("promrelabel")
	files, err := em.Render(context.Background(), []*model.Finding{drop()}, emit.Options{
		Dir: "weir", Currency: "USD", Extra: map[string]any{"prometheusConfig": "prometheus.yml"},
		ReadExisting: func(_ context.Context, p string) ([]byte, bool, error) { return []byte(prom), true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("want managed file + prometheus.yml, got %d", len(files))
	}
	out := string(files[1].Content)
	want := "      - source_labels: [__name__]\n        regex: 'grpc_debug_seconds_bucket|grpc_debug_seconds_count|grpc_debug_seconds_sum'\n        action: drop\n      # weir:end\n      - source_labels: [keep]"
	if !strings.Contains(out, want) || strings.Contains(out, "old: rule") {
		t.Fatalf("marker region not replaced correctly:\n%s", out)
	}
	if !strings.Contains(out, "# WEIR-abc123 drop metric") {
		t.Fatalf("rule comment missing:\n%s", out)
	}
}

func TestServiceMonitorComponent(t *testing.T) {
	em, _ := emit.New("servicemonitor")
	files, err := em.Render(context.Background(), []*model.Finding{drop()}, emit.Options{Dir: "weir", Currency: "USD",
		Extra: map[string]any{"targets": []any{map[string]any{"name": "api", "namespace": "prod"}, map[string]any{"kind": "PodMonitor", "name": "jobs"}}}})
	if err != nil {
		t.Fatal(err)
	}
	out := string(files[0].Content)
	for _, want := range []string{"kind: Component", "target: { kind: ServiceMonitor, name: api, namespace: prod }", "path: /spec/endpoints/0/metricRelabelings/-",
		"path: /spec/podMetricsEndpoints/0/metricRelabelings/-", "sourceLabels: [__name__]", "action: drop"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestOtelPlaceholder(t *testing.T) {
	em, _ := emit.New("otelcol")
	files, err := em.Placeholders(emit.Options{Dir: "weir"})
	if err != nil {
		t.Fatal(err)
	}
	out := string(files[0].Content)
	if !strings.Contains(out, "__weir_placeholder__") || !strings.Contains(out, "filter/weir:") || !strings.Contains(out, "transform/weir:") {
		t.Fatalf("placeholder:\n%s", out)
	}
}

func TestMarkersErrors(t *testing.T) {
	if _, _, err := emit.ReplaceMarkers("# weir:begin\nx\n", func(string) []string { return nil }); err == nil {
		t.Fatal("unterminated region must fail")
	}
	if _, _, err := emit.ReplaceMarkers("# weir:end\n", func(string) []string { return nil }); err == nil {
		t.Fatal("stray end must fail")
	}
}

func kpsDrop(id, metric string, origins ...model.Origin) *model.Finding {
	return &model.Finding{ID: id, Metric: metric, SeriesNames: []string{metric + "_bucket", metric + "_count", metric + "_sum"},
		Action: model.Action{Kind: model.ActionDrop}, Proposed: true, Series: 100, Saving: 1, Placement: model.PlacePrometheus,
		Origins: origins, Emitter: "kps-values"}
}

func kpsEmitter(t *testing.T, extra map[string]any) emit.Emitter {
	t.Helper()
	em, err := emit.New("kps-values")
	if err != nil {
		t.Fatal(err)
	}
	if err := em.(emit.Configurable).Configure(extra); err != nil {
		t.Fatal(err)
	}
	return em
}

const kpsValuesFile = `kubeApiServer:
  serviceMonitor:
    metricRelabelings:
      - action: drop
        regex: chart_default
        sourceLabels: [__name__]
      # weir:begin kubeApiServer.serviceMonitor.metricRelabelings
      - stale: rule
      # weir:end
kubelet:
  serviceMonitor:
    cAdvisorMetricRelabelings:
      # weir:begin kubelet.serviceMonitor.cAdvisorMetricRelabelings
      # weir:end
    metricRelabelings:
      # weir:begin kubelet.serviceMonitor.metricRelabelings
      # weir:end
`

func TestKPSValuesMarkers(t *testing.T) {
	em := kpsEmitter(t, map[string]any{"valuesFile": "values.yaml"})
	fs := []*model.Finding{
		kpsDrop("WEIR-000001", "apiserver_request_duration_seconds", model.Origin{Job: "apiserver"}),
		kpsDrop("WEIR-000002", "rest_client_request_duration_seconds", model.Origin{Job: "apiserver"}, model.Origin{Job: "kubelet", MetricsPath: "/metrics/cadvisor"}),
	}
	files, err := em.Render(context.Background(), fs, emit.Options{Dir: "weir", Currency: "USD",
		ReadExisting: func(context.Context, string) ([]byte, bool, error) { return []byte(kpsValuesFile), true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[1].Path != "values.yaml" || files[1].Mode != emit.ModeMarkers {
		t.Fatalf("files = %+v", files)
	}
	out := string(files[1].Content)
	for _, want := range []string{
		"        regex: chart_default\n        sourceLabels: [__name__]\n      # weir:begin kubeApiServer.serviceMonitor.metricRelabelings\n      # WEIR-000001",
		"      - sourceLabels: [__name__]\n        regex: 'apiserver_request_duration_seconds_bucket|apiserver_request_duration_seconds_count|apiserver_request_duration_seconds_sum'\n        action: drop\n",
		"      # weir:begin kubelet.serviceMonitor.cAdvisorMetricRelabelings\n      # WEIR-000002",
		"      # weir:begin kubelet.serviceMonitor.metricRelabelings\n      # no metrics dropped by Weir\n      # weir:end",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "stale: rule") {
		t.Errorf("old region body kept:\n%s", out)
	}
	if strings.Count(out, "WEIR-000002") != 2 {
		t.Errorf("a metric from two jobs needs a rule in both lists:\n%s", out)
	}
	snip := string(files[0].Content)
	if !strings.Contains(snip, "kubelet:\n  serviceMonitor:\n    cAdvisorMetricRelabelings:\n      # WEIR-000002") {
		t.Errorf("snippet nesting wrong:\n%s", snip)
	}
}

func TestKPSValuesMissingRegion(t *testing.T) {
	em := kpsEmitter(t, map[string]any{"valuesFile": "values.yaml", "addRegions": false})
	fs := []*model.Finding{kpsDrop("WEIR-000003", "etcd_x", model.Origin{Job: "kube-etcd"})}
	_, err := em.Render(context.Background(), fs, emit.Options{Dir: "weir",
		ReadExisting: func(context.Context, string) ([]byte, bool, error) { return []byte(kpsValuesFile), true, nil }})
	if err == nil || !strings.Contains(err.Error(), "# weir:begin kubeEtcd.serviceMonitor.metricRelabelings") {
		t.Fatalf("want a missing-region error naming the marker, got %v", err)
	}
}

func TestKPSValuesSupports(t *testing.T) {
	em := kpsEmitter(t, map[string]any{"fullname": "glueops-core-kps", "jobs": map[string]any{"loki": "loki.serviceMonitor.metricRelabelings"}})
	cases := []struct {
		o  model.Origin
		ok bool
	}{
		{model.Origin{Job: "apiserver"}, true},
		{model.Origin{Job: "kubelet", MetricsPath: "/metrics/probes"}, true},
		{model.Origin{Job: "kubelet", MetricsPath: "/metrics/resource"}, false},
		{model.Origin{Job: "glueops-core-kps-prometheus"}, true},
		{model.Origin{Job: "loki"}, true},
		{model.Origin{Job: "otel/checkout"}, false},
	}
	for _, c := range cases {
		if ok, why := em.Supports(kpsDrop("WEIR-1", "m", c.o)); ok != c.ok {
			t.Errorf("%+v: ok=%v (%s)", c.o, ok, why)
		}
	}
	agg := kpsDrop("WEIR-2", "m", model.Origin{Job: "apiserver"})
	agg.Action = model.Action{Kind: model.ActionAggregate, Remove: []string{"pod"}}
	if ok, _ := em.Supports(agg); ok {
		t.Error("aggregation must not be supported")
	}
}
