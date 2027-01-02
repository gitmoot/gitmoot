package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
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
	blockedRoleWakeInterval    = time.Minute
	blockedRoleSnapshotTimeout = 5 * time.Second
	directiveTTLSweepLimit     = 200
	// A blocked task gets a finite alert ladder independent of disposal. The
	// third nudge also emits the one terminal escalation; the episode then stays
	// queryable but silent until evidence disposal transitions the task itself.
	blockedTaskMaxNudges = 3
	// blockedEpisodeStaleGap bounds how long a role episode survives without being
	// re-observed blocked. Within it, a transient unknown/absent snapshot blip is
	// tolerated (the accrued blocked duration is preserved); beyond it the subject is
	// treated as no longer blocked (unblocked undetected, or the role gone for good)
	// and the episode is reaped — so a permanently-unknown role neither leaks a row
	// nor reuses a stale blocked_since on a later re-block.
	blockedEpisodeStaleGap = 5 * blockedRoleWakeInterval
)

type blockedRoleAvailability interface {
	Available(context.Context) bool
}

type blockedRoleWakeDependencies struct {
	availability blockedRoleAvailability
	provider     func([]config.OrgRole) org.Provider
	eventSink    func(context.Context, *db.Store, string) (events.Sink, error)
	roster       func(context.Context, *db.Store, config.OrgConfig) orgRoster
	// archiveList overrides the `herdr agent list` read for the #1635
	// archived-seat mirror refresh; nil skips the refresh (production defaults
	// wire defaultHerdrAgentList).
	archiveList func(context.Context) ([]byte, error)
	// archiveMachineList overrides `herdr machine list --json` used lazily to
	// resolve remote machine-label bindings during archive refresh; nil skips
	// machine-list lookup (production defaults wire defaultHerdrMachineList).
	archiveMachineList func(context.Context) ([]byte, error)
	directives         directiveTTLDependencies
	awaitedFacts       awaitedFactTTLDependencies
}

type awaitedFactTTLDependencies struct {
	list   func(context.Context, *db.Store, time.Time) ([]db.AwaitedFact, error)
	expire func(context.Context, *db.Store, int64, string, time.Time) (bool, error)
}

func (d awaitedFactTTLDependencies) listDue(ctx context.Context, store *db.Store, now time.Time) ([]db.AwaitedFact, error) {
	if d.list != nil {
		return d.list(ctx, store, now)
	}
	return store.ListDueAwaitedFacts(ctx, now)
}

func (d awaitedFactTTLDependencies) markExpired(ctx context.Context, store *db.Store, id int64, target string, now time.Time) (bool, error) {
	if d.expire != nil {
		return d.expire(ctx, store, id, target, now)
	}
	return store.ExpireAwaitedFact(ctx, id, target, now)
}

type directiveTTLDependencies struct {
	list func(context.Context, *db.Store, int) ([]db.OrgDirectiveObligation, error)
	mark func(context.Context, *db.Store, int64, int, string, time.Time) (int, bool, error)
	// #1352: the completion phase advances its OWN counter, and the ladder ends
	// in a stamped terminal state rather than in silence.
	markDone  func(context.Context, *db.Store, int64, int, string, time.Time) (int, bool, error)
	exhaust   func(context.Context, *db.Store, int64, time.Time) (bool, error)
	countOpen func(context.Context, *db.Store) (int, error)
	// presence overrides the persisted live-pane read that decides whether a
	// seat is mid-turn (#1979). The sweep deliberately reads the PERSISTED
	// observation rather than probing Herdr: it runs before this lane takes its
	// snapshot, and a nag is not worth a subprocess.
	presence func(context.Context, *db.Store) ([]db.RoleLivePresence, error)
}

func (d directiveTTLDependencies) livePresence(ctx context.Context, store *db.Store) ([]db.RoleLivePresence, error) {
	if d.presence != nil {
		return d.presence(ctx, store)
	}
	return store.ListRoleLivePresence(ctx)
}

func defaultBlockedRoleWakeDependencies() blockedRoleWakeDependencies {
	return blockedRoleWakeDependencies{
		availability:       cockpit.New(cockpit.Options{HerdrBin: "herdr"}),
		provider:           cockpit.NewHerdrOrgProvider,
		eventSink:          enabledBlockedSinceEventSink,
		archiveList:        defaultHerdrAgentList,
		archiveMachineList: defaultHerdrMachineList,
	}
}

func (d blockedRoleWakeDependencies) loadRoster(ctx context.Context, store *db.Store, cfg config.OrgConfig) orgRoster {
	if d.roster != nil {
		return d.roster(ctx, store, cfg)
	}
	return loadOrgRoster(ctx, store, cfg)
}

func (d directiveTTLDependencies) listOpen(ctx context.Context, store *db.Store, limit int) ([]db.OrgDirectiveObligation, error) {
	if d.list != nil {
		return d.list(ctx, store, limit)
	}
	return store.ListOpenOrgDirectiveObligations(ctx, limit)
}

func (d directiveTTLDependencies) markNudged(ctx context.Context, store *db.Store, item db.OrgDirectiveObligation, now time.Time) (int, bool, error) {
	if d.mark != nil {
		return d.mark(ctx, store, item.ID, item.NudgeCount, item.LastNudgedAt, now)
	}
	return store.MarkOrgDirectiveNudged(ctx, item.ID, item.NudgeCount, item.LastNudgedAt, now)
}

// markDoneNudged advances the COMPLETION-phase counter (#1352). Kept separate
// from markNudged because the phases cap independently.
func (d directiveTTLDependencies) markDoneNudged(ctx context.Context, store *db.Store, item db.OrgDirectiveObligation, now time.Time) (int, bool, error) {
	if d.markDone != nil {
		return d.markDone(ctx, store, item.ID, item.DoneNudgeCount, item.LastNudgedAt, now)
	}
	return store.MarkOrgDirectiveDoneNudged(ctx, item.ID, item.DoneNudgeCount, item.LastNudgedAt, now)
}

func (d directiveTTLDependencies) markExhausted(ctx context.Context, store *db.Store, item db.OrgDirectiveObligation, now time.Time) (bool, error) {
	if d.exhaust != nil {
		return d.exhaust(ctx, store, item.ID, now)
	}
	return store.MarkOrgDirectiveExhausted(ctx, item.ID, now)
}

// sweepWindow sizes the window from the LIVE POPULATION rather than a fixed
// oldest-N (#1352). This is the remedy the blocked-task evaluator already uses;
// a fixed window let immortal rows own it and starve newer directives forever.
func (d directiveTTLDependencies) sweepWindow(ctx context.Context, store *db.Store) int {
	count, err := func() (int, error) {
		if d.countOpen != nil {
			return d.countOpen(ctx, store)
		}
		return store.CountOpenOrgDirectiveObligations(ctx)
	}()
	if err != nil || count <= 0 {
		// Fail toward the previous behaviour rather than toward sweeping nothing:
		// a count error must not silently stop the checker.
		return directiveTTLSweepLimit
	}
	return count
}

// enabledBlockedSinceEventSink preserves the blocked-since path's stricter
// off-by-default contract: at least
// one enabled organization event rule must exist before either evaluator does
// any episode work or emits a synthesized event.
func enabledBlockedSinceEventSink(ctx context.Context, store *db.Store, home string) (events.Sink, error) {
	if store == nil {
		return nil, nil
	}
	rules, err := store.ListEventRules(ctx)
	if err != nil {
		return nil, err
	}
	if !hasEnabledEventRule(rules) {
		return nil, nil
	}
	// The rules just read build the sink: daemonEventSink would list them again
	// and discard the result, since the sink is cached per home (#2530).
	return resolveDaemonEventSinkWithRules(store, home, rules), nil
}

