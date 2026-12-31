package db

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// reconcileOne links one item to one fallback, after forgetting earlier links.
func (f *boardFixture) reconcileOne(ref BoardRef, eventID, kind string, id int) (BoardReconciled, error) {
	f.t.Helper()
	f.exec(`UPDATE board_changes SET fallback_kind = '', fallback_id = ''`)
	return f.s.ReconcileBoard(context.Background(), f.reconciler("lead"), BoardReconcile{OperationID: f.op(), Ref: ref,
		Fallbacks: []BoardFallback{{EventID: eventID, SourceKind: kind, SourceID: fmt.Sprint(id)}}}, boardTestNow)
}

func TestBoardWaitFallbackNeedsItsRoleAndALiveDeadline(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	ask := f.question("ann", "bob", ref)
	if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	at := func(d time.Duration) string { return boardTestNow.Add(d).Format(time.RFC3339Nano) }
	wait := func(id int, waiter string, pr int, head, deadline, state string) {
		f.exec(`INSERT INTO awaited_facts(id, waiter_role, subject_kind, subject_key, deadline, state) VALUES (?, ?, 'review_verdict', ?, ?, ?)`,
			id, waiter, fmt.Sprintf("%s#%d@%s", boardTestProject, pr, head), deadline, state)
	}
	newer := strings.Repeat("b", 40)
	wait(1, "bob", 1, boardTestRevision, at(time.Second), "waiting")
	wait(2, "lead", 1, boardTestRevision, at(time.Hour), "waiting")
	wait(3, "bob", 2, boardTestRevision, at(-time.Hour), "satisfied")
	wait(4, "ann", 1, boardTestRevision, at(time.Hour), "waiting")
	wait(5, "ann", 2, boardTestRevision, at(-time.Hour), "satisfied")
	wait(6, "bob", 3, boardTestRevision, at(0), "waiting")
	wait(7, "bob", 4, boardTestRevision, at(-time.Hour), "waiting")
	wait(8, "bob", 5, boardTestRevision, at(time.Hour), "waiting")
	wait(9, "bob", 6, boardTestRevision, "", "waiting")
	wait(20, "bob", 4, newer, at(time.Hour), "waiting")
	wait(21, "bob", 5, newer, at(time.Hour), "waiting")

	for _, tc := range []struct {
		name string
		id   int
		ok   bool
	}{
		{"asked role", 1, true},
		{"owner taking over", 2, true},
		{"answered before its deadline", 3, true},
		{"another member", 4, false},
		{"another member, answered", 5, false},
		{"due right now", 6, false},
		{"due, and replaced by a newer head", 7, false},
		{"not due, but replaced by a newer head", 8, false},
		{"no deadline", 9, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := f.reconcileOne(ref, ask.EventID, "awaited_fact", tc.id)
			if tc.ok {
				if err != nil || out.Remaining != 0 {
					t.Fatalf("reconcile = %+v, %v, want it accepted", out, err)
				}
				return
			}
			wantBoardErr(t, tc.name, err, ErrBoardInvalid)
			if got := f.maintain(boardTestNow.Add(BoardRetention)); got.Purged != 0 || len(got.Unreconciled) != 1 {
				t.Fatalf("maintain = %+v, want the board kept", got)
			}
		})
	}
}

