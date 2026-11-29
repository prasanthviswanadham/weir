// Package cli wires the weir command line (FR-40).
package cli

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/version"
)

// Exit codes (FR-48). They are part of the public interface.
const (
	ExitOK           = 0
	ExitError        = 1
	ExitBudget       = 3 // weir check: new waste over budget
	ExitIncomplete   = 4 // a required source failed (fail closed)
	ExitConfig       = 2 // invalid config or usage
	ExitNothingToSay = 0
)

// ExitError carries an exit code through cobra.
type ExitCodeError struct {
	Code int
	Err  error
}

func (e *ExitCodeError) Error() string { return e.Err.Error() }
func (e *ExitCodeError) Unwrap() error { return e.Err }

type globals struct {
	configPath string
	logLevel   string
	logFormat  string
	stdout     io.Writer
	stderr     io.Writer
	logger     *slog.Logger
}

// Execute runs the CLI and returns the process exit code.
func Execute(args []string, stdout, stderr io.Writer) int {
	g := &globals{stdout: stdout, stderr: stderr}
	root := newRoot(g)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.Execute()
	if err == nil {
		return ExitOK
	}
	var ec *ExitCodeError
	if asExit(err, &ec) {
		if ec.Err != nil && ec.Code != ExitBudget {
			fmt.Fprintln(stderr, "error:", ec.Err)
		}
		return ec.Code
	}
	fmt.Fprintln(stderr, "error:", err)
	return ExitError
}

func asExit(err error, target **ExitCodeError) bool {
	for err != nil {
		if e, ok := err.(*ExitCodeError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func newRoot(g *globals) *cobra.Command {
	root := &cobra.Command{
		Use:           "weir",
		Short:         "Find unused telemetry and propose reviewed changes to stop collecting it",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			g.logger = newLogger(g.stderr, g.logLevel, g.logFormat)
			return nil
		},
	}
	root.PersistentFlags().StringVarP(&g.configPath, "config", "c", envOr("WEIR_CONFIG", "weir.yaml"), "path to weir.yaml")
	root.PersistentFlags().StringVar(&g.logLevel, "log-level", envOr("WEIR_LOG_LEVEL", "info"), "debug, info, warn or error")
	root.PersistentFlags().StringVar(&g.logFormat, "log-format", envOr("WEIR_LOG_FORMAT", "text"), "text or json")

	root.AddCommand(newVersionCmd(g), newConfigCmd(g))
	addPipelineCommands(root, g)
	return root
}

func newVersionCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintf(g.stdout, "weir %s (commit %s, built %s)\n", version.Version, version.Commit, version.Date)
			return nil
		},
	}
}

func newConfigCmd(g *globals) *cobra.Command {
	c := &cobra.Command{Use: "config", Short: "Work with weir.yaml"}
	c.AddCommand(&cobra.Command{
		Use:   "validate",
		Short: "Validate weir.yaml without contacting any source",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(g.configPath)
			if err != nil {
				return &ExitCodeError{Code: ExitConfig, Err: err}
			}
			fmt.Fprintf(g.stdout, "%s is valid: %d sources, mode %s, emitter %s\n", g.configPath, len(cfg.Sources), cfg.Mode, cfg.Output.Emitter)
			return nil
		},
	})
	return c
}

func (g *globals) loadConfig() (*config.Config, error) {
	cfg, err := config.Load(g.configPath)
	if err != nil {
		return nil, &ExitCodeError{Code: ExitConfig, Err: err}
	}
	return cfg, nil
}

func newLogger(w io.Writer, level, format string) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: lv}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
