package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/diff"
	"github.com/prasanthviswanadham/weir/pkg/emit"

	_ "github.com/prasanthviswanadham/weir/internal/emit" // register emitters
)

// EmitOptions builds emitter options from config.
func (e *Engine) EmitOptions() emit.Options {
	return emit.Options{
		Dir:          e.Cfg.Output.Dir,
		ReadExisting: e.ReadRepoFile,
		Currency:     e.Cfg.Pricing.Currency,
		Extra:        e.Cfg.Output.Options,
	}
}

// Render renders the proposed findings and diffs them against the repo.
func (e *Engine) Render(ctx context.Context, p *Plan) error {
	em, err := emit.New(e.Cfg.Output.Emitter)
	if err != nil {
		return err
	}
	for _, f := range p.Proposed() {
		if ok, why := em.Supports(f); !ok {
			return fmt.Errorf("%s: %s", f.ID, why)
		}
	}
	files, err := em.Render(ctx, p.Findings, e.EmitOptions())
	if err != nil {
		return err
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
