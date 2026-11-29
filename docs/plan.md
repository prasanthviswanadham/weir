# Weir: project plan and architecture

Status: draft v1 · Date: 2026-11-27 · Working name "Weir" (name check pending)
Related: [Telemetry diet functional requirements](./requirements.md) · [Deployment plan](./deployment-plan.md)

> **Weir finds telemetry nobody uses and opens a reviewed pull request that stops collecting it.**
> It reads usage across dashboards, alerts, rules, SLOs and queries. It ranks waste by money saved,
> checks that every proposed rule keeps all queries returning the same results, and writes OpenTelemetry
> Collector or Prometheus config. It never applies changes itself.

---

## 1. Goals, non-goals, principles

**Goals (MVP = v0.1, metrics)**
- Build a usage inventory for every metric and label: who uses it, how often, and what it costs.
- Recommend the gentlest change that saves money: drop, aggregate labels away, or downsample.
- Never break a dashboard, alert or SLO. Guardrails are on by default and can't be silently skipped.
- Deliver through Git: a dry-run diff, a PR with evidence, measured savings after merge, a one-command revert.

**Non-goals (all releases):** running a pipeline, proxy or backend; auto-applying changes; ML or LLM-based decisions; billing integration. Paid SaaS sources are left to community plug-ins.

**Principles**
- Vendor-neutral, Apache-2.0, no paid tier.
- Read-only on infrastructure and outbound-only on the network.
- Every decision can be explained from evidence.
- Fail closed: missing usage data never makes something look "unused".
- Never block on upstream. Work with released components and contribute fixes in parallel.

## 2. Positioning

| Layer | Existing | Gap Weir fills |
|---|---|---|
| Enforcement | OTel Collector processors, Prometheus relabel, vmagent | Applies rules well but doesn't decide what to drop |
| Policy format | OTel Telemetry Policy (emerging) | Nothing generates policies from evidence |
| Usage analysis (OSS) | mimirtool analyze (AGPL), perses/metrics-usage, prom-analytics-proxy | Reports usage but writes no rules, safety checks, savings estimates or PRs |
| End to end (paid) | Grafana Adaptive Metrics, Chronosphere, Datadog MwL | Each works only inside its own backend, and you pay for it |

**Weir is the open recommender between your usage data and your collector.** The Collector stays in charge of enforcement and your team stays in charge of approval. metrics-usage and prom-analytics-proxy become Weir *sources*; the Collector and Telemetry Policy are Weir's *outputs*.

## 3. Key decisions

| # | Decision | Rationale |
|---|---|---|
| K1 | **Go** | Reuses the real PromQL parser, prometheus-operator types, `otlptranslator`, GitHub and GitLab clients, and pdata/OTTL tooling |
| K2 | **Apache-2.0, DCO, CNCF code of conduct** | Usual for the ecosystem. **No code copied from mimirtool (AGPL)** |
| K3 | **Compiled-in plug-ins plus an `exec` source** | One Go interface per extension point. `exec` runs any program that outputs JSON, so contributors can use any language without an RPC plug-in framework |
| K4 | **Stable finding IDs** (versioned hash) | FR-26 rule comments, FR-41 PR updates, FR-38 verification and the FR-48 ratchet all depend on them |
| K5 | **Managed files** | Weir edits only files it owns (`weir/…`), wired in once with `weir init`. It never rewrites user YAML |
| K6 | **One entry point, `weir run`**, with internal scheduling | A single CronJob and a single state store, with no lock contention |
| K7 | **Pluggable state**: SQLite on a PVC, or a git branch | CronJob and CI both work. State holds aggregates only, never label values |
| K8 | **Emitter interface** for every output format | Telemetry Policy becomes one more emitter, so its stability never blocks a release |
| K9 | **Our own query-log reader**, plus adapters | prom-analytics-proxy and metrics-usage are optional sources, not dependencies |
| K10 | **Cross-instance aggregation in OTel is gated** behind a prototype | Not proven correct with existing processors (see §6.4) |

## 4. Architecture

### 4.1 System context

