// Package recommend turns analysed items into findings with the gentlest
// action that saves money (FR-19), keeping every used label (FR-20), and
// decides where the rule can run (FR-52).
package recommend

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/analyze"
	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Target describes the output the findings will be rendered for.
type Target struct {
	// Emitter renders every item no route claims (otelcol, promrelabel,
	// servicemonitor, kps-values).
	Emitter  string
	Topology *model.CollectorTopology
	Routes   []Route
	// Supports reports whether an emitter can express a finding (see
	// emit.Emitter.Supports); nil skips the check.
	Supports func(emitter string, f *model.Finding) (bool, string)
}

// Route is a compiled output.routes entry.
type Route struct {
	Emitter string
	Match   map[string]*regexp.Regexp
}

// CompileRoutes compiles validated config routes.
func CompileRoutes(rs []config.Route) []Route {
	out := make([]Route, 0, len(rs))
	for _, r := range rs {
		cr := Route{Emitter: r.Emitter, Match: map[string]*regexp.Regexp{}}
		for l, re := range r.Match {
			cr.Match[l] = regexp.MustCompile("^(?:" + re + ")$")
		}
		out = append(out, cr)
	}
	return out
}

func (r Route) matches(ls model.LabelSet) bool {
	for l, re := range r.Match {
		if !re.MatchString(ls[l]) {
			return false
		}
	}
	return true
}

func (t Target) otel() bool { return t.Emitter == "otelcol" }

// route picks the emitter for an item from its sampled series. When the
// series split across emitters, note says so and nothing is proposed: a
// rule in one path would leave the other path's series in place.
func (t Target) route(it *model.Item) (emitter, note string) {
	if len(t.Routes) == 0 || len(it.Sample) == 0 {
		return t.Emitter, ""
	}
	var got []string
	for _, ls := range it.Sample {
		e := t.Emitter
		for _, r := range t.Routes {
			if r.matches(ls) {
				e = r.Emitter
				break
			}
		}
		if !slices.Contains(got, e) {
			got = append(got, e)
		}
	}
	if len(got) == 1 {
		return got[0], ""
	}
	sort.Strings(got)
	return t.Emitter, "the series arrive by more than one path (" + strings.Join(got, ", ") + " in output.routes); Weir does not split one metric across emitters"
}

// Run builds one or more findings per item. Items that need no change get
// an ActionNone finding so reports and the ratchet see the full picture.
func Run(cfg *config.Config, res *analyze.Result, t Target) []*model.Finding {
	var out []*model.Finding
	for _, a := range res.Items {
		emitter, note := t.route(a.Item)
		tt := t
		tt.Emitter = emitter
		origins := model.OriginsOf(a.Item)
		for _, f := range forItem(cfg, res, a, tt) {
			f.Emitter, f.Origins = emitter, origins
			if f.Actionable() && f.Placement != model.PlaceReportOnly {
				if note != "" {
					f.Placement, f.PlacementNote = model.PlaceReportOnly, note
				} else if t.Supports != nil {
					if ok, why := t.Supports(emitter, f); !ok {
						f.Placement, f.PlacementNote = model.PlaceReportOnly, why
					}
				}
			}
			out = append(out, f)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Saving != out[j].Saving {
			return out[i].Saving > out[j].Saving // FR-15
		}
		return out[i].Metric < out[j].Metric
	})
	return out
}

func base(cfg *config.Config, res *analyze.Result, a *analyze.Item) *model.Finding {
	it := a.Item
	f := &model.Finding{
		Signal:         it.Signal,
		Metric:         it.Name,
		SeriesNames:    it.SeriesNames(),
		CollectorNames: it.CollectorNames,
		Class:          a.Class,
		Score:          a.Score,
		Series:         it.Series,
		SeriesAfter:    it.Series,
		MonthlyCost:    a.MonthlyCost,
		Action:         model.Action{Kind: model.ActionNone},
		Risk:           model.RiskLow,
		Owner:          it.Owner,
		Evidence:       evidence(cfg, res, a),
	}
	return f
}

func forItem(cfg *config.Config, res *analyze.Result, a *analyze.Item, t Target) []*model.Finding {
	it := a.Item
	f := base(cfg, res, a)
	switch a.Class {
	case model.ClassProtected, model.ClassTooNew, model.ClassUsed:
		f.ID = model.FindingID(it.Signal, it.Name, f.Action)
		return []*model.Finding{f}

	case model.ClassUnused:
		f.Action = model.Action{Kind: model.ActionDrop}
		f.SeriesAfter = 0
		f.Saving = a.MonthlyCost
		f.Placement, f.PlacementNote = placeDrop(it, t)
		f.ID = model.FindingID(it.Signal, it.Name, f.Action)
		if len(a.Notes) > 0 {
			// e.g. no query log: unused only within what Weir could see.
			for _, n := range a.Notes {
				if n == "no query log source configured: ad-hoc queries were not checked" {
					f.Risk = model.RiskMedium
				}
			}
		}
		return finish(cfg, []*model.Finding{f})

	case model.ClassPartlyUsed:
		var dp, inst []string
		for _, l := range a.UnusedLabels {
			li := it.Labels[l]
			if li != nil && li.Location == model.LocationInstance {
				inst = append(inst, l)
			} else {
				dp = append(dp, l)
			}
		}
		var out []*model.Finding
		if len(dp) > 0 {
			g := base(cfg, res, a)
			g.Action = model.Action{Kind: model.ActionAggregate, Remove: dp, Keep: keepLabels(it, dp)}
			g.SeriesAfter = analyze.EstimateAfter(it, dp)
			g.Saving = savingFor(cfg, it, g.SeriesAfter)
			g.Placement, g.PlacementNote = placeAggregate(it, t)
			g.ID = model.FindingID(it.Signal, it.Name, g.Action)
			out = append(out, g)
		}
		if len(inst) > 0 {
			g := base(cfg, res, a)
			g.Action = model.Action{Kind: model.ActionAggregate, Remove: inst, Keep: keepLabels(it, inst)}
			g.SeriesAfter = analyze.EstimateAfter(it, inst)
			g.Saving = savingFor(cfg, it, g.SeriesAfter)
			g.Placement = model.PlaceReportOnly
			g.PlacementNote = "removing instance labels (" + joinLabels(inst) + ") needs aggregation across instances at a gateway, which Weir does not propose yet"
			g.ID = model.FindingID(it.Signal, it.Name, g.Action)
			out = append(out, g)
		}
		if len(out) == 0 {
			f.ID = model.FindingID(it.Signal, it.Name, f.Action)
			return []*model.Finding{f}
		}
		return finish(cfg, out)
	}
	f.ID = model.FindingID(it.Signal, it.Name, f.Action)
	return []*model.Finding{f}
}

