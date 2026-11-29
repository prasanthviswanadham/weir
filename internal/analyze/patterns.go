package analyze

import (
	"sort"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Pattern is a reference that matches metrics by a name pattern (a
// dashboard variable, a __name__=~ matcher, a selector with no name, or a
// query Weir could not parse) rather than by one exact name.
type Pattern struct {
	Ref *model.Reference
	// Pattern is the anchored name regex, or "unparsed".
	Pattern string
	Matches int
}

// BroadPatterns returns the pattern references that match at least frac of
// items, most matches first. One such reference marks every metric it
// matches as used, so it can hide all the waste.
func BroadPatterns(items []*model.Item, refs []model.Reference, frac float64) []Pattern {
	if len(items) == 0 {
		return nil
	}
	idx := newRefIndex(refs)
	count := map[*model.Reference]int{}
	for _, it := range items {
		names := it.SeriesNames()
		for _, rr := range idx.regex {
			for _, n := range names {
				if rr.re.MatchString(n) {
					count[rr.ref]++
					break
				}
			}
		}
		for _, u := range idx.unparsed {
			for _, n := range names {
				if _, ok := u.tokens[n]; ok {
					count[u.ref]++
					break
				}
			}
		}
	}
	seen := map[string]bool{}
	var out []Pattern
	for r, n := range count {
		if float64(n) < frac*float64(len(items)) {
			continue
		}
		p := Pattern{Ref: r, Pattern: r.NameRegex, Matches: n}
		if r.Unparsed {
			p.Pattern = "unparsed"
		}
		key := r.Source.String() + "\x00" + p.Pattern + "\x00" + r.Query
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Matches != out[j].Matches {
			return out[i].Matches > out[j].Matches
		}
		return out[i].Ref.Source.String() < out[j].Ref.Source.String()
	})
	return out
}
