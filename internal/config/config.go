// Package config loads and validates weir.yaml (FR-44).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

// Mode controls how far a run goes.
type Mode string

const (
	ModeReport  Mode = "report"  // analyze and report only
	ModePlan    Mode = "plan"    // also render rules and a diff
	ModePropose Mode = "propose" // also open or update the pull request
)

// Config is the whole weir.yaml.
type Config struct {
	Version     int           `yaml:"version"`
	Mode        Mode          `yaml:"mode"`
	Window      Duration      `yaml:"window"`
	MinAge      Duration      `yaml:"minAge"`
	Schedule    Schedule      `yaml:"schedule"`
	Sources     []source.Spec `yaml:"sources"`
	Pricing     Pricing       `yaml:"pricing"`
	Protected   []Protected   `yaml:"protected"`
	Limits      Limits        `yaml:"limits"`
	Owners      Owners        `yaml:"owners"`
	Analysis    Analysis      `yaml:"analysis"`
	Output      Output        `yaml:"output"`
	Evidence    Evidence      `yaml:"evidence"`
	SelfMetrics SelfMetrics   `yaml:"selfMetrics"`
	State       State         `yaml:"state"`
	Snooze      Duration      `yaml:"snooze"`
	Verify      VerifyConfig  `yaml:"verify"`

	// BaseDir is the directory of the config file.
	BaseDir string `yaml:"-"`
}

// Schedule configures `weir run` (see deployment plan §4).
type Schedule struct {
	Collect  Duration `yaml:"collect"`
	Snapshot Duration `yaml:"snapshot"`
	// Propose is either a duration ("168h", "7d") or "Mon 06:00".
	Propose  string   `yaml:"propose"`
	Verify   Duration `yaml:"verify"`
	Timezone string   `yaml:"timezone"`
}

// Pricing converts series and bytes into money (FR-14).
type Pricing struct {
	Currency       string  `yaml:"currency"`
	PerSeriesMonth float64 `yaml:"perSeriesMonth"`
	PerGB          float64 `yaml:"perGB"`
}

// Protected is one entry of the protected list (FR-28). Name and Label
// values are regular expressions, anchored.
type Protected struct {
	Name      string            `yaml:"name"`
	Namespace string            `yaml:"namespace"`
	Team      string            `yaml:"team"`
	Labels    map[string]string `yaml:"labels"`
	Reason    string            `yaml:"reason"`
}

// Limits caps the size of one change (FR-31).
type Limits struct {
	MaxSeriesPercentPerPR float64 `yaml:"maxSeriesPercentPerPR"`
	MaxFindingsPerPR      int     `yaml:"maxFindingsPerPR"`
}

// Owners configures grouping (FR-47).
type Owners struct {
	Labels []string `yaml:"labels"`
}

// Analysis tunes the analyzer.
type Analysis struct {
	// MaxSeriesPerMetric bounds the per-metric series sample.
	MaxSeriesPerMetric int `yaml:"maxSeriesPerMetric"`
	// InstanceLabels identify the producing instance; aggregating them
	// away is cross-instance ("case 2") and report-only in the MVP.
	InstanceLabels []string `yaml:"instanceLabels"`
	// MinLabelCardinality ignores labels with fewer values.
	MinLabelCardinality int `yaml:"minLabelCardinality"`
	// MinSaving drops findings below this monthly saving.
	MinSaving float64 `yaml:"minSaving"`
	// Include / Exclude limit analysed metric names (regex).
	Include string `yaml:"include"`
	Exclude string `yaml:"exclude"`
}

// Output configures emitters and delivery.
type Output struct {
	// Emitter renders every finding no route claims.
	Emitter string         `yaml:"emitter"`
	Dir     string         `yaml:"dir"`
	Repo    Repo           `yaml:"repo"`
	Options map[string]any `yaml:"options"`
	// Routes send metrics to other emitters by the labels of their series,
	// for stacks where metrics arrive by more than one path (Prometheus
	// scrapes and an OpenTelemetry Collector). The first match wins.
	Routes []Route `yaml:"routes"`
}

// Route sends the metrics whose series all match Match to Emitter.
type Route struct {
	Emitter string `yaml:"emitter"`
	// Match maps a label name to an anchored regex, e.g. {job: "otel-.*"}.
	// A missing label matches as the empty string.
	Match map[string]string `yaml:"match"`
	// Options are merged over output.options for this emitter.
	Options map[string]any `yaml:"options"`
}

// Emitters lists the default emitter and every routed one, without
// duplicates, default first.
func (o Output) Emitters() []string {
	out := []string{o.Emitter}
	for _, r := range o.Routes {
		if !slices.Contains(out, r.Emitter) {
			out = append(out, r.Emitter)
		}
	}
	return out
}

// EmitterOptions returns output.options with every route's options for
// emitter merged over them.
func (o Output) EmitterOptions(emitter string) map[string]any {
	out := map[string]any{}
	for k, v := range o.Options {
		out[k] = v
	}
	for _, r := range o.Routes {
		if r.Emitter != emitter {
			continue
		}
		for k, v := range r.Options {
			out[k] = v
		}
	}
	return out
}

