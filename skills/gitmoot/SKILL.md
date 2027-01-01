---
name: gitmoot
description: Use Gitmoot to get an independent review of a seat's pull request at an exact head, read the verdict and findings, pass the merge gate, send and read durable messages between org roles, read the org chart and briefs, escalate questions, and unstick runs with run show, run cancel, doctor and daemon drain. Use when the user mentions gitmoot, a review request or verdict, findings, the merge gate, org messages or escalations, design-notes issues, or the gitmoot dashboard.
license: Apache-2.0
compatibility: Requires the gitmoot CLI, git, an authenticated GitHub CLI (gh), network access to GitHub, and omp, the only runtime gitmoot runs reviews on.
metadata:
  source: gitmoot/gitmoot
---

# Gitmoot Agent Skill

## What gitmoot is for

Gitmoot coordinates a fleet of agent seats that work on GitHub pull requests.
Seats write the code themselves; gitmoot does five things around that work:

- **Reviews.** A seat asks for an independent review of its pull request at an
  exact commit. Gitmoot picks a reviewer, runs it, stores the verdict and its
  findings, and wakes the seat when the verdict is saved.
- **Durable messages** between org roles: saved first, delivered when the
  recipient can take them.
- **The org chart:** roles, their parents, panes and briefs.
- **The merge gate:** merges a pull request only with an approval bound to its
  current head and green CI.
- **The dashboard:** a read-only view of runs, roles and messages.

Gitmoot does not implement. It never writes code for you and never dispatches
implementation work; an implement run is only the record a seat writes of its
own change.

## Glossary

- **reviewer**: a registered model session gitmoot runs to review pull
  requests or answer questions (`gitmoot reviewer list`).
- **pr**: gitmoot's record of one pull request: its heads, reviews and gate
  state (`gitmoot pr show owner/repo#<n>`).
- **run**: one unit of recorded work, of type `review`, `ask` or `implement`
  (`gitmoot run show <run-id>`). An implement run is the record a seat writes
  with `gitmoot run record` for code it wrote itself.
- **review**: a run of type `review`: one reviewer's verdict on one pull
  request at one head.
- **campaign**: a label grouping related runs and notes
  (`gitmoot campaign show <label>`).
- **note**: a durable entry in a campaign's journal
  (`gitmoot note add <campaign> "text"`).

**Renamed.** The old names below were removed after one transition release:
an old command now fails as an unknown command and an old flag as an unknown
flag. Commands below drop the `gitmoot` prefix.

| Old | New |
|---|---|
| `agent <subcommand>` | `reviewer <subcommand>` |
| `agent ask`, `agent review` | `ask`, `review request --reviewer <name>` |
| `job <subcommand>`, `job run` | `run <subcommand>`, `run start` |
| `task <subcommand>` | `pr <subcommand>` |
| `workflow <subcommand>` | `campaign <subcommand>` |
| `workflow note`, `workflow show-note` | `note add`, `note show` |
| `--agent` | `--implementer` on `run record` and `run open`, else `--reviewer` |
| `--workflow`, `--task`, `--parent-job-id` | `--campaign`, `--pr-id`, `--parent-run` |

## omp is required

Every review runs on omp. `shell` is a runtime for tests that need no
model: its "session" is a command whose output is the verdict. Like every
review, it runs sandboxed in a read-only checkout of the reviewed head: it can
read that checkout, not other host paths such as `/tmp`, so print the verdict
inline (`echo '...'`). Reviewers still registered on a removed runtime are
refused; register them again with `--runtime omp`.

