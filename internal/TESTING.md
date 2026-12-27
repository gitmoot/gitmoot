# Testing gitmoot: background

The short rules are in `AGENTS.md`. Read this when a run times out or seems to hang, when Go
fails inside a review sandbox, or before you run race tests yourself.

## A test run that stops or seems to hang

Go stops a package after 10 minutes unless you pass `-timeout`. It then prints `panic: test
timed out after 10m0s`, a `running tests:` list, all goroutines and a package time of
`600.0xx s`. No failed test is named, because no assertion failed.

- The 600 seconds tell you which limit fired. They do not tell you whether the code is slow,
  blocked or healthy: all three stop at the same second.
- In CI, the whole `internal/cli` package takes about 333 s plain and 467 s with `-tags e2e`;
  on a busy host it can still pass 600 s, so pass `-timeout 25m`.
- When writing tests, seed homes with the cached schema (`dbtest` / `seedEmptyStore`), never
  wait out a production timeout, and hide the toolchain (`hideSeatStagingSources`) when staging
  is not the subject.
- Start with the `running tests:` list. Run a suspicious test alone and compare its time with
  what you expect. That is the check that decides.
- A blocked goroutine is not proof of a hang. A parent test waits in `[chan receive]` for its
  subtests, and parallel tests wait in `testing.(*T).Parallel` for a free place. Two dumps that
  show the same line are a hint, not proof; movement between them does not rule out a later
  deadlock.

## Go inside a read-only review sandbox

The daemon gives a review sandbox its own copy of the Go toolchain and sets `GOROOT` and `PATH`
(`internal/cli/toolchain_seat.go`). Handing out the operator's own installation was rejected:
it would open a way out of the sandbox.

- `go version` and `go env GOROOT` should show a path under `<home>/.gitmoot/toolchains/`.
- Calling `/root/.local/toolchains/...` directly is refused. That is intended.
- Plain `go` ends with 126: no usable toolchain could be staged. The command is a stub that
  fails on purpose. The daemon's error output explains it in a line that starts with
  `gitmoot: read-only seat toolchain:`; run events do not show it. If the daemon has no `go` on
  its own `PATH`, there is no line at all.
- A folder counts as a Go installation only if `bin/go` is a real executable file and `VERSION`
  is a real file that names a Go release. No installation path has a special rule.
- Set `CGO_ENABLED=0`: the sandbox does not allow the C headers. One passing pure-Go package
  does not prove that the whole build works.
- Build caches of the host are not writable there. Each review fills its own under `$TMPDIR`.
- `-race` needs cgo and so cannot run there. What decides is the `ReadOnlySeat` marker, not who
  owns the checkout. Which paths it opens is decided in `readOnlyRuntimeSandboxGrants` and
  enforced by `landlockRuntimeRunner`; read those two instead of trusting a summary. To find
  where the marker is set:

  ```sh
  git grep -n 'ReadOnlySeat.*true' origin/main -- 'internal/*/*.go' ':!*_test.go'
  ```

## Race tests

CI builds one race binary per package and splits its tests over several jobs; the numbers are
in the step `Race packages and shards` of the job `classify diff` in `.github/workflows/ci.yml`.
To repeat that locally, with the current numbers from there:

```sh
(
  set -e
  race_dir="$(mktemp -d "${TMPDIR:-/tmp}/gitmoot-race.XXXXXX")"
  for spec in cli:8 db:2 workflow:4 daemon:1; do
    package="${spec%%:*}" shards="${spec##*:}" bundle="$race_dir/${spec%%:*}"
    mkdir -p "$bundle/partitions"
    go test -c -race -tags e2e -o "$bundle/$package.test" "./internal/$package/"
    (cd "internal/$package" && "$bundle/$package.test" -test.list '.*') >"$bundle/tests.list"
    scripts/partition-race-tests.sh --tests "$bundle/tests.list" --shards "$shards" --out-dir "$bundle/partitions"
    for ((shard = 0; shard < shards; shard++)); do
      (cd "internal/$package" && "$bundle/$package.test" \
        -test.run="$(cat "$bundle/partitions/shard-$shard.regex")" -test.timeout=20m)
    done
  done
)
```

- `-tags e2e` is required. Without it the tagged test files are missing from the binary and
  from the split, and nothing fails.
- Run only one race job at a time on one machine. What the race detector sees depends on
  timing, and two such jobs disturb each other. This is a precaution, not a measurement.
- One package: `CGO_ENABLED=1 go test -race -timeout 25m ./internal/daemon/`.
