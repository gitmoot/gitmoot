package cli

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/org"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func handoffMail(t *testing.T, s *db.Store, id int64, want int) {
	t.Helper()
	all, err := s.ListMessageThread(t.Context(), id, "worker", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, m := range all {
		if m.Kind != "handoff_request" && m.Kind != "handoff_check" {
			continue
		}
		if m.ThreadID != id || m.ReplyTo != id || m.Sender != db.MessageSystemSender || m.Recipient != "worker" {
			t.Fatalf("misrouted follow-up: %+v", m)
		}
		count++
	}
	if count != want {
		t.Fatalf("got %d follow-ups for %d, want %d: %+v", count, id, want, all)
	}
}

func TestHandoffSameThreadOverdueAndTimelyProgress(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, time.Hour, 2)
	s := openDirectiveTTLStore(t, home)
	defer func() { _ = s.Close() }()
	sink := &recordingSink{}
	root, err := s.CreateHandoff(ctx, db.Message{Sender: "sender", Recipient: "worker", Body: "check the fixture"})
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := s.CreateMessage(ctx, db.Message{Sender: "sender", Recipient: "worker", Body: "handoff: check this too"})
	if err != nil {
		t.Fatal(err)
	}
	at := parseTranscriptStoreTime(root.CreatedAt)
	sweepDirectives(t, s, sink, cfg, at.Add(10*time.Minute))
	handoffMail(t, s, root.ID, 0)
	sweepDirectives(t, s, sink, cfg, at.Add(11*time.Minute))
	handoffMail(t, s, root.ID, 1)
	handoffMail(t, s, ordinary.ID, 0)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openDirectiveTTLStore(t, home)
	sweepDirectives(t, s, sink, cfg, at.Add(12*time.Minute))
	handoffMail(t, s, root.ID, 1)
	accept, err := s.UpdateHandoff(ctx, root.ID, "worker", "accept", "", time.Time{})
	if err != nil || accept.Lifecycle != "accepted" {
		t.Fatalf("accept: %+v %v", accept, err)
	}
	replay, err := s.UpdateHandoff(ctx, root.ID, "worker", "accept", "", time.Time{})
	if err != nil || replay.ID != accept.ID {
		t.Fatalf("duplicate acceptance: %+v %v", replay, err)
	}
	reply, err := s.CreateMessage(ctx, db.Message{Sender: "worker", ReplyTo: root.ID, Body: "the first check passed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ExecForTest(ctx, `UPDATE workflow_notes SET created_at=? WHERE id=?`, at.Add(55*time.Minute).Format(time.DateTime), reply.ID); err != nil {
		t.Fatal(err)
	}
	sweepDirectives(t, s, sink, cfg, at.Add(61*time.Minute))
	handoffMail(t, s, root.ID, 1)
	sweepDirectives(t, s, sink, cfg, at.Add(116*time.Minute))
	handoffMail(t, s, root.ID, 2)
	until := at.Add(6 * time.Hour)
	if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "wait", "waiting for approval", until); err != nil {
		t.Fatal(err)
	}
	sweepDirectives(t, s, sink, cfg, until)
	handoffMail(t, s, root.ID, 2)
	sweepDirectives(t, s, sink, cfg, until.Add(time.Second))
	sweepDirectives(t, s, sink, cfg, until.Add(3*time.Hour))
	handoffMail(t, s, root.ID, 3)
}