```mermaid
flowchart LR
  subgraph DataPath["Data path (Weir is never here)"]
    Apps["Apps / SDKs / exporters"] --> Agent["Agent collectors<br/>(DaemonSet)"]
    Agent --> Gateway["Gateway collectors<br/>(Deployment)"]
    Gateway --> Backend[("Prometheus / Mimir /<br/>Thanos / VictoriaMetrics")]
    Backend --> Grafana["Grafana / Perses"]
  end

  subgraph Control["Control loop"]
    Weir["Weir<br/>(CronJob / CI / CLI)"]
    Repo[("Config repo<br/>collector + Prometheus config")]
    GitOps["Argo CD / Flux / CD"]
    Humans(["SRE reviewers"])
  end

  Backend -- "series, cardinality,<br/>query log (read-only)" --> Weir
  Grafana -- "dashboards, alerts<br/>(read-only)" --> Weir
  K8s[("K8s API<br/>PrometheusRule, ServiceMonitor,<br/>Sloth, Pyrra")] -- "read-only" --> Weir
  Repo -- "collector config<br/>(discovery)" --> Weir
  Weir -- "pull request:<br/>rules + evidence + savings" --> Repo
  Humans -- "review / merge" --> Repo
  Repo --> GitOps --> Agent
  GitOps --> Gateway
  Weir -. "self-metrics (OTLP)" .-> Gateway
```

### 4.2 Component architecture

```mermaid
flowchart TB
  subgraph Sources["Sources (plug-ins)"]
    S1["prometheus-compatible<br/>inventory"]
    S2["grafana / perses<br/>dashboards"]
    S3["rule files, PrometheusRule,<br/>Grafana alerts"]
    S4["SLOs: Sloth, Pyrra, OpenSLO"]
    S5["query log: Loki, ES,<br/>agent, analytics proxy"]
    S6["manual refs, exec"]
    S7["collector config<br/>(from repo)"]
  end

  Sources --> Norm["Normalizer<br/>PromQL usage extraction,<br/>template variables,<br/>name/attribute mapping"]
  Norm --> Inv[("Inventory + Usage graph")]
  State[("State store<br/>window, first-seen, PRs")] <--> Inv

  Inv --> Analyze["Analyzer<br/>classify, score, cost,<br/>rank, owners, evidence"]
  Analyze --> Rec["Recommender<br/>gentlest action per item"]
  Rec --> Guard["Guardrails<br/>protected, too-new,<br/>invariance, size cap"]
  Guard --> Emit["Emitters<br/>otelcol, prom relabel,<br/>ServiceMonitor patch"]
  Guard --> Report["Reports<br/>table, markdown, json"]
  Emit --> Deliver["Delivery<br/>dry-run, PR upsert,<br/>verify, revert, ratchet"]
  Report --> Deliver
  Deliver --> Git[("GitHub / GitLab")]
  Analyze --> Metrics["Self-metrics<br/>(OTLP / Pushgateway)"]
```

### 4.3 Run lifecycle (`weir run`, hourly)

```mermaid
sequenceDiagram
  autonumber
  participant Cron as CronJob
  participant W as weir run
  participant St as State store
  participant Src as Sources
  participant G as Git provider

  Cron->>W: start
  W->>St: lock and load (due tasks)
  alt collect due (1h)
    W->>Src: incremental query-log / proxy usage, series counts
    W->>St: merge daily aggregates, update first-seen
  end
  alt snapshot due (24h)
    W->>Src: dashboards, rules, SLOs, CRDs, collector config
  end
  alt propose due (weekly)
    W->>W: analyze → recommend → guard → emit
    alt any required source failed
      W-->>W: fail closed (no PR change), report "incomplete"
    else
      W->>G: upsert branch weir/proposal + PR (by finding IDs)
    end
  end
  alt verify due (24h)
    W->>G: find merged Weir PRs
    W->>Src: before/after series, collector self-telemetry
    W->>G: comment realised savings
  end
  W->>St: save, unlock
  W-->>Cron: push self-metrics, exit code
```

### 4.4 Data model (`pkg/model`)

