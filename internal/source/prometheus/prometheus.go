// Package prometheus reads the metric inventory from Prometheus-compatible
// backends: Prometheus, Mimir, Thanos, VictoriaMetrics and Cortex (FR-1).
// It only uses read APIs and batches work to avoid loading the backend.
package prometheus

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prasanthviswanadham/weir/internal/httpx"
	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("prometheus", New) }

// Options are the plug-in specific fields.
type Options struct {
	URL            string          `yaml:"url"`
	Auth           secret.HTTPAuth `yaml:"auth"`
	Flavor         string          `yaml:"flavor"` // prometheus | mimir | thanos | victoriametrics | cortex
	Timeout        string          `yaml:"timeout"`
	MaxConcurrency int             `yaml:"maxConcurrency"`
	// Match limits the inventory, e.g. '{job=~"api|web"}'.
	Match string `yaml:"match"`
	// SeriesSampleLimit bounds the series fetched per metric (default 20000).
	SeriesSampleLimit int `yaml:"seriesSampleLimit"`
	// SampleSeries can be disabled for very large backends; label
	// cardinality and savings are then estimated less precisely.
	SampleSeries *bool `yaml:"sampleSeries"`
	// CheckAge queries the backend for metrics that existed minAge ago (FR-29).
	CheckAge *bool `yaml:"checkAge"`
	// ScrapeInterval is used to estimate samples per day when targets are unknown.
	ScrapeInterval string `yaml:"scrapeInterval"`
	// BytesPerSample estimates storage (default 1.5 bytes compressed).
	BytesPerSample float64 `yaml:"bytesPerSample"`
	// Lookback is the window for the series sample (default 1h).
	Lookback string `yaml:"lookback"`
}

// Source implements source.Source.
type Source struct {
	name     string
	opts     Options
	client   *httpx.Client
	interval time.Duration
	lookback time.Duration
}

// New is the factory.
func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if o.URL == "" {
		return nil, fmt.Errorf("source %s: url is required", spec.Name)
	}
	if o.Flavor == "" {
		o.Flavor = "prometheus"
	}
	if o.SeriesSampleLimit <= 0 {
		o.SeriesSampleLimit = 20000
	}
	if o.MaxConcurrency <= 0 {
		o.MaxConcurrency = 4
	}
	if o.BytesPerSample <= 0 {
		o.BytesPerSample = 1.5
	}
	timeout := 60 * time.Second
	if o.Timeout != "" {
		d, err := time.ParseDuration(o.Timeout)
		if err != nil {
			return nil, fmt.Errorf("source %s: timeout: %w", spec.Name, err)
		}
		timeout = d
	}
	interval := 30 * time.Second
	if o.ScrapeInterval != "" {
		d, err := time.ParseDuration(o.ScrapeInterval)
		if err != nil {
			return nil, fmt.Errorf("source %s: scrapeInterval: %w", spec.Name, err)
		}
		interval = d
	}
	lookback := time.Hour
	if o.Lookback != "" {
		d, err := time.ParseDuration(o.Lookback)
		if err != nil {
			return nil, fmt.Errorf("source %s: lookback: %w", spec.Name, err)
		}
		lookback = d
	}
	c := httpx.New(o.URL, o.Auth, timeout, o.MaxConcurrency)
	if env.HTTP != nil {
		c.HTTP.Transport = env.HTTP.Transport
	}
	return &Source{name: spec.Name, opts: o, client: c, interval: interval, lookback: lookback}, nil
}

func (s *Source) Name() string        { return s.name }
func (s *Source) Type() string        { return "prometheus" }
func (s *Source) Phase() source.Phase { return source.PhaseSnapshot }

type apiResp[T any] struct {
	Status    string   `json:"status"`
	Data      T        `json:"data"`
	ErrorType string   `json:"errorType"`
	Error     string   `json:"error"`
	Warnings  []string `json:"warnings"`
}

