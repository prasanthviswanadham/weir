package emitters

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func init() {
	emit.Register("promrelabel", func() emit.Emitter { return promRelabel{} })
	emit.Register("servicemonitor", func() emit.Emitter { return serviceMonitor{} })
}

// relabelRules renders drop rules as metric_relabel_configs entries. Only
// whole-metric drops are expressible without merging series; labels are
// never removed here (see plan §7).
func relabelRules(fs []*model.Finding, currency string, camel bool) []string {
	var lines []string
	for _, f := range Sorted(fs) {
		if f.Action.Kind != model.ActionDrop || f.Placement == model.PlaceReportOnly {
			continue
		}
		names := f.SeriesNames
		if len(names) == 0 {
			names = []string{f.Metric}
		}
		src, act := "source_labels", "action"
		if camel {
			src = "sourceLabels"
		}
		lines = append(lines,
			"# "+Comment(f, currency),
			fmt.Sprintf("- %s: [__name__]", src),
			"  regex: "+yamlSingle(nameRegex(names)),
			"  "+act+": drop",
		)
	}
	return lines
}

type promRelabel struct{}

const relabelFile = "prometheus-metric-relabel.yaml"

func (promRelabel) Name() string { return "promrelabel" }

func (promRelabel) Supports(f *model.Finding) (bool, string) {
	if f.Action.Kind == model.ActionDrop {
		return true, ""
	}
	return false, "Prometheus relabelling can only drop whole metrics without merging series"
}

// Render writes a managed snippet file and, when options.prometheusConfig
// names a prometheus.yml with weir:begin/weir:end markers inside
// metric_relabel_configs, rewrites those regions.
func (p promRelabel) Render(ctx context.Context, fs []*model.Finding, opts emit.Options) ([]emit.File, error) {
	rules := relabelRules(fs, opts.Currency, false)
	var b strings.Builder
	b.WriteString(Header)
	b.WriteString("# Paste or template these entries into each scrape job's metric_relabel_configs,\n")
	b.WriteString("# or mark a region in prometheus.yml with '# weir:begin' / '# weir:end' and set\n")
	b.WriteString("# output.options.prometheusConfig so Weir edits only inside the markers.\n")
	if len(rules) == 0 {
		b.WriteString("[]\n")
	} else {
		for _, l := range rules {
			b.WriteString(l + "\n")
		}
	}
	files := []emit.File{{Path: path.Join(opts.Dir, relabelFile), Content: []byte(b.String()), Mode: emit.ModeManaged}}

	if cfgPath, _ := opts.Extra["prometheusConfig"].(string); cfgPath != "" {
		if opts.ReadExisting == nil {
			return nil, fmt.Errorf("prometheusConfig %s: no repository to read from", cfgPath)
		}
		data, ok, err := opts.ReadExisting(ctx, cfgPath)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("prometheusConfig %s not found in the repository", cfgPath)
		}
		body := rules
		if len(body) == 0 {
			body = []string{"# no metrics dropped by Weir"}
		}
		out, n, err := emit.ReplaceMarkers(string(data), func(string) []string { return body })
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cfgPath, err)
		}
		if n == 0 {
			return nil, fmt.Errorf("%s has no '# weir:begin' / '# weir:end' markers; run `weir init --prometheus-config %s`", cfgPath, cfgPath)
		}
		files = append(files, emit.File{Path: cfgPath, Content: []byte(out), Mode: emit.ModeMarkers})
	}
	return files, nil
}

func (p promRelabel) Placeholders(opts emit.Options) ([]emit.File, error) {
	opts.Extra = nil
	return p.Render(context.Background(), nil, opts)
}

// serviceMonitor writes a kustomize Component that appends drop rules to
// the metricRelabelings of chosen ServiceMonitors / PodMonitors.
type serviceMonitor struct{}

const kustomizeFile = "kustomization.yaml"

func (serviceMonitor) Name() string { return "servicemonitor" }

func (serviceMonitor) Supports(f *model.Finding) (bool, string) { return promRelabel{}.Supports(f) }

type smTarget struct {
	Kind      string
	Name      string
	Namespace string
	Endpoint  int
	// Replace sets the whole list (for monitors without metricRelabelings).
	Replace bool
}

func targets(extra map[string]any) ([]smTarget, error) {
	raw, _ := extra["targets"].([]any)
	if len(raw) == 0 {
		return nil, fmt.Errorf("servicemonitor emitter needs output.options.targets: [{kind, name, namespace, endpoint}]")
	}
	var out []smTarget
	for i, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("targets[%d]: want a map", i)
		}
		t := smTarget{Kind: "ServiceMonitor"}
		if k, _ := m["kind"].(string); k != "" {
			t.Kind = k
		}
		t.Name, _ = m["name"].(string)
		t.Namespace, _ = m["namespace"].(string)
		if e, ok := m["endpoint"].(int); ok {
			t.Endpoint = e
		}
		t.Replace, _ = m["replace"].(bool)
		if t.Name == "" || (t.Kind != "ServiceMonitor" && t.Kind != "PodMonitor") {
			return nil, fmt.Errorf("targets[%d]: need kind ServiceMonitor or PodMonitor and a name", i)
		}
		out = append(out, t)
	}
	return out, nil
}

func (s serviceMonitor) Render(_ context.Context, fs []*model.Finding, opts emit.Options) ([]emit.File, error) {
	ts, err := targets(opts.Extra)
	if err != nil {
		return nil, err
	}
	rules := relabelRules(fs, opts.Currency, true)
	var b strings.Builder
	b.WriteString(Header)
	b.WriteString("# Add once to your kustomization.yaml:  components: [./" + opts.Dir + "]\n")
	b.WriteString("apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\n")
	if len(rules) == 0 {
		b.WriteString("patches: []\n")
		return []emit.File{{Path: path.Join(opts.Dir, kustomizeFile), Content: []byte(b.String()), Mode: emit.ModeManaged}}, nil
	}
	b.WriteString("patches:\n")
	for _, t := range ts {
		list := "endpoints"
		if t.Kind == "PodMonitor" {
			list = "podMetricsEndpoints"
		}
		fmt.Fprintf(&b, "  - target: { kind: %s, name: %s", t.Kind, t.Name)
		if t.Namespace != "" {
			fmt.Fprintf(&b, ", namespace: %s", t.Namespace)
		}
		b.WriteString(" }\n    patch: |-\n")
		base := fmt.Sprintf("/spec/%s/%d/metricRelabelings", list, t.Endpoint)
		if t.Replace {
			fmt.Fprintf(&b, "      - op: add\n        path: %s\n        value:\n", base)
			for _, l := range rules {
				b.WriteString("          " + l + "\n")
			}
			continue
		}
		// One append op per rule keeps existing relabelings in place.
		for i := 0; i < len(rules); i += 4 {
			fmt.Fprintf(&b, "      %s\n", rules[i])
			fmt.Fprintf(&b, "      - op: add\n        path: %s/-\n        value:\n", base)
			for _, l := range rules[i+1 : i+4] {
				b.WriteString("          " + strings.TrimPrefix(strings.TrimPrefix(l, "- "), "  ") + "\n")
			}
		}
	}
	return []emit.File{{Path: path.Join(opts.Dir, kustomizeFile), Content: []byte(b.String()), Mode: emit.ModeManaged}}, nil
}

func (s serviceMonitor) Placeholders(opts emit.Options) ([]emit.File, error) {
	if _, err := targets(opts.Extra); err != nil {
		opts.Extra = map[string]any{"targets": []any{map[string]any{"name": "example"}}}
	}
	return s.Render(context.Background(), nil, opts)
}
