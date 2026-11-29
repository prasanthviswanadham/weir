#!/usr/bin/env bash
# End-to-end smoke test with real software (needs Docker):
#  1. a real Prometheus with the query log on, plus a dashboard, alerts and ad-hoc queries;
#  2. `weir plan` renders OpenTelemetry Collector rules;
#  3. a real otelcol-contrib validates them, then scrapes Prometheus through them;
#  4. dropped metrics must be gone, aggregated labels removed, used metrics kept.
set -euo pipefail
PROM_IMAGE=${PROM_IMAGE:-prom/prometheus:v2.53.0}
OTEL_IMAGE=${OTEL_IMAGE:-otel/opentelemetry-collector-contrib:0.165.0}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=$(mktemp -d)
NET=weir-e2e-$$
cleanup() {
  if [ -n "${KEEP:-}" ]; then
    docker logs "$NET-prom" > "$WORK/prometheus.log" 2>&1 || true
    docker logs "$NET-otel" > "$WORK/collector.log" 2>&1 || true
  fi
  docker rm -f "$NET-prom" "$NET-otel" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  if [ -n "${KEEP:-}" ]; then echo "kept $WORK"; else rm -rf "$WORK"; fi
}
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

(cd "$ROOT" && CGO_ENABLED=0 go build -o "$WORK/weir" ./cmd/weir)
cp -r "$ROOT/test/e2e/fixture/." "$WORK/"
mkdir -p "$WORK/prom" && chmod 777 "$WORK/prom"
docker network create "$NET" >/dev/null
docker run -d --name "$NET-prom" --network "$NET" -p 19091:9090 \
  -v "$WORK/prometheus.yml:/etc/prometheus/prometheus.yml:ro" "$PROM_IMAGE" >/dev/null
for _ in $(seq 30); do curl -sf localhost:19091/-/ready >/dev/null && break; sleep 1; done
sleep 10
for q in 'sum by (handler) (rate(prometheus_http_requests_total[1m]))' \
         'histogram_quantile(0.9, sum by (le) (rate(prometheus_http_request_duration_seconds_bucket[1m])))'; do
  curl -sf -G localhost:19091/api/v1/query --data-urlencode "query=$q" >/dev/null
done
# Hit several API handlers so the request histogram has more than one
# handler value, then wait for a scrape to record them.
for path in api/v1/labels api/v1/status/buildinfo api/v1/targets api/v1/metadata; do
  curl -sf "localhost:19091/$path" >/dev/null
done
sleep 8
docker cp "$NET-prom:/prometheus/query.log" "$WORK/query.log"

(cd "$WORK" && ./weir plan --write out > plan.txt) || { cat "$WORK/plan.txt"; fail "weir plan"; }
RULES="$WORK/out/weir/otelcol-processors.yaml"
grep -q 'aggregate_on_attributes' "$RULES" || { grep -E 'remove|report-only' "$WORK/plan.txt" | head; fail "expected an aggregation rule"; }

docker run --rm -v "$WORK/validate.yaml:/etc/base.yaml:ro" -v "$RULES:/etc/weir.yaml:ro" "$OTEL_IMAGE" \
  validate --config=file:/etc/base.yaml --config=file:/etc/weir.yaml || fail "collector rejected the generated config"

sed "s/PROM_HOST/$NET-prom/" "$WORK/live.yaml" > "$WORK/live-run.yaml"
docker run -d --name "$NET-otel" --network "$NET" -p 18890:8889 \
  -v "$WORK/live-run.yaml:/etc/live.yaml:ro" -v "$RULES:/etc/weir.yaml:ro" "$OTEL_IMAGE" \
  --config=file:/etc/live.yaml --config=file:/etc/weir.yaml >/dev/null
sleep 20
curl -sf localhost:18890/metrics > "$WORK/out.txt" || fail "collector exporter not reachable"

for m in prometheus_http_response_size_bytes prometheus_engine_query_duration_seconds; do
  ! grep -q "^$m" "$WORK/out.txt" || fail "$m should have been dropped"
done
! grep '^prometheus_http_request_duration_seconds_bucket' "$WORK/out.txt" | grep -q 'handler=' || fail "handler should be aggregated away"
grep -q '^prometheus_http_requests_total' "$WORK/out.txt" || fail "used metric prometheus_http_requests_total missing"
echo "PASS: generated rules validated and applied by $OTEL_IMAGE"
