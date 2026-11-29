package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/engine"
	"github.com/prasanthviswanadham/weir/internal/report"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func reportData(cfg *config.Config, p *engine.Plan) *report.Data {
	return &report.Data{
		Now: p.Collected.Now, Mode: cfg.Mode, Currency: cfg.Pricing.Currency, Window: cfg.Window.D(),
		Findings: p.Findings, Totals: p.Totals, Coverage: p.Collected.Coverage, Warnings: p.Collected.Warnings,
		Incomplete: !p.Collected.Coverage.Complete(), Emitter: cfg.Output.Emitter,
		MinAge: cfg.MinAge.D(), Notices: p.Result.Notices,
	}
}

// analyzeOnce collects and analyses, saving the updated usage window.
func (g *globals) analyzeOnce(ctx context.Context) (*session, *engine.Plan, error) {
	s, err := g.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	col, err := s.eng.Collect(ctx, s.st, engine.Both)
	if err != nil {
		_ = s.close(ctx, false)
		return nil, nil, wrapRunErr(err)
	}
	return s, s.eng.Analyze(col, s.st), nil
}

func writeReport(g *globals, cfg *config.Config, p *engine.Plan, output string, f report.Filter) error {
	d := reportData(cfg, p)
	switch output {
	case "json":
		return report.JSON(g.stdout, d, f)
	case "md", "markdown":
		report.Markdown(g.stdout, d, f, false)
	case "table", "":
		report.Table(g.stdout, d, f)
	default:
		return &ExitCodeError{Code: ExitConfig, Err: fmt.Errorf("unknown output %q (table, md, json)", output)}
	}
	return nil
}

func newAnalyzeCmd(g *globals) *cobra.Command {
	var output, owner string
	var all bool
	var limit int
	cmd := &cobra.Command{
		Use:   "analyze",
		Short: "Find unused telemetry and rank it by monthly saving (no changes)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			s, p, err := g.analyzeOnce(ctx)
			if err != nil {
				return err
			}
			if err := s.close(ctx, true); err != nil {
				return err
			}
			if err := writeReport(g, s.cfg, p, output, report.Filter{All: all, Owner: owner, Limit: limit}); err != nil {
				return err
			}
			if !p.Collected.Coverage.Complete() {
				return &ExitCodeError{Code: ExitIncomplete, Err: fmt.Errorf("a required source failed; results are incomplete")}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, md or json")
	cmd.Flags().BoolVar(&all, "all", false, "include items that need no change")
	cmd.Flags().StringVar(&owner, "owner", "", "only findings for this team, namespace or service")
	cmd.Flags().IntVar(&limit, "limit", 0, "maximum findings to print")
	return cmd
}

func newExplainCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "explain <finding-id|metric>",
		Short: "Show the full evidence for one finding",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			s, p, err := g.analyzeOnce(ctx)
			if err != nil {
				return err
			}
			if err := s.close(ctx, true); err != nil {
				return err
			}
			var hits []*model.Finding
			for _, f := range p.Findings {
				if strings.EqualFold(f.ID, args[0]) || f.Metric == args[0] {
					hits = append(hits, f)
				}
			}
			if len(hits) == 0 {
				return fmt.Errorf("no finding or metric %q in this run", args[0])
			}
			for _, f := range hits {
				explain(g, s.cfg, f)
			}
			return nil
		},
	}
}

func explain(g *globals, cfg *config.Config, f *model.Finding) {
	w := g.stdout
	cur := cfg.Pricing.Currency
	fmt.Fprintf(w, "%s  %s\n", f.ID, f.Metric)
	fmt.Fprintf(w, "  status:     %s (class %s, risk %s)\n", report.Status(f), f.Class, f.Risk)
	fmt.Fprintf(w, "  action:     %s\n", report.ActionText(f))
	if f.Action.Kind == model.ActionAggregate {
		fmt.Fprintf(w, "  keeps:      %s\n", strings.Join(f.Action.Keep, ", "))
	}
	fmt.Fprintf(w, "  series:     %d → %d\n", f.Series, f.SeriesAfter)
	fmt.Fprintf(w, "  cost:       %s/mo, saving %s/mo\n", report.Money(cur, f.MonthlyCost), report.Money(cur, f.Saving))
	fmt.Fprintf(w, "  placement:  %s %s\n", f.Placement, f.PlacementNote)
	fmt.Fprintf(w, "  owner:      %s\n", f.Owner.Key())
	e := f.Evidence
	fmt.Fprintf(w, "  evidence:   %d references, %d executions, used labels %v\n", e.References, e.Executions, e.UsedLabels)
	if e.LastSeen != nil {
		fmt.Fprintf(w, "  last seen:  %s\n", e.LastSeen.Format("2006-01-02 15:04"))
	} else {
		fmt.Fprintf(w, "  last seen:  never in the %s window\n", config.FormatDuration(e.Window))
	}
	for _, u := range e.UsedBy {
		fmt.Fprintf(w, "  used by:    %s %s\n", u.String(), u.URL)
	}
	for _, pb := range e.ProtectedBy {
		fmt.Fprintf(w, "  protected:  %s\n", pb.String())
	}
	for _, n := range e.Notes {
		fmt.Fprintf(w, "  note:       %s\n", n)
	}
	for _, b := range f.BlockedBy {
		fmt.Fprintf(w, "  blocked:    [%s] %s\n", b.Guardrail, b.Reason)
		if b.Ref != nil {
			fmt.Fprintf(w, "              by %s\n", b.Ref.String())
		}
		if b.Query != "" {
			fmt.Fprintf(w, "              query: %s\n", b.Query)
		}
	}
	fmt.Fprintln(w)
}