```go
type Item struct {
    Signal        Signal            // metric | log_stream | span_attr (v0.2+)
    Name          string            // backend name, e.g. http_server_request_duration_seconds_bucket
    CollectorName string            // name inside collector, e.g. http.server.request.duration (§6.2)
    Labels        map[string]Label  // name -> cardinality, location (datapoint | resource), redundant?
    Series        int64
    SamplesPerDay int64
    BytesPerDay   int64
    FirstSeen     time.Time
    Owner         Owner             // team / namespace / service (FR-47)
}

type Reference struct {
    Source         SourceRef  // kind (dashboard|alert|recording|slo|adhoc|manual), id, url
    Item           string
    MatcherLabels  []string
    GroupingLabels []string
    UsesAllLabels  bool       // raw selector reaches output, `without`, unknown
    AggPath        []AggStep  // e.g. rate → sum by(le) → histogram_quantile (for invariance)
    LastSeen       time.Time
    Executions     int64      // over window
    Users          int        // unique users, 0 = unknown
    Protected      bool       // alert, recording rule, SLO (FR-27)
}

type Finding struct {
    ID          string        // "WEIR-" + versioned hash(signal, item, action, labels)
    Item        string
    Class       Class         // used | partly_used | unused | too_new | protected
    Score       float64       // FR-12
    MonthlyCost Money
    Action      Action        // drop | aggregate(keep []string) | labeldrop | downsample(interval)
    Saving      Money
    Risk        Risk          // low | medium | high
    Evidence    Evidence      // sources checked, counts, last seen (FR-16), never label values
    BlockedBy   []Block       // guardrail + offending query
    Placement   Placement     // agent | gateway | prometheus | report-only (+ reason)
}
```

### 4.5 Extension points (`pkg/...`)

```go
// Source: one per backend or format (FR-10)
type Source interface {
    Name() string
    Required() bool                                   // required sources fail closed
    Collect(ctx context.Context, r CollectRequest) (*Batch, error)
}
type Batch struct {
    Items      []model.Item
    References []model.Reference
    Coverage   Coverage   // what was checked, for evidence: "412 dashboards, 88 rules"
}

// Emitter: one per output format (FR-21, FR-22, FR-23)
type Emitter interface {
    Name() string
    Supports(a model.Action, p model.Placement) (bool, string) // false + reason → report-only
    Render(ctx context.Context, fs []model.Finding, current []byte) (Rendered, error)
}

// Provider: one per Git host (FR-35)
type Provider interface {
    UpsertPR(ctx context.Context, spec PRSpec) (PRRef, error)   // branch weir/proposal, idempotent
    MergedPRs(ctx context.Context, since time.Time) ([]PRRef, error)
    Comment(ctx context.Context, pr PRRef, body string) error
    OpenRevert(ctx context.Context, pr PRRef) (PRRef, error)
}

// StateStore: sqlite | gitBranch | none (s3 in v0.2)
type StateStore interface {
    Lock(ctx context.Context) (Unlock, error)
    Load(ctx context.Context) (*State, error)
    Save(ctx context.Context, s *State) error
}
```

### 4.6 Repository layout

```
cmd/weir/                     CLI (cobra): run, inventory, analyze, plan, propose, verify, revert, check, init
pkg/model/                    public data model
pkg/source/ pkg/emit/ pkg/deliver/ pkg/state/   public interfaces + registries
internal/source/
  prometheus/                 Prometheus, Mimir, Thanos, VictoriaMetrics, Cortex inventory
  grafana/  perses/           dashboards (API, files, grafana-operator, ConfigMaps)
  rulefiles/ promoperator/ grafanaalerts/
  slo/                        Sloth, Pyrra, OpenSLO
  querylog/                   file, Loki, Elasticsearch, prom-analytics-proxy, metrics-usage
  collector/                  collector config from repo (tiers, exporters, wiring, distro)
  manual/ exec/
internal/promql/              usage extraction + invariance analysis
internal/naming/              backend ↔ collector name/attribute mapping
internal/analyze/             classify, score, cost, rank, owners, evidence
internal/recommend/           action selection + placement
internal/guard/               guardrails (non-skippable)
internal/emit/otelcol/ internal/emit/promrelabel/ internal/emit/servicemonitor/
internal/report/              table, markdown, json
internal/deliver/github/ internal/deliver/gitlab/
internal/state/sqlite/ internal/state/gitbranch/
internal/selfmetrics/
cmd/weir-querylog-agent/      optional sidecar
deploy/helm/weir/  deploy/manifests/  action.yml  templates/weir.gitlab-ci.yml
test/fixtures/  test/e2e/kind/  test/prototype/aggregation/
docs/
```

