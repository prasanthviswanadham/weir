// Package selfmetrics pushes Weir's own metrics (FR-46) at the end of a
// run: waste found, savings proposed and realised, guardrail blocks,
// source errors and task freshness. Weir is short-lived, so it pushes to a
// Pushgateway or an OTLP/HTTP endpoint instead of being scraped.
package selfmetrics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prasanthviswanadham/weir/internal/config"
)

// Metric is one gauge sample.
type Metric struct {
	Name   string
	Help   string
	Labels map[string]string
	Value  float64
}

// Push sends metrics to every configured target.
func Push(ctx context.Context, cfg config.SelfMetrics, ms []Metric, now time.Time) error {
	var errs []string
	if cfg.PushgatewayURL != "" {
		if err := pushgateway(ctx, cfg.PushgatewayURL, cfg.Job, ms); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if cfg.OTLPEndpoint != "" {
		if err := otlp(ctx, cfg.OTLPEndpoint, ms, now); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("pushing self-metrics: %s", strings.Join(errs, "; "))
	}
	return nil
}

// Text renders the Prometheus text exposition format.
func Text(ms []Metric) string {
	var b strings.Builder
	byName := map[string][]Metric{}
	var names []string
	for _, m := range ms {
		if _, ok := byName[m.Name]; !ok {
			names = append(names, m.Name)
		}
		byName[m.Name] = append(byName[m.Name], m)
	}
	sort.Strings(names)
	for _, n := range names {
		group := byName[n]
		if group[0].Help != "" {
			fmt.Fprintf(&b, "# HELP %s %s\n", n, group[0].Help)
		}
		fmt.Fprintf(&b, "# TYPE %s gauge\n", n)
		for _, m := range group {
			b.WriteString(n)
			if len(m.Labels) > 0 {
				keys := make([]string, 0, len(m.Labels))
				for k := range m.Labels {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				parts := make([]string, len(keys))
				for i, k := range keys {
					parts[i] = fmt.Sprintf("%s=%s", k, strconv.Quote(m.Labels[k]))
				}
				b.WriteString("{" + strings.Join(parts, ",") + "}")
			}
			fmt.Fprintf(&b, " %s\n", strconv.FormatFloat(m.Value, 'g', -1, 64))
		}
	}
	return b.String()
}

func pushgateway(ctx context.Context, base, job string, ms []Metric) error {
	u := strings.TrimRight(base, "/") + "/metrics/job/" + url.PathEscape(job)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, strings.NewReader(Text(ms)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; version=0.0.4")
	return send(req)
}

func otlp(ctx context.Context, endpoint string, ms []Metric, now time.Time) error {
	type kv struct {
		Key   string         `json:"key"`
		Value map[string]any `json:"value"`
	}
	attrs := func(m map[string]string) []kv {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]kv, 0, len(keys))
		for _, k := range keys {
			out = append(out, kv{Key: k, Value: map[string]any{"stringValue": m[k]}})
		}
		return out
	}
	byName := map[string][]map[string]any{}
	help := map[string]string{}
	var names []string
	for _, m := range ms {
		if _, ok := byName[m.Name]; !ok {
			names = append(names, m.Name)
		}
		help[m.Name] = m.Help
		byName[m.Name] = append(byName[m.Name], map[string]any{
			"asDouble":     m.Value,
			"timeUnixNano": strconv.FormatInt(now.UnixNano(), 10),
			"attributes":   attrs(m.Labels),
		})
	}
	sort.Strings(names)
	var metrics []map[string]any
	for _, n := range names {
		metrics = append(metrics, map[string]any{"name": n, "description": help[n], "gauge": map[string]any{"dataPoints": byName[n]}})
	}
	doc := map[string]any{"resourceMetrics": []any{map[string]any{
		"resource":     map[string]any{"attributes": attrs(map[string]string{"service.name": "weir"})},
		"scopeMetrics": []any{map[string]any{"scope": map[string]any{"name": "weir"}, "metrics": metrics}},
	}}}
	body, _ := json.Marshal(doc)
	u := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(u, "/v1/metrics") {
		u += "/v1/metrics"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return send(req)
}

func send(req *http.Request) error {
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s: HTTP %d", req.URL.Host, resp.StatusCode)
	}
	return nil
}
