#!/usr/bin/env bash
# Static analysis of the CI suite itself: the workflows (actionlint), every
# shell script they run (shellcheck), and the golang image pin.
#
# The actionlint version is pinned here and CI calls this script (ci.yaml's
# lint job), so local and CI agree. .github/actionlint.yaml declares the
# self-hosted runner labels.
#
# Two things this script refuses to leave to chance:
#   * shellcheck must be on PATH. actionlint only checks `run:` scripts when
#     it finds one and SKIPS THAT PASS SILENTLY otherwise, so a machine
#     without it would lint less and still print "clean". Pinned in
#     mise.toml (local) and in ci.yaml's lint job (CI).
#   * every `image:` / `FROM` that names the golang toolchain must carry the
#     SAME digest. The pin lives in four places (Dockerfile builder,
#     _build-test, _audit, the lint job); a bump that misses one silently
#     ends "tests and the shipped binary share a toolchain". go.mod's `go`
#     directive and mise.toml's `go` must name that image's Go release.
#   * shellcheck's two pins (mise.toml, ci.yaml) must agree.
set -euo pipefail
cd "$(dirname "$0")/.."

actionlint_version="${ACTIONLINT_VERSION:-v1.7.12}"

if ! command -v shellcheck >/dev/null; then
    echo "shellcheck is not on PATH: actionlint would silently skip every run: script."
    echo "Install the pinned one (mise install) and re-run."
    exit 1
fi

golang_ref_re='^[[:space:]]*(image:|FROM([[:space:]]+--platform=[^[:space:]]+)?)[[:space:]]+golang:'
refs="$(grep -rhE "${golang_ref_re}" Dockerfile .github/workflows \
    | grep -oE 'golang:[^[:space:]]+' | sort -u)"
if [ "$(grep -c . <<<"${refs}")" -ne 1 ] || [[ "${refs}" != *@sha256:* ]]; then
    echo "The golang toolchain image must be ONE digest-pinned reference everywhere; found:"
    echo "${refs:-<none>}"
    grep -rnE "${golang_ref_re}" Dockerfile .github/workflows || true
    exit 1
fi
echo "golang image lockstep: ${refs}"

# The same toolchain, three more ways: go.mod's `go` directive, mise.toml's
# `go` pin, and the compiler running this script. In CI that compiler is the
# lint job's digest-pinned golang image (GOTOOLCHAIN=local there), so this is
# where the image's patch release -- invisible in a `1.27-bookworm@sha256:`
# reference -- gets compared with the two version strings. Locally it is
# whatever mise installed. GOTOOLCHAIN=local and `cd /` keep go.mod from
# switching toolchains under the check it is part of.
gomod_go="$(sed -nE 's/^go[[:space:]]+([0-9][^[:space:]]*)[[:space:]]*$/\1/p' go.mod)"
mise_go="$(sed -nE 's/^go[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' mise.toml)"
running_go="$(cd / && GOTOOLCHAIN=local go env GOVERSION)"
if [ -z "${gomod_go}" ] || [ "${gomod_go}" != "${mise_go}" ] || [ "go${gomod_go}" != "${running_go}" ]; then
    echo "The Go toolchain must be one version everywhere; found:"
    echo "  go.mod go directive: ${gomod_go:-<none>}"
    echo "  mise.toml go:        ${mise_go:-<none>}"
    echo "  running toolchain:   ${running_go} (in CI: the golang image above)"
    exit 1
fi
echo "go version lockstep: ${running_go}"

# The shellcheck pin exists twice -- mise.toml (local) and the lint job's
# install step in ci.yaml (CI, which verifies the tarball against the GitHub
# release API's digest, so no checksum lives in the repo). A bot or hand edit
# to one of them must not leave local and CI linting with different rule sets.
mise_shellcheck="$(sed -nE 's/^shellcheck[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' mise.toml)"
ci_shellcheck="$(sed -nE 's/^[[:space:]]*SHELLCHECK_VERSION:[[:space:]]*([^[:space:]#]+).*/\1/p' .github/workflows/ci.yaml)"
if [ -z "${mise_shellcheck}" ] || [ "${mise_shellcheck}" != "${ci_shellcheck}" ]; then
    echo "shellcheck must be pinned to one version; found:"
    echo "  mise.toml:                  ${mise_shellcheck:-<none>}"
    echo "  ci.yaml SHELLCHECK_VERSION: ${ci_shellcheck:-<none>}"
    exit 1
fi
echo "shellcheck pin lockstep: ${mise_shellcheck}"

shellcheck scripts/*.sh
echo "shellcheck clean: scripts/"

go run "github.com/rhysd/actionlint/cmd/actionlint@${actionlint_version}"
echo "actionlint clean"
