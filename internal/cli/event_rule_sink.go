package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	// eventRuleWakeTimeout bounds a SINGLE notification: the pane process lookup
	// plus the add-on's admission reply. Each matching rule gets a FRESH context
	// with this budget (rules are processed sequentially), so a slow earlier wake
	// never consumes a later rule's budget.
	eventRuleWakeTimeout = 12 * time.Second
	// eventRuleProbeTimeout bounds the availability probe and each pane-label
	// resolution (a herdr `pane list`) so neither can hang the wake path.
	eventRuleProbeTimeout           = 5 * time.Second
	directiveCompletionOverdueCause = "directive_completion_overdue"
	directiveTerminalCause          = "directive_terminal"
	eventRuleKindReviewVerdict      = "review-verdict"
)

type eventWakeClient interface {
	Available(context.Context) bool
	AgentNotify(context.Context, cockpit.NotificationTarget, cockpit.Notification) (bool, bool, error)
	ResolveNotificationTarget(context.Context, string) (cockpit.NotificationTarget, bool)
}

// eventRuleSink persists inbox mail and wake obligations before Emit returns.
// Only the daemon drains notification transport; short-lived producers never
// retain background work against their closing store.
type eventRuleSink struct {
	store *db.Store
	home  string
	wake  eventWakeClient

	// released prevents cached sinks from using a closed producer store.
	released atomic.Bool
}

// wakeTargetUnresolvedKind records that a review verdict's owner could not be
// resolved because the lookup failed (#2367); distinct from wake_target_unowned.
const wakeTargetUnresolvedKind = "wake_target_unresolved"

// storeReleased prevents a cached sink from using a closed producer store.
func (s *eventRuleSink) storeReleased() bool {
	return s != nil && s.released.Load()
}

func (s *eventRuleSink) Emit(ctx context.Context, event events.Event) {
	if s == nil {
		return
	}
	event = s.addressBlockedEvent(ctx, event)
	event = s.addressUnownedVerdictEvent(ctx, event)
	event = s.addressMissingCheckoutEvent(ctx, event)
	if s.store == nil {
		return
	}
	// Unclassified events do not create inbox notifications.
	kinds := classifyEventRuleKinds(event)
	if len(kinds) == 0 {
		return
	}
	rules, err := s.store.ListEventRules(ctx)
	if err != nil {
		slog.Warn("org event rules list failed", "job_id", event.JobID, "error", err)
		return
	}
	targetRoles := eventNotificationRoles(rules, kinds, event)
	if len(targetRoles) == 0 {
		return
	}
	if containsEventRuleKind(kinds, db.WakeOutboxKindDirective) {
		// TTL wakes refer to the existing directive ID, never to a new notice.
		err = s.store.InsertWakeOutbox(ctx, db.WakeOutboxSourceWorkflowNote,
			strings.TrimSpace(event.JobID), db.WakeOutboxKindDirective, targetRoles)
	} else {
		err = s.persistMessageEvent(ctx, event, targetRoles)
	}
	if err != nil {
		slog.Warn("durable inbox notification insert failed", "job_id", event.JobID, "error", err)
	}
}

func eventNotificationRoles(rules []db.EventRule, kinds []string, event events.Event) []string {
	var roles []string
	seen := make(map[string]bool)
	add := func(role string) {
		role = strings.ToLower(strings.TrimSpace(role))
		if role != "" && !seen[role] {
			seen[role] = true
			roles = append(roles, role)
		}
	}
	add(event.WakeTargetRole)
	for _, role := range event.WakeTargetRoles {
		add(role)
	}
	for _, rule := range rules {
		if !rule.Enabled || !containsEventRuleKind(kinds, rule.OnKind) || !eventRuleMatches(rule.MatchFilter, event) || !eventRuleMatchesAddressee(rule, event) {
			continue
		}
		add(rule.WakeRole)
	}
	return roles
}

// emitWakeOutbox evaluates one already-claimed durable wake synchronously. The
// daemon tick is the delivery owner after the short-lived producer exits, so it
// must not return while an untracked goroutine still owns the attempted row.
// Producer emissions persist their obligations synchronously through Emit.
func (s *eventRuleSink) emitWakeOutbox(ctx context.Context, event events.Event, rules []db.EventRule) error {
	if s == nil {
		return fmt.Errorf("event-rule sink is nil")
	}
	if s.store == nil || s.wake == nil {
		return fmt.Errorf("event-rule sink is not configured for durable delivery")
	}
	return s.evaluateSafely(context.WithoutCancel(ctx), event, rules)
}

func (s *eventRuleSink) evaluateSafely(ctx context.Context, event events.Event, rules []db.EventRule) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Warn("org event wake panicked", "job_id", event.JobID, "error", recovered)
			panicErr := fmt.Errorf("event-rule wake panicked: %v", recovered)
			err = errors.Join(panicErr, s.finishWakeOutbox(ctx, event, db.WakeOutboxStateDeliveryUnknown, panicErr.Error()))
		}
	}()
	if rules == nil {
		return s.evaluate(ctx, event)
	}
	return s.evaluateRules(ctx, event, rules)
}

func (s *eventRuleSink) evaluate(ctx context.Context, event events.Event) error {
	rules, err := s.store.ListEventRules(ctx)
	if err != nil {
		slog.Warn("org event rules list failed", "job_id", event.JobID, "error", err)
		return s.completeWakeOutbox(ctx, event, db.WakeOutboxStateFailed, err.Error(), err)
	}
	return s.evaluateRules(ctx, event, rules)
}

