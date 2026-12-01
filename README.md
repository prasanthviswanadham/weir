# Weir

Weir finds telemetry nobody uses and opens a reviewed pull request that stops
collecting it. It reads how metrics are used across dashboards, alerts, rules,
SLOs and ad-hoc queries. It ranks waste by money saved, checks that every proposed
rule leaves every query's result unchanged, and writes OpenTelemetry Collector or
Prometheus config. It never changes anything on its own.

- **Vendor-neutral, Apache-2.0, no paid tier.**
- **Read-only** on backends and the Kubernetes API.
- **Every change goes through Git review.** Weir proposes; people merge.

> Status: pre-release (v0.1 in progress, metrics only). Logs come in v0.2, traces and
> OpAMP delivery in v0.3. See [docs/plan.md](docs/plan.md).

## How it works

```
1. LOOK     inventory (Prometheus, Mimir, Thanos, VictoriaMetrics, Cortex)
            + usage (Grafana, Perses, rules, PrometheusRule, SLOs, query log, manual)
2. FIND     used / partly used (some labels unused) / unused
3. PRICE    series × your price, ranked by monthly saving
4. CHECK    guardrails: alerts, recording rules and SLOs are untouchable; protected list;
            too-new items; every known query must return the same result; size cap per PR
5. PROPOSE  rules with evidence in managed files → one pull request, updated weekly
6. MEASURE  after merge, comment the real drop on the PR; `weir revert` undoes it
```

## Quick start

```bash
go install github.com/prasanthviswanadham/weir/cmd/weir@latest
cp examples/weir.yaml weir.yaml   # edit sources, pricing and output
weir config validate
weir inventory                    # what exists and who uses it
weir analyze                      # waste, ranked by saving (no changes)
weir explain WEIR-7f3a1c          # full evidence for one finding
weir plan                         # dry run: rule diff and predicted drop
weir ui                           # the same, on a local web page
weir init                         # write no-op managed files to wire in once
weir propose                      # open or update the pull request
```

In production, run `weir run` hourly as a Kubernetes CronJob
([Helm chart](deploy/helm/weir)) or on a CI schedule ([GitHub Action](action.yml),
[GitLab template](templates/weir.gitlab-ci.yml)). See
[docs/deployment-plan.md](docs/deployment-plan.md).

### Web page

`weir ui` runs the analysis and serves it at http://127.0.0.1:8090:

- **Findings**: every recommended change, with its cost, saving, risk and scrape job. Open one to see
  its evidence (dashboards, alerts and queries that use it, label cardinality), and the exact lines
  it needs in your config repo. That works for deferred and high-risk findings too, not only for
  the ones in this change.
- **Changes**: the diff this run would propose, per file, and a `weir.patch` to `git apply`.
- **Needs attention**: what stops the rest. Queries that would change (grouped by dashboard or rule,
  with the saving they hold back), findings Weir can only report, and protected metrics.
- **All metrics**: usage of every metric.

Refresh re-reads `weir.yaml` and runs again. The page is read-only: it never writes files or opens
pull requests. It has no login, so keep the default loopback address (`--addr`). In a GitHub
Codespace, 127.0.0.1 is the codespace, not your laptop: open the forwarded URL that `weir ui` prints
(`https://<codespace>-8090.app.github.dev/`) or the port in the Ports tab, and keep its visibility
private.

## What a proposal looks like

```yaml
# weir/otelcol-processors.yaml (managed by Weir)
processors:
  filter/weir:
    error_mode: ignore
    metrics:
      metric:
        # WEIR-4fed30 drop metric · 0 refs (412 dashboards, 88 alerts, 30d query log) · 1.2M → 0 series · ~$2,400/mo
        - 'name == "grpc_server_handled_latency_seconds" or name == "grpc.server.handled.latency"'
  transform/weir:
    error_mode: ignore
    metric_statements:
      - context: metric
        statements:
          # WEIR-0d3f28 remove user_agent · 14 refs (...) · 400k → 30k series · ~$740/mo
          # keeps: job, namespace, pod, route, status_code
          - 'aggregate_on_attributes("sum", ["job", "namespace", "pod", "route", "status_code"]) where name == "http_server_request_duration_seconds" or name == "http.server.request.duration"'
```

