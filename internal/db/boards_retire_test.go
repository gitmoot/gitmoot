package db

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

// reconciler authenticates role for reconciliation only.
func (f *boardFixture) reconciler(role string) BoardReconciler {
	f.t.Helper()
	f.policy.LocalRole = role
	r, err := f.s.AuthenticateBoardReconciler(context.Background(), boardTestProject)
	if err != nil {
		f.t.Fatalf("authenticate reconciler %s: %v", role, err)
	}
	return r
}

func boardHasKind(items []BoardChange, kind string) bool {
	return slices.ContainsFunc(items, func(c BoardChange) bool { return c.Kind == kind })
}

func TestBoardOwnerReconcilesRetiredWorkWhileOff(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	ask := f.question("ann", "bob", ref)
	f.exec(`INSERT INTO workflow_notes(id, workflow_id, body, repo) VALUES (7, 'w', 'direct follow-up', 'Example/Widget')`)
	lead := f.as("lead")
	f.policy.Mode = BoardModeOff

	in := BoardReconcile{OperationID: f.op(), Ref: ref, Fallbacks: []BoardFallback{{EventID: ask.EventID, SourceKind: "note", SourceID: "7"}}}
	_, err := f.s.ReconcileBoard(ctx, f.reconciler("lead"), in, boardTestNow)
	wantBoardErr(t, "reconciling before maintenance retired the board", err, ErrBoardConflict)
	f.maintain(boardTestNow)

	complete := f.policy
	for name, change := range map[string]func(*BoardPolicy){
		"a member":       func(p *BoardPolicy) { p.LocalRole = "ann" },
		"no proven role": func(p *BoardPolicy) { p.LocalRole = "" },
		"minimal off":    func(p *BoardPolicy) { *p = BoardPolicy{Mode: BoardModeOff, Activation: 1, LocalRole: "lead"} },
		"unknown mode":   func(p *BoardPolicy) { p.Mode = "" },
	} {
		change(&f.policy)
		_, err := f.s.AuthenticateBoardReconciler(ctx, boardTestProject)
		wantBoardErr(t, name, err, ErrBoardUnavailable)
		f.policy = complete
	}
	r := f.reconciler("lead")
	f.policy.Activation = 2
	_, err = f.s.ReconcileBoard(ctx, r, in, boardTestNow)
	wantBoardErr(t, "a reconciler of an earlier activation", err, ErrBoardUnavailable)
	f.policy = complete

	owed, err := f.s.UnresolvedBoard(ctx, r, BoardRef{Project: boardTestProject, Attempt: "r1"}, boardTestNow)
	if err != nil || owed.Ref != ref || owed.Remaining != 1 || len(owed.Items) != 1 || owed.Items[0].EventID != ask.EventID {
		t.Fatalf("unresolved = %+v, %v, want the open question", owed, err)
	}
	for range 2 {
		out, err := f.s.ReconcileBoard(ctx, r, in, boardTestNow)
		if err != nil || out.Remaining != 0 {
			t.Fatalf("reconcile = %+v, %v", out, err)
		}
	}
	_, err = f.s.BoardCurrent(ctx, lead, BoardRead{Ref: ref}, boardTestNow)
	wantBoardErr(t, "ordinary read while off", err, ErrBoardUnavailable)
	if got := f.maintain(boardTestNow.Add(BoardRetention)); got.Purged != 1 {
		t.Fatalf("maintain = %+v, want the reconciled board purged", got)
	}
}

