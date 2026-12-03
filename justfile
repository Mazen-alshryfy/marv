# marv task runner.
#
# This file is the single definition of how marv is built, tested, audited and
# packaged. CI calls these recipes; it defines no commands of its own. A
# command written in both places is a command that will drift.
#
#   mise install          # Go toolchain (mise.toml)
#   just                  # list recipes
#
# CI note: `test` needs a C compiler for -race, and `audit` builds
# govulncheck; the CI jobs therefore run inside the Dockerfile's
# golang:1.27-bookworm builder, so tests and the shipped binary share a
# toolchain.

set shell := ["bash", "-euo", "pipefail", "-c"]

artifacts := "artifacts"

# List recipes.
default:
    @just --list

# ----------------------------------------------------------------------------- build

# Compile everything without producing a run binary.
build:
    go build ./...

# Static analysis. `go test` runs a vet subset over test files; this covers
# every package fully, as it did before the justfile existed.

# Static analysis over every package (full analyzers, not go test's subset).
vet:
    go vet ./...

# Check formatting without rewriting files. Prints the diff and fails.
fmt-check:
    @unformatted=$(gofmt -l .); \
    if [ -n "$unformatted" ]; then \
        echo "These files need gofmt:"; \
        echo "$unformatted"; \
        gofmt -d $unformatted | head -100; \
        exit 1; \
    fi
    @echo "formatting clean"

# Run the full test suite with the race detector (needs a C compiler, see
# header). Output is kept in artifacts/ for the CI summary.
#
# The grep at the end is a zero-tests guard, ported from bejazzler's
# `--zero-tests-policy strict`. `go test ./...` exits 0 when nothing runs --
# every package reporting `[no test files]` is a green build that tested
# nothing, which reads as coverage and is not. Requiring at least one `ok` /
# `FAIL` result line makes a silently-empty suite red.

# Run the race-enabled suite; zero-tests guarded; log kept in artifacts/.
test:
    @mkdir -p {{ artifacts }}/test
    go test -race ./... 2>&1 | tee {{ artifacts }}/test/go-test.log
    @if ! grep -Eq '^(ok|FAIL)[ \t]' {{ artifacts }}/test/go-test.log; then \
        echo "ZERO TESTS RAN: 'go test ./...' exited 0 without a single result line."; \
        exit 1; \
    fi

# Validate the reference config with placeholder env vars. The same command
# CI runs; a config that will not load in CI will not load in the cluster.
validate-config:
    go run ./cmd/marv -validate -allow-missing-env -config configs/real-world.yaml

# Everything a pre-push check should be.
check: fmt-check vet test validate-config

# Static analysis of the workflow suite itself, so the "actionlint clean"
# claim stays true without anyone remembering. The version is pinned here
# and CI calls this recipe (ci.yaml's lint job), so local and CI agree.
# .github/actionlint.yaml declares the self-hosted runner labels.
#
# Two things this recipe refuses to leave to chance:
#   * shellcheck must be on PATH. actionlint only checks `run:` scripts when
#     it finds one and SKIPS THAT PASS SILENTLY otherwise, so a machine
#     without it would lint less and still print "clean". Pinned at 0.11.0 in
#     mise.toml (local) and in ci.yaml's lint job (CI).
#   * every `image:` / `FROM` that names the golang toolchain must carry the
#     SAME digest. The pin lives in four places (Dockerfile builder,
#     _build-test, _audit, the lint job); a bump that misses one silently
#     ends "tests and the shipped binary share a toolchain".

