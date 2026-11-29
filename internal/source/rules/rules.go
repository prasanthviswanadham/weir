// Package rules reads alerting and recording rules (FR-3) from
// Prometheus rule files and PrometheusRule manifests ("rulefiles"), and
// from PrometheusRule CRDs through the Kubernetes API ("promoperator").
// Every metric they reference is protected (FR-27).
package rules

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/kube"
	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() {
	source.Register("rulefiles", newFiles)
	source.Register("promoperator", newOperator)
}

// FileOptions configure the rulefiles source.
type FileOptions struct {
	Paths []string `yaml:"paths"`
}

type files struct {
	name    string
	opts    FileOptions
	baseDir string
}

func newFiles(spec source.Spec, env source.Env) (source.Source, error) {
	var o FileOptions
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if len(o.Paths) == 0 {
		return nil, fmt.Errorf("source %s: paths is required", spec.Name)
	}
	return &files{name: spec.Name, opts: o, baseDir: env.BaseDir}, nil
}

func (f *files) Name() string        { return f.name }
func (f *files) Type() string        { return "rulefiles" }
func (f *files) Phase() source.Phase { return source.PhaseSnapshot }

func (f *files) Collect(ctx context.Context, _ source.Request) (*source.Batch, error) {
	b := &source.Batch{}
	paths, err := common.ExpandPaths(f.baseDir, f.opts.Paths)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no rule files match %v", f.opts.Paths)
	}
	for _, p := range paths {
		if ext := strings.ToLower(filepath.Ext(p)); ext != ".yaml" && ext != ".yml" && ext != ".json" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		docs, err := common.YAMLDocs(data)
		if err != nil {
			b.Warn("%s: %s: %v", f.name, p, err)
			continue
		}
		rel, _ := filepath.Rel(f.baseDir, p)
		if rel == "" || strings.HasPrefix(rel, "..") {
			rel = p
		}
		for _, d := range docs {
			ParseDoc(f.name, rel, d, b)
		}
	}
	return b, nil
}

// ParseDoc extracts rules from a rule file document or a PrometheusRule.
func ParseDoc(srcName, origin string, d map[string]any, b *source.Batch) {
	// `kubectl get prometheusrules -A -o yaml` wraps the objects in a List.
	if strings.HasSuffix(common.Str(d, "kind"), "List") {
		for _, it := range common.Slice(d, "items") {
			if im, ok := it.(map[string]any); ok {
				ParseDoc(srcName, origin, im, b)
			}
		}
		return
	}
	groups := common.Slice(d, "groups")
	if common.Str(d, "kind") == "PrometheusRule" {
		ns, name := common.Meta(d)
		origin = ns + "/" + name
		groups = common.Slice(common.Map(d, "spec"), "groups")
	}
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		gname := common.Str(gm, "name")
		for _, r := range common.Slice(gm, "rules") {
			rm, ok := r.(map[string]any)
			if !ok {
				continue
			}
			expr := exprString(rm["expr"])
			ref := model.SourceRef{Source: srcName}
			switch {
			case common.Str(rm, "alert") != "":
				ref.Kind, ref.Title = model.KindAlert, common.Str(rm, "alert")
			case common.Str(rm, "record") != "":
				ref.Kind, ref.Title = model.KindRecording, common.Str(rm, "record")
			default:
				continue
			}
			ref.ID = origin + "#" + gname + "/" + ref.Title
			b.Count(ref.Kind, 1)
			b.References = append(b.References, common.FromQuery(ref, expr, promql.Options{})...)
		}
	}
}

func exprString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int, int64, float64:
		return fmt.Sprint(x)
	}
	return ""
}

// OperatorOptions configure the promoperator source.
type OperatorOptions struct {
	kube.Config `yaml:",inline"`
	Namespaces  []string `yaml:"namespaces"`
}

type operator struct {
	name   string
	opts   OperatorOptions
	client *kube.Client
}

func newOperator(spec source.Spec, env source.Env) (source.Source, error) {
	var o OperatorOptions
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	c, err := kube.New(o.Config)
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	return &operator{name: spec.Name, opts: o, client: c}, nil
}

// NewOperatorWithClient is used by tests.
func NewOperatorWithClient(name string, c *kube.Client, namespaces []string) source.Source {
	return &operator{name: name, client: c, opts: OperatorOptions{Namespaces: namespaces}}
}

func (o *operator) Name() string        { return o.name }
func (o *operator) Type() string        { return "promoperator" }
func (o *operator) Phase() source.Phase { return source.PhaseSnapshot }

func (o *operator) Collect(ctx context.Context, _ source.Request) (*source.Batch, error) {
	b := &source.Batch{}
	nss := o.opts.Namespaces
	if len(nss) == 0 {
		nss = []string{""}
	}
	found := false
	for _, ns := range nss {
		items, err := o.client.List(ctx, "monitoring.coreos.com", "v1", "prometheusrules", ns)
		if err != nil {
			return nil, err
		}
		if items != nil {
			found = true
		}
		for _, it := range items {
			it["kind"] = "PrometheusRule"
			ParseDoc(o.name, "", it, b)
		}
	}
	if !found {
		b.Warn("%s: PrometheusRule CRD not found in the cluster", o.name)
	}
	return b, nil
}
