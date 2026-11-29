package recommend

import (
	"strings"
	"testing"
	"time"

	"github.com/prasanthviswanadham/weir/internal/analyze"
	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func unused(name string, jobs ...string) *model.Item {
	it := &model.Item{Name: name, Labels: map[string]*model.LabelInfo{}, AgeChecked: true, ExistedAtMinAge: true, SampleComplete: true}
	for _, j := range jobs {
		it.Sample = append(it.Sample, model.LabelSet{"job": j, "instance": j + ":443"})
	}
	it.Series = int64(len(it.Sample))
	return it
}

func run(t *testing.T, yaml string, tgt Target, items ...*model.Item) map[string]*model.Finding {
	t.Helper()
	cfg, err := config.Parse([]byte("pricing: { perSeriesMonth: 1 }\n" + yaml))
	if err != nil {
		t.Fatal(err)
	}
	res := analyze.Run(cfg, analyze.Input{Now: time.Now(), Items: items})
	tgt.Emitter = cfg.Output.Emitter
	tgt.Routes = CompileRoutes(cfg.Output.Routes)
	out := map[string]*model.Finding{}
	for _, f := range Run(cfg, res, tgt) {
		out[f.Metric] = f
	}
	return out
}

func TestRoutesByJob(t *testing.T) {
	fs := run(t, `
output:
  emitter: kps-values
  routes:
    - emitter: otelcol
      match: { job: "otel/.*" }
`, Target{},
		unused("apiserver_request_duration_seconds", "apiserver", "apiserver"),
		unused("http_server_duration", "otel/checkout"),
		unused("process_cpu_seconds_total", "apiserver", "otel/checkout"),
	)
	if f := fs["apiserver_request_duration_seconds"]; f.Emitter != "kps-values" || f.Placement == model.PlaceReportOnly {
		t.Errorf("apiserver metric: emitter %q placement %s (%s)", f.Emitter, f.Placement, f.PlacementNote)
	}
	if f := fs["apiserver_request_duration_seconds"]; len(f.Origins) != 1 || f.Origins[0].Job != "apiserver" {
		t.Errorf("origins = %+v", f.Origins)
	}
	if f := fs["http_server_duration"]; f.Emitter != "otelcol" {
		t.Errorf("OTLP metric routed to %q", f.Emitter)
	}
	f := fs["process_cpu_seconds_total"]
	if f.Placement != model.PlaceReportOnly || !strings.Contains(f.PlacementNote, "more than one path") {
		t.Errorf("mixed metric: placement %s (%s)", f.Placement, f.PlacementNote)
	}
}

func TestEmitterSupportsMakesReportOnly(t *testing.T) {
	tgt := Target{Supports: func(emitter string, f *model.Finding) (bool, string) {
		if f.Origins[0].Job == "custom" {
			return false, "unknown job"
		}
		return true, ""
	}}
	fs := run(t, "output: { emitter: kps-values }\n", tgt, unused("a", "apiserver"), unused("b", "custom"))
	if fs["a"].Placement == model.PlaceReportOnly {
		t.Errorf("a: %s", fs["a"].PlacementNote)
	}
	if fs["b"].Placement != model.PlaceReportOnly || fs["b"].PlacementNote != "unknown job" {
		t.Errorf("b: placement %s (%s)", fs["b"].Placement, fs["b"].PlacementNote)
	}
}
