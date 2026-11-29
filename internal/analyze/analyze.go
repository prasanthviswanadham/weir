// Package analyze builds the usage picture for every item: which
// references use it and which labels they need (FR-11, FR-13), whether it
// is protected or too new (FR-27, FR-28, FR-29), its usage score (FR-12),
// cost (FR-14) and the evidence behind it (FR-16).
package analyze

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Input is everything the analyzer needs.
type Input struct {
	Now        time.Time
	Items      []*model.Item
	References []model.Reference
	Coverage   model.Coverage
	TotalUsers int
	UsersKnown bool
}

// Item is the analysis of one inventory item.
type Item struct {
	Item *model.Item
	// Refs are every reference that matches the item.
	Refs []*model.Reference
	// Use is the merged label usage of all refs.
	Use         model.LabelUse
	Protected   bool
	ProtectedBy []model.SourceRef
	// ProtectReason explains list-based protection (FR-28).
	ProtectReason string
	TooNew        bool
	Class         model.Class
	Score         float64
	MonthlyCost   float64
	// UnusedLabels drive cardinality but no reference uses them (FR-13),
	// highest cardinality first.
	UnusedLabels []string
	Executions   int64
	UniqueUsers  int
	LastSeen     time.Time
	Notes        []string
}

// Result is the analysis of the whole inventory.
type Result struct {
	Now          time.Time
	Items        []*Item
	Coverage     model.Coverage
	TotalMonthly float64
	TotalSeries  int64
	UsersKnown   bool
	Window       time.Duration
	// Notices are problems with the analysis itself that every report shows.
	Notices []string
}

// Run analyses every item.
func Run(cfg *config.Config, in Input) *Result {
	res := &Result{Now: in.Now, Coverage: in.Coverage, UsersKnown: in.UsersKnown, Window: cfg.Window.D()}
	idx := newRefIndex(in.References)
	prot := compileProtected(cfg.Protected)
	include := compileOpt(cfg.Analysis.Include)
	exclude := compileOpt(cfg.Analysis.Exclude)
	adhocConfigured := in.Coverage.Kinds[model.KindAdhoc] > 0 || hasQueryLogSource(in.Coverage)

	for _, it := range in.Items {
		if include != nil && !include.MatchString(it.Name) {
			continue
		}
		if exclude != nil && exclude.MatchString(it.Name) {
			continue
		}
		LabelStats(it, cfg.Analysis.InstanceLabels)
		it.Owner = ownerOf(it, cfg.Owners.Labels)

		a := &Item{Item: it, Refs: idx.match(it)}
		for _, r := range a.Refs {
			a.Use = a.Use.Merge(r.Labels)
			a.Executions += r.Executions
			if r.UniqueUsers > a.UniqueUsers {
				a.UniqueUsers = r.UniqueUsers
			}
			if r.LastSeen.After(a.LastSeen) {
				a.LastSeen = r.LastSeen
			}
			if r.Source.Kind.ProtectsItem() || r.Protect {
				a.Protected = true
				a.ProtectedBy = appendRef(a.ProtectedBy, r.Source)
			}
			if r.Unparsed {
				a.Notes = appendNote(a.Notes, "referenced by a query Weir could not parse; every label is treated as used")
			}
			if r.Metric == "" && r.NameRegex != "" {
				a.Notes = appendNote(a.Notes, fmt.Sprintf("matched by a dynamic name (%s); every query using it counts", r.NameRegex))
			}
		}
		if reason := prot.match(it); reason != "" {
			a.Protected = true
			a.ProtectReason = reason
		}
		a.TooNew = tooNew(it, in.Now, cfg.MinAge.D())

		a.UnusedLabels = unusedLabels(it, a.Use, len(a.Refs) > 0, cfg.Analysis.MinLabelCardinality)
		switch {
		case a.Protected:
			a.Class = model.ClassProtected
		case a.TooNew:
			a.Class = model.ClassTooNew
		case len(a.Refs) == 0:
			a.Class = model.ClassUnused
		case len(a.UnusedLabels) > 0:
			a.Class = model.ClassPartlyUsed
		default:
			a.Class = model.ClassUsed
		}
		a.Score = score(a.Refs, in.TotalUsers, in.UsersKnown)
		a.MonthlyCost = Cost(cfg.Pricing, it.Series, it.BytesPerDay)
		if !adhocConfigured {
			a.Notes = appendNote(a.Notes, "no query log source configured: ad-hoc queries were not checked")
		}
		if len(it.Sample) == 0 && it.Series > 0 {
			a.Notes = appendNote(a.Notes, "no series sample: label cardinality unknown")
		} else if !it.SampleComplete {
			a.Notes = appendNote(a.Notes, fmt.Sprintf("label statistics from a sample of %d of %d series", len(it.Sample), it.Series))
		}
		res.Items = append(res.Items, a)
		res.TotalMonthly += a.MonthlyCost
		res.TotalSeries += it.Series
	}
	res.Notices = broadNotices(in.Items, in.References)
	return res
}

// broadNotices reports pattern references that match most metrics: each
// makes everything it matches count as used.
func broadNotices(items []*model.Item, refs []model.Reference) []string {
	if len(items) < 20 {
		return nil
	}
	var out []string
	for _, p := range BroadPatterns(items, refs, 0.5) {
		out = append(out, fmt.Sprintf("%s matches %d of %d metrics by name pattern %s, so all of them count as used. Query: %s",
			p.Ref.Source.String(), p.Matches, len(items), p.Pattern, shorten(p.Ref.Query, 160)))
	}
	return out
}

func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Cost converts series or bytes into a monthly amount (FR-14).
func Cost(p config.Pricing, series, bytesPerDay int64) float64 {
	c := float64(series) * p.PerSeriesMonth
	if p.PerGB > 0 {
		c += float64(bytesPerDay) * 30 / 1e9 * p.PerGB
	}
	return c
}

