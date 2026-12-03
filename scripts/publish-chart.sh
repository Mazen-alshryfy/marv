#!/usr/bin/env bash
# Lint, gate, package and (unless CHART_PUSH=0) push the Helm chart to GHCR as
# an OCI artifact at oci://ghcr.io/mwpastore/charts.
#
#   scripts/publish-chart.sh            # continuous stamp for HEAD
#   scripts/publish-chart.sh 1.2.3      # an explicit (release) version
#
# This script is the single definition of the stamp, of the release gate, and
# of the push, so the version a local render produces and the version CI
# produces for the same commit are the SAME STRING.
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
#     -- destroying the same-string property this script exists to guarantee.
# The matching Helm/Flux constraint for the continuous channel is
# `>=0.0.0-0 <0.0.1`.
#
# The app version doubles as the image tag in
# charts/marv/templates/deployment.yaml
# (`{{ .Values.image.tag | default .Chart.AppVersion }}`), so it must name a
# tag that actually exists when someone installs the chart, and one that
# cannot silently mean something else later:
#   * release versions match the images' `{{version}}` tag (docker/
#     metadata-action strips the `v`, and so does the calling workflow);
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
set -euo pipefail
cd "$(dirname "$0")/.."

artifacts=artifacts
version="${1:-0.0.0-$(git show -s --format=%ct HEAD).g$(git rev-parse --short=12 HEAD)}"

# The version names a commit, so the tree being packaged must BE that commit.
# Two ways that goes wrong, both seen in practice: publishing from a branch
# names a commit CI never built images for, and publishing from a dirty tree
# stamps content the named commit does not contain. ALLOW_OFFMAIN=1 overrides
# both, for callers that state why.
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
case "${version}" in
    0.0.0-*) app_version="sha-$(git rev-parse HEAD)" ;;
    *)       app_version="${version}" ;;
esac
mkdir -p "${artifacts}"
helm package charts/marv --version "${version}" --app-version "${app_version}" --destination "${artifacts}"

# Re-running the same commit re-stamps the same version and `helm push`
# overwrites the OCI tag. That is deliberate: the version is a function of the
# commit, so the only thing an overwrite can replace is a render of the same
# tree.
if [ "${CHART_PUSH:-1}" = "0" ]; then
    echo "CHART_PUSH=0: packaged ${artifacts}/marv-${version}.tgz, not pushing."
else
    helm push "${artifacts}/marv-${version}.tgz" oci://ghcr.io/mwpastore/charts
fi
