package cli

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

const (
	// Configuration states, not delivery states: each has its own alert path,
	// so a sender is never told about them as a stuck delivery (#2574).
	messageRecipientUnregisteredReason = "recipient role is not registered; no destination guessed"
	messageRecipientNoSeatReason       = "recipient has no current seat; message remains in inbox"

	// messageDeferralNoticeAfter is how long a message's wake may stay
	// undelivered, measured from the wake row's creation, before its sender
	// (and the [org] held_wake_watcher) gets one system notice saying so and
	// why (#2574). Three minutes (#3136): a hold of a few minutes (a draft, a
	// sign-in dialog) is when a sender would otherwise type into the pane by
	// hand, and the per-row stamp keeps it to one notice however long it lasts.
	messageDeferralNoticeAfter = 3 * time.Minute
	// messageDeferralNoticeMaxAge bounds the notice to rows younger than this.
	// The first daemon after an upgrade would otherwise announce weeks of old
	// backlog at once; a live daemon notices a row long before it is this old.
	messageDeferralNoticeMaxAge = 24 * time.Hour

	// messageNoTurnNoticeAfter is how long a delivered pane wake may sit with
	// no new turn started on the recipient's agent before its sender and
	// [org] held_wake_watcher are told once for that status_since episode.
	messageNoTurnNoticeAfter = 10 * time.Minute
	// messageNoTurnNoticeMaxAge bounds the no-turn scan to recently delivered
	// rows so older history is never re-announced.
	messageNoTurnNoticeMaxAge = 24 * time.Hour
	// messageNoTurnCheckInterval caps the no-turn scan to at most once a
	// minute per store inside the wake drain.
	messageNoTurnCheckInterval = time.Minute

	// Momentary delivery states: the seat exists and is reachable in
	// principle, but its pane cannot take a wake right now. A wake held for one
	// of these past seatWakeStallAfter escalates to the seat's org parent
	// (#3009), because the seat itself cannot be told.
	messageRecipientStateUnavailableReason = "recipient state unavailable; notification deferred"
	messageRecipientUnboundReason          = "recipient is offline or its binding is unresolved"
	messageRecipientNotDeliverablePrefix   = "recipient activity is not safely deliverable"

	// seatWakeStallAfter is how long a seat wake that carries no inbox message
	// may wait in a momentary state before its seat's parent is told (#3009).
	// It stays 15 minutes when the sender notice moved to three (#3136): no
	// sender waits on these wakes (awaited facts, events), and the notice
	// pages a coordinator about a stalled seat, a different signal.
	seatWakeStallAfter = 15 * time.Minute
)

type messageRecipientStatus struct {
	state  org.LifecycleState
	reason string
	// skipRestOfPass marks an undeliverable result that comes from the
	// recipient's configuration or its seat's runtime kind rather than a
	// momentary state, so one drain pass skips the recipient's remaining
	// groups instead of probing each again (#2812). Skipped groups record
	// nothing, so a value that went stale mid-pass costs one pass of delay and
	// never a stale deferral reason or sender notice.
	skipRestOfPass bool
	// routine is the recipient's routine-mail hold (#3239), read from the same
	// org config as the rest of this status.
	routine routineWakePolicy
	// hostBusy is set while more agents are working on this host than
	// [org].max_working_agents allows for starting another one.
	hostBusy bool
}