You wire `filter/weir` and `transform/weir` into your metrics pipelines once. After
that Weir only rewrites this file, through pull requests.

## Safety model

| Guardrail | Behaviour |
|---|---|
| Alerts, recording rules, SLOs | Anything they reference is never touched |
| Protected list | By name, namespace, team or label regex |
| Too new | Items first seen less than `minAge` (14d) ago are not judged |
| Query invariance | A rule is blocked if any known query would return a different result (for example `count()` or `avg()` over the label) |
| Size cap | At most `maxSeriesPercentPerPR` (20%) of series per PR |
| Fail closed | If a required source fails, the open PR is left unchanged |
| Privacy | Reports and PRs never contain label values |
| Reviewer says no | Closing a PR snoozes its findings; `weir revert` snoozes them too |

## Outputs

| Emitter | Writes | Actions |
|---|---|---|
| `otelcol` | `filter` + `transform` processor config | drop metrics; aggregate away per-process labels |
| `promrelabel` | `metric_relabel_configs` (managed file or `# weir:begin`/`# weir:end` markers) | drop metrics |
| `servicemonitor` | kustomize Component patching ServiceMonitor / PodMonitor `metricRelabelings` | drop metrics |
| `kps-values` | kube-prometheus-stack Helm values: named `# weir:begin <values path>` regions inside each component's `metricRelabelings` list | drop metrics |

### Metrics that arrive by more than one path

When Prometheus scrapes some metrics and an OpenTelemetry Collector pushes others,
a rule in the wrong place never applies. `output.routes` sends each metric to an
emitter by the labels of its series; the first match wins and `output.emitter`
takes the rest:

```yaml
output:
  emitter: kps-values                 # kube-prometheus-stack ServiceMonitors
  options:
    valuesFile: deploy/kube-prometheus-stack/values.yaml
    fullname: kps                     # for the <fullname>-prometheus, -operator, ... jobs
    jobs: { loki: loki.monitoring.serviceMonitor.metricRelabelings }   # extra jobs
  routes:
    - emitter: otelcol                # metrics pushed by the collector
      match: { job: "otel/.*" }
```

A metric whose series split across routes stays report-only. `kps-values` puts a
metric scraped by several jobs (for example `rest_client_*` from the kubelet and the
apiserver) into each job's list.

`kps-values` needs no setup in the repo. Its first proposal adds each list it needs
(and any missing parent keys) with a `# weir:begin <values path>` / `# weir:end`
region, and later runs rewrite only those regions. Helm replaces lists instead of
merging them, so when Weir creates a list it copies the chart's default entries into
it first. It reads the chart from the Argo CD Application in the values file
(`repoURL`, `chart`, `targetRevision`), or from `options.chart: {repo, name, version}`
or `options.chartValues`. It works on Helm-templated files: it edits lines by
indentation and leaves everything outside its regions unchanged.

Removing labels that identify an instance (`pod`, `instance`) needs aggregation
across instances at a gateway. Weir reports these findings with their saving, but
does not propose them yet. See [docs/plan.md §6.4](docs/plan.md).

## Exit codes

| Code | Meaning |
|---|---|
| 0 | OK |
| 1 | Error |
| 2 | Invalid config or usage |
| 3 | `weir check`: new waste over budget |
| 4 | A required source failed; results incomplete, nothing proposed |

## Development

```bash
make all        # vet, test, build
make e2e        # real Prometheus + otelcol-contrib in Docker
make chart-lint
```

Contributions are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md) and
[docs/plugins.md](docs/plugins.md) for adding sources.

## License

Apache-2.0
