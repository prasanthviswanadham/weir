// Package report renders findings as a terminal table, Markdown (PR body
// and reports) and JSON (FR-45, FR-36). Reports never contain label values.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/guard"
	"github.com/prasanthviswanadham/weir/internal/version"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Data is what every format renders.
type Data struct {
	Now      time.Time
	Mode     config.Mode
	Currency string
	Window   time.Duration
	Findings []*model.Finding
	Totals   guard.Totals
	Coverage model.Coverage
	Warnings []string
	// Incomplete is true when a required source failed (FR-53).
	Incomplete bool
	Emitter    string
	// Notices are analysis problems shown in full in every format.
	Notices []string
	// MinAge is how long a metric must exist before it is judged.
	MinAge time.Duration
}

// tooNew sums the metrics held back because they are younger than MinAge.
func (d *Data) tooNew() (n int, series int64, monthly float64) {
	for _, x := range d.Findings {
		if x.Class == model.ClassTooNew {
			n++
			series += x.Series
			monthly += x.MonthlyCost
		}
	}
	return n, series, monthly
}

func (d *Data) tooNewNote() string {
	n, series, monthly := d.tooNew()
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d metrics (%s series, %s/mo) were not judged: Weir could not confirm they existed %s ago (minAge). Either they are new, the age check failed (see warnings), or the backend keeps less history than minAge.",
		n, Count(series), Money(d.Currency, monthly), config.FormatDuration(d.MinAge))
}

// Filter selects findings for output.
type Filter struct {
	// All includes used/protected items with no action.
	All   bool
	Owner string
	Limit int
}

