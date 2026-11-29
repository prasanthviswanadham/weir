package promql

import (
	"fmt"
	"strings"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Level is how a proposed change affects a query's result.
type Level int

const (
	// Same: the result is identical.
	Same Level = iota
	// Approx: the result is equal except around counter resets or sample
	// alignment (rate of a sum vs sum of rates). Medium risk.
	Approx
	// Changed: the result would differ. The rule is blocked.
	Changed
)

func (l Level) String() string {
	switch l {
	case Same:
		return "same"
	case Approx:
		return "approximate"
	}
	return "changed"
}

// Verdict explains a Level.
type Verdict struct {
	Level  Level
	Reason string
}

// passthrough functions only touch labels or ordering.
var passthrough = map[string]bool{
	"label_replace": true, "label_join": true, "sort": true, "sort_desc": true,
	"sort_by_label": true, "sort_by_label_desc": true,
}

// approxFuncs commute with a sum except around counter resets or sample
// alignment.
var approxFuncs = map[string]bool{
	"rate": true, "irate": true, "increase": true, "delta": true, "idelta": true, "deriv": true,
	"sum_over_time": true, "avg_over_time": true, "last_over_time": true,
}

// CheckDrop reports how dropping the whole metric affects a reference.
func CheckDrop(ref model.Reference) Verdict {
	return Verdict{Level: Changed, Reason: "the query reads this metric"}
}

// CheckLabelDrop reports how removing redundant labels (no series merge)
// affects a reference: only queries that use the labels change.
func CheckLabelDrop(ref model.Reference, removed []string) Verdict {
	for _, l := range removed {
		if ref.Unparsed || ref.Labels.Uses(l) {
			return Verdict{Level: Changed, Reason: fmt.Sprintf("the query uses label %q", l)}
		}
	}
	return Verdict{Level: Same}
}

// CheckAggregate reports how summing away removed labels before storage
// affects a reference (FR-30, plan §5.2). The collector aggregation is a
// sum, so a query keeps its result only when it sums those labels away
// before any non-linear operation.
func CheckAggregate(ref model.Reference, removed []string) Verdict {
	if ref.Unparsed {
		return Verdict{Level: Changed, Reason: "the query could not be parsed"}
	}
	for _, l := range removed {
		if ref.Labels.Uses(l) {
			return Verdict{Level: Changed, Reason: fmt.Sprintf("the query uses label %q", l)}
		}
	}
	level := Same
	reason := ""
	for _, step := range ref.AggPath {
		switch step.Kind {
		case "param":
			return Verdict{Level: Changed, Reason: fmt.Sprintf("the metric is a parameter of %s", step.Op)}
		case "func":
			switch {
			case passthrough[step.Op]:
			case approxFuncs[step.Op]:
				if level < Approx {
					level, reason = Approx, fmt.Sprintf("%s of a sum differs from a sum of %s around counter resets", step.Op, step.Op)
				}
			default:
				return Verdict{Level: Changed, Reason: fmt.Sprintf("%s is applied before the labels are summed away", step.Op)}
			}
		case "subquery":
			if level < Approx {
				level, reason = Approx, "subquery sampling may differ"
			}
		case "binop":
			if step.OtherSideScalar && (step.Op == "*" || step.Op == "/") && !step.Comparison {
				continue
			}
			if step.Comparison {
				return Verdict{Level: Changed, Reason: fmt.Sprintf("the series are filtered with %s before the labels are summed away", step.Op)}
			}
			return Verdict{Level: Changed, Reason: fmt.Sprintf("%s is applied to each series before the labels are summed away", step.Op)}
		case "agg":
			op := strings.ToLower(step.Op)
			removes := aggRemoves(step, removed)
			switch op {
			case "sum":
				if removes {
					return Verdict{Level: level, Reason: reason}
				}
			case "group":
				if removes {
					return Verdict{Level: level, Reason: reason}
				}
				return Verdict{Level: Changed, Reason: "group() keeps the labels, then their series merge"}
			default:
				return Verdict{Level: Changed, Reason: fmt.Sprintf("%s() over the series gives a different result after they are summed", op)}
			}
		}
	}
	// The labels reach the output: Labels.Uses should have caught it.
	return Verdict{Level: Changed, Reason: "the labels reach the query result"}
}

// aggRemoves reports whether an aggregation step removes every label in removed.
func aggRemoves(step model.AggStep, removed []string) bool {
	in := func(l string) bool {
		for _, g := range step.Grouping {
			if g == l {
				return true
			}
		}
		return false
	}
	for _, l := range removed {
		if step.Without && !in(l) {
			return false
		}
		if !step.Without && in(l) {
			return false
		}
	}
	return true
}