## 5. Core algorithms

### 5.1 Label-usage extraction (FR-13, FR-20)

Parse each query with `prometheus/promql/parser`, after replacing Grafana variables (`$x`, `${x}`, `[[x]]`, `$__interval`, `$__rate_interval`) with placeholders. For each selector of metric M, the labels used are the union of:

1. labels in matchers (including `=~` on variables);
2. `by(...)` labels;
3. for `without(X)`: **all labels except X**;
4. labels in `on()`, `ignoring()` and `group_left/right(...)`;
5. source labels of `label_replace` and `label_join`;
6. **all labels**, if the selector reaches the output without aggregation, plus `{{label}}` in `legendFormat`.

If the metric name itself is a variable or a `__name__=~` regex, every metric it matches counts as used. When unsure, always assume a label is used. Template variables (`label_values(M, L)`) count as references to M and L.

### 5.2 Query invariance (FR-30)

Aggregating label L away in the collector is a **sum**. A query gives the same result afterwards only if L is summed away before any other operation:

| Verdict | Query shapes |
|---|---|
| Same result | `sum by(X)` with L ∉ X; anything built on sums (`histogram_quantile(sum by(le) …)`, ratios of sums); `group` |
| Approximate → medium risk | `rate` / `increase` over the aggregated series (sum of rates vs rate of sums, differing only around counter resets) |
| **Blocks the rule** | `count`, `avg`, `min`/`max` over L, `topk`/`bottomk`, `quantile`, `stddev`, `count_values`, raw selectors, `without` that keeps L |

A rule that would change any query's result is blocked, and the finding names that query. The optional empirical check compares the original and rewritten query over historical data with `query_range`, for simple shapes.

### 5.3 Scoring and cost (FR-12, FR-14, FR-15)

- `score = references + executions × (uniqueUsers / totalUsers)` over the window. If there is no user data, the ratio is 1 and the evidence says so.
- `monthlyCost = series × pricePerSeriesMonth`, or `bytesPerDay × 30 × pricePerGB`.
- Saving for an aggregation = `series − count(count by (kept labels)(M))`. Saving for a downsample is in proportion to the reduction in samples.
- Findings are ranked by `saving` (largest first), then grouped by owner (FR-47).

### 5.4 Recommendation, per metric M

```
protected (alert / recording rule / SLO / protected list) → no change, listed as protected
first seen < minAge                                     → too_new, no change
no references and 0 executions in window                → drop                     (low risk)
partly used, unused labels U drive cardinality:
   U are datapoint attributes within one resource (OTel)   → aggregate(keep = used labels)
   U redundant (count(M) == count(count without(U)(M)))    → labeldrop (Prom) / delete attrs (OTel)
   U are cross-instance (pod, instance, resource attrs)    → report-only "needs gateway aggregation" (MVP)
used, scraped at < 60s, every query uses step ≥ 60s and
   no alert or rate window needs finer resolution          → downsample (OTel gateway / per target in Prom)
```

### 5.5 Guardrail order (FR-27–FR-31), always on

1. Protected: alerts, recording rules, SLOs, and the user's protected list (name, regex, namespace, team).
2. Too new (`minAge`, default 14 days).
3. Invariance against every known query (§5.2).
4. Placement check: the emitter must support the action at the chosen tier. Otherwise the finding is report-only.
5. Size cap: greedily take findings by saving until `maxSeriesPercentPerPR` (default 20%) is reached. The rest wait for the next PR.
6. Risk label: low or medium go in the PR, high goes in the report only.

## 6. OpenTelemetry integration

### 6.1 Touchpoints

1. **Read** what the collectors deliver to backends, and **read the collector config** from the config repo.
2. **Write** processor config to managed files through PRs.
3. **Verify** using backend series counts and the collectors' own metrics.

No direct connection to a collector until v0.3 (OpAMP).

### 6.2 Collector discovery and naming (new: FR-50, FR-51)

The `collector` source reads the collector config from the repo and finds:
- the pipelines and the tier of each collector (agent or gateway);
- the exporters and their translation settings;
- whether `filter/weir` and `transform/weir` are wired into the pipelines;
- the collector build (contrib or a custom OCB build, which may lack `transform`).

