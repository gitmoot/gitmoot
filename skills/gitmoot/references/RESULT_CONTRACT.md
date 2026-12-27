# Gitmoot Review Result

A review ends when the reviewer prints one `gitmoot_result` JSON object.
Gitmoot finds it in the reviewer's output, validates it, and stores it as the
verdict (`payload.result` in `gitmoot run show <run-id>`). Keep it concise,
truthful, and tied to work that actually happened.

`decision` and `summary` are required. The parser accepts any `"decision"` of
approved|changes_requested|blocked|implemented|failed|skipped; a review returns
one of the four listed under Decision below.

```json
{
  "gitmoot_result": {
    "decision": "approved",
    "severity": "P2",
    "summary": "One sentence on the outcome.",
    "findings": [],
    "changes_made": [],
    "tests_run": ["go test ./internal/... -> ok"],
    "needs": [],
    "evidence": "executed",
    "checks_blocked": "network"
  }
}
```

## Decision

- `approved`: no blocking issues at this head.
- `changes_requested`: issues to fix before merge. Requires `severity`.
- `blocked`: the review cannot finish without a human or an outside change.
  The run ends `blocked`; its `needs` say what would unblock it.
- `failed`: the review errored or could not complete. The run ends `failed`.

`implemented` is not a review decision, and `skipped` means the run had no work
to do; never use `skipped` for "nothing to flag" (that is `approved`). Any
decision other than `blocked` or `failed` ends the run `succeeded`.

## Severity

`severity` is the highest-severity finding: `P0` (most severe) to `P3`. It is
required with `changes_requested`, allowed on an approval that reports
non-blocking findings, and omitted on an approval with no findings. A
`severity` key inside a finding is for display; it does not replace the
result's own `severity` field.

Grade the result and every finding by impact, not by how sure you are or how
small the fix is:

| Severity | Meaning |
|---|---|
| `P0` | Critical: an exploitable security hole, irreversible data loss, or an outage of the main path. |
| `P1` | Must fix before merge: happens on real data or to real users (realistic production inputs) — wrong output or wrong persisted/published data, data loss or corruption, a regression from base behavior, or security or money exposure. |
| `P2` | Real but contrived or hypothetical input (even if the output would be wrong), edge-case, hardening, cosmetic, or a missing test. |
| `P3` | Nit. |

A defect that gives wrong results on real data or to real users is `P1` even
when the fix is one line; a contrived or hypothetical input that gives wrong
output is `P2`. Reviewers receive this rubric in the result contract of every
prompt. In the first review of a pull request, report every `P0` and `P1` you
can find in one pass: from the round cap on (see "The review round cap" below),
a finding an earlier round missed no longer blocks.

A repository's `[review] blocking_severity` (default `P3`) is the least severe
`changes_requested` verdict that counts as blocking. With
`blocking_severity = "P1"`, a `P2` or `P3` `changes_requested` resolves as
approved-with-notes; the original verdict and findings are still stored.
The merge gate also holds on an open finding at the head whose severity is at
or above `blocking_severity` (so `P0` and `P1` under `"P1"`), or that has no
recognised severity. P3 findings never hold a merge; after merge they go to the
design-notes issue.

The review-verdict wake follows the same fold: a `changes_requested` the gate
passes is announced as `approved (folded from changes_requested: <reason>)`,
never as a bare `changes_requested`, so it does not prompt another fix round.

When a seat records its own review with `gitmoot run record --type review`, a
`changes_requested` decision needs `--severity P0|P1|P2|P3` too.

## Evidence

`evidence` is `executed` or `static_only`. Declare it on every review.

- `executed`: you ran the commands you cite and read their real output.
- `static_only`: you read code, diffs or prior verdicts and could not run
  anything (no toolchain, no network, a sandbox refusal).

Never infer that tests pass, or fail, from being unable to run them. A
static-only review that says plainly what it read is a legitimate verdict; a
mislabelled one is not, because a merge decision cannot tell the difference
afterwards. Omitting the field records `static_only`; an unknown value is
rejected. A review requested with `--no-execution` must return `static_only`
with an empty `tests_run`, or the run fails.

