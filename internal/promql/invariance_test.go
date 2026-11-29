package promql

import (
	"testing"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

func refFor(t *testing.T, q string) model.Reference {
	t.Helper()
	us, err := Extract(q, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return model.Reference{Metric: us[0].Metric, Labels: us[0].Labels, AggPath: us[0].AggPath, Query: q}
}

func TestCheckAggregate(t *testing.T) {
	removed := []string{"user_agent"}
	cases := []struct {
		q    string
		want Level
	}{
		{`sum by (route) (rate(http_requests_total[5m]))`, Approx},
		{`sum by (route) (http_requests_total)`, Same},
		{`sum(http_requests_total) * 2`, Same},
		{`sum by (route) (http_requests_total * 100)`, Same},
		{`histogram_quantile(0.99, sum by (le, route) (rate(http_request_duration_seconds_bucket[5m])))`, Approx},
		{`sum by (route) (rate(a_total[5m])) / sum by (route) (rate(a_total[5m]))`, Approx},
		{`count by (route) (http_requests_total)`, Changed},
		{`avg by (route) (http_requests_total)`, Changed},
		{`max by (route) (http_requests_total)`, Changed},
		{`topk(5, sum by (route) (http_requests_total))`, Same},
		{`sum by (route) (http_requests_total > 5)`, Changed},
		{`sum by (route) (max_over_time(http_requests_total[5m]))`, Changed},
		{`sum by (route, user_agent) (http_requests_total)`, Changed},
		{`http_requests_total`, Changed},
		{`sum without (user_agent) (http_requests_total)`, Same},
		{`sum without (pod) (http_requests_total)`, Changed},
		{`sum by (route) (abs(http_requests_total))`, Changed},
		{`group by (route) (http_requests_total)`, Same},
	}
	for _, c := range cases {
		v := CheckAggregate(refFor(t, c.q), removed)
		if v.Level != c.want {
			t.Errorf("%s: %v (%s), want %v", c.q, v.Level, v.Reason, c.want)
		}
	}
}

func TestCheckLabelDrop(t *testing.T) {
	if v := CheckLabelDrop(refFor(t, `sum by (route) (x)`), []string{"instance"}); v.Level != Same {
		t.Fatalf("unrelated label: %v", v)
	}
	if v := CheckLabelDrop(refFor(t, `sum by (instance) (x)`), []string{"instance"}); v.Level != Changed {
		t.Fatalf("used label: %v", v)
	}
}

func TestUnparsedAlwaysChanged(t *testing.T) {
	r := model.Reference{Unparsed: true, Labels: model.LabelUse{All: true}}
	if CheckAggregate(r, []string{"a"}).Level != Changed || CheckLabelDrop(r, []string{"a"}).Level != Changed {
		t.Fatal("unparsed must block")
	}
}