func evaluateBlockedTaskEpisodes(ctx context.Context, store *db.Store, sink events.Sink, repo string, wakeAfter time.Duration, stdout io.Writer, now time.Time) error {
	if store == nil || sink == nil || wakeAfter <= 0 {
		return nil
	}
	now = now.UTC()
	blockedTasks, err := store.ListTasksByRepoState(ctx, repo, string(workflow.TaskBlocked))
	if err != nil {
		return err
	}
	blockedSubjects := make(map[string]db.Task, len(blockedTasks))
	for _, task := range blockedTasks {
		// A task parked because its PR closed unmerged cannot be unblocked
		// while the PR stays closed, so it is not alerted (#2696). Leaving it
		// out of the blocked set clears its episode: a reopened PR or a new
		// blocking reason opens a fresh one, which alerts again.
		if closed, err := blockedTaskPRStillClosed(ctx, store, task); err != nil {
			writeLine(stdout, "blocked_since task %s closed-PR check failed, alerting: %v", task.ID, err)
		} else if closed {
			continue
		}
		blockedSubjects[taskEpisodeSubject(repo, task.ID)] = task
	}
	var candidates []db.StaleTaskCandidate
	if len(blockedTasks) > 0 {
		// Bound the stale projection to the current blocked population, rather
		// than a fixed oldest-N window that could starve later task ids forever.
		candidates, err = store.ListStaleTaskCandidates(ctx, repo, []string{string(workflow.TaskBlocked)}, now.Add(-wakeAfter), len(blockedTasks))
		if err != nil {
			return err
		}
	}

	staleSubjects := make(map[string]string, len(candidates))
	for _, candidate := range candidates {
		subject := taskEpisodeSubject(repo, candidate.ID)
		// Keep the current-state set as a defensive guard around the two-query
		// snapshot. Do not open or emit an episode absent from that set.
		if _, blocked := blockedSubjects[subject]; !blocked {
			continue
		}
		blockedSince := parseTranscriptStoreTime(candidate.UpdatedAt)
		if blockedSince.IsZero() {
			writeLine(stdout, "blocked_since task %s skipped: unparseable updated_at %q", candidate.ID, candidate.UpdatedAt)
			continue
		}
		if err := store.UpsertBlockedEpisode(ctx, subject, blockedSince, now); err != nil {
			writeLine(stdout, "blocked_since task %s episode upsert failed: %v", candidate.ID, err)
			continue
		}
		staleSubjects[subject] = candidate.ID
	}

	// Runs per enabled repo every worker tick, so it reads only this repo's
	// task episodes: a byte-exact subject range, which (unlike a SQL LIKE)
	// cannot case-fold a sibling repo whose name differs only in ASCII case
	// (#2913).
	taskPrefix := "task:" + strings.TrimSpace(repo) + ":"
	episodes, err := store.ListBlockedEpisodesWithPrefix(ctx, taskPrefix)
	if err != nil {
		return err
	}
	var digestItems []blockedTaskDigestItem
	var exhaustedItems []blockedTaskDigestItem
	for _, episode := range episodes {
		// Tasks have an authoritative blocked set (gitmoot's own state), so an
		// episode whose task is no longer blocked is cleared immediately — no
		// staleness heuristic needed (unlike the ambiguous Herdr role source).
		if _, blocked := blockedSubjects[episode.Subject]; !blocked {
			if err := store.ClearBlockedEpisode(ctx, episode.Subject); err != nil {
				writeLine(stdout, "blocked_since task episode clear failed for %s: %v", episode.Subject, err)
			}
			continue
		}
		taskID, stale := staleSubjects[episode.Subject]
		if !stale {
			continue
		}
		if strings.TrimSpace(episode.TaskExhaustedAt) != "" {
			continue
		}
		blockedSince, blockedFor, due, err := blockedEpisodeDue(episode, wakeAfter, now)
		if err != nil {
			writeLine(stdout, "blocked_since task %s emit failed: %v", taskID, err)
			continue
		}
		if !due {
			continue
		}
		newCount, exhausted, err := store.MarkBlockedTaskEpisodeEmitted(ctx, episode.Subject,
			episode.TaskEmitCount, blockedTaskMaxNudges, now)
		if err != nil {
			writeLine(stdout, "blocked_since task %s emit failed: %v", taskID, err)
			continue
		}
		if newCount == episode.TaskEmitCount {
			continue
		}
		item := blockedTaskDigestItem{
			taskID:       taskID,
			blockedSince: blockedSince,
			blockedFor:   blockedFor,
		}
		digestItems = append(digestItems, item)
		if exhausted {
			exhaustedItems = append(exhaustedItems, item)
		}
	}
	if len(digestItems) > 0 {
		sortBlockedTaskDigestItems(digestItems)
		// One digest per attributed role (#2668), addressed to that role: a
		// digest mixing tasks of different requesters would alert one of them
		// about the others' work. The sink only validates the role against the
		// live roster; it never re-derives it.
		var order []string
		groups := map[string][]blockedTaskDigestItem{}
		for _, item := range digestItems {
			role, err := blockedTaskAttributedRole(ctx, store, blockedSubjects[taskEpisodeSubject(repo, item.taskID)])
			if err != nil {
				// Attribution unknown is not "no attribution": say so, then route
				// the task to the repo owner exactly as an unattributed task.
				writeLine(stdout, "blocked_since task %s attribution lookup failed, alerting the repo owner: %v", item.taskID, err)
				role = ""
			}
			if _, seen := groups[role]; !seen {
				order = append(order, role)
			}
			groups[role] = append(groups[role], item)
		}
		for _, role := range order {
			ev := buildBlockedTaskDigestEvent(repo, groups[role], now)
			ev.WakeTargetRole = role
			events.EmitEvent(ctx, sink, ev)
		}
	}
	for _, item := range exhaustedItems {
		events.EmitEvent(ctx, sink, buildBlockedTaskAlertExhaustedEvent(repo, item, now))
	}
	return nil
}

// blockedTaskAttributedRole is the role a blocked task's alert belongs to before
// any repo-owner fallback, mirroring addressUnownedVerdictEvent's evidence: the
// review requester of the task's jobs, then the acting role of its newest
// attributed job, then the owner of its pull request. A task with none of them is
// "", nil.
func blockedTaskAttributedRole(ctx context.Context, store *db.Store, task db.Task) (string, error) {
	if store == nil || strings.TrimSpace(task.ID) == "" {
		return "", nil
	}
	attribution, err := store.TaskJobAttribution(ctx, task.RepoFullName, task.ID)
	if err != nil {
		return "", err
	}
	if role := workflow.NormalizeActingOrgRole(firstNonEmpty(attribution.Requester, attribution.ActingRole)); role != "" {
		return role, nil
	}
	pullRequest := attribution.PullRequest
	if pullRequest <= 0 {
		if number, ok := workflow.ReviewRecordPRNumber(task.ID); ok {
			pullRequest = int(number)
		}
	}
	if pullRequest <= 0 && strings.TrimSpace(task.Branch) != "" {
		pr, err := store.GetPullRequestByRepoBranch(ctx, task.RepoFullName, task.Branch)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		pullRequest = int(pr.Number)
	}
	owner, err := store.ResolvePullRequestOwner(ctx, task.RepoFullName, pullRequest, task.ID)
	if err != nil {
		return "", err
	}
	return workflow.NormalizeActingOrgRole(owner), nil
}

// blockedTaskPRStillClosed reports a blocked task whose newest state change
// is the closed-unmerged block (workflow.TaskEventPullRequestClosedUnmerged)
// and whose pull request is still recorded closed (#2696). Any later state
// change, or the PR reopening (the daemon's poll records it open again),
// makes it false, so the task alerts again.
func blockedTaskPRStillClosed(ctx context.Context, store *db.Store, task db.Task) (bool, error) {
	if task.State != string(workflow.TaskBlocked) {
		return false, nil
	}
	taskEvents, err := store.ListTaskEvents(ctx, task.ID)
	if err != nil {
		return false, err
	}
	var last db.TaskEvent
	for _, event := range taskEvents {
		if strings.TrimSpace(event.ToState) != "" {
			last = event
		}
	}
	if last.Kind != workflow.TaskEventPullRequestClosedUnmerged || last.ToState != string(workflow.TaskBlocked) {
		return false, nil
	}
	var pr db.PullRequest
	if number, ok := workflow.ReviewRecordPRNumber(task.ID); ok {
		pr, err = store.GetPullRequest(ctx, task.RepoFullName, number)
	} else if strings.TrimSpace(task.Branch) != "" {
		pr, err = store.GetPullRequestByRepoBranch(ctx, task.RepoFullName, task.Branch)
	} else {
		return false, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(pr.State), "closed"), nil
}

