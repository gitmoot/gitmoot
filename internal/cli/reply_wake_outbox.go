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

	"github.com/gitmoot/gitmoot/internal/cockpit"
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
	board func(context.Context, []db.WakeOutboxObligation, replyWakeDelivery) error
	// loadOrg reads the org registry; a deferral notice goes only to a sender
	// that is a registered role (#2574). Nil sends no notice.
	loadOrg func() (config.OrgConfig, error)
	// ownerGram, when set, delivers wakes addressed to the owner role as Herdr
	// Grams instead of through rules and panes (owner_gram.go).
	ownerGram ownerGramSender
	// massMail spreads out the turns that one mail to many seats starts.
	massMail *massMailPacer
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
	GetWakeOutbox(ctx context.Context, id int64) (db.WakeOutboxEntry, error)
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

func handoffReminder(row db.WakeOutboxObligation) bool {
	return row.MessageKind == "handoff_check" || row.MessageKind == "handoff_request"
}

func wakeOutboxGroupKey(entry db.WakeOutboxObligation) (string, error) {
	key := strings.ToLower(strings.TrimSpace(entry.TargetRole)) + "\x00" + entry.CoalesceKey
	if handoffReminder(entry) {
		key += "\x00handoff"
	}
	if entry.SourceKind == db.WakeOutboxSourceBoard {
		epoch, _, _ := strings.Cut(entry.SourceID, ":")
		return key + "\x00board:" + epoch, nil
	}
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
// drains. A full pass and a fresh step each build their own.
type replyWakeDrainPass struct {
	store   wakeOutboxStore
	hold    time.Duration
	resolve replyWakeDeliveryResolver
	// delivery is the event rules and sink the pass sorts its groups with, nil
	// until the next batch has to read them. Most groups are not due or not
	// deliverable, so they share one read (#3340); a claim never does, see
	// drainGroup.
	delivery *replyWakeDelivery
	// Tracks whether this pass changed any outbox row: an aged-attempt expiry,
	// an Owner Gram claim, a group claim or an undeliverable expiry (#2817).
	// Every other branch is a read, so
	// when nothing changed the pass's opening projection still describes the
	// store exactly, and the closing health pass can reuse it instead of
	// issuing the same query a second time (#1758).
	mutated bool
	// rows holds every row this pass put in a batch, by id, so a deferral can
	// read a row's age without another query (#2817).
	rows map[int64]db.WakeOutboxObligation
	// expire nominates the rows fresh probes in this pass found past
	// replyWakeUndeliverableExpiry, and expireRecipient each one's probed
	// recipient. flushExpiry decides them all at once from one registry
	// snapshot, so each sender gets one notice per pass (#2817).
	expire          []db.WakeExpiry
	expireRecipient map[int64]string
	// recheckExpireOnly holds, per recipient, rows with no current wake route
	// whose group reused a cached probe result. Like recheck they wait for one
	// fresh probe; unlike recheck that probe may only expire them, because a
	// routeless row records no deferral reason (#2817).
	recheckExpireOnly map[string][]int64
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
	// snapshots is the org snapshot this pass's readiness probes share
	// (#2913); probes reach it through the context the pass hands them
	// (withOrgSnapshotMemo). The pass forgets it after each delivery and
	// before its closing recheck.
	snapshots *orgSnapshotMemo
	// emitted holds, per recipient, the surviving row of each wake this pass
	// handed to the sink, and claimed every row it did so with. joinWoken uses
	// them to give a woken recipient its waiting --fyi mail.
	emitted map[string][]int64
	claimed map[int64]bool
	// paced holds the rows this pass left pending for the mass-mail pacer.
	paced map[int64]bool
}

// newReplyWakeDrainPass starts a pass. A non-positive hold falls back to the
// default rather than delivering with no hold at all, so a misread config
// cannot turn every burst back into one wake per note.
func newReplyWakeDrainPass(store wakeOutboxStore, hold time.Duration, resolve replyWakeDeliveryResolver) *replyWakeDrainPass {
	if hold <= 0 {
		hold = replyWakeCoalescingWindow
	}
	return &replyWakeDrainPass{
		store:             store,
		hold:              hold,
		resolve:           resolve,
		deferredReasons:   make(map[int64]string),
		rows:              make(map[int64]db.WakeOutboxObligation),
		skipped:           make(map[string]messageRecipientStatus),
		recheck:           make(map[string][]int64),
		recheckReady:      make(map[string]func(context.Context, string) (messageRecipientStatus, error)),
		expireRecipient:   make(map[int64]string),
		recheckExpireOnly: make(map[string][]int64),
		snapshots:         &orgSnapshotMemo{},
		emitted:           make(map[string][]int64),
		claimed:           make(map[int64]bool),
		paced:             make(map[int64]bool),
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
	var untried, tried, boards []string
	for key, items := range groups {
		if items[0].SourceKind == db.WakeOutboxSourceBoard {
			boards = append(boards, key)
		} else if slices.ContainsFunc(items, wakeOutboxRowUntried) {
			untried = append(untried, key)
		} else {
			tried = append(tried, key)
		}
	}
	sort.Strings(untried)
	sort.Strings(tried)
	sort.Strings(boards)
	return groups, append(append(untried, tried...), boards...), nil
}

// drainReplyWakeOutboxWithHealth is a store-global daemon operation. It
// deliberately reads durable work before resolving delivery: unreadable outbox
// state and an empty outbox therefore cannot collapse into the same result.
//
// `hold` is how long a pending group waits after its OLDEST row before the
// whole due group is delivered as one wake. A non-positive value falls back to
// the default (newReplyWakeDrainPass).
func drainReplyWakeOutboxWithHealth(ctx context.Context, store wakeOutboxStore, now time.Time, hold time.Duration, resolve replyWakeDeliveryResolver) (replyWakeOutboxHealth, error) {
	if store == nil {
		return replyWakeOutboxHealth{}, errors.New("wake outbox store is required")
	}
	pass := newReplyWakeDrainPass(store, hold, resolve)
	ctx = withOrgSnapshotMemo(ctx, pass.snapshots)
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
	// A delivery failure whose outcome the sink recorded belongs to its
	// recipient: later groups still run, and the failures are returned once the
	// pass has finished its groups. Any other error (a lost outcome write, store,
	// resolver, parse) still ends the pass at once.
	var emitErrs []error
	for _, key := range keys {
		if err := pass.drainGroup(ctx, groups[key], false, now); err != nil {
			var recorded wakeOutcomeRecordedError
			if !errors.As(err, &recorded) {
				return replyWakeOutboxHealth{}, err
			}
			emitErrs = append(emitErrs, err)
		}
	}
	if err := pass.joinWoken(ctx, groups, keys, now); err != nil {
		var recorded wakeOutcomeRecordedError
		if !errors.As(err, &recorded) {
			return replyWakeOutboxHealth{}, err
		}
		emitErrs = append(emitErrs, err)
	}
	if err := pass.confirmRecheck(ctx, now); err != nil {
		return replyWakeOutboxHealth{}, err
	}
	if err := pass.flushExpiry(ctx); err != nil {
		return replyWakeOutboxHealth{}, err
	}
	if len(emitErrs) > 0 {
		return replyWakeOutboxHealth{}, errors.Join(emitErrs...)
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
	noticeStalledSeatWakes(ctx, store, current.Pending, pass.deferredReasons, now, pass.orgLoader, resolve)
	return classifyWakeOutboxObligations(ctx, store, current, attemptedBefore, now, pass.hold, pass.resolveDelivery, pass.skipped, pass.paced)
}

// resolveDelivery reads a fresh delivery and drops the remembered org config,
// so a fresh delivery is judged on a fresh config too.
func (p *replyWakeDrainPass) resolveDelivery(ctx context.Context) (replyWakeDelivery, error) {
	delivery, err := p.resolve(ctx)
	if err != nil {
		return replyWakeDelivery{}, err
	}
	p.snapshots.cfg = nil
	return delivery, nil
}

// currentDelivery returns the delivery the pass shares, and whether this call
// had to read it.
func (p *replyWakeDrainPass) currentDelivery(ctx context.Context) (replyWakeDelivery, bool, error) {
	if p.delivery != nil {
		return *p.delivery, false, nil
	}
	delivery, err := p.resolveDelivery(ctx)
	if err != nil {
		return replyWakeDelivery{}, false, fmt.Errorf("resolve wake outbox delivery: %w", err)
	}
	p.delivery = &delivery
	return delivery, true, nil
}

// drainGroup delivers, holds or defers one group's pending rows, in batches.
// joining delivers without a hold: the recipient was woken already.
func (p *replyWakeDrainPass) drainGroup(ctx context.Context, items []db.WakeOutboxObligation, joining bool, now time.Time) error {
	if items[0].SourceKind == db.WakeOutboxSourceBoard {
		// Never render these as mail or pass them to observer rules. Both
		// the full and fresh drains must use the same local-only admission.
		p.delivery = nil
		delivery, err := p.resolveDelivery(ctx)
		if err != nil || delivery.board == nil {
			return err
		}
		p.mutated = true
		defer p.snapshots.forget()
		return delivery.board(ctx, items, delivery)
	}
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
		for _, entry := range batch {
			p.rows[entry.ID] = entry
		}
		event, err := wakeOutboxEvent(batch, now)
		if err != nil {
			return err
		}
		// Authorization is deliberately batch-scoped and pre-claim. A rule
		// removed while an earlier synchronous batch is delivering cannot
		// authorize this later claim, and no post-claim rule read can strand
		// attempted rows on a routing-store failure. A batch that got as far as
		// its claim on a shared delivery is therefore evaluated again on one
		// read for it alone.
		delivery, fresh, err := p.currentDelivery(ctx)
		if err != nil {
			return err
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
		if handoffReminder(batch[0]) && status.reason == "" && (status.state != org.StateIdle || status.hostBusy) {
			// No timeout releases a reminder into an ongoing turn. Do not
			// cache this reason across the recipient's other groups.
			break
		}
		recipientHold := p.hold
		if status.state == org.StateIdle || groupClaimed || joining || status.reason != "" {
			recipientHold = 0
		}
		matchingRules := matchingWakeRules(delivery.rules, event)
		if batch[0].SourceKind == db.WakeOutboxSourceEvent {
			batch, event, matchingRules, err = authorizedMessageEventBatch(delivery.rules, batch, event, now, recipientHold)
			if err != nil {
				return err
			}
		}
		if !groupClaimed && !joining && status.reason == "" {
			// Routine mail to a coordinator waits even for an idle seat
			// (#3239), and --fyi mail for the next turn of any seat; a member
			// that must wake at once releases the group.
			recipientHold = max(recipientHold, status.routine.hold(items, status.state == org.StateWorking))
		}
		if len(matchingRules) == 0 {
			// Pending remains an explicit never-attempted state. A rule added
			// later can deliver the same batch; nothing is silently erased.
			// A recipient that is gone still expires (#2817): with no route
			// the wake could never be delivered anyway.
			if expirableWakeReason(status.reason) {
				ids := make([]int64, 0, len(batch))
				for _, entry := range batch {
					ids = append(ids, entry.ID)
				}
				if cached {
					p.recheckExpireOnly[recipient] = append(p.recheckExpireOnly[recipient], ids...)
				} else {
					p.queueExpiry(recipient, ids, status.reason, now)
				}
			}
			start = end
			continue
		}
		inboxWakeDetail(ctx, p.store, batch, &event)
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
			// Nor is a new reason recorded on a shared read: it can be out of
			// date, and it can send the sender's one notice.
			if !fresh && slices.ContainsFunc(batch, func(row db.WakeOutboxObligation) bool { return row.LastError != status.reason }) {
				p.delivery = nil
				continue
			}
			if err := p.deferRows(ctx, recipient, ids, status.reason, now); err != nil {
				return err
			}
			start = end
			continue
		}
		if now.UTC().Before(startedAt.Add(recipientHold)) {
			break
		}
		var turn massMailTurn
		if !groupClaimed && !joining {
			turn, err = delivery.massMail.turn(ctx, items, status, now)
			if err != nil {
				return err
			}
			if turn.wait {
				for _, entry := range items {
					p.paced[entry.ID] = true
				}
				break
			}
		}
		if !fresh {
			p.delivery = nil
			continue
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
			for _, id := range ids {
				p.claimed[id] = true
			}
			event.WakeOutboxIDs = ids
			err := emitReplyWakeOutboxEvent(ctx, delivery.sink, event, matchingRules)
			if delivery.massMail != nil {
				outcome, readErr := p.store.GetWakeOutbox(ctx, ids[0])
				if readErr != nil {
					// Unknown outcome: the slot counts as used.
					outcome.State = db.WakeOutboxStateDeliveryUnknown
				}
				delivery.massMail.settle(items, turn, outcome, now)
			}
			// A delivery changes its seat's state; later probes look again.
			p.snapshots.forget()
			// It can also take long enough for the rules to change.
			p.delivery = nil
			if err != nil {
				return fmt.Errorf("emit claimed %s wake: %w", event.WakeKind, err)
			}
			role := strings.ToLower(strings.TrimSpace(batch[0].TargetRole))
			p.emitted[role] = append(p.emitted[role], ids[0])
			logWakeDeliveredAfterDeferral(recipient, batch, now)
		}
		start = end
	}
	return nil
}

// joinWoken delivers the groups that hold only --fyi mail for a recipient this
// pass has just woken for another reason.
func (p *replyWakeDrainPass) joinWoken(ctx context.Context, groups map[string][]db.WakeOutboxObligation, keys []string, now time.Time) error {
	var errs []error
	for _, key := range keys {
		items := groups[key]
		if p.claimed[items[0].ID] || !onlyFYI(items) {
			continue
		}
		woken, err := p.woken(ctx, items[0].TargetRole)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !woken {
			continue
		}
		if err := p.drainGroup(ctx, items, true, now); err != nil {
			errs = append(errs, err)
			var recorded wakeOutcomeRecordedError
			if !errors.As(err, &recorded) {
				break
			}
		}
	}
	return errors.Join(errs...)
}

// woken reports whether this pass delivered a wake to role. The sink also
// returns without error when the recipient put the notification off, so only
// the recorded outcome tells.
func (p *replyWakeDrainPass) woken(ctx context.Context, role string) (bool, error) {
	for _, id := range p.emitted[strings.ToLower(strings.TrimSpace(role))] {
		entry, err := p.store.GetWakeOutbox(ctx, id)
		if err != nil {
			return false, err
		}
		if entry.State == db.WakeOutboxStateDelivered {
			return true, nil
		}
	}
	return false, nil
}

// confirmRecheck probes each recipient whose later groups reused a skipped
// result once more, and records their deferral reason only if it still holds.
func (p *replyWakeDrainPass) confirmRecheck(ctx context.Context, now time.Time) error {
	recipients := slices.Collect(maps.Keys(p.recheck))
	for recipient := range p.recheckExpireOnly {
		if _, ok := p.recheck[recipient]; !ok {
			recipients = append(recipients, recipient)
		}
	}
	if len(recipients) > 0 {
		// The recheck exists to look again, so it never reuses the pass snapshot.
		p.snapshots.forget()
	}
	slices.Sort(recipients)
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
		if err := p.deferRows(ctx, recipient, p.recheck[recipient], status.reason, now); err != nil {
			return err
		}
		p.queueExpiry(recipient, p.recheckExpireOnly[recipient], status.reason, now)
	}
	return nil
}

// replyWakeUndeliverableExpiry bounds how long a wake waits for a recipient
// that is not registered, or has no seat (#2817). Those are configuration
// states, not momentary ones: re-probing such a row every pass for weeks only
// fed the drain's health error. The message stays in the recipient's inbox, so
// a role registered again later still reads it; only the wake stops.
const replyWakeUndeliverableExpiry = 7 * 24 * time.Hour

// expirableWakeReason reports a probe reason that is a configuration state a
// wake may expire on (#2817), rather than a momentary one.
func expirableWakeReason(reason string) bool {
	return reason == messageRecipientUnregisteredReason || reason == messageRecipientNoSeatReason
}

// queueExpiry adds the rows of ids older than replyWakeUndeliverableExpiry to
// this pass's expiry when reason, from a fresh probe, is expirable, and
// returns the rest. Callers pass only a fresh probe's reason, never one reused
// from an earlier group (#2812).
func (p *replyWakeDrainPass) queueExpiry(recipient string, ids []int64, reason string, now time.Time) []int64 {
	if len(ids) == 0 || !expirableWakeReason(reason) {
		return ids
	}
	if _, ok := p.store.(wakeOutboxExpirer); !ok {
		return ids
	}
	var keep []int64
	for _, id := range ids {
		if !wakeRowOlderThan(p.rows[id], now, replyWakeUndeliverableExpiry) {
			keep = append(keep, id)
			continue
		}
		if _, queued := p.expireRecipient[id]; !queued {
			p.expire = append(p.expire, db.WakeExpiry{ID: id})
			p.expireRecipient[id] = recipient
		}
	}
	return keep
}

// deferRows records why a freshly probed recipient cannot take ids now. Rows
// past replyWakeUndeliverableExpiry for an unregistered or seatless recipient
// are queued for flushExpiry instead.
func (p *replyWakeDrainPass) deferRows(ctx context.Context, recipient string, ids []int64, reason string, now time.Time) error {
	recorder, ok := p.store.(interface {
		DeferMessageNotifications(context.Context, []int64, string) error
		DeferRemoteNotifications(context.Context, []int64, string, time.Time) (map[int64]string, error)
	})
	if !ok {
		return nil
	}
	keep := p.queueExpiry(recipient, ids, reason, now)
	if len(keep) == 0 {
		return nil
	}
	var clientReasons map[int64]string
	if reason == cockpit.NotificationRemotePending {
		var err error
		if clientReasons, err = recorder.DeferRemoteNotifications(ctx, keep, reason, now.Add(-hubMailStallAfter)); err != nil {
			return err
		}
	} else if err := recorder.DeferMessageNotifications(ctx, keep, reason); err != nil {
		return err
	}
	var changed []int64
	for _, id := range keep {
		if clientReason := clientReasons[id]; clientReason != "" && clientReason != reason {
			p.deferredReasons[id] = clientReason
			continue
		}
		if p.rows[id].LastError != reason {
			changed = append(changed, id)
		}
		p.deferredReasons[id] = reason
	}
	// The reason is logged once per change, not once per pass, and the row
	// keeps it in last_error until delivery (#3009).
	if len(changed) > 0 {
		slog.Info("seat wake deferred", "role", recipient, "wake_outbox_rows", changed, "reason", reason)
	}
	return nil
}

// logWakeDeliveredAfterDeferral records, once a claimed batch's wake has been
// emitted, why it had waited: the claim ends the rows' pending state, so the
// deferral reason they carried is otherwise gone (#3009).
func logWakeDeliveredAfterDeferral(recipient string, batch []db.WakeOutboxObligation, now time.Time) {
	var deferred []int64
	reason := ""
	oldest := time.Time{}
	for _, entry := range batch {
		if strings.TrimSpace(entry.LastError) == "" {
			continue
		}
		deferred = append(deferred, entry.ID)
		reason = entry.LastError
		if created, err := time.Parse(time.RFC3339Nano, entry.CreatedAt); err == nil && (oldest.IsZero() || created.Before(oldest)) {
			oldest = created
		}
	}
	if len(deferred) == 0 {
		return
	}
	waited := ""
	if !oldest.IsZero() {
		waited = now.Sub(oldest).Truncate(time.Second).String()
	}
	slog.Info("seat wake emitted after deferral", "role", recipient, "wake_outbox_rows", deferred, "waited", waited, "last_reason", reason)
}

type wakeOutboxExpirer interface {
	ExpireUndeliverableWakeOutbox(context.Context, []db.WakeExpiry, func(string) bool, func(string, []db.ExpiredWake) string) ([]db.ExpiredWake, error)
}

// flushExpiry ends every row this pass queued for expiry in ONE store
// transaction, so each registered sender gets at most one notice per pass
// (#2817).
//
// A probe only nominates a row. The decision is made here, from ONE registry
// snapshot read at flush time: a row expires only if that snapshot still has
// its recipient unregistered or without a seat, and the reason recorded is the
// snapshot's, never an earlier probe's. Anything that changed since the probe
// (a role registered or seated again) therefore keeps the row pending, as on
// base. When the registry cannot be read nothing is expired or rewritten; the
// next pass tries again.
func (p *replyWakeDrainPass) flushExpiry(ctx context.Context) error {
	if len(p.expire) == 0 {
		return nil
	}
	expirer, ok := p.store.(wakeOutboxExpirer)
	if !ok {
		return nil
	}
	cfg, err := p.loadOrgForExpiry()
	if err != nil {
		slog.Warn("wake expiry: load org registry; rows stay pending", "rows", len(p.expire), "error", err)
		return nil
	}
	// An empty registry is not evidence that a recipient is unregistered:
	// LoadOrg reads a missing config.toml as one with no roles, so a file
	// briefly absent at flush would terminalize every nominated wake, and
	// restoring the file would not bring them back (#2849). Expiry needs a
	// registry that names at least one role.
	if !cfg.Enabled() {
		slog.Warn("wake expiry: org registry has no roles; rows stay pending", "rows", len(p.expire))
		return nil
	}
	current := make([]db.WakeExpiry, 0, len(p.expire))
	for _, row := range p.expire {
		reason := undeliverableInRegistry(cfg, p.expireRecipient[row.ID])
		if reason == "" {
			p.deferredReasons[row.ID] = ""
			continue
		}
		current = append(current, db.WakeExpiry{ID: row.ID, Reason: wakeExpiryReason(reason)})
	}
	if len(current) == 0 {
		return nil
	}
	registered := func(role string) bool {
		_, exists := cfg.Role(role)
		return exists
	}
	expired, err := expirer.ExpireUndeliverableWakeOutbox(ctx, current, registered, wakeExpiryNoticeBody)
	if err != nil {
		return err
	}
	if len(expired) > 0 {
		p.mutated = true
	}
	return nil
}

// undeliverableInRegistry is the expirable reason cfg gives for recipient,
// decided the same way messageRecipientReadiness decides it, or "" when cfg
// has the role registered with a seat.
func undeliverableInRegistry(cfg config.OrgConfig, recipient string) string {
	role, exists := cfg.Role(recipient)
	switch {
	case !exists:
		return messageRecipientUnregisteredReason
	case role.Pane == "":
		return messageRecipientNoSeatReason
	default:
		return ""
	}
}

func (p *replyWakeDrainPass) loadOrgForExpiry() (config.OrgConfig, error) {
	if p.orgLoader == nil {
		return config.OrgConfig{}, errors.New("no org registry reader resolved this pass")
	}
	return p.orgLoader()
}

// wakeRowOlderThan reports a row created more than bound before now. An
// unparseable or missing created_at is never old: expiry fails closed.
func wakeRowOlderThan(row db.WakeOutboxObligation, now time.Time, bound time.Duration) bool {
	createdAt, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
	return err == nil && now.UTC().Sub(createdAt) > bound
}

// wakeExpiryReason is the cause recorded on an expired row; the store adds
// db.WakeExpiredReasonPrefix.
func wakeExpiryReason(reason string) string {
	return fmt.Sprintf("not delivered for %d days; %s", int(replyWakeUndeliverableExpiry/(24*time.Hour)), reason)
}

// wakeExpiryNoticeBody is the one notice a sender gets when the wakes for its
// messages stop (#2817). It claims only what expiry checked: each wake's age
// and its recipient's state at this pass.
func wakeExpiryNoticeBody(_ string, wakes []db.ExpiredWake) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Gitmoot stopped waking the recipient of %d message(s) you sent: each wake was at least %d days old and its recipient still cannot take one. Each message remains available in its recipient's inbox; nothing is resent.",
		len(wakes), int(replyWakeUndeliverableExpiry/(24*time.Hour)))
	for _, wake := range wakes {
		fmt.Fprintf(&b, "\n- message %d to %s: %s", wake.MessageID, wake.TargetRole, wake.Reason)
	}
	return b.String()
}