// Check before claiming. A recipient's activity controls batching, while
// runtime admission still protects drafts, dialogs and operator input.
func messageRecipientReadiness(home string) func(context.Context, string) (messageRecipientStatus, error) {
	return func(ctx context.Context, roleName string) (messageRecipientStatus, error) {
		cfg, err := readinessOrgConfig(ctx, home)
		if err != nil {
			return messageRecipientStatus{}, err
		}
		role, exists := cfg.Role(roleName)
		if !exists {
			return messageRecipientStatus{reason: messageRecipientUnregisteredReason, skipRestOfPass: true}, nil
		}
		if role.Pane == "" {
			return messageRecipientStatus{reason: messageRecipientNoSeatReason, skipRestOfPass: true}, nil
		}
		snapshot, err := readinessSnapshot(ctx, cfg, role)
		if err != nil {
			return messageRecipientStatus{reason: messageRecipientStateUnavailableReason}, nil
		}
		binding, ok := snapshot.PaneBindings[role.Name]
		if !ok || binding.PaneID == "" || binding.Ambiguous {
			return messageRecipientStatus{reason: messageRecipientUnboundReason}, nil
		}
		status := messageRecipientStatus{state: snapshot.States[role.Name].State, routine: newRoutineWakePolicy(cfg, role.Name)}
		status.hostBusy = hostBusy(cfg, snapshot)
		if _, _, remote := cockpit.RemoteBinding(role.Pane); remote {
			// Never typed into a remote pane: the message waits, visibly, for that machine's client.
			status.reason = cockpit.NotificationRemotePending
			status.skipRestOfPass = true
			return status, nil
		}
		switch status.state {
		case org.StateIdle, org.StateWorking:
			// Claude/Codex collect mail from turn hooks, not this transport.
			status.reason = cockpit.NotificationCapability(snapshot.Sessions[role.Name].Agent)
			status.skipRestOfPass = status.reason != ""
		default:
			// Name the observed state: "blocked" (a dialog or question waiting
			// on a human) and "unknown" call for different responses (#3009).
			status.reason = fmt.Sprintf("%s (state %s); notification deferred", messageRecipientNotDeliverablePrefix, orUnknownState(status.state))
		}
		return status, nil
	}
}

// hostBusy counts the working agents of this host; seats of other machines use
// their own memory.
func hostBusy(cfg config.OrgConfig, snapshot org.Snapshot) bool {
	limit := cfg.MaxWorkingAgents()
	if limit <= 0 {
		return false
	}
	working := 0
	for name, live := range snapshot.States {
		role, ok := cfg.Role(name)
		if !ok || live.State != org.StateWorking {
			continue
		}
		if _, _, remote := cockpit.RemoteBinding(role.Pane); !remote {
			working++
		}
	}
	return working > limit
}

func orUnknownState(state org.LifecycleState) org.LifecycleState {
	if strings.TrimSpace(string(state)) == "" {
		return org.StateUnknown
	}
	return state
}

// isSeatWakeStallReason reports whether reason is a momentary delivery state
// rather than a configuration state with its own alert path (unregistered,
// seatless, remote, turn-hook runtime).
func isSeatWakeStallReason(reason string) bool {
	return reason == messageRecipientStateUnavailableReason || reason == messageRecipientUnboundReason ||
		strings.HasPrefix(reason, messageRecipientNotDeliverablePrefix) ||
		strings.HasPrefix(reason, cockpit.NotificationRecipientWaking) ||
		strings.HasPrefix(reason, cockpit.NotificationRecipientWakeFailed) ||
		strings.HasPrefix(reason, cockpit.NotificationRecipientRegistering)
}

type seatWakeStallNotifier interface {
	SendSeatWakeStallNotice(ctx context.Context, wakeIDs []int64, parent string, body func(stamped []int64) string, now time.Time) (bool, error)
}