# Lint the workflows (actionlint + shellcheck) and the golang digest lockstep.
lint-workflows actionlint-version="v1.7.12":
    #!/usr/bin/env bash
    set -euo pipefail
    if ! command -v shellcheck >/dev/null; then
        echo "shellcheck is not on PATH: actionlint would silently skip every run: script."
        echo "Install the pinned one (mise install) and re-run."
        exit 1
    fi
    refs="$(grep -rhE '^[[:space:]]*(image:|FROM)[[:space:]]+golang:' Dockerfile .github/workflows \
        | grep -oE 'golang:[^[:space:]]+' | sort -u)"
    if [ "$(grep -c . <<<"${refs}")" -ne 1 ] || [[ "${refs}" != *@sha256:* ]]; then
        echo "The golang toolchain image must be ONE digest-pinned reference everywhere; found:"
        echo "${refs:-<none>}"
        grep -rnE '^[[:space:]]*(image:|FROM)[[:space:]]+golang:' Dockerfile .github/workflows || true
        exit 1
    fi
    echo "golang image lockstep: ${refs}"
    go run github.com/rhysd/actionlint/cmd/actionlint@{{ actionlint-version }}

# ------------------------------------------------------------------------------ audit

# Report vulnerabilities in dependencies that are actually REACHABLE from the
# code -- govulncheck is call-graph-aware, so an advisory on an unreachable
# package function is reported as such rather than drowning the real finding.
#
# The version is pinned HERE, and only here: CI calls this recipe, so a local
# audit and a CI audit are the same tool version. golang.org/x/vuln ships no
# binary release assets to checksum-pin; `go install <pkg>@<version>` is
# verified against the Go module checksum database instead, which is a
# stronger guarantee than a GitHub release tarball's (it covers the exact
# module bytes, and a tampered proxy fails every machine's sum check).

# Report dependency vulnerabilities reachable from our code (govulncheck).
audit vuln-version="v1.1.4" tools-version="v0.53.0":
    #!/usr/bin/env bash
    set -euo pipefail
    # WHY a scratch build instead of `go install ...@version`:
    # govulncheck v1.1.4 (the newest release) pins golang.org/x/tools
    # v0.29.0, whose SSA builder panics on go1.27 stdlib syntax
    # (`panic: unexpected expr: *ast.KeyValueExpr`) -- a bare go install
    # dies before it scans anything. This builds the SAME govulncheck source
    # with x/tools bumped to a release that understands the current
    # toolchain. Both versions are pinned: x/vuln is the scanner, x/tools is
    # the lens it reads the program through. `go get` still verifies both
    # against the module checksum database, which is a stronger guarantee
    # than a GitHub release tarball's sha256 (it covers the exact module
    # bytes, and a tampered proxy fails every machine's sum check).
    # When x/vuln ships a release whose x/tools works on the CI toolchain,
    # this recipe collapses back to a single `go install`.
    scratch="$(mktemp -d)"
    trap 'rm -rf "${scratch}"' EXIT
    (
        cd "${scratch}"
        go mod init govulncheck-build >/dev/null
        go get golang.org/x/vuln/cmd/govulncheck@{{ vuln-version }}
        go get golang.org/x/tools@{{ tools-version }}
        go build -o govulncheck golang.org/x/vuln/cmd/govulncheck
    )
    "${scratch}/govulncheck" ./...

# ------------------------------------------------------------------------------ chart