type vectorSample struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
}

type queryData struct {
	ResultType string         `json:"resultType"`
	Result     []vectorSample `json:"result"`
}

type metadataEntry struct {
	Type string `json:"type"`
	Help string `json:"help"`
	Unit string `json:"unit"`
}

// Collect builds the inventory.
func (s *Source) Collect(ctx context.Context, req source.Request) (*source.Batch, error) {
	b := &source.Batch{}
	names, err := s.metricNames(ctx, req.Now)
	if err != nil {
		return nil, fmt.Errorf("listing metric names: %w", err)
	}
	counts, err := s.seriesCounts(ctx, req.Now, names)
	if err != nil {
		return nil, fmt.Errorf("counting series: %w", err)
	}
	meta, err := s.metadata(ctx)
	if err != nil {
		b.Warn("%s: metadata unavailable (%v); metric types will be guessed from names", s.name, err)
		meta = map[string]metadataEntry{}
	}
	intervals := s.targetIntervals(ctx)

	var aged map[string]bool
	if s.opts.CheckAge == nil || *s.opts.CheckAge {
		aged, err = s.existedAt(ctx, req.Now.Add(-req.MinAge), names)
		if err != nil {
			b.Warn("%s: could not check metric age (%v); new metrics are judged by first-seen only", s.name, err)
		} else if len(aged) == 0 && len(names) > 0 {
			b.Warn("%s: no metric has data at %s (now - minAge %s), so every metric is judged too new; check the backend's retention or lower minAge",
				s.name, req.Now.Add(-req.MinAge).UTC().Format(time.RFC3339), req.MinAge)
		}
	}

	items := groupFamilies(names, meta)
	sample := s.opts.SampleSeries == nil || *s.opts.SampleSeries

	var mu sync.Mutex
	var wg sync.WaitGroup
	errs := make(chan error, len(items))
	sem := make(chan struct{}, s.opts.MaxConcurrency)
	for i := range items {
		it := &items[i]
		it.Source = s.name
		for _, m := range it.SeriesNames() {
			it.Series += counts[m]
		}
		if aged != nil {
			it.AgeChecked = true
			for _, m := range it.SeriesNames() {
				if aged[m] {
					it.ExistedAtMinAge = true
				}
			}
		}
		if !sample || it.Series == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := s.sampleSeries(ctx, req.Now, it); err != nil {
				errs <- fmt.Errorf("%s: %w", it.Name, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			iv := s.interval
			if d, ok := intervals[mostCommon(it.Sample, "job")]; ok && d > 0 {
				iv = d
			}
			it.ScrapeInterval = iv
			it.SamplesPerDay = int64(float64(it.Series) * (24 * time.Hour).Seconds() / iv.Seconds())
			it.BytesPerDay = int64(float64(it.SamplesPerDay) * s.opts.BytesPerSample)
		}()
	}
	wg.Wait()
	close(errs)
	nErr := 0
	for err := range errs {
		nErr++
		if nErr <= 5 {
			b.Warn("%s: series sample failed: %v", s.name, err)
		}
	}
	if nErr > 5 {
		b.Warn("%s: %d more series sample failures", s.name, nErr-5)
	}
	for i := range items {
		it := &items[i]
		if it.ScrapeInterval == 0 {
			it.ScrapeInterval = s.interval
			it.SamplesPerDay = int64(float64(it.Series) * (24 * time.Hour).Seconds() / s.interval.Seconds())
			it.BytesPerDay = int64(float64(it.SamplesPerDay) * s.opts.BytesPerSample)
		}
		if it.Series > 0 {
			b.Items = append(b.Items, *it)
		}
	}
	return b, nil
}

func (s *Source) metricNames(ctx context.Context, now time.Time) ([]string, error) {
	q := url.Values{}
	q.Set("start", strconv.FormatInt(now.Add(-s.lookback).Unix(), 10))
	q.Set("end", strconv.FormatInt(now.Unix(), 10))
	if s.opts.Match != "" {
		q.Add("match[]", s.opts.Match)
	}
	var r apiResp[[]string]
	if err := s.client.GetJSON(ctx, "/api/v1/label/__name__/values", q, &r); err != nil {
		return nil, err
	}
	if r.Status != "success" {
		return nil, fmt.Errorf("%s: %s", r.ErrorType, r.Error)
	}
	sort.Strings(r.Data)
	return r.Data, nil
}

// seriesCounts returns series per metric name, using the cheapest API the
// flavor offers and falling back to a count query.
func (s *Source) seriesCounts(ctx context.Context, now time.Time, names []string) (map[string]int64, error) {
	switch s.opts.Flavor {
	case "mimir", "cortex":
		if c, err := s.mimirCardinality(ctx, len(names)); err == nil && len(c) > 0 {
			return c, nil
		}
	case "prometheus", "victoriametrics":
		if c, err := s.tsdbStatus(ctx, len(names)); err == nil && len(c) > 0 && len(c) >= len(names)/2 {
			return c, nil
		}
	}
	return s.countQuery(ctx, now, names)
}

func (s *Source) tsdbStatus(ctx context.Context, n int) (map[string]int64, error) {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(max(n, 10)))
	q.Set("topN", strconv.Itoa(max(n, 10))) // VictoriaMetrics
	var r apiResp[struct {
		SeriesCountByMetricName []struct {
			Name  string `json:"name"`
			Value int64  `json:"value"`
		} `json:"seriesCountByMetricName"`
	}]
	if err := s.client.GetJSON(ctx, "/api/v1/status/tsdb", q, &r); err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, e := range r.Data.SeriesCountByMetricName {
		out[e.Name] = e.Value
	}
	return out, nil
}