An approval that omitted the field stores that default, which is not the
reviewer's claim, so a merge gate that requires `executed` refuses it. To
re-review that head, run `gitmoot review request --supersede <run-id>
--reason "why"` with the same reviewer; an approval that declared `static_only`
itself is not superseded this way, unless it ran no check.

**An approval counts only if it ran a check.** At least one `tests_run` entry
must name a check that ran in the review's own environment. An empty
`tests_run`, or one that only says what could not run, whose tool was missing,
or what CI ran, approves nothing: the merge gate and the `gitmoot/review-level`
status refuse it and name the run. Run any check you can, even a small one; if
you can run none, say so in the summary, because the head then needs another
review. Re-review it with `--supersede` as above, or with a different reviewer.
A `--no-execution` review can therefore object to a head but never approve its
merge.

Two result checks read this field: `review-verdict-has-evidence` (does the
verdict account for itself at all?) and `review-executed-claim-is-substantiated`
(does an `executed` claim name something that ran?). A verdict passes the
first with any finding, a `tests_run` or `changes_made` entry that names a
command, path or target, or a `summary` of at least 40 characters saying what
was examined; `"summary": "ok"` with nothing else fails it. A failed check is
recorded in `payload.result_checks` and as a `result_checks_failed` run event.

## checks_blocked

When some or all of the project's checks could not run, `checks_blocked` names
the main reason: `toolchain`, `dependencies`, `sandbox`, `network`, `service`
(a database, browser or credentialed API), or `other`. It is optional and sets
no policy; say what could not run in `summary` or `tests_run` as well. An
unknown value is rejected.

A check the environment cannot run (its platform toolchain is missing, for
example Xcode on Linux) may be satisfied by a green CI run at the exact
reviewed head: the CI run's head SHA equals the reviewed head, its GitHub
Actions job succeeded, and it builds or tests the changed paths. The gitmoot
host fetches the exact-head check runs with its own GitHub credentials and
appends them to every review prompt, so a read-only seat, which has no GitHub
credential, can cite a private repository's CI from that block; otherwise the
reviewer verifies the run itself.
Record it as its own `tests_run` entry,
`CI-verified: <check> -> success; run <run id> job <job id>`, and name the
reason in `checks_blocked`. A `CI-verified:` entry is not a check the review
ran: a review whose only `tests_run` entries are CI-verified is `static_only`.

## Findings

`findings` is a free-form array: each entry is a string or a JSON object. An
object renders as readable markdown in the posted comment:

- heading: the first of `title`, `approach`, `name`, `summary`, `finding`;
- qualifier in parentheses: the first of `recommendation`, `severity`, `status`;
- a `source_url`, `url` or `source` becomes a link;
- nested arrays become sub-lists, nested objects `key: value` lines.

No key is mandatory for the comment. Cite the file and line, the failure, and
the fix.

### Trigger and base-vs-head checks

Every `P1` finding and every finding with `"regression_vs_base": true` must
include concrete evidence fields:

- `trigger`: a string naming the concrete real input, request, config, or run
  that makes the defect happen. Required for every `P1` finding and every
  finding with `"regression_vs_base": true`. Blank text, or any value that is
  not a string (`false`, `{}`), counts as missing.
- `base_vs_head`: `{"base": "...", "head": "..."}`, what the base branch and
  this head each do for that `trigger`. Required when
  `"regression_vs_base": true`. It counts only when both sides are non-blank
  strings that differ; they are compared exactly past surrounding whitespace,
  so case and interior spacing count. Prose, `{}`, one side, or the same
  outcome on both sides counts as missing.
- `trigger_source`: `"observed"` when the `trigger` is a real entry, run,
  request or config the reviewer saw (name it in `trigger`), or
  `"constructed"` when the reviewer made it up to exercise the code. P1 means
  real data or real users (owner rule 2026-12-04), so a constructed trigger is
  `P2` and never a regression. Matched case-insensitively; `"contrived"`,
  `"hypothetical"` and `"synthetic"` count as constructed. Any other value, or
  none, changes nothing.

`P0` findings are untouched. Gitmoot enforces this once, when it records the
result, and stores the changed values:

- a `P1` without `trigger`, or with `"trigger_source": "constructed"`, is
  downgraded to `P2`;
- a finding with `"regression_vs_base": true` without `trigger`, with
  `"trigger_source": "constructed"`, or without a valid `base_vs_head` has
  `regression_vs_base` cleared to `false`, and a `P1` is downgraded to `P2`.
  From the stop round on such a finding no longer blocks;
