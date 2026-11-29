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

// Render renders the proposed findings and diffs them against the repo.
// Every configured emitter renders, even with nothing routed to it, so
// rules from an earlier change are removed.
func (e *Engine) Render(ctx context.Context, p *Plan) error {
	def := e.Cfg.Output.Emitter
	var files []emit.File
	owner := map[string]string{}
	for _, name := range e.Cfg.Output.Emitters() {
		em, err := e.Emitter(name)
		if err != nil {
			return err
		}
		var mine []*model.Finding
		for _, f := range p.Findings {
			if f.Emitter == name || (f.Emitter == "" && name == def) {
				mine = append(mine, f)
			}
		}
		for _, f := range mine {
			if !f.Proposed {
				continue
			}
			if ok, why := em.Supports(f); !ok {
				return fmt.Errorf("%s: %s", f.ID, why)
			}
		}
		out, err := em.Render(ctx, mine, e.emitOptions(name))
		if err != nil {
			return fmt.Errorf("emitter %s: %w", name, err)
		}
		for _, f := range out {
			if prev, dup := owner[f.Path]; dup {
				return fmt.Errorf("emitters %s and %s both write %s", prev, name, f.Path)
			}
			owner[f.Path] = name
		}
		files = append(files, out...)
	}
	p.Files = files
	var b strings.Builder
	for _, f := range files {
		cur, ok, err := e.ReadRepoFile(ctx, f.Path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", f.Path, err)
		}
		b.WriteString(diff.Unified(f.Path, string(cur), string(f.Content), ok))
	}
	p.Diff = b.String()
	return nil
}