func (s *eventRuleSink) evaluateRules(ctx context.Context, event events.Event, rules []db.EventRule) error {
	kinds := classifyEventRuleKinds(event)
	if len(kinds) == 0 && event.WakeKind != "" && event.WakeKind != db.WakeOutboxKindEvent {
		// A stored wake names its own kind, which picked these rules. Its cause
		// may be one the classifier does not list, such as a stranded task.
		kinds = wakeRuleKinds(event)
	}
	if len(kinds) == 0 {
		return s.completeWakeOutbox(ctx, event, db.WakeOutboxStateFailed, "event was not classifiable", errors.New("event was not classifiable"))
	}
	if !hasEnabledEventRule(rules) {
		return s.completeWakeOutbox(ctx, event, db.WakeOutboxStateFailed, "no enabled event rule", errors.New("no enabled event rule"))
	}
	// Any matching rule needs herdr; probe once under its own bounded context.
	probeCtx, probeCancel := context.WithTimeout(ctx, eventRuleProbeTimeout)
	available := s.wake.Available(probeCtx)
	probeCancel()
	if !available {
		return s.completeWakeOutbox(ctx, event, db.WakeOutboxStateFailed, "herdr unavailable", errors.New("herdr unavailable"))
	}
	// Load the org registry ONCE per event, not once per matching rule.
	cfg, ok := s.loadOrgConfig()
	if !ok {
		return s.completeWakeOutbox(ctx, event, db.WakeOutboxStateFailed, "organization registry unavailable", errors.New("organization registry unavailable"))
	}
	isAddressedNoteWake := event.Type == events.EventOrgReply || event.Type == events.EventOrgDirective || event.Type == events.EventOrgFact
	// Addressed note events are coalesced across their matching routes. Verdict
	// events only coalesce review-verdict routes; a job-terminal route remains a
	// separate operator-requested notification with its own prompt.
	replyHandled := false
	addressedWakeHandled := map[string]bool{}
	for _, rule := range rules {
		// #1942 review P2: rules are processed SERIALLY, each spending its own
		// probe/prompt budget, so a command that has stopped waiting can release the
		// store while later rules are still to come. Stop before touching it rather
		// than discovering it closed inside a counter write.
		if s.storeReleased() {
			slog.Warn("org event wake abandoned", "job_id", event.JobID, "reason", "store released before this rule was evaluated")
			return nil
		}
		if !rule.Enabled || !containsEventRuleKind(kinds, rule.OnKind) || !eventRuleMatches(rule.MatchFilter, event) || !eventRuleMatchesAddressee(rule, event) {
			continue
		}
		observer := rule.Scope == db.EventRuleScopeObserver
		deduplicateAddressedWake := isAddressedNoteWake ||
			strings.EqualFold(strings.TrimSpace(rule.OnKind), eventRuleKindReviewVerdict)
		// Addressed note rules and duplicate review-verdict rules notify a role
		// once. Other kinds matching the same verdict event and observer rules
		// remain independent copies.
		wakeRole := strings.ToLower(strings.TrimSpace(rule.WakeRole))
		if deduplicateAddressedWake && !observer && addressedWakeHandled[wakeRole] {
			continue
		}
		pane, ok := s.resolveRolePane(ctx, cfg, rule.WakeRole)
		if !ok {
			if err := recordUnresolvedRoleWake(ctx, s.store, rule.WakeRole); err != nil {
				slog.Warn("org event unresolved wake counter failed", "rule_id", rule.ID, "role", rule.WakeRole, "job_id", event.JobID, "error", err)
			}
			slog.Warn("org event wake skipped", "rule_id", rule.ID, "role", rule.WakeRole, "job_id", event.JobID, "reason", "role pane binding unresolved")
			if err := s.retryOrFailWakeOutbox(
				ctx, event, rule.WakeRole, db.WakeOutboxStateStalled, "role pane binding unresolved", 1,
			); err != nil {
				return err
			}
			// A missing pane is a completed (undelivered) attempt, not an
			// unmatched route. Do not try to finish the same outbox row again
			// through the addressed-wake fallback below.
			if isAddressedNoteWake {
				replyHandled = true
				addressedWakeHandled[wakeRole] = true
			}
			continue
		}
		// Coalesced addressed wakes give each target role one attempt per event.
		// Observer rules are independent copies and do not consume that attempt.
		if isAddressedNoteWake {
			replyHandled = true
		}
		if deduplicateAddressedWake && !observer {
			addressedWakeHandled[wakeRole] = true
		}
		notice := eventRuleNotification(rule, event)
		if event.Cause == "handoff_followup" {
			// A claim may have raced a response or a new turn. Re-read
			// membership and activity without the drain's snapshot cache.
			status, err := messageRecipientReadiness(s.home)(withOrgSnapshotMemo(ctx, nil), wakeRole)
			if err != nil || status.reason != "" || status.state != org.StateIdle || status.hostBusy || pane.Hibernated {
				return s.store.DeferAttemptedWakeOutbox(ctx, event.WakeOutboxIDs, "waiting for idle handoff recipient", time.Now().UTC())
			}
			current, err := s.store.CheckHandoffBatch(ctx, event.WakeOutboxIDs, wakeRole)
			if err != nil || !current {
				return err
			}
			notice.IdleOnly = true
		}
		// Give each runtime admission its own bounded transport budget. This
		// never waits for a busy turn to settle or types into the composer.
		callCtx, cancel := context.WithTimeout(ctx, eventRuleWakeTimeout)
		delivered, uncertain, err := s.wake.AgentNotify(callCtx, pane, notice)
		cancel()
		var deferred *cockpit.NotificationDeferred
		if !delivered && !uncertain && errors.As(err, &deferred) {
			if s.store != nil && len(event.WakeOutboxIDs) > 0 {
				if err := s.store.DeferAttemptedWakeOutbox(context.WithoutCancel(ctx), event.WakeOutboxIDs, deferred.Error(), time.Now().UTC()); err != nil {
					return fmt.Errorf("retain deferred notification: %w", err)
				}
			}
			continue
		}
		switch {
		case delivered:
			// Bound the best-effort counter write like every other op on this path,
			// so a SQLite-busy stall (shared-DB write contention) is cut at the probe
			// timeout instead of blocking the next rule's wake for the 15s busy-timeout.
			counterCtx, ccancel := context.WithTimeout(ctx, eventRuleProbeTimeout)
			if resetErr := s.store.ResetRoleMissedWake(counterCtx, rule.WakeRole); resetErr != nil {
				slog.Warn("org event wake counter reset failed", "rule_id", rule.ID, "role", rule.WakeRole, "job_id", event.JobID, "error", resetErr)
			}
			ccancel()
			slog.Info("org event wake delivered", "rule_id", rule.ID, "role", rule.WakeRole, "job_id", event.JobID, "delivered", true)
			s.recordDirectiveDeliveryReceipt(ctx, event)
			if err := s.finishWakeOutbox(ctx, event, db.WakeOutboxStateDelivered, ""); err != nil {
				return err
			}
		case uncertain:
			detail := "runtime notification admission is unconfirmed; inspect recipient before any retry"
			if err != nil {
				detail = err.Error()
			}
			slog.Warn("org event wake delivery unknown", "rule_id", rule.ID, "role", rule.WakeRole, "job_id", event.JobID, "detail", detail)
			if err := s.finishWakeOutbox(ctx, event, db.WakeOutboxStateDeliveryUnknown, detail); err != nil {
				return err
			}
		case err != nil:
			// A Herdr outage is infrastructure failure, not a role ignoring a wake;
			// it must not falsely increment every role's missed-wake counter.
			slog.Warn("org event wake failed", "rule_id", rule.ID, "role", rule.WakeRole, "job_id", event.JobID, "error", err)
			return s.completeRecipientWakeOutbox(ctx, event, db.WakeOutboxStateFailed, err.Error(), err)
		default:
			// An odd non-delivery is not proof that the role ignored a delivered
			// prompt, so leave the counter unchanged just as for infrastructure errors.
			slog.Info("org event wake not delivered", "rule_id", rule.ID, "role", rule.WakeRole, "job_id", event.JobID, "delivered", false)
			return s.completeRecipientWakeOutbox(ctx, event, db.WakeOutboxStateDeliveryUnknown, "agent prompt submission unconfirmed", errors.New("agent prompt submission unconfirmed"))
		}
	}
	if isAddressedNoteWake && !replyHandled {
		return s.completeRecipientWakeOutbox(ctx, event, db.WakeOutboxStateFailed, "no matching addressed rule or role binding", errors.New("no matching addressed rule or role binding"))
	}
	return nil
}

