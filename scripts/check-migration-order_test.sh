#!/usr/bin/env bash
set -euo pipefail

CHECK="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-migration-order.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/gitmoot-migration-order-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
LIST=internal/db/testdata/migrations.sha256

cd "$WORK"
git init -q
git config user.email test@example.com
git config user.name test
git commit -q --allow-empty -m "no list yet"
mkdir -p "$(dirname "$LIST")"
printf '1 aaa\n2 bbb\n' >"$LIST"
git add .
git commit -q -m "two migrations"

expect() {
  local want="$1" name="$2" base="$3" got=pass
  "$CHECK" "$base" >out 2>&1 || got=fail
  if [[ "$got" != "$want" ]]; then
    echo "check-migration-order test: $name: got $got, want $want" >&2
    cat out >&2
    exit 1
  fi
}

expect pass "unchanged" HEAD
expect fail "the base has no list" HEAD~1
(cd internal && expect pass "unchanged, from a subdirectory" HEAD)
expect fail "unknown base" no-such-commit
printf '1 aaa\n2 bbb\n3 ccc\n' >"$LIST"
expect pass "appended" HEAD
# The collision of #1740: a branch puts its own migration where main has one.
printf '1 aaa\n2 ccc\n3 bbb\n' >"$LIST"
expect fail "moved" HEAD
(cd internal && expect fail "moved, from a subdirectory" HEAD)
printf '1 aaa\n2 bbx\n' >"$LIST"
expect fail "changed" HEAD
printf '1 aaa\n' >"$LIST"
expect fail "removed" HEAD
rm "$LIST"
expect fail "list deleted" HEAD
echo "check-migration-order: ok"