func TestBoardDirectObligationsSurviveOptOut(t *testing.T) {
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	ask := f.question("ann", "bob", ref)
	if _, err := f.s.CloseBoard(t.Context(), f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	f.policy.Members = []string{"lead", "ann"}
	const body = "[org:directive to=bob from=lead ts=1] please answer"
	for i, repo := range []string{"", "example/other", boardTestProject} {
		id := i + 1
		f.exec(`INSERT INTO workflow_notes(id, workflow_id, repo, body) VALUES (?, '', ?, ?)`, id, repo, body)
		f.exec(`INSERT INTO messages(id, thread_id, sender, recipient, body, kind, source_id) VALUES (?, ?, 'lead', 'bob', ?, 'directive', ?)`,
			id, id, body, fmt.Sprint(id))
		out, err := f.reconcileOne(ref, ask.EventID, "directive", id)
		if repo != boardTestProject {
			wantBoardErr(t, "no matching project after opt-out", err, ErrBoardInvalid)
		} else if err != nil || out.Remaining != 0 {
			t.Fatalf("direct assignment after opt-out: %+v, %v", out, err)
		}
	}
	f.exec(`INSERT INTO awaited_facts(id, waiter_role, subject_kind, subject_key, deadline, state)
		VALUES (1, 'bob', 'review_verdict', ?, '2026-03-02', 'waiting')`, boardTestProject+"#5@"+boardTestRevision)
	if out, err := f.reconcileOne(ref, ask.EventID, "awaited_fact", 1); err != nil || out.Remaining != 0 {
		t.Fatalf("direct wait after opt-out: %+v, %v", out, err)
	}
}

func TestBoardClaimFallbackUsesHolderAtRetirement(t *testing.T) {
	ctx := t.Context()
	for _, delta := range []time.Duration{-time.Second, 0, time.Second} {
		t.Run(delta.String(), func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			end := boardTestNow.Add(time.Hour)
			held, err := f.s.ClaimBoardWork(ctx, f.as("ann"), BoardClaim{OperationID: f.op(), Ref: ref,
				Action: BoardClaimReserve, Mode: BoardClaimExclusive, Scopes: []string{"api"}, ExpiresAt: end.Add(delta)}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, end); err != nil {
				t.Fatal(err)
			}
			f.exec(`INSERT INTO workflow_notes(id, workflow_id, body) VALUES (1, '', 'take api')`)
			f.exec(`INSERT INTO messages(id, thread_id, sender, recipient, body, kind, source_id)
				VALUES (1, 1, 'lead', 'bob', 'take api', 'message', '1')`)
			out, err := f.s.ReconcileBoard(ctx, f.reconciler("lead"), BoardReconcile{OperationID: f.op(), Ref: ref,
				Fallbacks: []BoardFallback{{EventID: held.Claim.EventID, SourceKind: "message", SourceID: "1"}}}, end.Add(time.Hour))
			if delta > 0 {
				wantBoardErr(t, "still held at close", err, ErrBoardInvalid)
			} else if err != nil || out.Remaining != 0 {
				t.Fatalf("assign expired claim: %+v, %v", out, err)
			}
		})
	}
}

