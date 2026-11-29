# Telemetry diet: functional requirements

Nov 28, 2026 · @Prasanth Viswanadham

## Purpose and scope

The tool finds telemetry that nobody uses and proposes a safe, reviewable change to stop collecting it. It reads how metrics, logs and traces are used across dashboards, alerts, rules and queries. It then opens a pull request with OpenTelemetry rules, a dry run and a savings estimate, and never changes anything on its own.

**Who it is for:** platform, SRE and DevOps teams that run OpenTelemetry Collectors and pay too much for metrics, logs or traces. It must work for a two-person team on self-hosted Prometheus as well as for a large org with several backends.

**What it is not:** it is not a pipeline, a backend or a collector. Enforcement stays with the OpenTelemetry Collector and the OTel Telemetry Policy format. This tool is the open recommender that decides what to drop.

**Release labels used below:** MVP = first release, metrics only. v0.2 = logs. v0.3 = traces and OpAMP delivery.

**Principles:** vendor-neutral, Apache-2.0, no paid tier, read-only access to backends, every change goes through human review.

## Usage collection

The tool must build a usage inventory: for every metric, label, log stream and span attribute, who uses it and how often. It only needs read access to each source.

| ID | Requirement | Release |
| --- | --- | --- |
| FR-1 | Read the list of metric names, labels and series counts from Prometheus-compatible backends (Prometheus, Mimir, Thanos, VictoriaMetrics, Cortex) | MVP |
| FR-2 | Read references from Grafana dashboards and Perses dashboards, including template variables | MVP |
| FR-3 | Read alerting and recording rules from Prometheus rule files, PrometheusRule CRDs and Grafana-managed alerts | MVP |
| FR-4 | Read ad-hoc query usage from the Prometheus query log, or from prom-analytics-proxy or Perses metrics-usage when present | MVP |
| FR-5 | Read SLO definitions (Sloth, Pyrra, OpenSLO files) and treat their metrics as used | MVP |
| FR-6 | Let users add references by hand, for example a script or a notebook that queries a metric | MVP |
| FR-7 | Keep a rolling usage window, 30 days by default and configurable | MVP |
| FR-8 | Read Loki stream labels and LogQL usage from dashboards, rules and the query log | v0.2 |
| FR-9 | Read Tempo or Jaeger span names and attributes used in TraceQL queries and dashboards | v0.3 |
| FR-10 | Each source is a plug-in with one interface, so new backends can be added by the community | MVP |

## Analysis and scoring

The tool must give every item a usage score and a cost, then sort the waste by money saved. The score borrows Chronosphere's published formula: references plus executions, weighted by unique users.

| ID | Requirement | Release |
| --- | --- | --- |
| FR-11 | Classify each metric as used, partly used (some labels unused) or unused | MVP |
| FR-12 | Score each item: references + executions x (unique users / total users) over the window | MVP |
| FR-13 | Find labels that drive cardinality but are never filtered or grouped on, such as pod, instance or request id | MVP |
| FR-14 | Estimate cost per item as series count or bytes per day, and convert to money with a user-set price per series or per GB | MVP |
| FR-15 | Rank findings by estimated monthly saving, largest first | MVP |
| FR-16 | Show why an item is marked unused: which sources were checked and the last time it was seen in a query | MVP |
| FR-17 | Find log patterns (template mining such as Drain) that are never queried, and estimate their volume | v0.2 |
| FR-18 | Find span attributes and services whose traces are never opened | v0.3 |

## Recommendations and policy output

The tool must turn each finding into the gentlest change that saves the money, and write it in formats teams already deploy. It prefers aggregating a label away over dropping a whole metric.

| ID | Requirement | Release |
| --- | --- | --- |
| FR-19 | Recommend one action per item: drop, aggregate away labels, or downsample (for example 15 s to 60 s) | MVP |
| FR-20 | For partly used metrics, keep every label that any dashboard, alert or query uses | MVP |
| FR-21 | Write rules as OpenTelemetry Collector config (filter and transform processors) | MVP |
| FR-22 | Write rules as Prometheus relabel config and as ServiceMonitor or PodMonitor patches for teams not on OTel yet | MVP |
| FR-23 | Write rules in the OpenTelemetry Telemetry Policy format once its spec is stable | v0.2 |
| FR-24 | Recommend log actions: drop a pattern, sample it (keep N per minute), or turn it into a count metric | v0.2 |
| FR-25 | Recommend trace actions: tail sampling rules that always keep errors and slow requests | v0.3 |
| FR-26 | Every rule carries a comment with the finding id, the evidence and the expected saving | MVP |

