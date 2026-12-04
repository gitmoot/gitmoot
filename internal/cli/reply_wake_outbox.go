package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	// Working recipients batch from the oldest queued item; idle recipients
	// have no batching delay. This is not a limit on batch membership.
	replyWakeCoalescingWindow  = 2 * time.Minute
	ownerGramCoalescingWindow  = 5 * time.Minute
	replyWakeMaxCoalescedItems = 10
	// A synchronous reply wake gets one 12s Herdr call plus bounded probes and
	// its terminal store write. Thirty seconds leaves margin for a live owner;
	// older attempted rows are crash residue whose delivery outcome is unknown.
	replyWakeAttemptedUnknownAfter = 30 * time.Second
)

type replyWakeDelivery struct {
	sink  events.Sink
	rules []db.EventRule
	ready func(context.Context, string) (messageRecipientStatus, error)
	// loadOrg reads the org registry; a deferral notice goes only to a sender
	// that is a registered role (#2574). Nil sends no notice.
	loadOrg func() (config.OrgConfig, error)
	// ownerGram, when set, delivers wakes addressed to the owner role as Herdr
	// Grams instead of through rules and panes (owner_gram.go).
	ownerGram ownerGramSender
}

type replyWakeDeliveryResolver func(context.Context) (replyWakeDelivery, error)

type replyWakeOutboxHealth struct {
	pending int
	// held counts deliverable rows waiting for a working recipient's deadline.
	// Unsafe or unavailable recipients remain pending, not deliberately held.
	held  int
	inert int
	// routeRemoved means a durable tombstone proves that a matching rule was
	// deleted after the pending row existed.
	routeRemoved  int
	agedAttempted int
	blocked       int
	suppressed    int
	unknown       int
}

func (h replyWakeOutboxHealth) String() string {
	return fmt.Sprintf(
		"pending=%d held=%d inert=%d route_removed=%d aged_attempted=%d blocked=%d suppressed=%d unknown=%d",
		h.pending,
		h.held,
		h.inert,
		h.routeRemoved,
		h.agedAttempted,
		h.blocked,
		h.suppressed,
		h.unknown,
	)
}

// wakeOutboxStore is the narrow store dependency the reply-wake drain uses. It
// exists for the same reason tickCandidateStore does: production always threads
// the real *db.Store, and a counting fake can then pin how many times the drain
// projects the outbox — the property #1758 changed and would otherwise be
// unmeasurable from outside.
type wakeOutboxStore interface {
	ListWakeOutboxObligations(ctx context.Context, attemptedBefore time.Time) (db.WakeOutboxObligationProjection, error)
	ExpireAgedWakeOutbox(ctx context.Context, attemptedBefore time.Time, now time.Time) ([]db.WakeOutboxEntry, error)
	ClaimWakeOutbox(ctx context.Context, surviving int64, coalesced []int64, now time.Time) (bool, error)
	ListDeletedEventRulesForRoutes(ctx context.Context, routes []db.EventRuleRoute) ([]db.DeletedEventRule, error)
	// AddJobEventIfAbsent records the unroutable-wake condition at most once per
	// row, keyed on (job_id, kind) by the store (owner decision 2026-09-08).
	AddJobEventIfAbsent(ctx context.Context, event db.JobEvent) error
}

// Owner Gram batching retains its separate policy, including immediate review
// results. Seat notifications instead use recipient activity for every source.
func wakeOutboxRowHold(row db.WakeOutboxObligation, hold time.Duration) time.Duration {
	if isReviewResultWake(row) {
		return 0
	}
	return hold
}

func isReviewResultWake(row db.WakeOutboxObligation) bool {
	if row.SourceKind != db.WakeOutboxSourceAwaitedFact {
		return false
	}
	var payload db.AwaitedFactWakePayload
	if err := json.Unmarshal([]byte(row.SourceID), &payload); err != nil {
		// An undecodable row keeps the hold; the drain reports the decode error.
		return false
	}
	return payload.SubjectKind == db.AwaitedFactSubjectReviewVerdict
}

func wakeOutboxGroupKey(entry db.WakeOutboxObligation) (string, error) {
	key := strings.ToLower(strings.TrimSpace(entry.TargetRole)) + "\x00" + entry.CoalesceKey
	if entry.SourceKind == db.WakeOutboxSourceWorkflowNote &&
		strings.HasPrefix(strings.ToLower(entry.CoalesceKey), db.WakeOutboxDirectiveCoalescePrefix) {
		key += "\x00" + entry.SourceID + "\x00" + entry.DirectivePhase
	}
	if entry.SourceKind == db.WakeOutboxSourceAwaitedFact {
		var payload db.AwaitedFactWakePayload
		if err := json.Unmarshal([]byte(entry.SourceID), &payload); err != nil {
			return "", fmt.Errorf("decode awaited fact wake outbox group for row %d: %w", entry.ID, err)
		}
		key += fmt.Sprintf("\x00fact:%d", payload.ID)
	}
	return key, nil
}

// replyWakeDrainPass is the state one drain pass shares across the groups it
// drains: the full pass's groups and any fresh groups it drains between them.
type replyWakeDrainPass struct {
	store   wakeOutboxStore
	hold    time.Duration
	resolve replyWakeDeliveryResolver
	// Tracks whether this pass changed any outbox row: an aged-attempt expiry,
	// an Owner Gram claim or a group claim. Every other branch is a read, so
	// when nothing changed the pass's opening projection still describes the
	// store exactly, and the closing health pass can reuse it instead of
	// issuing the same query a second time (#1758).
	mutated bool
	// deferredReasons holds the reason this pass recorded for each row it held
	// back. Recording a reason is not a claim, so the reused projection still
	// carries the previous one; the sender notice reads the current one here.
	deferredReasons map[int64]string
	// orgLoader is the registry reader of the last delivery this pass resolved,
	// so the sender notice needs no resolve of its own.
	orgLoader func() (config.OrgConfig, error)
	// skipped holds, for this pass only, each recipient whose probe returned
	// an undeliverable result marked skipRestOfPass: its configuration or its
	// seat's runtime kind, not a momentary state. Every probe loads the org
	// config and lists Herdr panes, and a recipient owns one group per awaited
	// fact or directive, so re-probing per group let ~135 groups for seats that
	// collect mail by turn hook, or are not registered or seated, cost a minute
	// or more per pass, and every live seat's wake waited behind them (#2812).
	// The recipient's later groups reuse that result but record nothing:
	// their rows wait in recheck, and after the group loop ONE fresh probe per
	// recipient decides whether their deferral reason is recorded. A result
	// that went stale mid-pass therefore costs at most one pass of delay and
	// never writes a stale reason or sender notice. Transient results and
	// deliverable recipients are probed per group as before.
	skipped map[string]messageRecipientStatus
	recheck map[string][]int64
	// recheckReady keeps, per skipped recipient, the readiness callback of the
	// batch that observed it, so its confirmation uses the same delivery
	// snapshot rather than whichever batch resolved last.
	recheckReady map[string]func(context.Context, string) (messageRecipientStatus, error)
	// drained holds the groups a fresh check already drained from a current
	// read, so the full pass does not drain them again from its opening one.
	drained map[string]bool
}

