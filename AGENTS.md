# AGENTS.md — gitmoot

> Agent operating context for this repo (agents.md spec). Complements `README.md`
> (which is for humans). `CLAUDE.md` imports this file via `@AGENTS.md`.
>
> This is the filled-in **Project Map** for the `lead-engineer` work strategy.
> Accuracy is sacred: every claim here is verified against the repo or describes
> this host's live deployment. Don't add a claim you haven't checked.

## Project overview

gitmoot is a local-first coordinator for AI coding agents working across GitHub
repositories, pull requests, goals, reviews, and runtime workflows. It ships as a
single static Go binary plus a background daemon; workflow state lives in local
SQLite (the **modernc pure-Go** driver — no cgo). The single static binary with
**zero runtime dependencies** is a core invariant.

Runs execute on `omp`, which is required. `shell` is a subscribe-only command
runtime used mainly to drive engine-feature E2Es with no LLM. The codex, claude
and kimi runtimes were removed (#2587); the Claude and Codex plugins stay.

## Build, test, and verify (the gate)

Requires Go 1.26+ (see `go.mod`; CI resolves the version via
`go-version-file: go.mod`). On this host, pin the toolchain:

```sh
export GOTOOLCHAIN=local PATH=/root/.local/toolchains/go1.26.4/bin:$PATH
export GOCACHE=/tmp/gitmoot-go-build-cache
mkdir -p "$GOCACHE"
```

**Inside a read-only review seat, both exports above are wrong** — a seat that
follows them gets `exit 126` and a denied cache, which read as broken
infrastructure rather than the documented boundary they are:

- **Never invoke `/root/.local/toolchains/go1.26.4/bin/go`.** The daemon stages a
  copy it owns and points the seat at it via injected `GOROOT` and `PATH`
  (`internal/cli/toolchain_seat.go`); granting the operator's own installation was
  rejected as escape-class (symlink redirect out of containment, and an
  unclosable TOCTOU on a path the daemon does not own). Execution denial on that
  path is **expected and is never a finding** — probe with plain `go version` and
  `go env GOROOT`, which should report a `GOROOT` under `<home>/.gitmoot/toolchains/`.
- **Never use the shared `/tmp/gitmoot-go-build-cache`.** It is not writable from a
  seat; use a seat-owned `GOCACHE` under `$TMPDIR`. Note the cost: each building
  seat then populates its own cache instead of sharing one, so seat builds are
  coupled to the dispatch disk floor.
- **Set `CGO_ENABLED=0`.** The sandbox denies `/usr/include/stdc-predef.h`, so
  anything that actually reaches `runtime/cgo` fails on a C header — which
  includes the repo-wide gate and `./cmd/gitmoot`. A pure-Go package still builds
  and tests with default cgo, so a passing single-package run proves nothing about
  the gate.
- **`-race` is unreachable from a read-only review seat**, because race requires
  cgo (`go: -race requires cgo; enable cgo by setting CGO_ENABLED=1`) and the
  sandbox denies the C header above. Its absence from a review verdict is not a
  regression, and the boundary is the `ReadOnlySeat` marker, not the kind of
  clone you hold. Do not trust an enumeration of the sites, including one written
  here:

  ```sh
  git grep -n 'ReadOnlySeat.*true' origin/main -- 'internal/*/*.go' ':!*_test.go'
  ```

  Nine hits on `7a63a37e`, and read them rather than counting them: the pattern
  matches sites that SET the marker on a request, payload or agent, the
  `applyReadOnlySeat` call that applies it to a session, and one COMMENT
  (`internal/cli/daemon_worker.go:1642`) that names isolated shell pipeline stages
  as carriers. Dropping `':!*_test.go'` returns 67, which is the fixtures talking.
  Under the marker the daemon assembles the read-only grant environment in
  `readOnlyRuntimeSandboxGrants` and enforcement is installed separately, by
  `landlockRuntimeRunner` wrapping the job's runner in a
  `subprocess.WrappingRunner` that carries the readable, writable and
  read-only-workdir values. Read those two functions; a summary of what they grant
  is exactly the kind of enumeration this bullet just told you not to trust. A session that is **not** a `ReadOnlySeat`, is
  permitted to run Bash by its autonomy policy, and has the C toolchain and
  headers available can execute race-enabled tests: measured on this host,
  `CGO_ENABLED=1 go test -race ./internal/db/` returns `ok`. Owning a checkout is
  not the predicate and neither is being "a seat"; a restrictive autonomy policy
  blocks Bash regardless.

When a seat's plain `go` returns 126, no usable toolchain was staged. The command
is an engine-owned failure stub, never a fallthrough to the operator's `go`.
An absent `go` on the daemon `PATH` is silent; an unpinned source, copy failure,
or unsafe path prints `gitmoot: read-only seat toolchain:` on daemon stderr,
never in run events. `/opt`, `/usr/local`, `/nix/store`, `/snap`, and profile
installations all take the same daemon-owned copy path; none retains a recursive
host-root grant. A candidate counts as a Go installation only if `bin/go` is an
executable real file and `VERSION` (a real file, not a symlink) names a Go release.

**Race runs on this host, for any session, not only a seat.** These two rules are
general and a read-only review seat cannot act on either, which is why they sit
outside the list above:

- **Do not run two race workloads on this host at once.** This is a precaution,
  not a measurement: detection depends on the interleavings a run actually
  executes, and two competing full-repo race workloads change the scheduling
  each observes. No experiment here establishes a direction for that effect, so
  treat it as an unquantified risk to an assurance run rather than as a proven
  false-clean mechanism. Check for a live `-race` binary before starting one.

Run from the repo root and make these pass before committing — they mirror the CI
gate in `.github/workflows/ci.yml`:

```sh
go build -buildvcs=false ./...
go generate ./... && git diff --exit-code   # gitmoot_result contract is single-sourced + regenerated; stale artifact fails CI
go vet ./...
go test -timeout 25m ./...

# Race gate is scoped (not ./...). Use CI's package shard counts and its
# deterministic alternating partitioner so no growing package hits one monolithic
# timeout. Each compiled binary covers every package test exactly once.
(
  set -e
  race_dir="$(mktemp -d "${TMPDIR:-/tmp}/gitmoot-race.XXXXXX")"
  printf 'race artifacts: %s\n' "$race_dir"
  for spec in cli:8 db:2 workflow:4 daemon:1; do
    package="${spec%%:*}"
    shards="${spec##*:}"
    bundle="$race_dir/$package"
    mkdir -p "$bundle/partitions"
    # -tags e2e is REQUIRED, matching ci.yml: without it this compile silently
    # drops every e2e-tagged test file (31 in internal/cli on 2026-12-05), and
    # the shard plan derived from -test.list shrinks to match with nothing
    # failing.
    go test -c -race -tags e2e -o "$bundle/$package.test" "./internal/$package/"
    (
      cd "internal/$package"
      "$bundle/$package.test" -test.list '.*'
    ) >"$bundle/tests.list"
    scripts/partition-race-tests.sh \
      --tests "$bundle/tests.list" \
      --shards "$shards" \
      --out-dir "$bundle/partitions"
    for ((shard = 0; shard < shards; shard++)); do
      run_regex="$(cat "$bundle/partitions/shard-$shard.regex")"
      (
        cd "internal/$package"
        "$bundle/$package.test" \
          -test.run="$run_regex" \
          -test.timeout=20m
      )
    done
  done
)
```

Writable test databases should copy the cached,
migration-keyed schema through `internal/db/dbtest`; tests that exercise
migration behavior must keep using the real `db.Open` path.

**What that failure LOOKS like, because two seats misread it within one hour:**
omit the flag and the run dies with `panic: test timed out after 10m0s`, then a
`running tests:` list, then a full goroutine dump, then
`FAIL	github.com/gitmoot/gitmoot/internal/cli	600.025s` (Go prints three
decimals). **No FAILED test is named** - the panic attributes nothing to a
failing assertion - so the output reads like a broken package, which is what both
seats started debugging.

A wall time of `600.0xx` seconds identifies **enforcement of Go's default
per-package deadline, and nothing more**. It does NOT tell you the suite was
healthy: Go's alarm fires whenever the binary exceeds the duration, so slow
progress, a hang and a deadlock all stop at the same boundary with the same
duration. Verified by running `go test -timeout 3s ./internal/cli/`, which
produced exactly this shape at `3.012s`.

So the number tells you which instrument fired, and the **`running tests:` list**
tells you what was still in flight. Start there: if those tests are ones you
expect to be slow, pass `-timeout 25m` and move on.

**A blocked frame in the goroutine dump is NOT evidence of a hang**, and reading
it as one is the easy mistake. The dump is an instantaneous snapshot, and a Go
test binary always contains legitimate waiters: in the run above, `goroutine 1`
sat in `[chan receive]` inside `testing.(*T).Run`, which is simply a parent
waiting for the subtest it started. Measured: a parent found in exactly that
state, `TestPrepareLocalImplementFixPassPreservesWorktreeSafetyChecks`, then
passed on its own in **0.54s**.

**No dump proves either answer, and this paragraph deliberately no longer claims
one.** Look at the **active leaf** rather than any waiting frame, and prefer two
observations to one: run the suspect test alone, or sample twice. Then read them
as evidence, not verdicts.

- **Same line in both samples** raises suspicion; it does not establish stuck. A
  legitimate long channel wait, a syscall, or a blocking `git`/network call sits
  on one source line for as long as it takes.
- **Movement between samples** shows only that the goroutine progressed during
  that interval. It does not rule out a deadlock or livelock later in the run.

An **expectation** is what turns those clues into a diagnosis: run the named test
alone and compare against how long it SHOULD take. That is why the `0.54s`
measurement above was worth taking, and why the running-test list matters more
than the stack. It narrows the question; it does not close it, because an
isolated pass says only that this invocation finished, not why another was
waiting.

**Observed timings for this package, which are samples and not a bound in
either direction.**
Measured by gm-findings on this host, idle, twice: `716s` and `805s`, both
passing under `-timeout 25m`. A third run under 12-way load with 166 competing
`go test` processes took `1500s` and timed out, with goroutines parked 16 minutes
in `testing.(*T).Parallel` waiting for slots - contention presenting exactly as a
hang would, which is the sharpest available example of why a blocked frame is not
evidence.

What those runs establish: **on this host, every observed run of `internal/cli`
exceeded the 600s default.** What they do NOT establish: that it cannot pass
inside 600s on a faster machine, a warm cache, or a smaller future suite. Two
idle samples are a distribution, not a lower bound.

So pass `-timeout 25m` locally because every run observed here exceeded the
600s default and a firing deadline discards the whole package's result, and
read a `600.0xx` failure as **the
deadline firing** rather than as a verdict on the code - while remembering that
the deadline firing and the code being slow are not exclusive.

The CLI entrypoint lives under `cmd/gitmoot/`. The CI gate is Go-only — it does
**not** run live omp E2Es (those need provider auth and stay manual).

Prefer driving engine-feature E2Es with **no LLM** via the `shell` runtime on an
isolated `/tmp` home, and test home-scoped daemon seams at the true runtime
boundary — component tests miss the home double-resolution bug class (#446/#459).

## Documentation — the skill ships with code

There is no docs site and no `docs/` tree. The packaged skill
(`skills/gitmoot/SKILL.md` + `references/`) is the only reference; `README.md`
stays a short pointer to it. Every user-facing change updates the skill in the
**same PR**, and you never document behavior you haven't verified against the
code — grep `main`, not a stale feature checkout.

## Hard rules (footguns)

- **Never touch `/root/.gitmoot`** in tests/E2E — isolated `/tmp` homes only.
- **Never re-resolve an already-resolved home** (`<home>/.gitmoot/.gitmoot` →
  silent nil; the #446/#459 bug class). Use the dual-mode resolver.
- In E2E set `HERDR_SOCKET_PATH=/tmp/throwaway` and unset `HERDR_ENV`
  or panes leak to the prod Telegram group.
- Killing a foreground `ask` strands a runtime-session resource lock;
  clear the lock to recover.
- Reviewer permission policies gate the shell: `--policy workspace-write` (omp
  `--approval-mode=write`) permits **file edits only** and does **not** unblock
  shell commands (`go`/`git`/`gh`). A full implement/push agent needs
  `danger-full-access`; workspace-write alone is edits-only.
- The single static binary is sacred: no cgo, no runtime deps (modernc pure-Go
  SQLite).

## This host

The live deployment (daemon and dashboard services, binary paths, the deploy
recipe with drain and restart, and live probes) is operator state, not code
behavior: it lives in `/root/fleet-tools/state/gitmoot-deploy/RUNBOOK.md`.
Read it before deploying or touching a service. Two probes to remember:
`gitmoot version` proves only the binary you ran, so also run
`/root/.local/bin/gitmoot-dashboard-web version`; and for engine features,
a `shell`-runtime E2E on an isolated `/tmp` home is the no-LLM smoke test.

## Work strategy (lead-engineer)

For the `gitmoot` role, owner standing-delegation row **107983** makes every
self-merge conditional on all six checks below:

1. The PR is OPEN, MERGEABLE, and CLEAN. Every check has succeeded; none is
   pending or failing.
2. A review has succeeded at the current PR head with an approving EFFECTIVE
   decision: either a raw `decision=approved`, or a `changes_requested` that the
   round cap, the stop round or the blocking-severity threshold folded to
   approval (owner decision 2026-12-05, jarvis message 617101). A folded
   verdict qualifies only when no P0 or P1 finding remains open, and its
   remaining P2/P3 findings must exist as follow-up issues; name the fold and
   those issues in the merge note. Since #2925 the awaited fact and the
   `gitmoot/review-level` status label a fold as
   `approved (folded from changes_requested…)`, never as a bare approval.
3. The verdict has non-empty `tests_run`; an evidence-free approval does not
   qualify.
4. The reviewer is neither the implementer nor the lead. One independent
   review is enough; same-family review is valid when reported as such.
5. Immediately before merging, re-read the head and every check. Abort if the
   head moved or any check is not successful.
6. In-session work with no implement run is an **attribution gap**. Name it in
   the merge note; do not report it as an independence failure or skip it
   silently.

The delegation does **not** authorize releases, `gh release create`, deploys,
service restarts, force-pushes to `main`, or merging work outside the PR's
issue. Those actions remain owner-gated.

**A green, mergeable PR is not necessarily a REVIEWED one — check two axes
independently: did the head move, and did the base move?**
`mergeable: MERGEABLE` / `mergeStateStatus: CLEAN` is a claim about *git* — that
the branch applies with no textual conflict. It says nothing about whether
anyone reviewed the tree that will land.

The two axes — the head axis has two shapes — and both axes can be true at once:

- **The head moved — new commits were pushed.** The verdict is void: it
  described a tree that no longer exists. Re-review at the new head, scoped to
  the delta since the approved head, not the whole PR again. Verify the branch
  carries only what you intended: `git diff origin/<baseRefName>..HEAD` and a
  tree read confirming no file you never touched reappears or vanishes.
  - **Sub-case of the head axis: the head moved BACK** — a force-push restored
    an earlier approved SHA. `ensureFinalReviewCaptured` binds approval to
    `head_sha`; it does not persist the reviewed base SHA. If the base stayed
    unchanged, the restored head and merge tree are identical and discarded
    intermediate commits are irrelevant. The current gate cannot prove that
    invariant, so treat the restored head as unreviewed as a conservative
    fail-closed policy, not because the base necessarily changed.
- **The base moved.** The verdict still names a commit that still exists and git
  still reports CLEAN, yet nobody reviewed `base` + branch, which is what lands.
  **The sound instrument is to build and test the merge result.** On this
  repository that is the merge queue: CI runs on `merge_group` with every lane
  enabled and tests the queued candidate merged onto the current base, so
  entering the queue already tests the merged tree; do not push just to refresh
  CI, because a new head voids the exact-head review. Only on a path that
  bypasses the queue, re-trigger CI by **pushing to the branch** (rebase onto
  the base, or merge the base in), which fires `pull_request: synchronize` with a
  fresh merge ref and run. Do not rely on the GitHub UI's "Re-run all jobs" —
  whether it re-resolves the merge ref against the new base or replays the
  original merge SHA is unmeasured here.

  **A green merge build is necessary, not sufficient.** It proves the merged tree
  compiles and its tests pass; it cannot notice an assertion that stopped
  existing. Where the base delta and the PR touch the same region, a clean
  textual merge silently produces wrong code: two migrations appended to the same
  slice merge without conflict and can still renumber, and two edits to one test
  function merge with one assertion dropped — after which the merged tree builds
  and every remaining test passes, so CI is green and reports nothing. That is
  what file/package overlap is for: it is useful only to scope how much of the
  diff a human re-reads, and it is **not** a merge predicate. It has no direction and no
  transitivity, while "depends on" has both: a PR changing a signature in
  `internal/workflow` and a base commit adding a call site in `internal/daemon`
  share zero files and zero packages, pass any overlap test, and produce a tree
  that does not compile. Same shape when a PR deletes a symbol the base has just
  begun to reference — live risk during a reduction epic.

Where a tree comparison is the right tool, use **trees, not diff output**, with a
positive control on every instrument. #1731 was waived on "only `AGENTS.md`
changed" by the role that benefited from the waiver; reversing that bought a
content-addressed proof instead — `git ls-tree -r` over all 1173 tracked files,
pairwise-equal subtree hashes, identical blob hashes for all 57 PR-changed
files, each instrument shown to report differences on a known-different pair.

And **`CLEAN` beside an empty check rollup is not green** — a head whose checks
have not registered yet reports zero check-runs and still reads CLEAN. An empty
check list right after a push means "not started", never "not required". Read
the count, not the label.

## Workload mode

**Current mode: THROUGHPUT.**

A mode decision is an append-only
`[operating-mode repo=<owner/repo> mode=<THROUGHPUT|STEADY|DRAIN>]` workflow
note from the owner (or a coordinator acting on a recorded owner instruction).
The gate does not check a note's author, so this authority rule is yours to
keep.

Before a mode-marker PR is marked ready, post
`[workload-mode-reconciliation repo=<owner/repo> pr=<number> head=<40-character-reviewed-head> mode=<mode> decision_note=<id|none>]`.
For a PR-sourced decision, use `decision_note=none`; the reconciliation row's
`created_at` is then `decided_at`. Otherwise `decision_note` names the newest
operating-mode note the exact head implements, and that note's `created_at` is
`decided_at`. A later operating-mode note supersedes the reconciliation and
requires a new exact-head row.

This is mechanically enforced, not a pre-merge memory check. The native
`PolicyMergeGate` reads the paginated PR file list immediately before it merges.
A changed `+`/`-` line containing the exact `**Current mode:` marker requires a
matching reconciliation row. An `AGENTS.md` entry whose patch is missing or
ambiguous fails closed. The gate re-reads the PR and both note streams on every
evaluation, so an older reconciled PR that merges after a newer owner decision
cannot override the newer decision.

A missing patch is a hold, not a dead end: a fresh readable operating-mode note
plus an exact-head reconciliation row citing it clears the hold even while
GitHub still omits the patch.

Resolve the active decision from both durable sources: read the marker from
`origin/main:AGENTS.md`, never a seat worktree, and read the newest typed
operating-mode/reconciliation note. Decisions are ordered by `decided_at`
(the decision row's `created_at`), not by when their materialization later
activates. Name both sources in the handoff.

DERIVE, never trust a marker id quoted in a rules file — including any id quoted
in THIS file. Two things are separate and were conflated on 2026-09-03, at the
cost of two coordinators reporting the wrong mode:

1. THE ACTIVE MODE IS THE MARKER LINE, `**Current mode: <MODE>.**`, in
   `origin/main:AGENTS.md`. A switch is a MERGED PR that changes that line and
   takes effect at its `mergedAt`. Fetch `origin/main` and read it there, never
   from a seat worktree — a seat tree can be weeks stale, and a local grep miss
   in one is an instrument failure, not evidence the marker moved.
2. `[operating-mode ...]` workflow notes are DECISION rows: they record who
   decided what and when, and the reconciliation gate above uses them to bind a
   marker-changing PR to a decision. A decision note is not itself the marker,
   and a note cannot switch the mode without the merged line.

When you do need the newest decision note, anchor on the LITERAL PREFIX and read
that note's own body for what it supersedes and at what scope:

```sql
select id, created_at, substr(body,1,80) from workflow_notes
where body like '[operating-mode%' order by id desc limit 5;
```

The prefix is load-bearing: `body like '%operating-mode%'` also matches every
note that merely DISCUSSES a marker — directives, reviews, this rule's own
commit — so it returns a confident, current-looking row that is not a decision
at all. A ledger whose notes debate markers cannot be counted by matching marker
text, and a heading or phrase copied from the artifact you are trying to
discredit makes the search self-confirming: list the headings and read the
section instead.

Record every activation with a `[workload-mode-transition]` block carrying
`mode`, `decision_ref: workflow-note:<id>`,
`change_ref: none|pr:<owner/repo>#<number>@<40-character-reviewed-head>`,
`activation_ref: none|workflow-note:<id>|commit:<40-character-merge-sha>`,
`decided_at`, `effective_at: none|<RFC3339>` and `observed_at`, plus one
`implementer: <seat> issue=<number> pr=<number|none> accepted_at=<RFC3339>`
line per grandfathered implementation and one
`review: <job-id> pr=<number> created_at=<RFC3339>` line per grandfathered
review, closed by `[/workload-mode-transition]`. Only a merged commit
activates a mode: `activation_ref: commit:<sha>` with `effective_at` = its
`mergedAt`. Post `none` on both before the marker PR merges, then re-post.
Those listed lines are the roster the DRAIN exemptions below apply to; the gate
does not check this record. Older records with `effective_commit: <sha>` stay
valid as `activation_ref: commit:<sha>`.

A DRAIN decision freezes new admissions at `decided_at`; the previously active
mode remains active while DRAIN prerequisites are installed. The transition
wave is the non-terminal implementation assignments accepted before
`decided_at` plus reviews created before it that were queued or running
then. DRAIN becomes active only at `effective_at`, which is the `mergedAt` of the
reconciled marker PR after its prerequisites are installed - not a note's
`created_at`, per the resolution above. The remaining note-sourced case is the
DRAIN decision itself, which freezes admissions at `decided_at` without
activating. A later owner decision cancels an unactivated DRAIN.
`accepted_at` is the Herdr pane's first `working` event after the issue-backed
assignment prompt; review `created_at` is the job-store timestamp. Mode changes
never relax correctness, exact-head review, CI, or org merge authority.

Across ALL THREE modes, use exactly one independent reviewer per corrected head.
Parallel review lanes mean different PRs, not multiple reviewers on one head.
Review panels and fanout require explicit, durable owner authorization for that
specific incident; an incident does not override this rule by itself.

### Throughput mode

- Start independent, issue-backed work when ownership and integration order are
  clear.
- Parallelize genuinely independent implementation lanes and reviews of
  different PRs under the repository's normal safety rules.
- Stop opening new lanes when work queues behind shared files, unresolved
  integration order, or repeated review findings.

### Steady mode

Between throughput and drain: the **cap stays, the admission gate goes**. Set by
the owner on 2026-09-02, because drain's cost was never its concurrency limit but
its permission step — a seat sat on four ready, gated fixes through two
escalations, and an armed merge gate then merged the PR without them.

- At most **four implementation seats and two independent reviewers** at once.
  The owner gave those numbers illustratively ("4 implementations and 2 reviews
  for example"); note 107313 hardened them, and a rules file needs a definite
  cap rather than an example.
- **No admission gate.** A seat that finishes takes the next item itself: no
  escalation for permission, no waiting for an authorization row.
- Work comes off an **ordered list**, not a free choice — for a reduction epic,
  that epic's own dependency-sorted sub-issue order. **Nothing outside the
  scoped list is in scope**: with no admission gate, exclusivity is the only
  clause that bounds what a finishing seat may pick up (owner instruction, note
  107313: "Nothing outside #1762 is in scope").
- **Claim before editing.** A seat posts a one-line claim note naming issue,
  seat and branch BEFORE its first edit. No permission, no wait, no reply — it
  is a record other seats can read. Removing the admission gate removed the
  permission step, not the coordination signal: on 2026-09-02 two seats built
  incompatible answers to one issue (#1757, PRs #1786 and #1789 sharing 18 files
  and treating `NoopClient` two ways) because the second seat checked for a
  claim, correctly found none, and started.
- **One in, one out**: no second PR from a seat while its first is unmerged.
  This is what keeps the queue from growing, without anyone deciding.
- Escalate only for a **P2-or-worse finding**, a **scope boundary wider than the
  assigned item**, or **live-service impact**. Everything else is the seat's call.
- Steady mode names its own **exit condition and its destination**: when the
  scoped list is merged, `gitmoot/*` returns to **DRAIN**. The coordinator first
  completes every DRAIN activation precondition below and only then posts the
  drain marker itself rather than waiting to be told (owner instruction, note
  107313: "we need to stop and go back to DRAIN mode once those are merged").

### Drain mode

- Finish and merge the active queue; do not expand it. Do not start new issues,
  PRs, experiments, or speculative cleanup unless a security, data-loss, or
  live-service incident requires containment.
- Grandfathered transition-wave items may temporarily exceed the normal cap,
  but they count toward occupancy. No unlisted work may start while occupancy
  exceeds the cap. Each listed item loses its exemption at its first subsequent
  terminal handoff: review verdict, blocked or parked seat, merged PR, or
  explicit cancellation. Once occupancy reaches the cap, it must not rise above
  it again; never replace a completed transition-wave item with new work.
- After activation, cap the `gitmoot/*` scope at **two active implementers and
  one running reviewer**. An active implementer is a persistent seat currently
  changing code or a running engine implementation run.
- A DRAIN decision freezes admission immediately, but DRAIN is not active until
  the coordinator configures the shared daemon with `[daemon] workers = 1`;
  every active `[repos."gitmoot/*"].max_parallel` override must be absent, zero,
  or one. Apply the warm reload and verify the live worker setting plus every
  effective per-repository limit; plain `gitmoot daemon status` renders process
  arguments and is not proof of a warm-reloaded value. For a PR source, finish
  these prerequisites before marking the reconciled PR ready and merging it.
  For a note source, finish them before posting the separate activation marker.
- Before DRAIN activates, every foreground or persistent-seat review already in
  progress must reach a terminal handoff; those reviews cannot be grandfathered.
  All DRAIN reviews then run as background engine runs. Never bypass the shared
  gate with a foreground or persistent-seat reviewer.
- Before DRAIN activates, allow exactly one review-capable reviewer on each active
  `gitmoot/*` repository. The native PR watcher does not fan out reviews, so the
  coordinator enqueues each PR's single manual review.
- Prioritize merge-ready work and merge-gate integrity, then serial dependency
  chains, then resource-safety work. Rebase conflicted branches only after
  upstream merges settle. Keep drafts and backlog work parked.
- If another correction receives a new substantive P1, stop the patch loop and
  re-plan the defect class before writing more code.
- Run routine coordinator check-ins hourly. Owner messages, directives, and
  review verdicts remain immediate.
- Zero-model-token operational pipelines, including the hourly PR report, may
  continue.

## Escalation: ping your org parent, and ping again

When you need something from your **org parent** — a dispatch you cannot make, a
ruling, an unblock — **ping them.** A workflow note is durable but it is *not a
wake*: a coordinator sitting settled will not see one until something rouses it.

- **Need something from your parent → ping**, and leave the durable note too. The
  ping is the wake; the note is the record.
- **No reply within well under an hour → ping again.** Do not wait politely.
- **Only a delivery verdict of `submitted` proves delivery.** `written_to_pty` is
  delivery-*unknown* — do not blind-retry (that stacks duplicates); verify at the
  destination instead, by the recipient's status changing or by them acting.

Routing is unchanged: a seat asks its coordinator and the coordinator carries it
up. This is about being loud with your own parent, not about going around them.

**Why this is a rule and not a preference:** *reporting a blocker feels like
progress and is not.* A brief nobody dispatched is invisible to every channel
that shows work — including to the person who has to dispatch it. The
characteristic failure of an autonomous seat is ending a turn on the sentence
naming an action instead of the action; "blocked on X" is that sentence, and
pinging X is the action.

## PR & commit conventions

- **Commits**: Conventional Commits — `feat:`, `fix:`, `docs:`, `chore:`, `ci:`,
  `perf:`, optional scope (e.g. `feat(workflow): …`). Reference issues with
  `(#NNN)`.
- **Branches / PRs**: do **not** push directly to `main`. Branch, open a PR, let
  CI (`build / vet / test`) pass, then whoever holds merge authority for that
  role in the org config **squash-merges**. An explicit owner authorization is
  itself sufficient authority to merge, wherever it arrives — including a
  direct instruction to the seat, which is invisible in a coordinator's
  channels. Never hold an owner-authorized merge waiting for a process step the
  owner has waived; verify the head, not the owner's permission. One PR per
  issue, with deploy notes in the body. Cutting a public release stays an OWNER
  decision either way.
- **Scope**: preserve existing behavior unless the change requires otherwise.
- For machine-local agent notes, use a gitignored `CLAUDE.local.md` rather than
  editing this shared file. Gitignored (local-only, not in the repo):
  `/repos/` (vendored helper repos), `/dist/`, `/.gitmoot/evals/` — editing these
  never shows in `git status`.
