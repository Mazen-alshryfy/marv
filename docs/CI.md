# CI — the workflow suite

The workflow suite for marv on the homelab runners. Agentic workflows are not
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
scripts/           the single definition of every command CI runs
  ├─ check.sh           fmt, vet, test, config (all four with no arguments)
  ├─ audit.sh           pinned govulncheck scratch build + scan
  ├─ lint.sh            actionlint, shellcheck, golang digest lockstep
  └─ publish-chart.sh   chart stamp, off-main gate, package, push
```

Commands live in **`scripts/`**, not in workflows. A command written in both
places is a command that will drift; `scripts/check.sh` locally runs exactly
what `_build-test.yaml` runs, and `scripts/lint.sh` is what the `lint` job
runs. Plain bash, no task runner to install.

## Runners

Everything is `runs-on: shire` — the marv scale set
(`homelab k8s/gitops/ci-marv/runners.yaml`), `maxRunners: 2`, containers mode
(dind) — with two deliberate exceptions (plus `fork-pr`, below):

- `cancel-superseded` (in `ci.yaml`) runs hosted on `ubuntu-24.04`: its whole
  job is cancelling PR runs that may be holding both shire slots, so it must
  not queue behind them.
- Jobs that need Go run **inside the digest-pinned `golang:1.27-bookworm`**,
  the Dockerfile's builder: same toolchain as the shipped binary, and `-race`
  needs a C compiler the bare runner lacks. Layer pulls go through the scale
  set's registry mirror (`homelab gitops/registry-mirror`), so the image is
  not a cold Docker Hub pull.

Pull requests from forks never reach shire. `changes` and `ci` are both
conditioned on the PR head living in this repository, and every job that
touches a PR head hangs off `changes`, so on a fork PR the whole suite skips
and the hosted `fork-pr` job fails with an explanation instead (failing, so
that an untested PR is not green). To get a CI result for a fork's change, a
maintainer reviews it and pushes it to a branch here. A new job that runs on
`pull_request` must either gate on a `needs.changes.outputs.*` value (empty when
`changes` is skipped) or carry the same condition itself.

`runs-on:` is always a literal, never an input default: Renovate's
`github-actions` manager only reads `jobs.<id>.runs-on`.

**Platforms:** CI runners (`shire`) and their tool installers (`helm`,
`shellcheck`) are **linux/amd64 only** — the installers verify amd64
tarballs and fail loudly on another arch. The container image ships
multi-arch (**`linux/amd64,linux/arm64`**), cross-compiled natively by Go
(`FROM --platform=$BUILDPLATFORM`, `CGO_ENABLED=0`) on the amd64
`buildkitd` with no QEMU or arm64 builder needed. Before pushing,
`_container.yaml` exports each platform's final stage and asserts that
`/usr/local/bin/marv`'s ELF `e_machine` header matches the target arch
(catching regressions such as adding defaults to `ARG TARGETOS`/`TARGETARCH`,
which would otherwise silently ship an amd64 binary in the arm64 image).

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
(`merge-async` with `bypass_rules`). That is one reason `pull_request` has no
`branches` filter: a stacked PR runs CI against its own base, so the required
`CI` check reports on it instead of never arriving.

Two caveats for stacked PRs:

- **A retargeted PR keeps its old check.** The path filter diffs a stacked PR
  against its feature-branch base, and retargeting it to `main` sends
  `pull_request: edited`, which `ci.yaml` deliberately does not run on (it
  would also run on every title or description edit). So a stacked PR that
  only touched `docs/` on top of a code-changing base has a green `CI` that
  skipped `build-test`, and keeps it after being retargeted to `main` (or
  after its base was squash-merged) until the next push. When the `main`
  ruleset is turned on, also enable **Require branches to be up to date
  before merging**, or that stale check satisfies the rule.
- **A merge into a feature branch cancels nothing.** `cancel-superseded` runs
  only on a push to `main`. If a stacked PR is merged into its feature-branch
  base while its own run is in flight, that run finishes alongside the base
  PR's new one, each holding a runner slot.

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
  cache — no `cache-from/to` (measured: a GHA layer cache costs more
  than it saves on shire).
- Attestations: `attest: auto` gates on repo visibility, mirroring
  `actions/attest-build-provenance`'s own check (private repo + no GHE Cloud
  ⇒ skip rather than red). In-image BuildKit provenance + SBOM ship on every
  push regardless.
- Chart: `oci://ghcr.io/mwpastore/charts` (package `charts/marv`). Two
  channels, one script: continuous stamps `0.0.0-<commit-unix-time>.g<12-char-sha>`
  (`scripts/publish-chart.sh` is the *only* definition — local and CI agree on the same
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
  (`fetch-depth: 0`, `persist-credentials: true`) because the script's
  off-main gate runs `git fetch origin main` + `merge-base`. Every other
  checkout: `persist-credentials: false`.
- **Package creation:** a GHCR package that CI creates with its
  `GITHUB_TOKEN` push is linked to the repository and gets Actions access
  automatically — let the first CI push create both packages. A `403` on a
  *pre-existing* package (created earlier by a hand push under a PAT, the
  usual way one comes to exist during bring-up) means one click: the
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

Actions are pinned to full commit SHAs with `# vX.Y.Z` comments. Container images (`golang:1.27-bookworm`, distroless
`nonroot`) are digest-pinned in both the workflows and the Dockerfile. `helm` is version-pinned in the `helm-version` input default; the tarball is GPG-verified at install time against the signature published on the GitHub release, trusting only the keyring vendored at `.github/helm-release-keyring.asc`, and the installed binary must report the pinned version. `shellcheck` is version-pinned twice —
`mise.toml` and the `lint` job's `SHELLCHECK_VERSION` — and its tarball is verified in the install step against the GitHub release API's sha256 digest field (no checksum in the repo to refresh; the step comment carries the threat model); `scripts/lint.sh` refuses to run
without it (actionlint otherwise skips `run:` scripts silently). It also
fails unless every golang `image:`/`FROM` carries one identical digest; unless
go.mod's `go` directive, `mise.toml`'s `go` and the running toolchain's
`go env GOVERSION` (in CI, the lint job's golang image) are one version; and
unless `mise.toml`'s shellcheck matches the `lint` job's `SHELLCHECK_VERSION`.
`actionlint` (v1.7.12) and `govulncheck` are
version-pinned in the scripts CI calls; govulncheck additionally
pins an x/tools bump because x/vuln v1.1.4's bundled one panics on go1.27
stdlib — rationale in the script, verification via the Go module checksum
database. No arm64 runner-tool pins exist — adding them is a deliberate
change, not an accident (the `shire` runners are amd64; the shipped
container image cross-compiles `linux/arm64` from amd64). `go` is exact in
both places it is a version rather than an image:
go.mod's directive and `mise.toml`'s tool pin, so a workstation cannot build
with a toolchain no CI job runs — and `scripts/lint.sh` checks that, since
the image reference (`1.27-bookworm@sha256:…`) does not show its patch release.

shellcheck needs no hand move: both version strings ride one Renovate PR
(the `shellcheck` group, below) and the install step verifies the tarball
against GitHub's own release API digest, so the PR is green as written.
`scripts/lint.sh` checks that the two version strings agree.

The one hand-maintained trust artifact is the helm keyring:
`.github/helm-release-keyring.asc` is re-exported from helm/helm's `KEYS`
file at the pinned tag — the command is in the `Install helm` step comment —
when upstream adds or revokes a maintainer key (about 3 times in 5 years),
or when the expired and revoked keys in it should finally age out. Until it
is rotated, upstream revocations are invisible to CI; expiry is enforced,
from the vendored self-certifications.

## Dependency updates (Renovate)

`renovate.json` in the repo root is the whole configuration, and the Renovate
that reads it is the self-hosted one in mwpastore/homelab — so the repo still
needs a `RenovateJob` there (`k8s/gitops/renovate/job/renovatejob.yaml`,
`discoveryFilters: [mwpastore/marv]`, the same `requireConfig: "required"` the
other jobs use) before anything scans marv. Managers are allow-listed: `gomod`,
`github-actions`, `dockerfile`, `mise`, plus five `custom.regex` pins: the
three versions the scripts carry, helm's `helm-version` default in
`_chart.yaml`, and shellcheck's `SHELLCHECK_VERSION` env in `ci.yaml`. `helm-values` is off on purpose —
`charts/marv/values.yaml`'s `image.tag` is empty by design and filled from
`.Chart.AppVersion`, which CI stamps per build.

Measured on renovate:45.14.1 with a local `--dry-run` (full lookups): the
`dockerfile` manager takes the Dockerfile `FROM`s, while the three workflow
`container:` `image:` lines belong to the `github-actions` manager as depType
`container`. Hence the Actions group matches depTypes (`action`, `uses-with`)
rather than the manager — otherwise a toolchain bump would be split across two
PRs and `scripts/lint.sh`'s lockstep check would fail the one that lands second.
Tested by pinning all four references to an older `golang:1.26-bookworm`, and
go.mod's directive and mise's `go` to 1.26.0, in a scratch copy: one branch
(`renovate/golang-toolchain`) carrying all six updates. The directive needs
`rangeStrategy: "bump"` for that — Renovate reads `go 1.26.0` as a minimum
(`^1.26.0`) and by default leaves it alone for any release in range.

| Pin | Moved by | Notes |
|---|---|---|
| go.mod direct requires | Renovate, group `go modules` | minor/patch; a major is its own PR (import path moves). `// indirect` requires are left disabled (Renovate's default for them) and move with the direct ones; `gomodTidy` runs after every update |
| action SHAs + `# vX.Y.Z` | Renovate, group `GitHub Actions` | `helpers:pinGitHubActionDigests` adds a SHA to any that lack one |
| `golang` tag+digest (4 sites), `go` directive (go.mod) + `go` (mise.toml) | Renovate, group `golang toolchain` | one PR, because lint.sh refuses a split; the image's patch release and the two version strings come from different lookups, so lint.sh may hold the PR red until a later run brings the other half |
| distroless `nonroot`, BuildKit `# syntax` | Renovate, group `base images` | distroless moves by digest only — `nonroot` is not a version |
| `actionlint`, `govulncheck`, `x/tools` in `scripts/`, `helm` in `_chart.yaml` | Renovate, group `CI tool pins` | the first three are looked up and fetched through the module proxy, so the checksum DB verifies them; helm's tarball is GPG-verified at install time (signature from the GitHub release, keys from the keyring vendored at `.github/helm-release-keyring.asc`), so no in-repo checksum can go stale. `minimumReleaseAge: 3 days`, like the Actions group, since the PR's own CI runs the new release |
| `shellcheck` ×2 (mise.toml + `lint` job) | Renovate, group `shellcheck` | one PR moves both version strings (the `mise` manager and a `custom.regex` on ci.yaml's env, paired by `matchPackageNames: koalaman/shellcheck` — their depNames differ, their packageName does not); the install step verifies the tarball against GitHub's release API digest, so no checksum lives in the repo. `minimumReleaseAge: 3 days`, like the CI tool pins: the PR's own CI runs the new release, and shellcheck's verification is weaker than sumdb or a vendored keyring. PR is green as written |

Nothing is held behind dashboard approval any more: the last such pin
(shellcheck, with helm before it) now moves in ordinary green PRs, because
neither install step trusts an in-repo checksum — helm by GPG signature,
shellcheck by GitHub's release API digest.

Measured with renovate 45.14.1: shellcheck is found twice — by the `mise`
manager in `mise.toml` and by the `custom.regex` manager in `ci.yaml` — both
resolving packageName `koalaman/shellcheck` on the `github-releases`
datasource (`--platform=local` with `--dry-run=extract`, and a full local
dry-run in which both updates land on the one branch `renovate/shellcheck`). helm is found by the `custom.regex`
manager in `_chart.yaml` as `helm/helm`, datasource `github-releases`, in
the full `--dry-run` -- and a new release there now opens an ordinary PR
for the `helm-version` default.

Nothing is automerged, and the whole config is scheduled `on monday` (UTC) —
every group, a lone module major, anything else — with `prHourlyLimit: 0` so
one Monday run can open all of them (the default of 2 per hour would not). So
the job must run on Mondays (a schedule outside its run window never fires), and it
wants `dockerMaxPages: 10` like homelab's: hub.docker.com answers 403 on page 11
of `library/golang`'s tag list, and digest lookups succeed under that cap.

## Deliberately left out

- **No actions/cache**: marv's module graph is tens of MB; measure before
  caching (and container-mode HOME layout on ARC wants a proven setup first).
- **No `_images.yaml` matrix** (single image, see above).
- **No agentic-sandbox cache pre-warming** — marv has no agentic workflows
  yet.
- **No migration-bundle or integration-service plumbing** (no DB in v1).

## Future work

- Ruleset on `main`: require the `CI` check and require branches to be up to
  date before merging (see the stacked-PR caveats under "The required
  check"); admin-update-only to match homelab.
- The marv `RenovateJob` in mwpastore/homelab, so `renovate.json` actually gets
  read (see Dependency updates).
- A `version` var in `cmd/marv` + Dockerfile `ARG APP_VERSION` ldflags stamp
  so the binary can self-report its build — until then `_container.yaml`
  passes no build-args.
- golangci-lint if `vet`'s subset starts missing things.
- Agentic workflows (issue-triage / pr-review style) when the kit is ported.
