package cli

import (
	"context"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// verifyBoardLocalFile enforces the local board trust boundary: a single-linked,
// operator-owned regular file that is not writable by group or others.
func verifyBoardLocalFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
		return db.ErrBoardUnavailable
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() {
		return db.ErrBoardUnavailable
	}
	return nil
}

// Only bind the policy beside this database. Never let a second home with a
// linked database supply an alternate roster (including a bogus empty hold list).
func bindBoardPolicy(paths config.Paths, store *db.Store) {
	store.SetBoardPolicy(func(_ context.Context, project string) (db.BoardPolicy, error) {
		for _, path := range [...]string{paths.Database, paths.ConfigFile} {
			if err := verifyBoardLocalFile(path); err != nil {
				return db.BoardPolicy{}, err
			}
		}
		b, err := config.LoadBoard(paths, project)
		if err != nil {
			return db.BoardPolicy{}, db.ErrBoardUnavailable
		}
		p := db.BoardPolicy{
			Mode: b.Mode, Activation: b.Activation, Attempt: b.Attempt, Preserve: b.Preserve,
			Owner: b.Owner, Members: b.Members, RosterSource: b.RosterSource, InScope: b.InScope,
			Reviewers: b.Reviewers, AllowExport: b.AllowExport,
		}
		if len(b.Seats) != 0 && b.InScope != nil {
			p.IsBound = func(role string) bool {
				pin, ok := b.Seats[role]
				if !ok || pin.BootID != db.BootID() {
					return false
				}
				start, err := agyaddon.ProcessStartTime(pin.PID)
				return err == nil && start == pin.Start
			}
			// A nested runtime (e.g. a review job) cannot inherit the caller's
			// authority. Only the directly pinned parent can act locally.
			pid := os.Getppid()
			for role, pin := range b.Seats {
				if pin.PID == pid && p.IsBound(role) && os.Getppid() == pid {
					p.LocalRole = role
					break
				}
			}
		}
		return p, nil
	})
}

// Both supervisors run this before the first poll, then at most once per
// minute. The transaction itself enforces expiry; this only retires old data.
func runBoardMaintenance(ctx context.Context, store *db.Store, now time.Time, last *time.Time, stdout io.Writer) {
	if now.Sub(*last) < time.Minute {
		return
	}
	*last = now
	result, err := store.MaintainBoards(ctx, now)
	if err != nil {
		writeLine(stdout, "release board maintenance incomplete; check local policy and storage")
	}
	if len(result.Unreconciled) != 0 {
		writeLine(stdout, "release board retention needs owner reconciliation")
	}
}
