package emitters

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func init() { emit.Register("kps-values", func() emit.Emitter { return &kpsValues{} }) }

// kpsValues writes drop rules into the metricRelabelings lists of a
// kube-prometheus-stack Helm values file. Helm replaces lists instead of
// merging them, so Weir never writes a whole list: it fills named
// '# weir:begin <values path>' / '# weir:end' regions inside the lists the
// user already has, and the chart defaults and the user's own entries
// outside the markers stay as they are.
//
// Options (output.options):
//
//	valuesFile: values file(s) in the repo holding the marker regions
//	fullname:   the chart's fullname, for its own Prometheus, Alertmanager,
//	            operator and Thanos sidecar jobs (<fullname>-prometheus, ...)
//	jobs:       extra or overriding job -> values path entries; a key may be
//	            "job" or "job:metrics_path"
type kpsValues struct {
	files    []string
	fullname string
	jobs     map[string]string
}

const kpsFile = "kps-values.yaml"

// kpsJobs maps the job label kube-prometheus-stack's own ServiceMonitors
// produce to the values path of their metricRelabelings list.
var kpsJobs = map[string]string{
	"apiserver":               "kubeApiServer.serviceMonitor.metricRelabelings",
	"kube-controller-manager": "kubeControllerManager.serviceMonitor.metricRelabelings",
	"kube-scheduler":          "kubeScheduler.serviceMonitor.metricRelabelings",
	"kube-proxy":              "kubeProxy.serviceMonitor.metricRelabelings",
	"kube-etcd":               "kubeEtcd.serviceMonitor.metricRelabelings",
	"coredns":                 "coreDns.serviceMonitor.metricRelabelings",
	"kube-dns":                "kubeDns.serviceMonitor.metricRelabelings",
	"node-exporter":           "prometheus-node-exporter.prometheus.monitor.metricRelabelings",
	"kube-state-metrics":      "kube-state-metrics.prometheus.monitor.metricRelabelings",
}

// The kubelet ServiceMonitor scrapes several endpoints, each with its own list.
var kpsKubelet = map[string]string{
	"":                  "kubelet.serviceMonitor.metricRelabelings",
	"/metrics":          "kubelet.serviceMonitor.metricRelabelings",
	"/metrics/cadvisor": "kubelet.serviceMonitor.cAdvisorMetricRelabelings",
	"/metrics/probes":   "kubelet.serviceMonitor.probesMetricRelabelings",
}

// The chart's own components, by job suffix after <fullname>.
var kpsSelf = map[string]string{
	"-prometheus":       "prometheus.serviceMonitor.metricRelabelings",
	"-alertmanager":     "alertmanager.serviceMonitor.metricRelabelings",
	"-operator":         "prometheusOperator.serviceMonitor.metricRelabelings",
	"-thanos-discovery": "prometheus.thanosServiceMonitor.metricRelabelings",
}

func (*kpsValues) Name() string { return "kps-values" }

func (k *kpsValues) Configure(extra map[string]any) error {
	k.files, k.fullname, k.jobs = nil, "", map[string]string{}
	switch v := extra["valuesFile"].(type) {
	case nil:
	case string:
		k.files = []string{v}
	case []any:
		for i, x := range v {
			s, ok := x.(string)
			if !ok || s == "" {
				return fmt.Errorf("valuesFile[%d]: want a path", i)
			}
			k.files = append(k.files, s)
		}
	default:
		return fmt.Errorf("valuesFile: want a path or a list of paths")
	}
	if v, ok := extra["fullname"]; ok {
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("fullname: want a string")
		}
		k.fullname = s
	}
	if v, ok := extra["jobs"]; ok {
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("jobs: want a map of job to values path")
		}
		for job, p := range m {
			s, ok := p.(string)
			if !ok || !strings.HasSuffix(s, "elabelings") {
				return fmt.Errorf("jobs.%s: want a values path ending in a metricRelabelings list, got %v", job, p)
			}
			k.jobs[job] = s
		}
	}
	return nil
}

// valuesPath returns the list an origin's rules go into, or "".
func (k *kpsValues) valuesPath(o model.Origin) string {
	if p, ok := k.jobs[o.Job+":"+o.MetricsPath]; ok {
		return p
	}
	if p, ok := k.jobs[o.Job]; ok {
		return p
	}
	if o.Job == "kubelet" {
		return kpsKubelet[o.MetricsPath]
	}
	if p, ok := kpsJobs[o.Job]; ok {
		return p
	}
	if k.fullname != "" {
		if p, ok := kpsSelf[strings.TrimPrefix(o.Job, k.fullname)]; ok && strings.HasPrefix(o.Job, k.fullname) {
			return p
		}
	}
	return ""
}

// knownPaths lists every values path a region may name.
func (k *kpsValues) knownPaths() map[string]bool {
	out := map[string]bool{}
	for _, m := range []map[string]string{kpsJobs, kpsKubelet, kpsSelf, k.jobs} {
		for _, p := range m {
			out[p] = true
		}
	}
	return out
}

func (k *kpsValues) Supports(f *model.Finding) (bool, string) {
	if f.Action.Kind != model.ActionDrop {
		return false, "kube-prometheus-stack relabelling can only drop whole metrics without merging series"
	}
	if len(f.Origins) == 0 {
		return false, "no series sample, so the scrape job is unknown"
	}
	var bad []string
	for _, o := range f.Origins {
		if k.valuesPath(o) == "" {
			bad = append(bad, originText(o))
		}
	}
	if len(bad) > 0 {
		return false, "not scraped by a kube-prometheus-stack ServiceMonitor Weir knows (" + strings.Join(bad, ", ") +
			"); map the job in output.options.jobs or route it to another emitter"
	}
	return true, ""
}