# Package the Helm chart with a real version and (optionally) push it to GHCR
# as an OCI artifact at oci://ghcr.io/mwpastore/charts. This recipe is the
# single definition of the stamp, of the release gate, and of the push, so the
# version a local render produces and the version CI produces for the same
# commit are the SAME STRING.
#
# THE DEFAULT VERSION'S SHAPE IS LOAD-BEARING. Helm and Flux both select
# versions with Masterminds/semver, where a numeric prerelease identifier
# ALWAYS sorts below an alphanumeric one, so:
#   * a bare short SHA does not order chronologically at all;
#   * the FIRST identifier must be numeric and monotonic -- the commit's own
#     unix time is both, and unlike a CI run number is reproducible from the
#     commit alone, which is what lets local and CI agree;
#   * the SHA carries a `g` prefix, git-describe style, so an all-digit short
#     SHA can never land as a numeric identifier with a leading zero, which
#     Masterminds rejects outright;
#   * the abbreviation length is FIXED at 12 (`--short=12`), because git's
#     default is to scale it to the object count of the local repository:
#     a long-lived laptop clone may print 8 where CI's fresh clone prints 7,
#     and two renderings of one commit would then be two different versions
#     -- destroying the same-string property this recipe exists to guarantee.
# The matching Helm/Flux constraint for the continuous channel is
# `>=0.0.0-0 <0.0.1`.
#
# APP_VERSION doubles as the image tag in charts/marv/templates/deployment.yaml
# (`{{ .Values.image.tag | default .Chart.AppVersion }}`), so it must name a
# tag that actually exists when someone installs the chart, and one that
# cannot silently mean something else later:
#   * release versions match the images' `{{version}}` tag (docker/
#     metadata-action strips the `v`, and we do too);
#   * the continuous channel maps to `sha-<full sha>` -- the immutable tag
#     container-publish pushes for the very commit it stamps, before
#     chart-publish runs. NOT `latest`: with the chart's `pullPolicy:
#     IfNotPresent`, a node holding an old `latest` would not pull the new
#     one on `helm upgrade`, and a chart version documented as a commit
#     would not even identify the image it runs.
# GitOps overlays pin image.tag explicitly; this default is what a bare
# `helm install` of a downloaded chart gets. (A local dry run from an
# unbuilt commit names a `sha-` tag that does not exist yet -- the
# off-main gate already refuses to publish that case, and the tarball
# itself renders fine.)
#
# CHART_PUSH=0 stops at the packaged tarball -- CI's dry-run affordance, and
# the way to check a chart builds without touching the registry.
#
# ALLOW_OFFMAIN=1 skips the dirty-tree and is-on-origin/main refusals below.
# It exists for deliberate bring-up and release-branch pushes only -- see the
# gate. It is never a way to get a stuck run green.

# Lint, gate, package and (unless CHART_PUSH=0) push the Helm chart.
publish-chart version=("0.0.0-" + `git show -s --format=%ct HEAD` + ".g" + `git rev-parse --short=12 HEAD`):
    #!/usr/bin/env bash
    set -euo pipefail
    # The version names a commit, so the tree being packaged must BE that
    # commit. Two ways that goes wrong, both seen in practice upstream:
    # publishing from a branch names a commit CI never built images for, and
    # publishing from a dirty tree stamps content the named commit does not
    # contain. ALLOW_OFFMAIN=1 overrides both, for callers that state why.
    git fetch -q origin main
    if [ "${ALLOW_OFFMAIN:-}" != "1" ]; then
        if [ -n "$(git status --porcelain)" ]; then
            echo "Working tree is dirty: the chart would carry content its version does not name."
            echo "Commit first, or run with ALLOW_OFFMAIN=1 if you really mean it."
            exit 1
        fi
        if ! git merge-base --is-ancestor HEAD origin/main; then
            echo "HEAD is not on origin/main: the chart would name a commit with no matching images."
            echo "Merge first, or run with ALLOW_OFFMAIN=1 if you really mean it."
            exit 1
        fi
    fi
    helm lint charts/marv
    case "{{ version }}" in
        0.0.0-*) app_version="sha-$(git rev-parse HEAD)" ;;
        *)       app_version="{{ version }}" ;;
    esac
    mkdir -p {{ artifacts }}
    helm package charts/marv --version "{{ version }}" --app-version "$app_version" --destination {{ artifacts }}
    # Re-running the same commit re-stamps the same version and `helm push`
    # overwrites the OCI tag. That is deliberate: the version is a function of
    # the commit, so the only thing an overwrite can replace is a
    # byte-identical render of the same tree.
    if [ "${CHART_PUSH:-1}" = "0" ]; then
        echo "CHART_PUSH=0: packaged {{ artifacts }}/marv-{{ version }}.tgz, not pushing."
    else
        helm push "{{ artifacts }}/marv-{{ version }}.tgz" oci://ghcr.io/mwpastore/charts
    fi
