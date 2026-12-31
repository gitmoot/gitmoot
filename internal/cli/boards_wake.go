package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"github.com/gitmoot/gitmoot/internal/cockpit"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/org"
)

// A board wake cannot travel via a rule, a remote client or a pane fallback.
// A claim belongs to one generation, recipient and OMP connection only.
func (w jobWorker) deliverBoardWakes(ctx context.Context, rows []db.WakeOutboxObligation, delivery replyWakeDelivery) error {
	paths, err := pathsFromFlag(w.ConfigHome)
	if err != nil || paths.Database != w.Store.DatabasePath() {
		return db.ErrBoardUnavailable
	}
	role := rows[0].TargetRole
	ids := make([]int64, 0, min(len(rows), replyWakeMaxCoalescedItems))
	deferAll := func(reason string) error {
		for _, row := range rows {
			if row.LastError != reason {
				ids = append(ids, row.ID)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return w.Store.DeferMessageNotifications(ctx, ids, reason)
	}
	status, err := delivery.ready(ctx, role)
	if err != nil || status.reason != "" {
		return deferAll("board recipient unavailable")
	}
	if status.state != org.StateIdle || status.hostBusy {
		return deferAll("board recipient busy")
	}
	cfg, err := delivery.loadOrg()
	if err != nil {
		return deferAll("board recipient unavailable")
	}
	runtime := cockpit.New(cockpit.Options{HerdrBin: "herdr", OMPRuntimeDir: paths.OMPRuntimeDir()})
	pane, ok := (&eventRuleSink{wake: runtime}).resolveRolePane(ctx, cfg, role)
	if !ok {
		return deferAll("board recipient offline")
	}
	return sendBoardBatch(ctx, w.Store, paths, rows, pane, runtime.WakeIdleOMP)
}

type idleBoardSender func(context.Context, cockpit.NotificationTarget, string, func(context.Context, cockpit.OMPPeer) error) (bool, bool, error)

func sendBoardBatch(ctx context.Context, s *db.Store, paths config.Paths, rows []db.WakeOutboxObligation, pane cockpit.NotificationTarget, send idleBoardSender) error {
	role := rows[0].TargetRole
	var ids []int64
	var items []db.BoardChange
	var body strings.Builder
	for _, row := range rows {
		if len(ids) == replyWakeMaxCoalescedItems {
			break
		}
		item, err := s.AuthorizeBoardWake(ctx, row.ID, boardNow())
		if err != nil {
			if errors.Is(err, db.ErrBoardUnavailable) {
				const reason = "board recipient or evidence unavailable"
				if row.LastError != reason {
					if err := s.DeferMessageNotifications(ctx, []int64{row.ID}, reason); err != nil {
						return err
					}
				}
			} else if !errors.Is(err, db.ErrBoardConflict) && !errors.Is(err, db.ErrBoardClosed) && !errors.Is(err, db.ErrBoardStale) {
				return err
			}
			continue
		}
		if item.Recipient != role || row.TargetRole != role || row.SourceKind != db.WakeOutboxSourceBoard || row.SourceID != fmt.Sprintf("%d:%d", item.Epoch, item.Seq) {
			return db.ErrBoardUnavailable
		}
		if len(items) == 0 {
			fmt.Fprintf(&body, "Release board %s %s @%d revision %s. Verify current state, evidence, assignments and holds before acting. Not authorization. Inspect: gitmoot board waits --project %s --attempt %s --epoch %d\n", item.Project, item.Attempt, item.Epoch, item.Revision, item.Project, item.Attempt, item.Epoch)
		} else if item.Epoch != items[0].Epoch || item.Revision != items[0].Revision {
			return db.ErrBoardUnavailable
		}
		fmt.Fprintf(&body, "wake %d wait %s event %s %s next=%s\n", row.ID, item.SourceID, item.EventID, item.Kind, item.NextAction)
		ids = append(ids, row.ID)
		items = append(items, item)
	}
	if len(ids) == 0 {
		return nil
	}
	claimed, err := s.ClaimWakeOutbox(ctx, ids[0], ids[1:], boardNow())
	if err != nil || !claimed {
		return err
	}
	authorize := func(ctx context.Context, peer cockpit.OMPPeer) error {
		for i, id := range ids {
			item, err := s.AuthorizeBoardWake(ctx, id, boardNow())
			if err != nil {
				return err
			}
			if item.Recipient != role || item.EventID != items[i].EventID || item.Revision != items[i].Revision {
				return db.ErrBoardUnavailable
			}
		}
		b, err := config.LoadBoard(paths, items[0].Project)
		if err != nil {
			return db.ErrBoardUnavailable
		}
		pin, ok := b.Seats[role]
		if !ok || b.Mode != db.BoardModeSelective || b.Attempt != items[0].Attempt || pin.PID != peer.PID || pin.BootID != db.BootID() {
			return db.ErrBoardUnavailable
		}
		ticks, err := agyaddon.ProcessStartTime(peer.PID)
		if err != nil || ticks != pin.Start {
			return db.ErrBoardUnavailable
		}
		return nil
	}
	call, cancel := context.WithTimeout(ctx, eventRuleWakeTimeout)
	defer cancel()
	delivered, uncertain, err := send(call, pane, body.String(), authorize)
	write := context.WithoutCancel(ctx)
	at := time.Now().UTC()
	switch {
	case uncertain:
		return s.FinishWakeOutbox(write, ids, db.WakeOutboxStateDeliveryUnknown, "board admission unknown; inspect before taking action", at)
	case delivered:
		return s.FinishWakeOutbox(write, ids, db.WakeOutboxStateDelivered, "", at)
	default:
		reason := "board recipient unreachable"
		var deferred *cockpit.NotificationDeferred
		if errors.As(err, &deferred) {
			reason = "board recipient deferred or authorization changed"
		}
		return s.DeferAttemptedWakeOutbox(write, ids, reason, at)
	}
}
