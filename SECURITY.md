# Security policy

Weir holds read credentials for telemetry backends and write access to one
config repository, so we treat security reports as a priority.

## Reporting a vulnerability

Please report privately through GitHub's "Report a vulnerability" (Security
Advisories) on this repository. Do not open a public issue. We aim to acknowledge
within 3 working days.

## Design commitments

- Read-only access to backends and the Kubernetes API (no write verbs in the chart).
- Credentials only by reference (environment variables or files), never inline.
- No label values in evidence, reports or pull requests by default.
- Weir never applies changes to a live collector. Every change goes through a pull request.
- Releases are signed with cosign and ship an SBOM.
