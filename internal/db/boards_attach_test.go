package db

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func subscribeBoardTurn(t *testing.T, f *boardFixture, ref BoardRef) BoardPrincipal {
	t.Helper()
	p := f.as("bob")
	if err := f.s.SubscribeBoard(t.Context(), p, BoardSubscribe{OperationID: f.op(), Ref: ref, Subscribed: true}, boardTestNow); err != nil {
		t.Fatal(err)
	}
	return p
}

func attachNow() time.Time { return boardTestNow }

func TestBoardAttachmentBurst(t *testing.T) {
	for _, long := range []bool{false, true} {
		t.Run(fmt.Sprintf("long=%t", long), func(t *testing.T) {
			ctx := t.Context()
			f := newBoardFixture(t)
			f.policy.Mode = BoardModeShared
			ref := f.open(0).Ref
			var sources []string
			for i := range 19 {
				source := fmt.Sprintf("check-%02d", i)
				if long {
					source += strings.Repeat("x", 200-len(source))
				}
				sources = append(sources, source)
				_, err := f.s.PostBoardChange(ctx, f.as("ann"), BoardPost{OperationID: f.op(), Ref: ref, Kind: BoardKindFinding, Basis: BoardBasisObserved, Scope: []string{"api"}, SourceKind: "check", SourceID: source}, boardTestNow)
				if err != nil {
					t.Fatal(err)
				}
			}
			warning, err := f.s.PostBoardChange(ctx, f.as("lead"), BoardPost{OperationID: f.op(), Ref: ref, Kind: BoardKindWarning, Basis: BoardBasisHypothesis, Scope: []string{"api"}}, boardTestNow)
			if err != nil {
				t.Fatal(err)
			}
			direct := f.question("ann", "bob", ref)
			self := f.question("bob", "ann", ref)
			p := subscribeBoardTurn(t, f, ref)
			var all strings.Builder
			for turn := 0; turn < 10; turn++ {
				var text strings.Builder
				if err := f.s.AttachBoardTurn(ctx, p, &text, attachNow); err != nil {
					t.Fatal(err)
				}
				if text.Len() == 0 {
					break
				}
				body := text.String()
				lines := strings.Split(strings.TrimSpace(body), "\n")
				n := len(lines) - 2
				if n < 1 || n > 8 || len(body) > 2048 || !utf8.ValidString(body) || !strings.Contains(body, "—") || strings.Contains(body, self.EventID+" ") {
					t.Fatalf("invalid attachment %q", body)
				}
				if turn == 0 {
					if !strings.HasPrefix(lines[1], direct.EventID+" ") || !strings.HasPrefix(lines[2], warning.EventID+" ") || (!long && n != 8) {
						t.Fatalf("priority or count: %s", body)
					}
					_, cursor, ok := strings.Cut(lines[len(lines)-1], "--cursor ")
					if !ok {
						t.Fatal(body)
					}
					page, err := f.s.BoardChanges(ctx, p, BoardRead{Ref: ref, Unread: true, Cursor: cursor}, boardTestNow)
					if err != nil || len(page.Items) != 21 || page.Items[0].SourceID != sources[0] || page.Items[20].EventID != direct.EventID {
						t.Fatalf("cursor skipped unread: %+v %v", page, err)
					}
					for _, c := range page.Items {
						stages := map[string]bool{}
						for _, r := range c.Receipts {
							stages[r.Stage] = true
						}
						if strings.Contains(body, "\n"+c.EventID+" ") {
							if len(stages) != 2 || !stages["queued"] || !stages["delivered"] {
								t.Fatalf("wrong receipts %v", c.Receipts)
							}
						} else if len(stages) != 0 {
							t.Fatalf("omitted item marked delivered: %+v", c)
						}
					}
				} else if long && turn == 1 && n >= 8 {
					t.Fatalf("byte budget not enforced: %q", body)
				}
				all.WriteString(body)
			}
			for _, s := range sources {
				if strings.Count(all.String(), "check:"+s+" ") != 1 {
					t.Fatalf("lost or repeated source %s: %s", s, all.String())
				}
			}
		})
	}
}

func TestBoardAttachmentConcurrentRestartAndBrokenPipe(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "turn.db")
	f := openBoardFixture(t, path)
	ref := f.open(0).Ref
	asked := f.question("ann", "bob", ref)
	p := subscribeBoardTurn(t, f, ref)
	other := openBoardFixture(t, path)
	p2 := other.as("bob")
	type result struct {
		body string
		err  error
	}
	done := make(chan result, 2)
	send := func(s *Store, actor BoardPrincipal) {
		var b strings.Builder
		err := s.AttachBoardTurn(ctx, actor, &b, attachNow)
		done <- result{b.String(), err}
	}
	go send(f.s, p)
	go send(other.s, p2)
	a, b := <-done, <-done
	if a.err != nil || b.err != nil || strings.Count(a.body+b.body, asked.EventID+" ") != 1 {
		t.Fatalf("concurrent deliveries %+v %+v", a, b)
	}
	second := f.question("ann", "bob", ref)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w.Close()
	if err := other.s.AttachBoardTurn(ctx, p2, w, attachNow); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("broken pipe: %v", err)
	}
	f.s.Close()
	other.s.Close()
	f = openBoardFixture(t, path)
	p = f.as("bob")
	var out strings.Builder
	if err := f.s.AttachBoardTurn(ctx, p, &out, attachNow); err != nil || out.Len() != 0 {
		t.Fatalf("blind replay: %q %v", out.String(), err)
	}
	page, err := f.s.BoardChanges(ctx, p, BoardRead{Ref: ref, Unread: true}, boardTestNow)
	if err != nil || len(page.Items) != 2 || page.Items[1].EventID != second.EventID || len(page.Items[1].Receipts) != 1 || page.Items[1].Receipts[0].Stage != "queued" {
		t.Fatalf("lost uncertain item: %+v %v", page, err)
	}
}

