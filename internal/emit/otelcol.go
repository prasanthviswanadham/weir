package emitters

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/naming"
	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func init() { emit.Register("otelcol", func() emit.Emitter { return otelcol{} }) }

// otelcol writes filter and transform processor config (FR-21). The user
// wires filter/weir and transform/weir into their metrics pipelines once;
// Weir only rewrites the processor definitions.
type otelcol struct{}

const otelFile = "otelcol-processors.yaml"

func (otelcol) Name() string { return "otelcol" }

func (otelcol) Supports(f *model.Finding) (bool, string) {
	switch f.Action.Kind {
	case model.ActionDrop, model.ActionAggregate:
		return true, ""
	}
	return false, "the otelcol emitter does not support " + string(f.Action.Kind)
}

func (o otelcol) Render(_ context.Context, fs []*model.Finding, opts emit.Options) ([]emit.File, error) {
	var drops, aggs []*model.Finding
	for _, f := range Sorted(fs) {
		if f.Placement == model.PlaceReportOnly {
			continue
		}
		switch f.Action.Kind {
		case model.ActionDrop:
			drops = append(drops, f)
		case model.ActionAggregate:
			aggs = append(aggs, f)
		default:
			return nil, fmt.Errorf("%s: unsupported action %s", f.ID, f.Action.Kind)
		}
	}
	var b strings.Builder
	b.WriteString(Header)
	b.WriteString("# Wiring (once): list filter/weir and transform/weir in every metrics pipeline,\n")
	b.WriteString("# after k8sattributes and before batch, and load this file with an extra --config.\n")
	b.WriteString("processors:\n")
	b.WriteString("  filter/weir:\n    error_mode: ignore\n    metrics:\n      metric:\n")
	if len(drops) == 0 {
		b.WriteString("        # No metrics are dropped. This placeholder never matches.\n")
		b.WriteString("        - 'name == \"__weir_placeholder__\"'\n")
	}
	for _, f := range drops {
		fmt.Fprintf(&b, "        # %s\n", Comment(f, opts.Currency))
		fmt.Fprintf(&b, "        - %s\n", yamlSingle(nameCondition(f)))
	}
	b.WriteString("  transform/weir:\n    error_mode: ignore\n    metric_statements:\n      - context: metric\n        statements:\n")
	if len(aggs) == 0 {
		b.WriteString("          # No labels are aggregated away. This placeholder never matches.\n")
		b.WriteString("          - 'set(description, description) where name == \"__weir_placeholder__\"'\n")
	}
	for _, f := range aggs {
		fmt.Fprintf(&b, "          # %s\n", Comment(f, opts.Currency))
		fmt.Fprintf(&b, "          # keeps: %s\n", strings.Join(f.Action.Keep, ", "))
		keep := keepAttributes(f.Action.Keep)
		qs := make([]string, len(keep))
		for i, k := range keep {
			qs[i] = quoteOTTL(k)
		}
		stmt := fmt.Sprintf(`aggregate_on_attributes("sum", [%s]) where %s`, strings.Join(qs, ", "), nameCondition(f))
		fmt.Fprintf(&b, "          - %s\n", yamlSingle(stmt))
	}
	return []emit.File{{Path: path.Join(opts.Dir, otelFile), Content: []byte(b.String()), Mode: emit.ModeManaged}}, nil
}

// keepAttributes keeps every label in both its scraped and dotted form so
// that the keep-list is right for Prometheus-receiver and OTLP metrics.
// Keeping an attribute that does not exist is harmless.
func keepAttributes(keep []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range keep {
		for _, c := range naming.LabelCandidates(k) {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// nameCondition matches every collector-side name candidate.
func nameCondition(f *model.Finding) string {
	names := f.CollectorNames
	if len(names) == 0 {
		names = []string{f.Metric}
	}
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = "name == " + quoteOTTL(n)
	}
	return strings.Join(parts, " or ")
}

func (o otelcol) Placeholders(opts emit.Options) ([]emit.File, error) {
	return o.Render(context.Background(), nil, opts)
}