`internal/naming` maps backend names back to names inside the collector, using the exporters' own translator:

| In the backend | Inside the collector |
|---|---|
| `http_server_request_duration_seconds_bucket` | `http.server.request.duration` (histogram, unit `s`) |
| `job`, `instance` | resource `service.namespace/service.name`, `service.instance.id` |
| `k8s_namespace_name` | resource `k8s.namespace.name` |
| scraped `node_cpu_seconds_total` | the same name, or with suffix trimmed (depends on receiver version) |

If a name is ambiguous, the finding is marked "needs mapping hint" and left out of the PR.

### 6.3 Managed file and one-time wiring

```yaml
# weir/otelcol-processors.yaml  (managed by Weir)
processors:
  filter/weir:
    error_mode: ignore
    metrics:
      metric:
        # WEIR-7f3a1c drop · 0 refs (412 dashboards, 88 rules, 6 SLOs, 30d query log) · 1.2M series · ~$2,400/mo
        - 'name == "grpc.server.handled.latency.debug"'
  transform/weir:
    error_mode: ignore
    metric_statements:
      - context: metric
        statements:
          # WEIR-91bd02 aggregate · removes datapoint attrs url.full, user_agent.original, client.address
          # keeps http.route, http.request.method, http.response.status_code (used by 14 dashboards, 3 alerts)
          - 'aggregate_on_attributes("sum", ["http.route", "http.request.method", "http.response.status_code"]) where name == "http.server.request.duration"'
```

```yaml
# user's collector config, wired once by `weir init`
service:
  pipelines:
    metrics:
      receivers:  [otlp, prometheus]
      processors: [memory_limiter, k8sattributes, filter/weir, transform/weir, batch]
      exporters:  [prometheusremotewrite]
```

The processors go after `k8sattributes` (the protected list and owner grouping need its attributes) and before `batch`. When several collector config files are merged, **lists are replaced**, so Weir changes only what its processors contain, never the pipeline lists.

### 6.4 Placement by tier (new: FR-52) and the aggregation boundary

| Action | Tier | Status |
|---|---|---|
| Drop a metric | Agent (earliest), or gateway | **MVP**, stock `filter` |
| Remove redundant attributes | Any | **MVP** |
| Aggregate **datapoint attributes within one resource** (case 1) | Any | **MVP**, stock `transform` `aggregate_on_attributes` |
| Aggregate **across instances** (`pod`, `instance`, resource attributes) (case 2) | Gateway with routing by metric | **Gated.** Report-only until §11 prototype proves a correct chain |
| Downsample | Gateway (`interval` processor) | MVP, report-only unless a gateway exists |

**Why case 2 is gated.** `aggregate_on_attributes` merges only points in the same batch and under the same resource. Merging across instances would need all of these: routing every stream of the metric to one gateway replica; separating that one metric from others in the same resource; removing resource attributes and merging the now-identical resources (`groupbyattrs`); handling temporality (`cumulativetodelta` → aggregate → `deltatocumulative`); and aligning points in time across batches (`interval`). Separating one metric and aligning in time are where existing components are likely to fall short. **That is the only place Weir may need an upstream contribution (§13).**

### 6.5 Verification (FR-38)

- **Backend:** series and samples per day for the affected items, before and after.
- **Collector:** `otelcol_processor_filter_datapoints_filtered{processor="filter/weir"}`, incoming and outgoing items for `transform/weir`, and `otelcol_exporter_sent_metric_points`, when the collector's self-telemetry is scraped.

## 7. Prometheus-native path (FR-22)

- **Drop:** `metric_relabel_configs` / `metricRelabelings` with `action: drop` on `__name__`.
- **labeldrop:** only when the label is **redundant** (`count(M) == count(count without(L)(M))` over the window). Otherwise series would merge, Prometheus would reject duplicate samples, and the finding stays report-only.
- **Downsample:** only per target, through the ServiceMonitor/PodMonitor `interval`. Proposed only when every metric of that target qualifies.
- **Where rules go:** kustomize patches for ServiceMonitor and PodMonitor; for plain `prometheus.yml`, inside `# weir:begin job=<name>` … `# weir:end` markers.
- **Later:** a vmagent stream-aggregation emitter (v0.2), which supports real aggregation without OTel.