// eventRuleMatchesAddressee is the single scope gate shared by durable enqueue
// and live evaluation. Addressed rules require positive target evidence;
// observer rules deliberately retain fleet-wide oversight for address-less and
// directed events alike. Multi-address events match any listed role.
func eventRuleMatchesAddressee(rule db.EventRule, event events.Event) bool {
	if rule.Scope == db.EventRuleScopeObserver {
		return true
	}
	role := strings.TrimSpace(rule.WakeRole)
	if role == "" {
		return false
	}
	if target := strings.TrimSpace(event.WakeTargetRole); target != "" && strings.EqualFold(role, target) {
		return true
	}
	for _, target := range event.WakeTargetRoles {
		if target = strings.TrimSpace(target); target != "" && strings.EqualFold(role, target) {
			return true
		}
	}
	return false
}

// repoNoticeRecipient is only for unnamed notices. Never fold this preference
// into ownership: dismissal and merge escalation use the same owner resolver.
func repoNoticeRecipient(cfg config.OrgConfig, repo string, resolution repoOwnerResolution) string {
	if resolution.Owner != "" || len(resolution.Tied) < 2 {
		return resolution.Owner
	}
	if role := cfg.NotificationRecipient(repo); role != "" && slices.Contains(resolution.Tied, role) {
		return role
	}
	return ""
}

// prStallNoticeRecipient is a delivery choice, never the owner used for
// digests or permissions. A tie keeps the ordinary tied-claimant policy.
func prStallNoticeRecipient(roster orgRoster, cfg config.OrgConfig, repo string, resolution repoOwnerResolution) string {
	name := cfg.PRStallRecipient(repo)
	if name == "" || resolution.Owner == "" {
		return ""
	}
	role, ok := cfg.Role(name)
	if !ok || humanOwnerRole(role) || !slices.Contains(role.Scope, strings.ToLower(strings.TrimSpace(repo))) || !orgRosterHasMember(roster, name) {
		return ""
	}
	return name
}

