package analyze

import (
	"regexp"
	"strings"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

// refIndex finds the references of an item quickly.
type refIndex struct {
	exact    map[string][]*model.Reference
	regex    []regexRef
	unparsed []unparsedRef
}

type regexRef struct {
	re  *regexp.Regexp
	ref *model.Reference
}

type unparsedRef struct {
	tokens map[string]struct{}
	ref    *model.Reference
}

var tokenRe = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)

func newRefIndex(refs []model.Reference) *refIndex {
	idx := &refIndex{exact: map[string][]*model.Reference{}}
	cache := map[string]*regexp.Regexp{}
	for i := range refs {
		r := &refs[i]
		switch {
		case r.Unparsed:
			toks := map[string]struct{}{}
			for _, t := range tokenRe.FindAllString(r.Query, -1) {
				toks[t] = struct{}{}
			}
			idx.unparsed = append(idx.unparsed, unparsedRef{tokens: toks, ref: r})
		case r.Metric != "":
			idx.exact[r.Metric] = append(idx.exact[r.Metric], r)
		case r.NameRegex != "":
			re, ok := cache[r.NameRegex]
			if !ok {
				var err error
				re, err = regexp.Compile("^(?:" + r.NameRegex + ")$")
				if err != nil {
					// An invalid regex cannot be evaluated: match everything.
					re = regexp.MustCompile(".*")
				}
				cache[r.NameRegex] = re
			}
			idx.regex = append(idx.regex, regexRef{re: re, ref: r})
		}
	}
	return idx
}

func (idx *refIndex) match(it *model.Item) []*model.Reference {
	var out []*model.Reference
	seen := map[*model.Reference]bool{}
	add := func(r *model.Reference) {
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	names := it.SeriesNames()
	for _, n := range names {
		for _, r := range idx.exact[n] {
			add(r)
		}
	}
	for _, rr := range idx.regex {
		for _, n := range names {
			if rr.re.MatchString(n) {
				add(rr.ref)
				break
			}
		}
	}
	for _, u := range idx.unparsed {
		for _, n := range names {
			if _, ok := u.tokens[n]; ok {
				add(u.ref)
				break
			}
		}
	}
	return out
}

// protectedList is the compiled protected list (FR-28).
type protectedList []protectedRule

type protectedRule struct {
	name, namespace, team *regexp.Regexp
	labels                map[string]*regexp.Regexp
	desc                  string
}

func compileProtected(ps []config.Protected) protectedList {
	var out protectedList
	for _, p := range ps {
		r := protectedRule{labels: map[string]*regexp.Regexp{}}
		var parts []string
		if p.Name != "" {
			r.name = regexp.MustCompile("^(?:" + p.Name + ")$")
			parts = append(parts, "name="+p.Name)
		}
		if p.Namespace != "" {
			r.namespace = regexp.MustCompile("^(?:" + p.Namespace + ")$")
			parts = append(parts, "namespace="+p.Namespace)
		}
		if p.Team != "" {
			r.team = regexp.MustCompile("^(?:" + p.Team + ")$")
			parts = append(parts, "team="+p.Team)
		}
		for k, v := range p.Labels {
			r.labels[k] = regexp.MustCompile("^(?:" + v + ")$")
			parts = append(parts, k+"="+v)
		}
		r.desc = "protected list (" + strings.Join(parts, ", ") + ")"
		if p.Reason != "" {
			r.desc += ": " + p.Reason
		}
		out = append(out, r)
	}
	return out
}

var namespaceLabels = []string{"namespace", "k8s_namespace_name", "exported_namespace", "kubernetes_namespace"}

// match returns a reason when the item is protected, or "".
func (pl protectedList) match(it *model.Item) string {
	for _, r := range pl {
		if r.name != nil {
			hit := false
			for _, n := range it.SeriesNames() {
				if r.name.MatchString(n) {
					hit = true
				}
			}
			if !hit {
				continue
			}
			if r.namespace == nil && r.team == nil && len(r.labels) == 0 {
				return r.desc
			}
		}
		if r.namespace == nil && r.team == nil && len(r.labels) == 0 {
			continue
		}
		if len(it.Sample) == 0 {
			// Label-based protection cannot be verified: stay safe.
			return r.desc + " (no series sample to verify, so treated as matching)"
		}
		if r.team != nil && r.team.MatchString(it.Owner.Team) {
			return r.desc
		}
		for _, ls := range it.Sample {
			if r.namespace != nil {
				for _, l := range namespaceLabels {
					if v, ok := ls[l]; ok && r.namespace.MatchString(v) {
						return r.desc
					}
				}
			}
			if r.team != nil {
				if v, ok := ls["team"]; ok && r.team.MatchString(v) {
					return r.desc
				}
			}
			for k, re := range r.labels {
				if v, ok := ls[k]; ok && re.MatchString(v) {
					return r.desc
				}
			}
		}
	}
	return ""
}
