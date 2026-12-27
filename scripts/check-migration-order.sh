#!/usr/bin/env bash
# Usage: scripts/check-migration-order.sh BASE
#
# A database records a migration by its position in the list. If a merge moves or
# changes one that is already on main, databases that ran it break or keep the
# old schema (#1740). So the list of the merged result must start with the list
# of BASE, byte for byte.
set -euo pipefail

base="${1:?usage: check-migration-order.sh BASE}"
list=internal/db/testdata/migrations.sha256

git rev-parse --verify --quiet "$base^{commit}" >/dev/null || {
  echo "unknown base commit $base" >&2
  exit 1
}
# Only the pull request that adds the list has a base without it.
if [[ -z "$(git ls-tree --name-only "$base" -- "$list")" ]]; then
  echo "$base has no $list yet"
  exit 0
fi
want="$(mktemp)"
trap 'rm -f "$want"' EXIT
git show "$base:$list" >"$want"
if ! head -c "$(wc -c <"$want")" "$list" | cmp -s - "$want"; then
  echo "A migration that is already on main was changed, moved or removed." >&2
  echo "Put new migrations after the last one of main, in store_migrations.go and in $list:" >&2
  diff "$want" "$list" >&2 || true
  exit 1
fi
echo "the $(wc -l <"$want") migrations of $base are unchanged"