// noticeStalledSeatWakes tells a seat's org parent, once per HOLD EPISODE,
// that wakes for the seat have waited past seatWakeStallAfter in a momentary
// state (#3009). A row whose inbox message has a role sender is excluded: that
// sender is told instead (noticeDeferredMessages).
//
// An episode starts when the seat's oldest held wake crosses the threshold.
// The notice stamps EVERY held wake of the seat, younger ones included, and
// while any stamped wake is still pending the seat is in the same episode, so
// facts that keep arriving during a long hold add no further notices. The
// episode ends when its wakes leave pending (delivered, superseded, expired).
//
// BEST EFFORT like noticeDeferredMessages: a failure is logged and the rows
// stay unstamped, so the notice is still owed on the next drain.
func noticeStalledSeatWakes(
	ctx context.Context,
	store wakeOutboxStore,
	pending []db.WakeOutboxObligation,
	reasons map[int64]string,
	now time.Time,
	loadOrg func() (config.OrgConfig, error),
	resolve replyWakeDeliveryResolver,
) {
	notifier, ok := store.(seatWakeStallNotifier)
	if !ok {
		return
	}
	type stalledSeat struct {
		ids    []int64
		reason string
		wait   time.Duration
		owed   bool
	}
	stalled := map[string]*stalledSeat{}
	inEpisode := map[string]bool{}
	var order []string
	for _, row := range pending {
		seat := strings.ToLower(strings.TrimSpace(row.TargetRole))
		if seatWakeHasRoleSender(row) {
			continue
		}
		if row.DeferralNoticeAt != "" {
			inEpisode[seat] = true
			continue
		}
		reason, recorded := reasons[row.ID]
		if !recorded {
			reason = row.LastError
		}
		reason = strings.TrimSpace(reason)
		wait, held := seatWakeHeld(row, reason, now)
		if !held {
			continue
		}
		entry := stalled[seat]
		if entry == nil {
			entry = &stalledSeat{}
			stalled[seat] = entry
			order = append(order, seat)
		}
		entry.ids = append(entry.ids, row.ID)
		if wait > seatWakeStallAfter && wait <= messageDeferralNoticeMaxAge {
			entry.owed = true
		}
		if wait >= entry.wait {
			entry.wait, entry.reason = wait, reason
		}
	}
	owed := order[:0]
	for _, seat := range order {
		if stalled[seat].owed && !inEpisode[seat] {
			owed = append(owed, seat)
		}
	}
	order = owed
	if len(order) == 0 {
		return
	}
	if loadOrg == nil && resolve != nil {
		delivery, err := resolve(ctx)
		if err != nil {
			slog.Warn("seat wake stall notice: resolve delivery", "error", err)
			return
		}
		loadOrg = delivery.loadOrg
	}
	if loadOrg == nil {
		return
	}
	cfg, err := loadOrg()
	if err != nil {
		slog.Warn("seat wake stall notice: load org registry", "error", err)
		return
	}
	for _, seat := range order {
		role, registered := cfg.Role(seat)
		if !registered {
			continue
		}
		parent := strings.TrimSpace(role.Parent)
		if parent == "" || strings.EqualFold(parent, role.Name) {
			continue
		}
		if _, registered := cfg.Role(parent); !registered {
			continue
		}
		entry := stalled[seat]
		var stampedIDs []int64
		body := func(stamped []int64) string {
			stampedIDs = stamped
			return seatWakeStallNoticeBody(role.Name, stamped, entry.wait, entry.reason)
		}
		sent, err := notifier.SendSeatWakeStallNotice(ctx, entry.ids, parent, body, now)
		if err != nil {
			slog.Warn("seat wake stall notice failed", "role", role.Name, "parent", parent, "wake_outbox_rows", entry.ids, "error", err)
			continue
		}
		if sent {
			slog.Warn("seat wake stalled; parent notified", "role", role.Name, "parent", parent,
				"wake_outbox_rows", stampedIDs, "waited", entry.wait.Truncate(time.Second).String(), "reason", entry.reason)
		}
	}
}

// seatWakeHeld reports whether a pending, not-yet-noticed row with no role
// sender is held in a momentary state, and how long it has waited. Only a
// wake nobody else hears about counts: one with no inbox message, or whose
// message is a system notification (awaited facts, events) or the seat
// writing to itself. The caller filters role senders and stamped rows.
func seatWakeHeld(row db.WakeOutboxObligation, reason string, now time.Time) (time.Duration, bool) {
	if !isSeatWakeStallReason(reason) {
		return 0, false
	}
	if row.DirectivePhase == db.WakeOutboxDirectivePhaseCompletion || row.DirectivePhase == db.WakeOutboxDirectivePhaseTerminal {
		return 0, false
	}
	createdAt, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
	if err != nil {
		return 0, false
	}
	return now.Sub(createdAt), true
}

// seatWakeHasRoleSender reports whether the row's inbox message was sent by a
// role other than the recipient, whose sender notice (#2574) covers it.
func seatWakeHasRoleSender(row db.WakeOutboxObligation) bool {
	sender := strings.TrimSpace(row.MessageSender)
	return row.MessageID > 0 && sender != "" && sender != db.MessageSystemSender &&
		!strings.EqualFold(sender, strings.TrimSpace(row.TargetRole))
}