func (s *Source) mimirCardinality(ctx context.Context, n int) (map[string]int64, error) {
	q := url.Values{}
	q.Set("label_names[]", "__name__")
	q.Set("limit", strconv.Itoa(max(n, 10)))
	var r struct {
		Labels []struct {
			LabelName   string `json:"label_name"`
			Cardinality []struct {
				LabelValue  string `json:"label_value"`
				SeriesCount int64  `json:"series_count"`
			} `json:"cardinality"`
		} `json:"labels"`
	}
	if err := s.client.GetJSON(ctx, "/api/v1/cardinality/label_values", q, &r); err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, l := range r.Labels {
		for _, c := range l.Cardinality {
			out[c.LabelValue] = c.SeriesCount
		}
	}
	return out, nil
}

// countQuery runs count by (__name__) in batches of names.
func (s *Source) countQuery(ctx context.Context, now time.Time, names []string) (map[string]int64, error) {
	out := map[string]int64{}
	const batch = 200
	for i := 0; i < len(names); i += batch {
		chunk := names[i:min(i+batch, len(names))]
		sel := fmt.Sprintf(`{__name__=~"%s"}`, regexAlt(chunk))
		res, err := s.instantQuery(ctx, "count by (__name__) ("+sel+")", now)
		if err != nil {
			return nil, err
		}
		for _, v := range res {
			out[v.Metric["__name__"]] = int64(sampleValue(v))
		}
	}
	return out, nil
}

