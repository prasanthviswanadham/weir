package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/deliver/github"
	"github.com/prasanthviswanadham/weir/internal/deliver/gitlab"
	"github.com/prasanthviswanadham/weir/internal/deliver/local"
	"github.com/prasanthviswanadham/weir/internal/engine"
	"github.com/prasanthviswanadham/weir/internal/report"
	"github.com/prasanthviswanadham/weir/internal/selfmetrics"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/state"

	_ "github.com/prasanthviswanadham/weir/internal/state/gitbranch" // register state store
)

func init() {
	openProvider = func(cfg *config.Config, g *globals) (deliver.Provider, error) {
		r := cfg.Output.Repo
		switch r.Provider {
		case "github":
			return github.New(r.APIURL, r.Name, r.Base, r.Auth, nil)
		case "gitlab":
			return gitlab.New(r.APIURL, r.Name, r.Base, r.Auth, nil)
		case "":
			if r.Local != "" {
				return &local.Provider{Dir: cfg.Resolve(r.Local), Subdir: cfg.Output.Dir}, nil
			}
		}
		return nil, nil
	}
}

func newProposeCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "propose",
		Short: "Open or update the Weir pull request with the proposed rules",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			s, p, err := g.analyzeOnce(ctx)
			if err != nil {
				return err
			}
			if err := s.eng.SyncPRs(ctx, s.st); err != nil {
				g.logger.Warn("could not sync pull request state", "error", err)
			}
			// Guardrails depend on snoozes that SyncPRs may have added.
			p = s.eng.Analyze(p.Collected, s.st)
			res, err := s.eng.Propose(ctx, s.st, p)
			saveErr := s.close(ctx, true)
			if errors.Is(err, engine.ErrIncomplete) {
				return &ExitCodeError{Code: ExitIncomplete, Err: err}
			}
			if err != nil {
				return err
			}
			if saveErr != nil {
				return saveErr
			}
			printProposeResult(g, s.cfg, p, res)
			return nil
		},
	}
}

func printProposeResult(g *globals, cfg *config.Config, p *engine.Plan, res *engine.ProposeResult) {
	if res.NoChanges {
		fmt.Fprintln(g.stdout, "Nothing to propose: no finding passed every guardrail, or the repo already has these rules.")
		return
	}
	verb := "Updated"
	if res.Created {
		verb = "Opened"
	}
	fmt.Fprintf(g.stdout, "%s %s: %d changes, ~%s/month\n", verb, res.PR.URL, p.Totals.ProposedCount, report.Money(cfg.Pricing.Currency, p.Totals.ProposedSaving))
}

func newVerifyCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "verify [pr-number]",
		Short: "Measure the real drop after a Weir PR was merged and comment it on the PR",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			n := 0
			if len(args) == 1 {
				v, err := strconv.Atoi(strings.TrimPrefix(args[0], "#"))
				if err != nil {
					return &ExitCodeError{Code: ExitConfig, Err: fmt.Errorf("invalid PR number %q", args[0])}
				}
				n = v
			}
			s, err := g.open(ctx)
			if err != nil {
				return err
			}
			if s.eng.Repo == nil {
				_ = s.close(ctx, false)
				return &ExitCodeError{Code: ExitConfig, Err: engine.ErrNoRepo}
			}
			if err := s.eng.SyncPRs(ctx, s.st); err != nil {
				_ = s.close(ctx, false)
				return err
			}
			col, err := s.eng.Collect(ctx, s.st, engine.Phases{Snapshot: true})
			if err != nil {
				_ = s.close(ctx, false)
				return wrapRunErr(err)
			}
			results, err := s.eng.Verify(ctx, s.st, col, n)
			if cerr := s.close(ctx, true); err == nil {
				err = cerr
			}
			printVerify(g, s.cfg, results)
			return err
		},
	}
}

