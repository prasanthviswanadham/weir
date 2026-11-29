// Package model holds the data types shared by every stage of Weir:
// sources produce Items, References and QueryEvents; the analyzer turns
// them into Findings; emitters and delivery consume Findings.
//
// The package is public so that out-of-tree plug-ins can build against it.
package model

import (
	"sort"
	"time"
)

// Signal is the kind of telemetry an item belongs to.
type Signal string

const (
	SignalMetric Signal = "metric"
	// SignalLogStream and SignalSpanAttr are reserved for v0.2 / v0.3.
	SignalLogStream Signal = "log_stream"
	SignalSpanAttr  Signal = "span_attr"
)

// LabelLocation says where a backend label lives inside an OpenTelemetry
// Collector pipeline. It decides which actions can be applied safely.
type LabelLocation string

const (
	// LocationDatapoint labels vary within one producing instance
	// (for example http.route). Aggregating them away is "case 1" and
	// works with the stock transform processor.
	LocationDatapoint LabelLocation = "datapoint"
	// LocationInstance labels identify the producing instance
	// (job, instance, pod, node, k8s_*). Aggregating them away is
	// "case 2" and is report-only in the MVP.
	LocationInstance LabelLocation = "instance"
)

// LabelInfo describes one label of a metric.
type LabelInfo struct {
	Name        string        `json:"name"`
	Cardinality int           `json:"cardinality"`
	Location    LabelLocation `json:"location"`
	// Redundant is true when removing the label never merges two series,
	// i.e. its value is fully determined by the other labels.
	Redundant bool `json:"redundant"`
}

// LabelSet is one series' labels, without __name__.
type LabelSet map[string]string

