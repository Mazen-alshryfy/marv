# CI — the workflow suite

Modelled on `mwpastore/bejazzler`'s suite (which is the working reference for
everything homelab-runner-based), adapted for Go. Agentic workflows are not
part of this suite (deferred).

## Shape

```
ci.yaml            when + inputs; no commands          (PR, push main, dispatch)
release.yaml       same reusables + publish            (release: published, dispatch)
audit.yaml         weekly advisory sweep               (cron Mon 06:17 UTC, dispatch)
  ├─ _build-test.yaml   fmt-check, vet, race tests, config validate
  ├─ _audit.yaml        govulncheck (reachable-vuln call graph)
  ├─ _container.yaml    buildx → cluster buildkitd, GHCR, provenance
  └─ _chart.yaml        helm lint/package/push, two version channels
.github/actions/setup-just/   pinned `just`, sha256-verified
justfile           the single definition of every command CI runs
```

Commands live in the **justfile**, not in workflows. A command written in both
places is a command that will drift; `just check` locally runs exactly what
`_build-test.yaml` runs.

## Runners

Everything is `runs-on: shire` — the marv scale set
(`homelab k8s/gitops/ci-marv/runners.yaml`), `maxRunners: 2`, containers mode
(dind) — with two deliberate exceptions:

- `cancel-superseded` (in `ci.yaml`) runs hosted on `ubuntu-24.04`: its whole
  job is cancelling PR runs that may be holding both shire slots, so it must
  not queue behind them.
- Jobs that need Go run **inside `golang:1.27-bookworm`**, the Dockerfile's
  builder: same toolchain as the shipped binary, and `-race` needs a C
  compiler the bare runner lacks.

`runs-on:` is always a literal, never an input default: Renovate's
`github-actions` manager only reads `jobs.<id>.runs-on`.

**Platform: linux/amd64 only** (repo policy, 2026-12). Builds pin
`platforms: linux/amd64`; the `just`/`helm` installers carry amd64 checksums
only and fail loudly on another arch.

## The required check

Require **`ci`** (the aggregate job in `ci.yaml`) in the ruleset — nothing
else. Conditional jobs would otherwise hang a docs-only PR; the aggregate
reports `failure` iff any dependency failed or was cancelled. `cancel-
superseded` is intentionally not among its needs.

Note (from memory, mwpastore/homelab): with a ruleset on `main`, PRs stacked
onto other branches are still evaluated against `main`'s rules, and only the
bottom PR of a stack merges with bypass.

## Images & chart

- Image: `ghcr.io/mwpastore/marv` only — no matrix, no `_images.yaml` job.
  The hoist trigger is a second image; until then a matrix job would spend a
  runner slot to emit a one-element list.
- The build targets the cluster's shared `buildkitd` over mTLS
  (`tcp://buildkitd.buildkit.svc:1234`); the scale set mounts the client
  cert at `/etc/buildkit-client`. The builder's store *is* the cache — no
  `cache-from/to` (measured upstream: GHA cache costs more than it saves on
  shire).
- Attestations: `attest: auto` gates on repo visibility, mirroring
  `actions/attest-build-provenance`'s own check (private repo + no GHE Cloud
  ⇒ skip rather than red). In-image BuildKit provenance + SBOM ship on every
  push regardless.
- Chart: `oci://ghcr.io/mwpastore/charts` (package `charts/marv`). Two
  channels, one recipe: continuous stamps `0.0.0-<commit-unix-time>.g<sha>`
  (the justfile is the *only* definition — local and CI agree on the same
  string; the form is load-bearing under Masterminds/semver ordering),
  release passes the tag's semver minus `v`, matching the images' tags so a
  release is one number. Chart `appVersion` (the Deployment's default image
  tag) maps release→version, continuous→`latest`, so a bare `helm install`
  always names a tag that exists.
- The chart job's checkout is the **only one that keeps credentials**
  (`fetch-depth: 0`, `persist-credentials: true`) because the recipe's
  off-main gate runs `git fetch origin main` + `merge-base`. Every other
  checkout: `persist-credentials: false`.
- **One-time setup:** GHCR grants a package no repository access implicitly.
  `ghcr.io/mwpastore/marv` and `charts/marv` need this repo added under
  *Manage Actions access* → Write, or the first push 403s (the chart job
  prints these steps into the summary when it happens).

## Pins

Actions are pinned to full commit SHAs with `# vX.Y.Z` comments — same pins as
bejazzler. Tools (`just` 1.58.0, `helm` 4.2.4) are version+sha256 pinned with
a matching-version guard; refresh commands are in the step comments.
`govulncheck` is double-pinned in the justfile's `audit` recipe (x/vuln
v1.1.4 + an x/tools bump because v1.1.4's bundled one panics on go1.27
stdlib — rationale in the recipe), verified via the Go module checksum
database. No arm64 pins exist — adding them is a
deliberate change, not an accident.

## Deliberate differences from bejazzler

- **No actions/cache**: marv's module graph is tens of MB; measure before
  caching (and container-mode HOME layout on ARC wants a proven setup first).
- **No `_images.yaml` matrix** (single image, see above).
- **No NuGet-style cache seeding** — that exists for bejazzler's agentic
  sandboxes; marv has no agentic workflows yet.
- **No migration-bundle or integration-service plumbing** (no DB in v1).

## Future work

- Ruleset on `main`: require `ci`; admin-update-only to match homelab.
- Renovate config (`docker`, `go`, `github-actions` managers) — the suite's
  comments already assume it reads `runs-on` and image literals.
- A `version` var in `cmd/marv` + Dockerfile `ARG APP_VERSION` ldflags stamp
  (ADR-0031 equivalent) — until then `_container.yaml` passes no build-args.
- golangci-lint if `vet`'s subset starts missing things.
- Agentic workflows (issue-triage / pr-review style) when the kit is ported.
