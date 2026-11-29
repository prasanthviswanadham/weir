// Package promql extracts which metrics and labels a PromQL expression
// depends on (FR-13, FR-20), and checks whether a proposed aggregation
// keeps a query's result unchanged (FR-30).
//
// The rule everywhere is: when in doubt, a label is used.
package promql

import (
	"fmt"
	"sort"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Usage is one selector's dependency on a metric.
type Usage struct {
	// Metric is the exact metric name; empty when NameRegex is set.
	Metric string
	// NameRegex is an anchored regex for dynamic names.
	NameRegex string
	Labels    model.LabelUse
	AggPath   []model.AggStep
}

// Options tune extraction.
type Options struct {
	// VarNameRegex maps a dashboard variable name to a regex of the metric
	// names it can take, for variables used as a metric name.
	VarNameRegex map[string]string
}

// placeholderPrefix marks substituted dashboard variables.
const placeholderPrefix = "__weir_var_"

func init() {
	// Dashboards use experimental functions too; parse them rather than
	// failing (an unparsed query is treated as using everything).
	parser.EnableExperimentalFunctions = true
}

// Extract returns every metric usage in expr. expr may contain Grafana
// variables; they are substituted first.
func Extract(expr string, opts Options) ([]Usage, error) {
	q := SubstituteVariables(expr)
	node, err := parser.ParseExpr(q)
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	var out []Usage
	parser.Inspect(node, func(n parser.Node, path []parser.Node) error {
		vs, ok := n.(*parser.VectorSelector)
		if !ok {
			return nil
		}
		out = append(out, analyseSelector(vs, path, opts))
		return nil
	})
	return out, nil
}

func analyseSelector(vs *parser.VectorSelector, path []parser.Node, opts Options) Usage {
	u := Usage{}
	used := map[string]struct{}{}
	addUsed := func(ls ...string) {
		for _, l := range ls {
			if l != "" && l != labels.MetricName {
				used[l] = struct{}{}
			}
		}
	}

	// Metric name.
	name := vs.Name
	for _, m := range vs.LabelMatchers {
		if m.Name == labels.MetricName {
			switch m.Type {
			case labels.MatchEqual:
				name = m.Value
			case labels.MatchRegexp:
				if name == "" {
					u.NameRegex = m.Value
				}
			default:
				if name == "" {
					u.NameRegex = ".+"
				}
			}
			continue
		}
		addUsed(m.Name)
	}
	switch {
	case strings.HasPrefix(name, placeholderPrefix):
		v := strings.TrimSuffix(strings.TrimPrefix(name, placeholderPrefix), "__")
		u.NameRegex = ".+"
		if re, ok := opts.VarNameRegex[v]; ok && re != "" {
			u.NameRegex = re
		}
	case name != "":
		u.Metric = name
		u.NameRegex = ""
	case u.NameRegex == "":
		u.NameRegex = ".+"
	}

	chain := append(append([]parser.Node(nil), path...), vs)
	all := true // every label reaches the output so far
	done := false
	var except []string
	forceAll := false
	var forceExcept []string

	for i := len(chain) - 2; i >= 0; i-- {
		node, child := chain[i], chain[i+1]
		switch n := node.(type) {
		case *parser.AggregateExpr:
			if n.Param != nil && sameNode(child, n.Param) {
				// The selector is the aggregation parameter (topk(scalar(x), ...)).
				u.AggPath = append(u.AggPath, model.AggStep{Kind: "param", Op: n.Op.String()})
				if !done {
					all, done = false, true
				}
				continue
			}
			step := model.AggStep{Kind: "agg", Op: n.Op.String(), Grouping: append([]string(nil), n.Grouping...), Without: n.Without}
			u.AggPath = append(u.AggPath, step)
			if done {
				continue
			}
			if hasPlaceholder(n.Grouping) {
				// Dynamic grouping: assume every label is used.
				forceAll, forceExcept = true, append([]string(nil), except...)
			}
			switch n.Op {
			case parser.TOPK, parser.BOTTOMK, parser.LIMITK, parser.LIMIT_RATIO:
				// Selection keeps the original series and labels.
				addUsed(n.Grouping...)
				continue
			}
			if n.Without {
				except = appendUnique(except, n.Grouping...)
				continue
			}
			addUsed(n.Grouping...)
			all, done = false, true

		case *parser.Call:
			argIdx := -1
			for j, a := range n.Args {
				if sameNode(child, a) {
					argIdx = j
				}
			}
			u.AggPath = append(u.AggPath, model.AggStep{Kind: "func", Op: n.Func.Name})
			if done {
				continue
			}
			switch n.Func.Name {
			case "label_replace":
				if argIdx == 0 && len(n.Args) >= 4 {
					addUsed(stringArg(n.Args[3]))
				}
			case "label_join":
				if argIdx == 0 {
					for _, a := range n.Args[3:] {
						addUsed(stringArg(a))
					}
				}
			case "sort_by_label", "sort_by_label_desc":
				for _, a := range n.Args[1:] {
					addUsed(stringArg(a))
				}
			case "histogram_quantile", "histogram_fraction":
				// Classic histograms are grouped by le.
				addUsed("le")
			case "scalar":
				all, done = false, true
			case "absent", "absent_over_time":
				// Only the equality matchers reach the output.
				all, done = false, true
			case "count_values":
				// Not a function, kept for completeness.
			default:
				if argIdx >= 0 && n.Func.ArgTypes != nil && argIdx < len(n.Func.ArgTypes) &&
					n.Func.ArgTypes[argIdx] == parser.ValueTypeScalar {
					// The selector feeds a scalar parameter.
					all, done = false, true
				}
			}

		case *parser.BinaryExpr:
			var other parser.Expr = n.LHS
			if sameNode(child, n.LHS) {
				other = n.RHS
			}
			scalarOther := other.Type() == parser.ValueTypeScalar
			u.AggPath = append(u.AggPath, model.AggStep{
				Kind:            "binop",
				Op:              n.Op.String(),
				OtherSideScalar: scalarOther,
				Comparison:      n.Op.IsComparisonOperator() && !n.ReturnBool,
			})
			if done || scalarOther || n.VectorMatching == nil {
				continue
			}
			vm := n.VectorMatching
			if vm.On {
				addUsed(vm.MatchingLabels...)
				if hasPlaceholder(vm.MatchingLabels) {
					forceAll, forceExcept = true, append([]string(nil), except...)
				}
			} else {
				// Default or ignoring(): every other label takes part in matching.
				forceAll = true
				forceExcept = appendUnique(append([]string(nil), except...), vm.MatchingLabels...)
			}
			addUsed(vm.Include...)

		case *parser.SubqueryExpr:
			u.AggPath = append(u.AggPath, model.AggStep{Kind: "subquery", Op: "subquery"})
		}
	}

	explicit := sortedSet(used)
	switch {
	case !done && all:
		u.Labels = model.LabelUse{All: true, Except: sortedUnique(except), Labels: explicit}
	default:
		u.Labels = model.LabelUse{Labels: explicit}
	}
	if forceAll {
		u.Labels = u.Labels.Merge(model.LabelUse{All: true, Except: sortedUnique(forceExcept)})
	}
	return u
}

// sameNode compares AST nodes by identity, unwrapping parens and
// step-invariant wrappers the parser may add.
func sameNode(a, b parser.Node) bool {
	return unwrap(a) == unwrap(b)
}

func unwrap(n parser.Node) parser.Node {
	for {
		switch x := n.(type) {
		case *parser.StepInvariantExpr:
			n = x.Expr
		default:
			return n
		}
	}
}

func stringArg(e parser.Expr) string {
	for {
		switch x := e.(type) {
		case *parser.StringLiteral:
			return x.Val
		case *parser.ParenExpr:
			e = x.Expr
		case *parser.StepInvariantExpr:
			e = x.Expr
		default:
			return ""
		}
	}
}

func hasPlaceholder(ls []string) bool {
	for _, l := range ls {
		if strings.HasPrefix(l, placeholderPrefix) {
			return true
		}
	}
	return false
}

func appendUnique(xs []string, add ...string) []string {
	for _, a := range add {
		found := false
		for _, x := range xs {
			if x == a {
				found = true
				break
			}
		}
		if !found {
			xs = append(xs, a)
		}
	}
	return xs
}

func sortedSet(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		if strings.HasPrefix(k, placeholderPrefix) {
			continue
		}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedUnique(xs []string) []string {
	m := map[string]struct{}{}
	for _, x := range xs {
		m[x] = struct{}{}
	}
	return sortedSet(m)
}