// newReplyWakeDrainPass starts a pass. A non-positive hold falls back to the
// default rather than delivering with no hold at all, so a misread config
// cannot turn every burst back into one wake per note.
func newReplyWakeDrainPass(store wakeOutboxStore, hold time.Duration, resolve replyWakeDeliveryResolver) *replyWakeDrainPass {
	if hold <= 0 {
		hold = replyWakeCoalescingWindow
	}
	return &replyWakeDrainPass{
		store:           store,
		hold:            hold,
		resolve:         resolve,
		deferredReasons: make(map[int64]string),
		skipped:         make(map[string]messageRecipientStatus),
		recheck:         make(map[string][]int64),
		recheckReady:    make(map[string]func(context.Context, string) (messageRecipientStatus, error)),
		drained:         make(map[string]bool),
	}
}

// wakeOutboxRowUntried reports a row no pass has tried to deliver: never
// claimed, and no deferral reason recorded. A deferral that returns a claimed
// row to pending gives its attempt back (DeferAttemptedWakeOutbox), so the
// recorded reason is what marks it as tried.
func wakeOutboxRowUntried(row db.WakeOutboxObligation) bool {
	return row.AttemptCount == 0 && row.LastError == ""
}

// groupWakeOutboxObligations groups pending rows by wakeOutboxGroupKey and
// orders the groups for one pass: groups holding an untried row first, then
// groups every row of which some pass already tried and held back (#2830).
// Most of a large backlog is wakes for recipients that cannot take one, and a
// new wake for a live seat must not wait for each of them to be probed again.
// Each tier keeps key order.
func groupWakeOutboxObligations(pending []db.WakeOutboxObligation) (map[string][]db.WakeOutboxObligation, []string, error) {
	groups := make(map[string][]db.WakeOutboxObligation)
	for _, entry := range pending {
		key, err := wakeOutboxGroupKey(entry)
		if err != nil {
			return nil, nil, err
		}
		groups[key] = append(groups[key], entry)
	}
	var untried, tried []string
	for key, items := range groups {
		if slices.ContainsFunc(items, wakeOutboxRowUntried) {
			untried = append(untried, key)
		} else {
			tried = append(tried, key)
		}
	}
	sort.Strings(untried)
	sort.Strings(tried)
	return groups, append(untried, tried...), nil
}

// drainReplyWakeOutboxWithHealth is a store-global daemon operation. It
// deliberately reads durable work before resolving delivery: unreadable outbox
// state and an empty outbox therefore cannot collapse into the same result.
//
// `hold` is how long a pending group waits after its OLDEST row before the
// whole due group is delivered as one wake. A non-positive value falls back to
// the default (newReplyWakeDrainPass).
//
// fresh, when set, lets a wake queued during the pass skip the rest of its
// backlog (#2830): between groups, at most every fresh.interval, the pass
// drains the groups of rows queued since the watch started. The caller starts
// it before it reads now (replyWakeDrainLoop.tick). Nil keeps the pass to its
// opening read.
func drainReplyWakeOutboxWithHealth(ctx context.Context, store wakeOutboxStore, now time.Time, hold time.Duration, resolve replyWakeDeliveryResolver, fresh *replyWakeFreshWatch) (replyWakeOutboxHealth, error) {
	if store == nil {
		return replyWakeOutboxHealth{}, errors.New("wake outbox store is required")
	}
	pass := newReplyWakeDrainPass(store, hold, resolve)
	attemptedBefore := now.UTC().Add(-replyWakeAttemptedUnknownAfter)
	obligations, err := store.ListWakeOutboxObligations(ctx, attemptedBefore)
	if err != nil || obligations.Len() == 0 {
		return replyWakeOutboxHealth{}, err
	}

	agedAttempted := len(obligations.AgedAttempted)
	if agedAttempted > 0 {
		expired, err := store.ExpireAgedWakeOutbox(ctx, attemptedBefore, now)
		if err != nil {
			return replyWakeOutboxHealth{}, fmt.Errorf("expire aged attempted wake outbox: %w", err)
		}
		// A PROVEN DELIVERY IS NOT AN UNKNOWN ONE (#1958). The sweep now resolves
		// an aged row against destination evidence and returns the state it
		// wrote, so only the rows it genuinely could not explain belong in this
		// diagnostic. Counting every expired row here reported a false unknown
		// delivery for each proven one AND drove both supervisors to log the
		// drain unhealthy - the store-side fix stopped at the store, and this is
		// the caller that still spoke for it.
		if len(expired) > 0 {
			pass.mutated = true
		}
		unknown := 0
		for _, entry := range expired {
			if entry.State == db.WakeOutboxStateDeliveryUnknown {
				unknown++
			}
		}
		if unknown > 0 {
			return replyWakeOutboxHealth{}, fmt.Errorf(
				"wake outbox delivery unknown: expired %d aged attempted rows without retry",
				unknown,
			)
		}
	}

	pending := obligations.Pending
	if resolve != nil && slices.ContainsFunc(pending, isOwnerWake) {
		// Owner wakes go to Herdr Gram when the daemon wired it; otherwise they
		// stay on the ordinary path below. An unreadable delivery snapshot also
		// leaves them there: the ordinary path resolves again and reports the
		// cause, so this pre-step cannot mask or reword it.
		delivery, err := resolve(ctx)
		if err == nil && delivery.ownerGram != nil {
			var ownerRows []db.WakeOutboxObligation
			rest := make([]db.WakeOutboxObligation, 0, len(pending))
			for _, entry := range pending {
				if isOwnerWake(entry) {
					ownerRows = append(ownerRows, entry)
				} else {
					rest = append(rest, entry)
				}
			}
			claimed, err := deliverOwnerGram(ctx, store, delivery, ownerRows, now, ownerGramCoalescingWindow)
			if claimed {
				pass.mutated = true
			}
			if err != nil {
				return replyWakeOutboxHealth{}, err
			}
			pending = rest
		}
	}

	groups, keys, err := groupWakeOutboxObligations(pending)
	if err != nil {
		return replyWakeOutboxHealth{}, err
	}
	if resolve == nil {
		return replyWakeOutboxHealth{}, errors.New("wake outbox delivery resolver is required")
	}
	for _, key := range keys {
		if fresh != nil && fresh.due() {
			if err := pass.drainFresh(ctx, fresh); err != nil {
				return replyWakeOutboxHealth{}, err
			}
		}
		if pass.drained[key] {
			continue
		}
		if err := pass.drainGroup(ctx, groups[key], now); err != nil {
			return replyWakeOutboxHealth{}, err
		}
	}
	if err := pass.confirmRecheck(ctx); err != nil {
		return replyWakeOutboxHealth{}, err
	}
	// The #1200/#1201 contract is untouched by the reuse: an unreadable outbox
	// already returned its error above, so only a SUCCESSFUL read can reach
	// here, and an empty one returned early. Reuse therefore never turns "could
	// not read" into "nothing to do".
	current := obligations
	if pass.mutated {
		current, err = store.ListWakeOutboxObligations(ctx, attemptedBefore)
		if err != nil {
			return replyWakeOutboxHealth{}, fmt.Errorf("read wake outbox obligations: %w", err)
		}
	}
	// After delivery, so a row this pass delivered is never reported waiting.
	noticeDeferredMessages(ctx, store, current.Pending, pass.deferredReasons, now, pass.orgLoader, resolve)
	return classifyWakeOutboxObligations(ctx, store, current, attemptedBefore, now, pass.hold, resolve, pass.skipped)
}

