# CI — the workflow suite

Modelled on `mwpastore/bejazzler`'s suite (which is the working reference for
everything homelab-runner-based), adapted for Go. Agentic workflows are not
part of this suite (deferred).

## Shape

```
ci.yaml            when + inputs; no commands          (PR, push main, dispatch)
release.yaml       preflight gate + same reusables + publish  (release: published, dispatch)
audit.yaml         weekly advisory sweep               (cron Mon 06:17 UTC, dispatch)
  ├─ _build-test.yaml   fmt-check, vet, race tests, config validate
  ├─ _audit.yaml        govulncheck (reachable-vuln call graph)
  ├─ _container.yaml    buildx → cluster buildkitd, GHCR, provenance
  └─ _chart.yaml        helm lint/package/push, two version channels
.github/actions/setup-just/   pinned `just`, sha256-verified
justfile           the single definition of every command CI runs (incl. lint-workflows)
```

Commands live in the **justfile**, not in workflows. A command written in both
places is a command that will drift; `just check` locally runs exactly what
`_build-test.yaml` runs, and `just lint-workflows` is what the `lint` job runs.

## Runners

Everything is `runs-on: shire` — the marv scale set
(`homelab k8s/gitops/ci-marv/runners.yaml`), `maxRunners: 2`, containers mode
(dind) — with two deliberate exceptions:

- `cancel-superseded` (in `ci.yaml`) runs hosted on `ubuntu-24.04`: its whole
  job is cancelling PR runs that may be holding both shire slots, so it must
  not queue behind them.
- Jobs that need Go run **inside the digest-pinned `golang:1.27-bookworm`**,
  the Dockerfile's builder: same toolchain as the shipped binary, and `-race`
  needs a C compiler the bare runner lacks. Layer pulls go through the scale
  set's registry mirror (`homelab gitops/registry-mirror`), so the image is
  not a cold Docker Hub pull.

`runs-on:` is always a literal, never an input default: Renovate's
`github-actions` manager only reads `jobs.<id>.runs-on`.

**Platform: linux/amd64 only** (repo policy, 2026-12). Builds pin
`platforms: linux/amd64`; the `just`/`helm` installers carry amd64 checksums
only and fail loudly on another arch.

Multi-line `run:` blocks inside container jobs must declare `shell: bash`:
the ARC container-job default resolves to dash, which has no `pipefail`
(observed live: `set: Illegal option -o pipefail`).

## The required check

Require **`CI`** — the aggregate job's name is what GitHub reports as the
check context, and ruleset matching is exact; requiring `ci` would wait on a
check that never arrives. Nothing else is required. Conditional jobs would
otherwise hang a docs-only PR; the aggregate reports `failure` iff any
dependency failed or was cancelled — `lint` included, since a red workflow
file should block. The only job deliberately outside its `needs` is
`cancel-superseded`: its failure merely leaves a redundant run to finish,
which must not turn an otherwise-green CI red.

Ruleset behaviour worth knowing (observed on the `mwpastore/homelab`
`main` ruleset): when a ruleset protects `main`, every PR in a chained stack
(PR onto PR onto `main`) is evaluated against `main`'s rules, so PRs whose
base is a stack branch show `mergeable_state=blocked`; and the API supports
bypass-merging only the bottom PR of a stack, never the whole stack at once
(`merge-async` with `bypass_rules`).

## Images & chart

- Image: `ghcr.io/mwpastore/marv` only — no matrix, no `_images.yaml` job.
  The hoist trigger is a second image; until then a matrix job would spend a
  runner slot to emit a one-element list.
- The build targets the cluster's shared `buildkitd` over mTLS
  (`tcp://buildkitd.buildkit.svc:1234`). The scale set mounts the client
  certificate at `/etc/buildkit-client` and the remote driver reads the PEMs
  **as file paths** via buildx `driver-opts` (`cacert`/`cert`/`key`) — the
  key never enters `GITHUB_ENV`, and cert-manager rotations apply to the
  next build with no workflow involvement. The builder's store *is* the
  cache — no `cache-from/to` (measured upstream: GHA layer cache costs more
  than it saves on shire).
- Attestations: `attest: auto` gates on repo visibility, mirroring
  `actions/attest-build-provenance`'s own check (private repo + no GHE Cloud
  ⇒ skip rather than red). In-image BuildKit provenance + SBOM ship on every
  push regardless.
