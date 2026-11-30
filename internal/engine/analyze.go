package engine

import (
	"github.com/prasanthviswanadham/weir/internal/analyze"
	"github.com/prasanthviswanadham/weir/internal/guard"
	"github.com/prasanthviswanadham/weir/internal/recommend"
	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/state"
)

// Plan is the result of analysing one collection.
type Plan struct {
	Collected *Collected
	Result    *analyze.Result
	Findings  []*model.Finding
	Totals    guard.Totals
	// Files, FileDiffs and Diff are set by Render.
	Files     []emit.File
	FileDiffs []FileDiff
	Diff      string
}

// Proposed returns the findings in this change set.
func (p *Plan) Proposed() []*model.Finding {
	var out []*model.Finding
	for _, f := range p.Findings {
		if f.Proposed {
			out = append(out, f)
		}
	}
	return out
}

// Analyze runs analysis, recommendation and guardrails.
func (e *Engine) Analyze(col *Collected, st *state.State) *Plan {
	res := analyze.Run(e.Cfg, analyze.Input{
		Now:        col.Now,
		Items:      col.Items,
		References: col.References,
		Coverage:   col.Coverage,
		TotalUsers: col.TotalUsers,
		UsersKnown: col.UsersKnown,
	})
	fs := recommend.Run(e.Cfg, res, recommend.Target{
		Emitter:  e.Cfg.Output.Emitter,
		Topology: col.Collector,
		Routes:   recommend.CompileRoutes(e.Cfg.Output.Routes),
		Supports: func(name string, f *model.Finding) (bool, string) {
			em, err := e.Emitter(name)
			if err != nil {
				return false, err.Error()
			}
			return em.Supports(f)
		},
	})
	guard.Apply(e.Cfg, res, fs, st, col.Now)
	return &Plan{Collected: col, Result: res, Findings: fs, Totals: guard.Sum(res, fs)}
}