func printVerify(g *globals, cfg *config.Config, rs []engine.VerifyResult) {
	if len(rs) == 0 {
		fmt.Fprintln(g.stdout, "No merged Weir pull requests waiting for verification.")
		return
	}
	for _, r := range rs {
		if r.Skipped != "" {
			fmt.Fprintf(g.stdout, "#%d: skipped (%s)\n", r.PR.Number, r.Skipped)
			continue
		}
		posted := ""
		if r.Posted {
			posted = ", commented on the PR"
		}
		fmt.Fprintf(g.stdout, "#%d: removed %d of %d expected series, ~%s/month%s\n", r.PR.Number, r.MeasuredSeries, r.ExpectedSeries, report.Money(cfg.Pricing.Currency, r.Realised), posted)
	}
}

func newRevertCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "revert <pr-number>",
		Short: "Open a pull request that reverts a merged Weir PR, and snooze its findings",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			n, err := strconv.Atoi(strings.TrimPrefix(args[0], "#"))
			if err != nil {
				return &ExitCodeError{Code: ExitConfig, Err: fmt.Errorf("invalid PR number %q", args[0])}
			}
			s, err := g.open(ctx)
			if err != nil {
				return err
			}
			rev, err := s.eng.Revert(ctx, s.st, n)
			if cerr := s.close(ctx, err == nil); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(g.stdout, "Opened revert %s\n", rev.URL)
			return nil
		},
	}
}

func newCheckCmd(g *globals) *cobra.Command {
	var budget string
	var update bool
	cmd := &cobra.Command{
		Use:   "check",
		Short: "CI ratchet: fail when new waste exceeds a budget (exit code 3)",
		Long: "Compares the waste found now with the stored baseline. New findings whose saving\n" +
			"adds up to more than --budget fail the build. The first run records the baseline.\n" +
			"Budget is a percent of total monthly cost (\"5%\") or an amount (\"200\").",
		RunE: func(cmd *cobra.Command, _ []string) error {
			pct, abs, err := parseBudget(budget)
			if err != nil {
				return &ExitCodeError{Code: ExitConfig, Err: err}
			}
			ctx, cancel := signalContext()
			defer cancel()
			s, p, err := g.analyzeOnce(ctx)
			if err != nil {
				return err
			}
			if !p.Collected.Coverage.Complete() {
				_ = s.close(ctx, true)
				return &ExitCodeError{Code: ExitIncomplete, Err: engine.ErrIncomplete}
			}
			r := s.eng.Check(s.st, p, pct, abs, update)
			if err := s.close(ctx, true); err != nil {
				return err
			}
			cur := s.cfg.Pricing.Currency
			if r.FirstRun {
				fmt.Fprintf(g.stdout, "Baseline recorded: %s/month of waste.\n", report.Money(cur, r.Waste))
				return nil
			}
			fmt.Fprintf(g.stdout, "Waste %s/month (baseline %s). New waste %s/month in %d findings; budget %s/month.\n",
				report.Money(cur, r.Waste), report.Money(cur, r.Baseline), report.Money(cur, r.NewWaste), len(r.NewFindings), report.Money(cur, r.Budget))
			for _, f := range r.NewFindings {
				fmt.Fprintf(g.stdout, "  new: %s %s %s (%s/month)\n", f.ID, report.ActionText(f), f.Metric, report.Money(cur, f.Saving))
			}
			if r.Over {
				return &ExitCodeError{Code: ExitBudget, Err: fmt.Errorf("new waste over budget")}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&budget, "budget", "5%", "allowed new waste: percent of total cost (5%) or an amount (200)")
	cmd.Flags().BoolVar(&update, "update-baseline", false, "record the current waste as the new baseline")
	return cmd
}

func parseBudget(s string) (pct, abs float64, err error) {
	s = strings.TrimSpace(s)
	if v, ok := strings.CutSuffix(s, "%"); ok {
		pct, err = strconv.ParseFloat(v, 64)
		return pct, 0, err
	}
	abs, err = strconv.ParseFloat(s, 64)
	return 0, abs, err
}

func newRunCmd(g *globals) *cobra.Command {
	var tasks []string
	var reportFile string
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Scheduled entry point: run the tasks that are due (collect, snapshot, propose, verify)",
		Long: "Meant for an hourly CronJob or CI schedule. Each task runs when its interval in\n" +
			"schedule: has passed. --task forces tasks. What propose does depends on mode:\n" +
			"report writes a report, plan also renders the diff, propose opens or updates the PR.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			return g.run(ctx, tasks, reportFile)
		},
	}
	cmd.Flags().StringSliceVar(&tasks, "task", nil, "force tasks: collect, snapshot, propose, verify")
	cmd.Flags().StringVar(&reportFile, "report-file", "", "write the Markdown report here (default: <state dir>/report.md)")
	return cmd
}