// startBlockedRoleWakeLoop owns the single host-global Herdr blocked-role lane.
// It is independent of repo ticks because a Herdr snapshot is host-global.
func startBlockedRoleWakeLoop(ctx context.Context, store *db.Store, home string, stdout io.Writer) {
	deps := defaultBlockedRoleWakeDependencies()
	go func() {
		ticker := time.NewTicker(blockedRoleWakeInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				runBlockedRoleWakeOnce(ctx, store, home, stdout, now.UTC(), deps)
			}
		}
	}()
}

// runBlockedRoleWakeOnce performs one best-effort, dependency-injectable Herdr
// evaluation. It swallows and logs every failure so the background lane can
// never affect daemon supervision.
func runBlockedRoleWakeOnce(ctx context.Context, store *db.Store, home string, stdout io.Writer, now time.Time, deps blockedRoleWakeDependencies) {
	if store == nil {
		return
	}
	configFile := resolveConfigFile(home)
	if configFile == "" {
		return
	}
	orgConfig, err := config.LoadOrg(config.Paths{ConfigFile: configFile})
	if err != nil {
		writeLine(stdout, "blocked_since role org config load failed: %v", err)
		return
	}
	roster := deps.loadRoster(ctx, store, orgConfig)
	roles := roster.Members()
	if len(roles) == 0 {
		// No org roles configured: there is nothing to snapshot or persist, so
		// skip silently (matches the pre-#1118 behavior for an unconfigured
		// daemon). Checking this FIRST means a herdr-less/no-org deployment — the
		// common OSS/automated-user case — never probes herdr and never logs.
		return
	}
	if err := evaluateAwaitedFactTTLs(ctx, store, orgConfig, stdout, now.UTC(), deps.awaitedFacts); err != nil {
		writeLine(stdout, "awaited fact TTL evaluation failed: %v", err)
	}
	// Directive supervision shares this existing one-minute lane but does not
	// depend on a Herdr snapshot. Resolve the event-rule guard first: with zero
	// enabled rules, sink is nil and no directive query is issued (config-inert).
	var sink events.Sink
	if deps.eventSink != nil {
		sink, err = deps.eventSink(ctx, store, home)
		if err != nil {
			writeLine(stdout, "message directive TTL event sink unavailable: %v", err)
		} else if sink != nil {
			if err := evaluateOrgDirectiveTTLs(ctx, store, sink, orgConfig, stdout, now.UTC(), deps.directives); err != nil {
				writeLine(stdout, "message directive TTL evaluation failed: %v", err)
			}
		}
	}
	// Herdr reachability gates the snapshot that BOTH org live-presence and the
	// blocked-role wake need. This return was previously silent, which made a
	// broken /org page impossible to diagnose from daemon.log for a deployment
	// that DOES configure org roles (#1118). Scoped to the roles-configured case
	// above so it cannot spam an unconfigured daemon's log every tick.
	if deps.availability == nil || !deps.availability.Available(ctx) {
		writeLine(stdout, "blocked_since role loop: herdr not available; org presence + wake skipped this tick")
		return
	}
	// #1635 archived-seat mirror refresh — the ONE write site, gated on herdr
	// reachability like everything below it. This tick's roster (loaded above)
	// predates the refresh by design: a one-minute-old observation is inside
	// the mirror's freshness model, and re-loading here would let a mid-tick
	// transition split the lane's view of the fleet.
	refreshOrgArchiveMirror(ctx, store, stdout, now.UTC(), orgConfig, deps.archiveList, deps.archiveMachineList)
	if deps.provider == nil {
		writeLine(stdout, "blocked_since role loop: nil org presence provider factory; skipped")
		return
	}
	provider := deps.provider(roles)
	if provider == nil {
		writeLine(stdout, "blocked_since role loop: nil org presence provider; skipped")
		return
	}
	snapshotCtx, cancel := context.WithTimeout(ctx, blockedRoleSnapshotTimeout)
	snapshot, err := provider.Snapshot(snapshotCtx)
	cancel()
	if err != nil {
		writeLine(stdout, "blocked_since role snapshot failed: %v", err)
		return
	}
	if snapshot.ObservedAt.IsZero() {
		writeLine(stdout, "blocked_since role snapshot skipped: observed_at is zero")
		return
	}

	// Org live-presence persists on EVERY tick herdr is reachable, INDEPENDENT of
	// whether blocked-role waking is enabled — the /org page must populate even
	// when blocked_role_wake_after is 0 (its default). Coupling these was #1118.
	persistOrgRoleLivePresence(ctx, store, snapshot, stdout)
	// #2502: keep "agent:NAME" seats attached to their agent across a Herdr
	// rename, or tell the seat's lead once when it cannot be followed.
	followRenamedOrgSeats(ctx, store, configFile, roles, snapshot, stdout, now.UTC())

	// Blocked-role WAKE evaluation is the opt-in half: only when a wake threshold
	// is configured and the blocked-role event rule yields a sink.
	wakeAfter := resolveBlockedRoleWakeAfter(home)
	if wakeAfter <= 0 || sink == nil {
		return
	}
	// Presence records every live member; automated alarms evaluate only seats
	// whose standing permits nudges.
	nudgeSnapshot := snapshotForOrgRoles(snapshot, roster.Nudgeable())
	if err := evaluateBlockedRoleEpisodes(ctx, store, sink, nudgeSnapshot, wakeAfter, stdout, now.UTC()); err != nil {
		writeLine(stdout, "blocked_since role evaluation failed: %v", err)
	}
	if err := evaluateInputPendingRoleEpisodes(ctx, store, sink, nudgeSnapshot, wakeAfter, stdout, now.UTC()); err != nil {
		writeLine(stdout, "input_pending role evaluation failed: %v", err)
	}
}

func snapshotForOrgRoles(snapshot org.Snapshot, roles []config.OrgRole) org.Snapshot {
	allowed := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		allowed[strings.ToLower(strings.TrimSpace(role.Name))] = struct{}{}
	}
	states := make(map[string]org.RoleLiveState, len(allowed))
	for role, state := range snapshot.States {
		if _, ok := allowed[strings.ToLower(strings.TrimSpace(role))]; ok {
			states[role] = state
		}
	}
	snapshot.States = states
	return snapshot
}

// evaluateAwaitedFactTTLs ends every due wait. A review wait the pull request
// has moved past ends superseded and wakes nobody (see db.ExpireAwaitedFact).
// A wait that still matters wakes its waiter: the role that asked is the one
// that can re-request, chase, or drop it. Addressing the chart parent instead
// sent every expired seat wait to the owner as a "needs you" Gram. Only a
// waiter that is archived goes up the existing escalation route, to its
// nearest live ancestor.
func evaluateAwaitedFactTTLs(ctx context.Context, store *db.Store, orgConfig config.OrgConfig, stdout io.Writer, now time.Time, deps awaitedFactTTLDependencies) error {
	if store == nil {
		return nil
	}
	items, err := deps.listDue(ctx, store, now.UTC())
	if err != nil {
		return err
	}
	var roster orgRoster
	rosterLoaded := false
	for _, item := range items {
		target := item.WaiterRole
		if _, ok := orgConfig.Role(item.WaiterRole); !ok {
			// Seat removal cannot remove the wait's termination bound. Preserve the
			// exact removed-role address so delivery failure remains separately
			// observable while the subscription itself becomes terminal/queryable.
			writeLine(stdout, "awaited fact %d waiter role %q is no longer configured; expiring with wake still addressed to that role", item.ID, item.WaiterRole)
		} else {
			// Loaded only when a configured waiter is due, which is rare.
			if !rosterLoaded {
				roster, rosterLoaded = loadOrgRoster(ctx, store, orgConfig), true
			}
			// With no live ancestor the archived waiter keeps the address rather
			// than turning expiry into silence.
			if !orgRosterHasMember(roster, item.WaiterRole) {
				if up := mergeGateEscalationTo(roster, orgConfig, item.WaiterRole, true); up != "" {
					target = up
				}
			}
		}
		changed, err := deps.markExpired(ctx, store, item.ID, target, now.UTC())
		if err != nil {
			writeLine(stdout, "awaited fact %d expiry failed: %v", item.ID, err)
			continue
		}
		if !changed {
			continue
		}
		if fact, err := store.GetAwaitedFact(ctx, item.ID); err == nil && fact.State == db.AwaitedFactStateSuperseded {
			writeLine(stdout, "awaited fact %d %s; no wake", item.ID, fact.ResolutionDetail)
			continue
		}
		writeLine(stdout, "awaited fact %d expired; wake addressed to %s", item.ID, target)
	}
	return nil
}

