package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/evidence"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/prompts"
	"github.com/gitmoot/gitmoot/internal/runtime"
)

// maxRepairAttempts bounds how many times a malformed (missing gitmoot_result
// envelope) output is re-asked with the repair prompt before the job is failed
// terminally. The initial delivery plus up to this many repair re-asks salvages a
// recoverable missing envelope — where the agent already produced useful work but
// omitted the JSON contract — instead of driving the job straight to JobFailed,
// which would make automation treat delivered work as a failure and re-run it
// (causing duplicate side effects). It is intentionally small and bounded so the
// loop can never spin (#495).
const maxRepairAttempts = 2

type Mailbox struct {
	store *db.Store
	// RecordReviewFindings persists a review job's findings to the #1822 ledger.
	// Injected because the Mailbox owns the DELIVERY-FAILURE path, where a
	// partial review is salvaged (#2224), while the writer lives on the Engine
	// and its normal call site sits AFTER the failed/blocked early return that a
	// dead delivery never reaches. Nil disables salvage, which is the behaviour
	// every caller had before this field existed.
	RecordReviewFindings func(ctx context.Context, jobID string) error
	// RequireWorkflowPolicy resolves the current policy for a repository at the
	// enqueue chokepoint. Nil deliberately means feature disabled so existing
	// direct Mailbox users remain byte-identical.
	RequireWorkflowPolicy func(repo string) RequireWorkflowPolicy
	// OrgPolicy resolves the optional organization registry at the enqueue
	// chokepoint. Nil deliberately leaves direct Mailbox users byte-identical.
	OrgPolicy func(repo string) OrgEnforcement
	// emitTerminal, when set, is called best-effort AFTER a genuine running->
	// terminal transition in BOTH finishWithPayload (success/advance + timeout-
	// finalize) and finish (the m.fail delivery/parse-failure path) (#446). Wiring
	// both is what makes the whole terminal set fan out exactly once: the
	// success/advance path emits job.finished, and the most common failure mode —
	// a runtime delivery error, timeout, or malformed-output-after-repair — emits
	// job.failed/job.blocked through finish rather than being silently dropped. It
	// is nil-safe: when unset (the default, no EventSink configured) no event is
	// constructed or emitted and behavior is byte-identical. The hook is
	// fire-and-forget — it must never block or fail the finish.
	emitTerminal func(ctx context.Context, jobID string, state JobState, payload JobPayload)
	// deferBlocker, when set, is the injected PRE-TERMINAL operational-blocker
	// deferrer (#532 slice E). On a DELIVERY-seam failure (adapter.Deliver errored)
	// Run consults it BEFORE m.fail: if it re-queues the job (running->queued +
	// job.deferred), Run returns an ErrJobDeferred error and NEVER calls m.fail, so
	// a deferred job never emits job.failed to the [events] sink first (slice A
	// deferred AFTER the terminal transition, producing a failed→deferred flap). It
	// is nil-safe: when unset (the default, foreground/ask paths) Run is
	// byte-identical. The cause it receives is always a DeliveryError so the
	// classifier's #602 contract gate still refuses agent-authored text.
	deferBlocker func(ctx context.Context, jobID string, cause error) (bool, error)
	// RuntimeDefaultModel, when set, resolves a runtime's configured default model
	// (the registry default_model, HOME-AWARE: built-in defaults overlaid with any
	// [runtimes.<name>] config) for the runtime named by the argument (#652). It is
	// consulted at delivery ONLY as the final model fallback — after the job --model
	// (payload.Model) and the agent --model (agent.Model) — so an agent/job pin
	// always wins. Wired from the CLI layer (which owns the home-aware resolver) via
	// Engine.RuntimeDefaultModel or directly on a CLI-constructed Mailbox. Nil (the
	// default, and any error/empty result) forces nothing, so delivery is
	// byte-identical to before #652.
	RuntimeDefaultModel func(runtimeName string) string
	// ReviewModelPool resolves the ordered provider/model fallback chain for a
	// review purpose (#2180). Nil means no pool is attached, which is what every
	// non-router review received before this field existed - and an empty pool is
	// indistinguishable from a pool with no alternatives, which is exactly why
	// the provider fallback was structurally unreachable for those dispatches.
	//
	// It lives here because enqueue is the ONE chokepoint BOTH producers pass:
	// the CLI (dispatchLocalAgentJob) and the engine (e.enqueue). Arming it per
	// dispatch path is how the fallback shipped unreachable in the first place.
	ReviewModelPool func(purpose string) []string
	// ReviewLaterRoundsModel resolves a repository's optional later_rounds_model
	// for pre-merge review rounds >= 2 (#3089). When non-empty, it is prepended
	// to ReviewModelPool while keeping the default pool behind it as fallbacks.
	ReviewLaterRoundsModel func(repo string, now time.Time) (string, error)
	// RuntimeDefaultEffort mirrors RuntimeDefaultModel for reasoning effort. It is
	// consulted only as the final fallback after payload.Effort and agent.Effort;
	// nil or empty forces no runtime argument.
	RuntimeDefaultEffort func(runtimeName string) string
	// resultCheckMode is the resolved [workflow] result_checks policy (#526). The
	// zero value ("") and "off" both disable the deterministic post-parse audit,
	// so every Mailbox built without explicitly setting it — every test, the ask/
	// foreground path — is byte-identical. The daemon resolves the real mode
	// (default warn) from config and wires it through Engine.ResultCheckMode.
	resultCheckMode ResultCheckMode
	// reviewBlockingSeverity resolves the repository review policy for session
	// review jobs, which close through CloseExternalJobWithUsage and never reach
	// AdvanceJob. nil fails closed to block-all, under which the effective
	// decision equals the raw one and no outcome event is owed.
	reviewBlockingSeverity func(repo string) string
	// reviewRoundLimits resolves the repository review round cap (#2799) and
	// stop round for the stamp applied before a review's terminal write, and
	// reviewFollowUpIssue files deferred findings' follow-up issues.
	reviewRoundLimits   func(repo string) (roundCap, stopRound int)
	reviewFollowUpIssue func(ctx context.Context, issue FollowUpIssue) (string, error)
	// recordDeferralReceipt stores a deferral's local receipt when its issue
	// could not be filed (#3085); nil records it in store.
	recordDeferralReceipt func(ctx context.Context, filing db.ReviewDeferralFiling, lastError string, now, next time.Time) error
}

// NewMailbox constructs a Mailbox over store. Optional seams are set on the
// returned value by the engine (Engine.mailbox) or left nil.
func NewMailbox(store *db.Store) Mailbox {
	return Mailbox{store: store}
}

// ReviewScope is the bounded input for a follow-up review. PreviousHeadSHA is
// always the exact head this reviewer last saw, never the PR base. MergeBase is
// merge-base(origin/<base>, current head): ChangedFiles are the files whose own
// change moved since PreviousHeadSHA, and the reviewer reads them against
// MergeBase, so a base-branch merge between rounds never enters the scope
// (#2682). OutsidePRFindings are prior findings whose file:line lies outside
// the pull request's own diff; they are listed as not blocking, never carried.
type ReviewScope struct {
	PreviousHeadSHA   string   `json:"previous_head_sha"`
	MergeBase         string   `json:"merge_base,omitempty"`
	Findings          []string `json:"findings,omitempty"`
	OutsidePRFindings []string `json:"outside_pr_findings,omitempty"`
	ChangedFiles      []string `json:"changed_files,omitempty"`
}

type JobRequest struct {
	ID string
	// PolicyExempt is enqueue-only policy routing; it is never persisted.
	PolicyExempt string
	// OperatorOrigin marks a genuine human CLI dispatch. It is deliberately
	// enqueue-only: shared local dispatch helpers also serve automated producers.
	OperatorOrigin bool
	Agent          string
	Action         string
	Repo           string
	Branch         string
	PullRequest    int
	// PullRequestReady opts an implementation PR out of the engine's
	// draft-by-default policy. It is set only by an explicit ready dispatch.
	PullRequestReady bool
	HeadSHA          string
	GoalID           string
	TaskID           string
	TaskTitle        string
	LeadAgent        string
	Reviewers        []string
	ReviewRound      string
	ReviewScope      *ReviewScope
	Sender           string
	// ActingOrgRole attributes a fresh local dispatch to an organization role.
	// It is persisted for audit provenance, then inherited by engine children.
	ActingOrgRole   string
	Instructions    string
	Constraints     []string
	ParentJobID     string
	DelegationID    string
	DelegationDepth int
	DelegatedBy     string
	RootJobID       string
	// DispatchedBy names the identity that asked for this job, when the dispatch
	// site knows something more specific than DelegatedBy/ActingOrgRole/Sender
	// can express (#1967). It is optional: dispatcherIdentity resolves a value
	// for every request, so a dispatch site that omits it is still attributed.
	DispatchedBy string
	JobTimeout   string
	Fingerprint  string
	WorktreePath string
	// ReadOnlyWorktree is the historical disposal marker for a top-level
	// throwaway detached worktree with no DelegationID. Terminal cleanup owns it.
	// It says nothing about runtime writability. ReadOnlySeat carries the
	// security policy.
	// Additive/omitempty: false leaves legacy requests byte-identical.
	ReadOnlyWorktree bool
	// ReadOnlySeat marks an untrusted ask/review runtime that requires the hard
	// filesystem sandbox and isolated runtime profile. It is independent of
	// ReadOnlyWorktree, which owns only disposable-worktree lifecycle.
	ReadOnlySeat bool
	// ReviewNoExecution marks a review seat that must run nothing (#2364): the
	// runtime gets a read-only tool allowlist and the sandbox denies executing
	// any program but the runtime itself. It is only meaningful with
	// ReadOnlySeat.
	ReviewNoExecution bool
	Model             string
	Effort            string
	// Plan and PlanInto request PLAN MODE for this job (#1479): the runtime plans
	// the work first and then AUTO-EXECUTES that plan. PlanInto pins the model the
	// execution phase runs on and REQUIRES Plan. Both are rejected at the enqueue
	// chokepoint when the shape is impossible and again at dispatch when the
	// effective runtime cannot honour them, so a plan-gated brief never runs as an
	// ordinary implementation by accident.
	Plan     bool
	PlanInto string
	// WorkflowID groups jobs started by an external coordinator. Empty preserves
	// the legacy payload byte-for-byte; non-empty values are inherited by every
	// delegation child and continuation in the coordination tree.
	WorkflowID string
	// ExecBackend preserves an explicit per-job execution backend selector.
	// Nil means the caller did not choose one; a pointer to "local" remains
	// distinguishable from that absence across enqueue, retry, and recovery.
	ExecBackend *string
	// ExecProvider names the remote provider an explicitly remote job runs on.
	// Empty is the default, cloud E2B; "sandboxd" and "sandboxd-linux" are the
	// opt-in sandboxd providers.
	ExecProvider string
	// ExecTemplate replaces the provider's configured template for this job
	// only. It is set by a repository's checks_template (#2316).
	ExecTemplate string
	// ExecRouterPrefer is AnySandbox's ordered backend preference for this
	// job's sandbox, a repository's checks_router_prefer (#3033).
	ExecRouterPrefer string
	// ExecProviderDefaulted marks ExecProvider and ExecRouterPrefer as the
	// [review] remote_provider default (#3095) rather than a caller's choice.
	ExecProviderDefaulted bool
	// ExecProviderIntent records whether the caller named the provider; see
	// JobPayload.
	ExecProviderIntent string
	// PolicyRoutedReview requires a fresh green current-head CI check before a
	// policy-selected remote review can reserve cloud capacity.
	PolicyRoutedReview bool
	// DiskGuardRouted marks a review sent to E2B because free space is in the
	// review warning band (#2466). Remote admission then allows a repository
	// with no CI, as for reviews the daemon moves out of the queue.
	DiskGuardRouted bool
	// ReviewChecksRouted marks a review routed remote by its repository's
	// checks_backend (#2316). Such a review needs the remote toolchain, so
	// admission skips the spend gates and a full provider cap makes it wait.
	ReviewChecksRouted bool

	// RuntimeOverride, when non-empty, runs THIS job through the named runtime
	// instead of the agent's registered default runtime (#531). The agent's
	// stored runtime/session are untouched: the job runs on RuntimeOverrideRef
	// (an explicit session on the override runtime, or a minted fresh ref), and
	// the engine never persists a refreshed session ref for an overridden job.
	RuntimeOverride    string
	RuntimeOverrideRef string
	// RuntimeConfigDir records the non-secret runtime state directory selected at
	// dispatch so a detached worker uses the same credential store.
	RuntimeConfigDir string
	// EffectiveRuntime may be set when the caller intends to execute an already-
	// resolved runtime inline. Background callers leave it empty; a foreground
	// job later deferred to a worker is re-recorded at actual execution time.
	EffectiveRuntime string
	// RequiredEvents are inserted in the same transaction as the queued job and
	// its standard queued event. Enqueue fails and rolls back the job if any
	// required audit event cannot be persisted.
	RequiredEvents         []db.JobEvent
	Phase                  string
	SkipNativeReviewFanout bool
	// PostMergeReview marks a review of an already-merged head (#2265 level 2):
	// its findings become follow-ups for the requesting role, and it never
	// enters the changes_requested/approved lifecycle or the merge gate.
	PostMergeReview bool
	// ReviewPurpose, ReviewModelPool and ReviewRequester are the #2171 router's
	// selection record; see JobPayload for semantics.
	ReviewPurpose string
	// ReviewPart names one part of a split review (#2372); empty for a whole-head review.
	ReviewPart string
	// ReviewSupersedes/ReviewSupersedeReason link a part re-review to the
	// settled part verdict it is dispatched to replace (#2405).
	ReviewSupersedes      string
	ReviewSupersedeReason string
	// ReviewEvidence is the hash-pinned private evidence a remote review
	// receives in its sandbox (#2476); nil for every other job.
	ReviewEvidence *ReviewEvidence
	// ReviewRelatedPRs are same-repository pull requests whose exact head trees
	// the review receives read-only under ReviewRelatedPRsDir (#2509).
	ReviewRelatedPRs []ReviewRelatedPR
	ReviewModelPool  []string
	// ReviewRoutingRound is the pre-merge review round (from ReviewRoundAtHead)
	// computed at dispatch/enqueue time for routing and metrics (#3089). Zero
	// when unset; Mailbox.prepareEnqueue fills it for eligible pre-merge PR
	// reviews that did not already compute it.
	ReviewRoutingRound int
	ReviewRequester    string
}

