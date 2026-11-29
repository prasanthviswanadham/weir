# Writing a source plug-in

A source reads one backend or format and returns a `source.Batch`:

| Field | Meaning |
|---|---|
| `Items` | Inventory: metrics with series counts and a bounded series sample |
| `References` | Uses of metrics, with the labels each use depends on |
| `QueryEvents` | Ad-hoc query executions (incremental sources only) |
| `Coverage` | How many dashboards, alerts... were checked, shown as evidence |
| `Collector` | Collector configs (the `collector` source only) |
| `Warnings` | Non-fatal problems |

## In Go (compiled in)

```go
package mysource

import (
	"context"

	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
)

func init() { source.Register("mysource", New) }

type Options struct {
	URL      string `yaml:"url"`
	TokenEnv string `yaml:"tokenEnv"` // never accept an inline token
}

type src struct{ name string; opts Options }

func New(spec source.Spec, env source.Env) (source.Source, error) {
	var o Options
	if err := spec.Decode(&o); err != nil { // unknown fields are rejected
		return nil, err
	}
	return &src{name: spec.Name, opts: o}, nil
}

func (s *src) Name() string        { return s.name }
func (s *src) Type() string        { return "mysource" }
func (s *src) Phase() source.Phase { return source.PhaseSnapshot }

func (s *src) Collect(ctx context.Context, req source.Request) (*source.Batch, error) {
	b := &source.Batch{}
	ref := model.SourceRef{Kind: model.KindDashboard, Source: s.name, ID: "nb-42", Title: "Capacity notebook"}
	b.Count(model.KindDashboard, 1)
	// FromQuery parses PromQL and records which labels the query depends on.
	b.References = append(b.References, common.FromQuery(ref, `sum by (route) (rate(http_requests_total[5m]))`, promql.Options{})...)
	return b, nil
}
```

Then import the package in `internal/source/all/all.go`.

Rules for sources:

- Read-only. Never write to a backend.
- Credentials only through `tokenEnv`/`tokenFile` (see `internal/secret`).
- Return an error for a failed read, not an empty batch: a failure of a required
  source must block proposals.
- Prefer `common.FromQuery` over building `LabelUse` by hand. When a query cannot be
  parsed, it records a reference that conservatively uses everything.

## In any language (`exec`)

```yaml
sources:
  - type: exec
    name: notebooks
    command: ["python3", "scan_notebooks.py"]
    timeout: 2m
```

The program receives `WEIR_NOW`, `WEIR_SINCE` and `WEIR_WINDOW` and prints JSON:

```json
{
  "queries": [
    {"query": "sum by (team) (rate(jobs_total[1h]))", "kind": "dashboard", "id": "nb-1", "title": "Jobs notebook"}
  ],
  "coverage": {"dashboard": 1},
  "warnings": []
}
```

`queries` are parsed by Weir. `references`, `items` and `queryEvents` use the JSON
form of the types in `pkg/model`. Set `incremental: true` for programs that read
usage logs; they then run on the hourly collect schedule.
