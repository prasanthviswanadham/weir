# Weir: deployment plan

Status: draft · Scope: MVP (v0.1, metrics), with notes for v0.2/v0.3
Related: [Project plan and architecture](./plan.md) · Telemetry diet functional requirements (FR-35–FR-44)

## 1. Deployment principles

| # | Principle | Consequence |
|---|---|---|
| D1 | **Off the data path.** Weir never sits between apps and backends. | If Weir is down, nothing breaks. You only stop getting new recommendations. |
| D2 | **Run to completion, no long-running server.** | It runs as a CronJob, a CI job or a CLI. Nothing listens and no ingress is needed. |
| D3 | **Outbound only.** | It needs network egress to backends (read) and to the Git provider (write a PR). |
| D4 | **Read-only on infrastructure.** | No write verbs in Kubernetes, read-only backend tokens, and no contact with live collectors in the MVP. |
| D5 | **Git is the only way changes are applied.** | Changes reach production only through the team's own review, CI and GitOps. |
| D6 | **Credentials by reference.** | The config holds only `env:` / `file:` references to secrets (FR-44). |
| D7 | **Runs in the network zone that can see dashboards and alerts.** | Weir must see *all* usage sources. Missing one leads to recommendations that break something. |

## 2. What gets released

Every tagged release publishes these artifacts. All of them are built in CI by goreleaser.

| Artifact | Details |
|---|---|
| **Binary** | `weir` for linux/darwin/windows on amd64/arm64. Static build (`CGO_ENABLED=0`; SQLite through `modernc.org/sqlite`). |
| **Container image** | `ghcr.io/<org>/weir:<version>`, multi-arch, `gcr.io/distroless/static:nonroot` base, read-only root filesystem friendly. |
| **Helm chart** | `oci://ghcr.io/<org>/charts/weir`, versioned separately from the app (chart `appVersion` = Weir version). |
| **GitHub Action** | `<org>/weir-action@v1`. A Docker action that pins the image by digest. |
| **GitLab CI template** | `templates/weir.gitlab-ci.yml` for use with `include:`. |
| **Query-log agent** | `ghcr.io/<org>/weir-querylog-agent` (optional sidecar, see §6). |
| **Supply chain** | cosign keyless signatures, SBOM (syft, SPDX), SLSA provenance, OpenSSF Scorecard badge. |

Plain Kubernetes manifests (`deploy/manifests/`) are rendered from the chart for teams that don't use Helm.

## 3. Choosing a topology

```
Where do your dashboards/alerts/backends live?
│
├─ All reachable inside one Kubernetes cluster ─────────► A. In-cluster CronJob   (default)
│
├─ Central Mimir/Thanos/VM for many clusters ───────────► B. One central Weir next to the central backend
│
├─ Prometheus per cluster, no central store ────────────► C. One Weir per cluster, every Grafana as a source
│
├─ Backends reachable from CI (self-hosted runners,
│  or authenticated public endpoints) ──────────────────► D. GitHub Action / GitLab scheduled pipeline
│
├─ No Kubernetes (VMs, ECS, Nomad) ─────────────────────► E. Container on a scheduler / systemd timer
│
└─ Just evaluating ─────────────────────────────────────► F. CLI on a laptop (`weir analyze`, `weir plan`)
```

### A. In-cluster CronJob (default)

```
┌──────────────── cluster ─────────────────────────────────────┐
│ ns: monitoring                                               │
│   Prometheus ─ query log ─► (log backend | querylog-agent)   │
│   Grafana                                                    │
│   PrometheusRule / ServiceMonitor / Sloth / Pyrra CRDs       │
│                        ▲ read-only                           │
│ ns: weir               │                                     │
│   CronJob "weir run" (hourly, concurrencyPolicy: Forbid)     │
│   PVC  weir-state  (SQLite: usage window, first-seen, PRs)   │
│   Secrets (referenced): grafana-token, git-app-key           │
└────────────────────────┬─────────────────────────────────────┘
                         │ HTTPS 443 egress only
                         ▼
              GitHub / GitLab → PR on config repo → Argo/Flux → Collectors
```