// replyWakeFreshInterval is how often the drain loop looks for newly queued
// wakes between full passes (#2830).
const replyWakeFreshInterval = 2 * time.Second

// replyWakeFreshWatch lets a newly queued wake skip the backlog (#2830). A
// full pass walks every pending group, most of them for recipients that cannot
// take a wake, and took about a minute on the live fleet. Between full passes
// the drain loop runs a fresh step every interval that drains only the groups
// holding a pending row queued after the watch. The step shares no state with
// full passes: a group it holds back or defers, or fails to deliver, is simply
// visited by the next full pass, which orders it ahead of the tried backlog.
type replyWakeFreshWatch struct {
	// after is the newest outbox row id a full pass or fresh step has read.
	after    int64
	interval time.Duration
}

// freshWakeOutboxStore is the read surface of a fresh step. Its first two
// reads are a MAX(id) and a rowid range, so a step that finds nothing new
// costs one indexed query.
type freshWakeOutboxStore interface {
	LatestWakeOutboxID(ctx context.Context) (int64, error)
	ListPendingWakeOutboxRoles(ctx context.Context, afterID, throughID int64) (map[int64]string, error)
	ListWakeOutboxObligationsForRole(ctx context.Context, role string, attemptedBefore time.Time) (db.WakeOutboxObligationProjection, error)
}

