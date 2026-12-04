#!/usr/bin/env bash
# Report vulnerabilities in dependencies that are actually REACHABLE from the
# code -- govulncheck is call-graph-aware, so an advisory on an unreachable
# package function is reported as such rather than drowning the real finding.
#
# The versions are pinned HERE, and only here: CI calls this script, so a
# local audit and a CI audit are the same tool version. golang.org/x/vuln
# ships no binary release assets to checksum-pin; `go get` verifies the
# modules against the Go module checksum database instead, which is a stronger
# guarantee than a release tarball's sha256 (it covers the exact module bytes,
# and a tampered proxy fails every machine's sum check).
set -euo pipefail
cd "$(dirname "$0")/.."

vuln_version="${VULN_VERSION:-v1.10.0}"
tools_version="${TOOLS_VERSION:-v0.53.0}"

# WHY a scratch build instead of `go install ...@version`:
# govulncheck v1.1.4 (the newest release) pins golang.org/x/tools v0.29.0,
# whose SSA builder panics on go1.27 stdlib syntax
# (`panic: unexpected expr: *ast.KeyValueExpr`) -- a bare go install dies
# before it scans anything. This builds the SAME govulncheck source with
# x/tools bumped to a release that understands the current toolchain. Both
# versions are pinned: x/vuln is the scanner, x/tools is the lens it reads the
# program through. When x/vuln ships a release whose x/tools works on the CI
# toolchain, this collapses back to a single `go install`.
scratch="$(mktemp -d)"
trap 'rm -rf "${scratch}"' EXIT
(
    cd "${scratch}"
    go mod init govulncheck-build >/dev/null
    # ONE `go get` for both, on purpose. Two in a row let the second one
    # satisfy its own request by DOWNGRADING the first: if an x/vuln release
    # ever requires an x/tools newer than tools_version, `go get x/tools@old`
    # quietly moves x/vuln back to a release that accepts it, and the audit
    # runs an older scanner than the pin says. Asked together, the same
    # conflict is an error ("x/vuln@A requires x/tools@C, not x/tools@B").
    go get "golang.org/x/vuln/cmd/govulncheck@${vuln_version}" "golang.org/x/tools@${tools_version}"
    go build -o govulncheck golang.org/x/vuln/cmd/govulncheck
)
"${scratch}/govulncheck" ./...