func seatWakeStallNoticeBody(seat string, ids []int64, wait time.Duration, reason string) string {
	waited := strings.TrimSuffix(wait.Truncate(time.Minute).String(), "0s")
	return fmt.Sprintf(
		"Wakes for %s have waited %s undelivered (wake rows %s). Current reason: %s. "+
			"They stay queued and are delivered once %s's pane is idle or working; "+
			"if the pane is waiting on a dialog or question, that needs a human.",
		seat, waited, joinWakeIDs(ids), reason, seat)
}

func joinWakeIDs(ids []int64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.FormatInt(id, 10))
	}
	return strings.Join(parts, ", ")
}

// orgSnapshotMemo shares one live org snapshot across the readiness probes of
// one wake drain pass (#2913). Taking a snapshot runs the Herdr client and
// decodes every pane, and a pass used to take one per recipient; most passes
// deliver nothing, so one snapshot answers them all.
//
// Freshness is kept where it matters: a snapshot is reused for at most
// orgSnapshotMemoMaxAge and only for the roster it was taken for, and the
// pass that owns the memo forgets it after every delivery, since typing into
// a pane changes that seat's state, and before its closing recheck of skipped
// recipients, whose whole point is a second look. A failed snapshot is shared
// as well, so a Herdr that times out costs the pass one timeout rather than
// one per recipient.
//
// A role bound to a registered agent is judged on Herdr's agent list alone,
// a third of the pane reads of a full snapshot; the pass keeps the two apart.
//
// cfg is the org config those probes judge a recipient by, nil until one reads
// it. The pass also drops it whenever it reads the event rules again (#3340).
type orgSnapshotMemo struct {
	full, agents orgSnapshotReading
	cfg          *config.OrgConfig
}

type orgSnapshotReading struct {
	members []config.OrgRole
	takenAt time.Time
	snap    org.Snapshot
	err     error
}

// orgSnapshotMemoMaxAge matches the fresh step's interval: no probe reads a
// seat's state older than the delay a newly queued wake already accepts.
const orgSnapshotMemoMaxAge = replyWakeFreshInterval

type orgSnapshotMemoKey struct{}

// withOrgSnapshotMemo hands a pass's memo to the readiness probes it runs
// under ctx. The pass owns the memo and its invalidation; a probe under a
// context without one takes a fresh snapshot each time.
func withOrgSnapshotMemo(ctx context.Context, memo *orgSnapshotMemo) context.Context {
	return context.WithValue(ctx, orgSnapshotMemoKey{}, memo)
}

// forget makes the next probe take a fresh snapshot.
func (m *orgSnapshotMemo) forget() {
	*m = orgSnapshotMemo{}
}

// agentSnapshotter is a provider that can read agent-bound roles without a
// full snapshot.
type agentSnapshotter interface {
	AgentSnapshot(context.Context) (org.Snapshot, error)
}

// readinessOrgConfig reads the org config, once for all probes of a pass.
func readinessOrgConfig(ctx context.Context, home string) (config.OrgConfig, error) {
	memo, _ := ctx.Value(orgSnapshotMemoKey{}).(*orgSnapshotMemo)
	if memo != nil && memo.cfg != nil {
		return *memo.cfg, nil
	}
	cfg, err := messageOrgLoader(home)()
	if err == nil && memo != nil {
		memo.cfg = &cfg
	}
	return cfg, err
}