// mark moves the watch past the rows a full pass is about to read. The pass
// reads its own outbox after this, so a row queued in between is seen by both
// at worst. An unreadable watermark leaves the watch where it was: the pass's
// own read reports the fault.
func (w *replyWakeFreshWatch) mark(ctx context.Context, store wakeOutboxStore) {
	source, ok := store.(freshWakeOutboxStore)
	if !ok {
		return
	}
	if latest, err := source.LatestWakeOutboxID(ctx); err == nil {
		w.after = max(w.after, latest)
	}
}

// drainFreshReplyWakeOutbox is the drain loop's step between full passes. It
// drains, with the full pass's per-group logic, every group holding a pending
// row queued after watch.after, then moves the watch past those rows. It
// grades nothing: health, aged-attempt expiry and sender notices stay with
// full passes. It never touches owner rows, whatever the Gram sender or the
// resolver says: owner wakes stay on the full pass's Owner Gram path. A failed
// group does not stop the others; the caller logs the joined error.
func drainFreshReplyWakeOutbox(ctx context.Context, store wakeOutboxStore, hold time.Duration, resolve replyWakeDeliveryResolver, watch *replyWakeFreshWatch) error {
	source, ok := store.(freshWakeOutboxStore)
	if !ok || resolve == nil {
		return nil
	}
	latest, err := source.LatestWakeOutboxID(ctx)
	if err != nil {
		return fmt.Errorf("read wake outbox watermark: %w", err)
	}
	if latest <= watch.after {
		return nil
	}
	// Read after the watermark, so every row the step takes was created no
	// later than now.
	now := time.Now().UTC()
	fresh, err := source.ListPendingWakeOutboxRoles(ctx, watch.after, latest)
	if err != nil {
		return fmt.Errorf("read fresh wake outbox rows: %w", err)
	}
	// Advance before draining: a group that fails here is retried by the
	// next full pass, not by every step.
	watch.after = latest
	roles := make([]string, 0, len(fresh))
	for _, role := range fresh {
		role = strings.ToLower(strings.TrimSpace(role))
		if role != orgChartRootRole {
			roles = append(roles, role)
		}
	}
	slices.Sort(roles)
	roles = slices.Compact(roles)
	pass := newReplyWakeDrainPass(store, hold, resolve)
	ctx = withOrgSnapshotMemo(ctx, pass.snapshots)
	attemptedBefore := now.Add(-replyWakeAttemptedUnknownAfter)
	var errs []error
	for _, role := range roles {
		projection, err := source.ListWakeOutboxObligationsForRole(ctx, role, attemptedBefore)
		if err != nil {
			errs = append(errs, fmt.Errorf("read %s wake outbox obligations: %w", role, err))
			continue
		}
		groups, keys, err := groupWakeOutboxObligations(projection.Pending)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, key := range keys {
			items := groups[key]
			if !slices.ContainsFunc(items, func(row db.WakeOutboxObligation) bool {
				_, queued := fresh[row.ID]
				return queued
			}) {
				continue
			}
			if err := pass.drainGroup(ctx, items, false, now); err != nil {
				errs = append(errs, err)
				// Same boundary as the full pass: only a recorded
				// recipient-local failure lets the step continue; anything
				// else leaves the remaining groups pending for the full pass.
				var recorded wakeOutcomeRecordedError
				if !errors.As(err, &recorded) {
					return errors.Join(errs...)
				}
			}
		}
		if err := pass.joinWoken(ctx, groups, keys, now); err != nil {
			errs = append(errs, err)
			var recorded wakeOutcomeRecordedError
			if !errors.As(err, &recorded) {
				return errors.Join(errs...)
			}
		}
	}
	if err := pass.confirmRecheck(ctx, now); err != nil {
		// As in the full pass: an unconfirmed recheck leaves nominations
		// that a failed probe never re-examined, so nothing is expired.
		return errors.Join(append(errs, err)...)
	}
	errs = append(errs, pass.flushExpiry(ctx))
	return errors.Join(errs...)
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
	return classifyWakeOutboxObligations(ctx, store, obligations, attemptedBefore, now, hold, resolve, nil, nil)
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
	paced map[int64]bool,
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
	// The routine hold is decided per group, as drainGroup decides it.
	groups, _, err := groupWakeOutboxObligations(obligations.Pending)
	if err != nil {
		return replyWakeOutboxHealth{}, err
	}
	groupHold := make(map[string]time.Duration, len(groups))
	recipientStates := known
	if recipientStates == nil {
		recipientStates = make(map[string]messageRecipientStatus)
	}
	for _, obligation := range obligations.Pending {
		if obligation.SourceKind == db.WakeOutboxSourceBoard {
			// Optional board work has its own pending reason and expiry.
			health.held++
			continue
		}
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
					if handoffReminder(obligation) && status.reason == "" && (status.state != org.StateIdle || status.hostBusy) {
						health.held++
						continue
					}
					if status.state == org.StateIdle || status.reason != "" {
						rowHold = 0
					}
					if status.reason == "" {
						routineHold, known := groupHold[key]
						if !known {
							routineHold = status.routine.hold(groups[key], status.state == org.StateWorking)
							groupHold[key] = routineHold
						}
						rowHold = max(rowHold, routineHold)
					}
				}
			}
			if paced[obligation.ID] || rowHold > 0 && now.UTC().Before(createdAt.Add(rowHold)) {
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
	if obligation.SourceKind == db.WakeOutboxSourceBoard {
		return pendingWakeDeliverable, events.Event{}, nil
	}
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
	{sourceKind: db.WakeOutboxSourceBoard, wakeKind: db.WakeOutboxKindBoard},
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
			from, to, _, text, parsed := workflow.ParseOrgDirectiveNote(detail)
			if parsed && strings.TrimSpace(text) != "" {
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
			// Completion can mean transport delivery alone, not a seat ACK.
			// Both open phases need the same fresh lookup, never an instruction
			// inferred from the preview or from a stale phase.
			open := oldest.DirectivePhase == db.WakeOutboxDirectivePhaseAcknowledgment ||
				oldest.DirectivePhase == db.WakeOutboxDirectivePhaseCompletion
			if open && parsed && to == role && from == oldest.MessageSender &&
				oldest.MessageKind == "directive" && !oldest.MessageFYI && !oldest.DirectiveParked &&
				oldest.MessageID > 0 && oldest.MessageID == oldest.MessageThreadID {
				event.PendingDirectiveID = oldest.MessageID
			}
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
		if handoffReminder(oldest) {
			event.Cause = "handoff_followup"
		}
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
			if payload.State == db.ReviewPolicyRefusedNoticeState {
				details = append(details, db.ReviewPolicyRefusalNotice(payload.SubjectKey, payload.JobID))
				continue
			}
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
		event.Cause = awaitedFactWakeCause(payload.State)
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
