package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/prasanthviswanadham/weir/internal/config"
	emitters "github.com/prasanthviswanadham/weir/internal/emit"
	"github.com/prasanthviswanadham/weir/internal/report"
	"github.com/prasanthviswanadham/weir/internal/source/collector"
	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func newPlanCmd(g *globals) *cobra.Command {
	var output, outDir string
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Dry run: show the rule diff and the predicted drop, without opening a pull request",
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
			if err := s.eng.Render(ctx, p); err != nil {
				return err
			}
			d := reportData(s.cfg, p)
			switch output {
			case "md", "markdown":
				report.Markdown(g.stdout, d, report.Filter{}, true)
				if p.Diff != "" {
					fmt.Fprintf(g.stdout, "\n```diff\n%s```\n", p.Diff)
				}
			case "json":
				return report.JSON(g.stdout, d, report.Filter{})
			default:
				report.Table(g.stdout, d, report.Filter{})
				fmt.Fprintf(g.stdout, "\nPredicted drop: %d series (%.1f%% of %d), ~%s/month\n",
					p.Totals.ProposedSeries, pct(p.Totals.ProposedSeries, p.Result.TotalSeries), p.Result.TotalSeries,
					report.Money(s.cfg.Pricing.Currency, p.Totals.ProposedSaving))
				if p.Diff == "" {
					fmt.Fprintln(g.stdout, "\nNo changes to the managed files.")
				} else {
					fmt.Fprintf(g.stdout, "\nDiff (%s):\n%s", strings.Join(s.cfg.Output.Emitters(), ", "), p.Diff)
				}
			}
			if outDir != "" {
				if err := writeFiles(outDir, p.Files); err != nil {
					return err
				}
				fmt.Fprintf(g.stderr, "wrote %d files under %s\n", len(p.Files), outDir)
			}
			if !p.Collected.Coverage.Complete() {
				return &ExitCodeError{Code: ExitIncomplete, Err: fmt.Errorf("a required source failed; results are incomplete")}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "table, md or json")
	cmd.Flags().StringVar(&outDir, "write", "", "also write the rendered files under this directory")
	return cmd
}

func pct(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) * 100 / float64(b)
}

func writeFiles(dir string, files []emit.File) error {
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // G301: rendered repo files
			return err
		}
		if err := os.WriteFile(p, f.Content, 0o644); err != nil { // #nosec G306 -- config files, not secrets
			return err
		}
	}
	return nil
}

func newInitCmd(g *globals) *cobra.Command {
	var dir string
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write the no-op managed files and check that they are wired in",
		Long: "Writes placeholder files that change nothing, so they can be wired into your\n" +
			"collector or Prometheus config before the first proposal. Existing files are kept\n" +
			"unless --force is given. Then checks the wiring of any collector source.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			if dir == "" {
				dir = cfg.Resolve(cfg.Output.Repo.Local)
				if dir == "" {
					dir = "."
				}
			}
			var files []emit.File
			for _, name := range cfg.Output.Emitters() {
				em, err := emit.New(name)
				if err != nil {
					return &ExitCodeError{Code: ExitConfig, Err: err}
				}
				fs, err := em.Placeholders(emit.Options{Dir: cfg.Output.Dir, Currency: cfg.Pricing.Currency, Extra: cfg.Output.EmitterOptions(name)})
				if err != nil {
					return err
				}
				files = append(files, fs...)
			}
			for _, f := range files {
				p := filepath.Join(dir, filepath.FromSlash(f.Path))
				if _, err := os.Stat(p); err == nil && !force {
					fmt.Fprintf(g.stdout, "kept     %s (exists; --force to overwrite)\n", p)
					continue
				}
				if err := writeFiles(dir, []emit.File{f}); err != nil {
					return err
				}
				fmt.Fprintf(g.stdout, "wrote    %s\n", p)
			}
			for _, name := range cfg.Output.Emitters() {
				printNextSteps(g, cfg, name)
			}
			// Wiring check for collector sources.
			for _, spec := range cfg.Sources {
				if err := wiringCheck(g, spec, dir); err != nil {
					return err
				}
			}
			_ = ctx
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "config repo checkout to write into (default output.repo.local or .)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing managed files")
	return cmd
}

