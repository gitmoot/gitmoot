package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// #3048 review round 7: an unclaimed review's pool isolation is undone field
// by field on the queued generation that references the worktree, keeping a
// route the worker refreshed; any other row keeps the worktree.
func TestRestoreQueuedPoolIsolationIsFencedToTheQueuedRow(t *testing.T) {
	const (
		jobID    = "isolated-review"
		worktree = "/tmp/pool-isolation-worktree"
		checkout = "/srv/checkout"
	)
	note := workflow.ReadOnlyWorktreeContextNote(checkout)
	before := workflow.JobPayload{Repo: "owner/repo", Instructions: "review it"}
	beforeJSON, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	isolated := before
	isolated.WorktreePath, isolated.ReadOnlySeat, isolated.Instructions = worktree, true, before.Instructions+note
	// The worker refreshed the route after isolation.
	isolated.ExecProvider, isolated.ReviewChecksRouted, isolated.ReviewChecksRouteDerived = config.RemoteExecProviderE2B, true, true

	for _, tc := range []struct {
		name          string
		state         string
		worktreePath  string
		wantRemovable bool
		wantRestored  bool
	}{
		{name: "queued row on the worktree", state: string(workflow.JobQueued), worktreePath: worktree, wantRemovable: true, wantRestored: true},
		{name: "row claimed since", state: string(workflow.JobRunning), worktreePath: worktree},
		{name: "row already off the worktree", state: string(workflow.JobQueued), worktreePath: "", wantRemovable: true},
		// Review of the weekly p2 batch: a row claimed onto another worktree no
		// longer references this one, whatever its state.
		{name: "row claimed since onto another worktree", state: string(workflow.JobRunning), worktreePath: "/tmp/other-worktree", wantRemovable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := openExecBackendLedgerTestStore(t)
			payload := isolated
			payload.WorktreePath = tc.worktreePath
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: tc.state, Payload: string(encoded)}); err != nil {
				t.Fatal(err)
			}
			removable, err := restoreQueuedPoolIsolation(ctx, store, jobID, worktree, checkout, string(beforeJSON))
			if err != nil || removable != tc.wantRemovable {
				t.Fatalf("removable = %v err = %v; want %v", removable, err, tc.wantRemovable)
			}
			stored, err := store.GetJob(ctx, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantRestored {
				if stored.Payload != string(encoded) {
					t.Fatalf("payload rewritten:\n%s", stored.Payload)
				}
				return
			}
			got, err := daemonJobPayload(stored)
			if err != nil {
				t.Fatal(err)
			}
			if got.WorktreePath != "" || got.ReadOnlySeat || got.Instructions != before.Instructions {
				t.Fatalf("isolation not undone: worktree %q read_only %v instructions %q", got.WorktreePath, got.ReadOnlySeat, got.Instructions)
			}
			if got.ExecProvider != config.RemoteExecProviderE2B || !got.ReviewChecksRouted {
				t.Fatalf("refreshed route lost: provider %q routed %v", got.ExecProvider, got.ReviewChecksRouted)
			}
		})
	}
}

