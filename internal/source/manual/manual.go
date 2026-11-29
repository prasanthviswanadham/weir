// Package manual lets users declare references by hand (FR-6): a script, a
// notebook or a monthly report that queries a metric Weir cannot see.
package manual

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("manual", New) }

// Options configure the manual source.
type Options struct {
	// File holds references; inline References are also accepted.
	File       string `yaml:"file"`
	References []Ref  `yaml:"references"`
}

// Ref is one hand-written reference.
type Ref struct {
	// Metric is an exact name; Regex a name regex; Query a PromQL expression.
	Metric      string   `yaml:"metric"`
	Regex       string   `yaml:"regex"`
	Query       string   `yaml:"query"`
	Labels      []string `yaml:"labels"`
	AllLabels   bool     `yaml:"allLabels"`
	Description string   `yaml:"description"`
	Owner       string   `yaml:"owner"`
	// Protect makes the metric untouchable, like an alert.
	Protect bool `yaml:"protect"`
}

type src struct {
	name    string
	opts    Options
	baseDir string
}

// New is the factory.
func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	return &src{name: spec.Name, opts: o, baseDir: env.BaseDir}, nil
}

func (s *src) Name() string        { return s.name }
func (s *src) Type() string        { return "manual" }
func (s *src) Phase() source.Phase { return source.PhaseSnapshot }

func (s *src) Collect(ctx context.Context, _ source.Request) (*source.Batch, error) {
	refs := append([]Ref(nil), s.opts.References...)
	if s.opts.File != "" {
		p := s.opts.File
		if !filepath.IsAbs(p) {
			p = filepath.Join(s.baseDir, p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var f struct {
			References []Ref `yaml:"references"`
		}
		if err := yaml.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		refs = append(refs, f.References...)
	}
	b := &source.Batch{}
	for i, r := range refs {
		title := r.Description
		if title == "" {
			title = fmt.Sprintf("manual reference %d", i+1)
		}
		ref := model.SourceRef{Kind: model.KindManual, Source: s.name, ID: fmt.Sprintf("%s#%d", s.name, i+1), Title: title}
		b.Count(model.KindManual, 1)
		var out []model.Reference
		switch {
		case r.Query != "":
			out = common.FromQuery(ref, r.Query, promql.Options{})
		case r.Metric != "" || r.Regex != "":
			mr := model.Reference{Source: ref, Metric: r.Metric, NameRegex: r.Regex, Labels: model.LabelUse{Labels: r.Labels}}
			if r.AllLabels || len(r.Labels) == 0 {
				mr.Labels.All = true
			}
			out = []model.Reference{mr}
		default:
			b.Warn("%s: reference %d has no metric, regex or query", s.name, i+1)
			continue
		}
		for j := range out {
			out[j].Protect = r.Protect
			if len(r.Labels) > 0 {
				out[j].Labels = out[j].Labels.Merge(model.LabelUse{Labels: r.Labels})
			}
		}
		b.References = append(b.References, out...)
	}
	return b, nil
}