func (g *globals) run(ctx context.Context, forced []string, reportFile string) error {
	s, err := g.open(ctx)
	if err != nil {
		return err
	}
	cfg := s.cfg
	now := s.eng.Now().UTC()
	loc, _ := time.LoadLocation(cfg.Schedule.Timezone)
	ps, _ := config.ParseProposeSchedule(cfg.Schedule.Propose)
	force := map[string]bool{}
	for _, t := range forced {
		force[t] = true
	}
	due := map[string]bool{
		"collect":  force["collect"] || config.IntervalDue(now, s.st.LastRun["collect"], cfg.Schedule.Collect.D()),
		"snapshot": force["snapshot"] || config.IntervalDue(now, s.st.LastRun["snapshot"], cfg.Schedule.Snapshot.D()),
		"propose":  force["propose"] || ps.Due(now, s.st.LastRun["propose"], loc),
		"verify":   force["verify"] || (s.eng.Repo != nil && config.IntervalDue(now, s.st.LastRun["verify"], cfg.Schedule.Verify.D())),
	}
	if len(forced) > 0 {
		for k := range due {
			due[k] = force[k]
		}
	}
	full := due["snapshot"] || due["propose"] || due["verify"]
	if !full && !due["collect"] {
		g.logger.Info("nothing due")
		return s.close(ctx, false)
	}
	ph := engine.Phases{Incremental: true, Snapshot: full}
	col, err := s.eng.Collect(ctx, s.st, ph)
	if err != nil {
		_ = s.close(ctx, false)
		return wrapRunErr(err)
	}
	complete := col.Coverage.Complete()
	s.st.LastRun["collect"] = now
	g.logger.Info("collected", "items", len(col.Items), "references", len(col.References), "queryEvents", col.QueryEvents, "complete", complete)

	var plan *engine.Plan
	var runErr error
	if full {
		if s.eng.Repo != nil {
			if err := s.eng.SyncPRs(ctx, s.st); err != nil {
				g.logger.Warn("could not sync pull request state", "error", err)
			}
		}
		plan = s.eng.Analyze(col, s.st)
		if complete {
			s.st.LastRun["snapshot"] = now
		}
		g.logger.Info("analysed", "findings", len(plan.Findings), "waste", plan.Totals.WasteMonthly, "proposed", plan.Totals.ProposedCount)
	}
	if due["propose"] && plan != nil {
		if err := writeRunReport(cfg, plan, reportFile); err != nil {
			g.logger.Warn("could not write report", "error", err)
		}
		switch {
		case !complete:
			runErr = &ExitCodeError{Code: ExitIncomplete, Err: engine.ErrIncomplete}
		case cfg.Mode == config.ModePlan:
			if err := s.eng.Render(ctx, plan); err != nil {
				runErr = err
			} else {
				g.logger.Info("plan rendered", "files", len(plan.Files), "diffBytes", len(plan.Diff))
				s.st.LastRun["propose"] = now
			}
		case cfg.Mode == config.ModePropose:
			res, err := s.eng.Propose(ctx, s.st, plan)
			if err != nil {
				runErr = err
			} else {
				if res.PR != nil {
					g.logger.Info("pull request", "url", res.PR.URL, "created", res.Created)
				} else {
					g.logger.Info("nothing to propose")
				}
				s.st.LastRun["propose"] = now
			}
		default:
			s.st.LastRun["propose"] = now
		}
	}
	if due["verify"] && s.eng.Repo != nil && complete {
		rs, err := s.eng.Verify(ctx, s.st, col, 0)
		if err != nil {
			g.logger.Warn("verify failed", "error", err)
		} else {
			for _, r := range rs {
				g.logger.Info("verify", "pr", r.PR.Number, "measuredSeries", r.MeasuredSeries, "skipped", r.Skipped)
			}
			s.st.LastRun["verify"] = now
		}
	}
	if err := s.close(ctx, true); err != nil {
		return err
	}
	if err := pushSelfMetrics(ctx, cfg, s.st, plan, col, now); err != nil {
		g.logger.Warn("self-metrics", "error", err)
	}
	return runErr
}

