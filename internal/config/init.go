package config

import (
	"errors"
	"fmt"
	"os"
)

func Initialize(paths Paths) error {
	for _, dir := range []string{paths.Home, paths.Logs, paths.Workspaces, paths.Evals, paths.ArtifactBlobs} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod %s: %w", dir, err)
		}
	}

	if _, err := os.Stat(paths.ConfigFile); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat config file: %w", err)
	}
	afterConfigAbsent()
	// #2510: two commands starting on a fresh home must not let the slower
	// one truncate what the faster one already initialised and edited. The
	// absence check and the creation happen under the config edit lock, and
	// the file is created exclusively, never truncated.
	release, err := lockConfigEdits(paths)
	if err != nil {
		return err
	}
	defer release()
	file, err := os.OpenFile(paths.ConfigFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create config file: %w", err)
	}
	_, writeErr := file.WriteString(DefaultConfig(paths))
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if closeErr := file.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(paths.ConfigFile)
		return fmt.Errorf("write config file: %w", writeErr)
	}
	return nil
}

func DefaultConfig(paths Paths) string {
	return fmt.Sprintf(`# Gitmoot local configuration.

[paths]
database = %q
logs = %q
workspaces = %q
evals = %q
artifact_blobs = %q

# [workflow] controls job-level workflow defaults. result_checks is
# off | warn | block and defaults to warn when omitted. stale_task_ttl is the
# conservative updated_at age after which abandoned implementing tasks are
# branch-cleaned and blocked/awaiting_human_merge tasks are evidence-disposed
# to a terminal state; it defaults to 168h and "0" disables those reconcilers.
# delegation_worktree_ttl defaults to 72h and bounds terminal-job worktree
# retention; terminal owners cannot resume, so this safe cleanup is default-on.
# Set it to "0" to disable the TTL reclaim pass.
# planned_ttl is a separate destructive retirement policy for never-started
# plans. It is OPT-IN and disabled by default because dismissal can discard human
# planning context that a later goal-file import cannot reconstruct.
# require_workflow is true by default. In the default auto mode, fresh unlabeled
# agent dispatches are filed under adhoc/<agent>-<yyyy-mm-dd> and never
# rejected. Set require_workflow = false to opt out. To reject unlabeled
# dispatches, explicitly set require_workflow and set require_workflow_mode =
# "strict"; a mode-only override remains inert for pre-#1053 compatibility.
# Both can be overridden in a flat [repos."owner/repo"] section.
# [workflow]
# result_checks = "warn"
# stale_task_ttl = "168h"
# auto_settle_after = "24h" # default 24h; 0 disables workflow auto-settle
# delegation_worktree_ttl = "72h"
# planned_ttl = "720h" # opt-in; unset/empty/0/invalid disables
# require_workflow = false # opt out (default is true)
# require_workflow_mode = "auto" # auto | strict

# [cache] gives isolated-worktree jobs (read-only
# review seats are Landlock-sandboxed) a shared, host-level tool-cache
# directory instead of each job re-materializing its own uv/go/npm/pip caches
# inside its worktree. Enabled by default; the shared dir is created on first
# use and is never swept by worktree teardown.
# [cache]
# enabled = true
# dir = "/root/.gitmoot/cache/tools" # default: "<home>/cache/tools"

# [disk_guard] prevents normal agent dispatch when the filesystem holding the
# Gitmoot home/worktrees is below either configured free-space floor. It is
# enabled by default. When both floors are non-zero, both must pass (the more
# conservative floor wins). Set enabled=false only for an explicit opt-out.
# [disk_guard]
# enabled = true
# min_free_bytes = 2147483648 # 2 GiB
# min_free_percent = 5
# remote_reviews = false # true: warning-band reviews use E2B within its cost cap
#                        # the hard floor still blocks remote controller writes
# remote_reviews_below_bytes = 0 # >0 (needs remote_reviews, above min_free_bytes):
#                                 # below this, REVIEWS require E2B; no local fallback
#                                 # ordinary jobs remain eligible above the hard floor

# [daemon] is the OPTIONAL warm-reloadable runtime config (issue #577). CLI flags to
# "daemon start" / "daemon run" remain the initial value; a key here is applied only
# where the matching flag was NOT passed (flag = override). Its real purpose is WARM
# RELOAD: run "gitmoot daemon reload" (sends SIGHUP to the daemon's own PID only) and it
# RE-READS this section (under systemd: "systemctl reload" with ExecReload=/bin/kill -HUP
# $MAINPID, or "systemctl kill -s HUP --kill-whom=main"; plain "systemctl kill -s HUP"
# signals every process in the cgroup and kills running agent runtimes with exit 129)
# and applies poll/workers/scheduler/idle cadence to the live supervisor WITHOUT a restart — a
# restart tears down in-flight supervision and re-inherits the launching shell's env,
# dropping runtime auth (#559). With no [daemon] section behavior is byte-identical.
# poll is a Go duration; workers is the worker-pool size (applied live — the pool is
# re-dispatched each tick); scheduler is barrier|pool. "parallel = N" is sugar for
# workers=N + scheduler=pool and conflicts with an explicit workers/scheduler here.
# [daemon]
# poll = "30s"
# workers = 1
# scheduler = "barrier"
# idle_grace_ticks = 3       # consecutive all-304 polls before decay starts
# idle_max_multiplier = 4   # 1 disables idle cadence decay
# job_timeout_default = "4h" # kill deadline when payload and agent type omit one
# job_timeout_max = "8h"     # hard ceiling; larger payload requests are clamped
# quiet_kill_after = "45m"   # liveness transcript-silence threshold; floor 5m

# [credentials] is OFF by default. When env_curation=true, only a pinned base
# environment plus runtime-specific auth/state variables reaches runtime-agent
# subprocesses. env_passthrough accepts exact names or one trailing-* glob.
# github=deny omits ambient GH_*/GITHUB_* values and gives gh a fresh empty config;
# github=inherit explicitly restores ambient GitHub environment inheritance.
# model_gateway is an opt-in daemon-owned loopback gateway for Claude credentials;
# its allowlist contains exact upstream hostnames and defaults to Anthropic only.
# [credentials]
# env_curation = false
# env_passthrough = [] # e.g. ["GOCACHE", "NPM_*"]
# github = "deny"
# model_gateway = false
# model_gateway_key = "" # name a PROXIED keychain key supplying the upstream and credential
#                       # (see: gitmoot key configure); empty uses Anthropic via runtime-auth.env
# model_gateway_allow_loopback_upstream = false # allow a plaintext http:// upstream ONLY when its
#                       # host is loopback, for a local broker such as omp auth-gateway
# model_gateway_allow_hosts = ["api.anthropic.com"]
# keychain_path = "" # default: <base-home>/.config/gitmoot/keychain.env

# [remote_exec] selects the execution backend — WHERE a job's runtime
# subprocess executes (#1535 contract, #1536). "local" is the default and a
# byte-for-byte passthrough to the existing runner composition (subprocess
# GroupRunner innermost; credential-gateway and Landlock seat wrappers
# unchanged). "remote" runs shell implementation jobs in an E2B sandbox; all
# unsupported routes fail loudly instead of falling back to the host. With no
# [remote_exec] section behavior is byte-identical. Any other value FAILS THE
# JOB LOUDLY at dispatch naming the value and the allowed set. A job payload's
# exec_backend field overrides this per job. This is NOT the Landlock local
# confinement surface (internal/sandbox, the "sandbox" CLI, agent path
# grants), which is unrelated.
# [remote_exec]
# backend = "local"
# local_uid = 1000 # optional; configure together with non-root local_gid
# local_gid = 1000 # use a dedicated group when unrelated local users must be excluded
# local_root = "/var/tmp/gitmoot-local" # absolute; parents must be traversable by local_uid
# e2b_api_key_file = "/run/secrets/e2b-api-key" # required for remote; owner-only regular file or symlink to one
# e2b_template = "gitmoot-shell" # required for remote
# e2b_omp_template = "gitmoot-omp" # required for remote OMP; build with >= 2 GiB RAM
# e2b_base_url = "https://api.e2b.app" # optional control-plane override
# e2b_domain = "e2b.app" # optional sandbox-domain override
# credential_gateway_listen = "0.0.0.0:8443" # pair: daemon bind address
# credential_gateway_url = "https://broker.example.com:8443" # pair: sandbox-reachable origin

# [transcripts] is ON by default. Raw unredacted runtime output
# is retained in 0600 per-job append logs for deterministic trajectory export.
# Each log is bounded to 32 MiB: its first 24 MiB, then the latest output in
# two rotating 4 MiB tail files (<log>.tail.0/.tail.1). A line is cut to
# 256 KiB (a JSON event stays valid JSON: long strings and arrays are shortened),
# and omp's streaming message_update and tool_execution_update events are not retained.
# retain and max_total_bytes bound home-scoped garbage collection.
# [transcripts]
# enabled = true
# retain = "168h"
# max_total_bytes = 2147483648

[orchestrate]
# Emit one synthetic blocked event per continuously blocked task or Herdr org
# role after this Go duration. 0s keeps both evaluators disabled.
blocked_role_wake_after = "0s"
# Flag an org role in chart/status after this many consecutive stalled wakes.
# 0 keeps flagging disabled while the best-effort counter remains available.
max_consecutive_missed_wakes = 0

# Release boards are off by default. See references/BOARDS.md
# for opt-in, local identity pins, preservation holds and rollback.
# [boards."example/widget"]
# mode = "off"

# [pr_stalled] is an OPT-IN daemon sweep (#2677) that flags open pull requests
# stuck between steps and alerts each one's seat (blocked event rules), at most
# three times per (PR, head, state), plus one daily digest to the seat's parent.
# It costs one GraphQL query (about 2 points) per repo per interval.
# "gitmoot pr stalled" evaluates on demand either way.
# [pr_stalled]
# enabled = false
# interval = "30m"
# no_ci_after = "30m"
# ci_red_after = "6h"
# awaiting_review_after = "1h"
# green_not_merged_after = "2h"
# draft_stale_after = "12h"
# repos = ["owner/*"]        # optional allow list
# skip_repos = ["owner/repo"] # optional deny list
# ci_red_skip_labels = ["ci:batch"] # labels whose PRs are never flagged ci_red
# merge_train_checks = ["owner/repo: all-checks"] # checks only the merge train turns green

# [workspaces] (#2678) gives coding seats a remote workspace: a provider sandbox
# bound to one seat and one issue or PR, driven with "gitmoot workspace exec".
# Off by default. Prices come from the provider's [remote_exec]
# cost_per_hour_usd; max_total_usd caps all workspace spend, ever. template is
# the sandbox template workspaces start from; unset, they use the provider's
# [remote_exec] e2b_template (the one remote jobs use). The idle close
# (default 4h) and the "local" provider are in the skill's
# references/WORKSPACES.md.
# [workspaces]
# enabled = false
# provider = "e2b"
# max_total_usd = 50
# max_workspace_usd = 10
# template = "gitmoot-omp-go126-2c4g-v1"
#
# [repos."owner/repo".workspace] (#2704) overrides template for one repository
# and lists require, shell commands "gitmoot workspace open" runs in the new
# workspace (bash -lc, 60s each, at most 16). The first that fails or times out
# fails the open with requirements_unmet and closes the workspace.
# [repos."owner/repo".workspace]
# template = "gitmoot-omp-go126-2c4g-v1"
# require = ["go version"]

# [hub] (#2710) is the API gitmoot clients on other machines call over
# Tailscale. Off by default. listen must be an address on the Tailscale network
# (100.64.0.0/10 or fd7a:115c:a1e0::/48); any other address is refused. Every
# request needs a client certificate from the hub's own authority, issued with
# "gitmoot hub machine add". advertise adds names (such as the MagicDNS name)
# to the server certificate. The daemon reads [hub] at start; a change needs a
# restart. See the skill's references/HUB.md.
# [hub]
# listen = "100.64.0.1:7711"
# advertise = ["host.tailnet.ts.net"]
# allow lists the endpoint groups remote machines may use: messages,
# notifications, org, tasks, reviews, campaigns. The default is messages and
# notifications.
# allow = ["messages", "notifications"]
# One machine can have its own list, which replaces the one above:
# [hub.machines.NAME]
# allow = ["messages", "notifications", "org", "reviews", "campaigns"]

# [admission] is an OPT-IN, off-by-default host-global concurrency budget the
# daemon applies BEFORE starting each agent session, on top of --workers/pool
# and the per-repo checkout / runtime-session locks (issue #365). With both caps
# 0 (the default, below) it is DISABLED and scheduling is byte-identical to a
# config with no [admission] section. Set max_concurrent_sessions to cap total
# in-flight sessions across all repos in the daemon process; set max_memory_gb to
# cap the summed RAM estimate of in-flight sessions (a job is admitted only if
# it fits BOTH). A job that does not fit is left queued and retried next tick —
# never failed. default_memory_gb is the operator-tunable RAM prior for a session
# job; a non-session runtime contributes 0. Note: the budget is enforced
# per daemon process (host-global for the normal single-daemon deployment).
# [admission]
# max_concurrent_sessions = 0
# max_memory_gb = 0
# default_memory_gb = 0.5

# [github] tunes the PROCESS-WIDE GitHub call budget + secondary-rate-limit backoff
# the daemon installs at startup (issue #683). GitHub's SECONDARY (abuse-detection)
# rate limit fires on burstiness/concurrency — NOT total volume — so a busy daemon +
# many concurrent agent gh calls can trip it (HTTP 403 "secondary rate limit") and
# freeze all GitHub ops even while the PRIMARY quota is fine. This limiter smooths
# bursts and, on a secondary hit, pauses all GitHub calls process-wide (respecting
# Retry-After, else exponential backoff) instead of retry-storming the abuse detector.
#
# SAFE DEFAULTS (no [github] section): max_concurrent = 0 (unlimited) and
# min_interval = 0 (no spacing) leave single-call latency and steady-state throughput
# byte-identical — the PROACTIVE smoothing is OPT-IN. secondary_backoff defaults TRUE:
# it is invisible on the happy path (it engages only after a gh call actually fails
# with a secondary/abuse limit) and is the protection the incident needed. To also
# smooth bursts proactively on a busy host, set a concurrency cap (e.g. 6) and/or a
# small min_interval (e.g. "250ms"). Durations accept a Go duration ("250ms", "2s")
# or a bare integer read as whole seconds. conditional_requests uses in-memory ETags
# for the four daemon polling reads (default true). calls_per_hour_warn is a
# daemon-local approximate sliding-hour warning threshold; 0 disables it.
# [github]
# max_concurrent = 0
# min_interval = "0s"
# secondary_backoff = true
# backoff_base = "60s"
# backoff_max = "5m"
# conditional_requests = true # ETag polling; in-memory cache is cold after restart
# calls_per_hour_warn = 0      # off; daemon-local approximate count when enabled

# [runtimes.<name>] is the OPTIONAL config-driven runtime metadata registry
# (issue #652). Gitmoot ships built-in metadata for each compiled runtime (omp,
# and shell for no-LLM tests) — capabilities, default model/effort, known models, and where
# token usage is read from — that reproduces today's behavior. A [runtimes.<name>]
# section OVERRIDES that recorded metadata for a BUILT-IN runtime WITHOUT a
# recompile: retarget the default model, record which models a runtime accepts, or
# adjust its advertised capabilities. Two fields are BEHAVIORAL: default_model is
# consulted at job DELIVERY (#652) as the model fallback when NEITHER the agent
# NOR the job pins a --model; default_effort follows the same precedence after
# job/agent --effort and is forwarded to the runtime. Every other field is
# inspection-only, surfaced by
# 'gitmoot runtime list' but changing nothing at runtime: models is advisory
# (Gitmoot never REJECTS a --model based on it), and capabilities gates nothing at
# dispatch (agent capabilities do). Adapter behavior (auth, sandbox, session resume,
# stream parsing) always stays in Go. With no [runtimes.*] section — and with
# default_model/default_effort unset (empty = none recorded, the built-in default)
# behavior is byte-identical: no model or effort is forced. NOTE: this section can only tweak a BUILT-IN
# runtime's metadata — it cannot add a new first-class runtime (that is a code
# change); an unknown runtime name here is an error. default_model/default_effort
# are surfaced by 'runtime list' AND used as delivery fallbacks; models is the
# advisory known-valid list; capabilities is a subset of review/implement/ask;
# usage_source is a human-readable descriptor.
# [runtimes.omp]
# default_model = "anthropic/claude-sonnet-4-5"
# default_effort = "high"
# models = ["anthropic/claude-sonnet-4-5", "openai/gpt-5.5"]
# capabilities = ["review", "implement", "ask"]

# [review] controls native PR review scheduling. Native fanout is disabled by
# default; request deliberate reviews with 'gitmoot agent review <agent>'.
# Set native_fanout_enabled = true to opt in globally. blocking_severity is the
# least severe changes-requested verdict that restarts the fix loop; P3 preserves
# the default where every valid changes-requested review blocks. P1 lets P2/P3
# findings remain posted while resolving the round as approved with notes.
# Repository overrides under [repos."owner/repo".review] win. Enabled fanout
# selects the runtime family of the first configured reviewer whose family resolves,
# then dispatches only reviewers in that family. high_risk_paths and the risk
# labels classify a review for remote routing and stay global. round_cap is the
# review round of a pull request (a review at a new head) from which a finding
# blocks only if it is P0, continues an earlier finding, or was introduced by the
# change since the previously reviewed head; other findings are filed as
# review-deferred follow-up issues. Default 4; 0 disables it. stop_round is the
# review round from which a finding blocks only if it is P0, or P1 and marked a
# regression against the base branch (regression_vs_base: true); every other
# open finding goes into one review-deferred follow-up issue. Default 6; 0
# disables it. checks_wait_max bounds how long a disk-guard- or checks-routed
# remote review stays queued for its head's checks to turn green (pending, red,
# or unreadable); past it the review fails. Default "60m"; must be positive.
# [review]
# native_fanout_enabled = false
# blocking_severity = "P3"
# round_cap = 4
# stop_round = 6
# checks_wait_max = "60m"
# remote_require_ci_green = false
# high_risk_paths = ["**/auth/**", "cmd/**"]
# risk_label_high = "risk:high"
# risk_label_routine = "risk:routine"
#
# findings_consumption declares whether a repository CONSUMES review findings or
# treats them as ADVISORY (#1969). Leaving it unset is NOT the same as declaring
# "consuming": both keep today's behaviour, where an unobserved prior finding
# holds the merge, but an unset repository reports as undeclared in
# 'gitmoot findings' so the absence of a decision is visible. Declaring
# "advisory" keeps recording and reporting findings while letting the merge
# proceed past them, and every such merge records a
# findings_ledger_advisory_merge task event naming what it went past, so
# advisory means stated rather than silent. Only an explicit "advisory" relaxes
# anything; an unreadable value fails closed to consuming.
# findings_consumption = "consuming"
#
# [repos."owner/repo".review]
# native_fanout_enabled = true
# blocking_severity = "P1"
# remote_require_ci_green = true
# findings_consumption = "advisory"
# carry_approval_across_base_merge = true keeps an approval on a head that
# only merged the base branch in, with the pull request's own patches
# unchanged (#2977), and posts gitmoot/review-level "approved (carried from
# <head>)" there. Set it only where pull requests land through a merge queue
# or merge train that runs required CI on the landing tree: nobody reviews the
# merged tree, and the native merge gate never merges a carried head.
# Repository-scoped, default false.
# execution = "none" makes every review of the repository a no-execution
# review: the reviewer reads code and the exact-head CI evidence and its seat
# cannot start any program (omp 18.10.4, 18.18.6 or 18.18.8, local backend,
# linux/amd64 only;
# anything else refuses). An invalid value refuses the repository's reviews.
# execution = "none"
# level sets the review level of every pull request of the repository
# (level1_no_review, level2_background or level3_required). It wins over the
# fixed paths (CI workflows, migrations, lockfiles) and JEV, and over earlier
# levels of the same pull request; it is refused for gitmoot/gitmoot, which
# always requires review before merge. An invalid value is ignored with a
# warning and the normal rules apply.
# level = "level2_background"

# [merge_gate] controls native task merges. Native auto-merge is enabled by
# default, but only when an approved review verdict matches the exact current
# head SHA and all SHA-scoped commit statuses and check-runs are green. A missing
# review or CI signal leaves the PR open and escalates the specific miss from the
# most-specific live role whose scope matches the repo to its nearest live
# ancestor. With no live scope match it addresses a live owner; a root match
# addresses itself. With no live upward recipient, the gate fails closed without
# journaling an addressed note. Archive filtering does not predict delivery; org
# validate reports missing wake routes and pane bindings. Set auto_merge = false
# globally or per repo as an explicit
# kill-switch; that deliberate operator choice leaves PRs open without escalation.
# All keys can be set globally and overridden per repo under
# [repos."owner/repo".merge_gate].
# [merge_gate]
# auto_merge = true
# Legacy compatibility fields below no longer permit an empty CI gate to merge.
# require_external_ci = false
# min_ci_wait = "60s"
# max_ci_wait = "10m"

# [org] optionally registers organization roles for scoped local dispatch. Any
# [org.roles.*] entry turns enforcement on. One parent-less role is the org
# owner; child scopes must be subsets of their parent's scope. scope accepts
# "*" (all repos), "owner/*", or exact "owner/name". enforce is "block"
# (default) or "warn". Scope is checked at dispatch; merge_rule is enforced for
# explicit /gitmoot merge commands and advisory elsewhere (owner | self | none).
# [org]
# enforce = "block"
# directive_ack_ttl = "10m"
# directive_done_ttl = "0s" # disabled; a per-directive override takes precedence
# directive_max_nudges = 3
# Peer notifications: working recipients batch for two minutes; idle recipients
# have no batching delay. The oldest queued item sets the deadline.
# notification_stale_after = "30m" # flag a notification still waiting to be
#                                  # delivered after this long on the dashboard,
#                                  # in doctor and in daemon status (never resends)
# held_wake_watcher = "coordinator" # role that also gets the one notice a
#                                  # sender gets when its message is held
#                                  # undelivered for 3 minutes, with the reason
# Routine messages to a coordinator (a role some role names as parent) wait up
# to this long and arrive together as one wake. Messages from the recipient's
# own parent chain, --urgent messages, @system notices and every non-message
# wake (directives, verdicts, escalations) never wait. Per role:
# [org.roles."x"] wake_coalesce_window = "0s" opts out, "15m" opts in. Must be
# shorter than notification_stale_after.
# wake_coalesce_window = "10m"
# [org.roles."owner"]
# scope = ["*"]
# merge_rule = "owner"
# model = "gpt-5.6-sol"  # optional: pin the runtime model honored at org recycle
# [org.roles."maintainer"]
# parent = "owner"
# scope = ["owner/*"]
# merge_rule = "self"
`, paths.Database, paths.Logs, paths.Workspaces, paths.Evals, paths.ArtifactBlobs)
}

// afterConfigAbsent runs after Initialize has seen no config file; tests use
// it to create the file in that window, as a second command would.
var afterConfigAbsent = func() {}
