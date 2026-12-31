package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	be "github.com/gitmoot/gitmoot/internal/boardevidence"
)

func boardInstallCut(ref BoardRef) be.Snapshot {
	target := be.Target{Project: ref.Project, Attempt: ref.Attempt, Epoch: ref.Epoch, Revision: boardTestRevision}
	base := be.InstallReceipt{Producer: "installer", Repo: ref.Project, Component: "web", Destination: "test", ID: "first", Seq: 1,
		Release: "other", Attempt: "build1", Kind: "installed", Revision: strings.Repeat("b", 40), Tree: strings.Repeat("c", 40),
		Artifact: "sha256:" + strings.Repeat("d", 64), At: boardTestNow}
	installed := base
	installed.ID, installed.Seq, installed.Replaces, installed.Release, installed.Attempt = "second", 2, base.ID, "release", "build2"
	installed.Revision, installed.Tree, installed.At = target.Revision, strings.Repeat("e", 40), base.At.Add(time.Minute)
	verified := installed
	verified.Producer, verified.ID, verified.Seq, verified.Kind = "tester", "proof", 1, "verified"
	verified.Replaces, verified.Verifies, verified.At = "", installed.ID, installed.At.Add(time.Minute)
	return be.Snapshot{Target: target, Position: 2, Complete: true, Install: be.InstallHistory{
		Release:   be.InstallRelease{Target: target, Repo: ref.Project, Release: installed.Release, Tree: installed.Tree, Attempts: []string{installed.Attempt}},
		Installer: base.Producer, Verifier: verified.Producer, Installations: []be.InstallReceipt{base, installed}, Verifications: []be.InstallReceipt{verified}}}
}

func TestBoardEvidenceReplayAfterDowntime(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "board.db")
	f := openBoardFixture(t, path)
	ref := f.open(0).Ref
	cut := boardInstallCut(ref)
	var readErr error
	var position int64
	read := func(_ context.Context, _ *sql.Tx, target be.Target, after int64) (be.Snapshot, error) {
		position = after
		return cut, readErr
	}
	f.s.SetBoardEvidenceReader(read, nil)
	now := boardTestNow.Add(time.Hour)
	check := func(wantComplete bool, want ...string) {
		t.Helper()
		complete, err := f.s.ReconcileBoardEvidence(ctx, ref, now)
		if err != nil || complete != wantComplete {
			t.Fatalf("complete %t, %v; want %t", complete, err, wantComplete)
		}
		page, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, now)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range page.Items {
			if c.Basis == BoardBasisVerified {
				got = append(got, c.Outcome)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("position %d current %v want %v", position, got, want)
		}
	}
	check(true, "installed", "verified")
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openBoardFixture(t, path)
	reopened.ops = f.ops
	f = reopened
	f.s.SetBoardEvidenceReader(read, nil)
	cut.Position, cut.Complete = 4, false
	f.maintain(now)
	if position != 2 || f.text(`SELECT COUNT(*) FROM board_changes WHERE retired_seq=0`) != "0" {
		t.Fatal("restart lost the cursor or a gap left success current")
	}
	cut.Position, cut.Complete = 3, true
	check(false)
	cut.Position = 4
	check(true, "installed", "verified")
	readErr = errors.New("reader unavailable")
	check(false)
	readErr = nil
	check(true, "installed", "verified")
	rollback := cut.Install.Installations[0]
	rollback.Kind, rollback.ID, rollback.Seq, rollback.Attempt = "rolled_back", "rollback", 3, "build3"
	rollback.Restores, rollback.Replaces, rollback.At = "first", "second", boardTestNow.Add(3*time.Minute)
	cut.Install.Installations = append(cut.Install.Installations, rollback)
	check(false) // changed contents at position 4
	cut.Position++
	check(true, "rolled_back")
	check(true, "rolled_back")
	history, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: ref}, now)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, c := range history.Items {
		if c.Basis == BoardBasisVerified {
			seen = append(seen, c.SourceID)
			if c.OccurredAt.IsZero() || !c.OccurredAt.Before(c.ObservedAt) || !c.ObservedAt.Equal(now) {
				t.Fatalf("lost the two clocks: %+v", c)
			}
		}
	}
	if !slices.Equal(seen, []string{"second", "proof", "rollback"}) {
		t.Fatalf("duplicated or dropped source events: %v", seen)
	}
	newRef := f.open(ref.Epoch).Ref
	_, err = f.s.ReconcileBoardEvidence(ctx, ref, now)
	wantBoardErr(t, "delayed old generation", err, ErrBoardStale)
	ref = newRef
	check(false)
	f.policy.Mode = BoardModeOff
	_, err = f.s.ReconcileBoardEvidence(ctx, ref, now)
	wantBoardErr(t, "off", err, ErrBoardUnavailable)
}