`gitmoot plugin install omp` installs the omp add-on that delivers messages
to omp sessions. Run it again to update; it refuses to replace a different
extension or a locally edited copy. `gitmoot plugin install agy` installs the Antigravity CLI
(`agy`) plugin (Linux only) that tracks active conversations alongside
automatic `agy` session registration. An unregistered interactive `agy` seat
started with `--conversation` is told to run the hidden `plugin agy-register`
(exact command spelled out) once: by its hook's first-turn nudge, or, when mail
waits and the seat takes no turn (after a wake or restart), by one Herdr prompt
per agy process and daemon run, never the message; delivery waits (`agy recipient is not
registered`) until it registers. Others register on `gitmoot message`. After
upgrading the `gitmoot` binary, re-run `gitmoot plugin install agy` with the
same `--home` (and registry dir) to pick up the updated hook timeout. The plugin
doctor, given `agy` as its target and run with that same `--home`, reports older
agy hook installs as `outdated` (the bare doctor checks only codex and claude). The `codex` and `claude` plugins
(`gitmoot plugin install codex`, `gitmoot plugin install claude`) give seats
running in those apps this skill and a hook that collects their messages; they
are not runtimes for runs.

Check the install before anything else: `gitmoot version`, then `gitmoot doctor`
(exit 1 lists `failed required checks:`; on a throwaway home without GitHub,
Herdr or omp, the `omp`, `gh auth` and `repo remote` failures are expected,
plus `herdr` once an org role is declared and `base branch` when run outside
a git checkout). The binary is the authority. If this skill disagrees with
`gitmoot --help` or a command's own `--help`, trust the help.
[references/CLI.md](references/CLI.md) is that help, generated from the binary.

**Home and argument order.** `--home <dir>` keeps state in `<dir>/.gitmoot`
instead of `$HOME/.gitmoot`. It is a flag of each subcommand, never of
`gitmoot` itself: write `gitmoot doctor --home H`, because `--home` before the
subcommand fails with `unknown command "--home"`. `gitmoot version --home H`
prints the `config:` and `database:` paths of that home. Put a positional name
or id right after the subcommand words and flags after it
(`gitmoot run show <run-id> --home H`,
`gitmoot reviewer subscribe <name> --runtime ...`); the other order fails with
"requires exactly one id/name". Two exceptions take every flag, `--home`
included, before the positional:
`message escalate --to <role> "question"` and
`org await withdraw --reason "why" <await-id>`. Every example here uses the
order that works. Role-aware commands read your role from `GITMOOT_ORG_ROLE`;
pass `--role <role>` when it is unset.

## 1. Record your work and request a review

Record the implementation first, so the merge gate knows who wrote the change
and can check that the reviewer is someone else:

```sh
gitmoot run record --implementer <seat> --repo owner/repo --type implement --decision implemented --pr <n> --branch <branch> --summary "what changed"
```

Use `--acting-role <role>` instead of `--implementer` when the seat that wrote
the change is an org role, not a registered reviewer (every seat created with
`gitmoot org seat add` is a role; `--implementer` with a role name fails
`reviewer "<name>" not found`). The record then prints an empty
`implementer:` and keeps the role as the run's acting role, which is what the
gate reads. The record binds to the repository and pull request (and
`--pr-id`), not to a head: one record covers every later head of that pull
request, and `--head-sha` is display only. `--repo` and `--pr` identify the
pr; add `--pr-id <id>` only to pin one review record
(`gitmoot pr show owner/repo#<n>`). Never record an implementer that did not
write the change.

Then request the review at the exact head you pushed:

```sh
gitmoot review request --repo owner/repo --pr <n> --head <40-hex-sha> --role <your-role>
```

- Gitmoot picks a review-capable reviewer and model; use `--reviewer <name>` only
  to name one. `--purpose code|security|ui|architecture` (default `code`)
  requests a different kind of review; each purpose is its own review.
- One review per head and purpose. Asking again for the same head attaches to
  a queued, running or blocked review (`state: attached`), or prints
  `state: verdict_exists` with `verdict: <decision> (already saved; no new
  review spent)`; neither starts a second reviewer. A review that ended
  `failed` or `cancelled` has no verdict, so asking again starts a new review
  of that head: that is how to retry one. To replace a saved verdict at the
  same head, pass `--supersede <run-id> --reason "why"`; the run must have
  the same reviewer, and an approval qualifies only when its reviewer declared
  no evidence mode, or while
  `gitmoot findings --repo OWNER/REPO --pr N --at-head SHA` still lists
  obligations.