func (d *Data) visible(f Filter) []*model.Finding {
	var out []*model.Finding
	for _, x := range d.Findings {
		if !f.All && !x.Actionable() {
			continue
		}
		if f.Owner != "" && x.Owner.Key() != f.Owner && x.Owner.Team != f.Owner && x.Owner.Namespace != f.Owner && x.Owner.Service != f.Owner {
			continue
		}
		out = append(out, x)
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out
}

// Money formats an amount.
func Money(cur string, v float64) string {
	sym := map[string]string{"USD": "$", "EUR": "€", "GBP": "£", "INR": "₹", "JPY": "¥"}[cur]
	if sym == "" {
		return fmt.Sprintf("%.0f %s", v, cur)
	}
	if v >= 100 {
		return fmt.Sprintf("%s%s", sym, groupThousands(int64(v+0.5)))
	}
	return fmt.Sprintf("%s%.2f", sym, v)
}

func groupThousands(n int64) string {
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Count formats a series count compactly.
func Count(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// ActionText describes an action in words.
func ActionText(f *model.Finding) string {
	switch f.Action.Kind {
	case model.ActionDrop:
		return "drop metric"
	case model.ActionAggregate:
		return "remove " + strings.Join(f.Action.Remove, ", ")
	case model.ActionLabelDrop:
		return "drop label " + strings.Join(f.Action.Remove, ", ")
	case model.ActionDownsample:
		return "downsample to " + f.Action.Interval.String()
	}
	return "keep"
}

// Status is the one-word state of a finding.
func Status(f *model.Finding) string {
	switch {
	case !f.Actionable():
		return string(f.Class)
	case f.Blocked():
		return "blocked"
	case f.Placement == model.PlaceReportOnly:
		return "report-only"
	case f.Proposed:
		return "proposed"
	case f.Deferred:
		return "deferred"
	}
	return "candidate"
}

// Table writes the terminal table.
func Table(w io.Writer, d *Data, f Filter) {
	fs := d.visible(f)
	fmt.Fprintf(w, "Weir %s · window %s · %d findings\n", d.Mode, config.FormatDuration(d.Window), len(fs))
	if d.Incomplete {
		fmt.Fprintln(w, "WARNING: a required source failed; results are incomplete and no change will be proposed")
	}
	t := d.Totals
	fmt.Fprintf(w, "Total cost %s/mo · waste found %s/mo · in this change %s/mo (%d proposed, %d deferred, %d blocked, %d report-only)\n\n",
		Money(d.Currency, t.TotalMonthly), Money(d.Currency, t.WasteMonthly), Money(d.Currency, t.ProposedSaving),
		t.ProposedCount, t.DeferredCount, t.BlockedCount, t.ReportOnlyCount)
	for _, n := range d.Notices {
		fmt.Fprintf(w, "NOTICE: %s\n", n)
	}
	if len(d.Notices) > 0 {
		fmt.Fprintln(w)
	}
	note := d.tooNewNote()
	if len(fs) == 0 {
		if note != "" {
			fmt.Fprintln(w, "No waste found among the metrics old enough to judge.")
			fmt.Fprintln(w, note)
			return
		}
		fmt.Fprintln(w, "No waste found.")
		return
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tSAVING/MO\tSERIES\tACTION\tMETRIC\tOWNER\tRISK")
	for _, x := range fs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s→%s\t%s\t%s\t%s\t%s\n",
			x.ID, Status(x), Money(d.Currency, x.Saving), Count(x.Series), Count(x.SeriesAfter),
			ActionText(x), x.Metric, x.Owner.Key(), x.Risk)
	}
	_ = tw.Flush()
	if note != "" {
		fmt.Fprintf(w, "\n%s\n", note)
	}
	if len(d.Warnings) > 0 {
		fmt.Fprintf(w, "\n%d warnings (run with -o json or `weir inventory` for details)\n", len(d.Warnings))
	}
}

// JSONDoc is the versioned JSON output schema.
type JSONDoc struct {
	Schema     string           `json:"schema"`
	Version    string           `json:"weirVersion"`
	Generated  time.Time        `json:"generated"`
	Mode       config.Mode      `json:"mode"`
	Currency   string           `json:"currency"`
	Window     string           `json:"window"`
	Incomplete bool             `json:"incomplete"`
	Totals     guard.Totals     `json:"totals"`
	Coverage   model.Coverage   `json:"coverage"`
	Findings   []*model.Finding `json:"findings"`
	Warnings   []string         `json:"warnings,omitempty"`
}

// JSON writes the JSON report.
func JSON(w io.Writer, d *Data, f Filter) error {
	doc := JSONDoc{
		Schema: "weir.report/v1", Version: version.Version, Generated: d.Now, Mode: d.Mode, Currency: d.Currency,
		Window: config.FormatDuration(d.Window), Incomplete: d.Incomplete, Totals: d.Totals, Coverage: d.Coverage,
		Findings: d.visible(f), Warnings: append(append([]string(nil), d.Notices...), d.Warnings...),
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

// Markdown writes the Markdown report. When pr is true it is the PR body
// (proposed findings in detail, the rest summarised).
func Markdown(w io.Writer, d *Data, f Filter, pr bool) {
	t := d.Totals
	cur := d.Currency
	if pr {
		fmt.Fprintf(w, "## Weir: save ~%s/month (%d changes)\n\n", Money(cur, t.ProposedSaving), t.ProposedCount)
		fmt.Fprintf(w, "This pull request was opened by [Weir](https://github.com/prasanthviswanadham/weir). It stops collecting telemetry that no dashboard, alert, rule, SLO or query used in the last %s. Nothing changes until a reviewer merges it, and `weir revert <pr>` undoes it.\n\n", config.FormatDuration(d.Window))
	} else {
		fmt.Fprintf(w, "# Weir report\n\nGenerated %s · window %s · mode `%s`\n\n", d.Now.UTC().Format("2006-01-02 15:04 MST"), config.FormatDuration(d.Window), d.Mode)
		if d.Incomplete {
			fmt.Fprintln(w, "> **Incomplete:** a required source failed. No change is proposed until every required source succeeds.")
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "| Total cost | Waste found | In next change |\n|---|---|---|\n| %s/mo | %s/mo | %s/mo (%d findings) |\n\n",
			Money(cur, t.TotalMonthly), Money(cur, t.WasteMonthly), Money(cur, t.ProposedSaving), t.ProposedCount)
	}

	fs := d.visible(f)
	var proposed, deferred, blocked, reportOnly []*model.Finding
	for _, x := range fs {
		switch Status(x) {
		case "proposed":
			proposed = append(proposed, x)
		case "deferred":
			deferred = append(deferred, x)
		case "blocked":
			blocked = append(blocked, x)
		case "report-only":
			reportOnly = append(reportOnly, x)
		}
	}

	title := "Changes"
	if !pr {
		title = "Proposed changes"
	}
	if len(proposed) > 0 {
		fmt.Fprintf(w, "### %s\n\n| ID | Change | Series | Saving | Risk | Owner |\n|---|---|---|---|---|---|\n", title)
		for _, x := range proposed {
			fmt.Fprintf(w, "| `%s` | %s `%s` | %s → %s | %s/mo | %s | %s |\n", x.ID, ActionText(x), x.Metric,
				Count(x.Series), Count(x.SeriesAfter), Money(cur, x.Saving), x.Risk, x.Owner.Key())
		}
		fmt.Fprintln(w)
		fmt.Fprintln(w, "<details><summary>Evidence for each change</summary>")
		fmt.Fprintln(w)
		for _, x := range proposed {
			writeEvidence(w, x, cur)
		}
		fmt.Fprintln(w, "</details>")
		fmt.Fprintln(w)
	} else if pr {
		fmt.Fprintln(w, "No changes passed every guardrail in this run.")
		fmt.Fprintln(w)
	}

	if len(blocked) > 0 {
		fmt.Fprintf(w, "### Skipped by guardrails (%d)\n\n| Metric | Proposed change | Why it was skipped |\n|---|---|---|\n", len(blocked))
		for _, x := range limit(blocked, 25) {
			b := x.BlockedBy[0]
			why := b.Reason
			if b.Ref != nil {
				why = fmt.Sprintf("%s (%s)", b.Reason, b.Ref.String())
			}
			fmt.Fprintf(w, "| `%s` | %s | %s: %s |\n", x.Metric, ActionText(x), b.Guardrail, escape(why))
		}
		fmt.Fprintln(w)
	}
	if len(deferred) > 0 {
		var s float64
		for _, x := range deferred {
			s += x.Saving
		}
		fmt.Fprintf(w, "### Waiting for a later change (%d, %s/mo)\n\nThese passed every guardrail but did not fit this change's size limit (`limits.maxSeriesPercentPerPR`).\n\n", len(deferred), Money(cur, s))
		for _, x := range limit(deferred, 15) {
			fmt.Fprintf(w, "- `%s` %s `%s` (%s/mo)\n", x.ID, ActionText(x), x.Metric, Money(cur, x.Saving))
		}
		fmt.Fprintln(w)
	}
	if len(reportOnly) > 0 {
		fmt.Fprintf(w, "### Found but not proposed (%d)\n\n| Metric | Possible change | Saving | Why not proposed |\n|---|---|---|---|\n", len(reportOnly))
		for _, x := range limit(reportOnly, 25) {
			fmt.Fprintf(w, "| `%s` | %s | %s/mo | %s |\n", x.Metric, ActionText(x), Money(cur, x.Saving), escape(x.PlacementNote))
		}
		fmt.Fprintln(w)
	}

	writeCoverage(w, d)
	if pr {
		fmt.Fprintln(w, "---")
		fmt.Fprintln(w, "Review each rule in the diff: every rule carries a comment with its finding ID, evidence and expected saving. Closing this PR snoozes these findings. Weir measures the real drop after merge and comments here.")
	}
}

func writeEvidence(w io.Writer, x *model.Finding, cur string) {
	e := x.Evidence
	fmt.Fprintf(w, "**`%s` · %s `%s`**\n\n", x.ID, ActionText(x), x.Metric)
	fmt.Fprintf(w, "- Class: %s · references: %d · executions in window: %d", x.Class, e.References, e.Executions)
	if e.UsersKnown {
		fmt.Fprintf(w, " · unique users: %d", e.UniqueUsers)
	}
	fmt.Fprintln(w)
	if e.LastSeen != nil {
		fmt.Fprintf(w, "- Last seen in a query: %s\n", e.LastSeen.UTC().Format("2006-01-02"))
	} else {
		fmt.Fprintln(w, "- Last seen in a query: never in the window")
	}
	fmt.Fprintf(w, "- Checked: %s\n", checked(e.SourcesChecked))
	if x.Action.Kind == model.ActionAggregate {
		fmt.Fprintf(w, "- Keeps: %s\n", code(x.Action.Keep))
		fmt.Fprintf(w, "- Labels used by queries: %s\n", code(e.UsedLabels))
	}
	if len(e.UsedBy) > 0 {
		var us []string
		for _, u := range e.UsedBy {
			if u.URL != "" {
				us = append(us, fmt.Sprintf("[%s](%s)", u.String(), u.URL))
			} else {
				us = append(us, u.String())
			}
		}
		fmt.Fprintf(w, "- Used by: %s\n", strings.Join(us, "; "))
	}
	if len(x.CollectorNames) > 0 && x.Placement != model.PlacePrometheus {
		fmt.Fprintf(w, "- Collector names matched: %s · placement: %s\n", code(x.CollectorNames), x.Placement)
	}
	fmt.Fprintf(w, "- Series: %s → %s · saving %s/mo · risk %s\n", Count(x.Series), Count(x.SeriesAfter), Money(cur, x.Saving), x.Risk)
	for _, n := range e.Notes {
		fmt.Fprintf(w, "- Note: %s\n", n)
	}
	fmt.Fprintln(w)
}

func writeCoverage(w io.Writer, d *Data) {
	fmt.Fprintln(w, "### What Weir checked")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%s.\n\n", checked(d.Coverage.Kinds))
	if note := d.tooNewNote(); note != "" {
		fmt.Fprintf(w, "%s\n\n", note)
	}
	for _, n := range d.Notices {
		fmt.Fprintf(w, "> **Notice:** %s\n\n", escape(n))
	}
	var failed []string
	for _, s := range d.Coverage.Sources {
		if !s.OK {
			req := ""
			if s.Required {
				req = " (required)"
			}
			failed = append(failed, fmt.Sprintf("`%s`%s", s.Name, req))
		}
	}
	if len(failed) > 0 {
		fmt.Fprintf(w, "Sources that failed: %s.\n\n", strings.Join(failed, ", "))
	}
}

func checked(k map[model.SourceKind]int) string {
	order := []model.SourceKind{model.KindDashboard, model.KindAlert, model.KindRecording, model.KindSLO, model.KindAdhoc, model.KindManual}
	names := map[model.SourceKind]string{
		model.KindDashboard: "dashboards", model.KindAlert: "alert rules", model.KindRecording: "recording rules",
		model.KindSLO: "SLOs", model.KindAdhoc: "distinct ad-hoc queries", model.KindManual: "manual references",
	}
	var parts []string
	for _, kind := range order {
		if n, ok := k[kind]; ok {
			parts = append(parts, fmt.Sprintf("%d %s", n, names[kind]))
		}
	}
	var rest []string
	for kind, n := range k {
		if _, ok := names[kind]; !ok && kind != model.KindVariable {
			rest = append(rest, fmt.Sprintf("%d %s", n, kind))
		}
	}
	sort.Strings(rest)
	parts = append(parts, rest...)
	if len(parts) == 0 {
		return "no usage sources"
	}
	return strings.Join(parts, ", ")
}

func code(xs []string) string {
	if len(xs) == 0 {
		return "none"
	}
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = "`" + x + "`"
	}
	return strings.Join(out, ", ")
}

func escape(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

func limit(xs []*model.Finding, n int) []*model.Finding {
	if len(xs) > n {
		return xs[:n]
	}
	return xs
}