- Chart: `oci://ghcr.io/mwpastore/charts` (package `charts/marv`). Two
  channels, one recipe: continuous stamps `0.0.0-<commit-unix-time>.g<12-char-sha>`
  (the justfile is the *only* definition — local and CI agree on the same
  string; the fixed `--short=12` matters because git's default abbrev length
  scales with the local object count; the form is load-bearing under
  Masterminds/semver ordering), release passes the tag's semver minus `v`,
  matching the images' tags so a release is one number. Chart `appVersion`
  (the Deployment's default image tag) maps release→version,
  continuous→`sha-<full sha>` — an immutable tag `container-publish` pushed
  for the same commit minutes earlier. Not `latest`: with the chart's
  `pullPolicy: IfNotPresent` a node holding an old `latest` would not pull
  the new one, and a commit-stamped chart would not identify its image.
- The chart job's checkout is the **only one that keeps credentials**
  (`fetch-depth: 0`, `persist-credentials: true`) because the recipe's
  off-main gate runs `git fetch origin main` + `merge-base`. Every other
  checkout: `persist-credentials: false`.
- **Package creation:** a GHCR package that CI creates with its
  `GITHUB_TOKEN` push is linked to the repository and gets Actions access
  automatically — let the first CI push create both packages. A `403` on a
  *pre-existing* package (created earlier by a hand push under a PAT — how
  the equivalent chart package came to be on bejazzler) means one click: the
  package's *Manage Actions access* → add this repo → Write. The chart job
  prints these steps into its summary when that failure happens.

## Release dispatch semantics

`release.yaml` publishes on `release: published` only, with two dispatch
affordances guarded by the `preflight` job:

- `push` defaults **false**; a dispatched push is honoured **only from
  `main`** (off-main it is downgraded to a dry run with a loud notice — an
  off-main continuous stamp would outrank main's tip under the Flux
  constraint and hijack "newest").
- `push: true` + explicit `chart-version` on dispatch is refused outright:
  without a tag no image set can match that chart.
- Release tags are semver-validated in `preflight`, **before** anything
  publishes — a malformed tag must not leave a pushed image that no chart
  names.

## Pins

Actions are pinned to full commit SHAs with `# vX.Y.Z` comments — same pins
as bejazzler. Container images (`golang:1.27-bookworm`, distroless
`nonroot`) are digest-pinned in both the workflows and the Dockerfile —
Renovate's `docker` manager bumps them. Tools (`just` 1.58.0, `helm` 4.2.4)
are version+sha256 pinned with a matching-version guard; refresh commands are
in the step comments. `shellcheck` (0.11.0) is sha256-pinned in the `lint` job
and version-pinned in `mise.toml`; `just lint-workflows` refuses to run
without it (actionlint otherwise skips `run:` scripts silently) and also
fails unless every golang `image:`/`FROM` carries one identical digest.
`actionlint` (v1.7.12) and `govulncheck` are
version-pinned in the justfile recipes CI calls; govulncheck additionally
pins an x/tools bump because x/vuln v1.1.4's bundled one panics on go1.27
stdlib — rationale in the recipe, verification via the Go module checksum
database. No arm64 pins exist — adding them is a deliberate change, not an
accident.

## Deliberate differences from bejazzler

- **No actions/cache**: marv's module graph is tens of MB; measure before
  caching (and container-mode HOME layout on ARC wants a proven setup first).
- **No `_images.yaml` matrix** (single image, see above).
- **No agentic-sandbox cache pre-warming** — that exists to feed
  bejazzler's agent sandboxes; marv has no agentic workflows yet.
- **No migration-bundle or integration-service plumbing** (no DB in v1).

## Future work

- Ruleset on `main`: require the `CI` check; admin-update-only to match
  homelab.
- Renovate config (`docker`, `go`, `github-actions` managers) — the suite's
  comments already assume it reads `runs-on` and the digest pins.
- A `version` var in `cmd/marv` + Dockerfile `ARG APP_VERSION` ldflags stamp
  so the binary can self-report its build — until then `_container.yaml`
  passes no build-args.
- golangci-lint if `vet`'s subset starts missing things.
- Agentic workflows (issue-triage / pr-review style) when the kit is ported.
