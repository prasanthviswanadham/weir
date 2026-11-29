package analyze

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func cfg(t *testing.T, extra string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte("pricing: { perSeriesMonth: 0.01 }\n" + extra))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func sample(n int, f func(i int) model.LabelSet) []model.LabelSet {
	out := make([]model.LabelSet, n)
	for i := range out {
		out[i] = f(i)
	}
	return out
}

func item(name string, s []model.LabelSet) *model.Item {
	return &model.Item{Name: name, Series: int64(len(s)), Sample: s, SampleComplete: true, AgeChecked: true, ExistedAtMinAge: true, Labels: map[string]*model.LabelInfo{}}
}

func TestClassify(t *testing.T) {
	now := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	// 4 routes x 25 user agents x 2 pods = 200 series.
	reqs := item("http_requests_total", sample(200, func(i int) model.LabelSet {
		return model.LabelSet{"route": []string{"/a", "/b", "/c", "/d"}[i%4], "ua": string(rune('a' + (i/4)%25)), "pod": []string{"p1", "p2"}[i/100], "job": "api"}
	}))
	unused := item("debug_latency", sample(50, func(i int) model.LabelSet { return model.LabelSet{"id": string(rune('a' + i))} }))
	alerted := item("payment_errors_total", sample(3, func(i int) model.LabelSet { return model.LabelSet{"code": string(rune('a' + i))} }))
	fresh := item("brand_new", sample(2, func(i int) model.LabelSet { return model.LabelSet{"x": string(rune('a' + i))} }))
	fresh.ExistedAtMinAge = false
	ns := item("payments_queue_depth", []model.LabelSet{{"namespace": "payments"}})

	refs := []model.Reference{
		{Source: model.SourceRef{Kind: model.KindDashboard, ID: "d1"}, Metric: "http_requests_total", Labels: model.LabelUse{Labels: []string{"route"}}},
		{Source: model.SourceRef{Kind: model.KindAlert, ID: "a1", Title: "PaymentErrorsHigh"}, Metric: "payment_errors_total", Labels: model.LabelUse{Labels: []string{}}},
	}
	c := cfg(t, "protected:\n  - namespace: payments\n")
	res := Run(c, Input{Now: now, Items: []*model.Item{reqs, unused, alerted, fresh, ns}, References: refs})

	got := map[string]*Item{}
	for _, a := range res.Items {
		got[a.Item.Name] = a
	}
	if a := got["http_requests_total"]; a.Class != model.ClassPartlyUsed || strings.Join(a.UnusedLabels, ",") != "ua,pod" {
		t.Fatalf("partly used: %v %v", a.Class, a.UnusedLabels)
	}
	if a := got["debug_latency"]; a.Class != model.ClassUnused || a.MonthlyCost != 0.5 {
		t.Fatalf("unused: %v cost %v", a.Class, a.MonthlyCost)
	}
	if a := got["payment_errors_total"]; a.Class != model.ClassProtected || len(a.ProtectedBy) != 1 {
		t.Fatalf("alert protection: %+v", a)
	}
	if a := got["brand_new"]; a.Class != model.ClassTooNew {
		t.Fatalf("too new: %v", a.Class)
	}
	if a := got["payments_queue_depth"]; a.Class != model.ClassProtected || !strings.Contains(a.ProtectReason, "namespace=payments") {
		t.Fatalf("namespace protection: %+v", a)
	}
	if reqs.Labels["pod"].Location != model.LocationInstance || reqs.Labels["ua"].Location != model.LocationDatapoint {
		t.Fatal("label locations wrong")
	}
	if reqs.Labels["job"].Cardinality != 1 || !reqs.Labels["job"].Redundant {
		t.Fatal("constant label should be redundant")
	}
	if reqs.Labels["ua"].Redundant {
		t.Fatal("ua is identifying")
	}
	if got := EstimateAfter(reqs, []string{"ua"}); got != 8 {
		t.Fatalf("estimate after removing ua: %d, want 8", got)
	}
	if reqs.Owner.Service != "api" {
		t.Fatalf("owner: %+v", reqs.Owner)
	}
}

func TestScore(t *testing.T) {
	refs := []*model.Reference{{Executions: 10, UniqueUsers: 2}, {}}
	if s := score(refs, 4, true); s != 2+10*0.5 {
		t.Fatalf("score with users: %v", s)
	}
	if s := score(refs, 0, false); s != 2+10 {
		t.Fatalf("score without users: %v", s)
	}
}

func TestUnparsedAndRegexRefs(t *testing.T) {
	a := item("node_load1", []model.LabelSet{{"instance": "a"}})
	b := item("node_load5", []model.LabelSet{{"instance": "a"}})
	refs := []model.Reference{
		{Source: model.SourceRef{Kind: model.KindDashboard}, Unparsed: true, Query: "sum(rate(node_load1[5m]", Labels: model.LabelUse{All: true}},
		{Source: model.SourceRef{Kind: model.KindDashboard}, NameRegex: "node_load.*", Labels: model.LabelUse{Labels: []string{"instance"}}},
	}
	res := Run(cfg(t, ""), Input{Now: time.Now(), Items: []*model.Item{a, b}, References: refs})
	if len(res.Items[0].Refs) != 2 || len(res.Items[1].Refs) != 1 {
		t.Fatalf("refs: %d %d", len(res.Items[0].Refs), len(res.Items[1].Refs))
	}
}

func TestBroadPatternIsNoticed(t *testing.T) {
	var items []*model.Item
	for i := range 30 {
		items = append(items, &model.Item{Name: fmt.Sprintf("m_%d", i), Series: 10, AgeChecked: true, ExistedAtMinAge: true, Labels: map[string]*model.LabelInfo{}})
	}
	refs := []model.Reference{
		{Source: model.SourceRef{Kind: model.KindDashboard, ID: "explore"}, NameRegex: ".+", Query: `count({job="x"})`},
		{Source: model.SourceRef{Kind: model.KindDashboard, ID: "narrow"}, NameRegex: "m_1", Query: `m_1`},
	}
	res := Run(cfg(t, ""), Input{Now: time.Now(), Items: items, References: refs})
	if len(res.Notices) != 1 || !strings.Contains(res.Notices[0], "explore") || !strings.Contains(res.Notices[0], "30 of 30") {
		t.Fatalf("notices = %q", res.Notices)
	}
	ps := BroadPatterns(items, refs, 0)
	if len(ps) != 2 || ps[0].Matches != 30 || ps[1].Matches != 1 {
		t.Fatalf("patterns = %+v", ps)
	}
}