func TestBoardMailFallbackMustReachWhoOwesTheItem(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	ask := f.question("ann", "bob", ref).EventID
	held := f.reserve("ann", ref, BoardClaimExclusive, "ui")
	left, err := f.s.ClaimBoardWork(ctx, f.as("ann"), BoardClaim{OperationID: f.op(), Ref: ref, Action: BoardClaimAbandon,
		ClaimID: held.Claim.ClaimID}, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	unowned := left.Claim.EventID
	if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow); err != nil {
		t.Fatal(err)
	}

	for i, tc := range []struct {
		name, item, repo, kind, from, to string
		ok                               bool
	}{
		{"project directive to the asked role", ask, boardTestProject, "directive", "lead", "bob", true},
		{"project message to the owner", ask, boardTestProject, "message", "ann", "lead", true},
		{"project directive to another member", ask, boardTestProject, "directive", "lead", "ann", false},
		{"project message to an outsider", ask, boardTestProject, "message", "ann", "carol", false},
		{"unowned claim given out by the owner", unowned, "", "directive", "lead", "bob", true},
		{"unowned claim reported to the owner", unowned, "", "message", "ann", "lead", true},
		{"unowned claim between two members", unowned, "", "message", "ann", "bob", false},
		{"unowned claim between two members, in the project", unowned, boardTestProject, "message", "ann", "bob", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, body := 100+i, "please take this"
			if tc.kind == "directive" {
				body = fmt.Sprintf("[org:directive to=%s from=%s ts=1] please take this", tc.to, tc.from)
			}
			f.exec(`INSERT INTO workflow_notes(id, workflow_id, repo, body) VALUES (?, '', ?, ?)`, id, tc.repo, body)
			f.exec(`INSERT INTO messages(id, thread_id, sender, recipient, body, kind, source_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				id, id, tc.from, tc.to, body, tc.kind, fmt.Sprint(id))
			out, err := f.reconcileOne(ref, tc.item, tc.kind, id)
			if !tc.ok {
				wantBoardErr(t, tc.name, err, ErrBoardInvalid)
				return
			}
			if err != nil || out.Remaining != 1 {
				t.Fatalf("reconcile = %+v, %v, want it accepted and the other item left", out, err)
			}
		})
	}
}

// offerInput offers a claim to a role.
func (f *boardFixture) offerInput(claim BoardChange, to string) BoardPost {
	return BoardPost{OperationID: f.op(), Ref: claim.BoardRef, Kind: BoardKindReady, Basis: BoardBasisObserved, Scope: claim.Scope,
		Recipient: to, NextAction: BoardActionAcceptTransfer, ClaimID: claim.ClaimID}
}

func TestBoardOfferOutsideAssignmentKeepsTheEarlierOne(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	claim := f.reserve("ann", ref, BoardClaimExclusive, "ui").Claim
	good, err := f.s.PostBoardChange(ctx, f.as("ann"), f.offerInput(claim, "lead"), boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	// Bob is assigned only api. Naming the earlier offer must not retire it either.
	for _, replaces := range []string{"", good.EventID} {
		in := f.offerInput(claim, "bob")
		in.Replaces = replaces
		_, err := f.s.PostBoardChange(ctx, f.as("ann"), in, boardTestNow)
		wantBoardErr(t, "offer outside bob's assignment", err, ErrBoardInvalid)
	}
	moved, err := f.s.ClaimBoardWork(ctx, f.as("lead"), BoardClaim{OperationID: f.op(), Ref: ref, Action: BoardClaimTransfer,
		ClaimID: claim.ClaimID}, boardTestNow)
	if err != nil || moved.Claim.Holder != "lead" {
		t.Fatalf("accepting the earlier offer = %+v, %v", moved, err)
	}
}

func TestBoardRevokedRecipientLosesItsOffers(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		by   string
		full bool
	}{
		"by the owner":    {by: "lead"},
		"by itself":       {by: "bob"},
		"on a full board": {by: "lead", full: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			if err := f.s.SubscribeBoard(ctx, f.as("lead"), BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
				t.Fatal(err)
			}
			post := func(in BoardPost) string {
				t.Helper()
				posted, err := f.s.PostBoardChange(ctx, f.as("ann"), in, boardTestNow)
				if err != nil {
					t.Fatal(err)
				}
				return posted.EventID
			}
			api := f.reserve("ann", ref, BoardClaimExclusive, "api").Claim
			ui := f.reserve("ann", ref, BoardClaimExclusive, "ui").Claim
			offer := post(f.offerInput(api, "bob"))
			plain := f.offerInput(api, "bob")
			plain.NextAction, plain.ClaimID = "verify", ""
			kept := []string{api.EventID, ui.EventID, post(f.offerInput(ui, "lead")), post(plain), post(f.questionInput("bob", ref))}
			before, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			if tc.full {
				f.exec(`UPDATE boards SET last_seq = ? WHERE epoch = ?`, boardMaxChanges, ref.Epoch)
			}

			revoke := BoardRevoke{OperationID: f.op(), Ref: ref, Role: "bob"}
			if _, err := f.s.RevokeBoardMember(ctx, f.as(tc.by), revoke, boardTestNow); err != nil {
				t.Fatal(err)
			}
			check := func(view string, items []BoardChange, want []string) {
				t.Helper()
				ids := make([]string, len(items))
				for i, item := range items {
					ids[i] = item.EventID
				}
				if slices.Contains(ids, offer) {
					t.Errorf("%s still shows the offer to the revoked role", view)
				}
				for _, id := range want {
					if !slices.Contains(ids, id) {
						t.Errorf("%s lost %s: %v", view, id, ids)
					}
				}
			}
			current, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			check("current", current.Items, kept)
			unread, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: ref, Unread: true}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			check("unread", unread.Items, kept)
			history, err := f.s.BoardChanges(ctx, f.as("ann"), BoardRead{Ref: ref}, boardTestNow)
			if err != nil || !slices.ContainsFunc(history.Items, func(c BoardChange) bool { return c.EventID == offer && c.RetiredBy != 0 }) {
				t.Errorf("history = %+v, %v, want the offer kept as retired", history.Items, err)
			}
			news, err := f.s.BoardChanges(ctx, f.as("ann"), BoardRead{Ref: ref, Cursor: before.ChangesCursor}, boardTestNow)
			if err != nil || !slices.ContainsFunc(news.Items, func(c BoardChange) bool { return c.Replaces == offer }) {
				t.Errorf("news = %+v, %v, want the end of the offer", news.Items, err)
			}

			if tc.by == "lead" {
				lastSeq := func() string { return f.text(`SELECT last_seq FROM boards WHERE epoch = ?`, ref.Epoch) }
				was := lastSeq()
				if _, err := f.s.RevokeBoardMember(ctx, f.as("lead"), revoke, boardTestNow); err != nil {
					t.Errorf("replay: %v", err)
				}
				revoke.OperationID = f.op()
				_, err := f.s.RevokeBoardMember(ctx, f.as("lead"), revoke, boardTestNow)
				wantBoardErr(t, "a second revocation", err, ErrBoardConflict)
				if now := lastSeq(); now != was {
					t.Errorf("repeating the revocation wrote changes %s to %s", was, now)
				}
			}
			if !tc.full {
				kept = append(kept, post(f.offerInput(api, "lead")))
			}
			closed, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			check("close", closed.Unresolved, kept)
		})
	}
}