// existedAt reports which metrics had samples just before t, in batches of
// names. On long-term stores (Thanos, Mimir, Cortex, VictoriaMetrics) a
// query at t, often days back, makes the store fetch chunks from object
// storage and times out on real clusters. Their label-values API with
// match[] and a time range answers from the index and chunk metadata
// instead, so it is tried first; a query is the fallback.
func (s *Source) existedAt(ctx context.Context, t time.Time, names []string) (map[string]bool, error) {
	out := map[string]bool{}
	// 100 names keep the GET URL of the label-values call under 8 KiB,
	// a common proxy limit.
	const batch = 100
	useIndex := s.opts.Flavor != "prometheus"
	for i := 0; i < len(names); i += batch {
		chunk := names[i:min(i+batch, len(names))]
		sel := fmt.Sprintf(`{__name__=~"%s"}`, regexAlt(chunk))
		if useIndex {
			got, err := s.namesInRange(ctx, sel, t.Add(-ageCheckRange), t)
			if err == nil {
				for _, n := range got {
					out[n] = true
				}
				continue
			}
			useIndex = false // not supported here: use queries from now on
		}
		res, err := s.instantQuery(ctx, "group by (__name__) ("+sel+")", t)
		if err != nil {
			return nil, err
		}
		for _, v := range res {
			out[v.Metric["__name__"]] = true
		}
	}
	return out, nil
}

// ageCheckRange is how far before t a sample must exist for the metric to
// count as existing at t. Wide enough for long scrape intervals.
const ageCheckRange = 15 * time.Minute

func (s *Source) namesInRange(ctx context.Context, match string, start, end time.Time) ([]string, error) {
	q := url.Values{}
	q.Set("start", strconv.FormatInt(start.Unix(), 10))
	q.Set("end", strconv.FormatInt(end.Unix(), 10))
	q.Add("match[]", match)
	var r apiResp[[]string]
	if err := s.client.GetJSON(ctx, "/api/v1/label/__name__/values", q, &r); err != nil {
		return nil, err
	}
	if r.Status != "success" {
		return nil, fmt.Errorf("%s: %s", r.ErrorType, r.Error)
	}
	return r.Data, nil
}

func (s *Source) instantQuery(ctx context.Context, q string, t time.Time) ([]vectorSample, error) {
	form := url.Values{}
	form.Set("query", q)
	form.Set("time", strconv.FormatInt(t.Unix(), 10))
	var r apiResp[queryData]
	if err := s.client.PostFormJSON(ctx, "/api/v1/query", form, &r); err != nil {
		return nil, err
	}
	if r.Status != "success" {
		return nil, fmt.Errorf("%s: %s", r.ErrorType, r.Error)
	}
	return r.Data.Result, nil
}

func (s *Source) metadata(ctx context.Context) (map[string]metadataEntry, error) {
	var r apiResp[map[string][]metadataEntry]
	if err := s.client.GetJSON(ctx, "/api/v1/metadata", nil, &r); err != nil {
		return nil, err
	}
	out := map[string]metadataEntry{}
	for name, es := range r.Data {
		if len(es) > 0 {
			out[name] = es[0]
		}
	}
	return out, nil
}

// targetIntervals maps job -> scrape interval from the targets API.
// Missing on Mimir and most remote-write backends; that is fine.
func (s *Source) targetIntervals(ctx context.Context) map[string]time.Duration {
	q := url.Values{}
	q.Set("state", "active")
	var r apiResp[struct {
		ActiveTargets []struct {
			ScrapePool     string            `json:"scrapePool"`
			Labels         map[string]string `json:"labels"`
			ScrapeInterval string            `json:"scrapeInterval"`
		} `json:"activeTargets"`
	}]
	if err := s.client.GetJSON(ctx, "/api/v1/targets", q, &r); err != nil {
		return nil
	}
	out := map[string]time.Duration{}
	for _, t := range r.Data.ActiveTargets {
		d, err := time.ParseDuration(t.ScrapeInterval)
		if err != nil || d <= 0 {
			continue
		}
		job := t.Labels["job"]
		if cur, ok := out[job]; !ok || d < cur {
			out[job] = d
		}
	}
	return out
}

