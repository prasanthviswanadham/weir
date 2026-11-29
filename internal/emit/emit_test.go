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