// Only an explicit recipient decision starts the progress clock. Receipts
// from before the upgrade must not generate retroactive acceptance demands.
func directiveThreadPaused(item db.OrgDirectiveObligation, h db.HandoffClock) bool {
	return item.ExhaustedAt != "" || item.LegacyReceipt && h.AcceptedAt == ""
}

func handoffHeld(h db.HandoffClock, now time.Time) bool {
	return h.Blocked || h.Refused || h.Until != "" && !now.After(parseTranscriptStoreTime(h.Until))
}

func handoffDue(h db.HandoffClock, cfg config.OrgConfig, override int64, now time.Time) (time.Time, time.Duration, bool) {
	if handoffHeld(h, now) {
		return time.Time{}, 0, false
	}
	base, ttl, count := h.CreatedAt, cfg.DirectiveAckTTL(), h.Pings
	if h.AcceptedAt != "" {
		base, ttl, count = h.AcceptedAt, cfg.DirectiveDoneTTL(), h.ProgressPings
		if override >= 0 {
			ttl = time.Duration(override) * time.Second
		}
	}
	if h.UpdatedAt != "" {
		base = h.UpdatedAt
	}
	anchor := parseTranscriptStoreTime(base)
	return anchor, ttl, count < cfg.DirectiveMaxNudges() && reminderDue(anchor, ttl, h.LastPing, now)
}

func reminderDue(anchor time.Time, ttl time.Duration, lastText string, now time.Time) bool {
	if anchor.IsZero() || ttl <= 0 || now.Sub(anchor) <= ttl {
		return false
	}
	if strings.TrimSpace(lastText) == "" {
		return true
	}
	last := parseTranscriptStoreTime(lastText)
	return !last.IsZero() && now.Sub(last) > ttl
}

func evaluateOrgDirectiveTTLs(ctx context.Context, store *db.Store, sink events.Sink, orgConfig config.OrgConfig, stdout io.Writer, now time.Time, deps directiveTTLDependencies) error {
	if store == nil || sink == nil {
		return nil
	}
	now = now.UTC()
	items, err := deps.listOpen(ctx, store, deps.sweepWindow(ctx, store))
	if err != nil {
		return err
	}
	workingSeats := directiveWorkingSeats(ctx, store, deps, stdout, now)
	// Only structured, addressed threads have a recipient inbox. Retain the
	// journal-only ladder for older notes without a conversation.
	threads, err := store.DirectiveHandoffs(ctx, items)
	if err != nil {
		return err
	}
	peers, err := store.PeerHandoffs(ctx)
	if err != nil {
		return err
	}
	for _, h := range peers {
		if _, ok := orgConfig.Role(h.Recipient); !ok || h.Recipient == orgChartRootRole {
			continue
		}
		if _, _, due := handoffDue(h, orgConfig, -1, now); due {
			if _, err := store.QueueHandoffFollowup(ctx, h, now, orgConfig.DirectiveMaxNudges(), ""); err != nil {
				writeLine(stdout, "peer handoff %d follow-up failed: %v", h.ID, err)
			}
		}
	}
	oldestOpenPerTarget := directiveOldestOpenPerTarget(items, orgConfig, threads, now)
	for _, item := range items {
		from, to, _, _, ok := workflow.ParseOrgDirectiveNote(item.Body)
		if !ok {
			parked, parkErr := store.ParkMalformedOrgDirective(ctx, item.ID, now)
			if parkErr != nil {
				writeLine(stdout, "message directive %d malformed marker park failed: %v", item.ID, parkErr)
			} else if parked {
				writeLine(stdout, "message directive %d parked: malformed directive marker", item.ID)
			}
			continue
		}
		if h, tracked := threads[item.ID]; tracked {
			if h.Sender != from || h.Recipient != to || directiveThreadPaused(item, h) {
				continue
			}
			if _, ok := orgConfig.Role(to); !ok {
				continue
			}
			anchor, ttl, due := handoffDue(h, orgConfig, item.DoneTTLOverrideSeconds, now)
			if !due {
				continue
			}
			count, phase := item.NudgeCount, "acceptance"
			if h.AcceptedAt != "" {
				if older := oldestOpenPerTarget[directiveQueueKey(to, item.WorkflowID)]; older != 0 && older != item.ID {
					continue
				}
				count, phase = item.DoneNudgeCount, "completion"
			}
			if count >= orgConfig.DirectiveMaxNudges() {
				continue
			}
			if h.Outstanding {
				// Waiting for an idle seat cannot hold its campaign forever. The
				// reminder remains deliverable, but escalation starts no extra turn
				// at the recipient. An agreed wait does not spend the deferral budget.
				if until := parseTranscriptStoreTime(h.Until); until.After(anchor) {
					anchor = until
				}
				if now.After(anchor.Add(ttl * time.Duration(orgConfig.DirectiveMaxNudges()+1))) {
					ended, err := store.ExhaustDeferredDirective(ctx, h, now)
					if err != nil {
						writeLine(stdout, "directive %d deferral escalation failed: %v", item.ID, err)
					} else if ended {
						events.EmitEvent(ctx, sink, buildDirectiveEscalationEvent(item, orgConfig, from, to, phase, 0, nil, now))
					}
				}
				continue
			}
			var notice string
			if phase == "completion" {
				notice = directiveSenderNotice(orgConfig, item, from, to, anchor, ttl, workingSeats)
			}
			sent, err := store.QueueHandoffFollowup(ctx, h, now, orgConfig.DirectiveMaxNudges(), notice)
			if err != nil {
				writeLine(stdout, "directive %d follow-up failed: %v", item.ID, err)
			}
			if !sent {
				continue
			}
			if count+1 >= orgConfig.DirectiveMaxNudges() {
				events.EmitEvent(ctx, sink, buildDirectiveEscalationEvent(item, orgConfig, from, to, phase, count+1, &h, now))
			}
			continue
		}
		anchor, ttl, phase, unacked, due := directiveTTLDue(item, orgConfig, now)
		if !due {
			continue
		}
		// #1979: NEVER NAG A SEAT THAT IS WORKING. The completion nag's own text
		// is "acknowledged but incomplete; finish the assigned deliverable", and
		// every inbound pane message ends the turn in flight, so delivering it
		// to a working seat TERMINATES the attempt to finish. Measured across
		// the fleet's transcripts: 675 such prompts delivered, 1,524 completion
		// ladder firings recorded, and the directive-driven panes ran a 0.9 to
		// 4.5 minute median turn against 76 to 345 minute turns in the same
		// panes when the prompt carried a deliverable instead of a reminder.
		//
		// Scoped to the COMPLETION phase on purpose: the acknowledgment request
		// asks for a receipt the seat has not yet given, so it is not a nag
		// about unfinished work, and routing receipts off the pane entirely is
		// its own slice (#1980).
		// #2195: A LADDER CANNOT SEE A QUEUE. Each directive's completion clock
		// runs from its OWN ack, so a coordinator that deliberately hands a seat
		// three items in a stated order ages items two and three exactly like
		// abandoned ones. Measured 2026-09-16: directive 167331 (the item its
		// sender sequenced LAST) escalated as "incomplete after 4h0m1s" while the
		// seat was demonstrably working the item sequenced FIRST - its head moved
		// during the same window. An escalation that fires on work waiting its
		// turn trains its reader to discount escalations.
		//
		// So a target's completion ladder runs for its OLDEST open obligation
		// only. This stays BOUNDED because the oldest one still escalates on
		// schedule: a seat that has genuinely stopped is reported by the item it
		// stopped on, which is the useful row anyway. The acknowledgment phase is
		// deliberately NOT held - a receipt is cheap, does not require the work to
		// be finished, and an unacked directive is how a sender learns the seat
		// never saw it.
		if !unacked {
			if olderID, held := oldestOpenPerTarget[directiveQueueKey(to, item.WorkflowID)]; held && olderID != item.ID {
				writeLine(stdout,
					"message directive %d completion ladder held: %s has older open directive %d (queue order, not a stall)",
					item.ID, to, olderID)
				continue
			}
		}
		if !unacked {
			notifyDirectiveSenderOverdue(ctx, store, orgConfig, item, from, to, anchor, ttl, workingSeats, stdout, now)
			switch directiveCompletionNagDecision(workingSeats, to, anchor, ttl, orgConfig.DirectiveMaxNudges(), now) {
			case directiveNagDefer:
				writeLine(stdout,
					"message directive %d completion nudge deferred: %s is working (obligation open %s)",
					item.ID, to, now.Sub(anchor).Round(time.Second))
				continue
			case directiveNagEscalate:
				// The deferral is BOUNDED. A seat that reports working forever
				// would otherwise hold an unmet obligation with nothing ever
				// escalating, which trades one defect for a worse one. Stamp
				// first so the escalation is at-most-once even if this tick
				// repeats.
				if terminated := terminateDirectiveCompletionLadder(ctx, store, deps, item, to, stdout, now); !terminated {
					continue
				}
				events.EmitEvent(ctx, sink,
					buildDirectiveWorkingEscalationEvent(item, orgConfig, from, to, anchor, now))
				writeLine(stdout,
					"message directive %d completion nudge escalated instead of interrupting %s, working past its nudge budget",
					item.ID, to)
				continue
			}
		}
		// #1352: each phase advances its OWN counter, so each caps independently.
		var newCount int
		var claimed bool
		if unacked {
			newCount, claimed, err = deps.markNudged(ctx, store, item, now)
		} else {
			newCount, claimed, err = deps.markDoneNudged(ctx, store, item, now)
		}
		if err != nil {
			writeLine(stdout, "message directive %d nudge mark failed: %v", item.ID, err)
			continue
		}
		if !claimed {
			continue
		}
		events.EmitEvent(ctx, sink, buildDirectiveNudgeEvent(item, to, phase, anchor, ttl, newCount, now))
		// The ladder ends the same way in BOTH phases: one terminal escalation at
		// the cap, then a stamped exhausted state. The acked phase previously had
		// neither, so an acknowledged directive with a done TTL re-nudged forever.
		if newCount >= orgConfig.DirectiveMaxNudges() {
			events.EmitEvent(ctx, sink, buildDirectiveEscalationEvent(item, orgConfig, from, to, phase, newCount, nil, now))
			// #1352 B2: the stamp is COMPLETION-ONLY. Stamping it for the
			// acknowledgment phase terminated BOTH phases, so a directive that
			// exhausted its ack ladder and was then acknowledged LATE could never
			// start its completion ladder at all. The ack phase's terminal condition
			// is its own counter at the cap — pre-existing, queryable, and it does
			// not block the phase that follows it.
			if !unacked {
				if terminateDirectiveCompletionLadder(ctx, store, deps, item, to, stdout, now) {
					writeLine(stdout, "message directive %d %s ladder exhausted after %d nudges; obligation remains open and queryable", item.ID, phase, newCount)
				}
			}
		}
	}
	return nil
}