// sampleSeries fetches up to SeriesSampleLimit series of the item.
func (s *Source) sampleSeries(ctx context.Context, now time.Time, it *model.Item) error {
	q := url.Values{}
	for _, m := range it.SeriesNames() {
		q.Add("match[]", fmt.Sprintf(`{__name__=%q}`, m))
	}
	q.Set("start", strconv.FormatInt(now.Add(-s.lookback).Unix(), 10))
	q.Set("end", strconv.FormatInt(now.Unix(), 10))
	q.Set("limit", strconv.Itoa(s.opts.SeriesSampleLimit))
	var r apiResp[[]map[string]string]
	if err := s.client.GetJSON(ctx, "/api/v1/series", q, &r); err != nil {
		return err
	}
	if r.Status != "success" {
		return fmt.Errorf("%s: %s", r.ErrorType, r.Error)
	}
	limit := s.opts.SeriesSampleLimit
	data := r.Data
	if len(data) > limit {
		data = data[:limit]
	}
	it.Sample = make([]model.LabelSet, 0, len(data))
	for _, ls := range data {
		set := model.LabelSet{}
		for k, v := range ls {
			if k == "__name__" {
				continue
			}
			set[k] = v
		}
		it.Sample = append(it.Sample, set)
	}
	it.SampleComplete = int64(len(it.Sample)) >= it.Series && len(r.Data) <= limit
	return nil
}

// groupFamilies groups histogram and summary series into one item.
func groupFamilies(names []string, meta map[string]metadataEntry) []model.Item {
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	used := map[string]bool{}
	var items []model.Item
	for _, n := range names {
		if used[n] {
			continue
		}
		base, isBucket := strings.CutSuffix(n, "_bucket")
		if isBucket && have[base+"_sum"] && have[base+"_count"] {
			items = append(items, familyItem(base, "histogram", []string{base + "_bucket", base + "_count", base + "_sum"}, meta))
			used[base+"_bucket"], used[base+"_sum"], used[base+"_count"] = true, true, true
			continue
		}
	}
	for _, n := range names {
		if used[n] {
			continue
		}
		// Summaries: foo{quantile=...}, foo_sum, foo_count with summary metadata.
		if m, ok := meta[n]; ok && m.Type == "summary" && have[n+"_sum"] && have[n+"_count"] {
			items = append(items, familyItem(n, "summary", []string{n, n + "_count", n + "_sum"}, meta))
			used[n], used[n+"_sum"], used[n+"_count"] = true, true, true
		}
	}
	for _, n := range names {
		if used[n] {
			continue
		}
		it := model.Item{Signal: model.SignalMetric, Name: n, Labels: map[string]*model.LabelInfo{}}
		if m, ok := meta[n]; ok {
			it.Type, it.Help, it.Unit = m.Type, m.Help, m.Unit
		} else if base, ok := strings.CutSuffix(n, "_total"); ok {
			it.Type = "counter"
			if m, ok := meta[base]; ok {
				it.Help, it.Unit = m.Help, m.Unit
			}
		}
		if it.Type == "" {
			it.Type = "unknown"
		}
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items
}

func familyItem(base, typ string, members []string, meta map[string]metadataEntry) model.Item {
	it := model.Item{Signal: model.SignalMetric, Name: base, Family: base, Type: typ, Members: members, Labels: map[string]*model.LabelInfo{}}
	if m, ok := meta[base]; ok {
		it.Help, it.Unit = m.Help, m.Unit
	}
	return it
}

func regexAlt(names []string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = regexpQuote(n)
	}
	return strings.Join(parts, "|")
}

// regexpQuote escapes metric names for a PromQL regex string. Metric
// names only contain [a-zA-Z0-9_:], so only a few escapes are needed.
func regexpQuote(s string) string {
	return strings.NewReplacer(".", `\\.`).Replace(s)
}

func sampleValue(v vectorSample) float64 {
	s, _ := v.Value[1].(string)
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func mostCommon(sample []model.LabelSet, label string) string {
	counts := map[string]int{}
	best, bestN := "", 0
	for _, ls := range sample {
		v := ls[label]
		counts[v]++
		if counts[v] > bestN {
			best, bestN = v, counts[v]
		}
	}
	return best
}