// addressBlockedEvent enriches every blocked event at the event-sink source
// boundary before durable routing. Persisted job attribution
// remains strongest only while that role belongs to the current live roster;
// otherwise a job's event falls back to the repository's most specific owner.
// A blocked-since digest names tasks, not a job; its producer addresses it to
// the tasks' own attributed role (#2668), which is treated as persisted
// attribution. A stalled-PR alert (#2677) carries its pull request's
// attributed role the same way. For those two, a recorded role that is gone
// falls back to the repository's coordinator (the shallowest live role
// scoping it, #2685) through resolveAttributedOrgOwner.
func (s *eventRuleSink) addressBlockedEvent(ctx context.Context, event events.Event) events.Event {
	if event.Type != events.EventJobBlocked {
		return event
	}
	targetRole := workflow.NormalizeActingOrgRole(event.WakeTargetRole)
	persistedRole := ""
	verifiedSource := true
	if event.Cause == "blocked_since" || event.Cause == prStallCause {
		persistedRole = targetRole
	} else if s.store != nil && strings.TrimSpace(event.JobID) != "" {
		// Poll-driven merge guards carry a task ID when there is no driving
		// job. Only that producer can use a missing row as a jobless alert.
		job, err := s.store.GetJob(ctx, event.JobID)
		verifiedSource = event.Cause == "merge_guard" && errors.Is(err, sql.ErrNoRows)
		if err == nil {
			if payload, err := daemonJobPayload(job); err == nil {
				persistedRole = workflow.NormalizeActingOrgRole(payload.ActingOrgRole)
				verifiedSource = strings.EqualFold(payload.Repo, event.Repo)
			}
		}
	}
	// A pre-addressed blocked event that did not copy persisted attribution is
	// explicit routing from another producer and remains authoritative.
	if targetRole != "" && (persistedRole == "" || !strings.EqualFold(targetRole, persistedRole)) {
		return event
	}
	cfg, cfgOK := s.loadOrgConfig()
	var roster orgRoster
	if cfgOK {
		roster = loadOrgRoster(ctx, s.store, cfg)
	}
	targetRole = ""
	if cfgOK {
		attributed := persistedRole
		if event.Cause != "blocked_since" && event.Cause != prStallCause && !orgRosterHasMember(roster, attributed) {
			// A blocked job whose acting role is gone keeps the repo-owner
			// fallback; the coordinator rule is for the PR and task alerts.
			attributed = ""
		}
		resolution := resolveAttributedOrgOwner(roster, cfg, attributed, event.Repo)
		targetRole = resolution.Owner
		if verifiedSource && persistedRole == "" && len(event.WakeTargetRoles) == 0 {
			if event.Cause == prStallCause {
				targetRole = prStallNoticeRecipient(roster, cfg, event.Repo, resolution.repoOwnerResolution)
			}
			if targetRole == "" {
				targetRole = repoNoticeRecipient(cfg, event.Repo, resolution.repoOwnerResolution)
			}
		}
		if targetRole == "" {
			s.recordUnownedBlockedEvent(ctx, event, resolution.repoOwnerResolution)
		}
	}
	event.WakeTargetRole = targetRole
	return event
}

// addressMissingCheckoutEvent gives the alert about a vanished checkout to the
// repository's org owner. It belongs to no job, so nobody else could be meant.
func (s *eventRuleSink) addressMissingCheckoutEvent(ctx context.Context, event events.Event) events.Event {
	if event.Cause != repoCheckoutMissingCause || s.store == nil || event.WakeTargetRole != "" || len(event.WakeTargetRoles) > 0 {
		return event
	}
	if cfg, ok := s.loadOrgConfig(); ok {
		resolution := resolveRepoOrgOwner(loadOrgRoster(ctx, s.store, cfg), cfg, event.Repo)
		event.WakeTargetRole = repoNoticeRecipient(cfg, event.Repo, resolution)
	}
	return event
}

// addressUnownedVerdictEvent gives a review verdict that has no addressee to the
// repo's single org owner. The engine addresses a verdict to the requesting
// role, the PR owner, or the lead agent; a review dispatched from an
// unregistered seat without --org-role on a PR with no implement job has none
// of those, so its changes_requested verdict reached nobody (#2363). The repo
// owner is the seat accountable for that work. A tied or absent owner is not
// guessed, matching blocked routing. This never sets a lead or a fix target.
//
// An empty target is not enough evidence on its own: the engine also empties
// it when the real requester or owner already holds a durable review
// subscription. So the job's own attribution is re-read, and the fallback runs
// only when the job has no requester, no lead, and no resolvable PR owner.
func (s *eventRuleSink) addressUnownedVerdictEvent(ctx context.Context, event events.Event) events.Event {
	if event.Cause != events.EventCauseReviewVerdict || s.store == nil ||
		strings.TrimSpace(event.WakeTargetRole) != "" || len(event.WakeTargetRoles) > 0 {
		return event
	}
	job, err := s.store.GetJob(ctx, event.JobID)
	if err != nil {
		return event
	}
	payload, err := daemonJobPayload(job)
	if err != nil || workflow.NormalizeActingOrgRole(payload.ActingOrgRole) != "" ||
		workflow.NormalizeActingOrgRole(payload.LeadAgent) != "" {
		return event
	}
	prOwner, err := s.store.ResolvePullRequestOwner(ctx, payload.Repo, payload.PullRequest, payload.TaskID)
	if err != nil {
		// Not guessed and not silent (#2367): a transient lookup failure leaves
		// the verdict unaddressed, so the job says so. It has its OWN kind:
		// sharing wake_target_unowned would let this first, transient record
		// suppress (once-per-job dedup) a later genuine unowned notice.
		if recordErr := s.store.AddJobEventIfAbsent(ctx, db.JobEvent{JobID: job.ID, Kind: wakeTargetUnresolvedKind,
			Message: fmt.Sprintf("review verdict not addressed: resolving the pull request owner failed: %v", err)}); recordErr != nil {
			slog.Warn("unaddressed verdict record failed", "job_id", job.ID, "error", recordErr)
		}
		return event
	}
	if workflow.NormalizeActingOrgRole(prOwner) != "" {
		return event
	}
	cfg, ok := s.loadOrgConfig()
	if !ok {
		return event
	}
	resolution := resolveRepoOrgOwner(loadOrgRoster(ctx, s.store, cfg), cfg, event.Repo)
	recipient := resolution.Owner
	if strings.EqualFold(payload.Repo, event.Repo) {
		recipient = repoNoticeRecipient(cfg, event.Repo, resolution)
	}
	if recipient == "" {
		return event
	}
	event.WakeTargetRole = recipient
	event.WakeTargetRoles = []string{recipient}
	return event
}

