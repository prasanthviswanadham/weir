package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/diff"
	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"

	_ "github.com/prasanthviswanadham/weir/internal/emit" // register emitters
)

// EmitOptions builds emitter options from config for the default emitter.
func (e *Engine) EmitOptions() emit.Options { return e.emitOptions(e.Cfg.Output.Emitter) }

func (e *Engine) emitOptions(name string) emit.Options {
	return emit.Options{
		Dir:          e.Cfg.Output.Dir,
		ReadExisting: e.ReadRepoFile,
		Currency:     e.Cfg.Pricing.Currency,
		Extra:        e.Cfg.Output.EmitterOptions(name),
	}
}

// Emitter returns the named emitter, configured with its options.
func (e *Engine) Emitter(name string) (emit.Emitter, error) {
	if em, ok := e.emitters[name]; ok {
		return em, nil
	}
	em, err := emit.New(name)
	if err != nil {
		return nil, err
	}
	if c, ok := em.(emit.Configurable); ok {
		if err := c.Configure(e.Cfg.Output.EmitterOptions(name)); err != nil {
			return nil, fmt.Errorf("emitter %s: %w", name, err)
		}
	}
	if e.emitters == nil {
		e.emitters = map[string]emit.Emitter{}
	}
	e.emitters[name] = em
	return em, nil
}

// FileDiff is the change to one file of the output repo.
type FileDiff struct {
	Path    string `json:"path"`
	Emitter string `json:"emitter"`
	// New is true when the file does not exist in the repo yet.
	New  bool   `json:"new"`
	Diff string `json:"diff"`
}

// emitterOf is the emitter a finding is rendered by.
func (e *Engine) emitterOf(f *model.Finding) string {
	if f.Emitter != "" {
		return f.Emitter
	}
	return e.Cfg.Output.Emitter
}

// renderAll renders the findings with every configured emitter, or only
// the named one. It returns the files and the emitter of each.
func (e *Engine) renderAll(ctx context.Context, fs []*model.Finding, only string) ([]emit.File, map[string]string, error) {
	var files []emit.File
	owner := map[string]string{}
	for _, name := range e.Cfg.Output.Emitters() {
		if only != "" && name != only {
			continue
		}
		em, err := e.Emitter(name)
		if err != nil {
			return nil, nil, err
		}
		var mine []*model.Finding
		for _, f := range fs {
			if e.emitterOf(f) == name {
				mine = append(mine, f)
			}
		}
		for _, f := range mine {
			if !f.Proposed {
				continue
			}
			if ok, why := em.Supports(f); !ok {
				return nil, nil, fmt.Errorf("%s: %s", f.ID, why)
			}
		}
		out, err := em.Render(ctx, mine, e.emitOptions(name))
		if err != nil {
			return nil, nil, fmt.Errorf("emitter %s: %w", name, err)
		}
		for _, f := range out {
			if prev, dup := owner[f.Path]; dup {
				return nil, nil, fmt.Errorf("emitters %s and %s both write %s", prev, name, f.Path)
			}
			owner[f.Path] = name
		}
		files = append(files, out...)
	}
	return files, owner, nil
}

// Render renders the proposed findings and diffs them against the repo.
// Every configured emitter renders, even with nothing routed to it, so
// rules from an earlier change are removed.
func (e *Engine) Render(ctx context.Context, p *Plan) error {
	files, owner, err := e.renderAll(ctx, p.Findings, "")
	if err != nil {
		return err
	}
	p.Files = files
	p.FileDiffs = nil
	var b strings.Builder
	for _, f := range files {
		cur, ok, err := e.ReadRepoFile(ctx, f.Path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", f.Path, err)
		}
		d := diff.Unified(f.Path, string(cur), string(f.Content), ok)
		b.WriteString(d)
		if d != "" {
			p.FileDiffs = append(p.FileDiffs, FileDiff{Path: f.Path, Emitter: owner[f.Path], New: !ok, Diff: d})
		}
	}
	p.Diff = b.String()
	return nil
}

// Preview renders the change one finding needs on its own: the files as
// this plan leaves them, diffed against the same files with the finding
// added. It works for findings that are not in this change (deferred or
// held back by risk) but not for blocked or report-only ones, which have
// no safe rule. It does not modify the plan.
func (e *Engine) Preview(ctx context.Context, p *Plan, id string) ([]FileDiff, error) {
	var target *model.Finding
	for _, f := range p.Findings {
		if f.ID == id {
			target = f
			break
		}
	}
	switch {
	case target == nil:
		return nil, fmt.Errorf("no finding %s in this run", id)
	case !target.Actionable():
		return nil, fmt.Errorf("%s needs no change", id)
	case target.Blocked():
		return nil, fmt.Errorf("%s is blocked: %s", id, target.BlockedBy[0].Reason)
	case target.Placement == model.PlaceReportOnly:
		return nil, fmt.Errorf("%s is report-only: %s", id, target.PlacementNote)
	}
	name := e.emitterOf(target)
	copyWith := func(on bool) []*model.Finding {
		out := make([]*model.Finding, 0, len(p.Findings))
		for _, f := range p.Findings {
			c := *f
			if f.ID == id {
				c.Proposed = on
			} else if on && f.Metric == target.Metric {
				// One change per metric: the preview replaces any other.
				c.Proposed = false
			}
			out = append(out, &c)
		}
		return out
	}
	base, _, err := e.renderAll(ctx, copyWith(false), name)
	if err != nil {
		return nil, err
	}
	with, _, err := e.renderAll(ctx, copyWith(true), name)
	if err != nil {
		return nil, err
	}
	before := map[string]string{}
	for _, f := range base {
		before[f.Path] = string(f.Content)
	}
	var out []FileDiff
	for _, f := range with {
		old, ok := before[f.Path]
		exists := ok
		if !ok {
			cur, found, err := e.ReadRepoFile(ctx, f.Path)
			if err != nil {
				return nil, fmt.Errorf("reading %s: %w", f.Path, err)
			}
			old, exists = string(cur), found
		}
		if d := diff.Unified(f.Path, old, string(f.Content), exists); d != "" {
			out = append(out, FileDiff{Path: f.Path, Emitter: name, New: !exists, Diff: d})
		}
	}
	return out, nil
}
