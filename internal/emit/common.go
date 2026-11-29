// Package emitters holds the built-in output formats.
package emitters

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/report"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Header is written at the top of every managed file.
const Header = "# Managed by Weir (https://github.com/prasanthviswanadham/weir). Do not edit by hand:\n# the next proposal overwrites this file. Each rule names its finding; run\n# `weir explain <ID>` for the full evidence.\n"

// Comment is the one-line rule comment required by FR-26.
func Comment(f *model.Finding, currency string) string {
	e := f.Evidence
	refs := fmt.Sprintf("%d refs", e.References)
	if e.References == 1 {
		refs = "1 ref"
	}
	if checked := checkedShort(e); checked != "" {
		refs += " (" + checked + ")"
	}
	action := report.ActionText(f)
	return fmt.Sprintf("%s %s · %s · %s → %s series · ~%s/mo",
		f.ID, action, refs, report.Count(f.Series), report.Count(f.SeriesAfter), report.Money(currency, f.Saving))
}

func checkedShort(e model.Evidence) string {
	var parts []string
	add := func(k model.SourceKind, one, many string) {
		if n, ok := e.SourcesChecked[k]; ok {
			label := many
			if n == 1 {
				label = one
			}
			parts = append(parts, fmt.Sprintf("%d %s", n, label))
		}
	}
	add(model.KindDashboard, "dashboard", "dashboards")
	add(model.KindAlert, "alert", "alerts")
	add(model.KindRecording, "recording rule", "recording rules")
	add(model.KindSLO, "SLO", "SLOs")
	if _, ok := e.SourcesChecked[model.KindAdhoc]; ok {
		parts = append(parts, fmt.Sprintf("%dd query log", int(e.Window.Hours()/24)))
	}
	return strings.Join(parts, ", ")
}

// Sorted returns proposed findings sorted by ID for stable output.
func Sorted(fs []*model.Finding) []*model.Finding {
	var out []*model.Finding
	for _, f := range fs {
		if f.Proposed {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// quoteOTTL quotes a string literal for OTTL.
func quoteOTTL(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// yamlSingle quotes a YAML scalar with single quotes.
func yamlSingle(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// nameRegex builds an anchored-by-Prometheus regex matching every name.
func nameRegex(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = regexp.QuoteMeta(n)
	}
	sort.Strings(q)
	return strings.Join(q, "|")
}