// drainGroup delivers, holds or defers one group's pending rows, in batches.
func (p *replyWakeDrainPass) drainGroup(ctx context.Context, items []db.WakeOutboxObligation, now time.Time) error {
	groupClaimed := false
	for start := 0; start < len(items); {
		startedAt, err := time.Parse(time.RFC3339Nano, items[0].CreatedAt)
		if err != nil {
			return fmt.Errorf("parse wake outbox created_at for row %d: %w", items[start].ID, err)
		}
		// EVERY DUE PENDING ROW FOR THIS KEY JOINS THE BATCH, capped only by
		// replyWakeMaxCoalescedItems (#1978). The anchor's hold above has
		// already elapsed, and a newer row's own hold cannot matter: it is
		// carried by a wake this drain is emitting anyway, so including it
		// only removes a later interrupt. The batch event still names every
		// member's retrieval command, so collapsing loses no note.
		end := min(start+replyWakeMaxCoalescedItems, len(items))
		if items[start].SourceKind == db.WakeOutboxSourceAwaitedFact {
			end = len(items)
		}

		batch := items[start:end]
		event, err := wakeOutboxEvent(batch, now)
		if err != nil {
			return err
		}
		// Authorization is deliberately batch-scoped and pre-claim. A rule
		// removed while an earlier synchronous batch is delivering cannot
		// authorize this later claim, and no post-claim rule read can strand
		// attempted rows on a routing-store failure.
		delivery, err := p.resolve(ctx)
		if err != nil {
			return fmt.Errorf("resolve wake outbox delivery: %w", err)
		}
		if delivery.sink == nil {
			break
		}
		p.orgLoader = delivery.loadOrg
		status := messageRecipientStatus{state: org.StateWorking}
		cached := false
		recipient := wakeRecipient(event)
		if delivery.ready != nil {
			if previous, ok := p.skipped[recipient]; ok {
				status, cached = previous, true
			} else {
				status, err = delivery.ready(ctx, recipient)
				if err != nil {
					return err
				}
				if status.reason != "" && status.skipRestOfPass {
					p.skipped[recipient] = status
					p.recheckReady[recipient] = delivery.ready
				}
			}
		}
		recipientHold := p.hold
		if status.state == org.StateIdle || groupClaimed || status.reason != "" {
			recipientHold = 0
		}
		matchingRules := matchingWakeRules(delivery.rules, event)
		if batch[0].SourceKind == db.WakeOutboxSourceEvent {
			batch, event, matchingRules, err = authorizedMessageEventBatch(delivery.rules, batch, event, now, recipientHold)
			if err != nil {
				return err
			}
		}
		if len(matchingRules) == 0 {
			// Pending remains an explicit never-attempted state. A rule added
			// later can deliver the same batch; nothing is silently erased.
			start = end
			continue
		}
		inboxWakeDetail(batch, &event)
		survivor := 0
		if batch[0].SourceKind == db.WakeOutboxSourceAwaitedFact {
			survivor = len(batch) - 1
		}
		ids := make([]int64, 0, len(batch))
		ids = append(ids, batch[survivor].ID)
		for index, entry := range batch {
			if index != survivor {
				ids = append(ids, entry.ID)
			}
		}
		if status.reason != "" && cached {
			p.recheck[recipient] = append(p.recheck[recipient], ids...)
			start = end
			continue
		}
		if status.reason != "" {
			if recorder, ok := p.store.(interface {
				DeferMessageNotifications(context.Context, []int64, string) error
			}); ok {
				if err := recorder.DeferMessageNotifications(ctx, ids, status.reason); err != nil {
					return err
				}
				for _, id := range ids {
					p.deferredReasons[id] = status.reason
				}
			}
			start = end
			continue
		}
		if now.UTC().Before(startedAt.Add(recipientHold)) {
			break
		}
		// Generic batches keep their oldest row as the delivered survivor.
		// A single-fact batch instead survives on its newest lifecycle row,
		// matching the current state wakeOutboxEvent rendered after reducing
		// older attempts. The whole batch still travels to the outcome:
		// delivery supersedes the rest, while retryable failure returns all
		// rows to pending so the next attempt can reduce them again.
		claimed, err := p.store.ClaimWakeOutbox(ctx, ids[0], ids[1:], now)
		if err != nil {
			return err
		}
		if claimed {
			p.mutated = true
			groupClaimed = true
			event.WakeOutboxIDs = ids
			if err := emitReplyWakeOutboxEvent(ctx, delivery.sink, event, matchingRules); err != nil {
				return fmt.Errorf("emit claimed %s wake: %w", event.WakeKind, err)
			}
		}
		start = end
	}
	return nil
}

