#!/usr/bin/env bash
# Runs golangci-lint with the repo's .golangci.yml over every go.work module
# and the examples outside it (examples/admin, examples/multisite), with
# CGO_ENABLED=0. Exits non-zero on any finding.
#
#   scripts/lint.sh                  lint every module
#   scripts/lint.sh router nock      lint only these module directories
#   scripts/lint.sh -- --fix         pass extra flags to golangci-lint
#
# GOLANGCI_LINT names the binary (default: golangci-lint on PATH). Its version
# must match GOLANGCI_LINT_VERSION, the version CI pins.
set -euo pipefail

GOLANGCI_LINT_VERSION=2.15.0

cd "$(dirname "$0")/.."
root=$(pwd)

bin=${GOLANGCI_LINT:-golangci-lint}
if ! command -v "$bin" >/dev/null 2>&1; then
  echo "lint: $bin not found; install it with:" >&2
  echo "  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$GOLANGCI_LINT_VERSION" >&2
  exit 2
fi
have=$("$bin" version 2>/dev/null | sed -nE 's/.*version v?([0-9][^ ]*).*/\1/p')
if [ "$have" != "$GOLANGCI_LINT_VERSION" ]; then
  echo "lint: $bin is version ${have:-unknown}, want $GOLANGCI_LINT_VERSION" >&2
  exit 2
fi

# The examples are outside go.work; they build in module mode.
module_mode='^examples/'

workspace_modules() {
  go work edit -json | sed -nE 's/.*"DiskPath": "\.\/?([^"]*)".*/\1/p' | sed 's#^$#.#'
}

mods=()
extra=()
while [ $# -gt 0 ]; do
  if [ "$1" = -- ]; then
    shift
    extra=("$@")
    break
  fi
  mods+=("${1%/}")
  shift
done
if [ ${#mods[@]} -eq 0 ]; then
  while IFS= read -r m; do mods+=("$m"); done < <(workspace_modules)
  mods+=(examples/admin examples/multisite)
fi

export CGO_ENABLED=0
fail=0
for m in "${mods[@]}"; do
  if [ ! -f "$m/go.mod" ]; then
    echo "lint: $m has no go.mod" >&2
    fail=1
    continue
  fi
  gowork=
  if [[ $m =~ $module_mode ]]; then gowork=off; fi
  echo "==> $m"
  if ! (cd "$m" && GOWORK=$gowork "$bin" run --config "$root/.golangci.yml" ${extra[@]+"${extra[@]}"} ./...); then
    fail=1
  fi
done

if [ "$fail" -ne 0 ]; then
  echo "lint: findings above" >&2
fi
exit "$fail"