- The output names the run (`run:`), the reviewer, any `hold:` lines, and a
  `watch:` command. Add `--json` for `run_id`, `reviewer`, `awaited_fact_id`
  and `holds`. Every request, `verdict_exists` included, registers a wake-up
  (`notify: ... awaited fact N`) and reports the daemon hold.
- Your role is woken when the verdict is saved. The wake is a `review_verdict`
  message in your role's inbox, typed into your session when your role has a
  registered Herdr pane. A seat with no pane (a subagent, a script) is not
  woken: run the printed `watch:` command (`gitmoot run watch <run-id>`), which
  prints the review's progress and returns when it ends, or read
  `gitmoot message inbox` when you resume. Do not loop on `review status`.
- The review runs when the daemon claims it. Without a daemon the output says
  ``hold: daemon not running: the review stays queued until `gitmoot daemon
   start` starts the daemon``: start it (`gitmoot daemon start`) or run it
  once in the foreground with `gitmoot run start <run-id>`.

Pass review instructions with `--message "instructions"`. Ask a reviewer a
read-only question with `gitmoot ask <reviewer> "question" --repo owner/repo`.
`ask` binds no head, so it refuses a message asking to review a pull request
(`#N`, `owner/repo#N`, `PR N`, a `/pull/N` link) and points to `review request`; `--force`
sends it anyway.

**Review level.** `gitmoot review level --repo owner/repo --pr <n>` decides how
much review the head needs, posts it as the `gitmoot/review-level` commit
status (as `review request` does for a fixed level), and prints `level:`, `head:`, `reason:`:

- `level1_no_review`: merge without review.
- `level2_background`: merge, then request a review of the merged head with
  `--post-merge`; the command prints that request for you.
- `level3_required`: review before merge. The status stays `pending` until an
  approved review whose `tests_run` names a check that ran settles at that head and
  nothing there is running or objecting; the daemon then turns it `success`, at
  a pushed head too once classified. A folded verdict reads `(folded from
  changes_requested)` (references/RESULT_CONTRACT.md). The merge queue re-checks
  it. Exit is 0 at every level; with `--gate`, 1 while a level 3 is unapproved.

Some paths always need review before merge without asking JEV: CI workflows
(`.github/workflows/`), migrations, dependency lockfiles (`go.sum`,
`package-lock.json`, `Cargo.lock`, ...) and Gitmoot's own merge gate and
credential code. An `*.example` or `*.sample` file never does. Every pull
request on `gitmoot/gitmoot` needs review too. JEV, an outside model, judges the rest, including deploy config, `go.mod`,
`AGENTS.md` and skills, from the title, file names and changed lines (secrets
masked, no data kept); it asks for review on deploy, CI, merge or review-rule
changes. An identical request for the same PR reuses its answer (`--fresh` asks again).