// confirmRecheck probes each recipient whose later groups reused a skipped
// result once more, and records their deferral reason only if it still holds.
func (p *replyWakeDrainPass) confirmRecheck(ctx context.Context) error {
	if len(p.recheck) == 0 {
		return nil
	}
	recipients := slices.Sorted(maps.Keys(p.recheck))
	recorder, canRecord := p.store.(interface {
		DeferMessageNotifications(context.Context, []int64, string) error
	})
	for _, recipient := range recipients {
		status, err := p.recheckReady[recipient](ctx, recipient)
		if err != nil {
			return err
		}
		// The fresh result also seeds the closing health pass.
		p.skipped[recipient] = status
		if status.reason == "" {
			// Deliverable again: the next pass delivers these rows. An
			// empty recorded reason suppresses a notice that would
			// otherwise fall back to a row's historical reason.
			for _, id := range p.recheck[recipient] {
				p.deferredReasons[id] = ""
			}
			continue
		}
		if !canRecord {
			continue
		}
		if err := recorder.DeferMessageNotifications(ctx, p.recheck[recipient], status.reason); err != nil {
			return err
		}
		for _, id := range p.recheck[recipient] {
			p.deferredReasons[id] = status.reason
		}
	}
	return nil
}

// replyWakeFreshInterval is how often the drain loop looks for newly queued
// wakes, during a full pass and between passes (#2830).
const replyWakeFreshInterval = 2 * time.Second

// replyWakeFreshWatch lets a newly queued wake skip the backlog (#2830). A
// full pass walks every pending group, most of them for recipients that cannot
// take a wake, and took about a minute on the live fleet: a wake queued
// meanwhile waited for that pass to end, then for its group's turn in the
// next. The drain loop keeps one watch. Every full pass starts it at the
// newest outbox row, and a check, at most every interval, drains only the
// groups of pending rows queued since then, in the middle of a full pass or
// between passes. Rows a check finds are its once: a group it holds back
// waits for the next full pass, which orders it ahead of the tried backlog.
type replyWakeFreshWatch struct {
	// after is the newest outbox row id a pass or check has already read.
	after    int64
	interval time.Duration
	clock    func() time.Time
	// checked is when the watch last looked.
	checked time.Time
}

// freshWakeOutboxStore is the read surface of a fresh check. Its first two
// reads are a MAX(id) and a rowid range, so a check that finds nothing new
// costs one indexed query.
type freshWakeOutboxStore interface {
	LatestWakeOutboxID(ctx context.Context) (int64, error)
	ListPendingWakeOutboxRoles(ctx context.Context, afterID, throughID int64) (map[int64]string, error)
	ListWakeOutboxObligationsForRole(ctx context.Context, role string, attemptedBefore time.Time) (db.WakeOutboxObligationProjection, error)
}

func newReplyWakeFreshWatch(interval time.Duration, clock func() time.Time) replyWakeFreshWatch {
	return replyWakeFreshWatch{interval: interval, clock: clock}
}

func (w *replyWakeFreshWatch) due() bool {
	return !w.clock().Before(w.checked.Add(w.interval))
}

// start marks the rows a full pass is about to read as read. It runs before
// the pass reads its clock and the outbox, so every row it marks was created
// no later than the pass's now, and a row queued after it is left for a
// check: none is missed, and one queued in between is seen by both at worst,
// whichever reaches its group first drains it. An unreadable watermark leaves
// the watch where it was: the pass's own read reports the fault.
func (w *replyWakeFreshWatch) start(ctx context.Context, store wakeOutboxStore) {
	w.checked = w.clock()
	source, ok := store.(freshWakeOutboxStore)
	if !ok {
		return
	}
	if latest, err := source.LatestWakeOutboxID(ctx); err == nil {
		w.after = max(w.after, latest)
	}
}