func TestHandoffDirectiveNeedsItsRecipient(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, time.Hour, 3)
	s := openDirectiveTTLStore(t, home)
	defer s.Close()
	root, _, err := s.InsertReplacingOrgDirective(ctx, db.WorkflowNote{Author: "sender", Body: workflow.FormatOrgDirectiveNote("sender", "worker", "", "check fixture"), AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []struct{ by, kind, body string }{{"sender", "ack", workflow.FormatOrgDirectiveAckNote(root.ID, "sender")}, {"worker", "delivered", workflow.FormatOrgDirectiveDeliveredNote(root.ID, "worker")}} {
		if ok, err := s.InsertOrgDirectiveReceipt(ctx, db.WorkflowNote{Author: v.by, Body: v.body}, root.ID, v.kind); err != nil || !ok {
			t.Fatalf("%s: %v %v", v.kind, ok, err)
		}
	}
	if m, err := s.GetMessage(ctx, root.ID, "worker"); err != nil || m.Lifecycle != "pending" {
		t.Fatalf("not accepted: %+v %v", m, err)
	}
	at := parseTranscriptStoreTime(root.CreatedAt)
	sink := &recordingSink{}
	sweepDirectives(t, s, sink, cfg, at.Add(11*time.Minute))
	handoffMail(t, s, root.ID, 1)
	if ok, err := s.InsertOrgDirectiveReceipt(ctx, db.WorkflowNote{Author: "worker", Body: workflow.FormatOrgDirectiveAckNote(root.ID, "worker")}, root.ID, "ack"); err != nil || !ok {
		t.Fatalf("target ack: %v %v", ok, err)
	}
	sweepDirectives(t, s, sink, cfg, at.Add(12*time.Minute))
	handoffMail(t, s, root.ID, 1)
	if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "accept", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	now := at.Add(61 * time.Minute)
	if err := s.UpsertRoleLivePresence(ctx, "worker", string(org.StateWorking), now); err != nil {
		t.Fatal(err)
	}
	sweepDirectives(t, s, sink, cfg, now)
	handoffMail(t, s, root.ID, 2)
	if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "blocked", "awaiting approval", time.Time{}); err != nil {
		t.Fatal(err)
	}
	sweepDirectives(t, s, sink, cfg, now.Add(8*time.Hour))
	handoffMail(t, s, root.ID, 2)
	if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "update", "approved", time.Time{}); err != nil {
		t.Fatal(err)
	}
	threads, err := s.DirectiveHandoffs(ctx, []db.OrgDirectiveObligation{{WorkflowNote: root}})
	h := threads[root.ID]
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.InsertReplacingOrgDirective(ctx, db.WorkflowNote{Author: "sender", Body: workflow.FormatOrgDirectiveNote("sender", "worker", "", "revised"), AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective}, []int64{root.ID}, func(id, by int64) string { return workflow.FormatOrgDirectiveReplacedNote(id, "sender", by) }); err != nil {
		t.Fatal(err)
	}
	if sent, err := s.QueueHandoffFollowup(ctx, h, now.Add(9*time.Hour), 3, "stale notice"); err != nil || sent {
		t.Fatalf("superseded follow-up: %v %v", sent, err)
	}
	sweepDirectives(t, s, sink, cfg, now.Add(10*time.Hour))
	handoffMail(t, s, root.ID, 2)
}