A repository can have its level set in config, for every pull request:
`level = "level2_background"` (or `level1_no_review`, `level3_required`) under
`[repos."owner/repo".review]`. It wins over the fixed paths and JEV, is not
held up by an earlier level of the pull request, and `reason:` says `config:`.
It is refused for `gitmoot/gitmoot`, which always needs review; an invalid
value prints a warning and the normal rules apply. Paths reviewed only after the merge (`background_paths`): [references/WORKFLOWS.md](references/WORKFLOWS.md#paths-that-need-no-review).

A pull request's level never drops: if an earlier head of it, or an earlier
run on the same head, was judged higher, that level holds. `reason:` then says
`ratchet:` and names the earlier decision (head, time, reason) and this head's
own judgement. A level 3 that came from JEV being unreachable does not hold. A
truncated diff that JEV judged level 2 with level 3 close behind (p >= 0.30)
is level 3 (`truncated_near_tie`). If the record of earlier levels
(`review-levels.jsonl` in the Gitmoot home) cannot be read, the level is 3
(`history_unreadable`); if another run keeps it locked for over 10 seconds,
the level is 3 (`history_locked`) and nothing is recorded.

## 2. Read the verdict and re-review after a fix

```sh
gitmoot review status --repo owner/repo --pr <n>
gitmoot run show <run-id>
gitmoot findings --repo owner/repo --pr <n>
```

- `review status` prints the gate state and one line per review: state,
  head, reviewer, `verdict=`, `evidence=` and the findings count. It and
  `run show` are the source of truth for a review.
- `run show` prints `decision:` and `summary:`, and the full result under
  `payload.result`: `decision`, `severity`, `findings`, `tests_run`,
  `evidence`. Failed result checks (a verdict that accounts for nothing) are
  under `payload.result_checks` and in `gitmoot run events <run-id>` as
  `result_checks_failed`. The result fields are in
  [references/RESULT_CONTRACT.md](references/RESULT_CONTRACT.md).
- `findings --repo --pr` lists each finding with its `STATE`; add
  `--at-head <sha>` to list only what the merge gate still demands at that
  head.

A verdict is `approved` or `changes_requested` (with a `severity` of `P0` to
`P3`); `blocked`, `failed` and `cancelled` mean the review did not finish.

- **`failed` or `cancelled`:** request the same head again; that starts a new
  review of it.
- **`blocked`:** requesting the same head again does not retry it. The blocked
  review keeps its claim on the head, so the request prints `state: attached`
  and the same run with `(blocked)`. Read why with `gitmoot run show <run-id>`
  (`why_stuck`) and what it needs with `gitmoot run gates <run-id>`. Then
  either clear its gates (`gitmoot run gates clear <run-id> --need "text"`;
  clearing the last one runs it again), re-queue the same run with
  `gitmoot run retry <run-id>`, or cancel it with `gitmoot run cancel <run-id>`
  and request the head again for a new review.

To act on `changes_requested`: fix, push, and request a review of the **new**
head. A new head is a new review; asking again for the same head only returns
the verdict it already has. A finding closes only when a later review cites
its UID as `continues_uid` with `"state": "answered"` and evidence (see
[references/RESULT_CONTRACT.md](references/RESULT_CONTRACT.md#the-findings-ledger)); an
approval that does not cite it leaves it open.

## 3. Merge rules

The gate merges a pull request only when all of these hold at its current head:

- an approval bound to that exact head, from a reviewer who is not the
  recorded implementer (an approval of an older head does not count);
- no review at that head still running, and none that requested changes,
  blocked or failed;
- no open finding of severity P0, P1 or P2 at that head (P3 never blocks);
- green CI, mergeable, not a draft, and a branch the base has not moved past
  in a way that needs an update (the gate never updates a reviewed branch).

When automatic merge is on, the daemon merges on its own once the gate passes.
`review status` prints whether it is on. To ask for a merge explicitly, comment
`/gitmoot merge` on the pull request. The comment runs the gate even when
automatic merge is off and always replies with the outcome. Your role's
`merge_rule` from the org chart applies to that comment: `self` may merge,
`owner` refuses a role that is not the root, `none` refuses.

**Automatic merge off.** When `review status` says "native auto-merge disabled
by operator kill switch", the daemon never merges by itself. If your role's
`merge_rule` is `self`, comment `/gitmoot merge` once the head is approved and
CI is green. Otherwise ask the role that may merge (your coordinator, or the
owner).

**The `gitmoot/merge-gate` status is Gitmoot's own, not CI.** It shows what
the gate last decided at that head, and the daemon updates it on its next poll. For a pull request the daemon saw open, it or `gitmoot/review-level` left pending turns `error` on an eligible poll after it merges, never success; a pull request closed without merging is left as it is (timing and exceptions: `references/WORKFLOWS.md`).
Wait on your CI checks, not on it: `gh pr checks --watch` also waits on this
status. Read the gate's actual answer with `review status` or `/gitmoot merge`.

**When a merge is held**, the reason names the remedy. The common ones:

- *No implement run recorded* (an attribution gap): run the `run record` from
  section 1, then `/gitmoot merge` again.
- *No approval bound to the current head*: request a review of that head.
- *Shared-commit review gate* (the pull request carries a commit that is the
  head of another pull request's `changes_requested` review; the reason names
  that pull request, its review job and the commit): get the other pull
  request approved at that commit, or drop the commit from this pull request
  and request a review of the new head.
- *The repository requires GitHub's merge queue*: gitmoot cannot merge
  through it, so `/gitmoot merge` never succeeds there. Enqueue the approved
  head yourself, if your `merge_rule` allows you to merge:
  `gh pr merge <n> --repo owner/repo --squash --match-head-commit <40-hex-head>`.
  GitHub refuses if the head moved. The queue picks the merge method and
  re-runs CI before merging, which takes a while; `gh pr view <n> --json
  state,mergeCommit` shows when it has merged.
- *The branch is behind its base*: the gate never updates a reviewed branch
  itself. Update it, push, and request a review of the new head.
- *A draft*: held open on purpose until it is marked ready.
- *Low-risk auto-merge left it open* (a repository with
  `auto_merge = "low_risk"` merges by itself only level 1 or 2 heads, and
  never one labelled `hold` or `do-not-merge`): a person merges it on GitHub.

Never merge around a held gate on your own authority.

**Stalled pull requests.** `gitmoot pr stalled [--repo owner/repo] [--json]`
lists open pull requests stuck between two steps, with the owning seat and a
suggested next command:

- `no_ci_on_head`: no check ran 30 min after the head commit (conflict, draft);
- `required_check_missing`: others ran, but a required check never reported;
- `ci_red`: a required check has failed for 6 h. A label listed in
  `[pr_stalled] ci_red_skip_labels` exempts a pull request. On a complete
  check list, a cancelled job no longer counts after the same check passes
  or fails in a newer run or attempt of the same app, workflow and event.
  A skip does not clear a cancellation;
- `waiting_for_merge_train`: ready, and red only on checks listed in
  `[pr_stalled] merge_train_checks = ["owner/repo: check"]`, which the train
  turns green. In the digest only, no alert to the seat;
- `awaiting_review`: level 3 (or no level recorded), green, and no review
  requested or running at the head for 1 h;
- `green_not_merged`: level 1 or 2 and green, or level 3 approved and green,
  for 2 h, with no merge gate making progress;
- `draft_stale`: a draft for 12 h.

"Green" means every required check of the base branch passed (every reported
check, when the required set cannot be read). Gitmoot's own `gitmoot/*`
statuses are not CI, and a head with more than 100 checks is listed as
"checks truncated" and never judged green. A pull request no CI can run for
(no `.github/workflows/*.yml` on its base branch, its head or the default
branch, and a base known to require no check) is listed as "no CI configured"
and never flagged `no_ci_on_head`; the other states still apply. If any of
those can't be read, it is treated as having CI.

The owning seat is the role the pull request's records name (implement run,
first review requester, PR owner) while it is live. When that seat is gone the row says
"owner gone: <role>" and the alert goes to the repo's coordinator, the
shallowest live seat scoping the repo; with no recorded seat at all it goes to
the repo's most specific seat. Blocked-task alerts route the same way.

With `[pr_stalled] enabled = true` the daemon runs the same check every
`interval` (30 min) per repository and sends each stalled pull request's seat
at most three alerts per head and state; the seat's parent gets one digest a
day. To silence a pull request that is stuck on purpose, until its head moves:
`gitmoot pr hold owner/repo#N --reason TEXT` (`--clear` removes it). The hold
records your role.

A task blocked because its pull request closed unmerged is not alerted while
the pull request stays closed (it alerts again if the pull request reopens).
To retire a pr record nothing can move forward:
`gitmoot pr dismiss <pr> --reason TEXT [--json]`. Only its owning seat, that
seat's coordinators or the repo owner may; it refuses while a job is live or
when the record is already final, and records your role and the reason as a
`task_dismissed_manual` event.

## 4. Messages

```sh
gitmoot message peers
gitmoot message send <address> "text"
gitmoot message inbox
gitmoot message show <id> --thread
gitmoot message reply <id> "text"
```

herdrup checks `mailbox capabilities --json` for support and home, then sends
the full list to `mailbox sync --json`. Local mail needs no GitHub or org role.
Use `peers`: old names work until reused; new holders never get earlier mail.
Offline mail waits for return. Local mailbox notifications include the sender,
message preview and exact reply command. Mailboxes grant no other rights.
A live OMP agent can still be missing its inbox add-on. `peers`, queued sends
and replies, and `mailbox sync` report `"inbox":"unregistered"` in JSON when
no registration is found. This can be temporary at startup. Do not resend.
If it persists, have the owner run `gitmoot plugin install omp` and start a
fresh session when safe. No warning does not guarantee delivery.
After 20 sends or replies between two mailboxes in either
direction, ask the owner: only their input to either agent resumes mail, not
renames or restarts. Registered seats keep their roles and have no such limit.

Flags go after the positional arguments. A message is saved before it is
delivered, so "sent" and "read" are separate facts. `send` and `show` print the
notification state:

- `queued`: saved, not yet delivered. The recipient may be busy or offline, or
  its pane is unbound. The message stays in its inbox and is delivered when it
  can take it.
- `submitting`, then `submitted`: being delivered, then delivered to the
  recipient's session.
- `uncertain`: delivery may or may not have happened.
- `stalled` or `failed`: delivery stopped trying; the message is still saved
  in the recipient's inbox.
- `stopped`: the wake was at least 7 days old and its recipient, checked at
  that time, was not registered or had no seat, so gitmoot stopped waking it.
  The message remains available in the recipient's `message inbox`; the
  sender gets one notice per pass listing such messages and the reason.

So "delivered" is `submitted`, and "deferred" is a `queued` message whose
reason ends in "notification deferred": delivery is waiting until the recipient
can take it (a pane in a state other than idle/working is named, e.g. `state blocked`). After 3 minutes undelivered, the
sender of a role message gets one notice of the wait and reason (and `[org] held_wake_watcher` a copy; see references/WORKFLOWS.md);
for system wakes (awaited facts, events) the seat's org parent is told after 15. An omp add-on names the gate branch, e.g. `dialog (no_tui_handle)`, and admits an idle pane after 10 minutes
without operator input. If a wake stays stuck, ask the recipient's coordinator to check the pane. Routine mail to a coordinator waits up to 10m and arrives as one wake; send `--urgent` when it must wake at once, or `--fyi` when it needs no answer (references/WORKFLOWS.md).

Read your inbox when you start or resume, and keep message ids in handoffs.

## 5. Org: chart, brief, escalate, awaits

```sh
gitmoot org chart
gitmoot org brief --role <role>
gitmoot org seat status [--role <role>] [--json]
gitmoot message escalate --to <role> "question"
gitmoot org await list
```

- `org chart` shows each role under its parent. A live Herdr quota wait shows as
  blocked with the UTC reset if known (`--json`: `provider_wait=usage_limit`,
  optional `provider_reset_unix_ms`). `org brief --role <role>` includes message help.
- `org seat status` is a read-only, one-call snapshot for a seat after waking
  or compaction: its open PRs (head, recorded review level, CI rollup, merge
  state), active or last-24h review runs, waiting awaited facts, and open
  `review-p2` issues labelled `agent:<role>` in its scope repos. It opens the
  local store read-only (never creating `gitmoot.db` if absent; local sections
  return empty with a note), and expands wildcard scopes (`org/*`, `*`) against
  local known repositories while disclosing that discovery limit in a note.
- `message escalate` asks a question of a role above or below you on the
  chart: your parent by default, or the role given with `--to`. Questions to a
  role on another branch are refused. The asker or the addressed role closes it
  with `gitmoot message resolve <id> --answer "text"`.
- Awaits are the wake-ups gitmoot owes you. `review request` creates one for
  you. To wait for a review someone else requested, use
  `gitmoot org await review --repo owner/repo --pr <n> --head <sha> --ttl 12h`.
  End a wait you no longer need with
  `gitmoot org await withdraw --reason "why" <await-id>`.
- A role can be bound to an agent on another fleet machine that dev2306 reaches
  through Herdr federation:
  `gitmoot org seat bind --name <role> --agent <machine>/<agent>`, where
  `<machine>` is the saved Herdr machine's label or id (`herdr machine list`).
  It is stored as `pane = "agent:<machine>/<agent>"`. `org chart` and
  `org validate` show that agent's live state. Messages to the role stay
  `queued` with the reason "recipient is on another machine; delivery waits for
  that machine's gitmoot client": gitmoot never types into a remote pane. They
  are delivered once that machine runs a gitmoot client (#2710). An unqualified
  `agent:<name>` binding never matches an agent on another machine.
- Binding a role (`org seat bind`, local or remote) retires the role's
  notifications that have waited longer than `--retire-older-than` (24h by
  default; 0 retires everything waiting from before the bind). A new agent is
  then not handed weeks of stale mail as new work, and a routine re-bind
  keeps recent work pending. The messages stay readable in
  `gitmoot message inbox --role <role>`. Bind prints both counts, retired and
  kept pending (#2721).

## 6. When something is stuck

```sh
gitmoot run show <run-id>
gitmoot run cancel <run-id>
gitmoot doctor
gitmoot daemon status
gitmoot daemon drain --timeout 15m
```

- `run show` reports the state and, for a stuck run, `why_stuck` and a
  suggested action. `gitmoot run events <run-id>` lists what happened.
- `run cancel <run-id>` cancels one run.
  `gitmoot run cancel --state blocked --older-than 7d` only previews the old
  blocked runs it would cancel and changes nothing; add `--yes` to cancel
  them: `gitmoot run cancel --state blocked --older-than 7d --yes`.
- A `blocked` run lists what it needs with `gitmoot run gates <run-id>`. Clear
  one with `gitmoot run gates clear <run-id> --need "text"`; clearing the last
  one runs it again.
- `doctor` checks the install, the daemon, stuck runs and the runtimes;
  `--json` for scripts.
- `daemon drain` stops claiming new runs and waits for the running ones (up to
  `--timeout`), for example before a restart. `gitmoot daemon drain --clear`
  resumes claiming.

Do not start or stop daemons, cancel other roles' runs, or release locks unless
the user asks for it.

## 7. Design-notes issues

P3 findings never block a merge. When a pull request merges with open P3 findings, the daemon files them on that repo's weekly `[design-notes] owner/repo YYYY-WNN` issue (labelled `design-notes`, one comment per merged PR) and messages the review requester ("Advisory; nothing blocks"). Repos with Issues disabled record them as skipped. The notes are advisory: check the default branch first, pick up what is worth doing, and close the issue once every note is triaged.

## 8. Release boards (opt-in)

Default is **off**. An enrolled seat whose process is locally pinned in `config.toml` (never `--role` or env vars) coordinates scoped work with `gitmoot board` (`open`, `claim`, `post`, `current`, `changes`, `confirm`, `subscribe`, `revoke`, `close`) and owner-only retired reconciliation via `gitmoot board unresolved` and `gitmoot board reconcile` (even while `mode = "off"`). A board post never authorizes work, overrides a hold, passes a gate or completes a directive; keep `gitmoot message` for private exchanges and authoritative handoffs. Full contract and CLI workflow: [references/BOARDS.md](references/BOARDS.md#cli-workflow).

## More

- [references/WORKFLOWS.md](references/WORKFLOWS.md): end-to-end walkthroughs, including a no-model review on a throwaway home.
- [references/RESULT_CONTRACT.md](references/RESULT_CONTRACT.md): the review result a reviewer returns.
- [references/SAFETY.md](references/SAFETY.md): locks, isolation and the gate's guarantees.
- [references/WORKSPACES.md](references/WORKSPACES.md): remote workspaces, a VM per seat and issue or PR, and the `workspace` / `ws sh` CLI contract.
- [references/BOARDS.md](references/BOARDS.md): release board contract, opt-in pins, rollback and CLI workflow.
- [references/HUB.md](references/HUB.md): the hub API over Tailscale, client certificates and `gitmoot hub machine`.
- [references/CLI.md](references/CLI.md): every command's `--help`.
- The dashboard: `gitmoot dashboard` prints a snapshot; `--web` serves it read-only with job instructions, answers and messages, so publish only its `--public-addr`.