func TestBoardEvidenceRestorationResumesUnread(t *testing.T) {
	ctx := context.Background()
	f := openBoardFixture(t, filepath.Join(t.TempDir(), "evidence.db"))
	ref := f.open(0).Ref
	cut := boardInstallCut(ref)
	f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
		return cut, nil
	}, nil)
	now := boardTestNow.Add(time.Hour)
	lead := f.as("lead")
	if err := f.s.SubscribeBoard(ctx, lead, BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, now); err != nil {
		t.Fatal(err)
	}
	read := func(cursor string, complete bool, want int) BoardPage {
		t.Helper()
		cut.Complete = complete
		ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now)
		if err != nil || ok != complete {
			t.Fatalf("reconcile complete=%t: %v, %v", complete, ok, err)
		}
		page, err := f.s.BoardChanges(ctx, lead, BoardRead{Ref: ref, Cursor: cursor, Unread: true}, now)
		if err != nil || len(page.Items) != want {
			t.Fatalf("unread got %v, %v; want %d", page.Items, err, want)
		}
		return page
	}
	initial := read("", true, 2)
	cursor := initial.Cursor
	for range 2 {
		cut.Position++
		gap := read(cursor, false, 0)
		restored := read(gap.Cursor, true, 2)
		for i, item := range restored.Items {
			if item.SourceID != initial.Items[i].SourceID || item.Basis != BoardBasisVerified || item.Seq <= initial.Items[i].Seq {
				t.Fatalf("restored wrong proof: %+v", item)
			}
			_, err := f.s.PostBoardChange(ctx, lead, BoardPost{Ref: ref, OperationID: f.op(),
				Kind: BoardKindSuperseded, Basis: BoardBasisObserved, Replaces: item.EventID}, now)
			if !errors.Is(err, ErrBoardInvalid) {
				t.Fatalf("owner superseding restored %s: %v", item.SourceID, err)
			}
		}
		cursor = read(restored.Cursor, true, 0).Cursor
	}
	if f.text(`SELECT COUNT(*) FROM board_changes WHERE basis='verified' AND retired_seq>seq`) != "2" {
		t.Fatal("original source withdrawals lost or duplicated")
	}
}

func TestBoardEvidenceRetiredRestoration(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	question := f.question("ann", "bob", ref)
	cut := boardInstallCut(ref)
	f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
		return cut, nil
	}, nil)
	now := boardTestNow.Add(time.Hour)
	lead := f.as("lead")
	for _, complete := range []bool{true, false, true} {
		cut.Position++
		cut.Complete = complete
		if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || ok != complete {
			t.Fatalf("cut %d: %t %v", cut.Position, ok, err)
		}
	}
	in := f.openInput(ref.Epoch)
	in.Revision = strings.Repeat("b", 40)
	if _, err := f.s.OpenBoard(ctx, lead, in, now); err != nil {
		t.Fatal(err)
	}
	old, err := f.s.BoardCurrent(ctx, lead, BoardRead{Ref: ref, Limit: 1}, now)
	if err != nil || old.More || len(old.Items) != 1 || old.Items[0].EventID != question.EventID {
		t.Fatalf("expected only the direct question, got %+v %v", old, err)
	}
	history, err := f.s.BoardChanges(ctx, lead, BoardRead{Ref: ref}, now)
	if err != nil {
		t.Fatal(err)
	}
	var links []int64
	for _, item := range history.Items {
		if item.RestoredFrom != 0 && item.Basis == BoardBasisObserved {
			links = append(links, item.RestoredFrom)
		}
	}
	if !slices.Equal(links, []int64{2, 3}) {
		t.Fatalf("lost original proof links: %v", links)
	}
}

