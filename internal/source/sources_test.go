package source_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"

	_ "github.com/prasanthviswanadham/weir/internal/source/all"
)

func collect(t *testing.T, dir, doc string, req source.Request) *source.Batch {
	t.Helper()
	abs, _ := filepath.Abs(dir)
	spec, err := source.NewSpec(doc)
	if err != nil {
		t.Fatal(err)
	}
	s, err := source.New(spec, source.Env{BaseDir: abs})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Collect(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPerses(t *testing.T) {
	b := collect(t, "perses/testdata", "type: perses\npaths: [\"*.yaml\"]\n", source.Request{})
	got := map[string]model.Reference{}
	for _, r := range b.References {
		got[r.Metric] = r
	}
	if r, ok := got["node_cpu_seconds_total"]; !ok || !r.Labels.Uses("mode") || r.Labels.Uses("cpu") || r.Source.ID != "infra/node" {
		t.Fatalf("panel ref: %+v", got)
	}
	if r, ok := got["node_uname_info"]; !ok || !r.Labels.Uses("instance") {
		t.Fatalf("variable ref: %+v", got)
	}
}

func TestQueryLogFile(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	b := collect(t, "querylog/testdata", "type: querylog\npath: query.log\nuserField: httpRequest.headers.X-Grafana-User\n",
		source.Request{Now: now, Window: 30 * 24 * time.Hour})
	if len(b.QueryEvents) != 2 {
		t.Fatalf("want 2 events (rule eval, garbage and old line skipped), got %+v", b.QueryEvents)
	}
	if b.QueryEvents[1].UserHash == "" || b.QueryEvents[0].UserHash != "" {
		t.Fatalf("user hashing: %+v", b.QueryEvents)
	}
	if len(b.Warnings) != 1 {
		t.Fatalf("expected one warning for the bad line: %v", b.Warnings)
	}
}

func TestManual(t *testing.T) {
	doc := `type: manual
references:
  - metric: billing_events_total
    description: monthly finance export
    protect: true
  - query: sum by (team) (rate(jobs_total[1h]))
`
	b := collect(t, ".", doc, source.Request{})
	if len(b.References) != 2 || !b.References[0].Protect || !b.References[0].Labels.All {
		t.Fatalf("manual refs: %+v", b.References)
	}
	if !b.References[1].Labels.Uses("team") || b.References[1].Labels.All {
		t.Fatalf("manual query ref: %+v", b.References[1])
	}
}

func TestExec(t *testing.T) {
	doc := `type: exec
command: ["sh", "-c", "echo '{\"queries\":[{\"query\":\"sum by (a) (x_total)\",\"kind\":\"dashboard\",\"id\":\"nb1\"}],\"coverage\":{\"dashboard\":1}}'"]
`
	b := collect(t, ".", doc, source.Request{Now: time.Now(), Window: time.Hour})
	if len(b.References) != 1 || b.References[0].Metric != "x_total" || b.References[0].Source.Kind != model.KindDashboard {
		t.Fatalf("exec refs: %+v", b.References)
	}
}

func TestCollectorConfigs(t *testing.T) {
	doc := `type: collector
local: true
files:
  - path: agent.yaml
  - path: gateway-values.yaml
`
	b := collect(t, "collector/testdata", doc, source.Request{})
	if b.Collector == nil || len(b.Collector.Configs) != 2 {
		t.Fatalf("collector: %+v", b.Collector)
	}
	agent, gw := b.Collector.Configs[0], b.Collector.Configs[1]
	if agent.Tier != model.TierAgent || !agent.WiredFilter || agent.WiredTransform || !agent.RoutesByMetric || !agent.HasK8sAttributes {
		t.Fatalf("agent: %+v", agent)
	}
	if gw.Tier != model.TierGateway || !gw.WiredFilter || !gw.WiredTransform {
		t.Fatalf("gateway: %+v", gw)
	}
	if !b.Collector.GatewayAggregationReady() {
		t.Fatal("gateway aggregation should be ready")
	}
}