// drainFresh drains, from a current read and at the current time, every group
// holding a pending row queued after watch.after, then moves watch.after past
// those rows.
func (p *replyWakeDrainPass) drainFresh(ctx context.Context, watch *replyWakeFreshWatch) error {
	source, ok := p.store.(freshWakeOutboxStore)
	if !ok || p.resolve == nil {
		return nil
	}
	watch.checked = watch.clock()
	latest, err := source.LatestWakeOutboxID(ctx)
	if err != nil {
		return fmt.Errorf("read wake outbox watermark: %w", err)
	}
	if latest <= watch.after {
		return nil
	}
	// Read after the watermark, so every row the check takes was created no
	// later than now and no hold of zero can turn it away.
	now := watch.clock().UTC()
	fresh, err := source.ListPendingWakeOutboxRoles(ctx, watch.after, latest)
	if err != nil {
		return fmt.Errorf("read fresh wake outbox rows: %w", err)
	}
	// Advance before draining: a group that fails here is retried by the
	// next full pass, not by every check.
	watch.after = latest
	roles := make([]string, 0, len(fresh))
	for _, role := range fresh {
		roles = append(roles, strings.ToLower(strings.TrimSpace(role)))
	}
	slices.Sort(roles)
	roles = slices.Compact(roles)
	attemptedBefore := now.Add(-replyWakeAttemptedUnknownAfter)
	for _, role := range roles {
		if strings.EqualFold(role, orgChartRootRole) {
			// Owner Grams batch on their own window; the full pass sends them.
			if delivery, err := p.resolve(ctx); err == nil && delivery.ownerGram != nil {
				continue
			}
		}
		projection, err := source.ListWakeOutboxObligationsForRole(ctx, role, attemptedBefore)
		if err != nil {
			return fmt.Errorf("read %s wake outbox obligations: %w", role, err)
		}
		groups, keys, err := groupWakeOutboxObligations(projection.Pending)
		if err != nil {
			return err
		}
		for _, key := range keys {
			items := groups[key]
			if !slices.ContainsFunc(items, func(row db.WakeOutboxObligation) bool {
				_, queued := fresh[row.ID]
				return queued
			}) {
				continue
			}
			p.drained[key] = true
			if err := p.drainGroup(ctx, items, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// drainFreshReplyWakeOutbox is the drain loop's check between full passes. It
// drains only the groups of rows queued since the watch last looked and grades
// nothing: health, aged-attempt expiry and sender notices stay with full
// passes, which read the whole outbox.
func drainFreshReplyWakeOutbox(ctx context.Context, store wakeOutboxStore, hold time.Duration, resolve replyWakeDeliveryResolver, watch *replyWakeFreshWatch) error {
	pass := newReplyWakeDrainPass(store, hold, resolve)
	if err := pass.drainFresh(ctx, watch); err != nil {
		return err
	}
	return pass.confirmRecheck(ctx)
}

func wakeOutboxObligationHealth(
	ctx context.Context,
	store wakeOutboxStore,
	attemptedBefore time.Time,
	now time.Time,
	hold time.Duration,
	resolve replyWakeDeliveryResolver,
) (replyWakeOutboxHealth, error) {
	obligations, err := store.ListWakeOutboxObligations(ctx, attemptedBefore)
	if err != nil {
		return replyWakeOutboxHealth{}, fmt.Errorf("read wake outbox obligations: %w", err)
	}
	return classifyWakeOutboxObligations(ctx, store, obligations, attemptedBefore, now, hold, resolve, nil)
}

// classifyWakeOutboxObligations grades an ALREADY-READ obligation projection.
// Splitting it out lets the drain reuse its own opening read when it claimed
// nothing; the read itself stays in wakeOutboxObligationHealth for callers that
// need a fresh projection. known seeds the per-recipient probe results with
// the undeliverable statuses the calling drain pass last observed for seats
// it skipped, so the health pass does not probe those seats again; it is the
// drain's own map, which the classifier may extend.
func classifyWakeOutboxObligations(
	ctx context.Context,
	store wakeOutboxStore,
	obligations db.WakeOutboxObligationProjection,
	attemptedBefore time.Time,
	now time.Time,
	hold time.Duration,
	resolve replyWakeDeliveryResolver,
	known map[string]messageRecipientStatus,
) (replyWakeOutboxHealth, error) {
	health := replyWakeOutboxHealth{agedAttempted: len(obligations.AgedAttempted), blocked: len(obligations.Blocked), unknown: obligations.Unknown}
	if len(obligations.Pending) == 0 {
		if health.agedAttempted == 0 && health.blocked == 0 {
			return health, nil
		}
		return health, fmt.Errorf("wake outbox has outstanding obligations: %s", health)
	}
	if resolve == nil {
		return replyWakeOutboxHealth{}, errors.New("classify wake outbox obligations: delivery resolver is required")
	}
	delivery, err := resolve(ctx)
	if err != nil {
		return replyWakeOutboxHealth{}, fmt.Errorf("classify wake outbox obligations: %w", err)
	}
	type unmatchedWakeObligation struct {
		id         int64
		sourceKind string
		sourceID   string
		event      events.Event
		createdAt  time.Time
	}
	unmatched := make([]unmatchedWakeObligation, 0, len(obligations.Pending))
	var ownerSpacedUntil time.Time
	ownerSpacingLoaded := false
	routes := make([]db.EventRuleRoute, 0, len(obligations.Pending))
	seenRoutes := make(map[string]struct{})
	groupCreated := make(map[string]time.Time)
	recipientStates := known
	if recipientStates == nil {
		recipientStates = make(map[string]messageRecipientStatus)
	}
	for _, obligation := range obligations.Pending {
		route, event, err := classifyPendingWakeRoute(delivery.rules, obligation, attemptedBefore)
		if err != nil {
			return replyWakeOutboxHealth{}, err
		}
		if delivery.ownerGram != nil && isOwnerWake(obligation) && route == pendingWakeUnroutable {
			// The owner Gram path needs no event rule, so an owner wake no rule
			// routes is deliverable rather than inert. An explicitly muted
			// route still counts as suppressed.
			route = pendingWakeDeliverable
		}
		if route == pendingWakeDeliverable {
			createdAt, err := time.Parse(time.RFC3339Nano, obligation.CreatedAt)
			if err != nil {
				return replyWakeOutboxHealth{}, fmt.Errorf("parse wake outbox created_at for row %d: %w", obligation.ID, err)
			}
			rowHold := wakeOutboxRowHold(obligation, ownerGramCoalescingWindow)
			if !isOwnerWake(obligation) || delivery.ownerGram == nil {
				key, err := wakeOutboxGroupKey(obligation)
				if err != nil {
					return replyWakeOutboxHealth{}, err
				}
				if anchor, ok := groupCreated[key]; ok {
					createdAt = anchor
				} else {
					groupCreated[key] = createdAt
				}
				rowHold = hold
				if delivery.ready != nil {
					recipient := wakeRecipient(event)
					status, seen := recipientStates[recipient]
					if !seen {
						status, err = delivery.ready(ctx, recipient)
						if err != nil {
							return replyWakeOutboxHealth{}, err
						}
						recipientStates[recipient] = status
					}
					if status.state == org.StateIdle || status.reason != "" {
						rowHold = 0
					}
				}
			}
			if rowHold > 0 && now.UTC().Before(createdAt.Add(rowHold)) {
				health.held++
				continue
			}
			if delivery.ownerGram != nil && isOwnerWake(obligation) {
				// A due owner wake waiting out the Gram spacing interval is held
				// by design, like a row inside its coalescing hold.
				if !ownerSpacingLoaded {
					ownerSpacingLoaded = true
					if recorder, ok := store.(ownerGramStore); ok {
						if last, err := recorder.OwnerGramLastSendAt(ctx); err == nil && !last.IsZero() {
							ownerSpacedUntil = last.Add(ownerGramMinInterval)
						}
					}
				}
				if now.UTC().Before(ownerSpacedUntil) {
					health.held++
					continue
				}
			}
			health.pending++
			continue
		}
		if route == pendingWakeMuted {
			health.suppressed++
			continue
		}
		createdAt, err := time.Parse(time.RFC3339Nano, obligation.CreatedAt)
		if err != nil {
			return replyWakeOutboxHealth{}, fmt.Errorf("parse wake outbox created_at for row %d: %w", obligation.ID, err)
		}
		unmatched = append(unmatched, unmatchedWakeObligation{
			id: obligation.ID, sourceKind: obligation.SourceKind, sourceID: obligation.SourceID,
			event: event, createdAt: createdAt,
		})
		for _, kind := range wakeRuleKinds(event) {
			key := wakeRuleRouteKey(wakeRecipient(event), kind)
			if _, ok := seenRoutes[key]; !ok {
				seenRoutes[key] = struct{}{}
				routes = append(routes, db.EventRuleRoute{OnKind: kind, WakeRole: wakeRecipient(event)})
			}
		}
	}
	deletedRules, err := store.ListDeletedEventRulesForRoutes(ctx, routes)
	if err != nil {
		return replyWakeOutboxHealth{}, fmt.Errorf("classify wake outbox obligations against deleted rules: %w", err)
	}
	deletedRulesAt, err := parseDeletedWakeRules(deletedRules)
	if err != nil {
		return replyWakeOutboxHealth{}, fmt.Errorf("classify wake outbox obligations against deleted rules: %w", err)
	}
	for _, obligation := range unmatched {
		removed := false
		for _, kind := range wakeRuleKinds(obligation.event) {
			deletions := deletedRulesAt[wakeRuleRouteKey(wakeRecipient(obligation.event), kind)]
			if matchesDeletedWakeRule(deletions, obligation.event, obligation.createdAt) {
				removed = true
				break
			}
		}
		condition := db.WakeOutboxUnroutableNeverConfigured
		if removed {
			condition = db.WakeOutboxUnroutableRouteRemoved
			health.routeRemoved++
		} else {
			health.inert++
		}
		recordUnroutableWake(ctx, store, obligation.id, obligation.sourceKind, obligation.sourceID, obligation.event, condition)
	}
	if health.pending == 0 && health.routeRemoved == 0 && health.agedAttempted == 0 && health.blocked == 0 {
		return health, nil
	}
	return health, fmt.Errorf("wake outbox has outstanding obligations: %s", health)
}

// pendingWakeRoute is what the current delivery rules make of one pending
// outbox row. The drain's health pass and the stale-notification flag (#2309)
// both classify through classifyPendingWakeRoute, so a row the daemon leaves
// pending on purpose is never reported as stuck by a second, different rule set.
type pendingWakeRoute int

const (
	// pendingWakeDeliverable: at least one rule routes the row to its recipient.
	pendingWakeDeliverable pendingWakeRoute = iota
	// pendingWakeMuted: the operator disabled the route (health: suppressed).
	pendingWakeMuted
	// pendingWakeUnroutable: no rule routes the row (health: inert or
	// route_removed). It stays pending so a rule added later can deliver it.
	pendingWakeUnroutable
)

func classifyPendingWakeRoute(rules []db.EventRule, obligation db.WakeOutboxObligation, now time.Time) (pendingWakeRoute, events.Event, error) {
	event, err := wakeOutboxEvent([]db.WakeOutboxObligation{obligation}, now)
	if err != nil {
		return 0, events.Event{}, fmt.Errorf("classify wake outbox row %d: %w", obligation.ID, err)
	}
	switch {
	case len(matchingWakeRules(rules, event)) > 0:
		return pendingWakeDeliverable, event, nil
	case wakeExplicitlyMuted(rules, event):
		return pendingWakeMuted, event, nil
	default:
		return pendingWakeUnroutable, event, nil
	}
}

// recordUnroutableWake makes a dead-ended wake visible in ONE query instead of
// silently queued (owner decision 2026-09-08, relayed by phobos).
//
// It records nothing new about the row's fate: an unroutable row stays pending
// and is deliberately NOT failed, because a wake nobody can receive is not a
// wake that is wrong, and a rule added later can still deliver it. What changes
// is that the condition is attributable: role, kind, source and WHICH condition
// it is, since a retired seat needs no remedy while a never-configured one
// needs a route.
//
// ONCE PER WAKE, NOT PER TICK. AddJobEventIfAbsent keys on (job_id, kind), and
// the drain re-classifies every tick, so an unconditional append would add a
// row per unroutable obligation per tick forever: the mechanism that grew
// job_events past a million rows.
//
// BEST EFFORT. An audit write that fails must not change the drain's verdict,
// so the failure is logged and the classification stands.
func recordUnroutableWake(
	ctx context.Context,
	store wakeOutboxStore,
	rowID int64,
	sourceKind, sourceID string,
	event events.Event,
	condition string,
) {
	if store == nil || rowID <= 0 {
		return
	}
	source := strings.TrimSpace(sourceKind)
	// A blocked, escalation or fact source id is a serialized event payload, so
	// only a workflow-note id is worth rendering into an operator-facing record.
	if source == db.WakeOutboxSourceWorkflowNote {
		source += ":" + strings.TrimSpace(sourceID)
	}
	message := fmt.Sprintf(
		"role=%s kind=%s source=%s condition=%s",
		strings.TrimSpace(wakeRecipient(event)),
		strings.TrimSpace(event.WakeKind),
		source,
		condition,
	)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.DurableWriteBudget)
	defer cancel()
	if err := store.AddJobEventIfAbsent(writeCtx, db.JobEvent{
		JobID:   fmt.Sprintf("wake-outbox:%d", rowID),
		Kind:    db.WakeOutboxUnroutableEventKind,
		Message: message,
	}); err != nil {
		slog.Warn("unroutable wake record failed",
			"wake_outbox_row", rowID, "role", wakeRecipient(event), "kind", event.WakeKind, "error", err)
	}
}

type deletedWakeRule struct {
	rule      db.EventRule
	deletedAt time.Time
}

func parseDeletedWakeRules(deletions []db.DeletedEventRule) (map[string][]deletedWakeRule, error) {
	parsed := make(map[string][]deletedWakeRule)
	for _, deletion := range deletions {
		deletedAt, err := time.Parse(time.RFC3339Nano, deletion.DeletedAt)
		if err != nil {
			return nil, fmt.Errorf("parse deletion time for event rule %q: %w", deletion.ID, err)
		}
		key := wakeRuleRouteKey(deletion.WakeRole, deletion.OnKind)
		parsed[key] = append(parsed[key], deletedWakeRule{rule: deletion.EventRule, deletedAt: deletedAt})
	}
	return parsed, nil
}

func wakeRuleRouteKey(wakeRole, onKind string) string {
	return strings.ToLower(strings.TrimSpace(wakeRole)) + "\x00" + strings.ToLower(strings.TrimSpace(onKind))
}

func matchesDeletedWakeRule(deletions []deletedWakeRule, event events.Event, rowCreatedAt time.Time) bool {
	for _, deletion := range deletions {
		if deletion.deletedAt.Before(rowCreatedAt) {
			continue
		}
		if len(matchingWakeRules([]db.EventRule{deletion.rule}, event)) > 0 {
			return true
		}
	}
	return false
}

type synchronousWakeOutboxSink interface {
	emitWakeOutbox(context.Context, events.Event, []db.EventRule) error
}

type wakeOutboxSourceKind struct {
	sourceKind string
	wakeKind   string
}

var wakeOutboxSourceKinds = []wakeOutboxSourceKind{
	{sourceKind: db.WakeOutboxSourceWorkflowNote, wakeKind: db.WakeOutboxKindReply},
	{sourceKind: db.WakeOutboxSourceBlocked, wakeKind: db.WakeOutboxKindBlocked},
	{sourceKind: db.WakeOutboxSourceEscalation, wakeKind: db.WakeOutboxKindEscalation},
	{sourceKind: db.WakeOutboxSourceAwaitedFact, wakeKind: db.WakeOutboxKindFact},
	{sourceKind: db.WakeOutboxSourceEvent, wakeKind: db.WakeOutboxKindEvent},
}

func wakeOutboxKindForSource(sourceKind, coalesceKey string) (string, bool) {
	if sourceKind == db.WakeOutboxSourceWorkflowNote && strings.HasPrefix(strings.ToLower(coalesceKey), db.WakeOutboxDirectiveCoalescePrefix) {
		return db.WakeOutboxKindDirective, true
	}
	for _, definition := range wakeOutboxSourceKinds {
		if definition.sourceKind == sourceKind {
			return definition.wakeKind, true
		}
	}
	return "", false
}

func wakeOutboxDirectedKinds() []string {
	unique := map[string]struct{}{db.WakeOutboxKindDirective: {}}
	for _, definition := range wakeOutboxSourceKinds {
		unique[definition.wakeKind] = struct{}{}
	}
	kinds := make([]string, 0, len(unique))
	for kind := range unique {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

func emitReplyWakeOutboxEvent(ctx context.Context, sink events.Sink, event events.Event, rules []db.EventRule) error {
	if durable, ok := sink.(synchronousWakeOutboxSink); ok {
		return durable.emitWakeOutbox(ctx, event, rules)
	}
	return errors.New("wake outbox sink does not support synchronous delivery")
}

func wakeOutboxEvent(batch []db.WakeOutboxObligation, now time.Time) (events.Event, error) {
	if len(batch) == 0 {
		return events.Event{}, errors.New("wake outbox batch is empty")
	}
	oldest := batch[0]
	role := strings.ToLower(strings.TrimSpace(oldest.TargetRole))
	wakeKind, ok := wakeOutboxKindForSource(oldest.SourceKind, oldest.CoalesceKey)
	if !ok {
		return events.Event{}, fmt.Errorf(
			"wake outbox row %d has unsupported source kind %q",
			oldest.ID, oldest.SourceKind,
		)
	}
	var event events.Event
	switch oldest.SourceKind {
	case db.WakeOutboxSourceWorkflowNote:
		if wakeKind == db.WakeOutboxKindDirective {
			// #1981: the DELIVERABLE travels with the wake. Naming the row and
			// leaving the seat to fetch it costs another turn, and the reader it
			// was pointed at truncated the body anyway. The prompt renderer
			// bounds this; nothing is cut here.
			//
			// The marker header (`[org:directive to=... from=... wf=...]`) is
			// machine addressing the prompt already states, so the seat gets the
			// directive TEXT. An unparseable body falls back to the raw note
			// rather than to silence.
			detail := strings.TrimSpace(oldest.DirectiveBody)
			if _, _, _, text, ok := workflow.ParseOrgDirectiveNote(detail); ok && strings.TrimSpace(text) != "" {
				detail = strings.TrimSpace(text)
			}
			if detail == "" {
				detail = fmt.Sprintf("directive id %s for %s", oldest.SourceID, role)
			}
			event = events.NewEvent(
				events.EventOrgDirective,
				"org-directive:"+role,
				oldest.SourceKind+":"+oldest.SourceID,
				"",
				db.WakeOutboxStateAttempted,
				detail,
				now,
				workflow.RedactCommentText,
			)
			switch oldest.DirectivePhase {
			case db.WakeOutboxDirectivePhaseCompletion:
				event.Cause = directiveCompletionOverdueCause
			case db.WakeOutboxDirectivePhaseTerminal:
				event.Cause = directiveTerminalCause
			default:
				event.Cause = "addressed_directive"
			}
			break
		}
		detail := fmt.Sprintf("%d new items, oldest id %s", len(batch), oldest.SourceID)
		retrievalCommands := make([]string, 0, len(batch))
		for _, entry := range batch {
			if entry.SourceKind == db.WakeOutboxSourceWorkflowNote {
				retrievalCommands = append(retrievalCommands, "gitmoot note show "+entry.SourceID)
			}
		}
		if len(retrievalCommands) > 0 {
			detail += "; inspect with " + strings.Join(retrievalCommands, "; ")
		}
		event = events.NewEvent(
			events.EventOrgReply,
			"org-reply:"+role,
			oldest.SourceKind+":"+oldest.SourceID,
			"",
			db.WakeOutboxStateAttempted,
			detail,
			now,
			workflow.RedactCommentText,
		)
		event.Cause = "addressed_note"
	case db.WakeOutboxSourceBlocked:
		if err := json.Unmarshal([]byte(oldest.SourceID), &event); err != nil {
			return events.Event{}, fmt.Errorf("decode blocked wake outbox event for row %d: %w", oldest.ID, err)
		}
	case db.WakeOutboxSourceEscalation:
		if err := json.Unmarshal([]byte(oldest.SourceID), &event); err != nil {
			return events.Event{}, fmt.Errorf("decode escalation wake outbox event for row %d: %w", oldest.ID, err)
		}
	case db.WakeOutboxSourceAwaitedFact:
		payloads := make([]db.AwaitedFactWakePayload, 0, len(batch))
		latestByFact := make(map[int64]int, len(batch))
		for _, entry := range batch {
			var payload db.AwaitedFactWakePayload
			if err := json.Unmarshal([]byte(entry.SourceID), &payload); err != nil {
				return events.Event{}, fmt.Errorf("decode awaited fact wake outbox event for row %d: %w", entry.ID, err)
			}
			payloads = append(payloads, payload)
			latestByFact[payload.ID] = len(payloads) - 1
		}
		current := make([]db.AwaitedFactWakePayload, 0, len(payloads))
		for index, payload := range payloads {
			if latestByFact[payload.ID] == index {
				current = append(current, payload)
			}
		}
		actionable := -1
		for index, payload := range current {
			if strings.HasPrefix(payload.State, "review_") {
				actionable = index
				break
			}
		}
		lead := 0
		if actionable >= 0 {
			lead = actionable
		}
		ordered := make([]db.AwaitedFactWakePayload, 0, len(current))
		ordered = append(ordered, current[lead])
		ordered = append(ordered, current[:lead]...)
		ordered = append(ordered, current[lead+1:]...)
		details := make([]string, 0, len(ordered))
		for _, payload := range ordered {
			detail := fmt.Sprintf("awaited %s %s for %s is %s", payload.SubjectKind, payload.SubjectKey, payload.WaiterRole, payload.State)
			if extra := strings.TrimSpace(payload.Detail); extra != "" {
				if strings.HasPrefix(payload.State, "review_") {
					detail = extra + "; " + detail
				} else {
					detail += "; " + extra
				}
			}
			// An alert (#2483) leads the whole entry, ahead of the subject key,
			// so the prompt's detail cut can never drop it.
			if alert := strings.TrimSpace(payload.Alert); alert != "" {
				detail = alert + "; " + detail
			}
			details = append(details, detail)
		}
		detail := details[0]
		if len(details) > 1 {
			detail = fmt.Sprintf("%d awaited facts ready: %s", len(details), strings.Join(details, "; "))
		}
		payload := current[lead]
		factID := fmt.Sprintf("awaited-fact:%d", payload.ID)
		event = events.NewEvent(
			events.EventOrgFact,
			factID,
			factID,
			"",
			payload.State,
			detail,
			now,
			workflow.RedactCommentText,
		)
		event.Cause = "awaited_fact_" + payload.State
	case db.WakeOutboxSourceEvent:
		var err error
		event, err = decodeMessageEvent(oldest)
		if err != nil {
			return events.Event{}, err
		}
	default:
		return events.Event{}, fmt.Errorf(
			"wake outbox row %d has unsupported source kind %q",
			oldest.ID, oldest.SourceKind,
		)
	}
	event.WakeKind = wakeKind
	event.WakeRecipientRole = role
	if oldest.SourceKind != db.WakeOutboxSourceEvent {
		event.WakeTargetRole = role
	}
	return event, nil
}

func wakeExplicitlyMuted(rules []db.EventRule, event events.Event) bool {
	var observerDisabled, observerEnabled bool
	kinds := wakeRuleKinds(event)
	for _, rule := range rules {
		if !containsEventRuleKind(kinds, rule.OnKind) ||
			!strings.EqualFold(strings.TrimSpace(rule.WakeRole), strings.TrimSpace(wakeRecipient(event))) ||
			!eventRuleMatches(rule.MatchFilter, event) || !eventRuleMatchesAddressee(rule, event) {
			continue
		}
		if rule.Scope != db.EventRuleScopeObserver && !rule.Enabled {
			return true
		}
		if event.WakeKind == db.WakeOutboxKindEvent && rule.Scope == db.EventRuleScopeObserver {
			if rule.Enabled {
				observerEnabled = true
			} else {
				observerDisabled = true
			}
		}
	}
	addressed := eventRuleMatchesAddressee(db.EventRule{WakeRole: wakeRecipient(event), Scope: db.EventRuleScopeAddressed}, event)
	return !addressed && observerDisabled && !observerEnabled
}

// An addressed subscription is itself the request for notification. Optional
// observer rules must not strand the requester's completion notice.
func matchingWakeRules(rules []db.EventRule, event events.Event) []db.EventRule {
	if wakeExplicitlyMuted(rules, event) {
		return nil
	}
	for _, rule := range rules {
		if rule.Enabled && containsEventRuleKind(wakeRuleKinds(event), rule.OnKind) &&
			strings.EqualFold(strings.TrimSpace(rule.WakeRole), strings.TrimSpace(wakeRecipient(event))) &&
			eventRuleMatches(rule.MatchFilter, event) && eventRuleMatchesAddressee(rule, event) {
			return []db.EventRule{rule}
		}
	}
	addressedNote := (event.WakeKind == db.WakeOutboxKindReply || event.WakeKind == db.WakeOutboxKindDirective) &&
		strings.HasPrefix(event.RootID, db.WakeOutboxSourceWorkflowNote+":")
	addressedFact := event.WakeKind == db.WakeOutboxKindFact &&
		strings.HasPrefix(event.RootID, "awaited-fact:")
	if event.WakeKind == db.WakeOutboxKindEvent &&
		eventRuleMatchesAddressee(db.EventRule{WakeRole: wakeRecipient(event), Scope: db.EventRuleScopeAddressed}, event) {
		kinds := wakeRuleKinds(event)
		if len(kinds) != 0 {
			return []db.EventRule{{ID: "addressed-obligation", OnKind: kinds[0], WakeRole: wakeRecipient(event), Scope: db.EventRuleScopeAddressed, Enabled: true}}
		}
	}
	if event.WakeTargetRole != "" && (addressedNote || addressedFact) {
		return []db.EventRule{{
			ID: "addressed-obligation", OnKind: event.WakeKind,
			WakeRole: event.WakeTargetRole, Scope: db.EventRuleScopeAddressed,
			Enabled: true,
		}}
	}
	return nil
}