### B. Central backend, many clusters

- Run one Weir in the cluster or VPC that hosts Mimir, Thanos or VictoriaMetrics.
- Sources: the central backend, **every** Grafana instance, and rules from every cluster. Rules come from rule files in Git, or from each cluster's API through a kubeconfig per cluster (`sources[].type: promoperator`, with `kubeconfigFile` set).
- Group findings by the `cluster` label (FR-47) and open **one PR per output repo**. With several config repos, open one PR per repo.

### C. Federated, one Weir per cluster

- Each instance analyses its own cluster's series, but **must list every Grafana and rule source in the org**. Otherwise a metric that only another cluster's dashboard uses looks unused.
- Each instance writes to its own managed file (`weir/<cluster>/…`), so PRs never conflict.

### D. CI only

- This works only when the CI runner can reach the backends. GitHub-hosted runners usually can't, so it is mainly for self-hosted runners.
- State is kept on an orphan `weir-state` branch (see §5.3).

### E. Outside Kubernetes

- Run `docker run` on a schedule: an ECS scheduled task, a Nomad `periodic` job, or a systemd timer.
- Mount a volume for state, or use the git-branch state store.

## 4. Runtime model: one job, internal scheduling

Different tasks need different frequencies. Query logs must be read often, before they rotate. Proposals should come weekly, and post-merge checks daily. Separate CronJobs would compete for one ReadWriteOnce PVC and the SQLite lock. So Weir ships **one entry point**, `weir run`, which decides from its state which tasks are due:

```yaml
# weir.yaml
schedule:
  collect: 1h          # incremental: query logs, analytics proxy, series counts
  snapshot: 24h        # dashboards, rules, SLOs, CRDs (point-in-time)
  propose: "Mon 06:00" # analyze → recommend → guard → open/update PR
  verify: 24h          # measure merged PRs, comment real savings (FR-38)
  timezone: UTC
mode: propose          # report | plan | propose  (see §11 adoption path)
```

- The CronJob runs hourly with `concurrencyPolicy: Forbid`. Each run does only the tasks that are due and then exits.
- Tasks can be run by hand (`weir collect`, `weir propose`, `weir verify <pr>`, `weir revert <pr>`) for debugging and for CI.
- Each task is idempotent and resumable. The finding ID is a stable hash, so re-running `propose` updates the open PR instead of opening a new one (FR-41).

## 5. Kubernetes deployment detail

### 5.1 Helm chart layout

```
deploy/helm/weir/
  Chart.yaml
  values.yaml
  values.schema.json          # validated by helm lint / ct
  templates/
    cronjob.yaml
    serviceaccount.yaml
    clusterrole.yaml  clusterrolebinding.yaml
    role.yaml         rolebinding.yaml      # namespaced mode
    configmap.yaml                          # weir.yaml
    pvc.yaml
    networkpolicy.yaml
    prometheusrule.yaml                     # alerts on Weir itself (§9)
    job-init.yaml                           # optional one-shot `weir init` / `weir analyze`
    NOTES.txt
```

### 5.2 `values.yaml` (essentials)

```yaml
image:
  repository: ghcr.io/<org>/weir
  tag: ""                 # defaults to .Chart.AppVersion
  digest: ""              # prefer pinning by digest

schedule: "7 * * * *"     # hourly; internal scheduler decides what runs
timeZone: UTC
activeDeadlineSeconds: 3000
backoffLimit: 1
successfulJobsHistoryLimit: 3
failedJobsHistoryLimit: 5

config:                   # rendered into ConfigMap as weir.yaml
  mode: report            # start safe; switch to propose later
  window: 30d
  minAge: 14d
  sources: []
  pricing: {}
  protected: []
  limits: { maxSeriesPercentPerPR: 20 }
  output: {}

existingSecrets:          # never create secrets from values
  - name: weir-grafana
  - name: weir-git-app

state:
  type: pvc               # pvc | gitBranch | none
  pvc: { size: 2Gi, storageClass: "" }

rbac:
  create: true
  scope: cluster          # cluster | namespaced
  namespaces: []          # when scope=namespaced

networkPolicy:
  enabled: true
  monitoringNamespace: monitoring
  extraEgress: []         # e.g. CIDR of Mimir outside the cluster

resources:
  requests: { cpu: 100m, memory: 256Mi }
  limits:   { memory: 1Gi }

selfMetrics:
  otlpEndpoint: ""        # or pushgatewayURL
  pushgatewayURL: ""

prometheusRule:
  enabled: true
```

