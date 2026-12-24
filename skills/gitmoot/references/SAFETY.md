# Gitmoot Safety Reference

What gitmoot enforces today, and what a seat must not work around.

## Scope and ownership

- Pass `--repo owner/repo` whenever more than one repository is in play; a
  repository must be registered (`gitmoot repo list`) before gitmoot acts on it.
- A seat implements on its own branch. A review only reads: it never
  commits, pushes or opens a pull request.
- Do not merge with `gh pr merge`, `git push` to the base, or an admin override
  to get around a held gate. The gate is the merge authority; see section 3 of
  [SKILL.md](../SKILL.md) for what to do when it holds.
- Do not start or stop daemons, register or remove reviewers, cancel other roles'
  runs, or release locks unless the user asks.

## Locks

- **Repo checkout locks.** One lock per registered checkout. The daemon polls a
  repository and runs anything that touches its checkout while holding it, so
  two runs never mutate the same checkout at once. Merges take the same lock.
- **Runtime session locks.** A run on a resumable runtime session locks
  `runtime:<runtime>:<session>` while it runs, so two runs never drive the
  same session at once. omp starts a fresh session per run, so omp runs do not
  contend for it.
- **Merge serialization.** Merge attempts are serialized per base branch.
- The daemon runs one run at a time by default (`--workers 1`). Raise it only
  for independent runs (distinct checkouts and sessions).

## Review isolation

- Every review runs in its own throwaway worktree checked out at the exact head
  under review, never in the registered checkout. The worktree is removed when
  the run ends.
- A background `ask` without a task gets a throwaway worktree too, cut from the
  freshly fetched default branch of `origin`, not from what the registered
  checkout has checked out. When the fetch fails it uses the checkout's own
  commit and records the job event `readonly_worktree_fetch_fallback`. An `ask`
  from a comment runs in the registered checkout; only when that is busy does it
  get a worktree, cut from the last fetched state of the default branch.
- A review seat is read-only: on Linux the runtime runs under a Landlock
  sandbox that allows writes only to the run's scratch space and caches, and a
  separate runtime profile. A review requested with `--no-execution` may run no
  program but the runtime itself.
- On Linux, when the `sandbox-exec` launcher runs with effective UID 0 (root), every sandboxed runtime also runs in
  its own PID and mount namespace with its own `/proc`: it cannot see or signal
  any host process (`kill -1` reaches only the seat), and everything it started
  dies with it. If the namespace cannot be created, the run fails instead of
  running unisolated. A non-root daemon's seats get no namespace; they cannot
  signal other users' processes, but can signal the daemon user's own. A
  namespaced runtime killed by a signal is reported as exit `128+N` (for
  example 143 for SIGTERM) rather than as a signal.
- A review seat gets no GitHub credential. The host fetches the exact-head CI
  check runs (and failing job log tails) with its own credentials and appends
  them to the review prompt.
- The disk guard refuses new dispatches when the gitmoot home's filesystem is
  below its free-space floor (`[disk_guard]`, default 2 GiB and 5%).
- **Worktree roots and `[[worktrees.retired]]`.** Moving `[worktrees]` to a new
  root keeps each former root — together with its `mount_point`, `mount_source`,
  and `mount_fstype` keys — as a `[[worktrees.retired]]` entry so existing
  worktrees there can still be reopened, cleaned up, and accounted for. Retired
  roots never serve new allocations. Their `fuse.sshfs` mount keys also keep
  checkouts still on that mount out of review and janitor host-disk capacity
  measurement. An `unavailableRetiredRoots` warning from `gitmoot doctor` means
  a retired root failed preflight (for example, its mount is absent), so cleanup
  of worktrees under it waits rather than treating missing paths as removed.

## The merge gate

- It merges only with an approval bound to the pull request's current head and
  green CI at that head. An approval of an older head never carries forward.
- It never updates a reviewed branch: if the base has moved in a way that needs
  an update, it holds and asks for an update plus a new review.
- It never counts the implementer's own review. Who implemented comes from the
  implement run a seat records with `gitmoot run record`; record only the
  implementer or role that really wrote the change.
- It holds a pull request with a dirty local checkout, a draft, or an open P0 to
  P2 finding at the head.
- It holds a pull request that carries a commit another review rejected: if any
  commit in the pull request is the head of a `changes_requested` review on
  any pull request of the repository, it merges only after a later approval at
  that exact commit. The pull request's own earlier `changes_requested` head is
  also answered by an approval of its current head recorded after it (the
  ordinary fix round). A split-review part approval answers only the same part
  on the same pull request. Post-merge reviews neither hold nor clear. GitHub
  lists at most 250 commits of a pull request; past that the gate also reads
  the full base...head range and checks every commit either one names, and if
  it cannot list the commits it holds. This check runs only once review, CI
  and low-risk eligibility pass. A rebased copy of a rejected commit (a
  different SHA) is not matched.
- `[repos."owner/repo".merge_gate] auto_merge = false` turns automatic merging
  off for a repository; `/gitmoot merge` still runs the gate on request.

## Unavailable roles

An org role can carry an unavailability incident after a provider quota
rejection, until the provider's reset time. `gitmoot org status` and
`gitmoot org chart` show it as `UNAVAILABLE`. An incident holds only dispatches
on the runtime recorded on it. Incidents recorded on a removed runtime (`codex`,
`claude`, `kimi`) are history: they never refuse an omp or shell dispatch. Only
an incident with no recorded runtime, or one whose stored runtime is neither
current nor a removed one (a corrupt row), holds the whole role. An incident
clears at its reset time or on the role's next successful run on that runtime.
`gitmoot org seat clear-unavailable NAME` clears it by hand.

## Files and secrets

- Do not commit generated data, caches, logs, secrets, session archives or
  large outputs unless asked.
- Redact secrets from summaries, findings, messages and quoted output.
- Remote (E2B) reviews never receive the host GitHub token; they read the
  repository through a short-lived, repository-scoped lease.

## When to stop

Stop and say so, in `needs` for a review or in a message to your parent role,
when the work needs credentials you do not have, a decision only a human can
make, or a change to a branch or repository you do not own.
