// Package collector reads OpenTelemetry Collector configs from the config
// repo (or local files) to learn tiers, exporters and whether the Weir
// processors are wired in (FR-50). It accepts plain collector configs,
// opentelemetry-collector Helm values (config:) and OpenTelemetryCollector
// CRs (spec.config as a map or a string).
package collector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("collector", New) }

// File is one collector config to read.
type File struct {
	Path string `yaml:"path"`
	// Tier overrides detection: agent or gateway.
	Tier string `yaml:"tier"`
}

// Options configure the collector source.
type Options struct {
	// Files are read from the output repo when one is configured,
	// otherwise from local disk relative to weir.yaml.
	Files []File `yaml:"files"`
	// RepoPaths is shorthand for Files without tiers.
	RepoPaths []string `yaml:"repoPaths"`
	// Local forces reading from local disk.
	Local bool `yaml:"local"`
}

type src struct {
	name    string
	opts    Options
	env     source.Env
	baseDir string
}

// New is the factory.
func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	for _, p := range o.RepoPaths {
		o.Files = append(o.Files, File{Path: p})
	}
	if len(o.Files) == 0 {
		return nil, fmt.Errorf("source %s: files or repoPaths is required", spec.Name)
	}
	return &src{name: spec.Name, opts: o, env: env, baseDir: env.BaseDir}, nil
}

func (s *src) Name() string        { return s.name }
func (s *src) Type() string        { return "collector" }
func (s *src) Phase() source.Phase { return source.PhaseSnapshot }

func (s *src) Collect(ctx context.Context, _ source.Request) (*source.Batch, error) {
	b := &source.Batch{Collector: &model.CollectorTopology{}}
	for _, f := range s.opts.Files {
		data, err := s.read(ctx, f.Path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Path, err)
		}
		cfgs, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Path, err)
		}
		if len(cfgs) == 0 {
			b.Warn("%s: %s: no collector config found", s.name, f.Path)
		}
		for i, c := range cfgs {
			c.Path = f.Path
			if len(cfgs) > 1 {
				c.Path = fmt.Sprintf("%s#%d", f.Path, i)
			}
			if f.Tier != "" {
				c.Tier = model.CollectorTier(f.Tier)
			}
			b.Collector.Configs = append(b.Collector.Configs, c)
			for _, w := range c.Warnings {
				b.Warn("%s: %s: %s", s.name, c.Path, w)
			}
		}
	}
	return b, nil
}

func (s *src) read(ctx context.Context, path string) ([]byte, error) {
	if !s.opts.Local && s.env.ReadRepoFile != nil {
		data, ok, err := s.env.ReadRepoFile(ctx, path)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("not found in the config repo")
		}
		return data, nil
	}
	p := path
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.baseDir, p)
	}
	return os.ReadFile(p)
}

// Parse finds every collector config in a file.
func Parse(data []byte) ([]model.CollectorConfig, error) {
	docs, err := common.YAMLDocs(data)
	if err != nil {
		return nil, err
	}
	var out []model.CollectorConfig
	for _, d := range docs {
		for _, cfg := range findConfigs(d) {
			out = append(out, analyse(cfg))
		}
	}
	return out, nil
}

// findConfigs locates collector config maps inside a document.
func findConfigs(d map[string]any) []map[string]any {
	// `kubectl get opentelemetrycollectors -A -o yaml` wraps the objects in a List.
	if strings.HasSuffix(common.Str(d, "kind"), "List") {
		var out []map[string]any
		for _, it := range common.Slice(d, "items") {
			if im, ok := it.(map[string]any); ok {
				out = append(out, findConfigs(im)...)
			}
		}
		return out
	}
	if isCollectorConfig(d) {
		return []map[string]any{d}
	}
	// Helm values: config: {...}
	if c := common.Map(d, "config"); isCollectorConfig(c) {
		return []map[string]any{c}
	}
	// OpenTelemetryCollector CR.
	spec := common.Map(d, "spec")
	if c := common.Map(spec, "config"); isCollectorConfig(c) {
		return []map[string]any{c}
	}
	if s := common.Str(spec, "config"); s != "" {
		var c map[string]any
		if yaml.Unmarshal([]byte(s), &c) == nil && isCollectorConfig(c) {
			return []map[string]any{c}
		}
	}
	return nil
}

func isCollectorConfig(m map[string]any) bool {
	return m != nil && common.Map(common.Map(m, "service"), "pipelines") != nil
}

func analyse(cfg map[string]any) model.CollectorConfig {
	c := model.CollectorConfig{Tier: model.TierUnknown}
	pipelines := common.Map(common.Map(cfg, "service"), "pipelines")
	names := make([]string, 0, len(pipelines))
	for n := range pipelines {
		names = append(names, n)
	}
	sort.Strings(names)

	exporters := common.Map(cfg, "exporters")
	expSet := map[string]bool{}
	allFilter, allTransform, anyMetrics := true, true, false
	scrapeReceivers := false
	for _, n := range names {
		if n != "metrics" && !strings.HasPrefix(n, "metrics/") {
			continue
		}
		anyMetrics = true
		c.MetricsPipelines = append(c.MetricsPipelines, n)
		p := common.Map(pipelines, n)
		procs := strList(common.Slice(p, "processors"))
		fi, ti, ki := index(procs, "filter/weir"), index(procs, "transform/weir"), index(procs, "k8sattributes")
		if fi < 0 {
			allFilter = false
		}
		if ti < 0 {
			allTransform = false
		}
		if ki >= 0 && (fi < 0 || ki < fi) {
			c.HasK8sAttributes = true
		}
		if bi := index(procs, "batch"); bi >= 0 && fi > bi {
			c.Warnings = append(c.Warnings, fmt.Sprintf("pipeline %s: filter/weir runs after batch; put it before batch", n))
		}
		for _, r := range strList(common.Slice(p, "receivers")) {
			base := strings.SplitN(r, "/", 2)[0]
			switch base {
			case "prometheus", "kubeletstats", "hostmetrics", "k8s_cluster", "prometheus_simple":
				scrapeReceivers = true
			}
		}
		for _, e := range strList(common.Slice(p, "exporters")) {
			expSet[e] = true
		}
	}
	c.WiredFilter = anyMetrics && allFilter
	c.WiredTransform = anyMetrics && allTransform
	for e := range expSet {
		c.Exporters = append(c.Exporters, e)
	}
	sort.Strings(c.Exporters)

	hasLB := false
	c.AddMetricSuffixes = true
	for _, e := range c.Exporters {
		ec := common.Map(exporters, e)
		switch strings.SplitN(e, "/", 2)[0] {
		case "loadbalancing":
			hasLB = true
			if common.Str(ec, "routing_key") == "metric" {
				c.RoutesByMetric = true
			}
		case "prometheusremotewrite", "prometheus":
			if v, ok := ec["add_metric_suffixes"].(bool); ok {
				c.AddMetricSuffixes = v
			}
			if v := common.Str(ec, "translation_strategy"); v != "" {
				c.TranslationStrategy = v
			}
		}
	}
	switch {
	case hasLB:
		// An agent that load-balances to a gateway.
		c.Tier = model.TierAgent
	case scrapeReceivers:
		c.Tier = model.TierAgent
	case anyMetrics:
		c.Tier = model.TierGateway
	}
	if anyMetrics && !c.WiredFilter {
		c.Warnings = append(c.Warnings, "filter/weir is not in every metrics pipeline; run `weir init` and add it")
	}
	return c
}

func strList(xs []any) []string {
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func index(xs []string, v string) int {
	for i, x := range xs {
		if x == v {
			return i
		}
	}
	return -1
}
