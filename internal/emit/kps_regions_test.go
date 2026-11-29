package emitters

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

// An Argo CD Application with the chart values embedded in a block scalar
// and Helm directives, like a real GitOps repo.
const argoApp = `apiVersion: argoproj.io/v1alpha1
kind: Application
spec:
  source:
    repoURL: 'REPO'
    chart: kube-prometheus-stack
    targetRevision: 86.1.0
    helm:
      values: |-
        fullnameOverride: "kps"
        kubeApiServer:
          enabled: {{ .Values.api }}
        kubelet:
          enabled: true
          serviceMonitor:
            probesMetricRelabelings: []
        {{- if .Values.etcd }}
        kubeEtcd:
          enabled: true
        {{- end }}
        prometheusOperator:
          {{- toYaml .Values.tolerations | nindent 10 }}
`

const chartDefaults = `kubeApiServer:
  serviceMonitor:
    metricRelabelings:
      # Drop noisy buckets.
      - action: drop
        regex: apiserver_request_duration_seconds_bucket;(0\.15)
        sourceLabels: [__name__, le]
kubelet:
  serviceMonitor:
    probesMetricRelabelings: []
`

func render(t *testing.T, em emit.Emitter, files map[string]string, fs ...*model.Finding) map[string]string {
	t.Helper()
	out, err := em.Render(context.Background(), fs, emit.Options{Dir: "weir", Currency: "USD",
		ReadExisting: func(_ context.Context, p string) ([]byte, bool, error) {
			s, ok := files[p]
			return []byte(s), ok, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range out {
		got[f.Path] = string(f.Content)
	}
	return got
}

func TestKPSValuesAddsRegions(t *testing.T) {
	em := kpsEmitter(t, map[string]any{"valuesFile": "app.yaml", "chartValues": "chart-values.yaml"})
	got := render(t, em, map[string]string{"app.yaml": argoApp, "chart-values.yaml": chartDefaults},
		kpsDrop("WEIR-000001", "apiserver_watch_events_sizes", model.Origin{Job: "apiserver"}),
		kpsDrop("WEIR-000002", "prober_probe_duration_seconds", model.Origin{Job: "kubelet", MetricsPath: "/metrics/probes"}),
		kpsDrop("WEIR-000003", "etcd_x", model.Origin{Job: "kube-etcd"}),
	)["app.yaml"]
	for _, want := range []string{
		// New list under an existing key, with the chart default kept first.
		"        kubeApiServer:\n          enabled: {{ .Values.api }}\n          serviceMonitor:\n            metricRelabelings:\n" +
			"              # chart default for this list, kept by Weir (a list set in values replaces the chart's)\n" +
			"              - action: drop\n                regex: apiserver_request_duration_seconds_bucket;(0\\.15)\n",
		"              # weir:begin kubeApiServer.serviceMonitor.metricRelabelings\n              # WEIR-000001",
		// An existing inline empty list becomes a block list.
		"            probesMetricRelabelings:\n              # weir:begin kubelet.serviceMonitor.probesMetricRelabelings\n              # WEIR-000002",
		// Inside a template conditional, before its {{- end }}.
		"          enabled: true\n          serviceMonitor:\n            metricRelabelings:\n              # weir:begin kubeEtcd.serviceMonitor.metricRelabelings\n              # WEIR-000003",
		"              # weir:end\n        {{- end }}\n        prometheusOperator:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing:\n%s\n--- in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "probesMetricRelabelings: []") {
		t.Errorf("inline [] kept:\n%s", got)
	}

	// The next run finds the regions and changes only their bodies.
	again := render(t, em, map[string]string{"app.yaml": got, "chart-values.yaml": chartDefaults},
		kpsDrop("WEIR-000001", "apiserver_watch_events_sizes", model.Origin{Job: "apiserver"}))["app.yaml"]
	if strings.Count(again, "# weir:begin kubeApiServer.serviceMonitor.metricRelabelings") != 1 ||
		strings.Count(again, "regex: apiserver_request_duration_seconds_bucket") != 1 {
		t.Errorf("second run duplicated regions or defaults:\n%s", again)
	}
	if !strings.Contains(again, "# weir:begin kubeEtcd.serviceMonitor.metricRelabelings\n              # no metrics dropped by Weir") {
		t.Errorf("emptied region:\n%s", again)
	}
}

func TestKPSValuesAppendsToExistingList(t *testing.T) {
	file := "kubeApiServer:\n  serviceMonitor:\n    metricRelabelings:\n    - action: drop\n      regex: mine\n      sourceLabels: [__name__]\nprometheus: {}\n"
	em := kpsEmitter(t, map[string]any{"valuesFile": "values.yaml"})
	got := render(t, em, map[string]string{"values.yaml": file},
		kpsDrop("WEIR-000004", "apiserver_x", model.Origin{Job: "apiserver"}))["values.yaml"]
	want := "    - action: drop\n      regex: mine\n      sourceLabels: [__name__]\n    # weir:begin kubeApiServer.serviceMonitor.metricRelabelings\n    # WEIR-000004"
	if !strings.Contains(got, want) || !strings.HasSuffix(got, "    # weir:end\nprometheus: {}\n") {
		t.Errorf("got:\n%s", got)
	}
}

func TestKPSValuesNeedsChartToCreateList(t *testing.T) {
	em := kpsEmitter(t, map[string]any{"valuesFile": "values.yaml"})
	_, err := em.Render(context.Background(), []*model.Finding{kpsDrop("WEIR-5", "apiserver_x", model.Origin{Job: "apiserver"})},
		emit.Options{Dir: "weir", ReadExisting: func(context.Context, string) ([]byte, bool, error) {
			return []byte("kubeApiServer:\n  enabled: true\n"), true, nil
		}})
	if err == nil || !strings.Contains(err.Error(), "output.options.chart") {
		t.Fatalf("want an error asking for the chart, got %v", err)
	}
}

func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return b.Bytes()
}

func TestFetchChartWithSubchart(t *testing.T) {
	sub := tgz(t, map[string]string{"kube-state-metrics/values.yaml": "prometheus:\n  monitor:\n    metricRelabelings:\n      - action: drop\n        regex: ksm_default\n"})
	chart := tgz(t, map[string]string{
		"kube-prometheus-stack/values.yaml":                     chartDefaults,
		"kube-prometheus-stack/charts/kube-state-metrics-6.tgz": string(sub),
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.yaml":
			_, _ = w.Write([]byte("entries:\n  kube-prometheus-stack:\n    - version: 86.1.0\n      urls: [charts/kps-86.1.0.tgz]\n"))
		case "/charts/kps-86.1.0.tgz":
			_, _ = w.Write(chart)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	em := kpsEmitter(t, map[string]any{"valuesFile": "app.yaml"})
	got := render(t, em, map[string]string{"app.yaml": strings.Replace(argoApp, "REPO", srv.URL, 1)},
		kpsDrop("WEIR-000006", "apiserver_x", model.Origin{Job: "apiserver"}),
		kpsDrop("WEIR-000007", "kube_x", model.Origin{Job: "kube-state-metrics"}),
	)["app.yaml"]
	for _, want := range []string{
		"# kube-prometheus-stack 86.1.0 default for this list",
		"regex: apiserver_request_duration_seconds_bucket;(0\\.15)",
		"regex: ksm_default",
		"# weir:begin kube-state-metrics.prometheus.monitor.metricRelabelings",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