### 5.3 State backends

| Backend | When | Notes |
|---|---|---|
| `pvc` (default) | In-cluster CronJob | A SQLite file on an RWO PVC, 1–2 GiB is plenty. Back it up like any small PVC (Velero). Losing it only resets the usage window and first-seen dates. Nothing breaks. |
| `gitBranch` | CI, or clusters with no PVCs | Gzipped JSON committed to an orphan `weir-state` branch of the config repo. Size is capped by storing aggregated counts, not raw query lines. |
| `none` | Laptop or one-off runs | The window covers only what the sources can provide right now. The report flags reduced confidence. |
| `s3` (v0.2) | Large orgs, topologies B and C | An S3-compatible object store with a lock object. |

What state holds: per-metric and per-label execution counts by day, unique-user hashes by day, first-seen timestamps, open and merged PR records, and last-success timestamps. It holds **no raw query text beyond the window and no label values** (see §8).

### 5.4 CronJob security context

```yaml
spec:
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      template:
        spec:
          serviceAccountName: weir
          automountServiceAccountToken: true   # needed for CRD reads
          securityContext:
            runAsNonRoot: true
            runAsUser: 65532
            fsGroup: 65532
            seccompProfile: { type: RuntimeDefault }
          containers:
            - name: weir
              args: ["run", "--config", "/etc/weir/weir.yaml"]
              securityContext:
                allowPrivilegeEscalation: false
                readOnlyRootFilesystem: true
                capabilities: { drop: ["ALL"] }
              volumeMounts:
                - { name: config, mountPath: /etc/weir, readOnly: true }
                - { name: state,  mountPath: /var/lib/weir }
                - { name: tmp,    mountPath: /tmp }
                - { name: git-app, mountPath: /var/run/secrets/weir/git, readOnly: true }
          restartPolicy: Never
```