// Owner groups findings by team or service (FR-47).
type Owner struct {
	Team      string `json:"team,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Service   string `json:"service,omitempty"`
}

// Key returns a stable grouping key.
func (o Owner) Key() string {
	switch {
	case o.Team != "":
		return "team:" + o.Team
	case o.Namespace != "":
		return "namespace:" + o.Namespace
	case o.Service != "":
		return "service:" + o.Service
	default:
		return "unowned"
	}
}

// Item is one piece of telemetry in the inventory.
type Item struct {
	Signal Signal `json:"signal"`
	// Name is the name as stored in the backend.
	Name string `json:"name"`
	// Type is counter, gauge, histogram, summary or unknown (from metadata).
	Type string `json:"type,omitempty"`
	Unit string `json:"unit,omitempty"`
	Help string `json:"help,omitempty"`
	// Family is the base name shared by histogram/summary series
	// (foo for foo_bucket, foo_sum, foo_count). Empty when not applicable.
	Family string `json:"family,omitempty"`
	// Members are the backend series names of a histogram or summary
	// family (foo_bucket, foo_sum, foo_count). Empty for plain metrics.
	Members []string `json:"members,omitempty"`
	// CollectorNames are candidate names of this item inside an
	// OpenTelemetry Collector pipeline (FR-51).
	CollectorNames []string `json:"collectorNames,omitempty"`
	// NameAmbiguous is true when a collector name candidate collides with
	// another item; such items are never proposed for the collector.
	NameAmbiguous bool                  `json:"nameAmbiguous,omitempty"`
	Labels        map[string]*LabelInfo `json:"labels"`
	Series        int64                 `json:"series"`
	// Sample is a bounded sample of the item's series used to estimate
	// savings and redundancy. It is never persisted or reported.
	Sample []LabelSet `json:"-"`
	// SampleComplete is true when Sample holds every series.
	SampleComplete bool          `json:"sampleComplete"`
	ScrapeInterval time.Duration `json:"scrapeInterval,omitempty"`
	SamplesPerDay  int64         `json:"samplesPerDay,omitempty"`
	BytesPerDay    int64         `json:"bytesPerDay,omitempty"`
	FirstSeen      time.Time     `json:"firstSeen,omitempty"`
	// ExistedAtMinAge is true when the backend shows the item existed
	// minAge ago. Used by the too-new guardrail (FR-29).
	ExistedAtMinAge bool `json:"existedAtMinAge"`
	// AgeChecked is true when the backend was asked about minAge; when
	// false the too-new guardrail falls back to FirstSeen.
	AgeChecked bool   `json:"ageChecked"`
	Owner      Owner  `json:"owner"`
	Source     string `json:"source"`
}

// SeriesNames returns the backend names this item covers.
func (it *Item) SeriesNames() []string {
	if len(it.Members) > 0 {
		return it.Members
	}
	return []string{it.Name}
}

// LabelNames returns label names sorted.
func (it *Item) LabelNames() []string {
	out := make([]string, 0, len(it.Labels))
	for n := range it.Labels {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// SourceKind is the kind of thing that references telemetry.
type SourceKind string

const (
	KindDashboard SourceKind = "dashboard"
	KindAlert     SourceKind = "alert"
	KindRecording SourceKind = "recording_rule"
	KindSLO       SourceKind = "slo"
	KindAdhoc     SourceKind = "adhoc_query"
	KindManual    SourceKind = "manual"
	KindVariable  SourceKind = "dashboard_variable"
)

// ProtectsItem reports whether a reference of this kind makes an item
// untouchable (FR-27).
func (k SourceKind) ProtectsItem() bool {
	return k == KindAlert || k == KindRecording || k == KindSLO
}

// SourceRef identifies where a reference was found.
type SourceRef struct {
	Kind   SourceKind `json:"kind"`
	Source string     `json:"source"` // plug-in instance name
	ID     string     `json:"id"`     // dashboard uid, rule group/name, file path...
	Title  string     `json:"title,omitempty"`
	URL    string     `json:"url,omitempty"`
}

// String renders "kind:title (id)".
func (r SourceRef) String() string {
	t := r.Title
	if t == "" {
		t = r.ID
	}
	return string(r.Kind) + ": " + t
}

// LabelUse describes which labels of a metric a reference depends on.
// When All is true every label except those in Except is used.
type LabelUse struct {
	All    bool     `json:"all,omitempty"`
	Except []string `json:"except,omitempty"`
	Labels []string `json:"labels,omitempty"`
}

// Uses reports whether label l is used.
func (u LabelUse) Uses(l string) bool {
	if u.All {
		for _, e := range u.Except {
			if e == l {
				// Still used if it is also explicitly referenced.
				return contains(u.Labels, l)
			}
		}
		return true
	}
	return contains(u.Labels, l)
}

// Merge returns the union of two label uses.
func (u LabelUse) Merge(o LabelUse) LabelUse {
	out := LabelUse{Labels: union(u.Labels, o.Labels)}
	switch {
	case u.All && o.All:
		out.All = true
		out.Except = intersect(u.Except, o.Except)
	case u.All:
		out.All = true
		out.Except = minus(u.Except, o.Labels)
	case o.All:
		out.All = true
		out.Except = minus(o.Except, u.Labels)
	}
	return out
}

// AggStep is one operation between a selector and the query output,
// recorded innermost first. The invariance checker walks it.
type AggStep struct {
	// Kind is "func", "agg", "binop" or "subquery".
	Kind string `json:"kind"`
	// Op is the function, aggregation or operator name (rate, sum, /, >...).
	Op       string   `json:"op"`
	Grouping []string `json:"grouping,omitempty"`
	Without  bool     `json:"without,omitempty"`
	// OtherSideScalar is true for a binop whose other operand is a scalar
	// or number literal.
	OtherSideScalar bool `json:"otherSideScalar,omitempty"`
	// Comparison marks filtering comparisons (> < == ... without bool).
	Comparison bool `json:"comparison,omitempty"`
}

// Reference is one use of a metric by a dashboard, rule, SLO or query.
type Reference struct {
	Source SourceRef `json:"source"`
	// Metric is the exact metric name, or empty when NameRegex is set.
	Metric string `json:"metric,omitempty"`
	// NameRegex is set when the metric name is dynamic
	// (a dashboard variable or a __name__=~ matcher). Anchored.
	NameRegex string    `json:"nameRegex,omitempty"`
	Query     string    `json:"query,omitempty"`
	Labels    LabelUse  `json:"labels"`
	AggPath   []AggStep `json:"aggPath,omitempty"`
	// Unparsed is true when the query could not be parsed; the reference
	// then conservatively uses every label of every matching metric.
	Unparsed bool `json:"unparsed,omitempty"`
	// Protect makes the referenced item untouchable regardless of kind
	// (manual references with protect: true).
	Protect     bool      `json:"protect,omitempty"`
	LastSeen    time.Time `json:"lastSeen,omitempty"`
	Executions  int64     `json:"executions,omitempty"`
	UniqueUsers int       `json:"uniqueUsers,omitempty"`
}

// QueryEvent is one ad-hoc query execution read from a query log.
type QueryEvent struct {
	Query string    `json:"query"`
	Time  time.Time `json:"time"`
	// UserHash is a hashed user identity, empty when unknown.
	UserHash string `json:"userHash,omitempty"`
}

// Class is the usage classification of an item (FR-11).
type Class string

const (
	ClassUsed       Class = "used"
	ClassPartlyUsed Class = "partly_used"
	ClassUnused     Class = "unused"
	ClassTooNew     Class = "too_new"
	ClassProtected  Class = "protected"
)

// ActionKind is the recommended change (FR-19).
type ActionKind string

const (
	ActionNone       ActionKind = "none"
	ActionDrop       ActionKind = "drop"
	ActionAggregate  ActionKind = "aggregate"
	ActionLabelDrop  ActionKind = "labeldrop"
	ActionDownsample ActionKind = "downsample"
)

// Action is a recommended change for one item.
type Action struct {
	Kind ActionKind `json:"kind"`
	// Keep lists labels kept by an aggregation (every used label, FR-20).
	Keep []string `json:"keep,omitempty"`
	// Remove lists labels removed by an aggregation or labeldrop.
	Remove   []string      `json:"remove,omitempty"`
	Interval time.Duration `json:"interval,omitempty"`
}

// Placement is where the rule can be applied.
type Placement string

const (
	PlaceAgent      Placement = "agent"
	PlaceGateway    Placement = "gateway"
	PlacePrometheus Placement = "prometheus"
	PlaceReportOnly Placement = "report_only"
)

// Risk is the reviewer-facing risk level.
type Risk string

const (
	RiskLow    Risk = "low"
	RiskMedium Risk = "medium"
	RiskHigh   Risk = "high"
)

// Evidence explains a finding (FR-16). It never contains label values.
type Evidence struct {
	Window         time.Duration      `json:"window"`
	SourcesChecked map[SourceKind]int `json:"sourcesChecked"`
	References     int                `json:"references"`
	Executions     int64              `json:"executions"`
	UniqueUsers    int                `json:"uniqueUsers"`
	UsersKnown     bool               `json:"usersKnown"`
	LastSeen       *time.Time         `json:"lastSeen,omitempty"`
	ProtectedBy    []SourceRef        `json:"protectedBy,omitempty"`
	UsedBy         []SourceRef        `json:"usedBy,omitempty"`
	UsedLabels     []string           `json:"usedLabels,omitempty"`
	Notes          []string           `json:"notes,omitempty"`
}

// Block records a guardrail that stopped a rule (FR-30).
type Block struct {
	Guardrail string     `json:"guardrail"`
	Reason    string     `json:"reason"`
	Ref       *SourceRef `json:"ref,omitempty"`
	Query     string     `json:"query,omitempty"`
}

// Finding is one recommendation for one item.
type Finding struct {
	ID     string `json:"id"`
	Signal Signal `json:"signal"`
	Metric string `json:"metric"`
	// SeriesNames are the backend names covered (histogram members).
	SeriesNames    []string  `json:"seriesNames,omitempty"`
	CollectorNames []string  `json:"collectorNames,omitempty"`
	Class          Class     `json:"class"`
	Score          float64   `json:"score"`
	Series         int64     `json:"series"`
	SeriesAfter    int64     `json:"seriesAfter"`
	MonthlyCost    float64   `json:"monthlyCost"`
	Saving         float64   `json:"saving"`
	Action         Action    `json:"action"`
	Risk           Risk      `json:"risk"`
	Placement      Placement `json:"placement"`
	PlacementNote  string    `json:"placementNote,omitempty"`
	Evidence       Evidence  `json:"evidence"`
	BlockedBy      []Block   `json:"blockedBy,omitempty"`
	Owner          Owner     `json:"owner"`
	// Proposed is true when the finding is included in the change set
	// (passed every guardrail and fits the size cap).
	Proposed bool `json:"proposed"`
	// Deferred is true when the finding passed guardrails but did not
	// fit this change's size cap (FR-31).
	Deferred bool `json:"deferred,omitempty"`
	// Origins are the scrape jobs the item's sampled series came from.
	Origins []Origin `json:"origins,omitempty"`
	// Emitter is the output the finding is routed to (output.routes).
	Emitter string `json:"emitter,omitempty"`
}

// Origin is where a metric's series are collected: the job label and, for
// targets with several endpoints (the kubelet), the metrics_path label.
type Origin struct {
	Job         string `json:"job"`
	MetricsPath string `json:"metricsPath,omitempty"`
}

// OriginsOf lists the distinct origins in an item's series sample, sorted.
func OriginsOf(it *Item) []Origin {
	seen := map[Origin]bool{}
	var out []Origin
	for _, ls := range it.Sample {
		o := Origin{Job: ls["job"], MetricsPath: ls["metrics_path"]}
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Job != out[j].Job {
			return out[i].Job < out[j].Job
		}
		return out[i].MetricsPath < out[j].MetricsPath
	})
	return out
}

// Actionable reports whether the finding recommends a change at all.
func (f *Finding) Actionable() bool {
	return f.Action.Kind != ActionNone && f.Action.Kind != ""
}

// Blocked reports whether any guardrail blocked the finding.
func (f *Finding) Blocked() bool { return len(f.BlockedBy) > 0 }

// SourceStatus reports how one source did during a run.
type SourceStatus struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
}

// Coverage summarises what was checked, for evidence.
type Coverage struct {
	Kinds   map[SourceKind]int `json:"kinds"`
	Sources []SourceStatus     `json:"sources"`
}

// Complete reports whether every required source succeeded (FR-53).
func (c Coverage) Complete() bool {
	for _, s := range c.Sources {
		if s.Required && !s.OK {
			return false
		}
	}
	return true
}

// Add increments the count for a kind.
func (c *Coverage) Add(k SourceKind, n int) {
	if c.Kinds == nil {
		c.Kinds = map[SourceKind]int{}
	}
	c.Kinds[k] += n
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func union(a, b []string) []string {
	set := map[string]struct{}{}
	for _, v := range a {
		set[v] = struct{}{}
	}
	for _, v := range b {
		set[v] = struct{}{}
	}
	return sortedKeys(set)
}

func intersect(a, b []string) []string {
	set := map[string]struct{}{}
	for _, v := range a {
		if contains(b, v) {
			set[v] = struct{}{}
		}
	}
	return sortedKeys(set)
}

func minus(a, b []string) []string {
	set := map[string]struct{}{}
	for _, v := range a {
		if !contains(b, v) {
			set[v] = struct{}{}
		}
	}
	return sortedKeys(set)
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