// notifyDirectiveSenderOverdue tells the sender once that an accepted directive
// passed its completion time, before the ladder can reach the sender's parent
// (#3447). It runs for a working target too: that seat is not interrupted, so
// otherwise the parent would be the first to hear. The ladder never depends on
// it; a failed notice stays owed and is retried when the directive is next due.
// A top role gets none: nobody stands between it and the owner.
func notifyDirectiveSenderOverdue(
	ctx context.Context,
	store *db.Store,
	orgConfig config.OrgConfig,
	item db.OrgDirectiveObligation,
	sender, target string,
	receivedAt time.Time,
	ttl time.Duration,
	working map[string]struct{},
	stdout io.Writer,
	now time.Time,
) {
	body := directiveSenderNotice(orgConfig, item, sender, target, receivedAt, ttl, working)
	if body == "" {
		return
	}
	sent, err := store.SendOrgDirectiveOverdueNotice(ctx, item.ID, sender, body, now)
	if err != nil {
		writeLine(stdout, "message directive %d sender overdue notice failed: %v", item.ID, err)
	} else if sent {
		writeLine(stdout, "message directive %d first overdue: told its sender %s", item.ID, sender)
	}
}

func directiveSenderNotice(cfg config.OrgConfig, item db.OrgDirectiveObligation, sender, target string, receivedAt time.Time, ttl time.Duration, working map[string]struct{}) string {
	role, ok := cfg.Role(sender)
	if item.SenderNotifiedAt != "" || !ok || strings.TrimSpace(role.Parent) == "" || strings.EqualFold(role.Name, target) {
		return ""
	}
	_, targetWorking := working[strings.ToLower(strings.TrimSpace(target))]
	id := item.ID
	state := ""
	if targetWorking {
		state = fmt.Sprintf(" %s is working right now, on this or something else.", target)
	}
	return fmt.Sprintf(
		"Your directive %d to %s is overdue: received %s, completion time %s, no completion recorded."+
			" The receipt only shows that it arrived, not that work started; this notice does not show that nothing was done.%s"+
			" Look for evidence or a blocker first: gitmoot message show %d, then the branch, pull request or replies; if they do not answer it, ask %s."+
			" If the work is done, %s records it with: gitmoot message directive done %d --role %s."+
			" If it is no longer wanted: gitmoot message directive cancel %d --role %s."+
			" You get this once. Without a completion or cancellation, the reminders to %s go on and your parent role is told at the end.",
		id, target, receivedAt.UTC().Format("2006-01-02 15:04Z"), ttl, state,
		id, target, target, id, target, id, sender, target)
}

// directiveWorkingPresenceFreshness bounds how old a `working` observation may
// be and still suppress a nag. The lane that persists live presence runs every
// blockedRoleWakeInterval, so five intervals tolerate missed ticks while
// refusing to trust an observation from a pane that has since gone away.
const directiveWorkingPresenceFreshness = 5 * blockedRoleWakeInterval

type directiveNagDecision uint8

const (
	directiveNagDeliver directiveNagDecision = iota
	directiveNagDefer
	directiveNagEscalate
)

// directiveWorkingSeats returns the roles whose persisted pane observation is a
// FRESH `working`. An unreadable presence store yields an empty set, so the
// ladder behaves exactly as it did before #1979: failing toward delivering the
// nag is the conservative direction, because a missed nag is a missed
// obligation while a spurious one is only an interrupt.
func directiveWorkingSeats(ctx context.Context, store *db.Store, deps directiveTTLDependencies, stdout io.Writer, now time.Time) map[string]struct{} {
	working := map[string]struct{}{}
	rows, err := deps.livePresence(ctx, store)
	if err != nil {
		writeLine(stdout, "message directive nudge presence read failed, nudging as if idle: %v", err)
		return working
	}
	for _, row := range rows {
		if !strings.EqualFold(strings.TrimSpace(row.State), string(org.StateWorking)) {
			continue
		}
		observedAt := parseTranscriptStoreTime(row.ObservedAt)
		if observedAt.IsZero() || now.Sub(observedAt) > directiveWorkingPresenceFreshness {
			continue
		}
		working[strings.ToLower(strings.TrimSpace(row.Role))] = struct{}{}
	}
	return working
}

// directiveCompletionNagDecision decides between the seat and its supervisor.
// A working seat is not interrupted, but the deferral is bounded by the ladder
// the nag would otherwise have run: past anchor + ttl*(max_nudges+1) the whole
// ladder could have fired, so the obligation escalates instead of waiting on a
// turn that may never end.
func directiveCompletionNagDecision(
	working map[string]struct{},
	target string,
	anchor time.Time,
	ttl time.Duration,
	maxNudges int,
	now time.Time,
) directiveNagDecision {
	if _, ok := working[strings.ToLower(strings.TrimSpace(target))]; !ok {
		return directiveNagDeliver
	}
	if anchor.IsZero() || ttl <= 0 || maxNudges <= 0 {
		return directiveNagDeliver
	}
	if now.After(anchor.Add(ttl * time.Duration(maxNudges+1))) {
		return directiveNagEscalate
	}
	return directiveNagDefer
}