// #3048 review round 8: the restore is one conditional write, so a claim
// between the helper's read and its write changes nothing; and the
// allocation's note is undone even when the original prompt held the same
// text.
func TestRestoreQueuedPoolIsolationLosesToAClaimAndUndoesOnlyTheAppendedNote(t *testing.T) {
	const (
		jobID    = "isolated-review"
		worktree = "/tmp/pool-isolation-worktree"
		checkout = "/srv/checkout"
	)
	ctx := context.Background()
	note := workflow.ReadOnlyWorktreeContextNote(checkout)
	payload := workflow.JobPayload{Repo: "owner/repo", Instructions: "review it" + note + note, WorktreePath: worktree, ReadOnlySeat: true}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	store := openExecBackendLedgerTestStore(t)
	if err := store.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobQueued), Payload: string(encoded)}); err != nil {
		t.Fatal(err)
	}
	read, err := store.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := store.TransitionJobState(ctx, jobID, string(workflow.JobQueued), string(workflow.JobRunning)); err != nil || !changed {
		t.Fatalf("claim: changed=%v err=%v", changed, err)
	}
	if changed, err := store.UpdateQueuedJobPayloadIfUnchanged(ctx, jobID, read.Payload, `{"repo":"owner/repo"}`, read.LifecycleGeneration); err != nil || changed {
		t.Fatalf("write after a claim: changed=%v err=%v; want nothing changed", changed, err)
	}

	// #3048 review round 9: another writer's hold committed between the
	// read and the swap is not erased by it.
	held := openExecBackendLedgerTestStore(t)
	if err := held.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobQueued), Payload: string(encoded)}); err != nil {
		t.Fatal(err)
	}
	stale, err := held.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	withHold := payload
	withHold.BlockerRetryAt = "2026-12-09T13:00:00Z"
	holdJSON, err := json.Marshal(withHold)
	if err != nil {
		t.Fatal(err)
	}
	if err := held.UpdateJobPayload(ctx, jobID, string(holdJSON)); err != nil {
		t.Fatal(err)
	}
	if changed, err := held.UpdateQueuedJobPayloadIfUnchanged(ctx, jobID, stale.Payload, `{"repo":"owner/repo"}`, stale.LifecycleGeneration); err != nil || changed {
		t.Fatalf("swap over a newer hold: changed=%v err=%v; want nothing changed", changed, err)
	}
	beforeHold, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", Instructions: "review it" + note})
	if err != nil {
		t.Fatal(err)
	}
	if removable, err := restoreQueuedPoolIsolation(ctx, held, jobID, worktree, checkout, string(beforeHold)); err != nil || !removable {
		t.Fatalf("restore after the hold: removable=%v err=%v", removable, err)
	}
	if restored, err := held.GetJob(ctx, jobID); err != nil {
		t.Fatal(err)
	} else if got, err := daemonJobPayload(restored); err != nil || got.BlockerRetryAt != withHold.BlockerRetryAt || got.WorktreePath != "" {
		t.Fatalf("restored payload = %+v, %v; want the hold kept and the worktree cleared", got, err)
	}

	queued := openExecBackendLedgerTestStore(t)
	if err := queued.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobQueued), Payload: string(encoded)}); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", Instructions: "review it" + note})
	if err != nil {
		t.Fatal(err)
	}
	if removable, err := restoreQueuedPoolIsolation(ctx, queued, jobID, worktree, checkout, string(before)); err != nil || !removable {
		t.Fatalf("restore: removable=%v err=%v", removable, err)
	}
	stored, err := queued.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := daemonJobPayload(stored)
	if err != nil {
		t.Fatal(err)
	}
	if got.Instructions != "review it"+note {
		t.Fatalf("instructions = %q; want the original prompt with only the appended note removed", got.Instructions)
	}
}