## 8. Delivery and PR lifecycle (FR-35–FR-41, FR-48)

```mermaid
stateDiagram-v2
  [*] --> Planned: weir plan (dry run, FR-37)
  Planned --> Open: weir propose → upsert weir/proposal
  Open --> Open: weekly run updates by finding ID (FR-41)
  Open --> Closed: reviewers close → findings snoozed (configurable)
  Open --> Merged: reviewers merge
  Merged --> Verified: weir verify comments realised saving (FR-38)
  Verified --> Reverted: weir revert opens git-revert PR (FR-39)
  Reverted --> [*]
  Verified --> [*]
```

- **PR body (FR-36):** a summary table (findings, series removed, monthly saving), then for each finding: ID, action, evidence (sources checked, last seen), risk, saving, and blocked rules with the queries that block them. No label values.
- **Snoozing:** a closed PR snoozes its findings for `snooze: 30d`, so the same proposals don't keep reappearing. Writing `/weir ignore WEIR-xxxx` in the PR adds that item to the protected list. This command needs care and is planned for v0.2.
- **Ratchet (FR-48):** `weir check --budget 5%` in the CI of the dashboard and config repos exits non-zero when *new* waste goes over the budget compared with the last baseline in state.

## 9. Deployment (summary; full detail in [deployment-plan.md](./deployment-plan.md))

- **Default:** a Helm-installed hourly CronJob running `weir run` in the cluster that can see the backends and Grafana. Read-only RBAC, egress-only NetworkPolicy, SQLite state on a PVC.
- **Other topologies:**
  - one central Weir next to Mimir or Thanos;
  - one Weir per cluster, each with every Grafana as a source;
  - a GitHub Action or GitLab job, which usually needs self-hosted runners;
  - Docker or systemd;
  - a laptop, for evaluation.
- **Git access:** a GitHub App or GitLab project token scoped to one config repo. Not `GITHUB_TOKEN`, because PRs it opens don't trigger CI.
- **Query log:** read from your log backend, or use `weir-querylog-agent`, or prom-analytics-proxy.
- **Adoption path:** `report` → `plan` → `propose` at 5% of series → 20% → CI ratchet.

## 10. Interfaces

**CLI**

```
weir init      [--collector-config f] [--prometheus-config f]   # managed-file placeholders + wiring check
weir run                                                         # scheduled entry point
weir inventory | analyze [-o table|md|json] | plan | propose
weir verify <pr> | revert <pr> | check --budget <pct>
weir explain <finding-id>                                        # full evidence for one finding
```

**Config (`weir.yaml`, FR-44)**

```yaml
version: 1
mode: report                     # report | plan | propose
window: 30d
minAge: 14d
schedule: { collect: 1h, snapshot: 24h, propose: "Mon 06:00", verify: 24h }
sources:
  - { type: prometheus, url: http://mimir/prometheus, auth: { bearerTokenFile: /var/run/secrets/token }, required: true }
  - { type: grafana, url: https://grafana.internal, auth: { tokenEnv: GRAFANA_TOKEN }, required: true }
  - { type: promoperator, required: true }
  - { type: rulefiles, paths: ["rules/**/*.yaml"] }
  - { type: slo, kinds: [sloth, pyrra, openslo] }
  - { type: querylog-loki, url: http://loki:3100, selector: '{container="prometheus"} |= "query"' }
  - { type: collector, repoPaths: ["otel/agent.yaml", "otel/gateway.yaml"] }
  - { type: manual, file: weir-refs.yaml }
pricing: { currency: USD, perSeriesMonth: 0.002, perGB: 0.50 }
protected:
  - { name: "^up$" }
  - { namespace: payments }
limits: { maxSeriesPercentPerPR: 20 }
owners: { labels: [team, namespace] }
output:
  emitter: otelcol               # otelcol | promrelabel | servicemonitor
  repo: { provider: github, name: org/observability-config, base: main, dir: weir/ }
evidence: { showLabelValues: false }
selfMetrics: { otlpEndpoint: http://otel-gateway:4318 }
state: { type: sqlite, path: /var/lib/weir/state.db }
```