func jobRequestExecBackend(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

// JobPayload is the JSON payload stored in jobs.payload.
//
// Encoding invariant (#3213): every writer of TaskID ("task_id") and Branch
// ("branch") must marshal with standard encoding/json.Marshal (or carry those
// Go-written bytes through SQLite json_set unchanged). FindLiveTaskJob's
// SQLite prefilter (taskPayloadNeedles) relies on that escaping; a writer
// that escapes these fields differently would hide a live job and let its
// task be retired.
type JobPayload struct {
	Repo             string `json:"repo"`
	Branch           string `json:"branch"`
	PullRequest      int    `json:"pull_request"`
	PullRequestReady bool   `json:"pull_request_ready,omitempty"`
	// PullRequestDraft is the forge-observed state, kept separate from requested
	// intent so routing decisions consume what the forge actually reports.
	PullRequestDraft        bool         `json:"pull_request_draft,omitempty"`
	PullRequestDraftUnknown bool         `json:"pull_request_draft_unknown,omitempty"`
	PullRequestMerged       bool         `json:"pull_request_merged,omitempty"`
	HeadSHA                 string       `json:"head_sha,omitempty"`
	GoalID                  string       `json:"goal_id,omitempty"`
	TaskID                  string       `json:"task_id"`
	TaskTitle               string       `json:"task_title"`
	LeadAgent               string       `json:"lead_agent,omitempty"`
	Reviewers               []string     `json:"reviewers,omitempty"`
	ReviewRound             string       `json:"review_round,omitempty"`
	ReviewScope             *ReviewScope `json:"review_scope,omitempty"`
	Sender                  string       `json:"sender"`
	ActingOrgRole           string       `json:"acting_org_role,omitempty"`
	Instructions            string       `json:"instructions"`
	Constraints             []string     `json:"constraints"`
	ParentJobID             string       `json:"parent_job_id,omitempty"`
	DelegationID            string       `json:"delegation_id,omitempty"`
	DelegationDepth         int          `json:"delegation_depth,omitempty"`
	DelegatedBy             string       `json:"delegated_by,omitempty"`
	RootJobID               string       `json:"root_job_id,omitempty"`
	// DispatchedBy is the resolved dispatcher identity (#1967), the value source
	// of truth for the denormalized jobs.dispatched_by column. omitempty keeps
	// pre-#1967 payloads byte-identical.
	DispatchedBy string `json:"dispatched_by,omitempty"`
	// Deps and RetryCount are read-only history (#2588): the dependency edges and
	// retry ordinal of an Orchestra delegation child. Deps feeds the dashboard's run
	// graph; RetryCount names the child's worktree path for terminal cleanup.
	// Nothing writes them.
	Deps       []string `json:"deps,omitempty"`
	RetryCount int      `json:"retry_count,omitempty"`
	JobTimeout string   `json:"job_timeout,omitempty"`
	// Fingerprint is the heartbeat overlap guard key (#533): an active job
	// carrying it blocks the next fire of the same heartbeat.
	Fingerprint  string `json:"fingerprint,omitempty"`
	WorktreePath string `json:"worktree_path,omitempty"`
	// RuntimePID is the exact subprocess started by the runtime runner for the
	// current delivery. RuntimePIDStartTime is Linux /proc starttime field 22,
	// captured at the same moment so liveness checks cannot mistake a recycled
	// PID for the original process. Both are additive payload metadata; jobs
	// dispatched through legacy/custom runners simply omit them.
	RuntimePID          int    `json:"runtime_pid,omitempty"`
	RuntimePIDStartTime string `json:"runtime_pid_start_time,omitempty"`
	RuntimePGID         int    `json:"runtime_pgid,omitempty"`
	// ReadOnlyWorktree is the historical terminal-cleanup marker for a top-level
	// throwaway detached worktree with no DelegationID. It may be writable; runtime
	// security must consume ReadOnlySeat instead. Additive/omitempty preserves
	// legacy payloads.
	ReadOnlyWorktree bool `json:"read_only_worktree,omitempty"`
	// ReadOnlySeat selects the hard runtime sandbox and isolated provider state
	// for untrusted ask/review delivery. It is deliberately separate from the
	// disposable-worktree cleanup marker above, which owns only worktree
	// lifecycle.
	ReadOnlySeat bool `json:"read_only_seat,omitempty"`
	// ReviewNoExecution is the durable form of JobRequest.ReviewNoExecution. The
	// worker reads it to apply the no-execution sandbox and runtime tool
	// allowlist, and result checks read it to reject an executed-evidence claim.
	ReviewNoExecution bool `json:"review_no_execution,omitempty"`
	// ReadOnlyWorktreeDiff durably preserves the bounded `git status --short` +
	// `git diff HEAD` snapshot collected immediately before a terminal ask/review
	// worktree is removed. Truncated is explicit when the snapshot exceeded the
	// capture bound; Error is the durable failure marker when capture itself
	// failed. All fields are additive/omitempty so jobs without isolated
	// read-only worktrees serialize unchanged.
	ReadOnlyWorktreeDiff          string `json:"read_only_worktree_diff,omitempty"`
	ReadOnlyWorktreeDiffTruncated bool   `json:"read_only_worktree_diff_truncated,omitempty"`
	ReadOnlyWorktreeDiffError     string `json:"read_only_worktree_diff_error,omitempty"`
	Model                         string `json:"model,omitempty"`
	// ExecutedModel is the model the runtime reported producing a successful
	// delivery (runtime.Result.ExecutedModel, #3089/#3120). Unlike jobs.model
	// (which holds an enqueue-time snapshot for unpinned jobs) and Model (the
	// requested/fallback pin), ExecutedModel is written only when a delivery
	// succeeds with model evidence, so reports never mistake a request or an
	// enqueue snapshot for execution evidence.
	ExecutedModel string `json:"executed_model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	// Plan / PlanInto are the requested plan mode (#1479); PlanMode is the
	// resolved EVIDENCE the adapter reported after dispatch —
	// "plan-into:<model>", "plan-into:<runtime-default>", or absent for a normal
	// run — so a reader can tell a plan run from a normal one without re-deriving it
	// from the runtime's argv. There is no bare "plan" value: the bare-request case
	// renders "plan-into:<runtime-default>", which is the value an operator will
	// actually see most often. All
	// three are additive/omitempty: a payload without plan mode serializes
	// byte-identically.
	Plan               bool   `json:"plan,omitempty"`
	PlanInto           string `json:"plan_into,omitempty"`
	PlanMode           string `json:"plan_mode,omitempty"`
	WorkflowID         string `json:"workflow_id,omitempty"`
	RuntimeOverride    string `json:"runtime_override,omitempty"`
	RuntimeOverrideRef string `json:"runtime_override_ref,omitempty"`
	RuntimeConfigDir   string `json:"runtime_config_dir,omitempty"`
	// ExecBackend is the per-job execution-backend override (#1536, #2234).
	// Review dispatch persists local or remote here before enqueue; the worker
	// resolves this field rather than process-wide config. Presence is tracked
	// separately so absent and explicit-local remain distinguishable while an
	// absent review selector still defaults to local.
	ExecBackend string `json:"exec_backend,omitempty"`
	// ExecProvider is the remote provider a remote job runs on. Empty means
	// the default, cloud E2B. It is set at request time by --exec-provider or
	// by the repository's checks_provider (#2316); nothing else infers it.
	ExecProvider string `json:"exec_provider,omitempty"`
	// ExecTemplate replaces the provider's configured template for this job
	// only (a repository's checks_template, #2316). Persisted so retries and
	// model fallbacks keep the same image.
	ExecTemplate string `json:"exec_template,omitempty"`
	// ExecRouterPrefer is sent as X-Router-Prefer when an anysandbox job's
	// sandbox is created (a repository's checks_router_prefer, #3033).
	// Persisted with the route so retries keep it; rerouting rewrites it.
	ExecRouterPrefer string `json:"exec_router_prefer,omitempty"`
	// ExecProviderDefaulted marks ExecProvider and ExecRouterPrefer as the
	// [review] remote_provider default (#3095), stamped at dispatch or by the
	// disk guard and re-read from the configuration whenever the review is
	// routed: checks routing treats such a review as one naming no provider.
	ExecProviderDefaulted bool `json:"exec_provider_defaulted,omitempty"`
	// ExecProviderIntent records, for a review queued since #3095, whether
	// its caller named the provider (ExecProviderIntentNamed, E2B included,
	// which ExecProvider stores as empty) or left it open
	// (ExecProviderIntentOpen), so the [review] remote_provider default and a
	// derived checks route may choose it. A row queued before #3095 has none:
	// its stored shape cannot tell "--exec-provider e2b" from no provider, so
	// it keeps the routing base gave it.
	ExecProviderIntent string `json:"exec_provider_intent,omitempty"`
	// ExecProviderFallback is the provider a remote review was moved to after
	// its own provider lost a run that had not produced a result (#3132): an
	// AnySandbox stream that dropped, a sandbox the router reported dead, or a
	// reattach the provider does not implement. Only "e2b" is written. It
	// replaces the review's provider, router preference and checks-route
	// provider for every later lifecycle of the job, so neither the [review]
	// remote_provider default nor a checks_provider routes it back, and it is
	// what makes the requeue happen at most once.
	ExecProviderFallback string `json:"exec_provider_fallback,omitempty"`
	PolicyRoutedReview   bool   `json:"policy_routed_review,omitempty"`
	// ReviewChecksRouted marks a review its repository's checks_backend routed
	// remote (#2316): admission keeps the CI-green and stale-head gates unless
	// the repository sets checks_remote_gates = "skip" (#3048), and a full
	// provider cap returns it to the queue instead of failing it.
	ReviewChecksRouted bool `json:"review_checks_routed,omitempty"`
	// ReviewChecksRouteDerived marks a route the daemon derived for a review
	// enqueued without selectors (native fan-out, comment reviews), rather
	// than one fixed at dispatch (#3048). Its backend and provider follow the
	// repository's current route until the review starts; a dispatch-fixed
	// route is refused when the configured route changes.
	ReviewChecksRouteDerived bool `json:"review_checks_route_derived,omitempty"`
	// ReviewChecksRouteKeptBackend marks a derived route applied to a review
	// already queued for the remote backend with no provider (a policy,
	// disk-guard or explicit remote review, #3095). Removing the route keeps
	// the remote backend and restores ReviewChecksRoutePriorPolicy and
	// ReviewChecksRoutePriorDiskGuard, the admission marks the route
	// replaced, instead of clearing the backend.
	ReviewChecksRouteKeptBackend    bool `json:"review_checks_route_kept_backend,omitempty"`
	ReviewChecksRoutePriorPolicy    bool `json:"review_checks_route_prior_policy,omitempty"`
	ReviewChecksRoutePriorDiskGuard bool `json:"review_checks_route_prior_disk_guard,omitempty"`
	// ReviewChecksUpload, ReviewChecksUploadExclude and
	// ReviewChecksUploadGate are the upload policy the routing validated
	// (#2861): checks_upload, checks_upload_exclude and
	// checks_upload_gate_command. They are fixed with the route: a rerouting
	// or provisioning that finds a different policy configured refuses the
	// review rather than changing how its source is built.
	ReviewChecksUpload        string   `json:"review_checks_upload,omitempty"`
	ReviewChecksUploadExclude []string `json:"review_checks_upload_exclude,omitempty"`
	ReviewChecksUploadGate    string   `json:"review_checks_upload_gate,omitempty"`
	// RemoteCapWaitSince is when a checks-routed review first found its
	// provider's cost or concurrency cap full (RFC 3339). The wait is bounded
	// from this instant; it is cleared once the review provisions.
	RemoteCapWaitSince string `json:"remote_cap_wait_since,omitempty"`
	// DiskGuardRouted marks a review the disk guard switched to the remote
	// backend while local disk was low ([disk_guard] remote_reviews). Any
	// refusal of that remote run puts it back to waiting locally instead of
	// failing it, and sets DiskGuardRouteDeclined so it is not switched again.
	DiskGuardRouted        bool `json:"disk_guard_routed,omitempty"`
	DiskGuardRouteDeclined bool `json:"disk_guard_route_declined,omitempty"`
	// DiskGuardTransientRetries counts the remote-route retries a disk-routed
	// review took after a transient forge failure (#3044). They are bounded, so
	// an outage that does not clear still ends in a decline.
	DiskGuardTransientRetries int `json:"disk_guard_transient_retries,omitempty"`
	execBackendPresent        bool
	unknownJSONFields         map[string]json.RawMessage
	// announcedResult is the stored result object of a historical review
	// announcement whose decision DecodeJobPayload replaced, and announcedFor
	// is the decoded result it stands for. While Result is still exactly that
	// decoded result, MarshalJSON writes the stored object back verbatim:
	// AgentResult no longer models fan_out, so re-encoding would drop the mark
	// that makes the row an announcement. A caller that clears, replaces or
	// re-decides Result (a retry, a fresh run) is encoded normally.
	announcedResult json.RawMessage
	announcedFor    *AgentResult
	// EffectiveRuntime is the runtime selected before delivery, persisted by the
	// dispatch/worker for EVERY job (#1528) — not only --runtime overrides — so
	// succeeded-job consumers (the review-loop family resolver, and later the
	// merge gate) read a field instead of parsing the runtime_override event
	// sentence. Additive/omitempty: payloads predating #1528 simply omit it and
	// the resolver falls back to the agent registry default.
	EffectiveRuntime       string `json:"effective_runtime,omitempty"`
	Phase                  string `json:"phase,omitempty"`
	SkipNativeReviewFanout bool   `json:"skip_native_review_fanout,omitempty"`
	PostMergeReview        bool   `json:"post_merge_review,omitempty"`
	// Ephemeral is read-only history (#2588): the inline worker spec of an
	// Orchestra delegation child, kept so `job show` and the dashboard can still
	// name the runtime such a historical job ran on. Nothing writes it.
	Ephemeral  *EphemeralSpec `json:"ephemeral,omitempty"`
	RawOutputs []string       `json:"raw_outputs,omitempty"`
	Result     *AgentResult   `json:"result,omitempty"`
	// ResultRepair names the engine repair the ACCEPTED parse required, or is
	// absent for a clean parse (#1507). Today the only value is
	// AgentResultRepairDelimiterBalance: the agent's bytes were JSON closers
	// short and appending exactly the missing closers yielded a schema-valid
	// result.
	//
	// It rides the ENGINE'S envelope record and never the agent-authored
	// gitmoot_result object, so `result` keeps matching what the agent emitted
	// and raw_outputs stays a usable audit trail. Omitempty is load-bearing: a
	// clean parse must carry NO key, so "repaired" can never be inferred from a
	// zero value. contract_version is untouched - a payload annotation is not a
	// contract field.
	ResultRepair string `json:"gitmoot_result_repair,omitempty"`
	// ReviewStatusGrade records the evidence strength of an externally-driven
	// review when it closes. Caller-supplied session inputs are always reported.
	ReviewStatusGrade evidence.Grade `json:"review_status_grade,omitempty"`
	// ResultObservation is the engine-owned git diff of an implement worktree
	// that engine implement delivery recorded at result-persistence time. That
	// delivery is gone (#2586); the field is read-only history for payloads
	// written before it, consumed by the proof projection.
	ResultObservation *ResultObservation `json:"result_observation,omitempty"`
	// FailureDiagnostics captures process-level crash context when the runtime
	// session ended WITHOUT producing a gitmoot_result envelope (#806): a phase
	// marker (launched | streaming | result-parse | recovery), the exit code or signal, a
	// redacted stderr tail hard-capped at MaxStderrTailBytes, and the runtime
	// session id when one is known. Additive/omitempty — a job that produced an
	// envelope serializes byte-identically — and reset at the start of every run
	// so a retried job never carries a previous run's crash report.
	FailureDiagnostics *FailureDiagnostics `json:"failure_diagnostics,omitempty"`
	// ResultChecks, when non-empty, carries the deterministic binary-checklist
	// audit FAILURES for this job's parsed result (#526). It is the job-detail
	// surface the dashboard and `gitmoot job show --json` read. Fully additive
	// (omitempty): a job whose result passed every applicable check — and every
	// job when [workflow] result_checks = off — serializes byte-identically.
	ResultChecks []ResultCheck `json:"result_checks,omitempty"`
	// Operational-blocker deferral context (#532, additive — all omitempty, so a
	// job that never hit a classified blocker serializes byte-identically).
	// BlockerClass is the last classified blocker (e.g. "runtime_auth",
	// "runtime_quota"); BlockerAttempts counts classified deferrals over the
	// job's lifetime (hard-bounded by the daemon); BlockerRetryAt is the
	// RFC3339Nano earliest automatic re-dispatch time the queue gate honors.
	BlockerClass    string `json:"blocker_class,omitempty"`
	BlockerAttempts int    `json:"blocker_attempts,omitempty"`
	BlockerRetryAt  string `json:"blocker_retry_at,omitempty"`
	// BlockerSuggestedAction is a concrete human-facing remedy for a deferral that
	// usually needs manual intervention (a dirty/wrong-head checkout, #532 slice C).
	// It is surfaced through the #552 stuck surface (job list/show) so an operator
	// sees what condition must change; auth/quota/network deferrals leave it empty
	// because they clear on their own. Additive/omitempty (byte-identical when unset).
	BlockerSuggestedAction string `json:"blocker_suggested_action,omitempty"`
	// BlockerPreDelivery marks a deferral that happened BEFORE the agent was ever
	// delivered a prompt — currently only the daemon pre-flight checkout_contention
	// hold (#532 slice C), which trips at checkout validation before Mailbox.Run
	// claims the job and delivers. A pre-delivery deferral means the agent never
	// executed, so a re-dispatch is a FIRST run with NO prior side effects to
	// reconcile: the slice-F reconciliation notice must be suppressed for it. The
	// mid-delivery seam (deferOperationalBlockerPreTerminal) clears this flag so a
	// later runtime_auth/quota/network deferral still carries the at-least-once
	// side-effect warning. Additive/omitempty (byte-identical when unset).
	BlockerPreDelivery bool `json:"blocker_pre_delivery,omitempty"`
	// ReviewRefusalFallbacks records each review model switch caused by a
	// provider content refusal (#3253), as "model fallback after <provider>
	// <code> refusal: <from> -> <to>", so the verdict comment and the
	// gitmoot/review-level status say the verdict came from another model.
	ReviewRefusalFallbacks []string `json:"review_refusal_fallbacks,omitempty"`
	// ReviewPolicyRefusal, when set, marks a review that ended on a provider
	// content refusal with no model left to fall back to, or on a repository
	// that set [repos."<o/r>".review] policy_refusal = "stop" (#3253): a
	// policy refusal with no verdict, distinct from an availability failure.
	ReviewPolicyRefusal *ReviewPolicyRefusal `json:"review_policy_refusal,omitempty"`
	// ReviewPurpose and ReviewModelPool are written by `gitmoot review request`
	// (#2171). The pool is the ordered provider/model list the router chose for
	// this purpose; Model holds the entry currently in use. An operational
	// blocker (quota/auth) advances Model to the next untried entry before the
	// generic timed hold applies, so a verdict is never the trigger for fallback.
	ReviewPurpose string `json:"review_purpose,omitempty"`
	// ReviewPart is the durable form of JobRequest.ReviewPart. It scopes the
	// review claim, verdict and awaited fact to one part of a split review.
	ReviewPart string `json:"review_part,omitempty"`
	// ReviewSupersedes names the settled part-review job this job was
	// dispatched to replace via `review request --supersede` (#2405), and
	// ReviewSupersedeReason is the requester's stated reason. They are audit
	// linkage only: the old verdict keeps blocking at the merge gate until this
	// job lands its own verdict; nothing here retires it.
	ReviewSupersedes      string `json:"review_supersedes,omitempty"`
	ReviewSupersedeReason string `json:"review_supersede_reason,omitempty"`
	// ReviewEvidence pins private evidence files installed into this remote
	// review's sandbox and read back there before the reviewer starts (#2476).
	ReviewEvidence *ReviewEvidence `json:"review_evidence,omitempty"`
	// ReviewRelatedPRs records each related pull request and the exact head
	// resolved on the host at dispatch; that tree is materialized read-only at
	// ReviewRelatedPR.Path() when the review runs (#2509).
	ReviewRelatedPRs []ReviewRelatedPR `json:"review_related_prs,omitempty"`
	ReviewModelPool  []string          `json:"review_model_pool,omitempty"`
	// ReviewRoutingRound records the exact pre-merge review round
	// (ReviewRoundAtHead) used for routing at dispatch/enqueue time (#3089).
	// Additive/omitempty: pre-trial jobs omit it and are reported as unknown
	// rather than reconstructed from history.
	ReviewRoutingRound int `json:"review_routing_round,omitempty"`
	// ReviewRequester names the org role that asked for this review and is
	// notified when the verdict is saved. Attribution only; never authorization.
	ReviewRequester string `json:"review_requester,omitempty"`
	// AdmittedReviewRequester is the requester remote review admission
	// resolved and claimed the review subject for: ReviewRequester, else
	// ActingOrgRole, else the reviewer agent. It is written by the same claim
	// that starts the run, so pull-request attribution keeps it after the
	// subject claim moves to a later review (#3077). Attribution only.
	AdmittedReviewRequester string `json:"admitted_review_requester,omitempty"`
}

type DeliveryAdapter interface {
	Deliver(ctx context.Context, agent runtime.Agent, job runtime.Job) (runtime.Result, error)
}

// dispatcherIdentity resolves who asked for a job to exist, most specific first.
//
// #1967. review_finding_observations records observer_job (the reviewer that
// found it) and source_job (the job whose claim it repeats). Nothing recorded
// the DISPATCHER, so no rule of the form "the obligation belongs to the seat
// that asked for the review" was implementable, and recipient selection fell
// back to the reviewer agent name - the misrouting mechanism on #1890, where 16
// escalations authored by one reviewer went to a seat with authority over none
// of them.
//
// The order is deliberate, and the omissions more so:
//
//   - DelegatedBy before ActingOrgRole: a delegation child's direct dispatcher
//     is the coordinator that delegated it, which is narrower than the org role
//     that whole tree inherits.
//   - Sender last and never dropped, so the column is non-empty for every
//     dispatch path. It degrades to a CHANNEL ("local", "github")
//     rather than a seat, which is honest: a CLI dispatch
//     with no --org-role and no GITMOOT_ORG_ROLE genuinely carries no seat
//     identity, and recording the channel says so without inventing one.
//   - request.Agent and request.LeadAgent are NEVER consulted. On a CLI review
//     dispatch request.Agent is the reviewer itself, and on other CLI
//     dispatches LeadAgent is the dispatching agent, so either would
//     reintroduce agent-name attribution as a fallback and make
//     the column read as an answer while carrying the same wrong identity.
func dispatcherIdentity(request JobRequest) string {
	for _, candidate := range []string{
		request.DispatchedBy,
		request.DelegatedBy,
		request.ActingOrgRole,
		request.Sender,
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (m Mailbox) prepareEnqueue(ctx context.Context, request JobRequest) (db.Job, []db.JobEvent, error) {
	if m.store == nil {
		return db.Job{}, nil, errors.New("mailbox store is required")
	}
	if err := validateJobRequest(request); err != nil {
		return db.Job{}, nil, err
	}
	orgWarning, err := m.resolveEnqueueOrgScope(&request)
	if err != nil {
		return db.Job{}, nil, err
	}
	autolabeled, err := m.resolveEnqueueWorkflowID(&request)
	if err != nil {
		return db.Job{}, nil, err
	}

	// Resolve the effective agent once so trial-model selection and the
	// enqueue-time jobs.model snapshot reason over the same registration.
	enqueueAgent, err := m.resolveEnqueueAgent(ctx, request)
	if err != nil {
		return db.Job{}, nil, err
	}

	// #2180: resolve the review model pool here, once, for every producer. The
	// caller's pool always wins; a non-review job must reach the daemon with an
	// EMPTY pool, because the claim walk and the blocker fallback both read it.
	reviewPurpose := strings.TrimSpace(request.ReviewPurpose)
	reviewPool := compactStrings(request.ReviewModelPool)
	reviewRoutingRound := request.ReviewRoutingRound
	var laterRoundsDiagnostic string
	isReview := strings.EqualFold(strings.TrimSpace(request.Action), "review")
	if isReview && len(reviewPool) == 0 && m.ReviewModelPool != nil {
		if reviewPurpose == "" {
			// config.ReviewRouterSettings refuses an unknown purpose and every
			// pool falls back to code anyway, so an unstated purpose resolves
			// the same chain the router would have chosen.
			reviewPurpose = "code"
		}
		reviewPool = compactStrings(m.ReviewModelPool(reviewPurpose))
		decision := ResolveLaterRoundsReviewPool(ctx, m.store, request.Repo, request.PullRequest, request.HeadSHA, request.PostMergeReview, reviewPool, time.Now().UTC(), m.ReviewLaterRoundsModel)
		reviewPool = decision.Pool
		if reviewRoutingRound <= 0 && decision.Round > 0 {
			reviewRoutingRound = decision.Round
		}
		if decision.Diagnostic != "" {
			laterRoundsDiagnostic = decision.Diagnostic
		}
		if decision.Applied && strings.TrimSpace(request.Model) == "" && effectiveEnqueueRuntime(enqueueAgent, request) == runtime.OmpRuntime {
			request.Model = reviewPool[0]
		}
	} else if isReview && reviewRoutingRound <= 0 {
		// Caller already supplied ReviewModelPool (or no pool resolver is
		// wired): still record the routing round for eligible pre-merge PR
		// reviews so metrics never have to reconstruct rounds from history.
		decision := ResolveLaterRoundsReviewPool(ctx, m.store, request.Repo, request.PullRequest, request.HeadSHA, request.PostMergeReview, nil, time.Now().UTC(), nil)
		if decision.Round > 0 {
			reviewRoutingRound = decision.Round
		}
		if decision.Diagnostic != "" {
			laterRoundsDiagnostic = decision.Diagnostic
		}
	}
	// The advisory does NOT require a resolver to be present. Gating it on one
	// made the only case that matters silent: a producer that wired no resolver
	// at all enqueued a pool-less review and said nothing, which is the exact
	// shape of the daemon comment path before #2186 round 4.
	reviewIsPoolless := strings.EqualFold(strings.TrimSpace(request.Action), "review") && len(reviewPool) == 0
	// #1277: inherit the skip-native-review-fanout intent from the parent job.
	//
	// Propagating the flag at each JobRequest construction site is whack-a-mole:
	// there are nine of them in internal/workflow, none propagated it, and a
	// review of the first attempt at this fix reproduced a live two-generation
	// escape that the branch lock could NOT rescue — an intent-bearing ask
	// coordinator delegates a review child, the normal continuation is enqueued
	// (dropping the flag), and that continuation delegates the implement child
	// which re-arms the fanout. No intent-bearing implement job had advanced yet,
	// so nothing had published the intent onto the lock.
	//
	// Enqueue is the ONE chokepoint every request passes through, so inheriting
	// here fixes the whole class instead of the instances, and the tenth
	// construction site somebody adds next month inherits it for free. Only a
	// request that does NOT already carry the intent and HAS a parent pays for the
	// lookup, so root dispatches are untouched. Fails open: an unreadable parent
	// leaves the request exactly as the caller built it.
	skipNativeReviewFanout := request.SkipNativeReviewFanout
	pullRequestReady := request.PullRequestReady
	if (!skipNativeReviewFanout || !pullRequestReady) && strings.TrimSpace(request.ParentJobID) != "" {
		if parent, parentErr := m.store.GetJob(ctx, strings.TrimSpace(request.ParentJobID)); parentErr == nil {
			if parentPayload, parseErr := DecodeJobPayload(parent); parseErr == nil {
				if parentPayload.SkipNativeReviewFanout {
					skipNativeReviewFanout = true
				}
				if parentPayload.PullRequestReady {
					pullRequestReady = true
				}
			}
		}
	}

	// #1967: resolve the dispatcher HERE, for the same reason the skip-fanout
	// intent above is inherited here. Every review-creating request in the tree
	// is a flat keyed struct literal, and six of them never named a dispatcher
	// field, so on this box's store 268 of 271 open review findings resolved to
	// a job whose only identity was Sender: "local" and the reviewer agent's own
	// name. Fixing the six literals leaves the seventh unattributed; fixing the
	// chokepoint attributes it for free.

	// Cleanup selectors compare WorktreePath textually with the allocator-derived
	// obligation path, so managed allocators must preserve their canonical path.
	payload, err := marshalPayload(JobPayload{
		Repo:              request.Repo,
		Branch:            request.Branch,
		PullRequest:       request.PullRequest,
		PullRequestReady:  pullRequestReady,
		HeadSHA:           request.HeadSHA,
		GoalID:            request.GoalID,
		TaskID:            request.TaskID,
		TaskTitle:         request.TaskTitle,
		LeadAgent:         request.LeadAgent,
		Reviewers:         compactStrings(request.Reviewers),
		ReviewRound:       request.ReviewRound,
		ReviewScope:       cloneReviewScope(request.ReviewScope),
		Sender:            request.Sender,
		ActingOrgRole:     strings.TrimSpace(request.ActingOrgRole),
		Instructions:      request.Instructions,
		Constraints:       compactStrings(request.Constraints),
		ParentJobID:       request.ParentJobID,
		DelegationID:      request.DelegationID,
		DelegationDepth:   request.DelegationDepth,
		DelegatedBy:       request.DelegatedBy,
		RootJobID:         request.RootJobID,
		DispatchedBy:      dispatcherIdentity(request),
		JobTimeout:        strings.TrimSpace(request.JobTimeout),
		Fingerprint:       strings.TrimSpace(request.Fingerprint),
		WorktreePath:      request.WorktreePath,
		ReadOnlyWorktree:  request.ReadOnlyWorktree,
		ReadOnlySeat:      request.ReadOnlySeat,
		ReviewNoExecution: request.ReviewNoExecution,

		Model:                  request.Model,
		Effort:                 request.Effort,
		ExecBackend:            jobRequestExecBackend(request.ExecBackend),
		ExecProvider:           strings.TrimSpace(request.ExecProvider),
		ExecTemplate:           strings.TrimSpace(request.ExecTemplate),
		ExecRouterPrefer:       strings.TrimSpace(request.ExecRouterPrefer),
		ExecProviderDefaulted:  request.ExecProviderDefaulted,
		ExecProviderIntent:     request.ExecProviderIntent,
		PolicyRoutedReview:     request.PolicyRoutedReview,
		DiskGuardRouted:        request.DiskGuardRouted,
		ReviewChecksRouted:     request.ReviewChecksRouted,
		Plan:                   request.Plan,
		PlanInto:               strings.TrimSpace(request.PlanInto),
		WorkflowID:             strings.TrimSpace(request.WorkflowID),
		RuntimeOverride:        strings.TrimSpace(request.RuntimeOverride),
		RuntimeOverrideRef:     strings.TrimSpace(request.RuntimeOverrideRef),
		RuntimeConfigDir:       strings.TrimSpace(request.RuntimeConfigDir),
		EffectiveRuntime:       strings.TrimSpace(request.EffectiveRuntime),
		Phase:                  request.Phase,
		SkipNativeReviewFanout: skipNativeReviewFanout,
		PostMergeReview:        request.PostMergeReview,
		ReviewPurpose:          reviewPurpose,
		ReviewPart:             strings.ToLower(strings.TrimSpace(request.ReviewPart)),
		ReviewSupersedes:       strings.TrimSpace(request.ReviewSupersedes),
		ReviewSupersedeReason:  strings.TrimSpace(request.ReviewSupersedeReason),
		ReviewEvidence:         request.ReviewEvidence,
		ReviewRelatedPRs:       request.ReviewRelatedPRs,
		ReviewModelPool:        reviewPool,
		ReviewRoutingRound:     reviewRoutingRound,
		ReviewRequester:        strings.TrimSpace(request.ReviewRequester),
	})
	if err != nil {
		return db.Job{}, nil, err
	}

	job := db.Job{
		ID:              request.ID,
		Agent:           request.Agent,
		Type:            request.Action,
		State:           string(JobQueued),
		Payload:         payload,
		ParentJobID:     request.ParentJobID,
		DelegationID:    request.DelegationID,
		DelegationDepth: request.DelegationDepth,
		DelegatedBy:     request.DelegatedBy,
	}
	job.Model = m.resolveEnqueueModelForAgent(enqueueAgent, request)
	var advisory []db.JobEvent
	if autolabeled {
		advisory = append(advisory, db.JobEvent{JobID: job.ID, Kind: "workflow_autolabeled",
			Message: fmt.Sprintf("auto-filed under %s (require_workflow=auto for %s; pass --campaign to name your initiative)", strings.TrimSpace(request.WorkflowID), strings.TrimSpace(request.Repo))})
	}
	if orgWarning != "" {
		advisory = append(advisory, db.JobEvent{JobID: job.ID, Kind: "org_scope_violation", Message: orgWarning})
	}
	// #2186 review, F3: the resolver fails OPEN on an unreadable or purpose-less
	// [review_router] - a broken config must never refuse a review. Silently,
	// though, that restores the exact pre-#2180 state: a review with no pool and
	// therefore no reachable provider fallback. Say so on the job rather than
	// leaving the degradation indistinguishable from "no resolver configured".
	if reviewIsPoolless {
		statedPurpose := reviewPurpose
		if statedPurpose == "" {
			statedPurpose = "code"
		}
		advisory = append(advisory, db.JobEvent{JobID: job.ID, Kind: "review_pool_unresolved",
			Message: fmt.Sprintf("no review model pool resolved for purpose %q: this review has no provider fallback (check [review_router] in config)", statedPurpose)})
	}
	if laterRoundsDiagnostic != "" {
		advisory = append(advisory, db.JobEvent{
			JobID:   job.ID,
			Kind:    ReviewLaterRoundsWarningEventKind,
			Message: laterRoundsDiagnostic,
		})
	}
	return job, advisory, nil
}

func (m Mailbox) Enqueue(ctx context.Context, request JobRequest) (db.Job, error) {
	if m.store == nil {
		return db.Job{}, errors.New("mailbox store is required")
	}
	ctx, releaseLifecycle, fenceErr := m.store.AcquireJobLifecycle(ctx)
	if fenceErr != nil {
		return db.Job{}, fenceErr
	}
	defer releaseLifecycle()
	job, advisory, err := m.prepareEnqueue(ctx, request)
	if err != nil {
		return db.Job{}, err
	}
	queuedEvent := db.JobEvent{JobID: job.ID, Kind: string(JobQueued), Message: "job queued"}
	if err := m.store.CreateJobWithEvent(ctx, job, queuedEvent, request.RequiredEvents...); err != nil {
		return db.Job{}, err
	}
	for _, event := range advisory {
		if err := m.store.AddJobEvent(ctx, event); err != nil {
			// The queued job is durable. Never turn a successful enqueue into a
			// rejection because an advisory follow-up event could not be written.
			fmt.Fprintf(os.Stderr, "gitmoot: add %s event for %s: %v\n", event.Kind, job.ID, err)
		}
	}
	return job, nil
}

// RequireWorkflowPolicy is deliberately a small workflow-package type: callers
// inject a home-aware config closure without coupling this package to config.
type RequireWorkflowPolicy struct {
	Enabled bool
	Mode    string
}

// OrgRole and OrgEnforcement are workflow-local copies of the registry surface.
// CLI owns config loading so workflow stays independent from config.
type OrgRole struct {
	Name, Parent string
	Scope        []string
	MergeRule    string
}

type OrgEnforcement struct {
	Enabled      bool
	Enforce      string
	LoadErr      error
	Role         func(string) (OrgRole, bool)
	ScopeMatches func([]string, string) bool
}

// NormalizeActingOrgRole is the canonical persisted representation of an
// operator-selected org role.
func NormalizeActingOrgRole(role string) string {
	return strings.ToLower(strings.TrimSpace(role))
}

// OrgScopeDecision is the single org permission decision ladder. Callers that
// mutate state before enqueue use it as a preflight; Mailbox uses the same
// result at its durable chokepoint to retain warn-mode audit events.
func OrgScopeDecision(policy OrgEnforcement, actingRole, repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	roleName := NormalizeActingOrgRole(actingRole)
	violation := func(reason string) (string, error) {
		message := fmt.Sprintf("org scope violation for repo %s: role %s; %s", repo, firstNonEmptyString(roleName, "(none)"), reason)
		if policy.Enforce == "warn" {
			return message, nil
		}
		return "", errors.New(reason)
	}
	if policy.LoadErr != nil {
		return "", fmt.Errorf("org config could not be loaded: %w", policy.LoadErr)
	}
	if !policy.Enabled {
		return "", nil
	}
	if roleName == "" {
		// A missing requester is refused even in warn mode. Warn mode exists to
		// audit a KNOWN role acting outside its scope; with no role there is
		// nobody to return the result to, so the job ran and its verdicts and
		// blocked notices went to a guessed or empty recipient (#2363).
		return "", fmt.Errorf("no org role for this dispatch to %s: pass --org-role <role>, set GITMOOT_ORG_ROLE, or run it from a seat registered with `gitmoot org seat add`", repo)
	}
	if policy.Role == nil {
		return violation("org policy is missing role lookup")
	}
	role, ok := policy.Role(roleName)
	if !ok {
		return violation(fmt.Sprintf("unknown org role %q", roleName))
	}
	if policy.ScopeMatches == nil || !policy.ScopeMatches(role.Scope, repo) {
		return violation(fmt.Sprintf("org role %q out of scope for repo %q", roleName, repo))
	}
	return "", nil
}

// resolveEnqueueOrgScope is deliberately independent of require_workflow: a
// repo that opted out of workflow labels remains protected by its org registry.
// Only explicit human CLI dispatches carry OperatorOrigin; shared local helpers
// also serve comment and other automated producers.
func (m Mailbox) resolveEnqueueOrgScope(request *JobRequest) (string, error) {
	if request.PolicyExempt == "exempt" || strings.TrimSpace(request.ParentJobID) != "" || !request.OperatorOrigin {
		return "", nil
	}
	if m.OrgPolicy == nil {
		return "", nil
	}
	p := m.OrgPolicy(strings.TrimSpace(request.Repo))
	if p.LoadErr != nil {
		fmt.Fprintf(os.Stderr, "gitmoot: org policy load for %s: %v\n", strings.TrimSpace(request.Repo), p.LoadErr)
	}
	request.ActingOrgRole = NormalizeActingOrgRole(request.ActingOrgRole)
	return OrgScopeDecision(p, request.ActingOrgRole, request.Repo)
}

// IsUnlabeledAgentDispatch is the shared eligibility predicate for enforcement
// and diagnostics: a dispatch with no workflow id. Rows written before #2590
// may still carry a delegation_reason from a temp-worker hand-off or
// merge-back; none of those fall inside the 24h diagnostic window.
func IsUnlabeledAgentDispatch(workflowID string) bool {
	return strings.TrimSpace(workflowID) == ""
}

// resolveEnqueueWorkflowID applies require_workflow only to fresh external
// dispatches. Engine children inherit their parent's WorkflowID, so none are
// auto-filed or strict-rejected. Job
// open (Sender "session") intentionally bypasses this chokepoint: diagnostics
// count its unlabeled rows, but enforcement does not touch them.
func (m Mailbox) resolveEnqueueWorkflowID(request *JobRequest) (bool, error) {
	// Engine reactions belong to their PR tree; the initiating dispatch owns labeling.
	if request.PolicyExempt == "exempt" {
		return false, nil
	}
	// Engine re-enqueues and descendants retain their parent label (including a
	// legacy empty label). Never retroactively regroup or kill those trees.
	if strings.TrimSpace(request.ParentJobID) != "" {
		return false, nil
	}
	if !IsUnlabeledAgentDispatch(request.WorkflowID) || m.RequireWorkflowPolicy == nil {
		return false, nil
	}
	p := m.RequireWorkflowPolicy(strings.TrimSpace(request.Repo))
	if !p.Enabled {
		return false, nil
	}
	if p.Mode == "strict" && request.PolicyExempt != "auto-only" {
		return false, fmt.Errorf("repo %s has require_workflow=strict: pass --campaign <namespace>/<campaign>", strings.TrimSpace(request.Repo))
	}
	request.WorkflowID = adhocWorkflowID(request.Agent, time.Now().UTC())
	return true, nil
}

func adhocWorkflowID(agent string, now time.Time) string {
	date := now.UTC().Format("2006-01-02")
	maxAgent := 64 - len("adhoc/") - 1 - len(date)
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(agent)) {
		valid := r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		if !valid {
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
			continue
		}
		if b.Len() >= maxAgent {
			break
		}
		b.WriteRune(r)
		lastDash = false
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "agent"
	}
	id := "adhoc/" + name + "-" + date
	if err := ValidateWorkflowID(id); err != nil {
		return "adhoc/agent-" + date
	}
	return id
}

// resolveEnqueueModel snapshots the model selected for this job at the enqueue
// chokepoint. It deliberately mirrors delivery: the job override wins, then the
// effective agent's model, then that effective runtime's registry default. A
// runtime override changes the runtime and clears the registered model because
// that model belongs to the agent's original runtime.
func (m Mailbox) resolveEnqueueAgent(ctx context.Context, request JobRequest) (runtime.Agent, error) {
	agent := runtime.Agent{}
	stored, err := m.store.GetAgent(ctx, request.Agent)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return runtime.Agent{}, err
	}
	if err == nil {
		agent.Runtime = stored.Runtime
		agent.Model = stored.Model
	}
	return runtime.ApplyJobRuntimeOverride(agent, request.RuntimeOverride, request.RuntimeOverrideRef), nil
}

func effectiveEnqueueRuntime(agent runtime.Agent, request JobRequest) string {
	if trimmed := strings.TrimSpace(agent.Runtime); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(request.EffectiveRuntime)
}

func (m Mailbox) resolveEnqueueModelForAgent(agent runtime.Agent, request JobRequest) string {
	runtimeDefaultModel := ""
	if m.RuntimeDefaultModel != nil {
		runtimeDefaultModel = m.RuntimeDefaultModel(strings.TrimSpace(agent.Runtime))
	}
	return runtime.EffectiveModel(agent, runtime.Job{
		Model:               request.Model,
		RuntimeDefaultModel: runtimeDefaultModel,
	})
}

// DeliveryError marks an error that provably originated from the runtime
// DELIVERY seam — adapter.Deliver itself failed (runtime CLI exited nonzero,
// provider rejected the request) — as opposed to an error ABOUT the agent's
// delivered output (gitmoot_result contract/validation failures, which are
// product failures the agent authored). The daemon's operational-blocker
// classifier (#532) requires this marker before doing ANY string matching, so
// agent-authored text that merely mentions "quota"/"rate limit" (a summary, a
// delegation id such as "audit-quota-enforcement") can never be misclassified
// as a retryable operational blocker. Error() is transparent so every existing
// string-based consumer of a delivery failure stays byte-identical.
//
// Model is the model selector the adapter reported handing its runtime
// (runtime.Result.RequestedModel), "" when it passed none, so a review
// fallback can name what failed (#3070). deliver builds it at the adapter
// boundary; asDeliveryError marks any other delivery-path error.
type DeliveryError struct {
	Err   error
	Model string
}

func (e DeliveryError) Error() string { return e.Err.Error() }
func (e DeliveryError) Unwrap() error { return e.Err }

// asDeliveryError returns err as a DeliveryError, keeping one deliver already
// built at the adapter boundary.
func asDeliveryError(err error) DeliveryError {
	var delivery DeliveryError
	if errors.As(err, &delivery) {
		return delivery
	}
	return DeliveryError{Err: err}
}

// ErrJobDeferred is reported by Mailbox.Run (and Engine.RunJob) when a
// delivery-seam failure was classified as an operational blocker and the injected
// deferBlocker re-queued the job PRE-terminally (#532 slice E): the job is now
// JobQueued with a hold and a job.deferred event/emit, and NO job.failed was
// emitted. The daemon recognizes it via errors.Is to short-circuit the terminal
// failure path (no handleRunJobError, no failure comment) — the run already
// resolved to a first-class deferral. The wrapped cause stays inspectable
// (errors.As DeliveryError) for logging.
var ErrJobDeferred = errors.New("operational blocker: job deferred pre-terminally")

type deferredError struct{ cause error }

func (e deferredError) Error() string { return e.cause.Error() }

func (e deferredError) Unwrap() []error { return []error{e.cause, ErrJobDeferred} }

// tryDeferBlocker consults the injected pre-terminal deferrer, if any, for a
// delivery-seam failure. It returns (true, nil) exactly when the job was
// re-queued behind an operational blocker (so Run must skip m.fail); every other
// case — no deferrer wired, not classifiable, ineligible, budget spent, or a
// deferral error — returns false so Run takes its existing terminal path.
func (m Mailbox) tryDeferBlocker(ctx context.Context, jobID string, cause error) bool {
	if m.deferBlocker == nil {
		return false
	}
	deferred, err := m.deferBlocker(ctx, jobID, cause)
	return err == nil && deferred
}

// blockerRetryReconciliationNotice is prepended to the prompt of a job the
// daemon re-dispatches after an operational-blocker deferral (#532). It composes
// two concerns onto the retry prompt (the InjectUpstreamDepContext prompt-prefix
// pattern):
//
//   - WARN level (#532 slice F): tell the agent the previous attempt died
//     OPERATIONALLY — a runtime auth/quota/network/checkout condition in the
//     environment — and NOT on the merits of its own output, so it does not
//     second-guess an approach that was actually sound and get pulled off course.
//   - AT-LEAST-ONCE side effects (#602's side-effect gate): a blocker that hit
//     mid-turn may have interrupted an attempt that already pushed branches,
//     opened PRs, or posted comments, and (for ephemeral/fresh-session workers)
//     the retried run has no memory of it — so tell the agent to reconcile
//     instead of duplicating.
//
// attempt is the deferral count (payload.BlockerAttempts) so the agent sees this
// is a bounded operational retry, not an open-ended loop.
func blockerRetryReconciliationNotice(class string, attempt int) string {
	return fmt.Sprintf("NOTE (operational retry, attempt %d): the PREVIOUS attempt of this exact job did NOT fail on the merits of your work — "+
		"it was interrupted by an operational blocker (%s) in the environment (a runtime auth/quota/network/checkout condition), "+
		"not by anything wrong in your own output. The daemon automatically re-dispatched it now that the condition cleared, so treat "+
		"your prior approach as still valid rather than a product failure. That interrupted attempt may already have performed side "+
		"effects — pushed branches, opened pull requests, posted comments, or made commits — so before doing any work, check for those "+
		"artifacts and reuse/reconcile them instead of redoing or duplicating the work.", attempt, class)
}

func (m Mailbox) Run(ctx context.Context, jobID string, agent runtime.Agent, adapter DeliveryAdapter) (AgentResult, error) {
	return m.run(ctx, jobID, agent, adapter, false)
}

// RunClaimed continues a job whose pre-provision admission boundary already
// performed Mailbox's queued->running claim. It exists only to keep provider
// reservation behind cancellation's atomic state race.
func (m Mailbox) RunClaimed(ctx context.Context, jobID string, agent runtime.Agent, adapter DeliveryAdapter) (AgentResult, error) {
	return m.run(ctx, jobID, agent, adapter, true)
}

func (m Mailbox) run(ctx context.Context, jobID string, agent runtime.Agent, adapter DeliveryAdapter, claimed bool) (AgentResult, error) {
	if m.store == nil {
		return AgentResult{}, errors.New("mailbox store is required")
	}
	if adapter == nil {
		return AgentResult{}, errors.New("delivery adapter is required")
	}

	job, err := m.store.GetJob(ctx, jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AgentResult{}, fmt.Errorf("job %q not found", jobID)
		}
		return AgentResult{}, err
	}
	if job.Agent != agent.Name {
		return AgentResult{}, fmt.Errorf("job %q is assigned to %q, not %q", job.ID, job.Agent, agent.Name)
	}
	payload, err := DecodeJobPayload(job)
	if err != nil {
		return AgentResult{}, err
	}
	execBackend, err := jobExecutionBackend(agent)
	if err != nil {
		return AgentResult{}, err
	}
	runnable := string(JobQueued)
	if claimed {
		runnable = string(JobRunning)
	}
	if job.State != runnable {
		return AgentResult{}, fmt.Errorf("job %q is %s, not %s", job.ID, job.State, runnable)
	}
	// A retried job must never carry a previous run's crash report (#806).
	// The payload saves below re-apply only their own fields to the stored
	// payload (#3071), so the reset is persisted here, once, rather than
	// riding along with whichever save happens to run first. It is bound to the
	// row just read: a runner that lost the job must not wipe what the winner
	// wrote (#3192).
	if payload.FailureDiagnostics != nil {
		payload.FailureDiagnostics = nil
		row := db.ModifyJobPayloadOptions{AtGeneration: &job.LifecycleGeneration, RequireState: runnable}
		if err := m.modifyPayloadIf(ctx, job.ID, row, func(p *JobPayload) { p.FailureDiagnostics = nil }); err != nil {
			return AgentResult{}, err
		}
	}

	if !claimed {
		if err := m.claim(ctx, job); err != nil {
			return AgentResult{}, err
		}
	}
	registeredFreshRef := runtime.IsFreshRef(agent.RuntimeRef)
	jobPrompt := payload.prompt(job.Type)
	prompt := prompts.RenderJob(jobPrompt)
	if payload.BlockerAttempts > 0 && strings.TrimSpace(payload.BlockerClass) != "" && !payload.BlockerPreDelivery {
		// This run is an automatic operational-blocker retry (#532): the previous
		// attempt died on an environment condition, not on its own output, and may
		// have executed side effects before the blocker hit — so warn the agent its
		// prior approach was sound and ask it to reconcile prior artifacts rather than
		// duplicate them (slice F). Suppressed for a PRE-DELIVERY deferral
		// (BlockerPreDelivery, e.g. a checkout_contention hold): that deferral tripped
		// at the daemon pre-flight before any delivery, so the agent never executed and
		// there are zero prior artifacts to reconcile — this is its first real run.
		prompt = blockerRetryReconciliationNotice(payload.BlockerClass, payload.BlockerAttempts) + "\n\n" + prompt
	}
	firstRaw, firstRefreshedRef, firstEphemeral, firstDiag, firstErr := m.deliver(ctx, adapter, agent, job, &payload, prompt)
	if firstErr != nil {
		deliveryErr := asDeliveryError(firstErr)
		// PRE-TERMINAL operational-blocker classification (#532 slice E): consult the
		// injected deferrer BEFORE failing. If it re-queues the job (running->queued +
		// job.deferred), do NOT call m.fail — no job.failed reaches the [events] sink
		// first. At the FIRST delivery no RawOutputs are persisted yet, so an eligible
		// job (no result, not a child, budget left) defers here; the deferrer's own
		// guards refuse everything else and this falls through to the terminal path.
		if m.tryDeferBlocker(ctx, job.ID, deliveryErr) {
			return AgentResult{}, deferredError{cause: deliveryErr}
		}
		// Persist crash diagnostics (#806) before the terminal fail so `job show`
		// can explain a session that died without an envelope.
		// Best-effort: diagnostics must never change the failure path.
		m.storeFailureDiagnostics(ctx, job.ID, &payload, firstDiag)
		// #2224: preserve the findings this review had already produced. Same
		// best-effort contract as the diagnostics above - it must never change the
		// failure path - and it deliberately leaves the decision "failed", so a
		// partial can satisfy no merge gate and suppress no re-review.
		salvaged := m.salvagePartialReviewFindings(ctx, job, &payload)
		failErr := m.fail(ctx, job.ID, fmt.Sprintf("delivery failed: %v", firstErr))
		if salvaged && failErr == nil {
			// STRICTLY AFTER A SUCCESSFUL terminal transition. The ledger writer's
			// guard that stops a failed review's quoted-only findings becoming merge
			// obligations is conditioned on the job reading JobFailed, and the writer
			// re-fetches the job. Calling before fail() left it reading "running",
			// silently disabling the guard (round 1). Gating on fail's ERROR closes
			// the remaining race (round 2): fail is a CAS from JobRunning, and
			// CancelJob or the session reaper can win it, in which case the job never
			// reaches Failed and the write must not happen.
			m.recordSalvagedFindingsToLedger(ctx, job.ID)
		}
		// #1726: classify a SIGNALLED death beside the failure so the abandoned
		// population is findable. Recording only; nothing requeues.
		m.recordDeliverySignalKill(ctx, job.ID, firstErr, firstDiag)
		// Typed DeliveryError: this error is FROM the delivery seam (not about the
		// agent's output), the precondition for #532 operational classification.
		return AgentResult{}, deliveryErr
	}
	// SESSION SAFETY (#531): a job running under a per-job runtime override must
	// never write back to the agent's stored resume state — the stored ref
	// belongs to the DEFAULT runtime, and persisting an override-runtime ref
	// there would corrupt the agent's session identity. An ephemeral by-design
	// session (deliverFresh: the #531 fresh-ref path and the last+template
	// coordinator path, #665) is likewise never persisted — persisting the minted
	// UUID would rewrite a "last"/fresh registration and end the per-job isolation
	// after job 1. Both refs are still adopted in-memory below so repair retries
	// stay coherent. Only a genuine #443 dead-session self-heal re-pin persists.
	if payload.RuntimeOverride == "" && !registeredFreshRef && !firstEphemeral {
		m.persistRefreshedRuntimeRef(ctx, job.ID, agent, firstRefreshedRef)
	}
	// If the first delivery self-healed a dead session (#443), adopt the freshly
	// minted ref in-memory so a subsequent repair retry resumes the new session
	// rather than re-resuming the dead UUID (which would self-heal a second time
	// and orphan the first healed session).
	if firstRefreshedRef != "" {
		agent.RuntimeRef = firstRefreshedRef
	}
	payload.RawOutputs = append(payload.RawOutputs, firstRaw)

	// #1507: a delimiter-short envelope is CLOSED and accepted here rather than
	// re-asked. A clean parse always wins and carries no marker; the close is
	// only tried after the clean path failed on the whole output.
	result, resultRepair, parseErr := extractAgentResultForActionAllowingRepair(firstRaw, job.Type)
	if parseErr != nil {
		lastRaw := firstRaw
		lastDiag := firstDiag
		// If the run context ended during a drain or between repair attempts,
		// fail the job on a detached write context instead of returning a raw
		// context error and leaving a foreground job stuck in running (#3400).
		failIfContextDone := func(err error, diag *FailureDiagnostics) error {
			runErr := ctx.Err()
			if runErr == nil {
				return err
			}
			writeCtx, cancelWrite := terminalWriteContext(ctx)
			defer cancelWrite()
			if stateErr := m.ensureRunning(writeCtx, job.ID); stateErr != nil {
				return stateErr
			}
			_ = m.modifyPayload(writeCtx, job.ID, func(p *JobPayload) { p.applyRunFields(payload) })
			m.storeFailureDiagnostics(ctx, job.ID, &payload, diag)
			salvaged := m.salvagePartialReviewFindings(ctx, job, &payload)
			failErr := m.fail(ctx, job.ID, fmt.Sprintf("delivery failed: %v", runErr))
			if salvaged && failErr == nil {
				m.recordSalvagedFindingsToLedger(ctx, job.ID)
			}
			return runErr
		}
		// The agent may have delivered useful work but omitted the required
		// gitmoot_result envelope. Re-ask with the repair prompt up to
		// maxRepairAttempts times to salvage a recoverable missing envelope before
		// failing terminally (#495). Persist the malformed output and emit the
		// malformed_output event once, preserving the existing event semantics, then
		// loop the (previously single) repair re-ask.
		if err := m.modifyPayload(ctx, job.ID, func(p *JobPayload) { p.applyRunFields(payload) }); err != nil {
			return AgentResult{}, failIfContextDone(err, lastDiag)
		}
		if err := m.addEvent(ctx, job.ID, "malformed_output", parseErr.Error()); err != nil {
			return AgentResult{}, failIfContextDone(err, lastDiag)
		}

		for attempt := 1; attempt <= maxRepairAttempts; attempt++ {
			// Re-check cancellation before each repair delivery so a job cancelled
			// during the repair window is not re-asked (preserves the cancellation
			// guards).
			if err := m.ensureRunning(ctx, job.ID); err != nil {
				return AgentResult{}, failIfContextDone(err, lastDiag)
			}
			if err := m.addEvent(ctx, job.ID, "repair_retry", fmt.Sprintf("retrying with repair prompt (attempt %d of %d)", attempt, maxRepairAttempts)); err != nil {
				return AgentResult{}, failIfContextDone(err, lastDiag)
			}

			repairPrompt := prompts.RenderRepairPrompt(lastRaw, parseErr)
			repairRaw, repairRefreshedRef, repairEphemeral, repairDiag, repairErr := m.deliver(ctx, adapter, agent, job, &payload, repairPrompt)
			if repairErr != nil {
				deliveryErr := asDeliveryError(repairErr)
				// Same pre-terminal seam as the first delivery, but the deferrer's
				// duplicate-side-effect guard REFUSES this job: the persisted RawOutputs
				// from the completed first delivery prove side-effectful execution, so it
				// returns false and this takes the terminal path (no flap to avoid — the
				// job genuinely fails). Consulting it here keeps a single seam.
				if m.tryDeferBlocker(ctx, job.ID, deliveryErr) {
					return AgentResult{}, deferredError{cause: deliveryErr}
				}
				// Crash diagnostics (#806) for the repair delivery that died, mirroring
				// the first-delivery terminal above. Best-effort.
				m.storeFailureDiagnostics(ctx, job.ID, &payload, repairDiag)
				_ = m.fail(ctx, job.ID, fmt.Sprintf("repair delivery failed: %v", repairErr))
				m.recordDeliverySignalKill(ctx, job.ID, repairErr, repairDiag)
				return AgentResult{}, deliveryErr
			}
			// Same #531 override + #665 ephemeral guard as the first delivery: never
			// persist an override-runtime ref or a by-design per-job session onto the
			// agent's default-runtime resume state.
			if payload.RuntimeOverride == "" && !registeredFreshRef && !repairEphemeral {
				m.persistRefreshedRuntimeRef(ctx, job.ID, agent, repairRefreshedRef)
			}
			// Adopt a freshly minted session ref so the next repair re-ask resumes the
			// new session rather than re-resuming a dead UUID (mirrors the first
			// delivery's self-heal adoption above).
			if repairRefreshedRef != "" {
				agent.RuntimeRef = repairRefreshedRef
			}
			// #1507 fix 2, BEFORE the parse: a re-ask whose bytes equal the prior
			// attempt's cannot succeed where that attempt failed, so the loop stops
			// with its remaining attempt UNSPENT rather than paying another
			// round-trip. Measured: 51 of 63 retained malformed-envelope deaths on
			// this host contained a byte-identical consecutive re-ask.
			identicalRetry := RetryCannotDiffer(lastRaw, repairRaw)
			payload.RawOutputs = append(payload.RawOutputs, repairRaw)
			lastRaw = repairRaw
			lastDiag = repairDiag

			// #1507 fix 1's PLACEMENT, which the issue got wrong and the record
			// settled: every one of the 18 measured recoverable outputs sits at a
			// REPAIR attempt (indices 1 and 2), never the first delivery, so a close
			// attempted only before the loop would have recovered NONE of them.
			result, resultRepair, parseErr = extractAgentResultForActionAllowingRepair(repairRaw, job.Type)
			if parseErr == nil {
				break
			}
			if err := m.modifyPayload(ctx, job.ID, func(p *JobPayload) { p.applyRunFields(payload) }); err != nil {
				return AgentResult{}, failIfContextDone(err, lastDiag)
			}
			if identicalRetry {
				if err := m.addEvent(ctx, job.ID, repairRetryIdenticalEvent, fmt.Sprintf("stopping after attempt %d of %d: the re-ask returned byte-identical output (%d bytes), so a further attempt cannot differ", attempt, maxRepairAttempts, len(repairRaw))); err != nil {
					return AgentResult{}, failIfContextDone(err, lastDiag)
				}
				break
			}
		}

		if parseErr != nil {
			// The session completed every delivery but never produced a valid
			// envelope: record result-parse phase diagnostics (#806). The last
			// delivery's process evidence (exit code 0, its stderr) is what
			// explains the miss; synthesize a phase-only record when the adapter
			// carried none (a delivery that succeeded proves a session ran).
			if lastDiag == nil {
				lastDiag = &FailureDiagnostics{}
			}
			lastDiag.Phase = FailurePhaseResultParse
			m.storeFailureDiagnostics(ctx, job.ID, &payload, lastDiag)
			_ = m.fail(ctx, job.ID, fmt.Sprintf("repair output malformed: %v", parseErr))
			return AgentResult{}, parseErr
		}
	}

	// Delivery succeeded with a valid result; detach settlement from the run
	// deadline (#3400). ensureRunning and the CAS in finishWithPayload still
	// keep an operator cancel in the store from turning into succeeded.
	settleCtx, cancelSettle := terminalWriteContext(ctx)
	defer cancelSettle()

	if err := m.ensureRunning(settleCtx, job.ID); err != nil {
		return AgentResult{}, err
	}
	if err := m.recordResultRepair(settleCtx, job.ID, &payload, resultRepair); err != nil {
		return AgentResult{}, err
	}
	// #2316: a remote review exists to run the checks the local seat cannot.
	// When its own report says they did not run, record what it is: static.
	if execBackend == execbackend.Remote && strings.EqualFold(strings.TrimSpace(job.Type), "review") {
		if reason, clamped := ApplyRemoteChecksEvidenceCeiling(&result); clamped {
			_ = m.addEvent(settleCtx, job.ID, RemoteChecksEvidenceClampedEvent, fmt.Sprintf(
				"declared %s evidence was recorded as %s: %s", EvidenceExecuted, EvidenceStaticOnly, reason))
		}
	}
	payload.Result = &result
	// Mandatory review checks run whatever the result_checks mode, because the
	// mode is an audit dial and these are the review's own contract; a failure
	// takes the block path. #2364: a no-execution review must run nothing. The
	// agent flag covers a review made no-execution by its repository's policy,
	// which the worker applies on the agent; it is recorded on the payload here
	// so the stored job says which contract its verdict was produced under.
	var mandatoryFailed []ResultCheck
	if (payload.ReviewNoExecution || agent.NoExecution) && strings.EqualFold(strings.TrimSpace(job.Type), "review") {
		payload.ReviewNoExecution = true
		mandatoryFailed = NoExecutionReviewResultChecks(result)
	}
	if len(mandatoryFailed) > 0 {
		payload.ResultChecks = mandatoryFailed
		summary := SummarizeResultChecks(mandatoryFailed)
		_ = m.addEvent(settleCtx, job.ID, ResultChecksFailedEventKind, summary)
		if err := m.modifyPayload(settleCtx, job.ID, func(p *JobPayload) { p.applyRunFields(payload) }); err != nil {
			return AgentResult{}, err
		}
		if err := m.fail(settleCtx, job.ID, "result checks failed: "+summary); err != nil {
			return AgentResult{}, err
		}
		return AgentResult{}, &ResultChecksError{Failed: mandatoryFailed}
	}
	// #526 deterministic binary-checklist audit of the parsed result. The worktree
	// observation above is recorded in every mode. Off (the zero value and "off")
	// runs no checks and emits no failure; warn records failures (job event + job-
	// detail field + feed-forward row) but preserves the result's decision; block
	// additionally routes a failure down the same terminal path a malformed result
	// takes (m.fail). The audit itself is pure and LLM-free.
	if mode := normalizeResultCheckMode(m.resultCheckMode); mode != ResultChecksOff {
		if failed := FailedResultChecks(ResultCheckInput{Action: job.Type, Result: result}); len(failed) > 0 {
			payload.ResultChecks = failed
			summary := SummarizeResultChecks(failed)
			// Surface in `gitmoot job events`/`job show`. Best-effort in block mode
			// (the fail path below is authoritative); required in warn mode so the
			// failure is visible, hence the error is returned there.
			if err := m.addEvent(settleCtx, job.ID, ResultChecksFailedEventKind, summary); err != nil && mode != ResultChecksBlock {
				return AgentResult{}, err
			}
			// Feed-forward stub (#526): persist the failures so the
			// optimizer can later consume them as structured feedback. Best-effort —
			// it must never fail the job, and it does nothing tonight beyond storing.
			rootID := strings.TrimSpace(payload.RootJobID)
			if rootID == "" {
				rootID = job.ID
			}
			_ = m.store.RecordResultCheckFailures(settleCtx, job.ID, rootID, job.Type, toDBResultCheckFailures(failed))
			if mode == ResultChecksBlock {
				// Persist the payload (carrying ResultChecks + Result) BEFORE failing so
				// the job-detail surface shows exactly which checks failed, then map the
				// audit failure onto the terminal contract-violation path via m.fail.
				if err := m.modifyPayload(settleCtx, job.ID, func(p *JobPayload) { p.applyRunFields(payload) }); err != nil {
					return AgentResult{}, err
				}
				if err := m.fail(settleCtx, job.ID, "result checks failed: "+summary); err != nil {
					return AgentResult{}, err
				}
				return AgentResult{}, &ResultChecksError{Failed: failed}
			}
		}
	}
	// #2799: last, after every check that can fail the job, because the round
	// cap files its follow-up issues as part of stamping and a failed job must
	// not have filed any. Detached from the run deadline with a two-minute bound
	// sized for filing follow-up issues on GitHub.
	roundCapCtx, cancelRoundCap := context.WithTimeout(context.WithoutCancel(ctx), roundCapStampGrace)
	m.stampReviewRoundCap(roundCapCtx, job, &payload)
	cancelRoundCap()
	state := stateForDecision(result.Decision)
	message := fmt.Sprintf("job %s", state)
	if err := m.finishWithPayload(settleCtx, job.ID, state, message, payload); err != nil {
		return AgentResult{}, &ResultNotRecordedError{
			JobID: job.ID, Generation: job.LifecycleGeneration, State: state, Message: message, Payload: payload, Err: err,
		}
	}
	return result, nil
}

// ResultNotRecordedError reports that the runtime returned a result but its
// terminal write failed, so the row is most likely still running without it.
// It carries everything needed to repeat that write: see
// Engine.RecordUnrecordedResult.
type ResultNotRecordedError struct {
	JobID      string
	Generation int64
	State      JobState
	Message    string
	Payload    JobPayload
	Err        error
}

func (e *ResultNotRecordedError) Error() string {
	return fmt.Sprintf("job %s result (%s) produced but not recorded: %v", e.JobID, e.State, e.Err)
}

func (e *ResultNotRecordedError) Unwrap() error { return e.Err }

func jobExecutionBackend(agent runtime.Agent) (execbackend.Backend, error) {
	if strings.TrimSpace(agent.ExecBackend) == "" {
		return execbackend.Local, nil
	}
	return execbackend.ParseImplemented(agent.ExecBackend)
}

// deliver returns the delivery's raw text, refreshed runtime ref, ephemeral
// flag, redacted crash-diagnostics snapshot (#806, nil when no CLI process
// ran), and error.
func (m Mailbox) deliver(ctx context.Context, adapter DeliveryAdapter, agent runtime.Agent, job db.Job, payload *JobPayload, prompt string) (string, string, bool, *FailureDiagnostics, error) {
	// PLAN GATE (#1479), against the EFFECTIVE runtime — after any #531 per-job
	// override has been applied to the agent. A plan request the runtime cannot
	// honour FAILS the delivery here: dropping the flag and running normally would
	// silently turn a plan-gated brief into an ordinary implementation, with the
	// only evidence being an argv nobody reads. The unpaired plan_into shape is
	// re-checked because a payload can reach delivery without passing through
	// Enqueue (re-enqueues, hand-repaired rows).
	if payload.Plan || strings.TrimSpace(payload.PlanInto) != "" {
		if !payload.Plan {
			return "", "", false, nil, errors.New("job plan_into requires plan mode; set plan on the job or drop plan_into")
		}
		if !runtime.SupportsPlanMode(agent.Runtime) {
			return "", "", false, nil, planDispatchError(agent.Runtime, payload.Plan, payload.PlanInto)
		}
		// A PLAN REQUEST IS A WRITE REQUEST. Plan mode ends in an implementation
		// phase — upstream omp auto-approves the plan and switches into executing
		// it, ADDING the write tool to the active set — so it needs the same policy
		// an implement job needs. Without this, plan mode is a bypass: the only
		// Gitmoot-side write gate (readOnlyImplementationBlocked) keys on
		// job type == "implement" and returns false for everything else, so a
		// read-only seat refused an implement job would accept an `ask` job
		// carrying plan and write code anyway. Checked here rather than only at
		// enqueue because the policy lives on the agent row the delivery resolved,
		// and because a payload can reach delivery without passing Enqueue.
		if !runtime.PolicyGrantsImplementWrite(agent.AutonomyPolicy) {
			return "", "", false, nil, fmt.Errorf("agent %q has autonomy policy %q, which does not grant write: a plan-mode job ends in an implementation phase, so it requires the same policy an implement job requires (set the agent's policy to workspace-write or drop plan from the job)", agent.Name, runtime.NormalizeStoredAutonomyPolicy(agent.AutonomyPolicy))
		}
	}
	delivery := runtime.Job{
		ID:          job.ID,
		AgentName:   agent.Name,
		Action:      job.Type,
		Prompt:      prompt,
		Repository:  payload.Repo,
		PullRequest: payload.PullRequest,
		Model:       payload.Model,
		Effort:      payload.Effort,
		Plan:        payload.Plan,
		PlanInto:    payload.PlanInto,
		OnPID: func(pid int) {
			startTime := RuntimeProcessIdentity(pid)
			pgid := RuntimeProcessGroupID(pid)
			payload.RuntimePID = pid
			payload.RuntimePIDStartTime = startTime
			payload.RuntimePGID = pgid
			// Persist before the runner blocks so an independently invoked doctor
			// can inspect the running job. Best-effort: observability must never
			// turn a successful runtime start into a delivery failure.
			_ = m.modifyPayload(ctx, job.ID, func(p *JobPayload) {
				p.RuntimePID = pid
				p.RuntimePIDStartTime = startTime
				p.RuntimePGID = pgid
			})
		},
	}
	// #652: thread in the runtime's configured registry default_model as the FINAL
	// model fallback. EffectiveModel applies the precedence (job.Model > agent.Model
	// > this default), so an agent/job --model always wins; a nil hook or empty
	// default forces nothing and is byte-identical. Resolved for the agent's
	// EFFECTIVE runtime, so a #531 per-job runtime override picks up the override
	// runtime's default.
	if m.RuntimeDefaultModel != nil {
		delivery.RuntimeDefaultModel = m.RuntimeDefaultModel(agent.Runtime)
	}
	if m.RuntimeDefaultEffort != nil {
		delivery.RuntimeDefaultEffort = m.RuntimeDefaultEffort(agent.Runtime)
	}
	result, err := adapter.Deliver(ctx, agent, delivery)
	if err != nil {
		// The adapter's own failure carries the model it asked its runtime for
		// (#3070), so a review fallback names what failed without guessing.
		err = DeliveryError{Err: err, Model: strings.TrimSpace(result.RequestedModel)}
	}
	// Detach post-delivery writes from the run deadline (#3400): GroupRunner
	// returns a finished result even when the deadline fell during the group drain.
	settleCtx, cancelSettle := terminalWriteContext(ctx)
	defer cancelSettle()
	// Record the model the adapter actually executed with on successful delivery
	// (#3089) so metrics and jobs.model reflect real execution evidence rather
	// than a stale enqueue-time default or a model-less runtime like shell.
	if err == nil {
		payload.ExecutedModel = strings.TrimSpace(result.ExecutedModel)
	}
	// A successful adapter return ends runtime-process supervision. Clear its
	// identity before review checks and other settlement work: the runtime
	// process has exited normally, so a dead PID no longer proves the job is
	// orphaned. Leaving it recorded would let the daemon's prompt dead-process
	// reaper cancel legitimate post-delivery work.
	if err == nil && payload.RuntimePID > 0 {
		executedModel := payload.ExecutedModel
		m.clearRuntimeIdentity(settleCtx, job.ID, payload)
		if saveErr := m.modifyPayload(settleCtx, job.ID, func(p *JobPayload) {
			p.ExecutedModel = executedModel
			p.RuntimePID = 0
			p.RuntimePIDStartTime = ""
			p.RuntimePGID = payload.RuntimePGID
		}); saveErr != nil {
			return "", "", false, nil, fmt.Errorf("clear completed runtime identity: %w", saveErr)
		}
	}
	// Record the adapter's own evidence of the plan shape it dispatched, so a
	// reader can tell a plan run from a normal one without re-deriving it from the
	// argv. Written before the error branch: a plan run that failed is still a plan
	// run, and that is exactly when the evidence matters.
	payload.PlanMode = result.PlanMode
	if err == nil && agent.Runtime == runtime.OmpRuntime {
		// Every successful OMP delivery appends an evidence row, including an
		// empty-provider tombstone. A retry that succeeds without provider metadata
		// must invalidate an older attempt's provider instead of inheriting it.
		provider := strings.TrimSpace(result.UpstreamProvider)
		message := "successful OMP delivery did not report an upstream provider"
		if provider != "" {
			message = "successful OMP delivery verified upstream provider"
		}
		if eventErr := m.store.AddJobEvent(settleCtx, db.JobEvent{
			JobID: job.ID, Kind: ompProviderVerifiedEventKind, Message: message,
			Runtime: runtime.OmpRuntime, Provider: provider,
		}); eventErr != nil {
			return "", "", false, nil, fmt.Errorf("persist OMP upstream-provider evidence: %w", eventErr)
		}
	}
	// Preserve the last runtime identity while the job remains running. The
	// liveness sweep needs the exact process that produced the retained transcript;
	// terminal transitions clear it atomically with settlement below.
	// Record best-effort runtime token usage so the per-root delegation token
	// budget (#338 Part B) can sum a tree's cost. Failed runtimes are billed too:
	// adapters return whatever usage their partial output proved before exit.
	// Usage accounting must never fail a delivery, so every write error here is
	// swallowed.
	usage := db.JobUsage{
		InputTokens:      result.InputTokens,
		OutputTokens:     result.OutputTokens,
		CacheReadTokens:  result.CacheReadTokens,
		CacheWriteTokens: result.CacheWriteTokens,
	}
	// Only persist when a positive count remains so runtimes that report nothing
	// (e.g. the shell runtime) or a delta that resolved to 0 leave the columns at
	// their 0 default rather than taking a no-op write.
	if usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.CacheReadTokens > 0 || usage.CacheWriteTokens > 0 {
		_ = m.store.UpdateJobUsage(settleCtx, job.ID, usage)
	}
	diag := failureDiagnosticsFromSession(result.SessionDiag)
	if strings.TrimSpace(result.Summary) != "" {
		return result.Summary, result.RefreshedRuntimeRef, result.SessionEphemeral, diag, err
	}
	return result.Raw, result.RefreshedRuntimeRef, result.SessionEphemeral, diag, err
}

// storeFailureDiagnostics persists crash diagnostics (#806) onto the job
// payload just before a no-envelope terminal fail. Best-effort by design: a
// nil diag (no CLI process ran) stores nothing, and a persist error never
// changes the failure path.
func (m Mailbox) storeFailureDiagnostics(ctx context.Context, jobID string, payload *JobPayload, diag *FailureDiagnostics) {
	if diag == nil {
		return
	}
	payload.FailureDiagnostics = diag
	writeCtx, cancel := terminalWriteContext(ctx)
	defer cancel()
	_ = m.modifyPayload(writeCtx, jobID, func(p *JobPayload) {
		p.FailureDiagnostics = diag
	})
}

// persistRefreshedRuntimeRef re-pins an agent that self-healed a dead session
// (#443). It is best-effort and fail-open: a ref-write failure must never fail an
// otherwise-successful job, mirroring the usage-write swallow in deliver. It
// emits a session_refresh_retry event alongside the repair_retry pattern so the
// self-heal is observable.
func (m Mailbox) persistRefreshedRuntimeRef(ctx context.Context, jobID string, agent runtime.Agent, refreshedRef string) {
	if refreshedRef == "" || refreshedRef == agent.RuntimeRef {
		return
	}
	writeCtx, cancel := terminalWriteContext(ctx)
	defer cancel()
	_ = m.store.UpdateAgentRuntimeRef(writeCtx, agent.Name, refreshedRef)
	_ = m.addEvent(writeCtx, jobID, "session_refresh_retry", fmt.Sprintf("re-pinned agent %q to fresh runtime session after dead-session self-heal", agent.Name))
}

func (m Mailbox) finish(ctx context.Context, jobID string, state JobState, message string) error {
	writeCtx, cancel := terminalWriteContext(ctx)
	defer cancel()
	var transitioned bool
	var err error
	if job, loadErr := m.store.GetJob(writeCtx, jobID); loadErr == nil {
		if payload, payloadErr := DecodeJobPayload(job); payloadErr == nil {
			m.clearRuntimeIdentity(writeCtx, jobID, &payload)
			message = terminalMessageWithDiagnostics(state, message, payload.FailureDiagnostics)
			if encoded, encodeErr := marshalPayload(payload); encodeErr == nil {
				transitioned, err = m.store.TransitionJobStatePayloadWithEvent(writeCtx, jobID, string(JobRunning), string(state), encoded, db.JobEvent{
					JobID: jobID, Kind: string(state), Message: message,
				})
			}
		}
	}
	if err == nil && !transitioned {
		transitioned, err = m.store.TransitionJobStateWithEvent(writeCtx, jobID, string(JobRunning), string(state), db.JobEvent{
			JobID: jobID, Kind: string(state), Message: message,
		})
	}
	if err != nil {
		return err
	}
	if !transitioned {
		latest, getErr := m.store.GetJob(writeCtx, jobID)
		if getErr != nil {
			return getErr
		}
		return fmt.Errorf("job %q is %s, not running", jobID, latest.State)
	}
	// Best-effort outbound emit on the genuine running->terminal transition, wired
	// symmetrically with finishWithPayload (#446). m.fail (delivery failure,
	// malformed-output-after-repair) reaches a terminal state through THIS path,
	// not finishWithPayload, so without this the most common runtime failure mode
	// silently never emits job.failed/job.blocked. finish has no payload arg, so
	// load the stored one for full root_id/repo; when it carries no Result (the
	// usual delivery-failure case) synthesize a transient one from the transition
	// message so detail is a meaningful, redacted failure summary. Gated on
	// transitioned==true (fires exactly once) and nil-safe (no EventSink => no-op,
	// byte-identical). The load failure degrades gracefully to an id-rooted emit
	// rather than dropping the event or failing the finish.
	if m.emitTerminal != nil {
		payload := m.loadTerminalEmitPayload(writeCtx, jobID, message)
		m.emitTerminal(writeCtx, jobID, state, payload)
	}
	return nil
}

// loadTerminalEmitPayload loads the stored payload for a finish-path terminal
// emit, ensuring a non-nil Result so the emit detail carries a failure summary.
// A delivery/parse failure transitions via finish without a stored Result; the
// transition message (e.g. "delivery failed: ...") is the only failure context,
// so synthesize a transient Result from it (in-memory only — never persisted).
// On any load error it returns a minimal payload so the emit still fires.
func (m Mailbox) loadTerminalEmitPayload(ctx context.Context, jobID, message string) JobPayload {
	job, err := m.store.GetJob(ctx, jobID)
	if err != nil {
		return JobPayload{Result: &AgentResult{Summary: strings.TrimSpace(message)}}
	}
	payload, err := DecodeJobPayload(job)
	if err != nil {
		return JobPayload{Result: &AgentResult{Summary: strings.TrimSpace(message)}}
	}
	if payload.Result == nil {
		payload.Result = &AgentResult{Summary: strings.TrimSpace(message)}
	}
	return payload
}

func (m Mailbox) finishWithPayload(ctx context.Context, jobID string, state JobState, message string, payload JobPayload) error {
	writeCtx, cancel := terminalWriteContext(ctx)
	defer cancel()
	return m.writeTerminalPayload(writeCtx, jobID, state, message, payload, nil)
}

// claimAnchor pins a terminal write to one claimed run: still running at
// generation, under runner's claim.
type claimAnchor struct {
	generation int64
	runner     db.JobRunner
}

// writeTerminalPayload is finishWithPayload's write on the caller's writeCtx.
// A nil anchor keeps the historical unanchored running->state transition.
func (m Mailbox) writeTerminalPayload(writeCtx context.Context, jobID string, state JobState, message string, payload JobPayload, anchor *claimAnchor) error {
	m.clearRuntimeIdentity(writeCtx, jobID, &payload)
	message = terminalMessageWithDiagnostics(state, message, payload.FailureDiagnostics)
	encoded, err := marshalPayload(payload)
	if err != nil {
		return err
	}
	terminal := db.JobEvent{JobID: jobID, Kind: string(state), Message: message}
	advance := db.JobEvent{JobID: jobID, Kind: "advance_started", Message: "workflow advancement started"}
	var transitioned bool
	if anchor == nil {
		transitioned, err = m.store.TransitionJobStatePayloadWithEvent(writeCtx, jobID, string(JobRunning), string(state), encoded, terminal, advance)
	} else {
		transitioned, err = m.store.TransitionClaimedRunningJobPayloadWithEvent(writeCtx, jobID, anchor.generation, anchor.runner, string(state), encoded, terminal, advance)
	}
	if err != nil {
		return err
	}
	if !transitioned {
		latest, getErr := m.store.GetJob(writeCtx, jobID)
		if getErr != nil {
			return getErr
		}
		if anchor != nil {
			return fmt.Errorf("job %q is %s at lifecycle generation %d, no longer the run claimed at generation %d", jobID, latest.State, latest.LifecycleGeneration, anchor.generation)
		}
		return fmt.Errorf("job %q is %s, not running", jobID, latest.State)
	}
	// Best-effort outbound emit on the genuine running->terminal transition only
	// (#446). Gated on transitioned==true so a re-run never double-emits; nil-safe
	// so the default (no EventSink) path is byte-identical.
	if m.emitTerminal != nil {
		m.emitTerminal(writeCtx, jobID, state, payload)
	}
	// Record resumable gates for a blocked stage that carries a `needs` list (#682)
	// so the blocker becomes actionable: `gitmoot job gates` lists them and clearing
	// them all auto-re-runs the stage. This is the single result-bearing terminal
	// chokepoint (an agent-returned blocked decision routes here via
	// stateForDecision), so the daemon-owned permission/pre-flight blocked paths
	// (Result nil, no needs) never reach it. Gated on state==JobBlocked and a
	// non-empty needs list, so every non-blocked terminal — and a blocked result
	// with no needs — writes nothing and is byte-identical. Best-effort: a gate
	// write must never turn a successfully-recorded blocked transition into an error.
	// Content-free needs are dropped BEFORE admission and before recording:
	// `needs: [{}]` used to be admitted on a raw len() and written to
	// job_gates verbatim, so a human saw a gate row reading "{}".
	if state == JobBlocked && payload.Result != nil {
		recordable := actionableEntries(payload.Result.Needs)
		if len(recordable) > 0 {
			if _, gateErr := m.store.RecordJobGates(writeCtx, jobID, recordable); gateErr == nil {
				_ = m.addEvent(writeCtx, jobID, "gates_recorded", fmt.Sprintf("recorded %d resumable gate(s) from needs", len(recordable)))
			}
		}
	}
	return nil
}

const runtimeGroupNotEmptyEventKind = "job_runtime_group_not_empty"

// clearRuntimeIdentity drops the recorded runtime process once it has ended. If
// members of its process group are still alive, the group id stays in the payload
// and an event names it, so a leaked helper can be found (#1361). A payload
// without a runtime pid has nothing left to clear.
func (m Mailbox) clearRuntimeIdentity(ctx context.Context, jobID string, payload *JobPayload) {
	if payload == nil || payload.RuntimePID <= 0 {
		return
	}
	empty, reason := verifyRuntimeGroupEmpty(payload.RuntimePID, payload.RuntimePGID, payload.RuntimePIDStartTime)
	payload.RuntimePID = 0
	payload.RuntimePIDStartTime = ""
	if empty {
		payload.RuntimePGID = 0
		return
	}
	_ = m.addEvent(ctx, jobID, runtimeGroupNotEmptyEventKind, reason)
}

func terminalMessageWithDiagnostics(state JobState, message string, diag *FailureDiagnostics) string {
	if state != JobFailed || diag == nil || strings.TrimSpace(diag.StderrTail) == "" {
		return message
	}
	return RedactCommentText(message) + "\nstderr tail:\n" + diag.StderrTail
}

func (m Mailbox) ensureRunning(ctx context.Context, jobID string) error {
	latest, err := m.store.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if latest.State != string(JobRunning) {
		return fmt.Errorf("job %q is %s, not running", jobID, latest.State)
	}
	return nil
}

type claimObserverKey struct{}

// WithClaimObserver returns ctx carrying observe, which Mailbox.Run calls with
// the job ID and the exact lifecycle generation of each queued->running claim
// it makes under ctx. It lets a caller that hands the claim to the engine know
// precisely which run it owns.
func WithClaimObserver(ctx context.Context, observe func(jobID string, generation int64)) context.Context {
	return context.WithValue(ctx, claimObserverKey{}, observe)
}

func (m Mailbox) claim(ctx context.Context, job db.Job) error {
	if job.State != string(JobQueued) {
		return fmt.Errorf("job %q is %s, not queued", job.ID, job.State)
	}
	// Stamp the claiming process's identity in the SAME atomic queued->running
	// UPDATE (#651): runner_boot_id (db.BootID) is the cross-boot liveness signal
	// that lets the daemon recover this job immediately after a reboot, and
	// runner_pid is recorded for observability only. Off Linux BootID() is "", so
	// the row is identity-less and only the existing age/lease recovery applies.
	// The claim is anchored to the generation just read, so the generation
	// reported to a claim observer is exactly the run this claim started (#2618).
	claimed, err := m.store.ClaimRunningJobAtGeneration(ctx, job.ID, string(JobQueued), job.LifecycleGeneration, string(JobRunning), db.JobEvent{
		JobID:   job.ID,
		Kind:    string(JobRunning),
		Message: "job started",
	}, os.Getpid(), db.BootID())
	if err != nil {
		return err
	}
	if !claimed {
		latest, getErr := m.store.GetJob(ctx, job.ID)
		if getErr != nil {
			return getErr
		}
		if latest.State == string(JobQueued) {
			return fmt.Errorf("job %q was re-queued at lifecycle generation %d before generation %d could be claimed", job.ID, latest.LifecycleGeneration, job.LifecycleGeneration)
		}
		return fmt.Errorf("job %q is %s, not queued", job.ID, latest.State)
	}
	if observe, ok := ctx.Value(claimObserverKey{}).(func(string, int64)); ok && observe != nil {
		observe(job.ID, job.LifecycleGeneration)
	}
	return nil
}

func (m Mailbox) fail(ctx context.Context, jobID string, message string) error {
	return m.finish(ctx, jobID, JobFailed, message)
}

const (
	terminalWriteGrace = 30 * time.Second
	roundCapStampGrace = 2 * time.Minute
)

// terminalWriteContext detaches terminal persistence from the run deadline while
// retaining values (including the runtime-session owner token), and bounds every
// detached write so a stuck store can never hold the worker indefinitely.
func terminalWriteContext(runCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(runCtx), terminalWriteGrace)
}

func (m Mailbox) addEvent(ctx context.Context, jobID string, kind string, message string) error {
	return m.store.AddJobEvent(ctx, db.JobEvent{JobID: jobID, Kind: kind, Message: message})
}

// savePayload unconditionally replaces a job's whole payload (no read-modify-write).
// Production read-modify-write callers use modifyPayload instead (#3071).
func (m Mailbox) savePayload(ctx context.Context, jobID string, payload JobPayload) error {
	encoded, err := marshalPayload(payload)
	if err != nil {
		return err
	}
	return m.store.UpdateJobPayload(ctx, jobID, encoded)
}

// applyRunFields copies the fields Mailbox.Run owns for the current run onto
// a freshly read payload, so each run save writes the same set (#3071).
func (p *JobPayload) applyRunFields(run JobPayload) {
	p.RawOutputs = append([]string(nil), run.RawOutputs...)
	p.ExecutedModel = run.ExecutedModel
	p.PlanMode = run.PlanMode
	p.ResultRepair = run.ResultRepair
	p.Result = run.Result
	p.ReviewNoExecution = run.ReviewNoExecution
	p.ResultChecks = append([]ResultCheck(nil), run.ResultChecks...)
	p.FailureDiagnostics = run.FailureDiagnostics
}

// modifyPayload performs a compare-and-swap read-modify-write of jobID's
// payload, applying only the fields mutated by mutate (#3071).
func (m Mailbox) modifyPayload(ctx context.Context, jobID string, mutate func(p *JobPayload)) error {
	return m.modifyPayloadIf(ctx, jobID, db.ModifyJobPayloadOptions{}, mutate)
}

// modifyPayloadIf is modifyPayload for a row that must match opts; one that
// does not is left alone without an error.
func (m Mailbox) modifyPayloadIf(ctx context.Context, jobID string, opts db.ModifyJobPayloadOptions, mutate func(p *JobPayload)) error {
	_, err := m.store.ModifyJobPayload(ctx, jobID, opts, func(current db.Job) (string, bool, error) {
		p, err := DecodeJobPayload(current)
		if err != nil {
			return "", false, err
		}
		mutate(&p)
		encoded, err := marshalPayload(p)
		if err != nil {
			return "", false, err
		}
		return encoded, true, nil
	})
	return err
}

func (p JobPayload) prompt(action string) prompts.JobPrompt {
	return prompts.JobPrompt{
		Repo:         p.Repo,
		Branch:       p.Branch,
		PullRequest:  p.PullRequest,
		Task:         taskLabel(p.TaskID, p.TaskTitle),
		Sender:       p.Sender,
		Action:       action,
		Instructions: p.Instructions,
		Constraints:  p.Constraints,
	}
}

// validateJobRequest is the STRICT form, used by every dispatch path: a job that
// will be enqueued must name an agent, because an agent is the only thing that can
// run it. The externally-driven session path uses validateExternalJobRequest
// instead, which accepts an org role as attribution for work already done (#1718).
// The split is deliberate: relaxing THIS function would let a dispatch be created
// with nobody to execute it.
func validateJobRequest(request JobRequest) error {
	if strings.TrimSpace(request.Agent) == "" {
		return errors.New("job agent is required")
	}
	return validateJobRequestExceptActor(request)
}

// validateExternalJobRequest permits attribution to name an acting ORG ROLE in
// place of an agent, and is scoped to session records - work the caller already
// performed, which is never enqueued.
func validateExternalJobRequest(request JobRequest) error {
	if strings.TrimSpace(request.Agent) == "" && strings.TrimSpace(request.ActingOrgRole) == "" {
		return errors.New("job agent or acting org role is required")
	}
	return validateJobRequestExceptActor(request)
}

// validateJobRequestExceptActor holds every rule that does not concern WHO acts.
func validateJobRequestExceptActor(request JobRequest) error {
	switch {
	case strings.TrimSpace(request.ID) == "":
		return errors.New("job id is required")
	case strings.TrimSpace(request.Action) == "":
		return errors.New("job action is required")
	case strings.TrimSpace(request.Repo) == "":
		return errors.New("job repo is required")
	}
	if err := ValidateWorkflowID(request.WorkflowID); err != nil {
		return err
	}
	if err := validateJobPlanRequest(request); err != nil {
		return err
	}
	return validateJobRuntimeOverrideRequest(request)
}

// validateJobPlanRequest rejects an impossible plan request (#1479) at the
// enqueue chokepoint, BEFORE a job row exists, so every producer fails fast with
// an actionable error instead of enqueuing a job whose plan intent the worker
// would have to drop. Two shapes are impossible:
//
//   - plan_into without plan: upstream omp only accepts --plan-yolo-into
//     alongside --plan-yolo, so this exits non-zero at the CLI with no envelope.
//   - a plan aimed at an EXPLICIT runtime override whose runtime has no plan mode:
//     the requested runtime is already known here, so the refusal need not wait
//     for dispatch.
//
// The agent's own default runtime is NOT resolvable in this pure check (it needs
// the store), so the authoritative runtime gate is planDispatchError, applied in
// deliver against the EFFECTIVE runtime. Both must exist: this one is earlier,
// that one is complete.
func validateJobPlanRequest(request JobRequest) error {
	planInto := strings.TrimSpace(request.PlanInto)
	if !request.Plan {
		if planInto != "" {
			return errors.New("job plan_into requires plan mode; set plan on the job or drop plan_into")
		}
		return nil
	}
	if override := strings.TrimSpace(request.RuntimeOverride); override != "" && !runtime.SupportsPlanMode(override) {
		return planDispatchError(override, request.Plan, planInto)
	}
	return nil
}

// planDispatchError is the single message for "this runtime cannot honour a plan
// request". Proceeding as a normal run instead would turn a plan-gated brief into
// a silent ordinary implementation, which is the exact defect #1479 exists to
// remove, so the job fails loudly rather than quietly losing its shape.
// planDispatchError describes the REQUEST as the operator wrote it, deliberately
// not via runtime.PlanModeDescriptor. That helper renders the RESOLVED evidence of
// a run and names a runtime default when Gitmoot did not pick a target — true for
// a dispatched omp run, nonsense in a refusal aimed at a runtime that has no plan
// mode and therefore no default. The operator needs to see what they asked for.
func planDispatchError(runtimeName string, plan bool, planInto string) error {
	shape := "plan"
	if into := strings.TrimSpace(planInto); into != "" {
		shape = "plan-into:" + into
	}
	return fmt.Errorf("runtime %q cannot honour plan mode (%s): only the omp runtime implements it; drop plan from the job or route it to an omp seat",
		strings.TrimSpace(runtimeName), shape)
}

const workflowIDSegmentPattern = `[a-z0-9]+(-[a-z0-9]+)*`

var workflowIDRe = regexp.MustCompile(`^` + workflowIDSegmentPattern + `(/` + workflowIDSegmentPattern + `)?$`)

// ValidateWorkflowID applies the global external-workflow label contract.
// Empty means the job is ungrouped and is always accepted.
func ValidateWorkflowID(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if len(value) > 64 {
		return errors.New("campaign label must be at most 64 characters")
	}
	if !workflowIDRe.MatchString(value) {
		return fmt.Errorf("invalid campaign label %q: use lowercase letters, digits, and single hyphens, with at most one slash between namespace and campaign", value)
	}
	return nil
}

// validateJobRuntimeOverrideRequest rejects an invalid per-job runtime
// override (#531) at the enqueue chokepoint, BEFORE a job row exists, so every
// producer (CLI dispatch, daemon re-enqueues, future delegation runtime) fails
// fast with an actionable error instead of enqueuing a job the worker cannot
// run. Empty override = no override = always valid.
func validateJobRuntimeOverrideRequest(request JobRequest) error {
	override := strings.TrimSpace(request.RuntimeOverride)
	ref := strings.TrimSpace(request.RuntimeOverrideRef)
	if override == "" {
		if ref != "" {
			return errors.New("job runtime override session requires a runtime override")
		}
		return nil
	}
	if _, err := (runtime.Factory{}).Adapter(override); err != nil {
		return err
	}
	if ref == "" {
		return fmt.Errorf("job runtime override %q requires a session reference", override)
	}
	if override == runtime.ShellRuntime && runtime.IsFreshRef(ref) {
		return errors.New("shell runtime override requires an explicit session command (shell sessions are commands, not resumable sessions)")
	}
	// SESSION SAFETY (#531): "last" names no concrete session — the delivery
	// would resume whichever session in the checkout is most recent (possibly an
	// agent's default-runtime session, mid-flight), while the lock key would be
	// the literal "runtime:<rt>:last" and so could never serialize with that
	// concrete session's lock. Shell refs are commands, not resumable sessions,
	// so they are exempt.
	if override != runtime.ShellRuntime && ref == runtime.LastRef {
		return errors.New("job runtime override session \"last\" is not allowed; use an explicit session id")
	}
	return nil
}

func marshalPayload(payload JobPayload) (string, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// ParseJobPayload decodes a stored job payload (the same form the mailbox
// writes). It does not know the job's type; a reader that acts on a review
// decision uses DecodeJobPayload.
func ParseJobPayload(value string) (JobPayload, error) {
	return unmarshalPayload(value)
}

// DecodeJobPayload decodes a stored job's payload with the job's own type as
// context. A stored #1685 review announcement (a review result that carries
// delegations[] or fan_out:true) said "approved" or "changes_requested" about a
// panel it only dispatched; it is not a verdict. Its decision is replaced with
// HistoricalFanOutDecision, so the merge gate, required-reviewer slots,
// objection supersession, verdict claims and comments treat the row as an
// abstention. No new result carries either mark (#2588). Only review rows are
// touched: an ask or implement result with delegations keeps its decision.
func DecodeJobPayload(job db.Job) (JobPayload, error) {
	payload, err := unmarshalPayload(job.Payload)
	if err != nil || payload.Result == nil || !strings.EqualFold(strings.TrimSpace(job.Type), "review") {
		return payload, err
	}
	switch strings.ToLower(strings.TrimSpace(payload.Result.Decision)) {
	case "approved", "changes_requested":
	default:
		return payload, nil
	}
	var marks struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(job.Payload), &marks); err != nil {
		return JobPayload{}, fmt.Errorf("parse job payload result: %w", err)
	}
	var announced struct {
		Delegations []json.RawMessage `json:"delegations"`
		FanOut      bool              `json:"fan_out"`
	}
	if err := json.Unmarshal(marks.Result, &announced); err != nil {
		return JobPayload{}, fmt.Errorf("parse job payload result marks: %w", err)
	}
	if len(announced.Delegations) > 0 || announced.FanOut {
		result := *payload.Result
		result.Decision = HistoricalFanOutDecision
		payload.Result = &result
		payload.announcedResult = marks.Result
		payload.announcedFor = payload.Result
	}
	return payload, nil
}

func unmarshalPayload(value string) (JobPayload, error) {
	var payload JobPayload
	if err := json.Unmarshal([]byte(value), &payload); err != nil {
		return JobPayload{}, fmt.Errorf("parse job payload: %w", err)
	}
	return payload, nil
}

func taskLabel(id string, title string) string {
	id = strings.TrimSpace(id)
	title = strings.TrimSpace(title)
	switch {
	case id == "":
		return title
	case title == "":
		return id
	default:
		return id + ": " + title
	}
}

func compactStrings(values []string) []string {
	compacted := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			compacted = append(compacted, value)
		}
	}
	return compacted
}

func cloneReviewScope(scope *ReviewScope) *ReviewScope {
	if scope == nil {
		return nil
	}
	return &ReviewScope{
		PreviousHeadSHA:   strings.TrimSpace(scope.PreviousHeadSHA),
		MergeBase:         strings.TrimSpace(scope.MergeBase),
		Findings:          compactStrings(scope.Findings),
		OutsidePRFindings: compactStrings(scope.OutsidePRFindings),
		ChangedFiles:      compactStrings(scope.ChangedFiles),
	}
}

// repairRetryIdenticalEvent records that the repair loop STOPPED EARLY because a
// re-ask returned byte-identical output (#1507). The distinct kind is the point:
// "a retry that cannot differ is not a retry", and an operator reading the
// record must be able to tell an exhausted budget from a budget deliberately
// left unspent.
const repairRetryIdenticalEvent = "repair_retry_identical"

// resultRepairedEvent records that the ACCEPTED envelope was closed by the
// engine rather than terminated by the agent (#1507). It fires once, on the
// attempt whose parse was accepted, and never for a clean parse.
const resultRepairedEvent = "result_repaired"

// recordResultRepair stamps the accepted parse's repair marker onto the engine's
// envelope record and, when a repair was needed, records it as an event.
//
// A CLEAN parse CLEARS any marker a previous attempt set - that is the ranking
// the marker exists for, applied where the engine chooses which parse to accept.
// The clearing is silent by design: the event stream already carries the earlier
// attempt's marker event, so the surviving record is "an attempt was repaired,
// and the accepted one was not".
func (m *Mailbox) recordResultRepair(ctx context.Context, jobID string, payload *JobPayload, repair string) error {
	if payload == nil {
		return nil
	}
	repair = strings.TrimSpace(repair)
	if repair == "" {
		payload.ResultRepair = ""
		return nil
	}
	payload.ResultRepair = repair
	return m.addEvent(ctx, jobID, resultRepairedEvent, fmt.Sprintf("accepted envelope repaired by %s: the agent's output was JSON closers short and the engine appended exactly the missing closers; the stored result is a repaired parse, not a clean one", repair))
}

// EphemeralSpec is the inline worker spec an Orchestra delegation child carried
// (#2588 removed the engine that wrote it). Only Runtime and Model are read, to
// name what a historical job ran on.
type EphemeralSpec struct {
	Runtime string `json:"runtime"`
	Model   string `json:"model,omitempty"`
}

// The ExecProviderIntent values (#3095).
const (
	ExecProviderIntentNamed = "named"
	ExecProviderIntentOpen  = "open"
)
