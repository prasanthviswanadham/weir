// Package perses reads metric references from Perses dashboards (FR-2):
// the Perses API, dashboard files, or PersesDashboard manifests.
package perses

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prasanthviswanadham/weir/internal/httpx"
	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("perses", New) }

// Options configure the perses source.
type Options struct {
	URL      string          `yaml:"url"`
	Auth     secret.HTTPAuth `yaml:"auth"`
	Projects []string        `yaml:"projects"`
	Paths    []string        `yaml:"paths"`
	Timeout  string          `yaml:"timeout"`
}

type src struct {
	name    string
	opts    Options
	client  *httpx.Client
	baseDir string
}

// New is the factory.
func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if o.URL == "" && len(o.Paths) == 0 {
		return nil, fmt.Errorf("source %s: set url or paths", spec.Name)
	}
	s := &src{name: spec.Name, opts: o, baseDir: env.BaseDir}
	if o.URL != "" {
		timeout := 60 * time.Second
		if o.Timeout != "" {
			if d, err := time.ParseDuration(o.Timeout); err == nil {
				timeout = d
			}
		}
		s.client = httpx.New(o.URL, o.Auth, timeout, 4)
	}
	return s, nil
}

func (s *src) Name() string        { return s.name }
func (s *src) Type() string        { return "perses" }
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
		var docs []map[string]any
		if strings.HasSuffix(p, ".json") {
			var d any
			if err := json.Unmarshal(data, &d); err != nil {
				b.Warn("%s: %s: %v", s.name, p, err)
				continue
			}
			switch x := d.(type) {
			case map[string]any:
				docs = []map[string]any{x}
			case []any:
				for _, e := range x {
					if m, ok := e.(map[string]any); ok {
						docs = append(docs, m)
					}
				}
			}
		} else if docs, err = common.YAMLDocs(data); err != nil {
			b.Warn("%s: %s: %v", s.name, p, err)
			continue
		}
		rel, _ := filepath.Rel(s.baseDir, p)
		for _, d := range docs {
			s.dashboard(d, rel, "", b)
		}
	}
	if s.client != nil {
		projects := s.opts.Projects
		var all []map[string]any
		if len(projects) == 0 {
			if err := s.client.GetJSON(ctx, "/api/v1/dashboards", nil, &all); err != nil {
				return nil, fmt.Errorf("listing dashboards: %w", err)
			}
		}
		for _, p := range projects {
			var ds []map[string]any
			if err := s.client.GetJSON(ctx, "/api/v1/projects/"+p+"/dashboards", nil, &ds); err != nil {
				return nil, fmt.Errorf("project %s: %w", p, err)
			}
			all = append(all, ds...)
		}
		for _, d := range all {
			md := common.Map(d, "metadata")
			link := strings.TrimRight(s.opts.URL, "/") + "/projects/" + common.Str(md, "project") + "/dashboards/" + common.Str(md, "name")
			s.dashboard(d, "", link, b)
		}
	}
	return b, nil
}

func (s *src) dashboard(d map[string]any, origin, link string, b *source.Batch) {
	kind := common.Str(d, "kind")
	if kind != "Dashboard" && kind != "PersesDashboard" {
		return
	}
	md := common.Map(d, "metadata")
	spec := common.Map(d, "spec")
	name := common.Str(md, "name")
	project := common.Str(md, "project")
	if project == "" {
		project = common.Str(md, "namespace")
	}
	title := common.Str(common.Map(spec, "display"), "name")
	if title == "" {
		title = name
	}
	id := strings.Trim(project+"/"+name, "/")
	if id == "" {
		id = origin
	}
	ref := model.SourceRef{Kind: model.KindDashboard, Source: s.name, ID: id, Title: title, URL: link}
	b.Count(model.KindDashboard, 1)

	opts := promql.Options{VarNameRegex: map[string]string{}}
	varRef := ref
	varRef.Kind = model.KindVariable
	for _, v := range common.Slice(spec, "variables") {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		vspec := common.Map(vm, "spec")
		vname := common.Str(vspec, "name")
		plugin := common.Map(vspec, "plugin")
		pspec := common.Map(plugin, "spec")
		switch common.Str(plugin, "kind") {
		case "PrometheusLabelValuesVariable":
			lbl := common.Str(pspec, "labelName")
			matchers := common.Slice(pspec, "matchers")
			if lbl == "__name__" {
				opts.VarNameRegex[vname] = ".+"
				continue
			}
			for _, m := range matchers {
				if ms, ok := m.(string); ok {
					b.References = append(b.References, common.FromSelectorLabels(varRef, ms, []string{lbl}, opts)...)
				}
			}
		case "PrometheusPromQLVariable":
			refs := common.FromQuery(varRef, common.Str(pspec, "expr"), opts)
			if lbl := common.Str(pspec, "labelName"); lbl != "" {
				for i := range refs {
					refs[i].Labels = refs[i].Labels.Merge(model.LabelUse{Labels: []string{lbl}})
				}
			}
			b.References = append(b.References, refs...)
		}
	}

	common.Walk(common.Map(spec, "panels"), func(m map[string]any) {
		if common.Str(m, "kind") != "PrometheusTimeSeriesQuery" {
			return
		}
		b.References = append(b.References, common.FromQuery(ref, common.Str(common.Map(m, "spec"), "query"), opts)...)
	})
}