// blockedEventUnownedKind marks a blocked job whose wake had no single owner to
// address. It is recorded once per job so repeated blocked-since reminders do
// not grow the job's history, and it is how an unowned or ambiguously owned
// repo becomes visible instead of being silently routed to a guessed seat
// (#2363). Recording it never assigns ownership.
const blockedEventUnownedKind = "wake_target_unowned"

func (s *eventRuleSink) recordUnownedBlockedEvent(ctx context.Context, event events.Event, resolution repoOwnerResolution) {
	jobID := strings.TrimSpace(event.JobID)
	if s.store == nil || jobID == "" {
		return
	}
	if _, err := s.store.GetJob(ctx, jobID); err != nil {
		// Task-scoped alerts have no job history to annotate.
		return
	}
	repo := strings.TrimSpace(event.Repo)
	message := fmt.Sprintf("no org role scopes %s; blocked notice reached observers only. Add the repo to its owning seat's scope.", repo)
	if len(resolution.Tied) > 1 {
		message = fmt.Sprintf("no single org owner for %s: roles %s tie on scope and chart depth; blocked notice reached observers only. Check [org.notification_recipients] for this repo.",
			repo, strings.Join(resolution.Tied, ", "))
	}
	if err := s.store.AddJobEventIfAbsent(ctx, db.JobEvent{JobID: jobID, Kind: blockedEventUnownedKind, Message: message}); err != nil {
		slog.Warn("unowned blocked event record failed", "job_id", jobID, "repo", repo, "error", err)
	}
}

func recordUnresolvedRoleWake(ctx context.Context, store *db.Store, role string) error {
	if store == nil {
		return nil
	}
	counterCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventRuleProbeTimeout)
	defer cancel()
	return store.IncrementRoleMissedWake(counterCtx, role, time.Now().UTC())
}

func (s *eventRuleSink) completeWakeOutbox(ctx context.Context, event events.Event, state, detail string, cause error) error {
	finishErr := s.finishWakeOutbox(ctx, event, state, detail)
	if len(event.WakeOutboxIDs) == 0 {
		return finishErr
	}
	return errors.Join(cause, finishErr)
}

// completeRecipientWakeOutbox is completeWakeOutbox for a failure specific to
// the event's own recipient (its pane's transport, its unconfirmed prompt, its
// missing rule or binding). When the outcome write succeeds, the cause comes
// back as wakeOutcomeRecordedError. Sink-wide failures (rules unreadable,
// herdr or the org registry unavailable) use completeWakeOutbox and never
// carry the marker.
func (s *eventRuleSink) completeRecipientWakeOutbox(ctx context.Context, event events.Event, state, detail string, cause error) error {
	finishErr := s.finishWakeOutbox(ctx, event, state, detail)
	if len(event.WakeOutboxIDs) == 0 {
		return finishErr
	}
	if finishErr == nil && cause != nil {
		return wakeOutcomeRecordedError{cause: cause}
	}
	return errors.Join(cause, finishErr)
}

// wakeOutcomeRecordedError is a claimed wake's recipient-local delivery
// failure whose outcome WAS durably recorded. Only this error lets a reply
// wake pass go on to other groups; any other sink error (a lost outcome write,
// a sink-wide outage) still ends the pass.
type wakeOutcomeRecordedError struct{ cause error }

func (e wakeOutcomeRecordedError) Error() string { return e.cause.Error() }
func (e wakeOutcomeRecordedError) Unwrap() error { return e.cause }

