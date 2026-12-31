package db

import (
	"context"
	"testing"
	"time"
)

func TestBoardUnreadEndsWithTheBoard(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		end func(*boardFixture, BoardRef)
		at  time.Time
	}{
		"closed": {func(f *boardFixture, ref BoardRef) {
			if _, err := f.s.CloseBoard(ctx, f.as("lead"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow); err != nil {
				f.t.Fatal(err)
			}
		}, boardTestNow},
		"replaced":     {func(f *boardFixture, ref BoardRef) { f.open(ref.Epoch) }, boardTestNow},
		"expired":      {func(*boardFixture, BoardRef) {}, boardTestNow.Add(24 * time.Hour)},
		"mode changed": {func(f *boardFixture, _ BoardRef) { f.policy.Mode = BoardModeShared }, boardTestNow},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			if err := f.s.SubscribeBoard(ctx, f.as("lead"), BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
				t.Fatal(err)
			}
			f.question("ann", "lead", ref)
			second := f.question("ann", "lead", ref)
			unread, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: ref, Unread: true, Limit: 1}, boardTestNow)
			if err != nil || len(unread.Items) != 1 || !unread.More {
				t.Fatalf("first unread page = %+v, %v", unread, err)
			}
			history, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: ref, Limit: 1}, boardTestNow)
			if err != nil || len(history.Items) != 1 || !history.More {
				t.Fatalf("first history page = %+v, %v", history, err)
			}
			tc.end(f, ref)

			for what, cursor := range map[string]string{"new unread read": "", "unread continuation": unread.Cursor} {
				_, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: ref, Unread: true, Cursor: cursor}, tc.at)
				wantBoardErr(t, what, err, ErrBoardClosed)
			}
			// The enrolled owner keeps the ordinary views, also mid-pagination.
			rest, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: ref, Cursor: history.Cursor}, tc.at)
			if err != nil || len(rest.Items) != 1 || rest.Items[0].EventID != second.EventID {
				t.Fatalf("rest of the history = %+v, %v, want the second question", rest.Items, err)
			}
			current, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, tc.at)
			if err != nil || len(current.Items) != 2 {
				t.Fatalf("current = %+v, %v, want both questions", current.Items, err)
			}
		})
	}
}

func TestBoardOwnerOutsideAnEndedBoardGetsOnlyOwedWork(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		owed bool
		end  func(*boardFixture, BoardRef)
		at   time.Time
	}{
		"closed with nothing owed": {false, func(f *boardFixture, ref BoardRef) {
			if _, err := f.s.CloseBoard(ctx, f.as("ann"), BoardClose{OperationID: f.op(), Ref: ref}, boardTestNow); err != nil {
				f.t.Fatal(err)
			}
		}, boardTestNow},
		"replaced by a board of its own": {true, func(f *boardFixture, ref BoardRef) { f.open(ref.Epoch) }, boardTestNow},
		"expired":                        {true, func(*boardFixture, BoardRef) {}, boardTestNow.Add(24 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			in := f.openInput(0)
			in.Members = []BoardMemberInput{in.Members[0], in.Members[2]} // without ann
			opened, err := f.s.OpenBoard(ctx, f.as("lead"), in, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			ref := opened.Ref
			finding := f.questionInput("", ref)
			finding.Kind, finding.NextAction = BoardKindFinding, ""
			if _, err := f.s.PostBoardChange(ctx, f.as("bob"), finding, boardTestNow); err != nil {
				t.Fatal(err)
			}
			var want string
			if tc.owed {
				want = f.question("bob", "lead", ref).EventID
			}
			f.policy.Owner = "ann"
			tc.end(f, ref)

			denied := func(when string) {
				t.Helper()
				_, err := f.s.BoardCurrent(ctx, f.as("ann"), BoardRead{Ref: ref}, tc.at)
				wantBoardErr(t, "current view "+when, err, ErrBoardUnavailable)
				for _, unread := range []bool{false, true} {
					_, err = f.s.BoardChanges(ctx, f.as("ann"), BoardRead{Ref: ref, Unread: unread}, tc.at)
					wantBoardErr(t, "history "+when, err, ErrBoardUnavailable)
				}
			}
			denied("before maintenance")
			f.maintain(tc.at)
			denied("after maintenance")

			owed, err := f.s.UnresolvedBoard(ctx, f.reconciler("ann"), ref, tc.at)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.owed {
				if len(owed.Items) != 0 || owed.Remaining != 0 {
					t.Fatalf("unresolved = %+v, want nothing", owed)
				}
			} else if len(owed.Items) != 1 || owed.Items[0].EventID != want || owed.Remaining != 1 {
				t.Fatalf("unresolved = %+v, want only the open question", owed)
			}
		})
	}
}
