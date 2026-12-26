# AGENTS.md: gitmoot

For anyone who works on this code. `CLAUDE.md` imports this file. Keep it under 8 KB and
true: check a claim against `main` before you add it. Background goes into the reference
files named below, not in here.

## What it is

Gitmoot coordinates AI coding agents across GitHub repositories, pull requests, reviews and
messages. It is one static Go binary plus a background daemon. State lives in local SQLite.
Runs execute on `omp`; `shell` is a command runtime, mainly for tests without a model.

| Where | What |
| --- | --- |
| `cmd/gitmoot/` | entry point |
| `internal/cli/` | commands, daemon worker, dashboard, hub endpoints |
| `internal/workflow/` | review and merge rules |
| `internal/db/` | SQLite store and migrations |
| `internal/daemon/`, `internal/execbackend/`, `internal/sandbox/` | polling, remote and local execution, containment |
| `skills/gitmoot/` | the user documentation, shipped with the binary |

## Build and test

Go 1.26 or newer (`go.mod`). On the shared host:

```sh
export GOTOOLCHAIN=local PATH=/root/.local/toolchains/go1.26.4/bin:$PATH GOFLAGS=-buildvcs=false
export GOCACHE=<a cache folder of your own>
```

While you work, run the tests of what you changed. `-tags e2e` matters: many `internal/cli`
test files are left out without it.

```sh
go test -tags e2e -timeout 25m ./internal/cli -run 'TestName'
```

Before you push:

```sh
go build ./...
go generate ./... && git diff --exit-code   # result contract and CLI.md are generated
go vet ./...
```

CI runs the full suite, the e2e tests and the race tests (`cli`, `db`, `workflow`, `daemon`)
on every pull request and again in the merge queue; a pull request that changes only `go.mod`
or `go.sum` skips e2e and race until the queue. Do not repeat all that locally; if you need it,
use `fleet-job`. CI never runs a live `omp`: test changes to real runs yourself.

- **Always pass `-timeout 25m`** for `internal/cli` and `internal/db`. A package that stops at
  600 seconds hit Go's default limit; that says nothing about the code.
- **In a read-only review sandbox** use the plain `go` that is on your `PATH`, never the
  toolchain path above. Set `CGO_ENABLED=0` and a `GOCACHE` under `$TMPDIR`. `-race` cannot run
  there. A refused toolchain path or a missing `-race` run is not a finding.
- Test databases copy the cached schema through `internal/db/dbtest`. Tests of migrations use
  the real `db.Open`.
- Test engine features without a model: the `shell` runtime on a throwaway home. Test code
  that depends on the home folder through the real runtime, not only as a component.

Read `internal/TESTING.md` when a test run times out or seems to hang, when Go fails with exit
126 or a C header error, or before you run race tests yourself.

## Hard rules

- **One static binary.** No cgo, no runtime dependencies, only the pure-Go SQLite driver
  (modernc).
- **Never use `/root/.gitmoot` in tests.** Use a throwaway home under `/tmp`, set
  `HERDR_SOCKET_PATH=/tmp/throwaway` and unset `HERDR_ENV`; otherwise test panes reach the
  live system.
- **Never resolve a home twice.** `<home>/.gitmoot/.gitmoot` silently finds nothing (#446,
  #459). Use the existing resolver.
- **Run-execution code never starts host processes directly.** It uses the runner it was given.
  An exception needs an entry with a reason in `internal/cli/host_runner_guard_test.go`
  (details: `CONTRIBUTING.md`).
- **Migrations are appended at the end** of the list, never changed or reordered. If two open
  pull requests add one, the second to merge rebases first.
- A foreground `gitmoot ask` that is killed leaves a lock on its runtime session; clear that
  lock to go on.
- `--policy workspace-write` lets an agent edit files, not run commands. An agent that must run
  `go`, `git` or `gh` needs `danger-full-access`.

## Documentation

`skills/gitmoot/` (`SKILL.md` and `references/`) is the only user documentation; `README.md`
only points to it. A change that users notice updates the skill in the same pull request.
`references/CLI.md` is generated from the help texts. Describe only what you verified on
`main`. `SKILL.md` stays under 500 lines.

## Commits and pull requests

- Never push to `main`. Branch, open a pull request, let CI pass. The merge queue squashes and
  tests the merged result.
- One pull request per issue. Its text says what a deploy needs (migration, setting, restart)
  or that it needs nothing. Conventional Commits: `feat:`, `fix:`, `refactor:`, `docs:`,
  `chore:`, `ci:`, `perf:`, with a scope if it helps, and `(#NNN)`.
- GitHub closes an issue only if it has its own `closes #NNN`.
- Keep existing behaviour unless the change is about it.
- Every pull request here needs one independent review of its exact head before it merges.
- An empty list of checks right after a push means "not started", not "green".
- `/repos/`, `/dist/` and `/.gitmoot/evals/` are ignored by git; changes there never show up.
- Notes for one machine go into `CLAUDE.local.md`. Never commit it; if git shows it, add it to
  `.git/info/exclude`.

## Workload mode

**Current mode: THROUGHPUT.**

This is normal work: several independent pull requests at a time. The merge gate
(`internal/workflow/workload_mode_gate.go`) reads the line above. Do not change it in passing:
a pull request that touches it is held until a matching mode record exists.