// score implements FR-12: references + executions x (unique users / total
// users). Without user data the ratio is 1.
func score(refs []*model.Reference, totalUsers int, usersKnown bool) float64 {
	s := 0.0
	for _, r := range refs {
		s++
		ratio := 1.0
		if usersKnown && totalUsers > 0 {
			ratio = float64(r.UniqueUsers) / float64(totalUsers)
		}
		s += float64(r.Executions) * ratio
	}
	return s
}

func tooNew(it *model.Item, now time.Time, minAge time.Duration) bool {
	if minAge <= 0 {
		return false
	}
	if it.AgeChecked {
		return !it.ExistedAtMinAge
	}
	return it.FirstSeen.IsZero() || now.Sub(it.FirstSeen) < minAge
}

// unusedLabels lists labels that vary but no reference uses. Items with no
// references have every label unused, but the metric itself is dropped then.
func unusedLabels(it *model.Item, use model.LabelUse, referenced bool, minCard int) []string {
	if !referenced {
		return nil
	}
	var out []string
	for name, li := range it.Labels {
		if li.Cardinality < minCard {
			continue
		}
		if name == "le" || name == "quantile" {
			// Bucket and quantile labels are structural for the family.
			continue
		}
		if !use.Uses(name) {
			out = append(out, name)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ci, cj := it.Labels[out[i]].Cardinality, it.Labels[out[j]].Cardinality
		if ci != cj {
			return ci > cj
		}
		return out[i] < out[j]
	})
	return out
}

// LabelStats fills it.Labels from the series sample: cardinality,
// location and redundancy.
func LabelStats(it *model.Item, instanceLabels []string) {
	if it.Labels == nil {
		it.Labels = map[string]*model.LabelInfo{}
	}
	inst := map[string]bool{}
	for _, l := range instanceLabels {
		inst[l] = true
	}
	values := map[string]map[string]struct{}{}
	for _, ls := range it.Sample {
		for k, v := range ls {
			if values[k] == nil {
				values[k] = map[string]struct{}{}
			}
			values[k][v] = struct{}{}
		}
	}
	for name, vs := range values {
		li := it.Labels[name]
		if li == nil {
			li = &model.LabelInfo{Name: name}
			it.Labels[name] = li
		}
		li.Cardinality = len(vs)
		li.Location = model.LocationDatapoint
		if inst[name] {
			li.Location = model.LocationInstance
		}
	}
	// Redundancy: removing the label merges no series in the sample.
	if len(it.Sample) == 0 {
		return
	}
	full := distinct(it.Sample, nil)
	for name, li := range it.Labels {
		if li.Cardinality < 2 {
			li.Redundant = true
			continue
		}
		li.Redundant = distinct(it.Sample, []string{name}) == full
	}
}

// EstimateAfter estimates the series left after removing labels.
func EstimateAfter(it *model.Item, remove []string) int64 {
	if len(remove) == 0 {
		return it.Series
	}
	if len(it.Sample) == 0 {
		return it.Series // unknown: claim no saving
	}
	before := distinct(it.Sample, nil)
	after := distinct(it.Sample, remove)
	if before == 0 {
		return it.Series
	}
	est := int64(float64(it.Series) * float64(after) / float64(before))
	if est < 1 {
		est = 1
	}
	return est
}

func distinct(sample []model.LabelSet, without []string) int {
	skip := map[string]bool{}
	for _, w := range without {
		skip[w] = true
	}
	seen := map[string]struct{}{}
	keys := make([]string, 0, 16)
	var sb strings.Builder
	for _, ls := range sample {
		keys = keys[:0]
		for k := range ls {
			if !skip[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		sb.Reset()
		for _, k := range keys {
			sb.WriteString(k)
			sb.WriteByte(0)
			sb.WriteString(ls[k])
			sb.WriteByte(1)
		}
		seen[sb.String()] = struct{}{}
	}
	return len(seen)
}

func ownerOf(it *model.Item, labels []string) model.Owner {
	var o model.Owner
	for _, l := range labels {
		v := mostCommon(it.Sample, l)
		if v == "" {
			continue
		}
		switch l {
		case "team", "owner", "squad":
			if o.Team == "" {
				o.Team = v
			}
		case "namespace", "k8s_namespace_name", "kubernetes_namespace":
			if o.Namespace == "" {
				o.Namespace = v
			}
		default:
			if o.Service == "" {
				o.Service = v
			}
		}
	}
	return o
}

func mostCommon(sample []model.LabelSet, label string) string {
	counts := map[string]int{}
	best, bestN := "", 0
	for _, ls := range sample {
		v, ok := ls[label]
		if !ok || v == "" {
			continue
		}
		counts[v]++
		if counts[v] > bestN || (counts[v] == bestN && v < best) {
			best, bestN = v, counts[v]
		}
	}
	return best
}

func appendRef(xs []model.SourceRef, r model.SourceRef) []model.SourceRef {
	for _, x := range xs {
		if x.Kind == r.Kind && x.ID == r.ID {
			return xs
		}
	}
	return append(xs, r)
}

func appendNote(xs []string, n string) []string {
	for _, x := range xs {
		if x == n {
			return xs
		}
	}
	return append(xs, n)
}

func compileOpt(re string) *regexp.Regexp {
	if re == "" {
		return nil
	}
	return regexp.MustCompile("^(?:" + re + ")$")
}

func hasQueryLogSource(c model.Coverage) bool {
	for _, s := range c.Sources {
		if strings.HasPrefix(s.Type, "querylog") || s.Type == "exec" {
			return true
		}
	}
	return false
}