// finishWakeOutbox records the wake's TERMINAL OUTCOME. It is a durability
// write, not a probe, and the distinction is the whole of #1836.
//
// IT USED eventRuleProbeTimeout, WHICH IS 5s AND IS NOT ITS BUDGET. That
// constant's own doc says it bounds "the availability probe and each pane-label
// resolution (a herdr `pane list`)" - subprocess calls to herdr, where cutting
// early is right because a hung probe must not hang the wake path. Reusing it
// here pointed a herdr-probe deadline at a SQLite write whose driver waits up to
// sqliteBusyTimeoutMillis = 15s for the lock. So under >5s contention the caller
// abandoned a write the driver was still legitimately waiting to perform, the row
// stayed `attempted`, the age-out sweep relabelled it `delivery_unknown` with
// policy=expire_without_retry, and a wake that WAS DELIVERED became an unknown
// that is never retried. Measured live: 15 of 167 delivered wakes in one 2h33m
// window, every one preceded at exactly delta=5s by the counter-reset failure
// for the same job.
//
// The probe timeout is deliberately LEFT AT 5s. Widening it would trade a stale
// annotation for a stalled wake path, which is the trade jarvis documented on
// this issue and asked not to disturb.
//
// ONE ATTEMPT, WITH THE STORE'S FULL BUDGET, AND NO RETRY. I built a two-attempt
// retry first and REMOVED IT on measurement, which is worth recording because
// the reasoning is not obvious:
//
//   - The ceiling is the DRIVER, not the caller. Probed on this store with a
//     40s caller deadline and another connection holding the write lock, the
//     contended write returns plain SQLITE_BUSY after 13.67s. Waiting longer
//     than the driver's own busy budget buys nothing.
//   - So a second attempt only helps if the stall ends inside the narrow band
//     between one busy window and the next.
//   - And it cost the thing that matters more: with a retry present the pre-fix
//     path covers ~15s (the 5s counter reset plus two 5s attempts) while the
//     fixed path's two attempts reach only ~14.5s, because its first attempt
//     burns a full driver window. The coverage ranges OVERLAP, so no contention
//     value can make an outcome-based test separate the deadline fix from the
//     retry. Measured: at 7s and at 12s every mutant survived, including the one
//     that reverts the actual defect.
//
// A mechanism that adds a narrow band of coverage while making the fix
// unfalsifiable is a bad trade. One attempt with the correct budget is the fix;
// TestDeliveredWakeSurvivesContendedTerminalWrite discriminates it, and
// db.TestDurableWriteBudgetExceedsBusyTimeout keeps the two constants ordered.
//
// A stall that outlasts the driver's whole budget still loses this record, and
// that is a REAL residual rather than a solved case. It is bounded by the
// driver, not by anything this caller chooses, so closing it belongs with the
// shared-connection contention in #1226 and with the age-out sweep's inability
// to tell "no outcome observed" from "outcome observed, record write lost".
func (s *eventRuleSink) finishWakeOutbox(ctx context.Context, event events.Event, state, detail string) error {
	if s == nil || s.store == nil || len(event.WakeOutboxIDs) == 0 {
		return nil
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.DurableWriteBudget)
	defer cancel()
	if err := s.store.FinishWakeOutbox(finishCtx, event.WakeOutboxIDs, state, detail, time.Now().UTC()); err != nil {
		slog.Warn("wake outbox state update failed", "job_id", event.JobID, "state", state, "error", err)
		return fmt.Errorf("finish wake outbox as %s: %w", state, err)
	}
	return nil
}

// retryOrFailWakeOutbox records a non-delivered outcome for the claimed batch,
// re-pending it while its budget remains. A row with no outbox ids is an
// ordinary (non-durable) event and keeps its existing best-effort behaviour.
func (s *eventRuleSink) retryOrFailWakeOutbox(
	ctx context.Context,
	event events.Event,
	role, state, cause string,
	budget int,
) error {
	if s == nil || s.store == nil || len(event.WakeOutboxIDs) == 0 {
		return nil
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.DurableWriteBudget)
	defer cancel()
	retried, attempts, err := s.store.FinishOrRetryWakeOutbox(
		writeCtx, event.WakeOutboxIDs, state, cause, budget, time.Now().UTC(),
	)
	if err != nil {
		slog.Warn("wake outbox outcome update failed",
			"job_id", event.JobID, "role", role, "state", state, "error", err)
		return fmt.Errorf("record wake outbox outcome %s: %w", state, err)
	}
	if retried {
		slog.Info("org event wake retryable",
			"job_id", event.JobID, "role", role, "cause", cause, "attempts", attempts)
		return nil
	}
	slog.Warn("org event wake undelivered",
		"job_id", event.JobID, "role", role, "cause", cause, "attempts", attempts, "state", state)
	return nil
}

// recordDirectiveDeliveryReceipt writes the transport's own receipt for a
// directive whose prompt Herdr has just confirmed landed (#1980).
//
// WHY THE TRANSPORT AND NOT THE SEAT: an acknowledgment answers "did this
// reach you", which the delivery confirmation already answers. Routing that
// question through a model turn spent the turn boundary, and the turn boundary
// is the scarce resource. Measured on this fleet: 3,306 ack markers, 124 of
// the last 125 written by the addressed seat itself, median 96s after the
// directive.
//
// IT IS BEST-EFFORT ON PURPOSE. A failed receipt write must not turn a
// DELIVERED wake into a failure: the wake did land. The cost of losing it is
// one extra acknowledgment-phase nudge, which is the pre-#1980 behaviour, so
// the failure direction is the old behaviour rather than a new one.
func (s *eventRuleSink) recordDirectiveDeliveryReceipt(ctx context.Context, event events.Event) {
	if s == nil || s.store == nil {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(event.WakeKind), db.WakeOutboxKindDirective) {
		return
	}
	role := strings.ToLower(strings.TrimSpace(event.WakeTargetRole))
	if role == "" {
		return
	}
	directiveID, err := strconv.ParseInt(
		strings.TrimPrefix(event.RootID, db.WakeOutboxSourceWorkflowNote+":"), 10, 64)
	if err != nil || directiveID <= 0 {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.DurableWriteBudget)
	defer cancel()
	directive, err := s.store.GetWorkflowNote(writeCtx, directiveID)
	if err != nil {
		slog.Warn("directive delivery receipt skipped", "directive", directiveID, "error", err)
		return
	}
	inserted, err := s.store.InsertOrgDirectiveReceipt(writeCtx, db.WorkflowNote{
		WorkflowID: directive.WorkflowID,
		Author:     role,
		Body:       workflow.FormatOrgDirectiveDeliveredNote(directiveID, role),
		Repo:       directive.Repo,
	}, directiveID, "delivered")
	if err != nil {
		slog.Warn("directive delivery receipt failed", "directive", directiveID, "role", role, "error", err)
		return
	}
	if inserted {
		slog.Info("directive delivery receipt recorded", "directive", directiveID, "role", role)
	}
}