// terminateDirectiveCompletionLadder stamps the completion phase terminal and
// records the operator-visible marker note (#1352 B1). It reports whether THIS
// call performed the stamp, so a caller can emit exactly one escalation even if
// its tick repeats.
func terminateDirectiveCompletionLadder(
	ctx context.Context,
	store *db.Store,
	deps directiveTTLDependencies,
	item db.OrgDirectiveObligation,
	target string,
	stdout io.Writer,
	now time.Time,
) bool {
	stamped, err := deps.markExhausted(ctx, store, item, now)
	if err != nil {
		writeLine(stdout, "message directive %d exhausted mark failed: %v", item.ID, err)
		return false
	}
	if !stamped {
		return false
	}
	if _, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: item.WorkflowID,
		Author:     target,
		Body:       workflow.FormatOrgDirectiveExhaustedNote(item.ID, target),
		Repo:       item.Repo,
	}); err != nil {
		writeLine(stdout, "message directive %d exhausted marker note failed: %v", item.ID, err)
	}
	return true
}

// buildDirectiveWorkingEscalationEvent tells the SENDER'S PARENT that an
// obligation is unmet while its seat is working, rather than interrupting the
// seat with the same information (#1979). It keeps the shape of the ordinary
// ladder escalation so routing and delivery are unchanged.
func buildDirectiveWorkingEscalationEvent(
	item db.OrgDirectiveObligation,
	orgConfig config.OrgConfig,
	sender, target string,
	anchor time.Time,
	now time.Time,
) events.Event {
	id := fmt.Sprint(item.ID)
	detail := fmt.Sprintf(
		"directive %s to %s remains incomplete after %s while %s is working; escalated instead of interrupting the seat",
		id, target, now.Sub(anchor).Round(time.Second), target,
	)
	ev := events.NewEvent(events.EventJobNeedsAttention, "org-directive:"+id, db.WakeOutboxSourceWorkflowNote+":"+id, item.Repo, "overdue", detail, now, workflow.RedactCommentText)
	ev.Cause = "escalation"
	if role, ok := orgConfig.Role(sender); ok {
		ev.WakeTargetRole = role.Parent
	}
	return ev
}

// directiveOldestOpenPerTarget maps each target seat to the id of its oldest
// open obligation THAT CAN STILL ESCALATE, so a completion ladder can tell
// "waiting its turn" from "stalled" (#2195).
//
// "CAN STILL ESCALATE" IS THE LOAD-BEARING QUALIFIER, and the first version of
// this function omitted it.
//
// THE ExhaustedAt ARM IS NOT REDUNDANT AND I PREVIOUSLY WROTE THAT IT WAS
// (#2195 review, P2). The working-seat bounded-deferral path -
// directiveNagEscalate into terminateDirectiveCompletionLadder - STAMPS
// ExhaustedAt WITHOUT burning DoneNudgeCount, so exhausted-unburned rows exist
// in production today and the nudge-count arm does NOT catch them. I inferred
// redundancy from a surviving sweep-level mutant; the survival meant the arm was
// UNCOVERED BY ANY TEST, which is a statement about the suite and never about
// the code. Holding behind the oldest OPEN obligation broke
// TestDirectiveTTLAckSkipsAckNudgesAndDoneOverrideWins, where the older item has
// a completion TTL of zero - a ladder that is switched off. Queueing behind an
// item that can never come due is not a deferral, it is PERMANENT SILENCE: it
// trades this fix's false alarm for a missed one, which is strictly worse. So a
// candidate must have a positive effective completion TTL, an un-exhausted
// counter, and no terminal stamp - exactly the conditions under which it will
// eventually escalate on its own and expose the stall.
//
// Malformed rows are skipped rather than treated as the oldest: a row nobody can
// parse must not silently suppress every later obligation to the same seat.
func directiveOldestOpenPerTarget(items []db.OrgDirectiveObligation, orgConfig config.OrgConfig, threads map[int64]db.HandoffClock, now time.Time) map[string]int64 {
	type candidate struct {
		id      int64
		created time.Time
	}
	// KEYED BY TARGET **AND WORKFLOW**, not by target alone (#2195 review, P3).
	// A seat-global queue means one role's oldest stalled obligation in workflow
	// A silences its unrelated obligations in workflow B - which is the exact
	// failure this change exists to prevent, at a coarser granularity. A sender
	// sequences work within its own workflow; it cannot sequence against another
	// sender's, so a cross-workflow hold expresses an order nobody stated.
	oldest := map[string]candidate{}
	for _, item := range items {
		_, to, _, _, ok := workflow.ParseOrgDirectiveNote(item.Body)
		if !ok || strings.TrimSpace(to) == "" {
			continue
		}
		key := directiveQueueKey(to, item.WorkflowID)
		if h, tracked := threads[item.ID]; tracked {
			if handoffHeld(h, now) || directiveThreadPaused(item, h) {
				continue
			}
			item.AckedAt = h.AcceptedAt
		}
		if !directiveCanStillEscalate(item, orgConfig) {
			continue
		}
		created := parseTranscriptStoreTime(item.CreatedAt)
		if created.IsZero() {
			continue
		}
		current, seen := oldest[key]
		if !seen || created.Before(current.created) || (created.Equal(current.created) && item.ID < current.id) {
			oldest[key] = candidate{id: item.ID, created: created}
		}
	}
	result := make(map[string]int64, len(oldest))
	for key, pick := range oldest {
		result[key] = pick.id
	}
	return result
}

// directiveQueueKey scopes a hold to one sender-visible ordering: a seat's queue
// WITHIN a workflow (#2195 review). Two workflows are two independent queues.
func directiveQueueKey(target, workflowID string) string {
	// LOWERCASED, matching db.ReviewRequestSubjectKey three files away (#2195
	// review, P3). Case-sensitive comparison made to=Worker and to=worker two
	// independent queues that hold nothing, so a seat addressed with different
	// capitalisation in two directives bypassed the hold entirely. The codebase
	// already had the safe convention; this key had picked the other one.
	return strings.ToLower(strings.TrimSpace(target)) + "\x00" + strings.ToLower(strings.TrimSpace(workflowID))
}

// directiveCanStillEscalate reports whether this obligation's COMPLETION ladder
// will eventually fire if nothing changes. Only such an obligation may hold
// later ones behind it (#2195): the hold is bounded precisely because the item
// holding the queue still reports the stall itself.
func directiveCanStillEscalate(item db.OrgDirectiveObligation, orgConfig config.OrgConfig) bool {
	if strings.TrimSpace(item.AckedAt) == "" {
		// Unacked items run the ACKNOWLEDGMENT ladder, which this hold never
		// suppresses - but that ladder has its OWN counter, and directiveTTLDue
		// stops nudging once it is spent. An unacked item with an exhausted ack
		// ladder therefore emits NOTHING while still being the target's oldest
		// obligation, so treating it as a valid holder is the permanent-silence
		// case reached through a different field than the zero TTL one (#2195
		// review). For a seat that never acks - the common case here, not an
		// exotic one - that would silence its entire queue.
		return item.NudgeCount < orgConfig.DirectiveMaxNudges()
	}
	if strings.TrimSpace(item.ExhaustedAt) != "" {
		return false
	}
	if item.DoneNudgeCount >= orgConfig.DirectiveMaxNudges() {
		return false
	}
	ttl := orgConfig.DirectiveDoneTTL()
	if item.DoneTTLOverrideSeconds >= 0 {
		ttl = time.Duration(item.DoneTTLOverrideSeconds) * time.Second
	}
	return ttl > 0
}

func directiveTTLDue(item db.OrgDirectiveObligation, orgConfig config.OrgConfig, now time.Time) (anchor time.Time, ttl time.Duration, phase string, unacked, due bool) {
	// #1352 B2: the stamp is COMPLETION-phase terminal only. An unacknowledged
	// directive is never gated by it, so a late ack starts a fresh completion
	// ladder instead of inheriting the previous phase's terminal state.
	if strings.TrimSpace(item.AckedAt) != "" && strings.TrimSpace(item.ExhaustedAt) != "" {
		return time.Time{}, 0, "", false, false
	}
	if strings.TrimSpace(item.AckedAt) == "" {
		if item.NudgeCount >= orgConfig.DirectiveMaxNudges() {
			return time.Time{}, 0, "", true, false
		}
		anchor = parseTranscriptStoreTime(item.CreatedAt)
		ttl = orgConfig.DirectiveAckTTL()
		phase = "acknowledgment"
		unacked = true
	} else {
		// The completion phase caps on its OWN counter. This branch previously had
		// NO max check at all, which is defect 1: an acknowledged directive with a
		// done TTL re-nudged forever, and those immortal rows are also what starved
		// the sweep window.
		if item.DoneNudgeCount >= orgConfig.DirectiveMaxNudges() {
			return time.Time{}, 0, "", false, false
		}
		anchor = parseTranscriptStoreTime(item.AckedAt)
		ttl = orgConfig.DirectiveDoneTTL()
		if item.DoneTTLOverrideSeconds >= 0 {
			ttl = time.Duration(item.DoneTTLOverrideSeconds) * time.Second
		}
		phase = "completion"
	}
	return anchor, ttl, phase, unacked, reminderDue(anchor, ttl, item.LastNudgedAt, now)
}