## Safety guardrails

The tool must never propose a change that breaks a dashboard, alert or SLO. Fear of losing data in an incident is the main reason teams don't cut telemetry, so these rules are on by default and cannot be silently skipped.

| ID | Requirement | Release |
| --- | --- | --- |
| FR-27 | Never touch any metric, label or stream referenced by an alert, recording rule or SLO | MVP |
| FR-28 | Support a protected list (by name, regex, namespace or team) that is never touched | MVP |
| FR-29 | Mark items first seen less than N days ago (default 14) as too new to judge | MVP |
| FR-30 | Check each proposed rule against every known query: if a query would return different results, block that rule and say which query | MVP |
| FR-31 | Limit the size of one change, for example at most 20% of series in one pull request, configurable | MVP |
| FR-32 | Offer a keep-a-sample option: send dropped data to cheap object storage for N days so it can be brought back | v0.2 |
| FR-33 | Always keep errors, warnings and slow traces, whatever the rule says | v0.2 |
| FR-34 | Flag items that were queried during past incidents (from incident dates the user supplies) as higher risk | v0.2 |

## Delivery: pull request, dry run, rollback

Every change must reach production through a normal Git review, so the team's existing approvals, CI and audit trail apply. The tool never writes to a live collector in the MVP.

| ID | Requirement | Release |
| --- | --- | --- |
| FR-35 | Open a pull request (GitHub and GitLab) against the repo that holds collector or Prometheus config | MVP |
| FR-36 | The pull request body lists each change with evidence, risk level and expected monthly saving | MVP |
| FR-37 | Dry run: show the diff and the predicted drop in series or bytes without opening a pull request | MVP |
| FR-38 | After merge, measure the real drop and post it back on the pull request | MVP |
| FR-39 | Rollback is a git revert of that pull request; the tool can open the revert with one command | MVP |
| FR-40 | Run as a CLI, a container and a GitHub Action, so it fits any CI | MVP |
| FR-41 | Run on a schedule (for example weekly) and update its open pull request instead of opening duplicates | MVP |
| FR-42 | Push approved policies to collectors over OpAMP, as an option next to Git | v0.3 |
| FR-43 | Run as a Kubernetes operator with a CRD for settings, for teams that prefer that to CI | v0.3 |

## Interfaces, config and reporting

The tool must be set up with one config file and show results people can act on without a UI.

| ID | Requirement | Release |
| --- | --- | --- |
| FR-44 | One YAML config file lists sources, credentials by reference (env vars or files, never inline), prices, protected list and output repo | MVP |
| FR-45 | Reports in Markdown (for pull requests), JSON (for other tools) and a plain terminal table | MVP |
| FR-46 | Export its own metrics: waste found, savings proposed, savings realised | MVP |
| FR-47 | Group findings by team or service owner using labels such as team or namespace | MVP |
| FR-48 | Exit codes for CI: fail a build when new waste goes over a set budget, like a ratchet | MVP |
| FR-49 | A read-only web page with the inventory and trends | v0.3 |

## Out of scope

These stay out so the project stays small and does not compete with tools it depends on.

- Running a telemetry pipeline, proxy or storage backend. The OTel Collector and existing backends do that.
- Applying changes without human review. No auto-apply in any release.
- Reading paid SaaS usage (Datadog, New Relic) in the first releases. Community plug-ins can add it later.
- Billing integration with cloud invoices. Prices are user-set estimates.
- Machine learning or LLM-based decisions. Rules must be explainable from the evidence.

## Open questions

- [ ] Project name: check it is free on GitHub, CNCF and as a trademark (SigNoz already used "Observability Diet" for a talk).
- [ ] Build on prom-analytics-proxy and Perses metrics-usage for FR-4, or write our own query log reader? Depends on talking to Nicolas Takashi.
- [ ] Is the OTel Telemetry Policy spec stable enough to target in v0.2? GitHub shows the OTEP closed, Tero says merged.
- [ ] Language: Go fits the OTel and Prometheus ecosystem; confirm.
- [ ] Default usage window: 30 days, or longer for monthly reports and quarterly jobs?
- [ ] Who are the first 2 or 3 adopter teams to test the MVP?

Based on the research in Telemetry diet controller research.md.
