package emitters

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func init() { emit.Register("kps-values", func() emit.Emitter { return &kpsValues{} }) }

// kpsValues writes drop rules into the metricRelabelings lists of a
// kube-prometheus-stack Helm values file (a values.yaml, or an Argo CD
// Application with the values embedded). Weir only rewrites named
// '# weir:begin <values path>' / '# weir:end' regions; everything outside
// them stays byte-for-byte. When a list needs rules and has no region,
// Weir adds the region at the end of the list, creating the list (and its
// parent keys) when the values do not set it. Helm replaces lists instead
// of merging them, so a list Weir creates starts with the chart's default
// entries.
//
// Options (output.options):
//
//	valuesFile:  values file(s) in the repo
//	fullname:    the chart's fullname, for its own Prometheus, Alertmanager,
//	             operator and Thanos sidecar jobs (<fullname>-prometheus, ...)
//	jobs:        extra or overriding job -> values path entries; a key may be
//	             "job" or "job:metrics_path"
//	chart:       {repo, name, version} for the chart defaults; default: the
//	             Argo CD Application in the values file
//	chartValues: the chart's values.yaml instead of downloading the chart
//	addRegions:  false to require hand-placed regions
type kpsValues struct {
	files    []string
	fullname string
	jobs     map[string]string
	// addRegions lets Weir create missing lists and regions itself.
	addRegions  bool
	chart       *chartRef
	chartValues string
	client      *http.Client
	charts      map[chartRef]*chartValues
}

