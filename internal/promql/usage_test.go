package promql

import (
	"reflect"
	"testing"
)

func one(t *testing.T, q string) Usage {
	t.Helper()
	us, err := Extract(q, Options{})
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if len(us) != 1 {
		t.Fatalf("%s: want 1 usage, got %d", q, len(us))
	}
	return us[0]
}

func TestExtractLabelUse(t *testing.T) {
	cases := []struct {
		q          string
		metric     string
		all        bool
		except     []string
		labels     []string
		usesPod    bool
		usesRoute  bool
		usesStatus bool
	}{
		{
			q: `sum by (route, code) (rate(http_requests_total{job="api"}[5m]))`, metric: "http_requests_total",
			labels: []string{"code", "job", "route"}, usesRoute: true,
		},
		{
			q: `http_requests_total`, metric: "http_requests_total", all: true,
			usesPod: true, usesRoute: true, usesStatus: true,
		},
		{
			q: `sum without (pod, instance) (rate(http_requests_total[5m]))`, metric: "http_requests_total", all: true,
			except: []string{"instance", "pod"}, usesRoute: true, usesStatus: true,
		},
		{
			q:      `histogram_quantile(0.99, sum by (le, route) (rate(http_request_duration_seconds_bucket[5m])))`,
			metric: "http_request_duration_seconds_bucket", labels: []string{"le", "route"}, usesRoute: true,
		},
		{
			q: `label_replace(sum by (pod) (up), "p", "$1", "pod", "(.*)")`, metric: "up", labels: []string{"pod"}, usesPod: true,
		},
		{
			q: `topk(5, sum by (route) (rate(x[5m])))`, metric: "x", labels: []string{"route"}, usesRoute: true,
		},
		{
			// topk keeps raw series: all labels reach the output.
			q: `topk(5, rate(x[5m]))`, metric: "x", all: true, usesPod: true, usesRoute: true, usesStatus: true,
		},
		{
			q: `count(x)`, metric: "x",
		},
		{
			q: `absent(x{job="a"})`, metric: "x", labels: []string{"job"},
		},
	}
	for _, c := range cases {
		u := one(t, c.q)
		if u.Metric != c.metric {
			t.Errorf("%s: metric %q, want %q", c.q, u.Metric, c.metric)
		}
		if u.Labels.All != c.all {
			t.Errorf("%s: all=%v, want %v (%+v)", c.q, u.Labels.All, c.all, u.Labels)
		}
		if c.except != nil && !reflect.DeepEqual(u.Labels.Except, c.except) {
			t.Errorf("%s: except=%v, want %v", c.q, u.Labels.Except, c.except)
		}
		if c.labels != nil && !reflect.DeepEqual(u.Labels.Labels, c.labels) {
			t.Errorf("%s: labels=%v, want %v", c.q, u.Labels.Labels, c.labels)
		}
		if got := u.Labels.Uses("pod"); got != c.usesPod {
			t.Errorf("%s: uses pod=%v, want %v", c.q, got, c.usesPod)
		}
		if got := u.Labels.Uses("route"); got != c.usesRoute {
			t.Errorf("%s: uses route=%v, want %v", c.q, got, c.usesRoute)
		}
		if got := u.Labels.Uses("status"); got != c.usesStatus {
			t.Errorf("%s: uses status=%v, want %v", c.q, got, c.usesStatus)
		}
	}
}

func TestExtractBinaryMatching(t *testing.T) {
	us, err := Extract(`sum by (route) (rate(errors_total[5m])) / on (route) group_left (team) sum by (route, team) (rate(requests_total[5m]))`, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(us) != 2 {
		t.Fatalf("want 2 usages, got %d", len(us))
	}
	for _, u := range us {
		if u.Labels.All || !u.Labels.Uses("route") || u.Labels.Uses("pod") {
			t.Errorf("%s: unexpected %+v", u.Metric, u.Labels)
		}
	}

	// Default one-to-one matching of raw vectors uses every label.
	us, err = Extract(`rate(a_total[5m]) / rate(b_total[5m])`, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range us {
		if !u.Labels.All || !u.Labels.Uses("pod") {
			t.Errorf("%s: raw matching should use all labels: %+v", u.Metric, u.Labels)
		}
	}

	// Matching happens before the aggregation: labels still used.
	us, err = Extract(`sum by (route) (rate(a_total[5m]) / ignoring(code) rate(b_total[5m]))`, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range us {
		if !u.Labels.Uses("pod") || u.Labels.Uses("code") {
			t.Errorf("%s: ignoring(code) matching: %+v", u.Metric, u.Labels)
		}
	}
}

func TestExtractDynamicNames(t *testing.T) {
	u := one(t, `{__name__=~"node_.*", job="n"}`)
	if u.Metric != "" || u.NameRegex != "node_.*" {
		t.Fatalf("regex name: %+v", u)
	}
	u = one(t, `{job="n"}`)
	if u.NameRegex != ".+" {
		t.Fatalf("no name: %+v", u)
	}
	us, err := Extract(`sum(rate($metric[$__rate_interval]))`, Options{VarNameRegex: map[string]string{"metric": "http_.*"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(us) != 1 || us[0].NameRegex != "http_.*" {
		t.Fatalf("variable name: %+v", us)
	}
}

func TestSubstituteVariables(t *testing.T) {
	cases := map[string]string{
		`rate(x{pod=~"$pod"}[$__rate_interval])`:  `rate(x{pod=~"__weir_var_pod__"}[5m])`,
		`sum by ($group) (x)`:                     `sum by (__weir_var_group__) (x)`,
		`x > $threshold`:                          `x > 1`,
		`topk($k, x)`:                             `topk(1, x)`,
		`rate(x[${interval}]) offset $off`:        `rate(x[5m]) offset 5m`,
		`x{job="[[job]]"}`:                        `x{job="__weir_var_job__"}`,
		`sum(x{a="${a:regex}"}) * $__interval_ms`: `sum(x{a="__weir_var_a__"}) * 60000`,
		`no_vars_here{a="b"}`:                     `no_vars_here{a="b"}`,
	}
	for in, want := range cases {
		if got := SubstituteVariables(in); got != want {
			t.Errorf("Substitute(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestDynamicGroupingUsesAll(t *testing.T) {
	u := one(t, `sum by ($group) (rate(x[5m]))`)
	if !u.Labels.All || !u.Labels.Uses("pod") {
		t.Fatalf("dynamic grouping should use all labels: %+v", u.Labels)
	}
}

func TestAggPath(t *testing.T) {
	u := one(t, `histogram_quantile(0.9, sum by (le) (rate(x_bucket[5m])))`)
	var ops []string
	for _, s := range u.AggPath {
		ops = append(ops, s.Kind+":"+s.Op)
	}
	want := []string{"func:rate", "agg:sum", "func:histogram_quantile"}
	if !reflect.DeepEqual(ops, want) {
		t.Fatalf("aggpath %v, want %v", ops, want)
	}
}

func TestParseError(t *testing.T) {
	if _, err := Extract(`sum(rate(x[5m])`, Options{}); err == nil {
		t.Fatal("expected parse error")
	}
}