func originText(o model.Origin) string {
	if o.Job == "" {
		return "no job label"
	}
	if o.MetricsPath != "" {
		return "job " + o.Job + " " + o.MetricsPath
	}
	return "job " + o.Job
}

// rulesByPath groups the proposed drops by the list they go into. A
// metric scraped by several jobs gets a rule in each job's list.
func (k *kpsValues) rulesByPath(fs []*model.Finding, currency string) map[string][]string {
	byPath := map[string][]*model.Finding{}
	for _, f := range Sorted(fs) {
		if f.Action.Kind != model.ActionDrop || f.Placement == model.PlaceReportOnly {
			continue
		}
		seen := map[string]bool{}
		for _, o := range f.Origins {
			if p := k.valuesPath(o); p != "" && !seen[p] {
				seen[p] = true
				byPath[p] = append(byPath[p], f)
			}
		}
	}
	out := map[string][]string{}
	for p, list := range byPath {
		out[p] = relabelRules(list, currency, true)
	}
	return out
}

func (k *kpsValues) Render(ctx context.Context, fs []*model.Finding, opts emit.Options) ([]emit.File, error) {
	if k.jobs == nil {
		if err := k.Configure(opts.Extra); err != nil {
			return nil, err
		}
	}
	rules := k.rulesByPath(fs, opts.Currency)
	files := []emit.File{{Path: path.Join(opts.Dir, kpsFile), Content: []byte(kpsSnippet(rules)), Mode: emit.ModeManaged}}

	known := k.knownPaths()
	filled := map[string]bool{}
	for _, file := range k.files {
		if opts.ReadExisting == nil {
			return nil, fmt.Errorf("valuesFile %s: no repository to read from", file)
		}
		data, ok, err := opts.ReadExisting(ctx, file)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("valuesFile %s not found in the repository", file)
		}
		var bad []string
		out, n, err := emit.ReplaceMarkers(string(data), func(region string) []string {
			if !known[region] {
				bad = append(bad, fmt.Sprintf("%q", region))
			}
			filled[region] = true
			if r := rules[region]; len(r) > 0 {
				return r
			}
			return []string{"# no metrics dropped by Weir"}
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if len(bad) > 0 {
			return nil, fmt.Errorf("%s: weir:begin regions must name a metricRelabelings values path, e.g. '# weir:begin kubeApiServer.serviceMonitor.metricRelabelings'; unknown: %s", file, strings.Join(bad, ", "))
		}
		if n == 0 {
			return nil, fmt.Errorf("%s has no '# weir:begin <values path>' / '# weir:end' regions; see `weir init`", file)
		}
		files = append(files, emit.File{Path: file, Content: []byte(out), Mode: emit.ModeMarkers})
	}
	if len(k.files) > 0 {
		var missing []string
		for p := range rules {
			if !filled[p] {
				missing = append(missing, p)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return nil, fmt.Errorf("no weir:begin region for %s in %s; add one inside each list:\n%s",
				strings.Join(missing, ", "), strings.Join(k.files, ", "), kpsMarkerHelp(missing))
		}
	}
	return files, nil
}

func (k *kpsValues) Placeholders(opts emit.Options) ([]emit.File, error) {
	return []emit.File{{Path: path.Join(opts.Dir, kpsFile), Content: []byte(kpsSnippet(nil)), Mode: emit.ModeManaged}}, nil
}

// kpsSnippet renders the rules as one nested values document, for review
// and for users who copy rules by hand.
func kpsSnippet(rules map[string][]string) string {
	var b strings.Builder
	b.WriteString(Header)
	b.WriteString("# Reference copy of the kube-prometheus-stack rules. Do not add this file to\n")
	b.WriteString("# valueFiles: Helm replaces lists, so it would drop the chart's default\n")
	b.WriteString("# relabelings. Put '# weir:begin <values path>' / '# weir:end' inside each\n")
	b.WriteString("# list in your own values and set output.options.valuesFile instead.\n")
	if len(rules) == 0 {
		b.WriteString("{}\n")
		return b.String()
	}
	paths := make([]string, 0, len(rules))
	for p := range rules {
		paths = append(paths, p)
	}
	writeTree(&b, paths, "", func(p string) []string { return rules[p] })
	return b.String()
}

// writeTree writes values paths as nested YAML keys, sharing common
// parents, with body(path) as each list's items.
func writeTree(b *strings.Builder, paths []string, indent string, body func(string) []string) {
	sort.Strings(paths)
	var prev []string
	for _, p := range paths {
		parts := strings.Split(p, ".")
		common := 0
		for common < len(prev) && common < len(parts)-1 && prev[common] == parts[common] {
			common++
		}
		for i := common; i < len(parts); i++ {
			fmt.Fprintf(b, "%s%s%s:\n", indent, strings.Repeat("  ", i), parts[i])
		}
		ind := indent + strings.Repeat("  ", len(parts))
		for _, l := range body(p) {
			b.WriteString(ind + l + "\n")
		}
		prev = parts[:len(parts)-1]
	}
}

// kpsMarkerHelp shows where the regions go for the given paths.
func kpsMarkerHelp(paths []string) string {
	var b strings.Builder
	writeTree(&b, paths, "  ", func(p string) []string {
		return []string{"# keep the chart's default entries for this list here", "# weir:begin " + p, "# weir:end"}
	})
	return b.String()
}

// KPSMarkerHelp is the marker snippet `weir init` prints.
func KPSMarkerHelp() string {
	return kpsMarkerHelp([]string{
		kpsJobs["apiserver"], kpsKubelet["/metrics"], kpsKubelet["/metrics/cadvisor"],
	})
}
