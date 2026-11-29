// Package naming maps backend metric and label names back to the names an
// OpenTelemetry Collector pipeline sees (FR-51).
//
// A backend name can come from two places: a Prometheus receiver scrape
// (names stay as scraped, with _total possibly trimmed) or an OTLP SDK
// (dotted names, translated by the exporter with unit and type suffixes).
// Weir emits rules that match every candidate, and marks an item
// ambiguous when a candidate could also belong to another item.
package naming

import (
	"sort"
	"strings"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

// unitWords maps Prometheus unit suffixes to UCUM units used by OTel.
var unitWords = map[string]string{
	"seconds": "s", "milliseconds": "ms", "microseconds": "us", "nanoseconds": "ns",
	"minutes": "min", "hours": "h", "days": "d",
	"bytes": "By", "kilobytes": "kBy", "megabytes": "MBy", "gigabytes": "GBy",
	"ratio": "1", "percent": "%", "celsius": "Cel", "hertz": "Hz",
	"joules": "J", "watts": "W", "volts": "V", "amperes": "A", "meters": "m", "grams": "g",
}

// Candidates returns collector-side name candidates for an item, the
// backend name first.
func Candidates(it *model.Item) []string {
	name := it.Name
	set := []string{name}
	add := func(s string) {
		if s == "" {
			return
		}
		for _, x := range set {
			if x == s {
				return
			}
		}
		set = append(set, s)
	}
	base := name
	if t, ok := strings.CutSuffix(base, "_total"); ok {
		base = t
		add(base) // Prometheus receiver with suffix trimming
	}
	// Strip a unit suffix ("_seconds"), then dot the rest: OTLP SDK names.
	stem := base
	for word := range unitWords {
		if t, ok := strings.CutSuffix(stem, "_"+word); ok {
			stem = t
			break
		}
	}
	if strings.Contains(stem, "_") {
		add(strings.ReplaceAll(stem, "_", "."))
	}
	if stem != base {
		add(stem)
	}
	return set
}

// LabelCandidates returns collector attribute candidates for a label.
func LabelCandidates(l string) []string {
	if strings.Contains(l, "_") {
		return []string{l, strings.ReplaceAll(l, "_", ".")}
	}
	return []string{l}
}

// Resolve sets CollectorNames and NameAmbiguous on every item.
func Resolve(items []*model.Item) {
	owners := map[string][]string{}
	for _, it := range items {
		it.CollectorNames = Candidates(it)
		for _, c := range it.CollectorNames {
			owners[c] = append(owners[c], it.Name)
		}
	}
	for _, it := range items {
		it.NameAmbiguous = false
		for _, c := range it.CollectorNames {
			if len(uniq(owners[c])) > 1 {
				it.NameAmbiguous = true
			}
		}
	}
}

func uniq(xs []string) []string {
	m := map[string]struct{}{}
	for _, x := range xs {
		m[x] = struct{}{}
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