**Outputs (FR-45, FR-46):** terminal table, Markdown (PR body and report), JSON (versioned schema). Self-metrics: `weir_findings`, `weir_savings_proposed_monthly`, `weir_savings_realised_monthly`, `weir_rules_blocked_total`, `weir_source_errors_total`, `weir_last_success_timestamp_seconds`.

## 11. Quality and testing

| Layer | What |
|---|---|
| Unit | PromQL usage extraction and invariance analysis with tables of query → expected labels and verdict; naming round trips; scoring and cost |
| Golden | kubernetes-mixin and node-mixin dashboards, alerts and rules → snapshot of findings and generated config |
| Fuzz | PromQL extraction on real-world dashboard corpora (no panics, falls back to "assume used") |
| Prototype | `test/prototype/aggregation/`: two pods emitting `http.server.request.duration`. Proves case 1 and finds where case 2 breaks (§6.4) |
| E2E (kind) | kube-prometheus-stack, Grafana with the mixins, otel-collector (agent + gateway), Gitea, and the Weir chart. Asserts: a PR opens; after merge every dashboard and alert query returns **the same results**; `verify` reports a saving > 0; `revert` restores the series |
| Compatibility | Last 3 Prometheus minors, current Mimir, VictoriaMetrics, Thanos; Grafana 10/11/12; collector-contrib latest and latest−2 |
| Chart | `helm lint`, `ct install` on kind, schema validation, a check that rendered Roles contain no write verbs |

## 12. Roadmap

### 12.1 MVP milestones (1–2 people, about 14 weeks)

| Phase | Weeks | Scope | FRs |
|---|---|---|---|
| 0. Foundations | 1–2 | Name check; repo, governance, CI, goreleaser, cosign; data model and interfaces; config with secret references; state store. **Aggregation prototype**. **PromQL extraction spike** against the mixins | FR-10, FR-44 |
| 1. Collection | 3–6 | Prometheus-compatible inventory; Grafana and Perses; rule files, PrometheusRule, Grafana alerts; SLOs; query-log sources; manual and exec; collector discovery; naming layer; rolling window | FR-1–FR-7, FR-50, FR-51 |
| 2. Analysis | 6–8 | Classify, score, cost, rank, evidence, owners; table, Markdown and JSON reports; `weir run` in `report` mode; Helm chart v0 | FR-11–FR-16, FR-45, FR-47 |
| **v0.0.1** | 8 | **Report only**, installable by Helm, for 2–3 adopter teams | |
| 3. Recommend, guard, emit | 8–11 | Actions and placement; all guardrails, including invariance; otelcol, relabel and ServiceMonitor emitters; comments on each rule; `weir plan`; querylog agent | FR-19–FR-22, FR-26–FR-31, FR-37, FR-52 |
| 4. Delivery | 11–14 | GitHub and GitLab PR upsert; `verify`, `revert`, `check`; GitHub Action and GitLab template; self-metrics and shipped alerts; e2e green | FR-35, FR-36, FR-38–FR-41, FR-46, FR-48 |
| **v0.1.0** | 14 | MVP: metrics end to end. Registry listing, demo at a SIG meeting | |

### 12.2 Later

| Release | Scope |
|---|---|
| v0.2: logs | Loki stream and LogQL usage (FR-8); Drain template mining (FR-17); log actions: `filter` drop, `probabilistic_sampler`, `count` connector (FR-24); Telemetry Policy emitter (FR-23); keep a sample in object storage (FR-32); always keep errors and warnings (FR-33); risk from past incidents (FR-34); vmagent emitter; s3 state; following recording-rule chains; `/weir ignore` |
| v0.3: traces and delivery | Tempo/Jaeger TraceQL usage (FR-9, FR-18); `tail_sampling` that always keeps errors and slow requests (FR-25); OpAMP delivery after merge (FR-42); operator with CRD (FR-43); read-only web page (FR-49); case 2 aggregation, if proven or contributed upstream |

### 12.3 Proposed new requirements