func TestHandoffSenderNotifiedWhenFirstReminderExhaustsBudget(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, time.Hour, 1)
	s := openDirectiveTTLStore(t, home)
	defer s.Close()
	root, _, err := s.InsertReplacingOrgDirective(ctx, db.WorkflowNote{
		Author: "sender", Body: workflow.FormatOrgDirectiveNote("sender", "worker", "", "finish fixture"),
		AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective,
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "accept", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	now := time.Now().UTC()
	sweepDirectives(t, s, sink, cfg, now.Add(61*time.Minute))
	sweepDirectives(t, s, sink, cfg, now.Add(3*time.Hour))
	handoffMail(t, s, root.ID, 1)
	if got := sink.byType(events.EventJobNeedsAttention); len(got) != 1 || !strings.Contains(got[0].Detail, "no earlier progress checks; final check just queued") {
		t.Fatalf("first reminder is not an unanswered check: %+v", got)
	}
	if mail := directiveSystemMail(t, s, "sender"); len(mail) != 1 || !strings.Contains(mail[0].Body, fmt.Sprintf("Your directive %d to worker is overdue", root.ID)) {
		t.Fatalf("sender should hear once at exhaustion: %+v", mail)
	}
	if item := readDirectiveTTLObligation(t, s, root.ID); item.ExhaustedAt == "" || item.SenderNotifiedAt == "" {
		t.Fatalf("missing exhaustion or sender notice: %+v", item)
	}
}

func TestHandoffEscalationCountsEarlierReplies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies int
	}{
		{"silent", 0},
		{"multiple updates to one check", 1},
		{"responding but incomplete", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			s := openDirectiveTTLStore(t, home)
			defer s.Close()
			cfg := writeDirectiveTTLConfig(t, home, "supervisor", time.Minute, time.Hour, 3)
			root, _, err := s.InsertReplacingOrgDirective(ctx, db.WorkflowNote{
				Author: "sender", Body: workflow.FormatOrgDirectiveNote("sender", "worker", "", "finish fixture"),
				AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective,
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "accept", "", time.Time{}); err != nil {
				t.Fatal(err)
			}
			sink := &recordingSink{}
			start := time.Now().UTC()
			for i := 1; i <= 2; i++ {
				now := start.Add(time.Duration(i) * 61 * time.Minute)
				sweepDirectives(t, s, sink, cfg, now)
				handoffMail(t, s, root.ID, i)
				rows, err := s.ListWakeOutboxObligationsForRole(ctx, "worker", now)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows.Pending {
					if row.MessageKind != "handoff_check" {
						continue
					}
					if ok, err := s.ClaimWakeOutbox(ctx, row.ID, nil, now); err != nil || !ok {
						t.Fatalf("claim check: %t %v", ok, err)
					}
					if err := s.FinishWakeOutbox(ctx, []int64{row.ID}, db.WakeOutboxStateDelivered, "", now); err != nil {
						t.Fatal(err)
					}
				}
				if i <= tc.replies {
					if i == 1 {
						for range 2 {
							if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "update", "in progress", time.Time{}); err != nil {
								t.Fatal(err)
							}
						}
					} else if _, err := s.CreateMessage(ctx, db.Message{Sender: "worker", ReplyTo: root.ID, Body: "still working"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := sink.byType(events.EventJobNeedsAttention); len(got) != 0 {
				t.Fatalf("early escalation: %+v", got)
			}
			sweepDirectives(t, s, sink, cfg, start.Add(183*time.Minute))
			sweepDirectives(t, s, sink, cfg, start.Add(5*time.Hour))
			handoffMail(t, s, root.ID, 3)
			got := sink.byType(events.EventJobNeedsAttention)
			want := fmt.Sprintf("incomplete; recipient replied after %d of 2 earlier progress checks; final check just queued", tc.replies)
			if len(got) != 1 || got[0].WakeTargetRole != "supervisor" || !strings.Contains(got[0].Detail, want) {
				t.Fatalf("want one supervisor escalation with %q, got %+v", want, got)
			}
		})
	}
}

func TestHandoffFollowupSerializesWithProgress(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	first := openDirectiveTTLStore(t, home)
	defer first.Close()
	second := openDirectiveTTLStore(t, home)
	defer second.Close()
	for i, action := range []string{"update", "done", "cancel", "blocked"} {
		root, err := first.CreateHandoff(ctx, db.Message{Sender: "sender", Recipient: "worker", Body: fmt.Sprintf("check %d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := first.UpdateHandoff(ctx, root.ID, "worker", "accept", "", time.Time{}); err != nil {
			t.Fatal(err)
		}
		rows, err := first.PeerHandoffs(ctx)
		if err != nil || len(rows) == 0 {
			t.Fatalf("peer list: %v %v", rows, err)
		}
		h := rows[len(rows)-1]
		at := parseTranscriptStoreTime(h.AcceptedAt).Add(2 * time.Hour)
		var wg sync.WaitGroup
		for _, s := range []*db.Store{first, second} {
			wg.Go(func() {
				if _, err := s.QueueHandoffFollowup(ctx, h, at, 3, ""); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		handoffMail(t, first, root.ID, 1)
		rows, err = first.PeerHandoffs(ctx)
		if err != nil || len(rows) == 0 {
			t.Fatalf("updated clock: %v %v", rows, err)
		}
		h = rows[len(rows)-1]
		by, text := "worker", ""
		if action == "cancel" {
			by = "sender"
		}
		if action == "update" || action == "blocked" {
			text = "fixture"
		}
		if _, err := second.UpdateHandoff(ctx, root.ID, by, action, text, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if sent, err := first.QueueHandoffFollowup(ctx, h, at.Add(2*time.Hour), 3, ""); err != nil || sent {
			t.Fatalf("stale %s: %v %v", action, sent, err)
		}
		handoffMail(t, first, root.ID, 1)
	}
}

func TestHandoffIdleDrainRechecksAfterClaim(t *testing.T) {
	ctx := t.Context()
	s, sink, wake, home := replyWakeTestHarness(t, []replyWakeTestRole{{"owner", "w1:p0"}, {"sender", "w1:p1"}, {"worker", "w1:p2"}})
	cfg := writeDirectiveTTLConfig(t, t.TempDir(), "supervisor", time.Minute, time.Hour, 2)
	peer, err := s.CreateHandoff(ctx, db.Message{Sender: "sender", Recipient: "worker", Body: "peer"})
	if err != nil {
		t.Fatal(err)
	}
	d, _, err := s.InsertReplacingOrgDirective(ctx, db.WorkflowNote{Author: "sender", Body: workflow.FormatOrgDirectiveNote("sender", "worker", "", "directive"), AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The initial wake has already arrived. Nothing else is queued to wake the seat.
	drainReplyWakeAfterAllRowsAreDue(t, s, sink)
	base := wake.promptCalls
	now := time.Now().UTC().Add(2 * time.Minute)
	sweepDirectives(t, s, &recordingSink{}, cfg, now)
	sweepDirectives(t, s, &recordingSink{}, cfg, now.Add(time.Hour))
	var ids []string
	for _, id := range []int64{peer.ID, d.ID} {
		handoffMail(t, s, id, 1)
		thread, err := s.ListMessageThread(ctx, id, "worker", 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range thread {
			if m.Kind == "handoff_request" {
				ids = append(ids, fmt.Sprint(m.ID))
			}
		}
	}
	working := true
	resolve := func(ctx context.Context) (replyWakeDelivery, error) {
		x, err := replyWakeTestDeliveryResolver(sink)(ctx)
		x.ready = func(ctx context.Context, role string) (messageRecipientStatus, error) {
			if working {
				return messageRecipientStatus{state: org.StateWorking}, nil
			}
			return messageRecipientReadiness(home)(ctx, role)
		}
		return x, err
	}
	drain := func() {
		t.Helper()
		if _, err := drainReplyWakeOutboxWithHealth(ctx, s, now.Add(4*time.Hour), replyWakeCoalescingWindow, resolve); err != nil {
			t.Fatal(err)
		}
	}
	drain()
	if wake.promptCalls != base {
		t.Fatal("interrupted working recipient")
	}
	working = false
	drain()
	drain()
	if wake.promptCalls != base+1 || wake.pane != "w1:p2" || len(ids) != 2 || !strings.Contains(wake.prompt, strings.Join(ids, ", ")) && !strings.Contains(wake.prompt, ids[1]+", "+ids[0]) {
		t.Fatalf("want one coalesced idle notification, ids=%v prompts=%v", ids, wake.prompts)
	}
	for _, id := range []int64{peer.ID, d.ID} {
		if _, err := s.UpdateHandoff(ctx, id, "worker", "accept", "", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	sweepDirectives(t, s, &recordingSink{}, cfg, now.Add(2*time.Hour))
	rows, err := s.ListWakeOutboxObligationsForRole(ctx, "worker", now)
	if err != nil {
		t.Fatal(err)
	}
	var claims []int64
	for _, row := range rows.Pending {
		if row.MessageKind == "handoff_check" {
			claims = append(claims, row.ID)
		}
	}
	if len(claims) != 2 {
		t.Fatalf("progress claims: %+v", rows.Pending)
	}
	if ok, err := s.ClaimWakeOutbox(ctx, claims[0], claims[1:], now); err != nil || !ok {
		t.Fatalf("claim %t %v", ok, err)
	}
	if _, err := s.UpdateHandoff(ctx, d.ID, "worker", "update", "made progress", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.CheckHandoffBatch(ctx, claims, "worker"); err != nil || ok {
		t.Fatalf("stale batch: %t %v", ok, err)
	}
	rows, err = s.ListWakeOutboxObligationsForRole(ctx, "worker", now)
	if err != nil || len(rows.Pending) != 1 || rows.Pending[0].MessageThreadID != peer.ID {
		t.Fatalf("survivor %+v %v", rows.Pending, err)
	}
}

func TestHandoffRefusalAndBlockAreNotAcceptance(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", time.Minute, time.Hour, 2)
	s := openDirectiveTTLStore(t, home)
	defer s.Close()
	for _, kind := range []string{"directive", "peer"} {
		for _, response := range []string{"blocked", "refused"} {
			var id int64
			if kind == "directive" {
				id, _ = runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "test work")
				messageCLI(t, home, "worker", "directive", "ack", fmt.Sprint(id))
			} else {
				p, err := s.CreateHandoff(ctx, db.Message{Sender: "sender", Recipient: "worker", Body: "peer"})
				if err != nil {
					t.Fatal(err)
				}
				id = p.ID
			}
			handoffCLI(t, home, "worker", response, fmt.Sprint(id), "no access")
			m, err := s.GetMessage(ctx, id, "sender")
			if err != nil || m.Lifecycle != response {
				t.Fatalf("%s %s: %+v %v", kind, response, m, err)
			}
			sweepDirectives(t, s, &recordingSink{}, cfg, time.Now().Add(2*time.Hour))
			handoffMail(t, s, id, 0)
			a, err := s.UpdateHandoff(ctx, id, "worker", "accept", "", time.Time{})
			if response == "refused" && err == nil || response == "blocked" && (err != nil || a.Lifecycle != "accepted") {
				t.Fatalf("%s after %s: %+v %v", kind, response, a, err)
			}
		}
	}
}

func TestHandoffDeferredEscalationReleasesCampaign(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%t", accepted), func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			cfg := writeDirectiveTTLConfig(t, home, "supervisor", time.Hour, time.Hour, 2)
			s := openDirectiveTTLStore(t, home)
			defer s.Close()
			send := func(accept bool) int64 {
				root, _, err := s.InsertReplacingOrgDirective(ctx, db.WorkflowNote{Author: "sender", Body: workflow.FormatOrgDirectiveNote("sender", "worker", "", "check"), AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective}, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if accept {
					if _, err := s.UpdateHandoff(ctx, root.ID, "worker", "accept", "", time.Time{}); err != nil {
						t.Fatal(err)
					}
				}
				return root.ID
			}
			first, second := send(accepted), send(true)
			sink := &recordingSink{}
			now := time.Now().UTC()
			sweepDirectives(t, s, sink, cfg, now.Add(61*time.Minute))
			sweepDirectives(t, s, sink, cfg, now.Add(130*time.Minute))
			handoffMail(t, s, first, 1)
			handoffMail(t, s, second, 0)
			if len(sink.byType(events.EventJobNeedsAttention)) != 0 {
				t.Fatal("premature escalation")
			}
			for range 2 {
				sweepDirectives(t, s, sink, cfg, now.Add(181*time.Minute))
			}
			if got := sink.byType(events.EventJobNeedsAttention); len(got) != 1 || got[0].WakeTargetRole != "supervisor" {
				t.Fatalf("want one escalation to supervisor: %+v", got)
			}
			handoffMail(t, s, first, 1)
			handoffMail(t, s, second, 1)
			if !accepted {
				if _, err := s.UpdateHandoff(ctx, first, "worker", "accept", "", time.Time{}); err != nil {
					t.Fatal(err)
				}
				sweepDirectives(t, s, sink, cfg, now.Add(182*time.Minute))
				handoffMail(t, s, first, 2)
			}
		})
	}
}

func TestHandoffNoRetroactiveAcceptanceDemands(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", time.Minute, time.Hour, 2)
	s := openDirectiveTTLStore(t, home)
	defer s.Close()
	sink := &recordingSink{}
	now := time.Now().UTC()
	for _, kind := range []string{"ack", "delivered"} {
		d, _, err := s.InsertReplacingOrgDirective(ctx, db.WorkflowNote{Author: "sender", Body: workflow.FormatOrgDirectiveNote("sender", "worker", "", "old"), AddressedTarget: "worker", AddressedWakeKind: db.WakeOutboxKindDirective}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		body := workflow.FormatOrgDirectiveAckNote(d.ID, "worker")
		if kind == "delivered" {
			body = workflow.FormatOrgDirectiveDeliveredNote(d.ID, "worker")
		}
		// During rollback the previous binary still uses its original column
		// list. A receipt then is newer than the upgrade, but still legacy.
		if err := s.ExecForTest(ctx, `INSERT INTO workflow_notes(workflow_id, author, body, repo, directive_done_ttl_seconds)
			VALUES (?, 'worker', ?, '', -1)`, d.WorkflowID, body); err != nil {
			t.Fatal(err)
		}
		sweepDirectives(t, s, sink, cfg, now.Add(24*time.Hour))
		handoffMail(t, s, d.ID, 0)
		if m, err := s.GetMessage(ctx, d.ID, "worker"); err != nil || m.Lifecycle == "accepted" {
			t.Fatalf("implied ownership: %+v %v", m, err)
		}
		if _, err := s.UpdateHandoff(ctx, d.ID, "worker", "accept", "", time.Time{}); err != nil {
			t.Fatal(err)
		}
		sweepDirectives(t, s, sink, cfg, now.Add(2*time.Hour))
		handoffMail(t, s, d.ID, 1)
		if _, err := s.InsertOrgDirectiveReceipt(ctx, db.WorkflowNote{Author: "worker", Body: workflow.FormatOrgDirectiveDoneNote(d.ID, "worker")}, d.ID, "done"); err != nil {
			t.Fatal(err)
		}
	}
}