// loadOrgConfig reads the org registry once per event. Best-effort: a missing or
// unreadable config disables all wakes for this event (no role bindings resolve).
func (s *eventRuleSink) loadOrgConfig() (config.OrgConfig, bool) {
	configFile := resolveConfigFile(s.home)
	if configFile == "" {
		return config.OrgConfig{}, false
	}
	cfg, err := config.LoadOrg(config.Paths{ConfigFile: configFile})
	if err != nil {
		return config.OrgConfig{}, false
	}
	return cfg, true
}

// Resolve identity at the live registry, then fence it again at admission.
func (s *eventRuleSink) resolveRolePane(ctx context.Context, cfg config.OrgConfig, role string) (cockpit.NotificationTarget, bool) {
	orgRole, ok := cfg.Role(role)
	if !ok || strings.TrimSpace(orgRole.Pane) == "" {
		return cockpit.NotificationTarget{}, false
	}
	resolveCtx, cancel := context.WithTimeout(ctx, eventRuleProbeTimeout)
	defer cancel()
	return s.wake.ResolveNotificationTarget(resolveCtx, strings.TrimSpace(orgRole.Pane))
}

func classifyEventRuleKinds(event events.Event) []string {
	switch event.Type {
	case events.EventJobFinished:
		if event.Cause == events.EventCauseReviewVerdict {
			return []string{"job-terminal", eventRuleKindReviewVerdict}
		}
		return []string{"job-terminal"}
	case events.EventJobFailed:
		return []string{"job-terminal"}
	case events.EventJobBlocked:
		switch event.Cause {
		case "merge_guard", "permission_guard":
			return []string{"guard"}
		case "blocked_since", prStallCause:
			return []string{"blocked"}
		case "", "advance_blocked":
			// A blocked terminal transition is both a terminal outcome and the
			// narrower blocked rule kind. advance_blocked names the daemon path,
			// not a distinct routing policy.
			return []string{"job-terminal", "blocked"}
		}
	case events.EventJobNeedsAttention:
		switch event.Cause {
		case "escalation", "role_quota_unavailable":
			return []string{"escalation"}
		case "ask_gate", repoCheckoutMissingCause:
			return []string{"attention"}
		}
	case events.EventOrgInputPending:
		return []string{"pane_input_pending"}
	case events.EventOrgReply:
		return []string{"reply"}
	case events.EventOrgDirective:
		return []string{"directive"}
	case events.EventOrgFact:
		return []string{"fact"}
	}
	return nil
}

func hasEnabledEventRule(rules []db.EventRule) bool {
	for _, rule := range rules {
		if rule.Enabled {
			return true
		}
	}
	return false
}

func containsEventRuleKind(kinds []string, want string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	for _, kind := range kinds {
		if kind == want {
			return true
		}
	}
	return false
}

func eventRuleMatches(filter string, event events.Event) bool {
	filter = strings.ToLower(strings.TrimSpace(filter))
	if filter == "" {
		return true
	}
	repo := strings.ToLower(strings.TrimSpace(event.Repo))
	jobID := strings.ToLower(event.JobID)
	if strings.Contains(filter, "/") {
		return repo == filter || strings.Contains(jobID, filter)
	}
	return strings.Contains(repo, filter) || strings.Contains(jobID, filter)
}

// awaitedFactWakeCause is the event cause of an awaited-fact wake in state.
func awaitedFactWakeCause(state string) string {
	return "awaited_fact_" + state
}

func eventRuleNotification(rule db.EventRule, event events.Event) cockpit.Notification {
	notice := cockpit.Notification{Prompt: eventRuleWakePrompt(rule.OnKind, event)}
	if strings.EqualFold(rule.WakeRole, event.WakeRecipientRole) {
		notice.MessageIDs = event.MessageIDs
	}
	if rule.Scope != db.EventRuleScopeObserver && strings.EqualFold(rule.WakeRole, event.WakeTargetRole) {
		notice.PendingDirectiveID = event.PendingDirectiveID
	}
	return notice
}

