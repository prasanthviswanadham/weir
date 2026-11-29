package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/signal"
	"sort"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/prasanthviswanadham/weir/internal/analyze"
	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/engine"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/state"
)

// session bundles what a command needs for one run.
type session struct {
	cfg    *config.Config
	eng    *engine.Engine
	store  state.Store
	st     *state.State
	unlock func() error
}

func (g *globals) open(ctx context.Context) (*session, error) {
	cfg, err := g.loadConfig()
	if err != nil {
		return nil, err
	}
	repo, err := openProvider(cfg, g)
	if err != nil {
		return nil, &ExitCodeError{Code: ExitConfig, Err: err}
	}
	store, err := engine.OpenStore(cfg, repo)
	if err != nil {
		return nil, &ExitCodeError{Code: ExitConfig, Err: err}
	}
	unlock, err := store.Lock(ctx)
	if err != nil {
		return nil, err
	}
	st, err := store.Load(ctx)
	if err != nil {
		_ = unlock()
		return nil, err
	}
	eng := engine.New(cfg, store, g.logger)
	eng.Repo = repo
	return &session{cfg: cfg, eng: eng, store: store, st: st, unlock: unlock}, nil
}

func (s *session) close(ctx context.Context, save bool) error {
	var err error
	if save {
		err = s.store.Save(ctx, s.st)
	}
	if uerr := s.unlock(); err == nil {
		err = uerr
	}
	return err
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

func wrapRunErr(err error) error {
	var ce *config.Error
	if errors.As(err, &ce) {
		return &ExitCodeError{Code: ExitConfig, Err: err}
	}
	return err
}

func newInventoryCmd(g *globals) *cobra.Command {
	var output string
	var limit int
	cmd := &cobra.Command{
		Use:   "inventory",
		Short: "Collect the metric inventory and usage from every source",
		Long: "Reads every configured source once (read-only), updates the usage window in state\n" +
			"and prints what was found. Nothing is analysed or proposed.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			s, err := g.open(ctx)
			if err != nil {
				return err
			}
			col, err := s.eng.Collect(ctx, s.st, engine.Both)
			if err != nil {
				_ = s.close(ctx, false)
				return wrapRunErr(err)
			}
			if err := s.close(ctx, true); err != nil {
				return err
			}
			switch output {
			case "json":
				enc := json.NewEncoder(g.stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"items": col.Items, "references": len(col.References), "coverage": col.Coverage,
					"collector": col.Collector, "warnings": col.Warnings,
				})
			default:
				printInventory(g, col, limit)
			}
			if !col.Coverage.Complete() {
				return &ExitCodeError{Code: ExitIncomplete, Err: fmt.Errorf("a required source failed; results are incomplete")}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table or json")
	cmd.Flags().IntVar(&limit, "limit", 20, "metrics to list in table output")
	return cmd
}

func printInventory(g *globals, col *engine.Collected, limit int) {
	var series int64
	for _, it := range col.Items {
		series += it.Series
	}
	refsBy := map[string]int{}
	for _, r := range col.References {
		if r.Metric != "" {
			refsBy[r.Metric]++
		}
	}
	fmt.Fprintf(g.stdout, "Inventory: %d metrics, %d active series\n", len(col.Items), series)
	fmt.Fprintf(g.stdout, "References: %d", len(col.References))
	kinds := make([]string, 0, len(col.Coverage.Kinds))
	for k := range col.Coverage.Kinds {
		kinds = append(kinds, string(k))
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		fmt.Fprintf(g.stdout, " · %s %d", k, col.Coverage.Kinds[model.SourceKind(k)])
	}
	fmt.Fprintln(g.stdout)
	fmt.Fprintln(g.stdout, "\nSources:")
	tw := tabwriter.NewWriter(g.stdout, 2, 4, 2, ' ', 0)
	for _, s := range col.Coverage.Sources {
		st := "ok"
		if !s.OK {
			st = "FAILED: " + s.Error
		}
		req := ""
		if s.Required {
			req = "required"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", s.Name, s.Type, req, st)
	}
	_ = tw.Flush()

	items := append([]*model.Item(nil), col.Items...)
	sort.Slice(items, func(i, j int) bool { return items[i].Series > items[j].Series })
	if limit > len(items) {
		limit = len(items)
	}
	if limit > 0 {
		fmt.Fprintf(g.stdout, "\nTop %d metrics by series:\n", limit)
		tw = tabwriter.NewWriter(g.stdout, 2, 4, 2, ' ', tabwriter.AlignRight)
		fmt.Fprintln(tw, "SERIES\tREFS\tTYPE\tMETRIC\t")
		for _, it := range items[:limit] {
			refs := 0
			for _, n := range it.SeriesNames() {
				refs += refsBy[n]
			}
			fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t\n", it.Series, refs, it.Type, it.Name)
		}
		_ = tw.Flush()
	}
	if ps := analyze.BroadPatterns(col.Items, col.References, 0.05); len(ps) > 0 {
		fmt.Fprintln(g.stdout, "\nReferences that match metrics by name pattern (REFS above counts exact names only):")
		tw = tabwriter.NewWriter(g.stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  MATCHES\tPATTERN\tREFERENCE\tQUERY")
		for i, p := range ps {
			if i == 15 {
				fmt.Fprintf(tw, "  … %d more\n", len(ps)-15)
				break
			}
			q := p.Ref.Query
			if len(q) > 100 {
				q = q[:100] + "…"
			}
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\n", p.Matches, p.Pattern, p.Ref.Source.String(), q)
		}
		_ = tw.Flush()
	}
	if col.Collector != nil {
		fmt.Fprintln(g.stdout, "\nCollectors:")
		for _, c := range col.Collector.Configs {
			fmt.Fprintf(g.stdout, "  %s: tier=%s filter/weir=%v transform/weir=%v\n", c.Path, c.Tier, c.WiredFilter, c.WiredTransform)
		}
	}
	if len(col.Warnings) > 0 {
		fmt.Fprintf(g.stdout, "\nWarnings (%d):\n", len(col.Warnings))
		for i, w := range col.Warnings {
			if i == 10 {
				fmt.Fprintf(g.stdout, "  … %d more\n", len(col.Warnings)-10)
				break
			}
			fmt.Fprintln(g.stdout, "  -", w)
		}
	}
}