// Repo is the config repository PRs are opened against (FR-35).
type Repo struct {
	Provider string `yaml:"provider"` // github | gitlab
	Name     string `yaml:"name"`     // owner/repo or group/project
	Base     string `yaml:"base"`
	Branch   string `yaml:"branch"`
	APIURL   string `yaml:"apiURL"`
	// Local is a local checkout used instead of a provider (dry runs, tests).
	Local string         `yaml:"local"`
	Auth  secret.GitAuth `yaml:"auth"`
	// Labels are added to the PR.
	Labels []string `yaml:"labels"`
}

// Evidence controls what evidence may contain (FR-54).
type Evidence struct {
	ShowLabelValues  bool `yaml:"showLabelValues"`
	ShowAdhocQueries bool `yaml:"showAdhocQueries"`
	MaxUsedBy        int  `yaml:"maxUsedBy"`
}

// SelfMetrics configures FR-46 push targets.
type SelfMetrics struct {
	OTLPEndpoint   string `yaml:"otlpEndpoint"`
	PushgatewayURL string `yaml:"pushgatewayURL"`
	Job            string `yaml:"job"`
}

// State configures the state store.
type State struct {
	Type   string `yaml:"type"` // file | gitBranch | none
	Path   string `yaml:"path"`
	Branch string `yaml:"branch"`
}

// VerifyConfig configures post-merge measurement (FR-38).
type VerifyConfig struct {
	// Settle is how long after merge to wait before measuring.
	Settle Duration `yaml:"settle"`
}

// Defaults applied to an empty config.
func (c *Config) applyDefaults() {
	if c.Version == 0 {
		c.Version = 1
	}
	if c.Mode == "" {
		c.Mode = ModeReport
	}
	if c.Window == 0 {
		c.Window = Duration(30 * 24 * time.Hour)
	}
	if c.MinAge == 0 {
		c.MinAge = Duration(14 * 24 * time.Hour)
	}
	if c.Schedule.Collect == 0 {
		c.Schedule.Collect = Duration(time.Hour)
	}
	if c.Schedule.Snapshot == 0 {
		c.Schedule.Snapshot = Duration(24 * time.Hour)
	}
	if c.Schedule.Propose == "" {
		c.Schedule.Propose = "Mon 06:00"
	}
	if c.Schedule.Verify == 0 {
		c.Schedule.Verify = Duration(24 * time.Hour)
	}
	if c.Schedule.Timezone == "" {
		c.Schedule.Timezone = "UTC"
	}
	if c.Pricing.Currency == "" {
		c.Pricing.Currency = "USD"
	}
	if c.Limits.MaxSeriesPercentPerPR == 0 {
		c.Limits.MaxSeriesPercentPerPR = 20
	}
	if len(c.Owners.Labels) == 0 {
		c.Owners.Labels = []string{"team", "namespace", "service", "job"}
	}
	if c.Analysis.MaxSeriesPerMetric == 0 {
		c.Analysis.MaxSeriesPerMetric = 20000
	}
	if len(c.Analysis.InstanceLabels) == 0 {
		c.Analysis.InstanceLabels = DefaultInstanceLabels
	}
	if c.Analysis.MinLabelCardinality == 0 {
		c.Analysis.MinLabelCardinality = 2
	}
	if c.Output.Emitter == "" {
		c.Output.Emitter = "otelcol"
	}
	if c.Output.Dir == "" {
		c.Output.Dir = "weir"
	}
	if c.Output.Repo.Base == "" {
		c.Output.Repo.Base = "main"
	}
	if c.Output.Repo.Branch == "" {
		c.Output.Repo.Branch = "weir/proposal"
	}
	if c.Evidence.MaxUsedBy == 0 {
		c.Evidence.MaxUsedBy = 5
	}
	if c.SelfMetrics.Job == "" {
		c.SelfMetrics.Job = "weir"
	}
	if c.State.Type == "" {
		c.State.Type = "file"
	}
	if c.State.Path == "" {
		c.State.Path = ".weir/state.json"
	}
	if c.State.Branch == "" {
		c.State.Branch = "weir-state"
	}
	if c.Snooze == 0 {
		c.Snooze = Duration(30 * 24 * time.Hour)
	}
	if c.Verify.Settle == 0 {
		c.Verify.Settle = Duration(24 * time.Hour)
	}
}

// DefaultInstanceLabels identify a producing instance.
var DefaultInstanceLabels = []string{
	"job", "instance", "pod", "pod_name", "container", "container_name", "node", "nodename",
	"host", "hostname", "namespace", "service_instance_id", "endpoint",
	// OTel resource attributes as translated by Prometheus exporters.
	"k8s_pod_name", "k8s_pod_uid", "k8s_node_name", "k8s_container_name", "k8s_namespace_name",
	"k8s_deployment_name", "k8s_replicaset_name", "k8s_statefulset_name", "k8s_daemonset_name",
	"host_name", "host_id", "service_instance_id", "cloud_availability_zone",
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	abs, _ := filepath.Abs(path)
	c.BaseDir = filepath.Dir(abs)
	return c, nil
}