func eventRuleWakePrompt(kind string, event events.Event) string {
	if strings.EqualFold(strings.TrimSpace(kind), eventRuleKindReviewVerdict) {
		detail := truncateForWake(strings.TrimSpace(event.Detail), 320)
		prompt := fmt.Sprintf(
			"gitmoot review verdict %s for %s#%d from review %s",
			event.ReviewDecision, event.Repo, event.PullRequest, event.JobID,
		)
		if detail != "" {
			prompt += ": " + detail
		}
		return prompt
	}
	if strings.EqualFold(strings.TrimSpace(kind), db.WakeOutboxKindDirective) {
		directiveID := strings.TrimPrefix(event.RootID, db.WakeOutboxSourceWorkflowNote+":")
		switch event.Cause {
		case directiveCompletionOverdueCause:
			return fmt.Sprintf(
				"gitmoot directive %s for %s has no completion receipt. Check the current assignment with gitmoot message show %s. Delivery alone does not establish progress.",
				directiveID, event.WakeTargetRole, directiveID,
			)
		case directiveTerminalCause:
			return fmt.Sprintf("gitmoot directive %s for %s is already terminal; no receipt or completion action is required", directiveID, event.WakeTargetRole)
		default:
			// #1980: the transport records the receipt itself the moment this
			// prompt lands, so the seat is told what it OWES, not asked to
			// confirm what delivery already proved. The only remaining receipt
			// a seat can add information to is completion.
			//
			// #1981: and the prompt CARRIES the directive rather than naming its
			// row. Measured on this fleet, a directive body has a 2,782
			// character median and a 10,187 character maximum, so it is bounded
			// here rather than assumed short, and an over-long body says how
			// much was omitted instead of stopping mid-clause.
			return fmt.Sprintf(
				"gitmoot directive %s for %s: %s -- record completion with: gitmoot message directive done %s --role %s",
				directiveID, event.WakeTargetRole,
				directiveWakeBody(strings.TrimSpace(event.Detail), directiveID),
				directiveID, event.WakeTargetRole,
			)
		}
	}
	if strings.EqualFold(strings.TrimSpace(kind), db.WakeOutboxKindFact) {
		if event.Cause == awaitedFactWakeCause(db.ReviewPolicyRefusedNoticeState) {
			// The refusal notice is built from identifiers. Keep the full head and job ID.
			return fmt.Sprintf("gitmoot awaited fact for %s: %s", event.WakeTargetRole, event.Detail)
		}
		detail := truncateForWake(strings.TrimSpace(event.Detail), 320)
		if strings.HasPrefix(event.Cause, "awaited_fact_review_") {
			// A deliberate cancel is not a failure to recover from (#2484): the
			// waiter that no longer needs the verdict ends the wait instead. The
			// command carries the real fact ID (RootID is awaited-fact:N) in the
			// template itself, after the 320-byte detail cut, so it always arrives.
			// Flags BEFORE the ID: flag.FlagSet stops at the first positional
			// argument, so "withdraw 3846 --role ..." never binds --role/--reason.
			withdraw := "gitmoot org await list --role " + event.WakeTargetRole + " --state waiting, then gitmoot org await withdraw --role " + event.WakeTargetRole + " --reason TEXT <id>"
			if id := strings.TrimPrefix(event.RootID, "awaited-fact:"); id != event.RootID && id != "" {
				withdraw = "gitmoot org await withdraw --role " + event.WakeTargetRole + " --reason TEXT " + id
			}
			return fmt.Sprintf(
				"gitmoot awaited fact for %s: %s. Inspect current waits with: gitmoot org await list --role %s --state waiting. Retry the exact-head review; if no reviewer runtime works, record a blocker naming its owner and next trigger before idling. If the review was cancelled on purpose or the verdict is no longer needed, end the wait with: %s",
				event.WakeTargetRole, detail, event.WakeTargetRole, withdraw,
			)
		}
		return fmt.Sprintf("gitmoot awaited fact for %s: %s", event.WakeTargetRole, detail)
	}
	// event.Detail is already redacted and absolute-path-scrubbed by
	// events.NewEvent. Reply batches are count-bounded and retain every retrieval
	// command; other wake kinds keep the established argument cap.
	detail := strings.TrimSpace(event.Detail)
	if !strings.EqualFold(strings.TrimSpace(kind), db.WakeOutboxKindReply) {
		detail = truncateForWake(detail, 320)
	}
	prompt := fmt.Sprintf("gitmoot %s event for %s", kind, event.JobID)
	if detail != "" {
		prompt += ": " + detail
	}
	return prompt
}

// truncateForWake caps s to at most max BYTES without splitting a multibyte UTF-8
// rune (a byte slice mid-rune would emit invalid UTF-8), appending an ellipsis
// when it actually truncates. It backs the cut up over continuation bytes at the
// cut point ONLY — validating the whole prefix instead would let a stray invalid
// byte anywhere before max collapse the detail down to just the ellipsis.
func truncateForWake(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// directiveWakeBodyMaxBytes bounds the directive text carried in a pane prompt.
// Measured over 2,911 directives on this fleet: median 2,782 bytes, p75 4,794,
// max 10,187. Four thousand carries about two thirds of them whole and keeps a
// single interrupt from becoming a ten-kilobyte wall (#1981).
const directiveWakeBodyMaxBytes = 4000

// directiveWakeBody renders a directive body for delivery. An over-long body is
// cut at a WORD boundary and says how much was omitted plus how to read the
// rest, because the failure this replaces was a body that stopped mid-clause
// and a reader that could not recover the omitted instruction.
//
// `show-note --json` is named rather than the plain view even though the plain
// view no longer truncates: json is the form a seat can pipe.
func directiveWakeBody(body, directiveID string) string {
	if len(body) <= directiveWakeBodyMaxBytes {
		return body
	}
	cut := directiveWakeBodyMaxBytes
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	if space := strings.LastIndexAny(body[:cut], " \t\n"); space > directiveWakeBodyMaxBytes/2 {
		cut = space
	}
	return fmt.Sprintf(
		"%s [%d of %d characters omitted; read the whole directive with: gitmoot note show %s --json]",
		strings.TrimRight(body[:cut], " \t\n"), len(body)-cut, len(body), directiveID,
	)
}
