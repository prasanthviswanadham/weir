// Package slo reads SLO definitions (FR-5) from Sloth, Pyrra and OpenSLO
// files, and Sloth/Pyrra CRDs through the Kubernetes API. Their metrics
// are protected, like alerts.
package slo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/kube"
	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("slo", New) }

// Options configure the slo source.
type Options struct {
	Paths []string `yaml:"paths"`
	// Kubernetes reads Sloth and Pyrra CRDs from the cluster.
	Kubernetes *kube.Config `yaml:"kubernetes"`
}

type src struct {
	name    string
	opts    Options
	baseDir string
	client  *kube.Client
}

// New is the factory.
func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if len(o.Paths) == 0 && o.Kubernetes == nil {
		return nil, fmt.Errorf("source %s: set paths or kubernetes", spec.Name)
	}
	s := &src{name: spec.Name, opts: o, baseDir: env.BaseDir}
	if o.Kubernetes != nil {
		c, err := kube.New(*o.Kubernetes)
		if err != nil {
			return nil, fmt.Errorf("source %s: %w", spec.Name, err)
		}
		s.client = c
	}
	return s, nil
}

func (s *src) Name() string        { return s.name }
func (s *src) Type() string        { return "slo" }
func (s *src) Phase() source.Phase { return source.PhaseSnapshot }

func (s *src) Collect(ctx context.Context, _ source.Request) (*source.Batch, error) {
	b := &source.Batch{}
	paths, err := common.ExpandPaths(s.baseDir, s.opts.Paths)
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		docs, err := common.YAMLDocs(data)
		if err != nil {
			b.Warn("%s: %s: %v", s.name, p, err)
			continue
		}
		rel, _ := filepath.Rel(s.baseDir, p)
		for _, d := range docs {
			ParseDoc(s.name, rel, d, b)
		}
	}
	if s.client != nil {
		for _, r := range []struct{ group, version, resource, kind string }{
			{"sloth.slok.dev", "v1", "prometheusservicelevels", "PrometheusServiceLevel"},
			{"pyrra.dev", "v1alpha1", "servicelevelobjectives", "ServiceLevelObjective"},
		} {
			items, err := s.client.List(ctx, r.group, r.version, r.resource, "")
			if err != nil {
				return nil, err
			}
			for _, it := range items {
				it["kind"] = r.kind
				ParseDoc(s.name, "", it, b)
			}
		}
	}
	return b, nil
}

// goTemplate replaces Sloth's {{.window}} style placeholders.
var goTemplate = regexp.MustCompile(`\{\{\s*\.?[A-Za-z_]+\s*\}\}`)

func clean(q string) string { return goTemplate.ReplaceAllString(q, "5m") }

// ParseDoc extracts SLO queries from one document.
func ParseDoc(srcName, origin string, d map[string]any, b *source.Batch) {
	kind := common.Str(d, "kind")
	ns, name := common.Meta(d)
	id := origin
	if name != "" {
		id = strings.Trim(ns+"/"+name, "/")
	}
	add := func(title, q string, extraLabels []string) {
		if strings.TrimSpace(q) == "" {
			return
		}
		ref := model.SourceRef{Kind: model.KindSLO, Source: srcName, ID: id + "#" + title, Title: title}
		b.References = append(b.References, common.FromSelectorLabels(ref, clean(q), extraLabels, promql.Options{})...)
	}

	switch {
	// Sloth file format (version: prometheus/v1) and CRD (PrometheusServiceLevel).
	case common.Str(d, "version") == "prometheus/v1" || kind == "PrometheusServiceLevel":
		spec := d
		if kind == "PrometheusServiceLevel" {
			spec = common.Map(d, "spec")
		}
		svc := common.Str(spec, "service")
		for _, sl := range common.Slice(spec, "slos") {
			m, ok := sl.(map[string]any)
			if !ok {
				continue
			}
			title := svc + "/" + common.Str(m, "name")
			b.Count(model.KindSLO, 1)
			sli := common.Map(m, "sli")
			ev := common.Map(sli, "events")
			raw := common.Map(sli, "raw")
			for _, k := range []string{"errorQuery", "error_query", "totalQuery", "total_query"} {
				add(title, common.Str(ev, k), nil)
			}
			for _, k := range []string{"errorRatioQuery", "error_ratio_query"} {
				add(title, common.Str(raw, k), nil)
			}
		}

	// Pyrra ServiceLevelObjective.
	case kind == "ServiceLevelObjective":
		spec := common.Map(d, "spec")
		ind := common.Map(spec, "indicator")
		title := name
		b.Count(model.KindSLO, 1)
		for _, typ := range []string{"ratio", "latency", "latencyNative", "boolGauge", "bool_gauge"} {
			m := common.Map(ind, typ)
			if m == nil {
				continue
			}
			grouping := stringList(common.Slice(m, "grouping"))
			add(title, common.Str(m, "metric"), grouping)
			for _, k := range []string{"errors", "total", "success"} {
				add(title, common.Str(common.Map(m, k), "metric"), grouping)
			}
		}

	// OpenSLO SLO / SLI.
	case strings.HasPrefix(common.Str(d, "apiVersion"), "openslo/") && (kind == "SLO" || kind == "SLI"):
		spec := common.Map(d, "spec")
		ind := spec
		if kind == "SLO" {
			ind = common.Map(common.Map(spec, "indicator"), "spec")
			if ind == nil {
				// indicatorRef: the SLI document carries the queries.
				return
			}
		}
		title := name
		b.Count(model.KindSLO, 1)
		common.Walk(ind, func(m map[string]any) {
			ms := common.Map(m, "metricSource")
			if ms == nil {
				return
			}
			if t := strings.ToLower(common.Str(ms, "type")); t != "" && t != "prometheus" {
				return
			}
			sp := common.Map(ms, "spec")
			for _, k := range []string{"query", "promql"} {
				add(title, common.Str(sp, k), nil)
			}
		})
	}
}

func stringList(xs []any) []string {
	var out []string
	for _, x := range xs {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
