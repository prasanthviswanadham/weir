package prometheus

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prasanthviswanadham/weir/pkg/source"
)

func fakeProm(t *testing.T) *httptest.Server {
	t.Helper()
	series := map[string][]map[string]string{
		"http_requests_total": {
			{"__name__": "http_requests_total", "job": "api", "route": "/a", "pod": "p1"},
			{"__name__": "http_requests_total", "job": "api", "route": "/b", "pod": "p1"},
			{"__name__": "http_requests_total", "job": "api", "route": "/a", "pod": "p2"},
		},
		"req_duration_seconds_bucket": {
			{"__name__": "req_duration_seconds_bucket", "job": "api", "le": "0.1"},
			{"__name__": "req_duration_seconds_bucket", "job": "api", "le": "+Inf"},
		},
		"req_duration_seconds_sum":   {{"__name__": "req_duration_seconds_sum", "job": "api"}},
		"req_duration_seconds_count": {{"__name__": "req_duration_seconds_count", "job": "api"}},
	}
	ok := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/label/__name__/values", func(w http.ResponseWriter, r *http.Request) {
		ok(w, []string{"http_requests_total", "req_duration_seconds_bucket", "req_duration_seconds_count", "req_duration_seconds_sum"})
	})
	mux.HandleFunc("/api/v1/status/tsdb", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]any{"seriesCountByMetricName": []map[string]any{
			{"name": "http_requests_total", "value": 3},
			{"name": "req_duration_seconds_bucket", "value": 2},
			{"name": "req_duration_seconds_sum", "value": 1},
			{"name": "req_duration_seconds_count", "value": 1},
		}})
	})
	mux.HandleFunc("/api/v1/metadata", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]any{
			"http_requests_total":  []map[string]string{{"type": "counter", "help": "reqs"}},
			"req_duration_seconds": []map[string]string{{"type": "histogram", "help": "dur", "unit": "seconds"}},
		})
	})
	mux.HandleFunc("/api/v1/targets", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]any{"activeTargets": []map[string]any{{"labels": map[string]string{"job": "api"}, "scrapeInterval": "15s"}}})
	})
	mux.HandleFunc("/api/v1/query", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		// Only http_requests_total existed minAge ago.
		ok(w, map[string]any{"resultType": "vector", "result": []map[string]any{
			{"metric": map[string]string{"__name__": "http_requests_total"}, "value": []any{1, "3"}},
		}})
	})
	mux.HandleFunc("/api/v1/series", func(w http.ResponseWriter, r *http.Request) {
		var out []map[string]string
		for _, m := range r.URL.Query()["match[]"] {
			name := strings.TrimSuffix(strings.TrimPrefix(m, `{__name__="`), `"}`)
			out = append(out, series[name]...)
		}
		ok(w, out)
	})
	return httptest.NewServer(mux)
}

func TestCollect(t *testing.T) {
	srv := fakeProm(t)
	defer srv.Close()
	spec, err := source.NewSpec("type: prometheus\nurl: " + srv.URL + "\n")
	if err != nil {
		t.Fatal(err)
	}
	src, err := New(spec, source.Env{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := src.Collect(context.Background(), source.Request{Now: time.Now(), Window: 30 * 24 * time.Hour, MinAge: 14 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Items) != 2 {
		t.Fatalf("want 2 items (counter + histogram family), got %d: %+v", len(b.Items), b.Items)
	}
	byName := map[string]int{}
	for i, it := range b.Items {
		byName[it.Name] = i
	}
	h := b.Items[byName["req_duration_seconds"]]
	if h.Type != "histogram" || len(h.Members) != 3 || h.Series != 4 || len(h.Sample) != 4 || h.Unit != "seconds" {
		t.Fatalf("histogram family wrong: %+v", h)
	}
	if h.ExistedAtMinAge {
		t.Fatal("histogram should be new")
	}
	c := b.Items[byName["http_requests_total"]]
	if c.Series != 3 || !c.ExistedAtMinAge || c.ScrapeInterval != 15*time.Second || !c.SampleComplete {
		t.Fatalf("counter wrong: %+v", c)
	}
	if c.SamplesPerDay != 3*86400/15 {
		t.Fatalf("samples/day %d", c.SamplesPerDay)
	}
}

// The age check must not send one query over every series: through Thanos
// that query reads object storage and times out on real clusters.
func TestExistedAtBatches(t *testing.T) {
	var calls int
	var maxNames int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		calls++
		q := r.Form.Get("query")
		if !strings.HasPrefix(q, "group by (__name__) (") {
			t.Errorf("unexpected query %q", q)
		}
		maxNames = max(maxNames, strings.Count(q, "|")+1)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{
			"resultType": "vector", "result": []map[string]any{
				{"metric": map[string]string{"__name__": "m_0"}, "value": []any{1, "1"}},
			}}})
	}))
	defer srv.Close()
	spec, _ := source.NewSpec("type: prometheus\nurl: " + srv.URL + "\n")
	s, err := New(spec, source.Env{})
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 450)
	for i := range names {
		names[i] = fmt.Sprintf("m_%d", i)
	}
	got, err := s.(*Source).existedAt(context.Background(), time.Now(), names)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 5 || maxNames > 100 || !got["m_0"] {
		t.Fatalf("calls=%d maxNames=%d got=%v", calls, maxNames, got)
	}
}

// On Thanos the age check uses the label-values index with match[] and a
// time range, and never sends a query.
func TestExistedAtUsesIndexOnThanos(t *testing.T) {
	var queries, index int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query":
			queries++
		case "/api/v1/label/__name__/values":
			index++
			q := r.URL.Query()
			if len(q["match[]"]) != 1 || q.Get("start") == "" || q.Get("end") == "" {
				t.Errorf("label values without match[]/start/end: %v", q)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": []string{"m_1"}})
			return
		}
		http.Error(w, "unexpected", http.StatusBadRequest)
	}))
	defer srv.Close()
	spec, _ := source.NewSpec("type: prometheus\nflavor: thanos\nurl: " + srv.URL + "\n")
	s, err := New(spec, source.Env{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.(*Source).existedAt(context.Background(), time.Now(), []string{"m_0", "m_1"})
	if err != nil {
		t.Fatal(err)
	}
	if queries != 0 || index != 1 || !got["m_1"] || got["m_0"] {
		t.Fatalf("queries=%d index=%d got=%v", queries, index, got)
	}
}

// If the index call is refused, the age check falls back to queries.
func TestExistedAtFallsBackToQuery(t *testing.T) {
	var queries int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/label/__name__/values" {
			http.Error(w, "nope", http.StatusBadRequest)
			return
		}
		queries++
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{
			"resultType": "vector", "result": []map[string]any{
				{"metric": map[string]string{"__name__": "m_0"}, "value": []any{1, "1"}},
			}}})
	}))
	defer srv.Close()
	spec, _ := source.NewSpec("type: prometheus\nflavor: mimir\nurl: " + srv.URL + "\n")
	s, err := New(spec, source.Env{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.(*Source).existedAt(context.Background(), time.Now(), []string{"m_0"})
	if err != nil {
		t.Fatal(err)
	}
	if queries != 1 || !got["m_0"] {
		t.Fatalf("queries=%d got=%v", queries, got)
	}
}
