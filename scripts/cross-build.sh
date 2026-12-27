#!/usr/bin/env bash
# Compiles gitmoot for every target that release.yml ships; a Linux-only API
# once broke the darwin release build unnoticed for two months (#2537). Keep
# the list identical to release.yml's.
set -euo pipefail
for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  echo "building $t"
  CGO_ENABLED=0 GOOS="${t%/*}" GOARCH="${t#*/}" go build -o /dev/null ./cmd/gitmoot
done
