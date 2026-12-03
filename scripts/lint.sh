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
#     without it would lint less and still print "clean". Pinned at 0.11.0 in
#     mise.toml (local) and in ci.yaml's lint job (CI).
#   * every `image:` / `FROM` that names the golang toolchain must carry the
#     SAME digest. The pin lives in four places (Dockerfile builder,
#     _build-test, _audit, the lint job); a bump that misses one silently
#     ends "tests and the shipped binary share a toolchain".
set -euo pipefail
cd "$(dirname "$0")/.."

actionlint_version="${ACTIONLINT_VERSION:-v1.7.12}"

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

shellcheck scripts/*.sh
echo "shellcheck clean: scripts/"

go run "github.com/rhysd/actionlint/cmd/actionlint@${actionlint_version}"
echo "actionlint clean"