// #3048 review round 11: a checks refusal decided on a snapshot whose derived
// route a dispatch scan has since removed is obsolete; the review stays
// queued for selection, untouched, instead of failing at the same
// generation.
func TestChecksRefusalAfterRouteReturnsToLocalLeavesReviewQueued(t *testing.T) {
	const jobID = "routed-review"
	ctx := context.Background()
	routed, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo", ReviewChecksRouted: true, ReviewChecksRouteDerived: true, ExecProvider: config.RemoteExecProviderE2B})
	if err != nil {
		t.Fatal(err)
	}
	local, err := json.Marshal(workflow.JobPayload{Repo: "owner/repo"})
	if err != nil {
		t.Fatal(err)
	}
	store := openExecBackendLedgerTestStore(t)
	if err := store.CreateJob(ctx, db.Job{ID: jobID, Agent: "reviewer", Type: "review", State: string(workflow.JobQueued), Payload: string(routed)}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateJobPayload(ctx, jobID, string(local)); err != nil {
		t.Fatal(err)
	}
	w := jobWorker{Store: store, ConfigHome: t.TempDir()}
	refusal := newRemoteReviewGateRefusal(remoteReviewAvoidedCIPending, "ci pending")
	if err := w.recordRemoteReviewAdmissionRefusal(ctx, snapshot, refusal); err != nil {
		t.Fatalf("refusal: %v", err)
	}
	stored, err := store.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != string(workflow.JobQueued) || stored.Payload != string(local) {
		t.Fatalf("job = %s %s; want the local review left queued and untouched", stored.State, stored.Payload)
	}
}

// #3048 review rounds 13-15: a checks wait belongs to the route admission
// refused. Anything that decided the refusal changing ends it on the next
// listing: the generation, the provider, the upload policy, the head, the
// route itself, the gate policy, or the retry time passing. Fields outside
// the route, such as a pool-isolation worktree, keep it.
func TestChecksGateWaitEndsWhenItsRouteChanges(t *testing.T) {
	const jobID = "routed-review"
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	base := workflow.JobPayload{Repo: "owner/repo", HeadSHA: strings.Repeat("a", 40), ReviewChecksRouted: true, ReviewChecksRouteDerived: true, ExecProvider: config.RemoteExecProviderE2B}
	job := func(t *testing.T, payload workflow.JobPayload, generation int64) db.Job {
		t.Helper()
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return db.Job{ID: jobID, Type: "review", State: string(workflow.JobQueued), Payload: string(encoded), LifecycleGeneration: generation}
	}
	never := func(workflow.JobPayload) bool { return false }
	isolated := base
	isolated.WorktreePath, isolated.ReadOnlySeat = "/tmp/pool-isolation-worktree", true
	otherProvider := base
	otherProvider.ExecProvider = config.RemoteExecProviderAnySandbox
	otherUpload := base
	otherUpload.ReviewChecksUpload = config.ReviewChecksUploadMergedTree
	otherHead := base
	otherHead.HeadSHA = strings.Repeat("b", 40)
	local := workflow.JobPayload{Repo: "owner/repo", HeadSHA: base.HeadSHA}
	for _, tc := range []struct {
		name       string
		listed     workflow.JobPayload
		generation int64
		at         time.Time
		skipped    func(workflow.JobPayload) bool
		waiting    bool
	}{
		{name: "same route", listed: base, at: now, skipped: never, waiting: true},
		{name: "same route, isolated", listed: isolated, at: now, skipped: never, waiting: true},
		{name: "next generation", listed: base, generation: 1, at: now, skipped: never},
		{name: "other provider", listed: otherProvider, at: now, skipped: never},
		{name: "other upload policy", listed: otherUpload, at: now, skipped: never},
		{name: "other head", listed: otherHead, at: now, skipped: never},
		{name: "route removed", listed: local, at: now, skipped: never},
		{name: "gates skipped", listed: base, at: now, skipped: func(workflow.JobPayload) bool { return true }},
		{name: "retry time passed", listed: base, at: now.Add(diskGuardCIPendingRetryInterval), skipped: never},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := newChecksGateWaits()
			waits.hold(jobID, 0, base, now.Add(diskGuardCIPendingRetryInterval))
			kept := waits.filter([]db.Job{job(t, tc.listed, tc.generation)}, tc.at, tc.skipped)
			if waiting := len(kept) == 0; waiting != tc.waiting {
				t.Fatalf("waiting = %v, want %v", waiting, tc.waiting)
			}
			if !tc.waiting {
				// An ended wait is forgotten: the same review listed again
				// on its original route is selectable.
				if kept := waits.filter([]db.Job{job(t, base, 0)}, now, never); len(kept) != 1 {
					t.Fatal("ended wait still holds the review")
				}
			}
		})
	}
	var nilWaits *checksGateWaits
	nilWaits.hold(jobID, 0, base, now.Add(time.Hour))
	if kept := nilWaits.filter([]db.Job{job(t, base, 0)}, now, never); len(kept) != 1 {
		t.Fatal("a nil wait set held the review")
	}
}

// #3048 review round 10: routing trims the blank line in front of a note that
// opened the prompt; the undo still finds it, and keeps a copy the original
// prompt carried.
func TestRemoveAppendedNoteIgnoresTrimmedSeparator(t *testing.T) {
	note := workflow.ReadOnlyWorktreeContextNote("/srv/checkout")
	body := note[2:]
	notice := "merged-tree notice"
	for _, tc := range []struct{ name, instructions, original, want string }{
		{"appended after text", "review it" + note + "\n\n" + notice, "review it", "review it\n\n" + notice},
		{"opened an empty prompt, trimmed", body + "\n\n" + notice, "", "\n\n" + notice},
		{"trimmed to only the note", body, "", ""},
		{"original carries a copy", body + note, body, body},
		{"no appended copy", body, body, body},
	} {
		if got := removeAppendedNote(tc.instructions, tc.original, note); got != tc.want {
			t.Errorf("%s: got %q; want %q", tc.name, got, tc.want)
		}
	}
}

// #3048 review round 7: a review held for flapping between lanes is left out
// of selection only until its cooldown expires.
func TestExcludeLaneReselectHeldExpires(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	held := map[string]time.Time{"held": now.Add(time.Second)}
	jobs := []db.Job{{ID: "held"}, {ID: "free"}}
	if got := excludeLaneReselectHeld(append([]db.Job(nil), jobs...), held, now); len(got) != 1 || got[0].ID != "free" {
		t.Fatalf("inside the cooldown: %+v; want only the free job", got)
	}
	if got := excludeLaneReselectHeld(append([]db.Job(nil), jobs...), held, now.Add(2*time.Second)); len(got) != 2 || len(held) != 0 {
		t.Fatalf("after the cooldown: %+v held %v; want both jobs and the hold forgotten", got, held)
	}
}