func TestBoardEvidenceReceiptConflictPermutation(t *testing.T) {
	for _, order := range []string{"original first", "rewrite first"} {
		t.Run(order, func(t *testing.T) {
			ctx := context.Background()
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			cut := boardInstallCut(ref)
			f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
				return cut, nil
			}, nil)
			now := boardTestNow.Add(time.Hour)
			base, original := cut.Install.Installations[0], cut.Install.Installations[1]
			rewrite := original
			rewrite.Artifact = "sha256:" + strings.Repeat("f", 64)
			check := func(want bool, events ...be.InstallReceipt) {
				t.Helper()
				cut.Position++
				cut.Install.Installations = events
				if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || ok != want {
					t.Fatalf("cut %d: %v %v, want %v", cut.Position, ok, err, want)
				}
			}
			disputed := []be.InstallReceipt{base, original, rewrite, rewrite}
			if order == "rewrite first" {
				slices.Reverse(disputed[1:])
			}
			check(false, disputed...)
			// Even a rejected cut establishes the undisputed receipt.
			changed := base
			changed.Artifact = rewrite.Artifact
			check(false, changed, original)
			check(true, base, original)
			// Once established, an identity survives later disputes.
			check(false, disputed...)
			check(false, base, rewrite)
			check(true, base, original)
			page, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, now)
			if err != nil || len(page.Items) != 2 || page.Items[1].SourceID != "proof" {
				t.Fatalf("authoritative cut did not restore proof: %+v %v", page.Items, err)
			}
		})
	}
}

func TestBoardEvidenceUnprojectedReceipts(t *testing.T) {
	for _, stream := range []string{"installer", "verifier"} {
		t.Run(stream, func(t *testing.T) {
			ctx := context.Background()
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			cut := boardInstallCut(ref)
			// Producer logs may share an ID.
			cut.Install.Verifications[0].ID = "second"
			receipt := &cut.Install.Verifications[0]
			if stream == "installer" {
				receipt = &cut.Install.Installations[1]
			}
			original := *receipt
			if stream == "installer" {
				receipt.Release = "other"
			} else {
				receipt.Artifact = "sha256:" + strings.Repeat("f", 64)
			}
			unmatched := *receipt
			f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
				return cut, nil
			}, nil)
			now := boardTestNow.Add(time.Hour)
			check := func(want bool) {
				t.Helper()
				cut.Position++
				if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || ok != want {
					t.Fatalf("cut %d: %v %v, want %v", cut.Position, ok, err, want)
				}
			}
			check(true)
			cut.Complete = false
			check(false)
			cut.Complete = true
			*receipt = original
			check(false)
			if page, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, now); err != nil || len(page.Items) != 0 {
				t.Fatalf("rewritten receipt proved readiness: %+v %v", page.Items, err)
			}
			*receipt = unmatched
			if stream == "verifier" {
				original.Seq, original.Replaces, original.ID = 2, unmatched.ID, "corrected"
				cut.Install.Verifications = append(cut.Install.Verifications, original)
				check(true)
				page, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, now)
				if err != nil || len(page.Items) != 2 || page.Items[1].SourceID != "corrected" {
					t.Fatalf("new receipt did not establish verification: %+v %v", page.Items, err)
				}
			}
		})
	}
}

func TestBoardEvidenceRejectsChangedArtifact(t *testing.T) {
	for _, advance := range []int64{0, 1} {
		ctx := context.Background()
		f := openBoardFixture(t, filepath.Join(t.TempDir(), "evidence.db"))
		ref := f.open(0).Ref
		cut := boardInstallCut(ref)
		f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
			return cut, nil
		}, nil)
		now := boardTestNow.Add(time.Hour)
		if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || !ok {
			t.Fatalf("initial cut: %v %v", ok, err)
		}
		cut.Position += advance
		changed := "sha256:" + strings.Repeat("a", 64)
		cut.Install.Installations[1].Artifact, cut.Install.Verifications[0].Artifact = changed, changed
		if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || ok {
			t.Errorf("advance %d: changed receipt accepted: %v %v", advance, ok, err)
		}
		if page, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, now); err != nil || len(page.Items) != 0 {
			t.Errorf("advance %d: conflicting proof retained: %v %v", advance, page.Items, err)
		}
	}
}