func buildDirectiveNudgeEvent(item db.OrgDirectiveObligation, target, phase string, anchor time.Time, ttl time.Duration, nudgeCount int, now time.Time) events.Event {
	id := fmt.Sprint(item.ID)
	detail := fmt.Sprintf("directive %s to %s awaits %s after %s; nudge %d", id, target, phase, now.Sub(anchor).Round(time.Second), nudgeCount)
	ev := events.NewEvent(events.EventOrgDirective, id, db.WakeOutboxSourceWorkflowNote+":"+id, item.Repo, "overdue", detail, now, workflow.RedactCommentText)
	ev.Cause = "directive_" + phase + "_overdue"
	ev.WakeTargetRole = target
	return ev
}

func buildDirectiveEscalationEvent(item db.OrgDirectiveObligation, orgConfig config.OrgConfig, sender, target, phase string, nudgeCount int, prior *db.HandoffClock, now time.Time) events.Event {
	id := fmt.Sprint(item.ID)
	// #1352: both phases escalate now, so the detail must say WHICH obligation
	// went unmet — "unacknowledged" would be wrong for a completion escalation.
	unmet := "unacknowledged"
	if phase == "completion" {
		unmet = "incomplete"
	} else if phase == "acceptance" {
		unmet = "unaccepted"
	}
	var detail string
	switch {
	case nudgeCount == 0:
		detail = fmt.Sprintf("directive %s to %s remains %s; reminder still awaiting delivery past its deferral budget", id, target, unmet)
	case prior != nil && phase == "completion":
		// The check that exhausted the budget was just queued. The locked
		// thread snapshot covers only the checks before it.
		history := "no earlier progress checks"
		if prior.ProgressPings > 0 {
			history = fmt.Sprintf("recipient replied after %d of %d earlier progress checks", prior.AnsweredChecks, prior.ProgressPings)
		}
		detail = fmt.Sprintf("directive %s to %s remains incomplete; %s; final check just queued. Check the thread for newer replies.", id, target, history)
	default:
		detail = fmt.Sprintf("directive %s to %s remains %s after %d nudges; nudge ladder exhausted", id, target, unmet, nudgeCount)
	}
	ev := events.NewEvent(events.EventJobNeedsAttention, "org-directive:"+id, db.WakeOutboxSourceWorkflowNote+":"+id, item.Repo, "overdue", detail, now, workflow.RedactCommentText)
	ev.Cause = "escalation"
	if role, ok := orgConfig.Role(sender); ok {
		ev.WakeTargetRole = role.Parent
	}
	return ev
}

func persistOrgRoleLivePresence(ctx context.Context, store *db.Store, snapshot org.Snapshot, stdout io.Writer) {
	roles := make([]string, 0, len(snapshot.States))
	persistedAll := true
	for role, live := range snapshot.States {
		role = strings.TrimSpace(role)
		if role == "" {
			continue
		}
		if err := store.UpsertRoleLivePresence(ctx, role, string(live.State), snapshot.ObservedAt); err != nil {
			writeLine(stdout, "blocked_since role live presence persist failed for %s: %v", role, err)
			persistedAll = false
			continue
		}
		roles = append(roles, role)
	}
	// Do not prune a previously complete snapshot after a partial write failure.
	if persistedAll {
		if err := store.DeleteRoleLivePresenceExcept(ctx, roles); err != nil {
			writeLine(stdout, "blocked_since role live presence reap failed: %v", err)
		}
	}
}

func evaluateBlockedRoleEpisodes(ctx context.Context, store *db.Store, sink events.Sink, snapshot org.Snapshot, wakeAfter time.Duration, stdout io.Writer, now time.Time) error {
	if store == nil || sink == nil || wakeAfter <= 0 {
		return nil
	}
	blockedSubjects := map[string]string{}
	readySubjects := map[string]struct{}{}
	confirmedUnblocked := map[string]struct{}{}
	for role, live := range snapshot.States {
		role = strings.TrimSpace(role)
		if role == "" {
			continue
		}
		subject := "role:" + role
		switch live.State {
		case org.StateBlocked:
			blockedSubjects[subject] = role
			if err := store.UpsertBlockedEpisode(ctx, subject, snapshot.ObservedAt, now); err != nil {
				writeLine(stdout, "blocked_since role %s episode upsert failed: %v", role, err)
				continue
			}
			readySubjects[subject] = struct{}{}
		case org.StateIdle, org.StateWorking, org.StateInputPending, org.StateDone:
			// A DEFINITIVE non-blocked observation is the only thing that closes an
			// episode. StateUnknown — or a role absent from the snapshot (pane recycle,
			// transient agent_status, a brief exact-label mismatch) — is ambiguous and
			// MUST NOT clear the episode, else a momentary blip would discard the
			// accrued blocked duration and reset the wake timer.
			confirmedUnblocked[subject] = struct{}{}
		}
	}

	episodes, err := store.ListBlockedEpisodes(ctx)
	if err != nil {
		return err
	}
	staleBefore := now.Add(-blockedEpisodeStaleGap)
	for _, episode := range episodes {
		if !strings.HasPrefix(episode.Subject, "role:") {
			continue
		}
		if role, blocked := blockedSubjects[episode.Subject]; blocked {
			if _, ready := readySubjects[episode.Subject]; !ready {
				continue
			}
			subjectID := "org-blocked:" + role
			if err := emitBlockedSinceEpisode(ctx, store, sink, episode, subjectID, subjectID, "", "role "+role, wakeAfter, now); err != nil {
				writeLine(stdout, "blocked_since role %s emit failed: %v", role, err)
			}
			continue
		}
		// Not observed blocked this tick. Clear on a DEFINITIVE non-blocked state, or
		// once the episode has gone STALE (not re-observed blocked within the gap) —
		// reaping a role gone permanently unknown/absent without letting a single
		// transient blip discard the accrued duration or leak the row forever.
		if _, confirmed := confirmedUnblocked[episode.Subject]; confirmed || blockedEpisodeStale(episode.UpdatedAt, staleBefore) {
			if err := store.ClearBlockedEpisode(ctx, episode.Subject); err != nil {
				writeLine(stdout, "blocked_since role episode clear failed for %s: %v", episode.Subject, err)
			}
		}
	}
	return nil
}

func evaluateInputPendingRoleEpisodes(ctx context.Context, store *db.Store, sink events.Sink, snapshot org.Snapshot, wakeAfter time.Duration, stdout io.Writer, now time.Time) error {
	if store == nil || sink == nil || wakeAfter <= 0 {
		return nil
	}
	pendingSubjects := map[string]string{}
	readySubjects := map[string]struct{}{}
	confirmedNotPending := map[string]struct{}{}
	for role, live := range snapshot.States {
		role = strings.TrimSpace(role)
		if role == "" {
			continue
		}
		subject := "input-pending:role:" + role
		switch live.State {
		case org.StateInputPending:
			pendingSubjects[subject] = role
			if err := store.UpsertBlockedEpisode(ctx, subject, snapshot.ObservedAt, now); err != nil {
				writeLine(stdout, "input_pending role %s episode upsert failed: %v", role, err)
				continue
			}
			readySubjects[subject] = struct{}{}
		case org.StateIdle, org.StateWorking, org.StateBlocked, org.StateDone:
			// Unknown or absent is ambiguous and preserves accrued duration through
			// a transient Herdr snapshot blip. Any concrete non-pending state closes
			// the episode.
			confirmedNotPending[subject] = struct{}{}
		}
	}

	episodes, err := store.ListBlockedEpisodes(ctx)
	if err != nil {
		return err
	}
	staleBefore := now.Add(-blockedEpisodeStaleGap)
	for _, episode := range episodes {
		if !strings.HasPrefix(episode.Subject, "input-pending:role:") {
			continue
		}
		if role, pending := pendingSubjects[episode.Subject]; pending {
			if _, ready := readySubjects[episode.Subject]; !ready {
				continue
			}
			if err := emitInputPendingEpisode(ctx, store, sink, episode, role, wakeAfter, now); err != nil {
				writeLine(stdout, "input_pending role %s emit failed: %v", role, err)
			}
			continue
		}
		if _, confirmed := confirmedNotPending[episode.Subject]; confirmed || blockedEpisodeStale(episode.UpdatedAt, staleBefore) {
			if err := store.ClearBlockedEpisode(ctx, episode.Subject); err != nil {
				writeLine(stdout, "input_pending role episode clear failed for %s: %v", episode.Subject, err)
			}
		}
	}
	return nil
}

