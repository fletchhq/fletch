#!/usr/bin/env bash
# Lists the git tags of a Fletch release, one per published module: vX.Y.Z
# for the root module and <dir>/vX.Y.Z for each submodule.
#
#   scripts/release-tags.sh v0.1.0           print the tags, sorted
#   scripts/release-tags.sh --check v0.1.0   also check every published module is ready
#   scripts/release-tags.sh --modules        print the published module directories
#
# Tag and push with:
#   scripts/release-tags.sh --check v0.1.0 >/dev/null &&
#     scripts/release-tags.sh v0.1.0 | xargs -n1 git tag &&
#     git push origin $(scripts/release-tags.sh v0.1.0 | sed 's#^#refs/tags/#')
set -euo pipefail

cd "$(dirname "$0")/.."

# Modules that are never published: examples, benchmarks, and test-only
# consumers. They keep local replace directives and stay out of go.work.
unpublished='^(examples(/.*)?|bench|bench/.*|auth/dbcheck|cache/sqlitecheck|live/client/sizecheck)$'

modules() {
  find . -name go.mod -not -path '*/testdata/*' -not -path '*/node_modules/*' -not -path './.*/*' |
    sed -e 's#^\./##' -e 's#/\{0,1\}go\.mod$##' -e 's#^$#.#' |
    grep -Ev "$unpublished" | LC_ALL=C sort
}

tags() {
  local v=$1 d
  for d in $(modules); do
    if [ "$d" = . ]; then echo "$v"; else echo "$d/$v"; fi
  done | LC_ALL=C sort
}

check() {
  local v=$1 d mod path disk work core fail=0
  work=$(go work edit -json)
  core=$(for d in $(modules); do awk '$1 == "module" {print $2}' "$d/go.mod"; done | sed 's/[.]/\\./g' | paste -sd'|' -)
  for d in $(modules); do
    mod=$(go mod edit -json "$d/go.mod")
    path=$(awk '$1 == "module" {print $2}' "$d/go.mod")
    if grep -q '"Replace"' <<<"$mod"; then
      echo "$d/go.mod: has replace directives" >&2; fail=1
    fi
    if grep -E -A1 "\"Path\": \"($core)\",\$" <<<"$mod" | grep '"Version"' | grep -vqF "\"$v\""; then
      echo "$d/go.mod: requires a Fletch module at a version other than $v" >&2; fail=1
    fi
    for f in LICENSE-MIT LICENSE-APACHE; do
      [ -f "$d/$f" ] || { echo "$d: missing $f" >&2; fail=1; }
    done
    disk=./$d; [ "$d" = . ] && disk=.
    grep -qF "\"DiskPath\": \"$disk\"" <<<"$work" || { echo "go.work: does not use $d" >&2; fail=1; }
    grep -A1 -F "\"Path\": \"$path\"" <<<"$work" | grep -qF "\"Version\": \"$v\"" ||
      { echo "go.work: no replace for $path $v" >&2; fail=1; }
  done
  return $fail
}

case "${1:-}" in
  --modules) modules ;;
  --check)
    [ $# -eq 2 ] || { echo "usage: $0 --check vX.Y.Z" >&2; exit 2; }
    check "$2"
    tags "$2"
    ;;
  v*) tags "$1" ;;
  *) echo "usage: $0 [--check] vX.Y.Z | --modules" >&2; exit 2 ;;
esac
