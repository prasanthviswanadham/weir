package config

import (
	"strings"
	"testing"
	"time"
)

func TestParseDefaults(t *testing.T) {
	c, err := Parse([]byte("sources: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Window.D() != 30*24*time.Hour || c.MinAge.D() != 14*24*time.Hour {
		t.Fatalf("window/minAge defaults wrong: %v %v", c.Window.D(), c.MinAge.D())
	}
	if c.Mode != ModeReport || c.Output.Emitter != "otelcol" || c.Limits.MaxSeriesPercentPerPR != 20 {
		t.Fatalf("defaults wrong: %+v", c)
	}
}

func TestParseFull(t *testing.T) {
	doc := `
version: 1
mode: plan
window: 45d
minAge: 2w
sources:
  - type: prometheus
    url: http://prom:9090
    auth: { tokenEnv: PROM_TOKEN }
    required: true
  - type: grafana
    name: grafana-main
    url: http://grafana
pricing: { currency: EUR, perSeriesMonth: 0.002 }
protected:
  - name: "up|scrape_.*"
  - namespace: payments
limits: { maxSeriesPercentPerPR: 5 }
output:
  emitter: otelcol
  repo: { provider: github, name: org/repo, auth: { tokenEnv: GIT_TOKEN } }
`
	c, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if c.Window.D() != 45*24*time.Hour || c.MinAge.D() != 14*24*time.Hour {
		t.Fatalf("durations: %v %v", c.Window.D(), c.MinAge.D())
	}
	if len(c.Sources) != 2 || c.Sources[0].Name != "prometheus" || !c.Sources[0].Required || c.Sources[1].Name != "grafana-main" {
		t.Fatalf("sources: %+v", c.Sources)
	}
	var opts struct {
		URL  string `yaml:"url"`
		Auth struct {
			TokenEnv string `yaml:"tokenEnv"`
		} `yaml:"auth"`
	}
	if err := c.Sources[0].Decode(&opts); err != nil {
		t.Fatal(err)
	}
	if opts.URL != "http://prom:9090" || opts.Auth.TokenEnv != "PROM_TOKEN" {
		t.Fatalf("decoded opts: %+v", opts)
	}
}

func TestRejectInlineSecret(t *testing.T) {
	doc := `
sources:
  - type: grafana
    url: http://g
    auth: { token: abc123 }
`
	_, err := Parse([]byte(doc))
	if err == nil || !strings.Contains(err.Error(), "inline secret") {
		t.Fatalf("expected inline secret error, got %v", err)
	}
}

func TestValidateErrors(t *testing.T) {
	doc := `
mode: propose
window: 2h
protected:
  - {}
limits: { maxSeriesPercentPerPR: 150 }
`
	_, err := Parse([]byte(doc))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"window", "protected[0]", "maxSeriesPercentPerPR", "output.repo"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestUnknownField(t *testing.T) {
	if _, err := Parse([]byte("windw: 30d\n")); err == nil {
		t.Fatal("expected unknown field error")
	}
}

func TestParseDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"30d":   30 * 24 * time.Hour,
		"2w":    14 * 24 * time.Hour,
		"1d12h": 36 * time.Hour,
		"90m":   90 * time.Minute,
	}
	for in, want := range cases {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseDuration("abc"); err == nil {
		t.Error("expected error")
	}
}

func TestProposeSchedule(t *testing.T) {
	p, err := ParseProposeSchedule("Mon 06:00")
	if err != nil || !p.Weekly || p.Weekday != time.Monday || p.Hour != 6 {
		t.Fatalf("parse: %+v %v", p, err)
	}
	loc := time.UTC
	// Wednesday 2026-11-25 10:00; last slot was Mon 2026-11-23 06:00.
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, loc)
	if !p.Due(now, time.Date(2026, 11, 20, 0, 0, 0, 0, loc), loc) {
		t.Error("should be due: last run before the slot")
	}
	if p.Due(now, time.Date(2026, 11, 23, 7, 0, 0, 0, loc), loc) {
		t.Error("should not be due: already ran after the slot")
	}
	iv, err := ParseProposeSchedule("7d")
	if err != nil || iv.Weekly || iv.Interval != 7*24*time.Hour {
		t.Fatalf("interval: %+v %v", iv, err)
	}
}

func TestRoutesValidation(t *testing.T) {
	_, err := Parse([]byte("output:\n  routes:\n    - emitter: otelcol\n      match: { job: \"(\" }\n    - match: { job: x }\n"))
	if err == nil || !strings.Contains(err.Error(), "invalid regex") || !strings.Contains(err.Error(), "emitter is required") {
		t.Fatalf("err = %v", err)
	}
	c, err := Parse([]byte("output:\n  emitter: kps-values\n  options: { a: 1, b: 1 }\n  routes:\n    - { emitter: otelcol, match: { job: x }, options: { b: 2 } }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if e := c.Output.Emitters(); len(e) != 2 || e[0] != "kps-values" || e[1] != "otelcol" {
		t.Errorf("emitters = %v", e)
	}
	if o := c.Output.EmitterOptions("otelcol"); o["a"] != 1 || o["b"] != 2 {
		t.Errorf("options = %v", o)
	}
}