func TestBoardAttachmentDoesNotRepeatWakeHistory(t *testing.T) {
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	for _, state := range []string{"pending", "attempted", "delivery_unknown", "delivered"} {
		q := f.question("ann", "bob", ref)
		f.exec(`INSERT INTO wake_outbox(source_kind, source_id, target_role, coalesce_key, state)
			VALUES (?, ?, 'bob', 'board:bob', ?)`, WakeOutboxSourceBoard, fmt.Sprintf("%d:%d", ref.Epoch, q.Seq), state)
	}
	fresh := f.question("ann", "bob", ref)
	p := subscribeBoardTurn(t, f, ref)
	var out strings.Builder
	if err := f.s.AttachBoardTurn(t.Context(), p, &out, attachNow); err != nil ||
		strings.Count(out.String(), " question ") != 1 || !strings.Contains(out.String(), fresh.EventID+" question ") {
		t.Fatalf("want only the question with no wake: %q %v", out.String(), err)
	}
}

func TestBoardAttachmentSelective(t *testing.T) {
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	dep := f.question("ann", "lead", ref)
	unrelated := f.question("lead", "ann", ref)
	q := f.questionInput("bob", ref)
	q.DependsOn = []string{dep.EventID}
	direct, err := f.s.PostBoardChange(t.Context(), f.as("lead"), q, boardTestNow)
	if err != nil {
		t.Fatal(err)
	}
	p := subscribeBoardTurn(t, f, ref)
	var out strings.Builder
	if err := f.s.AttachBoardTurn(t.Context(), p, &out, attachNow); err != nil || !strings.Contains(out.String(), dep.EventID) || !strings.Contains(out.String(), direct.EventID) || strings.Contains(out.String(), unrelated.EventID) {
		t.Fatalf("dependency selection: %q %v", out.String(), err)
	}
	claim := f.reserve("bob", ref, BoardClaimAdvisory, "api")
	out.Reset()
	if err := f.s.AttachBoardTurn(t.Context(), p, &out, attachNow); err != nil || !strings.Contains(out.String(), unrelated.EventID) || strings.Contains(out.String(), claim.Claim.EventID) || strings.Contains(out.String(), dep.EventID) {
		t.Fatalf("claim selection: %q %v", out.String(), err)
	}
}

func TestBoardAttachmentRechecksEligibility(t *testing.T) {
	for name, change := range map[string]func(*boardFixture){
		"blind reviewer": func(f *boardFixture) { f.policy.Reviewers = []string{"bob"} },
		"revoked":        func(f *boardFixture) { f.policy.Members = []string{"lead", "ann"} },
		"unbound":        func(f *boardFixture) { f.policy.IsBound = func(string) bool { return false } },
		"off":            func(f *boardFixture) { f.policy.Mode = BoardModeOff },
		"shadow":         func(f *boardFixture) { f.policy.Mode = BoardModeShadow },
	} {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t)
			ref := f.open(0).Ref
			f.question("ann", "bob", ref)
			p := subscribeBoardTurn(t, f, ref)
			var out strings.Builder
			calls := 0
			err := f.s.AttachBoardTurn(t.Context(), p, &out, func() time.Time {
				calls++
				if calls == 3 {
					change(f)
				}
				return boardTestNow
			})
			if !errors.Is(err, ErrBoardUnavailable) || out.Len() != 0 {
				t.Fatalf("disclosed after change: %q %v", out.String(), err)
			}
		})
	}
}

func TestBoardAttachmentDeadlineAtHandoff(t *testing.T) {
	f := newBoardFixture(t)
	ref := f.open(0).Ref
	in := f.questionInput("bob", ref)
	in.TTL = time.Minute
	if _, err := f.s.PostBoardChange(t.Context(), f.as("ann"), in, boardTestNow); err != nil {
		t.Fatal(err)
	}
	p := subscribeBoardTurn(t, f, ref)
	calls := 0
	var out strings.Builder
	err := f.s.AttachBoardTurn(t.Context(), p, &out, func() time.Time {
		calls++
		if calls > 2 {
			return boardTestNow.Add(time.Minute)
		}
		return boardTestNow
	})
	if !errors.Is(err, ErrBoardUnavailable) || out.Len() != 0 {
		t.Fatalf("expired update escaped: %q %v", out.String(), err)
	}
}