func printNextSteps(g *globals, cfg *config.Config, emitter string) {
	fmt.Fprintln(g.stdout)
	switch emitter {
	case "kps-values":
		fmt.Fprintln(g.stdout, "Next (kps-values): set output.options.valuesFile to the file holding your")
		fmt.Fprintln(g.stdout, "kube-prometheus-stack values (a values.yaml or an Argo CD Application). Nothing else")
		fmt.Fprintln(g.stdout, "is needed: the first proposal adds each list it needs, with the chart's default")
		fmt.Fprintln(g.stdout, "entries kept, and a region Weir owns:")
		fmt.Fprintln(g.stdout)
		fmt.Fprint(g.stdout, emitters.KPSMarkerHelp())
		fmt.Fprintln(g.stdout, "\nWeir reads the chart's defaults from the Argo CD Application (repoURL, chart,")
		fmt.Fprintln(g.stdout, "targetRevision), or from output.options.chart {repo, name, version} or")
		fmt.Fprintln(g.stdout, "output.options.chartValues. You may add the regions yourself to choose where they go.")
	case "otelcol":
		fmt.Fprintf(g.stdout, "Next: load %s with an extra --config and add the processors to every metrics pipeline:\n\n", filepath.Join(cfg.Output.Dir, "otelcol-processors.yaml"))
		fmt.Fprintln(g.stdout, "  service:\n    pipelines:\n      metrics:\n        processors: [memory_limiter, k8sattributes, filter/weir, transform/weir, batch]")
		fmt.Fprintln(g.stdout, "\nCollector config merging replaces lists, so keep the processors list in your own file.")
	case "promrelabel":
		fmt.Fprintln(g.stdout, "Next: in prometheus.yml, under each scrape job's metric_relabel_configs, add:\n\n  metric_relabel_configs:\n    # weir:begin\n    # weir:end\n\nand set output.options.prometheusConfig: prometheus.yml")
	case "servicemonitor":
		fmt.Fprintf(g.stdout, "Next: add `components: [./%s]` to your kustomization.yaml and list target monitors in output.options.targets.\n", cfg.Output.Dir)
	}
}

// wiringCheck reports whether a collector source's configs have the Weir
// processors wired in.
func wiringCheck(g *globals, spec source.Spec, dir string) error {
	if spec.Type != "collector" {
		return nil
	}
	var o collector.Options
	if err := spec.Decode(&o); err != nil {
		return err
	}
	fmt.Fprintln(g.stdout, "\nWiring check:")
	for _, f := range append(o.Files, filesFrom(o.RepoPaths)...) {
		data, err := os.ReadFile(filepath.Join(dir, f.Path))
		if err != nil {
			fmt.Fprintf(g.stdout, "  %s: cannot read (%v)\n", f.Path, err)
			continue
		}
		cfgs, err := collector.Parse(data)
		if err != nil {
			fmt.Fprintf(g.stdout, "  %s: %v\n", f.Path, err)
			continue
		}
		for _, c := range cfgs {
			state := "OK"
			if !c.WiredFilter || !c.WiredTransform {
				var miss []string
				if !c.WiredFilter {
					miss = append(miss, "filter/weir")
				}
				if !c.WiredTransform {
					miss = append(miss, "transform/weir")
				}
				state = "missing " + strings.Join(miss, " and ")
			}
			fmt.Fprintf(g.stdout, "  %s (%s): %s\n", f.Path, c.Tier, state)
		}
	}
	return nil
}

func filesFrom(paths []string) []collector.File {
	var out []collector.File
	for _, p := range paths {
		out = append(out, collector.File{Path: p})
	}
	return out
}