// readinessSnapshot reads the live state role is judged on.
func readinessSnapshot(ctx context.Context, cfg config.OrgConfig, role config.OrgRole) (org.Snapshot, error) {
	members := loadOrgRoster(ctx, nil, cfg).Members()
	memo, _ := ctx.Value(orgSnapshotMemoKey{}).(*orgSnapshotMemo)
	if memo == nil {
		memo = &orgSnapshotMemo{}
	}
	provider := newOrgProvider(members)
	if provider == nil {
		return org.Snapshot{}, errOrgProviderMissing
	}
	reading, read := &memo.full, provider.Snapshot
	if agents, ok := provider.(agentSnapshotter); ok && cockpit.AgentBinding(role.Pane) {
		reading, read = &memo.agents, agents.AgentSnapshot
	}
	if !reading.takenAt.IsZero() && reflect.DeepEqual(reading.members, members) && time.Since(reading.takenAt) < orgSnapshotMemoMaxAge {
		return reading.snap, reading.err
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snap, err := read(probe)
	// Aged from when the snapshot was read, not from when the probe began.
	*reading = orgSnapshotReading{members: members, takenAt: time.Now(), snap: snap, err: err}
	return snap, err
}

func messageOrgLoader(home string) func() (config.OrgConfig, error) {
	return func() (config.OrgConfig, error) {
		return config.LoadOrg(config.Paths{ConfigFile: resolveConfigFile(home)})
	}
}

// noticeDeferredMessages tells each sender, once, that a message it sent is
// still undelivered and why (#2574), so the sender can ask the recipient's
// coordinator to check a stuck pane if time-sensitive; the [org]
// held_wake_watcher, if set, gets a copy (#3136).
// It issues no read of its own: it filters the drain's pending projection in
// memory, reads the org registry only when some row is owed a notice, and
// writes once per owed row. reasons overrides a row's projected last_error
// with the one this drain pass just recorded. loadOrg is the registry reader
// of a delivery the pass already resolved; when the pass resolved none, the
// notice resolves one itself, and only if a notice is owed.
//
// BEST EFFORT, like recordUnroutableWake: a failure is logged and the notice
// stays owed, because it is stamped in the same transaction that sends it.
func noticeDeferredMessages(
	ctx context.Context,
	store wakeOutboxStore,
	pending []db.WakeOutboxObligation,
	reasons map[int64]string,
	now time.Time,
	loadOrg func() (config.OrgConfig, error),
	resolve replyWakeDeliveryResolver,
) {
	notifier, ok := store.(interface {
		SendMessageDeferralNotice(context.Context, db.MessageDeferralNotice, time.Time) (bool, error)
	})
	if !ok {
		return
	}
	type owedNotice struct {
		row    db.WakeOutboxObligation
		reason string
		wait   time.Duration
	}
	var owed []owedNotice
	for _, row := range pending {
		reason, recorded := reasons[row.ID]
		if !recorded {
			reason = row.LastError
		}
		if wait, ok := messageDeferralNoticeOwed(row, strings.TrimSpace(reason), now); ok {
			owed = append(owed, owedNotice{row: row, reason: strings.TrimSpace(reason), wait: wait})
		}
	}
	if len(owed) == 0 {
		return
	}
	if loadOrg == nil && resolve != nil {
		delivery, err := resolve(ctx)
		if err != nil {
			slog.Warn("message deferral notice: resolve delivery", "error", err)
			return
		}
		loadOrg = delivery.loadOrg
	}
	if loadOrg == nil {
		return
	}
	cfg, err := loadOrg()
	if err != nil {
		slog.Warn("message deferral notice: load org registry", "error", err)
		return
	}
	// Routine mail a coordinator holds on purpose is not late (#3239): its
	// notice clock starts when the hold ends, as a remote coordinator's client
	// only claims it then.
	recipients := make(map[string]bool, len(owed))
	for _, notice := range owed {
		recipients[strings.ToLower(strings.TrimSpace(notice.row.TargetRole))] = true
	}
	var mail []db.WakeOutboxObligation
	for _, row := range pending {
		if row.MessageID > 0 && row.SourceKind == db.WakeOutboxSourceWorkflowNote && recipients[strings.ToLower(strings.TrimSpace(row.TargetRole))] {
			mail = append(mail, row)
		}
	}
	heldUntil, err := routineHeldUntil(mail, func(role string) routineWakePolicy { return newRoutineWakePolicy(cfg, role) })
	if err != nil {
		slog.Warn("message deferral notice: routine mail hold", "error", err)
		return
	}
	rawWatcher := cfg.HeldWakeWatcher()
	watcher := ""
	watcherResolved := false
	for _, notice := range owed {
		if until, held := heldUntil[notice.row.ID]; held && !now.After(until.Add(messageDeferralNoticeAfter)) {
			continue
		}
		sender := strings.TrimSpace(notice.row.MessageSender)
		if _, registered := cfg.Role(sender); !registered {
			continue
		}
		recipient := strings.TrimSpace(notice.row.TargetRole)
		waited := strings.TrimSuffix(notice.wait.Truncate(time.Minute).String(), "0s")
		send := db.MessageDeferralNotice{
			WakeID: notice.row.ID, Sender: sender,
			Body: messageDeferralNoticeBody(notice.row.MessageID, recipient, waited, notice.reason),
		}
		// The watcher is told about other roles' messages only: a sender is
		// already told, and a held wake to the watcher would only queue
		// behind itself. Resolve and warn about an unregistered watcher only
		// when an eligible notice would actually get a copy.
		if rawWatcher != "" && !strings.EqualFold(rawWatcher, sender) && !strings.EqualFold(rawWatcher, recipient) {
			if !watcherResolved {
				watcherResolved = true
				if _, registered := cfg.Role(rawWatcher); registered {
					watcher = rawWatcher
				} else {
					// A typo must not stop the sender's notice: skip only the copy.
					slog.Warn("message deferral notice: [org] held_wake_watcher is not a registered role; no copy sent", "watcher", rawWatcher)
				}
			}
			if watcher != "" {
				send.Watcher = watcher
				send.WatcherBody = heldWakeWatcherNoticeBody(notice.row.MessageID, sender, recipient, waited, notice.reason)
			}
		}
		if _, err := notifier.SendMessageDeferralNotice(ctx, send, now); err != nil {
			slog.Warn("message deferral notice failed",
				"wake_outbox_row", notice.row.ID, "message", notice.row.MessageID, "sender", sender, "error", err)
		}
	}
}

// messageDeferralNoticeOwed reports whether a pending row's sender is owed a
// notice, and how long the row has waited. Only a role-to-other-role message
// qualifies: system notices, self-messages and --fyi mail (nobody waits for
// it) never do, nor does a directive
// whose delivery is already proven. Neither does a row held for a
// configuration state with its own alert path: an unregistered or seatless
// recipient, or a row the drain never evaluated for delivery (no reason
// recorded), which is an unroutable wake recorded by recordUnroutableWake.
func messageDeferralNoticeOwed(row db.WakeOutboxObligation, reason string, now time.Time) (time.Duration, bool) {
	sender := strings.TrimSpace(row.MessageSender)
	if row.MessageID <= 0 || row.MessageFYI || row.DeferralNoticeAt != "" || sender == "" || sender == db.MessageSystemSender ||
		strings.EqualFold(sender, strings.TrimSpace(row.TargetRole)) {
		return 0, false
	}
	if row.DirectivePhase == db.WakeOutboxDirectivePhaseCompletion || row.DirectivePhase == db.WakeOutboxDirectivePhaseTerminal {
		return 0, false
	}
	if reason == "" || reason == messageRecipientUnregisteredReason || reason == messageRecipientNoSeatReason {
		return 0, false
	}
	createdAt, err := time.Parse(time.RFC3339Nano, row.CreatedAt)
	if err != nil {
		return 0, false
	}
	wait := now.Sub(createdAt)
	return wait, wait > messageDeferralNoticeAfter && wait <= messageDeferralNoticeMaxAge
}

func messageDeferralNoticeBody(messageID int64, recipient, waited, reason string) string {
	return fmt.Sprintf(
		"Your message %d to %s has waited %s undelivered. Current reason: %s. "+
			"It stays queued and gitmoot keeps retrying, but a pane can stay stuck; "+
			"if it is time-sensitive, ask %s's coordinator to check the pane.",
		messageID, recipient, waited, reason, recipient)
}

func heldWakeWatcherNoticeBody(messageID int64, sender, recipient, waited, reason string) string {
	return fmt.Sprintf(
		"Message %d from %s to %s has waited %s undelivered. Current reason: %s. "+
			"It stays queued and gitmoot keeps retrying; %s was told.",
		messageID, sender, recipient, waited, reason, sender)
}

type noTurnNoticeStore interface {
	ListRecentDeliveredPaneWakes(ctx context.Context, since, before time.Time) ([]db.DeliveredPaneWake, error)
	GetOrgRolePresence(ctx context.Context, role string) (db.OrgRolePresence, bool, error)
	RoleSentMessageSince(ctx context.Context, role string, minNoteID int64, since time.Time) (bool, error)
	SendMessageNoTurnNotice(ctx context.Context, notice db.MessageNoTurnNotice) (db.NoTurnNoticeResult, error)
}

var noTurnCheckState struct {
	mu   sync.Mutex
	last map[any]time.Time
}

func noTurnCheckDue(store any, now time.Time) bool {
	if store == nil || reflect.ValueOf(store).Kind() != reflect.Pointer {
		return true
	}
	noTurnCheckState.mu.Lock()
	defer noTurnCheckState.mu.Unlock()
	if noTurnCheckState.last == nil {
		noTurnCheckState.last = map[any]time.Time{}
	}
	if prev, ok := noTurnCheckState.last[store]; ok {
		if delta := now.Sub(prev); delta >= 0 && delta < messageNoTurnCheckInterval {
			return false
		}
	}
	noTurnCheckState.last[store] = now
	return true
}

// noticeNoTurnMessages checks recently delivered pane wakes (at most once a
// minute per store) and tells each sender, plus [org] held_wake_watcher, once
// per status_since episode when the recipient's bound agent is not working and
// its status_since is earlier than the submission, unless the role has sent a
// message or run gitmoot since its last status change (proving Herdr's status stale).
//
// It reuses the drain's orgSnapshotMemo in ctx so it adds no Herdr call when
// the drain already probed the snapshot, and is best effort like
// noticeDeferredMessages: a failure is logged and leaves the rows unstamped.
func noticeNoTurnMessages(
	ctx context.Context,
	store wakeOutboxStore,
	now time.Time,
	loadOrg func() (config.OrgConfig, error),
	resolve replyWakeDeliveryResolver,
) {
	notifier, ok := store.(noTurnNoticeStore)
	if !ok || !noTurnCheckDue(store, now) {
		return
	}
	since := now.UTC().Add(-messageNoTurnNoticeMaxAge)
	before := now.UTC().Add(-messageNoTurnNoticeAfter)
	candidates, err := notifier.ListRecentDeliveredPaneWakes(ctx, since, before)
	if err != nil {
		slog.Warn("message no-turn notice: list delivered wakes", "error", err)
		return
	}
	if len(candidates) == 0 {
		return
	}
	if loadOrg == nil && resolve != nil {
		delivery, err := resolve(ctx)
		if err != nil {
			slog.Warn("message no-turn notice: resolve delivery", "error", err)
			return
		}
		loadOrg = delivery.loadOrg
	}
	if loadOrg == nil {
		return
	}
	cfg, err := loadOrg()
	if err != nil {
		slog.Warn("message no-turn notice: load org registry", "error", err)
		return
	}
	byRole := map[string][]db.DeliveredPaneWake{}
	var roles []string
	var minNoteID int64
	for _, row := range candidates {
		key := strings.ToLower(strings.TrimSpace(row.TargetRole))
		if _, seen := byRole[key]; !seen {
			roles = append(roles, key)
		}
		byRole[key] = append(byRole[key], row)
		if row.SourceNoteID > 0 && (minNoteID == 0 || row.SourceNoteID < minNoteID) {
			minNoteID = row.SourceNoteID
		}
	}
	rawWatcher := cfg.HeldWakeWatcher()
	watcher := ""
	watcherResolved := false
	resolveWatcher := func() string {
		if rawWatcher == "" {
			return ""
		}
		if !watcherResolved {
			watcherResolved = true
			if _, registered := cfg.Role(rawWatcher); registered {
				watcher = rawWatcher
			} else {
				slog.Warn("message no-turn notice: [org] held_wake_watcher is not a registered role; no copy sent", "watcher", rawWatcher)
			}
		}
		return watcher
	}
	registered := func(role string) bool {
		_, ok := cfg.Role(role)
		return ok
	}
	for _, roleKey := range roles {
		role, ok := cfg.Role(roleKey)
		if !ok || strings.TrimSpace(role.Pane) == "" {
			continue
		}
		if _, _, remote := cockpit.RemoteBinding(role.Pane); remote {
			continue
		}
		snapshot, err := readinessSnapshot(ctx, cfg, role)
		if err != nil {
			continue
		}
		binding, bound := snapshot.PaneBindings[role.Name]
		if !bound || binding.PaneID == "" || binding.Ambiguous || binding.Unavailable {
			continue
		}
		live, present := snapshot.States[role.Name]
		if !present || live.State == org.StateWorking || live.StatusSince == nil {
			continue
		}
		var stuckIDs []int64
		for _, wake := range byRole[roleKey] {
			// Truncate attemptedAt to milliseconds to match Herdr's unix-ms
			// status_since resolution on the same host.
			if live.StatusSince.Before(wake.AttemptedAt.Truncate(time.Millisecond)) {
				stuckIDs = append(stuckIDs, wake.ID)
			}
		}
		if len(stuckIDs) == 0 {
			continue
		}
		statusName := string(orUnknownState(live.State))
		statusSince := live.StatusSince.UTC()
		active, err := roleActiveSinceStatus(ctx, notifier, role.Name, minNoteID, statusSince)
		if err != nil {
			slog.Warn("message no-turn notice: check role activity", "role", role.Name, "error", err)
			continue
		}
		if active {
			continue
		}
		w := resolveWatcher()
		if strings.EqualFold(w, role.Name) {
			w = ""
		}
		_, err = notifier.SendMessageNoTurnNotice(ctx, db.MessageNoTurnNotice{
			TargetRole: role.Name,
			Episode:    statusSince,
			WakeIDs:    stuckIDs,
			Registered: registered,
			Watcher:    w,
			SenderBody: func(_ string, messageIDs []int64, submittedAt time.Time) string {
				return messageNoTurnSenderNoticeBody(messageIDs, role.Name, submittedAt, statusName, statusSince)
			},
			WatcherBody: func(senders []string, messageIDs []int64, submittedAt time.Time) string {
				return messageNoTurnWatcherNoticeBody(messageIDs, senders, role.Name, submittedAt, statusName, statusSince)
			},
		})
		if err != nil {
			slog.Warn("message no-turn notice failed", "role", role.Name, "wake_outbox_rows", stuckIDs, "error", err)
		}
	}
}

// roleActiveSinceStatus reports whether role has recorded gitmoot activity
// (org_role_presence.last_seen_at or a sent message) strictly after
// statusSince, proving Herdr's status stale.
func roleActiveSinceStatus(ctx context.Context, store noTurnNoticeStore, role string, minNoteID int64, statusSince time.Time) (bool, error) {
	presence, found, err := store.GetOrgRolePresence(ctx, role)
	if err != nil {
		return false, fmt.Errorf("read role presence: %w", err)
	}
	if found {
		if lastSeen, ok := parseOrgPresenceTime(presence.LastSeenAt); ok && lastSeen.After(statusSince) {
			return true, nil
		}
	}
	if minNoteID > 0 {
		sent, err := store.RoleSentMessageSince(ctx, role, minNoteID, statusSince)
		if err != nil {
			return false, fmt.Errorf("read sent messages: %w", err)
		}
		if sent {
			return true, nil
		}
	}
	return false, nil
}

func messageNoTurnSenderNoticeBody(messageIDs []int64, recipient string, submittedAt time.Time, status string, statusSince time.Time) string {
	noun, verb := "message", "was"
	if len(messageIDs) > 1 {
		noun, verb = "messages", "were"
	}
	return fmt.Sprintf(
		"Your %s %s to %s %s handed over at %s, but %s's agent has started no turn since (status: %s since %s). "+
			"It is probably waiting at an open question or dialog; ask %s's coordinator to look at the pane.",
		noun, joinWakeIDs(messageIDs), recipient, verb,
		submittedAt.UTC().Format("2006-01-02 15:04Z"),
		recipient, status, statusSince.UTC().Format("2006-01-02 15:04Z"), recipient)
}

func messageNoTurnWatcherNoticeBody(messageIDs []int64, senders []string, recipient string, submittedAt time.Time, status string, statusSince time.Time) string {
	noun, verb := "Message", "was"
	if len(messageIDs) > 1 {
		noun, verb = "Messages", "were"
	}
	toldVerb := "was"
	if len(senders) > 1 {
		toldVerb = "were"
	}
	return fmt.Sprintf(
		"%s %s from %s to %s %s handed over at %s, but %s's agent has started no turn since (status: %s since %s). "+
			"It is probably waiting at an open question or dialog; %s's coordinator should look at the pane. %s %s told.",
		noun, joinWakeIDs(messageIDs), strings.Join(senders, ", "), recipient, verb,
		submittedAt.UTC().Format("2006-01-02 15:04Z"),
		recipient, status, statusSince.UTC().Format("2006-01-02 15:04Z"),
		recipient, strings.Join(senders, ", "), toldVerb)
}
