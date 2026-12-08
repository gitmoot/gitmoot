package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// #3013: a model keeps the LATER of two resets, and a cooldown whose reset has
// passed is no longer active.
func TestReviewModelCooldownKeepsTheLaterResetAndExpires(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	long := now.Add(2 * time.Hour)
	if err := store.SetReviewModelCooldown(ctx, "p/a", long, "weekly limit", "job-1", now); err != nil {
		t.Fatal(err)
	}
	// A later job's default 15-minute hold must not shorten the known reset.
	if err := store.SetReviewModelCooldown(ctx, "p/a", now.Add(15*time.Minute), "rate limit", "job-2", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	active, err := store.ActiveReviewModelCooldowns(ctx, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got := active["p/a"]; !got.Until.Equal(long) || got.JobID != "job-1" {
		t.Fatalf("cooldown = %+v, want the 2h reset from job-1 kept", got)
	}
	// A longer reset does extend it.
	longer := now.Add(3 * time.Hour)
	if err := store.SetReviewModelCooldown(ctx, "p/a", longer, "weekly limit", "job-3", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if active, err = store.ActiveReviewModelCooldowns(ctx, now); err != nil || !active["p/a"].Until.Equal(longer) {
		t.Fatalf("cooldown after a longer reset = %+v (%v), want %s", active, err, longer)
	}
	if active, err = store.ActiveReviewModelCooldowns(ctx, longer); err != nil || len(active) != 0 {
		t.Fatalf("cooldowns at the reset = %+v (%v), want none", active, err)
	}
}