func writeRunReport(cfg *config.Config, p *engine.Plan, path string) error {
	if path == "" {
		dir := filepath.Dir(cfg.Resolve(cfg.State.Path))
		if cfg.State.Type != "file" {
			return nil
		}
		path = filepath.Join(dir, "report.md")
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	report.Markdown(f, reportData(cfg, p), report.Filter{}, false)
	return nil
}

func pushSelfMetrics(ctx context.Context, cfg *config.Config, st *state.State, p *engine.Plan, col *engine.Collected, now time.Time) error {
	if cfg.SelfMetrics.OTLPEndpoint == "" && cfg.SelfMetrics.PushgatewayURL == "" {
		return nil
	}
	cur := cfg.Pricing.Currency
	var ms []selfmetrics.Metric
	add := func(name, help string, v float64, kv ...string) {
		m := selfmetrics.Metric{Name: name, Help: help, Value: v, Labels: map[string]string{}}
		for i := 0; i+1 < len(kv); i += 2 {
			m.Labels[kv[i]] = kv[i+1]
		}
		ms = append(ms, m)
	}
	for task, t := range st.LastRun {
		add("weir_last_success_timestamp_seconds", "Last successful run of each task.", float64(t.Unix()), "task", task)
	}
	for _, s := range col.Coverage.Sources {
		v := 0.0
		if s.OK {
			v = 1
		}
		add("weir_source_up", "1 when the source was read successfully.", v, "source", s.Name, "type", s.Type)
	}
	var realised float64
	for _, pr := range st.PRs {
		realised += pr.RealisedSaving
	}
	add("weir_savings_realised_monthly", "Measured monthly savings of merged Weir PRs.", realised, "currency", cur)
	if p != nil {
		classes := map[string]float64{}
		blocked := map[string]float64{}
		for _, f := range p.Findings {
			classes[string(f.Class)]++
			for _, b := range f.BlockedBy {
				blocked[b.Guardrail]++
			}
		}
		for c, n := range classes {
			add("weir_findings", "Items by usage class.", n, "class", c)
		}
		for gname, n := range blocked {
			add("weir_rules_blocked", "Rules blocked by each guardrail in the last analysis.", n, "guardrail", gname)
		}
		add("weir_waste_monthly", "Monthly cost of telemetry Weir found unused.", p.Totals.WasteMonthly, "currency", cur)
		add("weir_savings_proposed_monthly", "Monthly saving in the current proposal.", p.Totals.ProposedSaving, "currency", cur)
		add("weir_cost_monthly", "Estimated monthly cost of all analysed telemetry.", p.Totals.TotalMonthly, "currency", cur)
		add("weir_series", "Active series analysed.", float64(p.Result.TotalSeries))
	}
	return selfmetrics.Push(ctx, cfg.SelfMetrics, ms, now)
}
