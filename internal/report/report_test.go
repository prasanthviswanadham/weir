package report

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

func TestTableExplainsTooNew(t *testing.T) {
	d := &Data{
		Currency: "USD", Window: 14 * 24 * time.Hour, MinAge: 7 * 24 * time.Hour,
		Findings: []*model.Finding{
			{Metric: "a", Class: model.ClassTooNew, Series: 19_456, MonthlyCost: 19.46},
			{Metric: "b", Class: model.ClassTooNew, Series: 544, MonthlyCost: 0.54},
		},
	}
	var b bytes.Buffer
	Table(&b, d, Filter{})
	out := b.String()
	if strings.Contains(out, "\nNo waste found.\n") {
		t.Fatalf("too-new metrics hidden behind 'No waste found':\n%s", out)
	}
	for _, want := range []string{"old enough to judge", "2 metrics (20k series, $20.00/mo)", "7d ago"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
