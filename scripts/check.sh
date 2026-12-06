#!/usr/bin/env bash
# Build checks: formatting, vet, race tests, reference-config validation.
#
#   scripts/check.sh                 # all four, in order (the pre-push check)
#   scripts/check.sh fmt vet         # only the named ones
#
# The scripts in this directory are the single definition of how marv is
# checked, audited and packaged. CI calls them and defines no commands of its
# own: a command written in both places is a command that will drift.
#
# `test` needs a C compiler for -race; CI therefore runs this inside the
# Dockerfile's golang builder image, so tests and the shipped binary share a
# toolchain.
set -euo pipefail
cd "$(dirname "$0")/.."

artifacts=artifacts

# Check formatting without rewriting files. Prints the diff and fails.
fmt() {
    local unformatted
    unformatted="$(gofmt -l .)"
    if [ -n "${unformatted}" ]; then
        echo "These files need gofmt:"
        echo "${unformatted}"
        # shellcheck disable=SC2086 # one path per word is the intent
        gofmt -d ${unformatted} | head -100
        return 1
    fi
    echo "formatting clean"
}

# Static analysis over every package. `go test` only runs a vet subset over
# the packages it tests; this runs the full analyzer set everywhere.
vet() {
    go vet ./...
}

# The race-enabled suite; the log is kept in artifacts/ for the CI summary.
#
# The grep at the end is a zero-tests guard. `go test ./...` exits 0 when
# nothing runs -- every package reporting `[no test files]` is a green build
# that tested nothing, which reads as coverage and is not. Requiring at least
# one `ok` / `FAIL` result line makes a silently-empty suite red.
run_tests() {
    mkdir -p "${artifacts}/test"
    go test -race ./... 2>&1 | tee "${artifacts}/test/go-test.log"
    if ! grep -Eq '^(ok|FAIL)[[:space:]]' "${artifacts}/test/go-test.log"; then
        echo "ZERO TESTS RAN: 'go test ./...' exited 0 without a single result line."
        return 1
    fi
}

# Validate the reference config and the README's example configs with
# placeholder env vars: a config that will not load here will not load in the
# cluster, and a README example that does not load is worse than none.
config() {
    local f
    for f in configs/real-world.yaml configs/examples/*.yaml; do
        go run ./cmd/marv -validate -allow-missing-env -config "${f}"
    done
}

[ "$#" -gt 0 ] || set -- fmt vet test config
for task in "$@"; do
    case "${task}" in
        fmt)    fmt ;;
        vet)    vet ;;
        test)   run_tests ;;
        config) config ;;
        *)
            echo "unknown check '${task}' (expected: fmt vet test config)" >&2
            exit 2 ;;
    esac
done
