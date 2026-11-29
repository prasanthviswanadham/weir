# Contributing to Weir

Thanks for helping. Weir is Apache-2.0 and has no paid tier.

## Developer Certificate of Origin

Every commit must be signed off (`git commit -s`). This certifies the
[Developer Certificate of Origin](https://developercertificate.org/): that you
wrote the change or have the right to submit it under the project license.
CI rejects pull requests with unsigned commits.

## Ground rules

- **Safety first.** Changes to guardrails (`internal/guard`), PromQL usage
  extraction (`internal/promql`) or the invariance checker need tests that show
  the conservative behaviour: when in doubt, a label is used and a rule is blocked.
- **No code copied from AGPL projects** (for example `mimirtool`). Study the
  approach, write our own.
- **No label values in evidence, reports or PR bodies** unless the user has turned
  on `evidence.showLabelValues`.
- Open an issue before large changes, especially new plug-in interfaces.

## Building

```bash
make all        # vet, test, build
make lint       # needs golangci-lint v2
```

## Adding a source

1. Create `internal/source/<name>/` with a type that implements `source.Source`.
2. Register it in an `init()` with `source.Register("<type>", factory)`.
3. Import it in `internal/source/all/all.go`.
4. Decode options with `spec.Decode(&opts)`. Unknown fields are rejected, and so are
   inline secrets: use `tokenEnv` / `tokenFile`.
5. Add tests with an `httptest` server or fixtures under `testdata/`.

Sources in other languages can use the `exec` source: any program that prints a
JSON batch on stdout. See `docs/plugins.md`.