| ID | Requirement | Release |
|---|---|---|
| FR-50 | Read collector config from the config repo to find tiers, exporters, wiring and the collector build | MVP |
| FR-51 | Map backend metric and label names to names inside the collector. Ambiguous mappings are left out of PRs | MVP |
| FR-52 | Choose where each rule goes by tier and action. Unsupported placements become report-only with a reason | MVP |
| FR-53 | Fail closed: if a required source fails, the open PR is not changed | MVP |
| FR-54 | Evidence never contains label values unless explicitly enabled | MVP |

## 13. Upstream engagement

| Area | Project | When | Need |
|---|---|---|---|
| Telemetry Policy format | OTel spec / OTEP | From week 2 | Strategic: shape fields for finding IDs, evidence, protected sets |
| Cross-instance aggregation (case 2) | collector-contrib | After the prototype, **only if it finds a gap** | The one possible hard dependency. Workaround: report-only |
| Per-condition filter counters | collector-contrib | Weeks 8–14 | Nice to have: verify each finding at the collector |
| Reverse name translation | prometheus/otlptranslator | Weeks 8–14 | Nice to have: write inside Weir first, then offer upstream |
| User identity in the query log | Prometheus | v0.2 | Nice to have: improves FR-12 |
| Registry listing | opentelemetry.io | v0.1 | Easy win |

How to work with upstream: build the workaround first, issue before PR (with a reproduction from the kind e2e setup), turn upstream features on only for collector versions that have them, sign the CNCF CLA early. **Long-term home: CNCF Sandbox as its own project, not part of the OTel org.**

## 14. Risks

| Risk | Impact | Mitigation |
|---|---|---|
| False "unused" from a missing source | Breaks a dashboard and destroys trust | Fail closed; coverage shown in evidence; `report` mode first; too-new guard; protected list; size cap |
| PromQL edge cases (dynamic names, variables, `without`) | Wrong label usage | When unsure, assume used; fuzzing; mixin golden tests |
| Cross-instance aggregation not correct in OTel | Biggest savings unavailable | Gated as report-only; prototype; possible upstream contribution; vmagent and Prometheus alternatives |
| Name-mapping mismatch | Rules match nothing, or the wrong metric | Exporter-aware translator; ambiguous mappings excluded; collector-side verification |
| Weak unique-user data | Score less discriminating | Ratio 1 with disclosure; proxy and Loki sources; upstream query-log fields |
| Load on large backends | Weir becomes a noisy neighbour | Cardinality APIs only, concurrency limits, timeouts, spread-out polling |
| Telemetry Policy spec changes | Rework | Emitter interface; not on the MVP critical path |
| Label values leaking into PRs | Privacy incident | No label values by default (FR-54) |
| Single maintainer | Project stalls | Clear interfaces for contributors; 2–3 adopter teams; plug-in guide; good-first-issues |

## 15. Open questions

- [ ] Project name: check GitHub, CNCF and trademark ("Weir" is the working name).
- [ ] Build on prom-analytics-proxy and metrics-usage, or our own reader? *Proposed: own reader plus adapters (K9); talk to the maintainer.*
- [ ] Is Telemetry Policy stable for v0.2? *Proposed: emitter interface; decide at v0.1.*
- [ ] Usage window default: 30 days, with a warning below 90 days for monthly or quarterly jobs?
- [ ] Should a recording rule whose output nobody uses still protect its inputs? *Proposed: yes for MVP (FR-27), transitive analysis in v0.2.*
- [ ] `weir-querylog-agent`: separate image or a subcommand?
- [ ] Should `report` mode publish to a GitHub issue by default?
- [ ] Multi-tenant Mimir: one Weir per tenant, or one Weir with a PR per tenant?
- [ ] First 2–3 adopter teams.

## 16. Next steps (week 1)

1. Name check; register the GitHub org; `go mod init`; LICENSE, DCO, CODE_OF_CONDUCT, SECURITY.md; CI with lint and tests.
2. Write `pkg/model` and the interfaces in §4.5. Open a design-discussion issue for comments.
3. Spike: `internal/promql` usage extraction against the kubernetes-mixin dashboards and alerts.
4. Prototype: `test/prototype/aggregation/` on kind for case 1 and case 2.
5. Contact adopter teams and the prom-analytics-proxy / metrics-usage maintainer; join the Collector SIG and the Telemetry Policy discussions.
