# Release board contract, version 1

Design for [#3464](https://github.com/gitmoot/gitmoot/issues/3464); see [CLI workflow](#cli-workflow) below for the installed commands. A board answers **who can act on this release now, and on what evidence?** It is a scoped view, not a second task system, chat room or approval path. Default: **off**. A missing board must never stop a release or make it easier to pass a gate.

## What still decides

| Question | Authority today | What a board may show |
|---|---|---|
| What was recorded? | Campaign journal: saved note ID, campaign, author attribution and time. A note is not proof of the event it describes. | An authorized reference, never the body. |
| Who was assigned work? | The original assignment and org scope. A task's guarded transitions and operation claims govern that task. | An advisory work reservation or conflict, not a task lock or a grant. |
| Was an order accepted, completed or cancelled? | The saved directive and its distinct receipts. A receipt retires the corresponding pending notice; repeated acknowledgment does not reopen it. | A link to the current phase, never a receipt. |
| Is a requirement met? | The exact source record: check run, independent review and merge gate, merge result, installation record or independent live verification. | Separate facts, each with its own source. A green check cannot prove deployment. |
| Who must hear? | Direct messages, addressed event routes, mandatory notices and awaited facts. An observer rule grants no board access. | Optional updates for eligible participants only. |
| Did it arrive? | The durable wake outbox, claim and finish receipts, including any coalesced survivor. A submitted message is not proof anyone saw it. | Delivery evidence, not acceptance or action. |

**Off-path example:** send the assigned operator a direct message and retain its ID. They can still use `gitmoot message inbox` and `gitmoot message show 37`. For an independent verdict use `gitmoot org await review --repo example/widget --pr 42 --head aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --ttl 12h` and inspect `gitmoot org await list`. That wait rechecks the exact subject at registration. Neither the review nor the direct path needs a board or its cursor. See [handoffs](WORKFLOWS.md#hand-off-with-messages) and [review isolation](SAFETY.md).

## Boundary and responsibility

One board per **(project, release attempt)**. Project is the canonical owner/repository, not a display name. Attempt is a durable, opaque release ID, not a PR number or a timestamp. Each generation pins one full immutable revision and a monotonically increasing epoch. Retrying a check is not a new release. Returning to an old revision creates a new epoch, never a revival. Scope every operation, receipt, dependency, index lookup and cursor by this identity; include the role and membership generation for private state.

Before opening, record exactly one accountable release owner, the authorized opt-in roster and its source, allowed scopes, expiry, mode and assignment block. No implied membership by parentage, repo access, mention, review request or possession of an ID. Bind the acting principal to an independently verified current seat or authenticated machine/role; intersect with current org scope, explicit membership and the requested operation. A role flag, environment variable, sender label or shared account alone is not authentication. Where no trusted binding exists, **deny**. Do not enable a new endpoint or grant privileges to make the experiment work.

Check again on every read, write, subscription, export, cursor use, claim and immediately before handoff. Revocation or loss of the binding closes access, even to old pages. Return the same unavailable result for an absent board and an unauthorized reader, without counts, IDs or timing hints in diagnostics. Independent reviewers and review runtimes must not receive board context through any route, including inherited prompts, tools, artifacts, notifications and summaries. Exclude a participant acting as reviewer for that attempt. Never feed board content into verdicts or change reviewer selection.

| Accountable function | Obligation |
|---|---|
| Release owner | Confirm membership, assignments, release identity, direct fallback, stops and final decision. |
| Test owner | Verify exact checks, retries, release gates and isolation with an independent reviewer. |
| Delivery owner | Reconcile waits, receipts, pending work, rollback and direct handoffs. |
| Evidence owner | Verify membership of changes, event provenance, coverage, corrections and gaps. |
| Privacy owner | Approve the metadata allowlist, access boundaries, expiry and aggregate disclosure. |
| Performance owner | Freeze assignment, measure costs and report comparisons and uncertainty. |

Map these functions to accountable participants before enrollment. Functions may overlap except where independence is required. None confers new authority.

### Local storage and rollback

Upgrading the local binary and opening the writable database applies an **additive migration** to new and existing homes. Back up the database with a consistent SQLite backup and save the current configuration first. Restart the daemon and any other long-lived process using the database on the new binary. No new service, network route, certificate or permission is needed. The storage layer alone neither starts a board nor sends notifications. Leave the section absent for ordinary coordination.

For an isolated rehearsal, the following **invented** entries in the private home’s `config.toml` describe one opt-in. The org must already grant `build` scope over `example/widget`. The owner separately records the consent and assignment. Never pin a reviewer, shared shell, general-purpose runner or launcher shared with review work.

```toml
[boards."example/widget"]
mode = "shadow"
activation = 1
attempt = "r7"
owner = "build"
roster_source = "consent-7"
members = ["build"]
reviewers = ["review"]
allow_export = false
preserve = []

[boards."example/widget".seats.build]
boot_id = "00000000-0000-0000-0000-000000000000"
pid = 412
start_ticks = 71234
```

An operator must independently identify the dedicated seat process that **directly** starts the local command. Record that process's PID, Linux boot ID (`/proc/sys/kernel/random/boot_id`) and start ticks (field 22 of `/proc/PID/stat`, counting the parenthesized name as one field). An intermediate shell, a restarted seat or an unsupported host has no matching proof. Reverify before replacing a pin. Never derive it from a request, role label or environment. Local access assumes the operator controls the home, its configuration, the database and that dedicated process. This is not isolation from someone who can edit those files or control that process. If that boundary cannot be guaranteed, stay off. Keep the two files owned by the operator, unlinked and not writable by others.

Use one lowercase project key and one active attempt per project. List the exact eligible org roles (lowercase letters, digits and hyphens), not a wildcard. The current org scope, exclusions, archive status and actual review work still apply. Use opaque identifiers of 1–64 ASCII letters, digits, dots, underscores, colons or hyphens, starting with a letter or digit, for attempts and roster references. An epoch is allocated across the store; never assume the next one is the previous value plus one.

To stop, atomically set `mode = "off"` while **keeping** the positive `activation`, attempt, roster, owner pin, exclusions and the `preserve` list of held attempt IDs. Ordinary access stops on policy recheck. Restore direct work without waiting for cleanup. Keep the upgraded daemon running until its next maintenance pass has retired open generations. Check pending and uncertain deliveries without resending blindly. Only the authenticated owner may reconcile retired work against existing direct references while off. This does not reopen the board or settle the referenced obligations. A minimal off switch without the full roster grants no reconciliation rights.

Closing ends unread access, including continuations. A new owner who was not enrolled must use the reconciliation path, not the team's old roster or history. A direct message, directive or review wait must reach the responsible role or the owner taking over. Leaving the board does not cancel a direct obligation for that project. If the recipient leaves the org, loses project scope or is archived, hand it to the current owner instead. Mail without a project requires both parties on the roster. If a claim was already unowned at close, including through expiry, the owner can hand it to another roster member directly. A pending wait at its deadline or for a superseded head is not a handoff.

Only then revert binaries if needed, leaving the additive schema in place. Do not restore an older database over new obligations. Keep routine retention running on the upgraded version. A missing project cannot authorize purging; unreadable policy denies access without deciding which records may be erased. Holds, unreconciled work and uncertain deliveries block deletion. Resolve those exceptions with the owner, not by dropping tables.

`allow_export` defaults to false. Even with approval, only an enrolled owner can obtain the closed team's total participant contributions. Fewer than three distinct contributors yields only a suppression notice. No role, event, time, per-kind breakdown or live counter is exported. This is not an observer feed.

For another attempt or a restart after disabling, use a **higher activation**, reconfirm the roster, and open a fresh generation. Never reuse an activation or reverse a stop by restoring an old configuration. Changing attempt, mode or activation invalidates the previous generation. Reconcile the old attempt before switching.

## Interface and invariants

The following are operations, not shell syntax. Use the existing SQLite writer boundary, journal identities, event routes, awaited facts and outbox. No separate service, agent polling or extra CI. Keep an ordered change history and an indexed current view. All writes have a stable caller operation ID and expected epoch. Within the authorized scope, equal replay returns the original result, changed input with the same ID conflicts, and stale writers cannot affect a new epoch. Commit the change, current view and any owed delivery atomically, or commit none.

- **Open / replace / close:** only the authorized owner can open or replace. Revalidate opt-ins at replacement. Supersede the old generation, invalidate readiness, subscriptions, unread delivery and reservations together. Never transfer success to a different revision. Close, expiry and rollback prevent further board action. Return unresolved work and direct fallback references to the authorized owner; never close the underlying obligations.
- **Post / claim / release / transfer:** record a typed event against a canonical work scope (a set of stable component or task IDs). Intersecting sets overlap. Reserve the entire set in one transaction. Exclusive claims conflict with other active exclusive claims; advisory claims report overlap but do not exclude. Transfer requires current holder release and an eligible accepting assignee under the original assignment. An offer outside that assignment cannot displace an earlier offer. Revoking a recipient withdraws their offers without transferring the claims. Record both sides; no implicit takeover on disconnect. An expired or explicitly abandoned claim is visibly unowned, not done. Escalate stale ownership directly.
- **Read current / changes:** return owner, affected scope, exact revision, evidence references, next action, responsible role or named unblocker, sequence and continuation. A cursor is an opaque position in the authorized ordered stream, not a credential. Bind to scope and epoch; reject stale cursors with a scoped resync, never silently skip a gap. Page requests are repeatable. Advance consumption only for confirmed items, not the maximum ID fetched. Preserve holes when ranking changes delivery order.
- **Wait / resolve / cancel:** name one responsible role, exact subject and source, all required conditions, deadline and escalation route. Register and recheck committed evidence in the same transaction. Reject cycles. Emit at most one actionable wake for the last satisfied prerequisite, not one per event. Deduplicate against existing addressed delivery for that recipient and subject; never consume or mute a mandatory notice. Expire, cancel or supersede explicitly. No suspension of unrelated work.

### Events and evidence

A change has `project, attempt, epoch, revision, sequence, event_id, kind, basis, scope, actor, responsible, next_action, occurred_at, observed_at` and, where applicable, `recipient, unblocker, dependency_ids, source_kind, source_id, source_version, replaces, expires_at`. Use UTC, stable identifiers and enumerated actions, not executable text. The store assigns sequence in commit order. Keep source time separate from observation time; missing source time is unknown. Use the same typed metadata for replay, with roles and identifiers consistently pseudonymized across related records.

| Kind | Meaning |
|---|---|
| `claim` | Record `claim_id`, `claim_action` (`reserve`, `release`, `abandon`, `transfer`) and `claim_mode` (`exclusive`, `advisory`). A transfer names `claim_from` and the accepting `successor`. `next_action` is separate. |
| `finding`, `warning` | Record a result or risk without changing a gate. |
| `question` | Address a request to one eligible participant. |
| `blocked` | Name a missing prerequisite and its unblocker. |
| `ready` | Offer a handoff, with the next action and its owner. |
| `done` | Report a finished step, not completion of a directive or release. |
| `superseded` | Point to the invalidated event or generation and its replacement. |

Basis is **observed** (a recorded occurrence), **hypothesis** (an interpretation) or **verified** (a trusted source proves the exact condition). Only the trusted evidence adapter may assert verified. A participant cannot promote a post by supplying a source ID. Require authorized, retrievable evidence for verified results. Record check failure, check success, approval, merge, installation, verification and rollback separately. Match repository, attempt, revision, check identity and run attempt, review purpose, artifact and destination as applicable. Never treat silence, a preview, an unrelated green run or a prose assertion as success.

Deduplicate by source namespace, scoped identity, source event ID and version. Append corrections with explicit supersession. Order by authoritative version within a subject, not arrival time. Retain late evidence without reversing newer state; contradictory or incomparable evidence means unknown until reconciled. Recover gaps from authorized existing records with a durable cursor, not a new network poll. Require an authoritative, current full membership record for a batch: base and batch revisions, complete member PR/head pairs and active status, revalidated on split, withdrawal or replacement. Eligibility, ancestry and a cached label alone are insufficient. Without that source, leave membership unknown and existing alerts intact ([#3457](https://github.com/gitmoot/gitmoot/issues/3457)).

#### What the evidence reader can establish

Upgrading from the first board schema adds a checkpoint for each generation, receipt fingerprints, restoration links and a review lookup index. Use the same backup and restart procedure above. Reverting the binary leaves those additions in place. Keep boards off during rollback; an older binary cannot refresh verified facts.

The reader is **not enabled**. No command supplies trusted evidence. Today there is no independently authenticated complete roster, installation log or live verification feed. A board cannot fill those gaps from posts, branch names, check summaries or messages. Continue using the ordinary direct handoff. No new GitHub requests, CI jobs or access grants are needed.

In an isolated rehearsal, the daemon reads a complete local history for one generation. Each source supplies its own identity, event IDs, times and order. The reader saves its position with the resulting changes. After an interruption it can replay the full history, including retries. A missing or contradictory cut withdraws current evidence. Resolve it from the authority, not by resending the last green result. If the board cannot store a correction, it rolls back to direct work.

- **Checks:** match the tested revision, app, workflow, event, run and attempt. Require the workflow from the recorded base, all required checks, no skips and a current base. A newer retry displaces the prior result.
- **Membership:** require the delivery binding and complete ordered roster, including nested changes, withdrawals and replacements. A split immediately invalidates the predecessor; wait for every live child. A member must be new to the train, not inherited from its base. Gaps that prevent that distinction leave membership unknown.
- **Approval and merge:** for a proven member, use the independent tested verdict at that exact head. A skipped implementation cannot prove authorship. Unknown authorship means unknown independence. A review completed in the same recorded second as the merge cannot prove it came first. A request still pending at merge stays pending for that decision, even if it completes later. Conflicting merged heads establish neither approval nor merge. Record the forge's actual merge commit and time separately. Neither result proves installation.
- **Installation and verification:** follow each component and destination across attempts. Match the delivery record, revision, tree and artifact. The verifier must be distinct from the installer and name the exact installation. Replacement, withdrawal or rollback ends that verification, even if an old build is restored.

Each generation remembers up to 10,000 distinct installer and verifier receipts, including ones that did not match the release. If a new ID first appears with conflicting contents, neither version wins. A newer complete snapshot must resolve it. A missing or rewritten established receipt invalidates the proof. Corrections need a new ID. Exceeding capacity rolls the board back to direct work.

If a complete snapshot restores withdrawn evidence after a gap, it appears again in unread changes at a new position. History keeps the withdrawal and links the new observation to the original source through `restored_from`. Once the generation ends, the current view retains outstanding work but no verified readiness.

### Delivery and rollback

| Mode | Allowed effect |
|---|---|
| Off / A | Current coordination only. No board capture, content, new waits or turns. |
| Shadow | Compute both candidate routes from the same authorized metadata. Record reasons and costs in isolation. No real sends, claims on ordinary mail, wake obligations or model turns, including after re-enable. |
| Shared / B | Attach eligible unread team changes only during normal work. No idle wake. |
| Selective / C | Attach relevant changes only: direct recipient, owned dependency, role responsibility or intersecting claim. Wake only the responsible eligible participant on verified clearance. |

For normal activity, cap the **entire** optional addition at 8 changes and 2,048 UTF-8 bytes per turn, including identifiers and cursor. Direct requests first, then warnings and blockers, then routine changes; break ties by sequence. Preserve every omitted item for an explicit read. Never split a character or an identifier; return a bounded continuation rather than a partial record. Suppress self-echo, redundant summaries and automatic responses. No replies required. Preserve exact IDs independently of previews ([#3455](https://github.com/gitmoot/gitmoot/issues/3455)).

Use the existing outbox delivery verdict, not a new retry ladder ([#2250](https://github.com/gitmoot/gitmoot/issues/2250)). Recheck mode, epoch, membership, review isolation, holds, continued need and evidence before emitting. Coalesce only compatible deliveries without dropping source identities. Busy or offline is pending with a reason; an unreachable recipient needs a visible disposition and a direct escalation path. A crash after claim without a receipt means uncertain, not permission to resend. Record queued, delivered, seen, acknowledged and acted-on separately, with evidence for each. None implies the next. A notification never satisfies a wait by itself.

Store only typed, allowlisted metadata and scoped evidence references. No bodies, private documents, personal identifiers, credentials, prompts, arbitrary URLs, review content or raw logs. Keep private exchanges in ordinary authorized channels. Expire membership no later than the attempt deadline. Retain closed board metadata for at most 30 days, then remove it unless a preservation hold applies. Before expiry preserve unresolved obligations in their authoritative systems and reconcile outstanding delivery; do not erase evidence subject to a hold or replay expired rows. Never expose a board to the aggregate observer. Export only approved, scoped cohort totals with small or identifying groups suppressed; no individual timeline, prediction, training, intervention or write path.

**Stop immediately** on leakage, unauthorized delivery, review exposure, a missed mandatory handoff or gate, a feedback loop, or inability to enforce isolation. Disable board delivery and ingestion, invalidate its delivery generation, retire unsent board-only work, reconcile in-flight outcomes without blind retries, and compare ordinary pending obligations before and after. Restore direct handoffs with named owners, verify independently, record any unknowns. Restarting or re-enabling cannot revive old deliveries. Fail closed on missing identity, invalid configuration or unavailable evidence. Do not alter source history, existing waits, holds, checks or approval rules. Rehearse this sequence in isolation and in zero-send shadow before any opt-in delivery.

### Wait for verified dependencies

Selective mode only. A wait belongs to the pinned caller on one open epoch. It does not park the seat, replace a direct handoff, or give permission to act. For an isolated example:

```sh
gitmoot board wait --project example/widget --attempt r7 --epoch 1 --scope api \
  --condition check:check_passed:build:api --condition install:installed:deploy:web@test \
  --unblocker build --next-action verify --ttl 1h --op api-wait
gitmoot board waits --project example/widget --attempt r7 --epoch 1 --json
gitmoot board cancel --project example/widget --attempt r7 --epoch 1 --wait-id 7 --op stop-7
```

Use the returned wait number, not an event number. `--condition` is `source:outcome:exact-subject`. Repeat it for requirements that must hold together on the pinned revision. Allowed pairs: `check:check_passed`, `check:check_failed`, `review:approved`, `merge:merged`, `install:installed`, `verification:verified`, `rollback:rolled_back`. A post cannot prove one. A well-formed subject with no evidence waits until expiry. Set `--escalation` to another eligible role or let the release owner handle expiry. A dependency cycle on the same work is refused. Retrying an operation returns its first result; use `waits` for current status. The owner sees all waits; other members see their own. The waiter or owner can cancel before claim.

Only a pinned, idle local OMP seat with the updated inbox add-on can receive a separate wake. The recipient gets the wait and event IDs; check them against the board, not the prompt. A wait already covered entirely by ordinary review verdict notifications needs no second wake. Ordinary messages and mandatory alerts keep their own routes. A busy, offline or unreachable seat stays pending with a reason; the owner should arrange a direct handoff if necessary. Unknown admission is never automatically retried.

Before downgrading, switch off and let the current daemon finish board maintenance. Resolve any configuration or storage error. Let in-flight attempts settle; inspect unknown receipts separately. Confirm that no `board_change` outbox entry is pending or attempted after the final maintenance pass and before starting an older binary. An older daemon cannot route these rows. Never erase the queue or re-enable an old generation.

### Optional OMP turn context

Only a dedicated, pinned top-level OMP session can use the installed inbox add-on for this path. For an isolated rehearsal, install `gitmoot` in the rehearsal home's `.local/bin`, install the OMP add-on for that home, subscribe the seat to the current generation, and select one project with `GITMOOT_BOARD_PROJECT=example/widget` at session start. The variable selects a project, not a role or permission. Leave it unset for normal operation. Do not set it in shared sessions or reviewer environments.

At the start of an existing turn the add-on runs `gitmoot board attach --project example/widget` directly. No timer, Stop hook or separate turn delivers these updates. Shared includes team changes; selective includes addressed items, dependencies of the role's work and overlaps with held claims. Neither includes self-posts. The addition contains at most eight complete changes and 2,048 UTF-8 bytes including a `changes --unread` command. Use that command to read all unconfirmed items in sequence order, including ones omitted by priority or size.

`queued` records a durable transport claim. `delivered` records a completed write to the hook, not that the model saw it. An interrupted or uncertain handoff is not automatically repeated. Read explicitly and confirm each later stage separately. Ordinary messages, alerts and direct fallback are unchanged.

## Five invented cases

For `example/widget`, attempt `r7`, epoch `1`, full revision `aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa`:

1. **Handoff:** `build` posts `ready` for component `api`, next action `verify`, recipient `test`. Check `c9` is still missing, so no wake. Its verified success clears the last wait; in C, `test` gets one wake unless the existing route already covers it. Replaying `c9` adds none.
2. **Two writers:** `build` and `package` request exclusive `api` concurrently. One commits; the other gets a conflict and no partial reservation. A separate `docs` claim proceeds. An advisory overlap is reported to authorized readers only.
3. **Failed check:** verified `c9` attempt 1 failed. A `done` post cannot clear it. Attempt 2 passes on the same head; a delayed attempt 1 failure stays history. Missing proof of attempt order leaves readiness unknown.
4. **Replaced revision:** epoch 2 pins `bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb`. A late success, queued wake or old cursor for epoch 1 cannot advance epoch 2. Repeat the required checks and establish new waits.
5. **Unauthorized reader:** a different project's participant guesses `r7`, presents a copied cursor or selects the owner's role. Return unavailable and no data. Revocation after enqueue also prevents delivery. The independent reviewer sees neither board nor summary.

## Frozen comparison plan

The unit is one independent release batch, from accepted scope to independently verified live result. Keep retries, rebases, splits and rollback under the original assignment; linked batches sharing work form one unit. No duplicate CI, manufactured releases or extra agent turns. Use only approved opt-ins. Before observing outcomes, record the roster, observation window, gate checklist, source coverage, queue and workload strata, and allocation order. Within each project and stratum (single vs multiple changes; queue empty vs occupied at enrollment), use repeating counterbalanced triples `ABC`, `BCA`, `CAB` in enrollment order. Allocate once before work begins. If stratum data is missing, record an unknown stratum rather than choosing an arm by outcome. Enroll the first 30 eligible units or 30 days, whichever comes first. Exclude only predeclared ineligible, non-independent or non-consenting work before allocation; report counts and reasons. Retain failed, withdrawn, stopped, censored and incomplete units in their assigned groups.

Use deterministic offline replay of sanctioned metadata for the baseline. Compare the same input under both shadow routes. Neither simulated delivery nor a predicted time saving is an observed outcome. Do not mix shadow with live samples. Run a live comparison only after identity, blind review, zero shadow sends, rollback and mandatory handoffs have been verified. A missing membership source blocks that comparison, not ordinary work.

At close, before raw metadata expires, freeze each assigned unit's sanitized measurements, denominators, missingness and source coverage. Keep no raw event or role identifiers in this restricted record. Retain it through analysis only; publish cohort aggregates only. Never extend raw retention for measurement.

| Measure | Definition per unit, unless noted |
|---|---|
| Release time | Wall time from accepted scope to independent live verification. Report failures, rollbacks and right-censored follow-up separately. |
| Actionable wait | Per handoff, from first available verified evidence for **all** prerequisites and an eligible owner to first linked relevant work. Subtract subsequent prerequisite blocks and mandatory holds. Report source-to-observation lag separately. Sum non-overlapping intervals per responsible role, then sum role time. |
| Work and idle | Union known execution, queue and named blocker intervals separately. For exclusive role-time accounting use blocked, executing, queued, actionable idle, waiting on a named condition, finished, unknown, in that order. Actionable idle requires positive availability evidence and known actionable work. Mixed work is not idle. Inactivity alone is unknown. |
| Relays and duplicates | Count distinct coordinator forwards of an existing handoff by linked source and recipient; count repeated starts on the same exclusive scope without a retry, transfer or replacement. Do not infer either from similar prose. |
| Wakes and safety | Count distinct submitted wakes by cause, actionable, redundant, incorrect and unknown; compare required handoffs and gates against independent receipts and actions. Report missed and unverified separately, over all required opportunities. |
| Cost | Sum attributable input, output and cache usage in disjoint token categories, runner seconds and operator minutes. Report optional delivery bytes and latency for empty, normal and burst activity, observer on/off. Missing cost is not zero. |

Keep event and observation clocks distinct; sort equal times by source identity and version. Deduplicate receipts and deliveries by stable IDs, not text. For each measure report observed/eligible counts, missing and conflicting evidence, exclusions, classification source, median and interquartile range by arm and stratum, and queue, workload and concurrency differences. Compare B and C separately to A using relative change in per-unit means with the same stratum weights (pooled enrollment shares). Report absolute changes too. Missing arms, zero baseline for a ratio, unverified gates or material coverage gaps mean inconclusive, not success. Do not pool unrelated strata to fill gaps.

Hypotheses, not promises: **40% less actionable waiting, 50% fewer relays, 20% shorter release time, at most 10% more tokens, zero missed gates**. Report the uncertainty and tradeoffs even if targets are met. Keep only a safe, supported improvement; otherwise revise, stop or report insufficient evidence and restore direct coordination. Publish sanitized aggregates, not raw records. No wider rollout is implied.

### Metrics, frozen measurements, and scoped observer interface

- **Sanctioned intake seam (`internal/boardreplay`):** all modes (`A`/off, `shadow`, `B`/shared, `C`/selective, `unknown`) feed `boardreplay.UnitInput` and `boardreplay.Event`. `shadow` stays strictly separate from live arm comparisons (`B` vs `A`, `C` vs `A`) and live observer overhead. Delivery and wake records use `WakeID` (deduplication key whose final delivery state governs classification, so `queued -> uncertain` stays `unknown`, while delivery bytes, latency, and observer flags merge field-by-field across receipts and initial `suppressed`/`unsent` receipts do not lock cause or class), `WakeCause` (`direct_relay`, `verified_dependency`, `blocker_cleared`, `turn_attachment`, `shadow_candidate`, `escalation`, `manual`, `unknown`), `WakeClass` (`actionable`, `redundant`, `incorrect`, `unknown`), `DeliveryState` (`suppressed` and `unsent` excluded from submitted wakes; `uncertain` deliveries remain classified `unknown`), optional `DeliveryBytes`, `DeliveryLatencyMs`, `ObserverEnabled`, and optional cost counts (`InputTokens`, `OutputTokens`, `CacheTokens`, `RunnerSeconds`, `OperatorMinutes`). Partial or missing cost records and uncovered or higher-priority-uncovered exclusive role-time states stay `missing`/`nil` and are never coerced to zero. `turn_attachment` rides an existing turn (never counted as a submitted wake), while its delivery bytes, latency and observer overhead still count as delivery cost. `UnitInput.WorkloadMode` tags observer-overhead activity bands (`empty`, `normal`, `burst`).
- **Close-time frozen measurement store (`internal/boardobserver.FrozenStore`):** freezes at most one immutable, write-once sanitized `boardreplay.UnitMeasurement` record per `(project, attempt)` before raw board metadata expires (`db.Store.AuthorizeBoardFreeze` requires a closed board owned by the authenticated `AllowExport` owner), serialized across instances and processes via a context-aware scope flock and atomic rename to canonical digest-named files (cleaning any stale temporary crash leftovers under lock). Records bind opaque scope, owner, attempt and content digests with zero raw event, role, project or attempt identifiers on disk (no raw observer access). Raw board rows continue to expire and purge under `BoardRetention` without extension. `PurgeExpired` and `PurgeAnalysis` resolve live `BoardPolicy.Preserve` holds after acquiring the scope lock (`db.Store.BoardPreservedAttempts`, failing closed on unreadable policy); `PurgeExpired` clears the sealed feed only once the feed's own `RetainUntil` elapses; and the opaque published-attempt digest ledger persists in the atomic state file so previously published attempts can never be re-frozen or re-published in a second overlapping batch.
- **Strictly read-only scoped observer (`db.Store.AuthorizeBoardExport` + `boardobserver.ReadOnlyObserver`):** default off. Every freeze, batch publish and feed read re-checks `BoardPolicy.AllowExport` and direct authenticated owner identity (excluding non-owners, reviewers, archived roles, and disabled or invalid policy). `Replay.Report` is never exposed to observers. `PublishObserverBatch` delegates partitioning once to `boardreplay.BuildObserverBatch` and commits published attempt digests and the sealed batch together in one atomic state file (so a failed write never burns a batch), exporting a minimal fixed nonoverlapping per-cell summary `(arm, stratum, activity_band)` with zero cross-band comparisons, zero redundant token marginals, and zero observer on/off delivery sub-splits (observer on/off overhead stays offline in `Replay`'s `UnitMeasurement` only). Small cells below `minCohortSize` and foreign-owner pending records are never emitted (and foreign-owner records never block a new owner's batches); observer distributions omit quartiles (`Q1`/`Q3`) and emit only `mean` below `2*minCohortSize`. `observer_state.json` retains only the latest sealed batch; observers must collect each batch via `ReadFeed` before publishing the next disjoint batch. The observer consumer has no write, routing, wake, training, labeling, or inference paths.

## CLI workflow

The `gitmoot board` command exposes scoped claims, blockers, questions, direct handoffs, receipts and retired reconciliation in human and `--json` output. Boards are off by default. Caller identity is proven only from the locally pinned direct parent process and current org scope; there is no caller `--role` flag and environment variables are ignored. A board post never authorizes another agent, overrides a hold, passes a merge gate or completes a directive. Keep `gitmoot message` for private conversations and authoritative handoffs.

Pass `--op <id>` on any write so retries are idempotent: replaying the same operation ID with identical input returns the original result, while changing the input with the same ID returns a conflict. Every command prints human output by default (safely quoting unexpected characters) or structured JSON with `--json`.

1. **Open or replace a generation (owner only).** Opening pins one full revision and allocates a monotonic epoch. Pass `--expected-epoch <current>` to replace a revision; old claims, readiness and cursors do not carry over.

```sh
gitmoot board open --project example/widget --attempt r7 --revision aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --assignment-block triple-1 --scope api,docs --member owner=api,docs --member build=api --member test=api,docs --ttl 4h --op open-r7-e1 --json
gitmoot board open --project example/widget --attempt r7 --expected-epoch 1 --revision bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb --assignment-block triple-1 --scope api,docs --member owner=api,docs --member build=api --member test=api,docs --ttl 4h --op open-r7-e2 --json
```

2. **Reserve, overlap, release, abandon and transfer claims.** Exclusive claims conflict atomically with overlapping exclusive claims (returning conflict details and holders); disjoint scopes proceed; advisory claims succeed and report overlaps. To transfer a held claim, the holder posts a `ready` handoff with `--next-action accept_transfer --claim-id <id>`, and the named recipient accepts with `board claim transfer`. Abandoned or expired claims remain visibly unowned (`holder=unowned`), not done.

```sh
gitmoot board claim reserve --project example/widget --attempt r7 --epoch 1 --scope api --mode exclusive --ttl 1h --op claim-api-1
gitmoot board claim reserve --project example/widget --attempt r7 --epoch 1 --scope docs --mode advisory --op claim-docs-1
gitmoot board post --project example/widget --attempt r7 --epoch 1 --kind ready --basis observed --scope api --recipient test --next-action accept_transfer --claim-id c1-1 --op offer-c1-1
gitmoot board claim transfer --project example/widget --attempt r7 --epoch 1 --claim-id c1-1 --op accept-c1-1
gitmoot board claim abandon --project example/widget --attempt r7 --epoch 1 --claim-id c1-1 --op abandon-c1-1
gitmoot board claim release --project example/widget --attempt r7 --epoch 1 --claim-id c1-1 --op release-c1-1
```

3. **Post findings, warnings, questions, blockers, readiness, completion and supersession.** Only `observed` and `hypothesis` are accepted for `--basis` (`verified` is reserved for trusted evidence). Address a question or replace a current item with `--replaces <event_id>`.

```sh
gitmoot board post --project example/widget --attempt r7 --epoch 1 --kind finding --basis observed --scope api --source-kind check --source-id c9 --op post-find-1
gitmoot board post --project example/widget --attempt r7 --epoch 1 --kind question --basis observed --scope api --recipient build --next-action answer --op post-q-1
gitmoot board post --project example/widget --attempt r7 --epoch 1 --kind blocked --basis observed --scope api --unblocker owner --source-kind check --source-id c9 --op post-blk-1
gitmoot board post --project example/widget --attempt r7 --epoch 1 --kind ready --basis observed --scope api --recipient test --next-action verify --replaces b1-2 --op post-ready-1
gitmoot board post --project example/widget --attempt r7 --epoch 1 --kind done --basis observed --scope api --op post-done-1
gitmoot board post --project example/widget --attempt r7 --epoch 1 --kind superseded --basis observed --replaces b1-1 --op post-sup-1
```

4. **Read current state or changes since a cursor, confirm receipts, subscribe and revoke.** `current` and `changes` open the store read-only and confirm nothing. Use `--cursor` from a previous page or `changes_cursor` from `current` to resume. Use `subscribe --on` before reading `changes --unread`. Confirm stages explicitly with `confirm`; no stage implies another.

```sh
gitmoot board current --project example/widget --attempt r7 --json
gitmoot board subscribe --project example/widget --attempt r7 --epoch 1 --on --op sub-on-1
gitmoot board changes --project example/widget --attempt r7 --unread --json
gitmoot board confirm --project example/widget --attempt r7 --epoch 1 --stage seen --event b1-1
gitmoot board revoke --project example/widget --attempt r7 --epoch 1 --member build --op rev-build-1
```

5. **Close and reconcile retired work (owner only).** `close` ends the open generation and lists unresolved items still owed. Once a generation is retired (by `close`, revision replacement, expiry or rollback), only the configured owner may inspect `unresolved` (`--epoch 0` selects the oldest retired generation with owed items) and link direct fallback records (`message`, `directive`, `note`, `awaited_fact` or `job`) with `reconcile`, including while `mode = "off"` when the full roster remains configured.

```sh
gitmoot board close --project example/widget --attempt r7 --epoch 1 --op close-r7-e1 --json
gitmoot board unresolved --project example/widget --attempt r7 --json
gitmoot board reconcile --project example/widget --attempt r7 --epoch 1 --fallback b1-2=directive:1 --op rec-r7-1 --json
```