### 5.5 RBAC (read-only, cluster scope)

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: { name: weir-read }
rules:
  - apiGroups: ["monitoring.coreos.com"]
    resources: ["prometheusrules", "servicemonitors", "podmonitors", "probes", "scrapeconfigs"]
    verbs: ["get", "list"]
  - apiGroups: ["sloth.slok.dev"]
    resources: ["prometheusservicelevels"]
    verbs: ["get", "list"]
  - apiGroups: ["pyrra.dev"]
    resources: ["servicelevelobjectives"]
    verbs: ["get", "list"]
  - apiGroups: ["grafana.integreatly.org"]        # grafana-operator, optional
    resources: ["grafanadashboards", "grafanaalertrulegroups"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["configmaps"]                     # sidecar-provisioned dashboards, optional
    verbs: ["get", "list"]
    # chart renders this rule only when dashboards.configMapDiscovery=true
```

- **There are no write verbs and no access to `secrets`.** CI checks the chart and fails if `create`, `update`, `patch` or `delete` appear in any rendered Role.
- ConfigMap reads can be limited to labelled dashboard ConfigMaps in a namespaced Role (`rbac.scope: namespaced`).

### 5.6 NetworkPolicy (egress only)

```yaml
spec:
  podSelector: { matchLabels: { app.kubernetes.io/name: weir } }
  policyTypes: ["Ingress", "Egress"]
  ingress: []                                   # nothing connects to Weir
  egress:
    - to: [{ namespaceSelector: { matchLabels: { kubernetes.io/metadata.name: kube-system } } }]
      ports: [{ port: 53, protocol: UDP }, { port: 53, protocol: TCP }]
    - to: [{ namespaceSelector: { matchLabels: { kubernetes.io/metadata.name: monitoring } } }]
    - to: [{ ipBlock: { cidr: 0.0.0.0/0 } }]   # Git provider + kube API; narrow if possible
      ports: [{ port: 443, protocol: TCP }]
```

### 5.7 Secrets

- The chart only *references* existing Secrets. It never renders secret values from Helm values.
- External Secrets Operator, Secrets Store CSI and sealed-secrets all work unchanged, because Weir reads files and environment variables.

| Secret | Contents | Mounted as |
|---|---|---|
| `weir-grafana` | Grafana service-account token (Viewer) | env `GRAFANA_TOKEN` |
| `weir-backend` | Mimir/Thanos/VM read token or basic auth, if needed | file |
| `weir-git-app` | GitHub App ID, installation ID, private key (or GitLab token) | files under `/var/run/secrets/weir/git` |

### 5.8 Sizing

| Active series | Dashboards + rules | Memory | Typical run (`propose`) |
|---|---|---|---|
| < 1M | < 500 | 256Mi | < 1 min |
| 1–10M | < 5k | 512Mi–1Gi | 1–5 min |
| 10–100M | 5k+ | 1–2Gi | 5–20 min. Use cardinality APIs only, never full series listing |

The largest load is on the **backend**, not on Weir. Weir sends cardinality and series-count queries in batches, limits concurrency (`sources[].maxConcurrency`, default 4) and spreads them out so it never acts like a query storm.

## 6. Getting the query log (FR-4)

The Prometheus query log is a **file inside the Prometheus pod**, not an API. Prometheus does not rotate it either. There are three supported options, in order of preference:

| Option | How | Pros | Cons |
|---|---|---|---|
| **1. Read from your log backend** | Your existing shipper (Alloy, Promtail, Fluent Bit, OTel `filelog`) already sends Prometheus logs to Loki or Elasticsearch. Weir source `type: querylog-loki` (or `-elasticsearch`) runs a LogQL or ES query for the window. | Nothing new to deploy. History is already there. | Needs the log shipper configured to pick up the query log file. |
| **2. `weir-querylog-agent` sidecar** | A small sidecar on the Prometheus pod tails the query log from a shared volume, keeps **aggregated** counts (metric, labels, user hash, day) and serves them on `:9466/usage` to Weir only (NetworkPolicy). It also truncates the file after reading. | Works with no log stack. Fixes the rotation problem. | Adds a container to the Prometheus pod. |
| **3. prom-analytics-proxy / Perses metrics-usage** | Weir reads their API through a source adapter. | Reuses what you already run. Gives user identity. | You must already run one of them. |

For Mimir, Thanos and Cortex, use option 1 with the query-frontend's query logs. Their format is handled by the same LogQL-backed source with a different parser.

For **kube-prometheus-stack**, the chart docs will show:
- the `prometheusSpec.queryLogFile` setting;
- the volume mount;
- the sidecar under `prometheusSpec.containers`.

**Unique users (FR-12):** only options 3 and 1 can supply them, and only when Grafana sends user headers to a proxy. When no source supplies user identity, Weir records "user data unavailable" in the evidence and uses 1 for the user ratio.

## 7. Where rules land: the config repo and the collector

### 7.1 Git provider access

| Provider | Recommended credential | Permissions |
|---|---|---|
| GitHub | **GitHub App** installed on **only the config repo** | Contents: read/write; Pull requests: read/write; Metadata: read |
| GitLab | Project access token (role: Developer) | `api` scope on that project only |

- **Use a GitHub App rather than `GITHUB_TOKEN` or a PAT.** PRs opened with the workflow's own `GITHUB_TOKEN` **don't trigger other workflows**, so your CI wouldn't run on Weir's PR. `GITHUB_TOKEN` also can't open PRs in another repo. App tokens are short-lived and have their own audit identity (`weir[bot]`).
- Branch: `weir/proposal` (topology C: `weir/proposal-<cluster>`). It is force-updated on each `propose`, so there is only ever one PR per branch.
- Recommended in the config repo:
  - branch protection with at least one required review;
  - `CODEOWNERS` covering `weir/**`;
  - required CI that validates the collector config (`otelcol validate`, `promtool check config`).

### 7.2 Managed files and one-time bootstrap

Weir edits only the files it owns. A one-time `weir init` generates no-op placeholders, and the user wires them in once.

| How the collector or Prometheus is deployed | Weir-managed file | One-time wiring by the user |
|---|---|---|
| OTel Collector binary or container | `weir/otelcol-processors.yaml`, which defines `filter/weir` and `transform/weir` | Add a second `--config=weir/otelcol-processors.yaml` and list `filter/weir`, `transform/weir` in the pipeline's `processors:` **once** |
| `opentelemetry-collector` Helm chart | `weir/collector-values.yaml` | `helm upgrade … -f values.yaml -f weir/collector-values.yaml` (or Argo `valueFiles`) |
| OpenTelemetry Operator (`OpenTelemetryCollector` CR) | `weir/otelcol-patch.yaml` (kustomize patch) | Add the patch to `kustomization.yaml` |
| prometheus-operator ServiceMonitor/PodMonitor | `weir/servicemonitor-patches.yaml` (kustomize patches) | Add it to `kustomization.yaml` |
| Plain `prometheus.yml` | Marked regions `# weir:begin job=<name>` … `# weir:end` inside the matching `metric_relabel_configs` | Run `weir init --prometheus-config prometheus.yml` to insert the markers. Weir edits only inside them |

**Collector config merge gotcha:** when several `--config` files are merged, maps merge but **lists are replaced**. That is why the pipeline's `processors:` list stays in the user's file and Weir changes only the *contents* of `filter/weir` and `transform/weir`, never the pipeline lists. `weir init` writes placeholders that do nothing, so wiring them in is safe before the first proposal.

### 7.3 From merge to production

Weir does nothing here. The team's existing GitOps (Argo CD, Flux) or CD pipeline rolls out the change. After that:
- `verify` (daily) finds merged Weir PRs, compares series and bytes for the affected items before and after over a set comparison window, and comments the real saving on the PR (FR-38);
- `weir revert <pr>` opens a revert PR through the same path (FR-39).

## 8. Security model

**What Weir holds:** read access to telemetry backends and dashboards, and permission to open PRs in one repo.

| Threat | Mitigation |
|---|---|
| Stolen backend token is used to read telemetry | Read-only, tenant-scoped tokens. No ingress to Weir. Short-lived Kubernetes ServiceAccount tokens. |
| Stolen Git credential pushes malicious config | The App is limited to one repo. Branch protection and required review mean Weir can propose but never merge. |
| Weir makes a wrong recommendation | Guardrails (FR-27–FR-31) are on by default and can't be silently skipped. Human review. Size cap per PR. One-command revert. |
| Sensitive data leaks into PR bodies | Evidence shows **metric and label names, counts and source IDs, never label values** by default. Label values can contain user IDs, emails or tokens. `evidence.showLabelValues: true` turns them on and is off by default. Query text in evidence is limited to dashboard and rule queries. Ad-hoc query-log text stays out of PRs unless explicitly enabled. |
| Supply chain | Signed images and charts, SBOM and provenance. The chart pins the image by digest. Renovate-friendly tags. |
| Weir overloads the backend | Concurrency limits, query timeouts, spread-out polling, and cardinality APIs used instead of full series listing. |

## 9. Observing Weir itself

- **Logs:** structured JSON on stdout, one line per task with its duration and result.
- **Self-metrics (FR-46):** the job is short-lived, so metrics are **pushed** at the end of each run. Use OTLP (`selfMetrics.otlpEndpoint`) or a Pushgateway.

| Metric | Meaning |
|---|---|
| `weir_findings{class,team}` | Waste found (series) |
| `weir_savings_proposed_monthly{currency,team}` | Savings in the open PR |
| `weir_savings_realised_monthly{currency,team}` | Measured savings after merge |
| `weir_rules_blocked_total{guardrail}` | Rules blocked by guardrails |
| `weir_source_errors_total{source}` | Sources that failed or returned partial data |
| `weir_last_success_timestamp_seconds{task}` | Freshness of each task |

- **Shipped PrometheusRule** (`prometheusRule.enabled`):
  - `WeirTaskStale`: `time() - weir_last_success_timestamp_seconds{task="propose"} > 8*86400`
  - `WeirSourceFailing`: `increase(weir_source_errors_total[6h]) > 0`
  - `WeirJobFailed`: through kube-state-metrics `kube_job_status_failed{job_name=~"weir-.*"} > 0`
- **Fail closed:** if any *required* source fails, `propose` doesn't open or update the PR. Missing usage data would make metrics look unused. The run is reported as failed, and `report` mode still produces a report marked "incomplete".

## 10. CI and other deployment recipes

### 10.1 GitHub Actions (self-hosted runner that can reach backends)

```yaml
name: weir
on:
  schedule: [{ cron: "0 6 * * 1" }]   # weekly propose
  workflow_dispatch:
  pull_request:                      # ratchet on config/dashboard changes (FR-48)
    paths: ["dashboards/**", "rules/**", "otel/**"]
permissions:
  contents: read
jobs:
  weir:
    runs-on: [self-hosted, monitoring]
    steps:
      - uses: actions/checkout@v4
      - id: app
        uses: actions/create-github-app-token@v1
        with:
          app-id: ${{ vars.WEIR_APP_ID }}
          private-key: ${{ secrets.WEIR_APP_KEY }}
      - uses: <org>/weir-action@v1
        with:
          command: ${{ github.event_name == 'pull_request' && 'check --budget 5%' || 'run --task propose --task verify' }}
          config: weir.yaml
          state: git-branch
        env:
          GIT_TOKEN: ${{ steps.app.outputs.token }}
          GRAFANA_TOKEN: ${{ secrets.GRAFANA_TOKEN }}
```

### 10.2 GitLab scheduled pipeline

```yaml
include:
  - remote: https://raw.githubusercontent.com/<org>/weir/v0.1.0/templates/weir.gitlab-ci.yml
weir:propose:
  extends: .weir
  variables: { WEIR_ARGS: "run --task propose --task verify", WEIR_STATE: git-branch }
  rules: [{ if: '$CI_PIPELINE_SOURCE == "schedule"' }]
weir:check:
  extends: .weir
  variables: { WEIR_ARGS: "check --budget 5%" }
  rules: [{ if: '$CI_PIPELINE_SOURCE == "merge_request_event"' }]
```

### 10.3 Docker / systemd

```bash
docker run --rm --read-only \
  -v $PWD/weir.yaml:/etc/weir/weir.yaml:ro \
  -v weir-state:/var/lib/weir \
  -e GRAFANA_TOKEN -e GIT_TOKEN \
  ghcr.io/<org>/weir:v0.1.0 run --config /etc/weir/weir.yaml
```

For systemd, use a `weir.service` (Type=oneshot) and a `weir.timer` (`OnCalendar=hourly`) with `DynamicUser=yes` and `StateDirectory=weir`.

### 10.4 Laptop evaluation

```bash
brew install <org>/tap/weir     # or: go install, or download the release binary
weir analyze --config weir.yaml -o table
weir plan    --config weir.yaml          # diff + predicted drop, no PR
```

## 11. Adoption path for a new team

Each step changes one setting and can be undone by setting it back.

| Step | Setting | What the team sees | Leave when |
|---|---|---|---|
| 0. Evaluate | Laptop, `weir analyze` | The waste report | Findings look plausible |
| 1. Observe | CronJob, `mode: report` | A weekly Markdown report as a CI artifact or one auto-updated GitHub issue. No PRs | 2–4 weeks of stable findings, no false "unused" |
| 2. Dry run | `mode: plan` | Generated rules and diff in the report | Rules reviewed and agreed by the owners |
| 3. Small PRs | `mode: propose`, `maxSeriesPercentPerPR: 5` | Real PRs, small and low risk | 2–3 merged PRs with verified savings and no incidents |
| 4. Normal | `maxSeriesPercentPerPR: 20` (default) | Weekly PR | — |
| 5. Ratchet | `weir check --budget` in CI on dashboard and config repos | New waste blocked at review time | — |

## 12. Upgrades and compatibility

- **Versioning:** the app follows SemVer. The chart has its own SemVer.
- **Config schema:** the config file has `version: 1`. `weir config migrate` upgrades it, and old versions keep working for at least one minor release, with warnings.
- **State schema:** state is migrated forward automatically on start-up and backed up before migrating (`weir-state.db.bak-<version>`). Downgrades are not supported. Restore the backup instead.
- **Finding-ID stability:** the hash scheme is versioned, so upgrading never re-opens or duplicates PRs. A change of scheme comes with an ID mapping in state.
- **Compatibility tests:** every release runs the e2e suite against the last 3 Prometheus minors, current Mimir, VictoriaMetrics and Thanos, Grafana 10/11/12, and collector-contrib latest and latest−2.

## 13. Build work (aligned with the MVP milestones)

| Week | Deliverable |
|---|---|
| 1–2 | Dockerfile (distroless, static), goreleaser (binary, image, SBOM, cosign), `ghcr.io` publishing, `weir version` |
| 3–6 | Config `env:`/`file:` secret references; state store (`pvc` SQLite, `gitBranch`); `weir init` placeholders for every managed-file target |
| 6–8 | `weir run` internal scheduler, `mode: report`; Helm chart v0 (CronJob, RBAC, ConfigMap, PVC, NetworkPolicy); chart CI (`helm lint`, `ct install` on kind) |
| 8 | **v0.0.1:** report-only, installable by Helm, for adopters |
| 8–11 | `mode: plan`; query-log sources (Loki-backed, prom-analytics-proxy); `weir-querylog-agent` sidecar; kube-prometheus-stack docs |
| 11–14 | GitHub App and GitLab token delivery; `weir/proposal` branch handling; `verify`, `revert`; GitHub Action and GitLab template; self-metrics push; shipped PrometheusRule; RBAC no-write CI check |
| 14 | **v0.1.0:** full e2e on kind with kube-prometheus-stack, Grafana, otel-collector and Gitea (as the Git provider). Proves the flow from install to PR to merge to verify. Docs for topologies A–F |

**E2E test environment (`test/e2e/kind/`):**
- kind cluster;
- kube-prometheus-stack with the query log on;
- a Grafana sidecar loading the kubernetes-mixin dashboards;
- otel-collector with the `weir init` placeholders wired in;
- Gitea standing in for GitHub;
- the Weir chart.

The test asserts, in order:
1. A PR is opened.
2. After merge and rollout, every dashboard and alert query returns the same results.
3. `verify` posts a saving greater than 0.
4. `revert` restores the series.

## 14. Open questions

- [ ] `weir-querylog-agent` as a separate image or a `weir agent` subcommand of the same image? (One image is simpler to sign and ship. The sidecar would then carry the full binary.)
- [ ] Should `mode: report` publish to a GitHub issue by default, or only to CI artifacts and stdout? An issue is more visible but needs `issues: write`.
- [ ] Object-storage state (`s3`) in the MVP for topology B, or wait for v0.2?
- [ ] Multi-tenant Mimir: one Weir per tenant, or one Weir with several tenant IDs and a PR per tenant?
- [ ] Do we need an air-gapped mode, with PRs as patch files for teams with no Git API access?
