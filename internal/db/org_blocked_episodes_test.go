package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestBlockedEpisodeRoundTripKeepsFirstBlockedSince(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()
	ctx := context.Background()

	var table string
	if err := store.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='org_blocked_episodes'`).Scan(&table); err != nil {
		t.Fatalf("org_blocked_episodes migration missing: %v", err)
	}
	first := time.Date(2026, 7, 22, 8, 1, 2, 345678901, time.UTC)
	if err := store.UpsertBlockedEpisode(ctx, "task:owner/repo:task-1", first, first); err != nil {
		t.Fatalf("UpsertBlockedEpisode(insert) error = %v", err)
	}
	if err := store.UpsertBlockedEpisode(ctx, "task:owner/repo:task-1", first.Add(3*time.Hour), first.Add(3*time.Hour)); err != nil {
		t.Fatalf("UpsertBlockedEpisode(update) error = %v", err)
	}
	if err := store.UpsertBlockedEpisode(ctx, "role:review", first.Add(time.Minute), first.Add(time.Minute)); err != nil {
		t.Fatalf("UpsertBlockedEpisode(second subject) error = %v", err)
	}

	episodes, err := store.ListBlockedEpisodes(ctx)
	if err != nil {
		t.Fatalf("ListBlockedEpisodes() error = %v", err)
	}
	if len(episodes) != 2 || episodes[0].Subject != "role:review" || episodes[1].Subject != "task:owner/repo:task-1" {
		t.Fatalf("episodes = %+v, want subject-sorted rows", episodes)
	}
	if got, want := episodes[1].BlockedSince, first.Format(BlockedEpisodeTimeLayout); got != want {
		t.Fatalf("BlockedSince = %q, want first-seen %q", got, want)
	}
	if episodes[1].EmittedAt != "" {
		t.Fatalf("EmittedAt = %q, want empty", episodes[1].EmittedAt)
	}

	if err := store.MarkBlockedEpisodeEmitted(ctx, episodes[1].Subject, time.Now().UTC()); err != nil {
		t.Fatalf("MarkBlockedEpisodeEmitted() error = %v", err)
	}
	episodes, err = store.ListBlockedEpisodes(ctx)
	if err != nil {
		t.Fatalf("ListBlockedEpisodes(after mark) error = %v", err)
	}
	if episodes[1].EmittedAt == "" {
		t.Fatal("EmittedAt is empty after mark")
	}
	if _, err := time.Parse(BlockedEpisodeTimeLayout, episodes[1].EmittedAt); err != nil {
		t.Fatalf("EmittedAt = %q, want fixed-width UTC timestamp: %v", episodes[1].EmittedAt, err)
	}

	if err := store.ClearBlockedEpisode(ctx, episodes[1].Subject); err != nil {
		t.Fatalf("ClearBlockedEpisode() error = %v", err)
	}
	if err := store.ClearBlockedEpisode(ctx, episodes[1].Subject); err != nil {
		t.Fatalf("ClearBlockedEpisode(idempotent) error = %v", err)
	}
	episodes, err = store.ListBlockedEpisodes(ctx)
	if err != nil || len(episodes) != 1 || episodes[0].Subject != "role:review" {
		t.Fatalf("episodes after clear = %+v, err=%v", episodes, err)
	}
}

func TestListBlockedEpisodesWithPrefixReturnsExactlyThePrefixRange(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	// Inserted out of order; the case-variant repo, the sibling repo and the
	// subject equal to the exclusive upper bound ("task:owner/repo;") must all
	// stay out, and the two in-range subjects must come back in subject order.
	for _, subject := range []string{
		"task:owner/repo:t2",
		"task:Owner/Repo:t1",
		"task:owner/repo2:t1",
		"task:owner/repo;",
		"pr-stall:owner/repo:1",
		"task:owner/repo:t1",
		"task:owner/rep:t1",
	} {
		if err := store.UpsertBlockedEpisode(ctx, subject, now, now); err != nil {
			t.Fatalf("UpsertBlockedEpisode(%q) error = %v", subject, err)
		}
	}
	got, err := store.ListBlockedEpisodesWithPrefix(ctx, "task:owner/repo:")
	if err != nil {
		t.Fatalf("ListBlockedEpisodesWithPrefix() error = %v", err)
	}
	var subjects []string
	for _, episode := range got {
		subjects = append(subjects, episode.Subject)
	}
	want := []string{"task:owner/repo:t1", "task:owner/repo:t2"}
	if len(subjects) != len(want) || subjects[0] != want[0] || subjects[1] != want[1] {
		t.Fatalf("subjects = %q, want %q", subjects, want)
	}
	if _, err := store.ListBlockedEpisodesWithPrefix(ctx, ""); err == nil {
		t.Fatal("ListBlockedEpisodesWithPrefix(\"\") error = nil, want a refusal (no upper bound)")
	}
}

func TestPrefixUpperBound(t *testing.T) {
	for _, tc := range []struct {
		prefix  string
		upper   string
		bounded bool
	}{
		{"task:a:", "task:a;", true},
		{"a\xff", "b", true},
		{"a\xff\xff", "b", true},
		{"\xff\xff", "", false},
		{"", "", false},
	} {
		upper, bounded := prefixUpperBound(tc.prefix)
		if upper != tc.upper || bounded != tc.bounded {
			t.Errorf("prefixUpperBound(%q) = (%q, %v), want (%q, %v)", tc.prefix, upper, bounded, tc.upper, tc.bounded)
		}
	}
}

func TestUpsertBlockedEpisodeRejectsEmptySubject(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertBlockedEpisode(context.Background(), " ", time.Now(), time.Now()); err == nil {
		t.Fatal("UpsertBlockedEpisode() error = nil, want validation error")
	}
}

// A throttled alert keyed like a blocked-since subject must not create or
// touch that subject's episode: an evaluator would otherwise read the throttle
// row as a blocked task, or clear it and let the alert resend.
func TestSendThrottledSystemAlertCannotEnterBlockedSinceNamespace(t *testing.T) {
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Date(2026, 11, 18, 20, 0, 0, 0, time.UTC)
	if sent, err := store.SendThrottledSystemAlert(ctx, "task:owner/repo:task-1", "gitmoot", "alert", now, time.Hour); err != nil || !sent {
		t.Fatalf("SendThrottledSystemAlert() = %v, %v; want sent", sent, err)
	}
	episodes, err := store.ListBlockedEpisodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, episode := range episodes {
		if episode.Subject == "task:owner/repo:task-1" {
			t.Fatalf("alert throttle stored under the blocked-since subject %q", episode.Subject)
		}
	}
	if err := store.ClearBlockedEpisode(ctx, "task:owner/repo:task-1"); err != nil {
		t.Fatal(err)
	}
	if sent, err := store.SendThrottledSystemAlert(ctx, "task:owner/repo:task-1", "gitmoot", "alert", now.Add(time.Minute), time.Hour); err != nil || sent {
		t.Fatalf("after clearing the blocked-since subject, SendThrottledSystemAlert() = %v, %v; want throttled", sent, err)
	}
}
