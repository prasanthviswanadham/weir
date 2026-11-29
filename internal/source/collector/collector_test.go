package collector

import "testing"

// Shape of `kubectl get opentelemetrycollectors -A -o yaml`: a List holding
// one CR with config as a map and one with config as a string.
func TestParseKubectlList(t *testing.T) {
	data := []byte(`apiVersion: v1
kind: List
items:
  - apiVersion: opentelemetry.io/v1beta1
    kind: OpenTelemetryCollector
    metadata: { name: otel, namespace: monitoring }
    spec:
      mode: daemonset
      config:
        receivers: { otlp: { protocols: { grpc: {} } } }
        exporters: { debug: {} }
        service:
          pipelines:
            metrics: { receivers: [otlp], exporters: [debug] }
  - apiVersion: opentelemetry.io/v1beta1
    kind: OpenTelemetryCollector
    metadata: { name: gateway, namespace: monitoring }
    spec:
      config: |
        receivers: { otlp: { protocols: { grpc: {} } } }
        exporters: { debug: {} }
        service:
          pipelines:
            metrics: { receivers: [otlp], exporters: [debug] }
`)
	cfgs, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgs) != 2 {
		t.Fatalf("got %d configs, want 2", len(cfgs))
	}
}