- the engine records `downgrade_reason` on the finding so the verdict view shows
  why it changed; every other field stays as sent, in its place;
- if top-level `severity` is `P1` only because of open findings that were all
  downgraded to `P2` by this check, the recorded `severity` becomes `P2` and
  `verdict_downgrade_reason` says why. A `downgrade_reason` the reviewer wrote
  itself never lowers the verdict. If the remote evidence check later
  records the review as `static_only` and that opens a `P0` or `P1` finding,
  the `P1` is restored.

A verdict recorded before this check existed keeps its findings as they were.

### The findings ledger

Each object finding of a completed review is also recorded in the findings
ledger (`gitmoot findings`) at the reviewed head, under a UID such as
`owner/repo#42-f1`. To be recorded it needs a `severity` (`P0` to `P3`) and a
concern: a `title` or `detail` (or a `rationale` together with a `file`); a
finding without them is refused and reported against the run. A reported
finding is `open`.

A later review closes or continues a finding with these finding keys:

- `continues_uid`: the UID verbatim, as `gitmoot findings` prints it. Without
  it the finding is new, and the old one stays open; retyping its title is not
  a reference.
- `state`: `answered` (checked at this head), `withdrawn` (requires
  `withdraw_reason`), or `superseded`; omitted means still `open`.

A problem checked and found fixed is never reported as a new finding. A
finding with no state is open even if its title says "resolved", so a
post-merge review acts on it: a review-p2 issue for a P2, a fix-or-revert
message for a P0 or P1. The review brief tells reviewers to cite the uid with
`state: answered`, its `file`, and a `rationale`. If the problem has no
recorded uid (it never reached the findings ledger), they leave it out of
findings and say in the summary what they checked.

An `answered` finding counts only with evidence: `"evidence": "executed"` and
the checks listed in `tests_run`, or, for a static-only review, a `file` plus
`rationale`. Otherwise the gate keeps it open, and the result checks flag an
`approved` result that declares such an answer. Example, at the fix head:

```json
{"gitmoot_result":{"decision":"approved","summary":"check.sh now reads b.txt; ran it at this head and it passed.","findings":[{"continues_uid":"acme/widget#1-f1","state":"answered","severity":"P2","file":"b.txt","title":"b.txt untested","detail":"check.sh now checks b.txt"}],"changes_made":[],"tests_run":["sh check.sh -> exit 0"],"needs":[],"evidence":"executed"}}
```

After it, `gitmoot findings --repo acme/widget --pr 1` shows the finding
`answered`, and `--at-head <fix-sha>` prints `no obligations`.

### The review round cap

From a pull request's `[review] round_cap` review round on (default `4`; `0`
turns it off; a repository override under `[repos."owner/repo".review]` wins),
an open finding blocks only if it is `P0`, continues an earlier finding
(`continues_uid`), or was introduced by the change since the previously
reviewed head. A round is a review at a new head, so several reviewers, split
parts and re-runs at one head are one round.

On a scoped follow-up review, mark each new open finding with
`"in_delta": true` when the change since the prior head introduced it, or
`"in_delta": false` when the defect already existed at the prior head. Only an
explicit `false` can defer a finding; an omitted or unreadable value, or a
review without a prior-head scope, keeps it blocking.

Choose `decision` and `severity` from every open finding as if there were no
cap; the engine applies it. A deferred finding is filed as a GitHub issue
labelled `review-deferred` and `agent:<requesting role>` before the verdict is
saved. If GitHub refuses the issue (an outage, an empty quota, Issues
disabled), the finding is deferred anyway against a local receipt, recorded in
`round_cap.issues` as `gitmoot-deferral:<uid>` in place of the URL, and the
daemon retries the filing with backoff (10 minutes doubling to 6 hours). A
repository with Issues disabled keeps the receipt as the record. A finding
keeps blocking only when neither the issue nor its receipt can be stored: the
engine raises the verdict to `changes_requested` at that finding's severity if
the reviewer returned less. A deferred finding stays in
the stored verdict but is left out of the findings ledger and of the next
round's named findings. Only a succeeded verdict counts as a round, and a
`[review]` policy that cannot be read turns the cap off. The engine records the
split on the stored result as `round_cap`; a result an agent submits with
`round_cap` is refused. Session reviews (`gitmoot run close`) are never capped.

