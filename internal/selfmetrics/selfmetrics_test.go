package selfmetrics

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	out := Text([]Metric{
		{Name: "weir_findings", Help: "Items by class.", Labels: map[string]string{"class": "unused"}, Value: 3},
		{Name: "weir_findings", Labels: map[string]string{"class": "used"}, Value: 10},
		{Name: "weir_series", Value: 1.5e6},
	})
	for _, want := range []string{"# HELP weir_findings Items by class.", "# TYPE weir_findings gauge", `weir_findings{class="unused"} 3`, "weir_series 1.5e+06"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