// Parse parses and validates config bytes.
func Parse(raw []byte) (*Config, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	if err := rejectInlineSecrets(&root, ""); err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// secretKeys are keys whose scalar values must never be inline (FR-44).
var secretKeys = map[string]bool{
	"token": true, "password": true, "secret": true, "privatekey": true, "apikey": true,
	"bearertoken": true, "clientsecret": true,
}

func rejectInlineSecrets(n *yaml.Node, path string) error {
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for i, c := range n.Content {
			p := path
			if n.Kind == yaml.SequenceNode {
				p = fmt.Sprintf("%s[%d]", path, i)
			}
			if err := rejectInlineSecrets(c, p); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			p := strings.TrimPrefix(path+"."+k.Value, ".")
			if secretKeys[strings.ToLower(k.Value)] && v.Kind == yaml.ScalarNode && v.Value != "" {
				return fmt.Errorf("line %d: inline secret %q is not allowed; use %sEnv or %sFile", k.Line, p, k.Value, k.Value)
			}
			if err := rejectInlineSecrets(v, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// Validate checks semantic constraints.
func (c *Config) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }

	if c.Version != 1 {
		add("version: unsupported config version %d (supported: 1)", c.Version)
	}
	switch c.Mode {
	case ModeReport, ModePlan, ModePropose:
	default:
		add("mode: must be report, plan or propose, got %q", c.Mode)
	}
	if c.Window.D() < 24*time.Hour {
		add("window: must be at least 1d")
	}
	if c.MinAge.D() < 0 {
		add("minAge: must not be negative")
	}
	if _, err := ParseProposeSchedule(c.Schedule.Propose); err != nil {
		add("schedule.propose: %v", err)
	}
	if _, err := time.LoadLocation(c.Schedule.Timezone); err != nil {
		add("schedule.timezone: %v", err)
	}
	names := map[string]bool{}
	for i, s := range c.Sources {
		if s.Type == "" {
			add("sources[%d]: type is required", i)
		}
		if names[s.Name] {
			add("sources[%d]: duplicate source name %q (set name: to disambiguate)", i, s.Name)
		}
		names[s.Name] = true
	}
	if c.Pricing.PerSeriesMonth < 0 || c.Pricing.PerGB < 0 {
		add("pricing: prices must not be negative")
	}
	for i, p := range c.Protected {
		if p.Name == "" && p.Namespace == "" && p.Team == "" && len(p.Labels) == 0 {
			add("protected[%d]: set at least one of name, namespace, team, labels", i)
		}
		for _, re := range append([]string{p.Name, p.Namespace, p.Team}, mapValues(p.Labels)...) {
			if re == "" {
				continue
			}
			if _, err := regexp.Compile("^(?:" + re + ")$"); err != nil {
				add("protected[%d]: invalid regex %q: %v", i, re, err)
			}
		}
	}
	for i, r := range c.Output.Routes {
		if r.Emitter == "" {
			add("output.routes[%d]: emitter is required", i)
		}
		if len(r.Match) == 0 {
			add("output.routes[%d]: match needs at least one label", i)
		}
		for l, re := range r.Match {
			if _, err := regexp.Compile("^(?:" + re + ")$"); err != nil {
				add("output.routes[%d].match.%s: invalid regex %q: %v", i, l, re, err)
			}
		}
	}
	if c.Limits.MaxSeriesPercentPerPR <= 0 || c.Limits.MaxSeriesPercentPerPR > 100 {
		add("limits.maxSeriesPercentPerPR: must be in (0, 100]")
	}
	for _, re := range []string{c.Analysis.Include, c.Analysis.Exclude} {
		if re == "" {
			continue
		}
		if _, err := regexp.Compile("^(?:" + re + ")$"); err != nil {
			add("analysis: invalid regex %q: %v", re, err)
		}
	}
	switch c.Output.Repo.Provider {
	case "", "github", "gitlab":
	default:
		add("output.repo.provider: must be github or gitlab, got %q", c.Output.Repo.Provider)
	}
	if c.Mode == ModePropose && c.Output.Repo.Provider == "" && c.Output.Repo.Local == "" {
		add("output.repo: mode propose needs output.repo.provider (github or gitlab) or output.repo.local")
	}
	if c.Output.Repo.Provider != "" && c.Output.Repo.Name == "" {
		add("output.repo.name: required with a provider")
	}
	switch c.State.Type {
	case "file", "gitBranch", "none":
	default:
		add("state.type: must be file, gitBranch or none, got %q", c.State.Type)
	}
	if c.State.Type == "gitBranch" && c.Output.Repo.Provider == "" {
		add("state.type gitBranch needs output.repo.provider")
	}
	if len(errs) > 0 {
		return errors.New("invalid config:\n  - " + strings.Join(errs, "\n  - "))
	}
	return nil
}

// Resolve returns p relative to the config directory when not absolute.
func (c *Config) Resolve(p string) string {
	if p == "" || filepath.IsAbs(p) || c.BaseDir == "" {
		return p
	}
	return filepath.Join(c.BaseDir, p)
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// Error marks configuration problems found at run time (exit code 2).
type Error struct{ Err error }

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }
