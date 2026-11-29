package slo

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func TestSLOFiles(t *testing.T) {
	dir, _ := filepath.Abs("testdata")
	spec, _ := source.NewSpec("type: slo\npaths: [\"*.yaml\"]\n")
	src, err := New(spec, source.Env{BaseDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if b.Coverage[model.KindSLO] != 3 {
		t.Fatalf("coverage %+v", b.Coverage)
	}
	got := map[string]model.Reference{}
	for _, r := range b.References {
		if r.Source.Kind != model.KindSLO {
			t.Fatalf("wrong kind %v", r.Source.Kind)
		}
		got[r.Metric] = r
	}
	for _, m := range []string{"http_requests_total", "http_request_duration_seconds_bucket", "http_request_duration_seconds_count", "kafka_consumergroup_lag"} {
		if _, ok := got[m]; !ok {
			t.Errorf("missing SLO metric %s (got %v)", m, got)
		}
	}
	if !got["http_request_duration_seconds_count"].Labels.Uses("route") {
		t.Error("pyrra grouping label should be used")
	}
}
