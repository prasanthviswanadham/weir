// Package exec runs an external program that prints a JSON batch on
// stdout, so community sources can be written in any language (FR-10).
//
// Output format (all fields optional):
//
//	{
//	  "items":       [ model.Item ... ],
//	  "references":  [ model.Reference ... ],
//	  "queries":     [ {"query": "PromQL", "kind": "dashboard", "id": "...", "title": "..."} ],
//	  "queryEvents": [ {"query": "...", "time": "RFC3339", "userHash": "..."} ],
//	  "coverage":    { "dashboard": 12 },
//	  "warnings":    [ "..." ]
//	}
package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	osexec "os/exec"
	"time"

	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("exec", New) }

// Options configure the exec source.
type Options struct {
	Command []string          `yaml:"command"`
	Env     map[string]string `yaml:"env"`
	Timeout string            `yaml:"timeout"`
	// Incremental marks the program as a usage-log reader: it receives
	// WEIR_SINCE and is run on the collect schedule.
	Incremental bool `yaml:"incremental"`
}

type src struct {
	name    string
	opts    Options
	timeout time.Duration
	baseDir string
}

// New is the factory.
func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if len(o.Command) == 0 {
		return nil, fmt.Errorf("source %s: command is required", spec.Name)
	}
	t := 5 * time.Minute
	if o.Timeout != "" {
		d, err := time.ParseDuration(o.Timeout)
		if err != nil {
			return nil, fmt.Errorf("source %s: timeout: %w", spec.Name, err)
		}
		t = d
	}
	return &src{name: spec.Name, opts: o, timeout: t, baseDir: env.BaseDir}, nil
}

func (s *src) Name() string { return s.name }
func (s *src) Type() string { return "exec" }
func (s *src) Phase() source.Phase {
	if s.opts.Incremental {
		return source.PhaseIncremental
	}
	return source.PhaseSnapshot
}

type output struct {
	Items       []model.Item             `json:"items"`
	References  []model.Reference        `json:"references"`
	Queries     []query                  `json:"queries"`
	QueryEvents []model.QueryEvent       `json:"queryEvents"`
	Coverage    map[model.SourceKind]int `json:"coverage"`
	Warnings    []string                 `json:"warnings"`
}

type query struct {
	Query string           `json:"query"`
	Kind  model.SourceKind `json:"kind"`
	ID    string           `json:"id"`
	Title string           `json:"title"`
	URL   string           `json:"url"`
}

func (s *src) Collect(ctx context.Context, req source.Request) (*source.Batch, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	cmd := osexec.CommandContext(ctx, s.opts.Command[0], s.opts.Command[1:]...) // #nosec G204 -- configured by the operator
	cmd.Dir = s.baseDir
	since := req.Since
	if since.IsZero() {
		since = req.Now.Add(-req.Window)
	}
	cmd.Env = append(cmd.Environ(),
		"WEIR_NOW="+req.Now.UTC().Format(time.RFC3339),
		"WEIR_SINCE="+since.UTC().Format(time.RFC3339),
		"WEIR_WINDOW="+req.Window.String(),
	)
	for k, v := range s.opts.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return nil, fmt.Errorf("%v: %s", err, msg)
	}
	var out output
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return nil, fmt.Errorf("decoding program output: %w", err)
	}
	b := &source.Batch{Items: out.Items, References: out.References, QueryEvents: out.QueryEvents, Coverage: out.Coverage, Warnings: out.Warnings}
	for i := range b.Items {
		b.Items[i].Source = s.name
		if b.Items[i].Signal == "" {
			b.Items[i].Signal = model.SignalMetric
		}
		if b.Items[i].Labels == nil {
			b.Items[i].Labels = map[string]*model.LabelInfo{}
		}
	}
	for i := range b.References {
		b.References[i].Source.Source = s.name
	}
	for _, q := range out.Queries {
		kind := q.Kind
		if kind == "" {
			kind = model.KindManual
		}
		ref := model.SourceRef{Kind: kind, Source: s.name, ID: q.ID, Title: q.Title, URL: q.URL}
		b.References = append(b.References, common.FromQuery(ref, q.Query, promql.Options{})...)
	}
	return b, nil
}