func emitInputPendingEpisode(ctx context.Context, store *db.Store, sink events.Sink, episode db.BlockedEpisode, role string, wakeAfter time.Duration, now time.Time) error {
	now = now.UTC()
	pendingSince, pendingFor, due, err := blockedEpisodeDue(episode, wakeAfter, now)
	if err != nil {
		return err
	}
	if !due {
		return nil
	}
	if err := markBlockedEpisodeEmitted(ctx, store, episode, now); err != nil {
		return err
	}
	subjectID := "org-input-pending:" + role
	detail := fmt.Sprintf("role %s input pending %s (since %s)", role, pendingFor.Round(time.Second), pendingSince.UTC().Format(time.RFC3339))
	ev := events.NewEvent(events.EventOrgInputPending, subjectID, subjectID, "", string(org.StateInputPending), detail, now, workflow.RedactCommentText)
	ev.Cause = "input_pending_since"
	ev.WakeTargetRole = role
	events.EmitEvent(ctx, sink, ev)
	return nil
}

// blockedEpisodeStale reports whether an episode's last matching observation
// (updatedAt, fixed-width UTC) is at or before staleBefore. It is shared by the
// blocked and input-pending episode evaluators. An unparseable stamp is treated
// as stale so a malformed row can never linger forever.
func blockedEpisodeStale(updatedAt string, staleBefore time.Time) bool {
	parsed, err := time.Parse(db.BlockedEpisodeTimeLayout, strings.TrimSpace(updatedAt))
	if err != nil {
		return true
	}
	return !parsed.After(staleBefore)
}

func blockedEpisodeDue(episode db.BlockedEpisode, wakeAfter time.Duration, now time.Time) (time.Time, time.Duration, bool, error) {
	now = now.UTC()
	blockedSince, err := time.Parse(db.BlockedEpisodeTimeLayout, episode.BlockedSince)
	if err != nil {
		return time.Time{}, 0, false, fmt.Errorf("parse blocked_since %q: %w", episode.BlockedSince, err)
	}
	blockedFor := now.Sub(blockedSince)
	if blockedFor <= wakeAfter {
		return time.Time{}, 0, false, nil // not blocked long enough yet
	}
	// Re-nudge at most once per wakeAfter interval while the subject stays blocked
	// (an alert repeat_interval), rather than a single durable one-shot: a wake that
	// is dropped downstream (herdr briefly down, a transient sink, a mark-write
	// failure) self-heals on the next interval instead of being lost forever.
	if last := strings.TrimSpace(episode.EmittedAt); last != "" {
		if lastEmitted, err := time.Parse(db.BlockedEpisodeTimeLayout, last); err == nil && now.Sub(lastEmitted) <= wakeAfter {
			return time.Time{}, 0, false, nil // already nudged within the current interval
		}
	}
	return blockedSince, blockedFor, true, nil
}

func markBlockedEpisodeEmitted(ctx context.Context, store *db.Store, episode db.BlockedEpisode, now time.Time) error {
	// Mark BEFORE emit: a mark-write failure then means no emit this tick (retry
	// next tick, the gate is still open) — never a per-tick duplicate — and a
	// mark-success whose async wake is dropped re-nudges on the next interval.
	if err := store.MarkBlockedEpisodeEmitted(ctx, episode.Subject, now); err != nil {
		return fmt.Errorf("mark blocked episode emitted: %w", err)
	}
	return nil
}

func buildBlockedSinceEvent(subjectID, rootID, repo, detailSubject string, blockedSince time.Time, blockedFor time.Duration, now time.Time) events.Event {
	// Carry the stable first_since (blocked_since) so a consumer distinguishes a
	// re-nudge (same job_id + same since) from a genuinely fresh episode after a
	// re-block (same job_id, new since) — a repeat must not read as a fresh alert.
	detail := fmt.Sprintf("%s blocked %s (since %s)", detailSubject, blockedFor.Round(time.Second), blockedSince.UTC().Format(time.RFC3339))
	ev := events.NewEvent(events.EventJobBlocked, subjectID, rootID, repo, string(workflow.TaskBlocked), detail, now, workflow.RedactCommentText)
	ev.Cause = "blocked_since"
	return ev
}

func emitBlockedSinceEpisode(ctx context.Context, store *db.Store, sink events.Sink, episode db.BlockedEpisode, subjectID, rootID, repo, detailSubject string, wakeAfter time.Duration, now time.Time) error {
	now = now.UTC()
	blockedSince, blockedFor, due, err := blockedEpisodeDue(episode, wakeAfter, now)
	if err != nil {
		return err
	}
	if !due {
		return nil
	}
	if err := markBlockedEpisodeEmitted(ctx, store, episode, now); err != nil {
		return err
	}
	ev := buildBlockedSinceEvent(subjectID, rootID, repo, detailSubject, blockedSince, blockedFor, now)
	events.EmitEvent(ctx, sink, ev)
	return nil
}

type blockedTaskDigestItem struct {
	taskID       string
	blockedSince time.Time
	blockedFor   time.Duration
}

func sortBlockedTaskDigestItems(items []blockedTaskDigestItem) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].blockedFor == items[j].blockedFor {
			return items[i].taskID < items[j].taskID
		}
		return items[i].blockedFor > items[j].blockedFor
	})
}

func buildBlockedTaskDigestEvent(repo string, items []blockedTaskDigestItem, now time.Time) events.Event {
	oldest := items[0]
	suffix := ""
	if len(items) > 1 {
		suffix = fmt.Sprintf(" (+%d more)", len(items)-1)
	}
	// Carry the anchor's "(since ...)" the same way buildBlockedSinceEvent does
	// for the role path: JobID/RootID here is the oldest item's taskID, so a
	// consumer keying off (job_id, since) can still tell a re-nudge of the SAME
	// anchor apart from a fresh digest whose oldest task changed identity
	// between ticks.
	detail := fmt.Sprintf("%d PRs blocked — oldest %s (since %s) — %s%s",
		len(items), oldest.blockedFor.Round(time.Second), oldest.blockedSince.UTC().Format(time.RFC3339), oldest.taskID, suffix)
	ev := events.NewEvent(events.EventJobBlocked, oldest.taskID, oldest.taskID, repo, string(workflow.TaskBlocked), detail, now, workflow.RedactCommentText)
	ev.Cause = "blocked_since"
	return ev
}

func buildBlockedTaskAlertExhaustedEvent(repo string, item blockedTaskDigestItem, now time.Time) events.Event {
	detail := fmt.Sprintf("PR %s remains blocked after %d alerts over %s (since %s); alert ladder exhausted, PR remains queryable pending evidence disposal",
		item.taskID, blockedTaskMaxNudges, item.blockedFor.Round(time.Second), item.blockedSince.UTC().Format(time.RFC3339))
	ev := events.NewEvent(events.EventJobNeedsAttention, item.taskID, item.taskID, repo,
		string(workflow.TaskBlocked), detail, now, workflow.RedactCommentText)
	ev.Cause = "escalation"
	return ev
}

func taskEpisodeSubject(repo, taskID string) string {
	return "task:" + strings.TrimSpace(repo) + ":" + strings.TrimSpace(taskID)
}