// kpsTopKeys are top-level kube-prometheus-stack values keys, used to find
// where the values live inside a file.
var kpsTopKeys = []string{
	"kubeApiServer", "kubelet", "kubeControllerManager", "kubeScheduler", "kubeProxy", "kubeEtcd",
	"coreDns", "kubeDns", "prometheus", "alertmanager", "prometheusOperator", "grafana",
	"kube-state-metrics", "prometheus-node-exporter", "kubeStateMetrics", "nodeExporter",
	"defaultRules", "fullnameOverride", "nameOverride", "crds", "global", "thanosRuler",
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
	k.addRegions, k.chart, k.chartValues = true, nil, ""
	k.charts = map[chartRef]*chartValues{}
	if v, ok := extra["addRegions"]; ok {
		b, ok := v.(bool)
		if !ok {
			return fmt.Errorf("addRegions: want true or false")
		}
		k.addRegions = b
	}
	if v, ok := extra["chartValues"]; ok {
		s, ok := v.(string)
		if !ok || s == "" {
			return fmt.Errorf("chartValues: want the path of the chart's values.yaml")
		}
		k.chartValues = s
	}
	if v, ok := extra["chart"]; ok {
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("chart: want {repo, name, version}")
		}
		ref := chartRef{}
		ref.Repo, _ = m["repo"].(string)
		ref.Name, _ = m["name"].(string)
		ref.Version = fmt.Sprint(m["version"])
		if ref.Repo == "" || ref.Name == "" || m["version"] == nil {
			return fmt.Errorf("chart: repo, name and version are required")
		}
		k.chart = &ref
	}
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
	contents := make([]string, len(k.files))
	for i, file := range k.files {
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
		contents[i] = string(data)
	}
	if k.addRegions && len(k.files) > 0 {
		if err := k.addMissingRegions(ctx, opts, contents, rules); err != nil {
			return nil, err
		}
	}
	filled := map[string]bool{}
	for i, file := range k.files {
		var bad []string
		out, n, err := emit.ReplaceMarkers(contents[i], func(region string) []string {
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

// addMissingRegions creates, in the values file where most of the path
// already exists, each list that needs rules but has no region. A list
// Weir creates starts with the chart's default entries, because setting a
// list in values replaces the chart's default for it.
func (k *kpsValues) addMissingRegions(ctx context.Context, opts emit.Options, contents []string, rules map[string][]string) error {
	top := map[string]bool{}
	for _, t := range kpsTopKeys {
		top[t] = true
	}
	paths := make([]string, 0, len(rules))
	for p := range rules {
		top[strings.SplitN(p, ".", 2)[0]] = true
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if len(rules[p]) == 0 || hasRegion(contents, p) {
			continue
		}
		parts := strings.Split(p, ".")
		best, bestDepth := -1, -1
		var bestRoot []string
		var bestIndent int
		for i, c := range contents {
			lines := strings.Split(c, "\n")
			ls := scanYAML(lines)
			root, ind, ok := valuesRoot(ls, top)
			if !ok {
				continue
			}
			if d := prefixDepth(ls, root, parts); d > bestDepth {
				best, bestDepth, bestRoot, bestIndent = i, d, root, ind
			}
		}
		if best < 0 {
			return fmt.Errorf("cannot find kube-prometheus-stack values in %s to add %s; add '# weir:begin %s' / '# weir:end' inside that list yourself",
				strings.Join(k.files, ", "), p, p)
		}
		lines := strings.Split(contents[best], "\n")
		file := k.files[best]
		out, err := ensureList(lines, bestRoot, bestIndent, parts, p, func() ([]string, string, error) {
			cv, err := k.chartFor(ctx, opts, file, lines)
			if err != nil {
				return nil, "", fmt.Errorf("adding %s to %s: Weir copies the chart's default entries into a list it creates, because Helm replaces lists: %w", p, file, err)
			}
			items, err := cv.defaultList(parts)
			return items, cv.label + " default for this list, kept by Weir (a list set in values replaces the chart's)", err
		})
		if err != nil {
			return err
		}
		contents[best] = strings.Join(out, "\n")
	}
	return nil
}

func hasRegion(contents []string, name string) bool {
	for _, c := range contents {
		for _, l := range strings.Split(c, "\n") {
			t := strings.TrimSpace(l)
			if strings.HasPrefix(t, emit.BeginMarker) && strings.TrimSpace(strings.TrimPrefix(t, emit.BeginMarker)) == name {
				return true
			}
		}
	}
	return false
}

// chartFor finds the chart's default values: output.options.chartValues,
// then output.options.chart, then the chart of an Argo CD Application in
// the values file itself.
func (k *kpsValues) chartFor(ctx context.Context, opts emit.Options, file string, lines []string) (*chartValues, error) {
	if k.chartValues != "" {
		ref := chartRef{Name: "chartValues", Version: k.chartValues}
		if cv := k.charts[ref]; cv != nil {
			return cv, nil
		}
		data, ok, err := []byte(nil), false, error(nil)
		if opts.ReadExisting != nil {
			data, ok, err = opts.ReadExisting(ctx, k.chartValues)
		}
		if err == nil && !ok {
			data, err = os.ReadFile(k.chartValues)
		}
		if err != nil {
			return nil, fmt.Errorf("chartValues %s: %w", k.chartValues, err)
		}
		cv, err := parseValues("chart", data)
		if err != nil {
			return nil, err
		}
		k.charts[ref] = cv
		return cv, nil
	}
	var ref chartRef
	switch {
	case k.chart != nil:
		ref = *k.chart
	default:
		r, ok := detectChart(lines)
		if !ok {
			return nil, fmt.Errorf("%s does not name its chart (an Argo CD Application's repoURL, chart and targetRevision); set output.options.chart: {repo, name, version} or output.options.chartValues", file)
		}
		ref = r
	}
	if cv := k.charts[ref]; cv != nil {
		return cv, nil
	}
	cv, err := fetchChart(ctx, k.client, ref)
	if err != nil {
		return nil, err
	}
	k.charts[ref] = cv
	return cv, nil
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
		return []string{"# <the chart's default entries for this list, copied by Weir>", "# weir:begin " + p, "# weir:end"}
	})
	return b.String()
}

// KPSMarkerHelp is the marker snippet `weir init` prints.
func KPSMarkerHelp() string {
	return kpsMarkerHelp([]string{
		kpsJobs["apiserver"], kpsKubelet["/metrics"], kpsKubelet["/metrics/cadvisor"],
	})
}
