// Package common holds helpers shared by source plug-ins.
package common

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

// FromQuery turns one PromQL expression into references. An expression
// that cannot be parsed yields one Unparsed reference, which the analyzer
// treats as using every label of every metric named in the text.
func FromQuery(ref model.SourceRef, query string, opts promql.Options) []model.Reference {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	us, err := promql.Extract(query, opts)
	if err != nil {
		return []model.Reference{{Source: ref, Query: query, Unparsed: true, Labels: model.LabelUse{All: true}}}
	}
	out := make([]model.Reference, 0, len(us))
	for _, u := range us {
		out = append(out, model.Reference{
			Source:    ref,
			Metric:    u.Metric,
			NameRegex: u.NameRegex,
			Query:     query,
			Labels:    u.Labels,
			AggPath:   u.AggPath,
		})
	}
	return out
}

// FromSelectorLabels builds a reference for "metric uses these labels"
// (label_values(metric, label), Pyrra grouping, manual references).
func FromSelectorLabels(ref model.SourceRef, selector string, lbls []string, opts promql.Options) []model.Reference {
	refs := FromQuery(ref, selector, opts)
	for i := range refs {
		refs[i].Labels = refs[i].Labels.Merge(model.LabelUse{Labels: lbls})
	}
	return refs
}

var (
	reLabelValues  = regexp.MustCompile(`^\s*label_values\(\s*(.*?)\s*,\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)\s*$`)
	reLabelValues1 = regexp.MustCompile(`^\s*label_values\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)\s*$`)
	reQueryResult  = regexp.MustCompile(`^\s*query_result\(\s*(.*)\s*\)\s*$`)
	reMetrics      = regexp.MustCompile(`^\s*metrics\(\s*(.*?)\s*\)\s*$`)
	reLabelNames   = regexp.MustCompile(`^\s*label_names\(`)
)

// VariableQuery describes a Grafana-style variable query.
type VariableQuery struct {
	// Refs are references created by the variable query itself.
	Refs []model.Reference
	// NameRegex is set when the variable yields metric names.
	NameRegex string
}

// ParseVariableQuery handles label_values(), query_result(), metrics()
// and plain PromQL variable queries. regex is the variable's regex filter.
func ParseVariableQuery(ref model.SourceRef, q, regex string, opts promql.Options) VariableQuery {
	var vq VariableQuery
	switch {
	case q == "" || reLabelNames.MatchString(q):
		return vq
	case reLabelValues1.MatchString(q):
		lbl := reLabelValues1.FindStringSubmatch(q)[1]
		if lbl == "__name__" {
			vq.NameRegex = cleanRegex(regex)
		}
		// label_values(label) lists values across all series: no metric.
		return vq
	case reLabelValues.MatchString(q):
		m := reLabelValues.FindStringSubmatch(q)
		if m[2] == "__name__" {
			vq.NameRegex = cleanRegex(regex)
			return vq
		}
		vq.Refs = FromSelectorLabels(ref, m[1], []string{m[2]}, opts)
		return vq
	case reMetrics.MatchString(q):
		re := strings.Trim(reMetrics.FindStringSubmatch(q)[1], `"'`)
		if regex != "" {
			re = cleanRegex(regex)
		}
		if re == "" {
			re = ".+"
		}
		vq.NameRegex = re
		return vq
	case reQueryResult.MatchString(q):
		vq.Refs = FromQuery(ref, reQueryResult.FindStringSubmatch(q)[1], opts)
		return vq
	}
	vq.Refs = FromQuery(ref, q, opts)
	return vq
}

// cleanRegex turns a Grafana regex like /^node_.*/ into an anchored-free body.
func cleanRegex(re string) string {
	re = strings.TrimSpace(re)
	if re == "" {
		return ".+"
	}
	if strings.HasPrefix(re, "/") {
		if i := strings.LastIndex(re, "/"); i > 0 {
			re = re[1:i]
		}
	}
	re = strings.TrimPrefix(re, "^")
	re = strings.TrimSuffix(re, "$")
	if _, err := regexp.Compile(re); err != nil || re == "" {
		return ".+"
	}
	return re
}

// ExpandPaths resolves globs (with ** support) relative to base.
func ExpandPaths(base string, patterns []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, pat := range patterns {
		p := pat
		if !filepath.IsAbs(p) {
			p = filepath.Join(base, p)
		}
		matches, err := glob(p)
		if err != nil {
			return nil, err
		}
		// A configured path that matches nothing is almost always a mistake
		// (wrong folder, export not run). Fail instead of reading nothing.
		if len(matches) == 0 {
			if filepath.IsAbs(pat) {
				return nil, fmt.Errorf("no files match %s", pat)
			}
			return nil, fmt.Errorf("no files match %s (looked for %s; paths are relative to the folder holding weir.yaml)", pat, p)
		}
		for _, m := range matches {
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func glob(pattern string) ([]string, error) {
	if !strings.Contains(pattern, "**") {
		m, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		var files []string
		for _, f := range m {
			if st, err := os.Stat(f); err == nil && st.IsDir() {
				sub, _ := glob(filepath.Join(f, "**", "*"))
				files = append(files, sub...)
				continue
			}
			files = append(files, f)
		}
		return files, nil
	}
	root := pattern[:strings.Index(pattern, "**")]
	rest := strings.TrimPrefix(pattern[len(root)+2:], string(filepath.Separator))
	var out []string
	err := filepath.WalkDir(filepath.Clean(root), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if rest == "" || rest == "*" {
			out = append(out, path)
			return nil
		}
		if ok, _ := filepath.Match(rest, filepath.Base(path)); ok {
			out = append(out, path)
		}
		return nil
	})
	return out, err
}

// YAMLDocs decodes every document of a (multi-document) YAML or JSON file.
// Kubernetes List objects are flattened into their items.
func YAMLDocs(data []byte) ([]map[string]any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []map[string]any
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, err
		}
		if doc == nil {
			continue
		}
		if kind, _ := doc["kind"].(string); strings.HasSuffix(kind, "List") {
			if items, ok := doc["items"].([]any); ok {
				for _, it := range items {
					if m, ok := it.(map[string]any); ok {
						out = append(out, m)
					}
				}
				continue
			}
		}
		out = append(out, doc)
	}
	return out, nil
}

// Str returns m[k] as a string.
func Str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// Map returns m[k] as a map.
func Map(m map[string]any, k string) map[string]any {
	v, _ := m[k].(map[string]any)
	return v
}

// Slice returns m[k] as a slice.
func Slice(m map[string]any, k string) []any {
	v, _ := m[k].([]any)
	return v
}

// Dig walks nested maps.
func Dig(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		if cur == nil {
			return nil
		}
		cur = Map(cur, k)
	}
	return cur
}

// Walk visits every map in a decoded JSON/YAML tree, depth first.
func Walk(v any, fn func(m map[string]any)) {
	switch x := v.(type) {
	case map[string]any:
		fn(x)
		for _, c := range x {
			Walk(c, fn)
		}
	case []any:
		for _, c := range x {
			Walk(c, fn)
		}
	}
}

// Meta returns metadata.namespace/name of a Kubernetes object.
func Meta(doc map[string]any) (namespace, name string) {
	md := Map(doc, "metadata")
	return Str(md, "namespace"), Str(md, "name")
}