A capped `changes_requested` with no finding left blocking is acted on as an
approval. Every surface that reports it as approved says so: the awaited
review fact reads `review verdict approved (folded from changes_requested:
<reason>)`, and `gitmoot/review-level` appends `(folded from
changes_requested)`. The stored `decision` is unchanged.

### The review stop round

From a pull request's `[review] stop_round` review round on (default `6`; `0`
turns it off; a repository override under `[repos."owner/repo".review]` wins),
an open finding blocks only if it is `P0`, or `P1` and marked
`"regression_vs_base": true` (the PR makes something worse than the base
branch: behavior that works on base breaks); a `P2` or `P3` regression is
deferred like any other finding (#3088). `continues_uid` and `in_delta` no longer keep a finding blocking at or
after `stop_round`, and the stop round applies even when `round_cap` is `0`.

On every review, mark each open finding `"regression_vs_base": true` only when
the PR breaks behavior that works on the base branch, else
`"regression_vs_base": false`; an omitted value is treated as not a regression.
Every other open finding is deferred into ONE GitHub issue labelled
`review-deferred` and `agent:<requesting role>` linked from the PR. If GitHub
refuses that issue, the candidates are deferred against a local receipt the
daemon retries, as above; only if the receipt cannot be stored does every
candidate keep blocking. The engine records the stop round on `round_cap.stop`
and repeats the single issue URL (or receipt) per deferred index in
`round_cap.issues`.

Two rounds past the stop round (`stop_round + 2`, round 8 by default; off with
the stop round) is the review round ceiling. Past it, `gitmoot review request`
refuses a pre-merge review of that pull request unless it carries
`--beyond-round-ceiling "<why>"`; the reason is recorded on the review as a
`review_round_ceiling_overridden` event. The hub path does not take the flag.
Native fan-out stops past the ceiling and records a
`review_round_ceiling_reached` task event. Post-merge reviews and PR comment
commands are not limited.

## changes_made, tests_run, needs

Emit strings. An object element is accepted and stored as compact JSON, a
`null` becomes an empty entry, and anything else (a number, a nested array)
fails the result naming the field. An entry with no content (`{}` or all-empty
values) does not count as evidence. A review usually leaves `changes_made`
empty.

Write each `tests_run` entry as `<command> -> <outcome>`, with no other arrow
in it. When a check first failed because its tool was missing (`exit 127`) and
then passed, only this form shows that both entries are the same command;
otherwise the review is recorded as `static_only`.

## Unknown fields fail

The keys inside the `gitmoot_result` object that a review uses are the ones
in the example at the top; gitmoot checks every key inside that object against
its result schema. Keys inside a finding object, such as `continues_uid` and
`state`, are free-form and not checked here. A key inside `gitmoot_result`
that gitmoot does not know, including any an older prompt asked for, fails
validation with `unsupported gitmoot_result field "<name>"`. The reviewer gets
a repair turn to return the same result without it; if no repair validates,
the run fails.

Every field goes inside the `gitmoot_result` object, beside `decision` and
`summary`. A result field written beside the object, as in
`{"gitmoot_result":{...},"evidence":"executed"}`, would not be read, so
gitmoot refuses the output with `gitmoot_result field "evidence" is beside the
gitmoot_result object` and gives the reviewer the same repair turn rather than
storing a default. That holds even when the same value is also inside. Keys
beside the object that are not result fields are ignored.

## Attribution

Gitmoot records who asked for a review in `dispatched_by`, resolved from the
dispatcher the request names, then the acting org role (`--role` or
`GITMOOT_ORG_ROLE`), then the dispatch channel (`local`, `github`). Neither the
run's own reviewer nor `lead_agent` is an attribution fallback: the reviewer
only reviewed, and a CLI review dispatch records no `lead_agent` at all. Who
wrote the change comes only from the implement run a seat records
with `gitmoot run record`.

## Reporting rules

- Do not claim tests ran unless they ran.
- Use `needs` for missing credentials, unclear scope, unavailable tools, failing
  outside services, or decisions only a human can make.
- Redact secrets from the summary, findings and quoted output.