func TestBoardFallbackMustCarryTheItem(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	ask := f.question("ann", "bob", ref)
	if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	note := func(id int, campaign, repo, body string) {
		f.exec(`INSERT INTO workflow_notes(id, workflow_id, repo, body) VALUES (?, ?, ?, ?)`, id, campaign, repo, body)
	}
	mail := func(id int, campaign, repo, kind, from, to string) {
		body := "please answer"
		if kind == "directive" {
			body = fmt.Sprintf("[org:directive to=%s from=%s ts=1] please answer", to, from)
		}
		note(id, campaign, repo, body)
		f.exec(`INSERT INTO messages(id, thread_id, sender, recipient, body, kind, source_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, id, from, to, body, kind, fmt.Sprint(id))
	}
	note(101, "w", boardTestProject, "follow-up")
	note(102, "w", "example/other", "follow-up")
	note(103, "w", "", "follow-up")
	mail(111, "w", boardTestProject, "directive", "lead", "bob")
	mail(112, "w", "example/other", "directive", "lead", "bob")
	mail(113, "w", boardTestProject, "directive", "lead", "bob")
	note(114, "w", "", "[org:directive-cancel id=113 by=lead] no longer needed")
	mail(121, "", "", "message", "ann", "bob")
	mail(122, "", "", "message", "ann", "carol")
	mail(123, "", "", "message", "lead", "ann")
	note(124, "elsewhere", "example/other", "campaign of another project")
	mail(125, "elsewhere", "", "message", "ann", "bob")
	for id, fact := range map[int][3]string{
		131: {"bob", boardTestProject, "waiting"}, 132: {"bob", "example/other", "waiting"},
		133: {"bob", boardTestProject, "expired"}, 134: {"carol", boardTestProject, "waiting"},
	} {
		f.exec(`INSERT INTO awaited_facts(id, waiter_role, subject_kind, subject_key, deadline, state) VALUES (?, ?, 'review_verdict', ?, '2026-03-02', ?)`,
			id, fact[0], fact[1]+"#5@"+boardTestRevision, fact[2])
	}
	for id, job := range map[string][2]string{
		"job-ours": {boardTestProject, "queued"}, "job-other": {"example/other", "queued"}, "job-failed": {boardTestProject, "failed"},
	} {
		f.exec(`INSERT INTO jobs(id, agent, type, state, repo) VALUES (?, 'builder', 'implement', ?, ?)`, id, job[1], job[0])
	}

	for _, tc := range []struct {
		name, kind, id string
		ok             bool
	}{
		{"note", "note", "101", true},
		{"note of another project", "note", "102", false},
		{"note without a project", "note", "103", false},
		{"note as directive", "directive", "101", false},
		{"note as message", "message", "101", false},
		{"directive", "directive", "111", true},
		{"directive as note", "note", "111", false},
		{"directive as message", "message", "111", false},
		{"directive of another project", "directive", "112", false},
		{"cancelled directive", "directive", "113", false},
		{"cancellation as note", "note", "114", false},
		{"message to the asked role", "message", "121", true},
		{"message to an outsider", "message", "122", false},
		{"message to a member who does not owe it", "message", "123", false},
		{"message in another project's campaign", "message", "125", false},
		{"wait", "awaited_fact", "131", true},
		{"wait of another project", "awaited_fact", "132", false},
		{"expired wait", "awaited_fact", "133", false},
		{"outsider's wait", "awaited_fact", "134", false},
		{"job", "job", "job-ours", true},
		{"job of another project", "job", "job-other", false},
		{"failed job", "job", "job-failed", false},
		{"other spelling of an ID", "note", "0101", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.exec(`UPDATE board_changes SET fallback_kind = '', fallback_id = ''`)
			out, err := f.s.ReconcileBoard(ctx, f.reconciler("lead"), BoardReconcile{OperationID: f.op(), Ref: ref,
				Fallbacks: []BoardFallback{{EventID: ask.EventID, SourceKind: tc.kind, SourceID: tc.id}}}, boardTestNow)
			if tc.ok {
				if err != nil || out.Remaining != 0 {
					t.Fatalf("reconcile = %+v, %v, want it accepted", out, err)
				}
				return
			}
			wantBoardErr(t, tc.name, err, ErrBoardInvalid)
			if got := f.maintain(boardTestNow.Add(BoardRetention)); got.Purged != 0 {
				t.Fatalf("maintain = %+v, want the board kept", got)
			}
		})
	}
}

func TestBoardUncertainWakeHoldsUntilSettled(t *testing.T) {
	ctx := context.Background()
	for name, insert := range map[string]string{
		"own wake": `INSERT INTO wake_outbox(id, source_kind, source_id, target_role, coalesce_key, state)
			VALUES (2, 'board_change', ? || ':1', 'bob', 'k', 'delivery_unknown')`,
		"coalesced wake": `INSERT INTO wake_outbox(id, source_kind, source_id, target_role, coalesce_key, state, coalesced_into)
			VALUES (2, 'workflow_note', '9', 'bob', 'k', 'delivery_unknown', NULL),
				(1, 'board_change', ? || ':1', 'bob', 'k', 'superseded', 2)`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			f.exec(insert, f.open(0).Ref.Epoch)
			f.policy.Mode = BoardModeOff
			f.maintain(boardTestNow)
			later := boardTestNow.Add(BoardRetention)
			if got := f.maintain(later); got.Purged != 0 || len(got.Unreconciled) != 1 {
				t.Fatalf("maintain = %+v, want the uncertain delivery to hold the board", got)
			}
			wake, err := f.s.GetWakeOutbox(ctx, 2)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.s.RecoverWakeOutbox(ctx, wake, false, "bob confirmed it"); err != nil {
				t.Fatal(err)
			}
			if got := f.maintain(later); got.Purged != 1 {
				t.Fatalf("maintain = %+v, want the settled board purged", got)
			}
		})
	}
}

func TestBoardOwnerOutsideTheBoardMustEndItFirst(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	in := f.openInput(0)
	in.Members = []BoardMemberInput{in.Members[0], in.Members[2]}
	opened, err := f.s.OpenBoard(ctx, f.as("lead"), in, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	ask := f.question("bob", "lead", opened.Ref)
	f.policy.Owner = "ann"
	_, err = f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: opened.Ref}, boardTestNow)
	wantBoardErr(t, "reading a live board without membership", err, ErrBoardUnavailable)
	_, err = f.s.RevokeBoardMember(ctx, f.as("ann"), BoardRevoke{OperationID: f.op(), Ref: opened.Ref, Role: "bob"}, boardTestNow)
	wantBoardErr(t, "revoking on a live board without membership", err, ErrBoardUnavailable)
	if _, err := f.s.CloseBoard(ctx, f.as("ann"), BoardClose{OperationID: f.op(), Ref: opened.Ref}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	page, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: opened.Ref}, boardTestNow)
	if err != nil || len(page.Items) != 1 || page.Items[0].EventID != ask.EventID {
		t.Fatalf("ended board = %+v, %v, want the open question", page.Items, err)
	}
}

func TestBoardDeadOfferIsHistoryOnly(t *testing.T) {
	ctx := context.Background()
	hour := boardTestNow.Add(time.Hour)
	for name, tc := range map[string]struct{ claimExpires, offerExpires time.Time }{
		"offer expired": {offerExpires: hour},
		"claim expired": {claimExpires: hour},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			if err := f.s.SubscribeBoard(ctx, f.as("bob"), BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
				t.Fatal(err)
			}
			held, err := f.s.ClaimBoardWork(ctx, f.as("ann"), BoardClaim{OperationID: f.op(), Ref: ref, Action: BoardClaimReserve,
				Mode: BoardClaimExclusive, Scopes: []string{"api"}, ExpiresAt: tc.claimExpires}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			offer, err := f.s.PostBoardChange(ctx, f.as("ann"), BoardPost{OperationID: f.op(), Ref: ref, Kind: BoardKindReady,
				Basis: BoardBasisObserved, Scope: []string{"api"}, Recipient: "bob", NextAction: BoardActionAcceptTransfer,
				ClaimID: held.Claim.ClaimID, ExpiresAt: tc.offerExpires}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			read := func(view string, at time.Time) []BoardChange {
				t.Helper()
				var page BoardPage
				var err error
				if view == "current" {
					page, err = f.s.BoardCurrent(ctx, f.as("bob"), BoardRead{Ref: ref}, at)
				} else {
					page, err = f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref, Unread: view == "unread"}, at)
				}
				if err != nil {
					t.Fatal(err)
				}
				if !boardHasKind(page.Items, BoardKindClaim) {
					t.Fatalf("%s lost the claim: %+v", view, page.Items)
				}
				return page.Items
			}
			for _, view := range []string{"current", "unread", "history"} {
				if !boardHasKind(read(view, hour.Add(-time.Second)), BoardKindReady) {
					t.Errorf("%s misses the live offer", view)
				}
				if got := boardHasKind(read(view, hour), BoardKindReady); got != (view == "history") {
					t.Errorf("%s shows the dead offer: %v", view, got)
				}
			}
			if !tc.claimExpires.IsZero() {
				if _, err := f.s.ClaimBoardWork(ctx, f.as("bob"), BoardClaim{OperationID: f.op(), Ref: ref, Action: BoardClaimReserve,
					Mode: BoardClaimExclusive, Scopes: []string{"api"}}, hour); err != nil {
					t.Fatal(err)
				}
				if n := f.text(`SELECT COUNT(*) FROM board_changes WHERE seq = ? AND retired_seq = 0`, offer.Seq); n != "0" {
					t.Errorf("the offer outlived the claim it was for")
				}
			}
			closed, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, hour)
			if err != nil || len(closed.Unresolved) != 1 || closed.Unresolved[0].Kind != BoardKindClaim {
				t.Errorf("close = %+v, %v, want only the claim unresolved", closed.Unresolved, err)
			}
		})
	}
}

func TestBoardUnreadCursorIsItsOwn(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	if err := f.s.SubscribeBoard(ctx, f.as("bob"), BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	f.question("bob", "ann", ref) // his own, so it is in the history but not unread
	want := []string{f.question("ann", "bob", ref).EventID, f.question("ann", "bob", ref).EventID}

	first, err := f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref, Unread: true, Limit: 1}, boardTestNow)
	if err != nil || len(first.Items) != 1 || !first.More {
		t.Fatalf("first unread page = %+v, %v", first, err)
	}
	second, err := f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref, Unread: true, Cursor: first.Cursor}, boardTestNow)
	if err != nil || len(second.Items) != 1 || first.Items[0].EventID != want[0] || second.Items[0].EventID != want[1] {
		t.Fatalf("unread pages = %+v, %+v, %v, want %v", first.Items, second.Items, err, want)
	}
	_, err = f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref, Cursor: first.Cursor}, boardTestNow)
	wantBoardErr(t, "unread cursor for the full history", err, ErrBoardStale)
	_, err = f.s.BoardChanges(ctx, f.as("bob"), BoardRead{Ref: ref, Unread: true, Cursor: first.ChangesCursor}, boardTestNow)
	wantBoardErr(t, "history cursor for unread", err, ErrBoardStale)
}

func TestBoardReplacementReplaysUnchanged(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	first := f.open(0).Ref
	ask := f.question("ann", "bob", first)
	in := f.openInput(first.Epoch)
	replace := func() string {
		t.Helper()
		out, err := f.s.OpenBoard(ctx, f.as("lead"), in, boardTestNow)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	before := replace()
	f.exec(`INSERT INTO workflow_notes(id, workflow_id, body, repo) VALUES (7, 'w', 'direct follow-up', ?)`, boardTestProject)
	if _, err := f.s.ReconcileBoard(ctx, f.reconciler("lead"), BoardReconcile{OperationID: f.op(), Ref: first,
		Fallbacks: []BoardFallback{{EventID: ask.EventID, SourceKind: "note", SourceID: "7"}}}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	if after := replace(); after != before {
		t.Fatalf("replay = %s, want the original %s", after, before)
	}
}
