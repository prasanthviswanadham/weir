package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/engine"
	"github.com/prasanthviswanadham/weir/internal/ui"
	"github.com/prasanthviswanadham/weir/internal/version"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func newUICmd(g *globals) *cobra.Command {
	var addr string
	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Serve a local web page with the findings and the change each one needs (read-only)",
		Long: "Runs the analysis and serves the result on a local web page: cost and usage,\n" +
			"every finding with its evidence, the file changes this run would propose, the\n" +
			"change any single finding needs, and what blocks the rest. Refresh on the page\n" +
			"re-reads weir.yaml and runs again. The page never writes files or opens pull requests.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			if _, err := g.loadConfig(); err != nil {
				return err
			}
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return &ExitCodeError{Code: ExitConfig, Err: err}
			}
			if host, _, _ := net.SplitHostPort(ln.Addr().String()); !isLoopback(host) {
				fmt.Fprintf(g.stderr, "warning: %s is not a loopback address; the page has no login and shows your metric names, dashboards and costs\n", host)
			}
			srv := &ui.Server{Logger: g.logger, Run: func(ctx context.Context) (*ui.Result, error) { return g.uiRun(ctx) }}
			hs := &http.Server{Handler: srv.Handler(ctx), ReadHeaderTimeout: 10 * time.Second}
			srv.Start()
			fmt.Fprintf(g.stdout, "Weir UI on http://%s (Ctrl-C to stop). The first analysis is running.\n", ln.Addr())
			if u := codespaceURL(os.Getenv, ln.Addr()); u != "" {
				fmt.Fprintf(g.stdout, "In this Codespace, open %s (or the port in the Ports tab).\n", u)
			}
			errc := make(chan error, 1)
			go func() { errc <- hs.Serve(ln) }()
			select {
			case err := <-errc:
				if !errors.Is(err, http.ErrServerClosed) {
					return err
				}
			case <-ctx.Done():
			}
			sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer scancel()
			return hs.Shutdown(sctx)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8090", "address to listen on")
	return cmd
}

// codespaceURL is the forwarded address of a port in a GitHub Codespace,
// where 127.0.0.1 names the codespace and not the browser's machine.
func codespaceURL(getenv func(string) string, addr net.Addr) string {
	name, domain := getenv("CODESPACE_NAME"), getenv("GITHUB_CODESPACES_PORT_FORWARDING_DOMAIN")
	if name == "" || domain == "" {
		return ""
	}
	_, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return ""
	}
	return fmt.Sprintf("https://%s-%s.%s/", name, port, domain)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// uiRun runs one analysis and renders it, the way `weir plan` does.
func (g *globals) uiRun(ctx context.Context) (*ui.Result, error) {
	s, p, err := g.analyzeOnce(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.close(ctx, true); err != nil {
		return nil, err
	}
	snap := snapshotOf(s.cfg, p)
	if err := s.eng.Render(ctx, p); err != nil {
		snap.RenderError = err.Error()
	} else {
		snap.Files = p.FileDiffs
	}
	return &ui.Result{
		Snapshot: snap,
		Preview: func(ctx context.Context, id string) ([]engine.FileDiff, error) {
			return s.eng.Preview(ctx, p, id)
		},
	}, nil
}

func snapshotOf(cfg *config.Config, p *engine.Plan) *ui.Snapshot {
	labels := map[string][]model.LabelInfo{}
	for _, a := range p.Result.Items {
		labels[a.Item.Name] = ui.LabelsOf(a.Item)
	}
	return &ui.Snapshot{
		Generated: p.Collected.Now, Version: version.Version, Mode: string(cfg.Mode), Currency: cfg.Pricing.Currency,
		Window: config.FormatDuration(cfg.Window.D()), MinAge: config.FormatDuration(cfg.MinAge.D()),
		MaxPercent: cfg.Limits.MaxSeriesPercentPerPR, Incomplete: !p.Collected.Coverage.Complete(),
		Emitters: cfg.Output.Emitters(), Totals: p.Totals, TotalSeries: p.Result.TotalSeries,
		Coverage: p.Collected.Coverage, Notices: p.Result.Notices, Warnings: p.Collected.Warnings,
		Findings: p.Findings, Labels: labels, Files: []engine.FileDiff{},
	}
}
