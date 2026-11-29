// Package guard applies the safety guardrails (FR-27 to FR-31). They are
// always on: there is no flag to skip them. A finding is Proposed only if
// it passes every guardrail and fits in this change's size cap.
package guard

import (
	"fmt"
	"sort"
	"time"

	"github.com/prasanthviswanadham/weir/internal/analyze"
	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/state"
)

// Apply evaluates every actionable finding and marks Proposed/Deferred.
func Apply(cfg *config.Config, res *analyze.Result, fs []*model.Finding, st *state.State, now time.Time) {
	byName := map[string]*analyze.Item{}
	for _, a := range res.Items {
		byName[a.Item.Name] = a
	}
	var candidates []*model.Finding
	for _, f := range fs {
		f.Proposed, f.Deferred = false, false
		if !f.Actionable() {
			continue
		}
		a := byName[f.Metric]
		if a == nil {
			f.BlockedBy = append(f.BlockedBy, model.Block{Guardrail: "inventory", Reason: "item not found in this run's analysis"})
			continue
		}
		// FR-27 / FR-28: protected items are never touched.
		if a.Protected {
			reason := a.ProtectReason
			if reason == "" && len(a.ProtectedBy) > 0 {
				reason = "used by " + a.ProtectedBy[0].String()
			}
			f.BlockedBy = append(f.BlockedBy, model.Block{Guardrail: "protected", Reason: reason})
		}
		// FR-29: too new to judge.
		if a.TooNew {
			f.BlockedBy = append(f.BlockedBy, model.Block{Guardrail: "too_new", Reason: fmt.Sprintf("first seen less than %s ago", config.FormatDuration(cfg.MinAge.D()))})
		}
		// FR-30: every known query must return the same result.
		checkQueries(cfg, f, a)
		if until, ok := st.Snoozed[f.ID]; ok && now.Before(until) {
			f.BlockedBy = append(f.BlockedBy, model.Block{Guardrail: "snoozed", Reason: "a reviewer closed this proposal; snoozed until " + until.Format("2006-01-02")})
		}
		if f.Blocked() || f.Placement == model.PlaceReportOnly || f.Risk == model.RiskHigh {
			continue
		}
		candidates = append(candidates, f)
	}

	// FR-31: size cap, largest savings first.
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Saving > candidates[j].Saving })
	budget := int64(float64(res.TotalSeries) * cfg.Limits.MaxSeriesPercentPerPR / 100)
	var used int64
	n := 0
	touched := map[string]bool{}
	for _, f := range candidates {
		removed := f.Series - f.SeriesAfter
		switch {
		case removed > budget:
			f.Deferred = true
			f.Evidence.Notes = appendOnce(f.Evidence.Notes, fmt.Sprintf(
				"removes %d series, more than limits.maxSeriesPercentPerPR (%.0f%% = %d series) allows in one PR",
				removed, cfg.Limits.MaxSeriesPercentPerPR, budget))
			continue
		case touched[f.Metric], // one change per metric per PR keeps rules independent
			cfg.Limits.MaxFindingsPerPR > 0 && n >= cfg.Limits.MaxFindingsPerPR,
			used+removed > budget:
			f.Deferred = true
			continue
		}
		f.Proposed = true
		touched[f.Metric] = true
		used += removed
		n++
	}
}

func checkQueries(cfg *config.Config, f *model.Finding, a *analyze.Item) {
	for _, r := range a.Refs {
		var v promql.Verdict
		switch f.Action.Kind {
		case model.ActionDrop:
			v = promql.CheckDrop(*r)
		case model.ActionAggregate:
			v = promql.CheckAggregate(*r, f.Action.Remove)
		case model.ActionLabelDrop:
			v = promql.CheckLabelDrop(*r, f.Action.Remove)
		default:
			continue
		}
		switch v.Level {
		case promql.Changed:
			src := r.Source
			b := model.Block{Guardrail: "invariance", Reason: v.Reason, Ref: &src}
			if r.Source.Kind != model.KindAdhoc || cfg.Evidence.ShowAdhocQueries {
				b.Query = r.Query
			}
			f.BlockedBy = append(f.BlockedBy, b)
		case promql.Approx:
			if f.Risk == model.RiskLow {
				f.Risk = model.RiskMedium
			}
			f.Evidence.Notes = appendOnce(f.Evidence.Notes, "result is approximately equal: "+v.Reason)
		}
	}
}

func appendOnce(xs []string, s string) []string {
	for _, x := range xs {
		if x == s {
			return xs
		}
	}
	return append(xs, s)
}

// Totals summarises a set of findings.
type Totals struct {
	TotalMonthly    float64
	WasteMonthly    float64 // savings of every actionable, unblocked finding
	ProposedSaving  float64
	ProposedSeries  int64
	ProposedCount   int
	DeferredCount   int
	BlockedCount    int
	ReportOnlyCount int
}

// Sum computes totals.
func Sum(res *analyze.Result, fs []*model.Finding) Totals {
	t := Totals{TotalMonthly: res.TotalMonthly}
	for _, f := range fs {
		if !f.Actionable() {
			continue
		}
		switch {
		case f.Blocked():
			t.BlockedCount++
			continue
		case f.Placement == model.PlaceReportOnly:
			t.ReportOnlyCount++
		case f.Proposed:
			t.ProposedCount++
			t.ProposedSaving += f.Saving
			t.ProposedSeries += f.Series - f.SeriesAfter
		case f.Deferred:
			t.DeferredCount++
		}
		t.WasteMonthly += f.Saving
	}
	return t
}