// finish drops actions below the minimum saving.
func finish(cfg *config.Config, fs []*model.Finding) []*model.Finding {
	for _, f := range fs {
		if f.Actionable() && f.Saving < cfg.Analysis.MinSaving {
			f.Placement = model.PlaceReportOnly
			f.PlacementNote = fmt.Sprintf("saving below analysis.minSaving (%.2f)", cfg.Analysis.MinSaving)
		}
	}
	return fs
}

func savingFor(cfg *config.Config, it *model.Item, after int64) float64 {
	if it.Series == 0 {
		return 0
	}
	ratio := float64(it.Series-after) / float64(it.Series)
	return analyze.Cost(cfg.Pricing, it.Series-after, int64(float64(it.BytesPerDay)*ratio))
}

func keepLabels(it *model.Item, remove []string) []string {
	rm := map[string]bool{}
	for _, r := range remove {
		rm[r] = true
	}
	var keep []string
	for _, n := range it.LabelNames() {
		if !rm[n] {
			keep = append(keep, n)
		}
	}
	return keep
}

func placeDrop(it *model.Item, t Target) (model.Placement, string) {
	if !t.otel() {
		return model.PlacePrometheus, ""
	}
	if it.NameAmbiguous {
		return model.PlaceReportOnly, "the collector-side name is ambiguous (" + joinLabels(it.CollectorNames) + "); add a mapping hint"
	}
	switch {
	case t.Topology == nil:
		return model.PlaceAgent, "collector topology unknown (no collector source); assuming filter/weir is wired"
	case t.Topology.HasTier(model.TierAgent):
		return model.PlaceAgent, ""
	case t.Topology.HasTier(model.TierGateway) || t.Topology.HasTier(model.TierUnknown):
		return model.PlaceGateway, ""
	}
	return model.PlaceReportOnly, "filter/weir is not wired into any collector; run `weir init`"
}

func placeAggregate(it *model.Item, t Target) (model.Placement, string) {
	if !t.otel() {
		return model.PlaceReportOnly, "aggregating labels away needs an OpenTelemetry Collector; Prometheus relabelling would merge series"
	}
	if it.NameAmbiguous {
		return model.PlaceReportOnly, "the collector-side name is ambiguous (" + joinLabels(it.CollectorNames) + "); add a mapping hint"
	}
	if t.Topology == nil {
		return model.PlaceAgent, "collector topology unknown (no collector source); assuming transform/weir is wired"
	}
	if !t.Topology.TransformWired() {
		return model.PlaceReportOnly, "transform/weir is not wired into any collector; run `weir init`"
	}
	for _, c := range t.Topology.Configs {
		if c.Tier == model.TierAgent && c.WiredTransform {
			return model.PlaceAgent, ""
		}
	}
	return model.PlaceGateway, ""
}

func evidence(cfg *config.Config, res *analyze.Result, a *analyze.Item) model.Evidence {
	ev := model.Evidence{
		Window:         res.Window,
		SourcesChecked: res.Coverage.Kinds,
		References:     len(a.Refs),
		Executions:     a.Executions,
		UniqueUsers:    a.UniqueUsers,
		UsersKnown:     res.UsersKnown,
		ProtectedBy:    a.ProtectedBy,
		Notes:          append([]string(nil), a.Notes...),
	}
	if !a.LastSeen.IsZero() {
		ls := a.LastSeen
		ev.LastSeen = &ls
	}
	if a.ProtectReason != "" {
		ev.Notes = append(ev.Notes, a.ProtectReason)
	}
	if a.TooNew {
		ev.Notes = append(ev.Notes, fmt.Sprintf("first seen less than %s ago", config.FormatDuration(cfg.MinAge.D())))
	}
	adhoc := 0
	seen := map[string]bool{}
	for _, r := range a.Refs {
		if r.Source.Kind == model.KindAdhoc {
			adhoc++
			continue
		}
		key := string(r.Source.Kind) + "|" + r.Source.ID
		if seen[key] || len(ev.UsedBy) >= cfg.Evidence.MaxUsedBy {
			continue
		}
		seen[key] = true
		ev.UsedBy = append(ev.UsedBy, r.Source)
	}
	if adhoc > 0 {
		ev.Notes = append(ev.Notes, fmt.Sprintf("used by %d distinct ad-hoc queries in the window", adhoc))
	}
	if a.Use.All {
		ev.UsedLabels = []string{"*"}
	} else {
		ev.UsedLabels = a.Use.Labels
	}
	return ev
}

func joinLabels(xs []string) string {
	s := ""
	for i, x := range xs {
		if i > 0 {
			s += ", "
		}
		s += x
	}
	return s
}