func TestBoardEvidenceMaintenanceLoss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.db")
	f := openBoardFixture(t, path)
	ref := f.open(0).Ref
	cut := boardInstallCut(ref)
	f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
		return cut, nil
	}, nil)
	now := boardTestNow.Add(time.Hour)
	f.maintain(now)
	if f.text(`SELECT COUNT(*) FROM board_changes WHERE basis='verified' AND retired_seq=0`) != "2" {
		t.Fatal("installation and verification not projected")
	}
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f = openBoardFixture(t, path)
	f.maintain(now)
	page, err := f.s.BoardCurrent(context.Background(), f.as("lead"), BoardRead{Ref: ref}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range page.Items {
		if c.Basis == BoardBasisVerified {
			t.Fatalf("reader disappeared but %s remained current", c.Outcome)
		}
	}
	if f.text(`SELECT COUNT(*) FROM board_changes WHERE basis='verified'`) != "2" {
		t.Fatal("reader loss erased history")
	}
}

// A full board has no sequence left to withdraw its evidence with. It rolls
// back, and its owner must find the old success in the history only.
func TestBoardCapacityRollbackLeavesNoCurrentEvidence(t *testing.T) {
	ctx := context.Background()
	now := boardTestNow.Add(time.Hour)
	for name, reconcile := range map[string]func(*boardFixture, BoardRef){
		"maintenance": func(f *boardFixture, _ BoardRef) {
			if got := f.maintain(now); got.RolledBack != 1 {
				f.t.Fatalf("capacity rollback not reported: %+v", got)
			}
			if got := f.maintain(now); got.RolledBack != 0 {
				f.t.Fatalf("one rollback reported twice: %+v", got)
			}
		},
		"event": func(f *boardFixture, ref BoardRef) {
			if complete, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || complete {
				f.t.Fatalf("reconcile on a full board = %t, %v", complete, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			question := f.question("ann", "bob", ref)
			cut := boardInstallCut(ref)
			f.s.SetBoardEvidenceReader(func(context.Context, *sql.Tx, be.Target, int64) (be.Snapshot, error) {
				return cut, nil
			}, nil)
			if complete, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || !complete {
				t.Fatalf("project installation = %t, %v", complete, err)
			}
			f.exec(`UPDATE boards SET last_seq=? WHERE epoch=?`, boardMaxChanges, ref.Epoch)
			cut.Complete = false
			reconcile(f, ref)

			check := func(when string) {
				t.Helper()
				page, err := f.s.BoardCurrent(ctx, f.as("lead"), BoardRead{Ref: ref}, now)
				if err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				// Unanswered work stays owed; only the evidence is withdrawn.
				if page.State != BoardStateRolledBack || len(page.Items) != 1 || page.Items[0].EventID != question.EventID {
					t.Fatalf("%s: state %s with current items %+v, want only the question", when, page.State, page.Items)
				}
				history, err := f.s.BoardChanges(ctx, f.as("lead"), BoardRead{Ref: ref}, now)
				if err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				var outcomes []string
				for _, c := range history.Items {
					if c.Basis != BoardBasisVerified {
						continue
					}
					outcomes = append(outcomes, c.Outcome)
					if c.RetiredBy == 0 {
						t.Fatalf("%s: the history presents %s as current", when, c.Outcome)
					}
				}
				if !slices.Equal(outcomes, []string{"installed", "verified"}) {
					t.Fatalf("%s: verified history %v", when, outcomes)
				}
			}
			check("after the rollback")
			f.open(ref.Epoch)
			check("after a replacement")
		})
	}
}

func TestBoardEvidenceCorrectionIsAtomic(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	cut := boardInstallCut(ref)
	var after int64
	f.s.SetBoardEvidenceReader(func(_ context.Context, _ *sql.Tx, _ be.Target, cursor int64) (be.Snapshot, error) {
		after = cursor
		return cut, nil
	}, nil)
	f.exec(`CREATE TRIGGER reject_cursor BEFORE UPDATE OF evidence_cursor ON boards BEGIN SELECT RAISE(ABORT,'disk fault'); END`)
	now := boardTestNow.Add(time.Hour)
	if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err == nil || ok || f.text(`SELECT COUNT(*) FROM board_changes`) != "0" {
		t.Fatal("a failed commit exposed a partial installation")
	}
	f.exec(`DROP TRIGGER reject_cursor`)
	if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || !ok || after != 0 {
		t.Fatalf("retry skipped rolled-back evidence: %d %v %v", after, ok, err)
	}
	cut.Position++
	cut.Install.Verifications[0].At = now
	if ok, err := f.s.ReconcileBoardEvidence(ctx, ref, now); err != nil || ok || f.text(`SELECT COUNT(*) FROM board_changes WHERE retired_seq=0`) != "0" {
		t.Fatalf("mutated receipt retained readiness: %v %v", ok, err)
	}
}
