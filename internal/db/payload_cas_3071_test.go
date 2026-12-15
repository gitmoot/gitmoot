package db

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestModifyJobPayloadRetriesConcurrentFieldUpdate3071(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.CreateJob(ctx, Job{
		ID:      "job-cas-retry",
		Agent:   "worker",
		Type:    "review",
		State:   "queued",
		Payload: `{"repo":"acme/widget","pull_request":42,"branch":"main"}`,
	}); err != nil {
		t.Fatal(err)
	}

	var fired atomic.Bool
	store.SetBeforeJobPayloadWriteForTest(func(jobID string) {
		if jobID != "job-cas-retry" || !fired.CompareAndSwap(false, true) {
			return
		}
		// Concurrent writer commits a different field between read and write.
		if err := store.UpdateJobPayload(ctx, jobID, `{"repo":"acme/widget","pull_request":42,"branch":"main","sender":"concurrent-writer"}`); err != nil {
			t.Errorf("concurrent UpdateJobPayload: %v", err)
		}
	})
	t.Cleanup(func() { store.SetBeforeJobPayloadWriteForTest(nil) })

	attempts := 0
	written, err := store.ModifyJobPayload(ctx, "job-cas-retry", ModifyJobPayloadOptions{}, func(current Job) (string, bool, error) {
		attempts++
		var m map[string]any
		if err := json.Unmarshal([]byte(current.Payload), &m); err != nil {
			return "", false, err
		}
		m["head_sha"] = "deadbeef"
		encoded, err := json.Marshal(m)
		if err != nil {
			return "", false, err
		}
		return string(encoded), true, nil
	})
	if err != nil {
		t.Fatalf("ModifyJobPayload returned error: %v", err)
	}
	if !written {
		t.Fatal("ModifyJobPayload returned written=false, want true")
	}
	if attempts < 2 {
		t.Fatalf("modify called %d time(s), want at least 2 (CAS retry)", attempts)
	}

	got, err := store.GetJob(ctx, "job-cas-retry")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(got.Payload), &m); err != nil {
		t.Fatal(err)
	}
	if m["head_sha"] != "deadbeef" {
		t.Fatalf("head_sha = %v, want deadbeef", m["head_sha"])
	}
	if m["sender"] != "concurrent-writer" {
		t.Fatalf("sender = %v, want concurrent-writer (lost update!)", m["sender"])
	}
}

func TestModifyJobPayloadRespectsGenerationAndStatePredicates3071(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.CreateJob(ctx, Job{
		ID:      "job-cas-pred",
		Agent:   "worker",
		Type:    "review",
		State:   "queued",
		Payload: `{"repo":"acme/widget","pull_request":7}`,
	}); err != nil {
		t.Fatal(err)
	}

	job, err := store.GetJob(ctx, "job-cas-pred")
	if err != nil {
		t.Fatal(err)
	}

	// Wrong generation returns (false, nil).
	wrongGen := job.LifecycleGeneration + 1
	written, err := store.ModifyJobPayload(ctx, job.ID, ModifyJobPayloadOptions{AtGeneration: &wrongGen}, func(current Job) (string, bool, error) {
		t.Fatal("modify should not run when generation mismatches at read time")
		return current.Payload, true, nil
	})
	if err != nil || written {
		t.Fatalf("wrong generation: got (%v, %v), want (false, nil)", written, err)
	}

	// Wrong state returns (false, nil).
	written, err = store.ModifyJobPayload(ctx, job.ID, ModifyJobPayloadOptions{RequireState: "running"}, func(current Job) (string, bool, error) {
		t.Fatal("modify should not run when state mismatches at read time")
		return current.Payload, true, nil
	})
	if err != nil || written {
		t.Fatalf("wrong state: got (%v, %v), want (false, nil)", written, err)
	}

	// Generation advances between read and write -> returns (false, nil), row untouched.
	var fired atomic.Bool
	store.SetBeforeJobPayloadWriteForTest(func(jobID string) {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		if _, err := store.TransitionJobState(ctx, jobID, "queued", "running"); err != nil {
			t.Errorf("TransitionJobState queued->running: %v", err)
		}
		if _, err := store.TransitionJobState(ctx, jobID, "running", "queued"); err != nil {
			t.Errorf("TransitionJobState running->queued: %v", err)
		}
	})
	t.Cleanup(func() { store.SetBeforeJobPayloadWriteForTest(nil) })

	gen := job.LifecycleGeneration
	written, err = store.ModifyJobPayload(ctx, job.ID, ModifyJobPayloadOptions{AtGeneration: &gen}, func(current Job) (string, bool, error) {
		return `{"repo":"acme/widget","pull_request":7,"head_sha":"stale"}`, true, nil
	})
	if err != nil || written {
		t.Fatalf("raced generation: got (%v, %v), want (false, nil)", written, err)
	}
	after, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Payload != job.Payload {
		t.Fatalf("payload changed on lost generation: got %s, want %s", after.Payload, job.Payload)
	}
}

func TestModifyJobPayloadExhaustedRetries3071(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.CreateJob(ctx, Job{
		ID:      "job-cas-exhaust",
		Agent:   "worker",
		Type:    "ask",
		State:   "queued",
		Payload: `{"repo":"acme/widget","branch":"v0"}`,
	}); err != nil {
		t.Fatal(err)
	}

	inHook := false
	seq := 0
	store.SetBeforeJobPayloadWriteForTest(func(jobID string) {
		if inHook || jobID != "job-cas-exhaust" {
			return
		}
		inHook = true
		defer func() { inHook = false }()
		seq++
		p, _ := json.Marshal(map[string]any{"repo": "acme/widget", "branch": "v" + string(rune('0'+seq))})
		_ = store.UpdateJobPayload(ctx, jobID, string(p))
	})
	t.Cleanup(func() { store.SetBeforeJobPayloadWriteForTest(nil) })

	written, err := store.ModifyJobPayload(ctx, "job-cas-exhaust", ModifyJobPayloadOptions{maxAttempts: 3}, func(current Job) (string, bool, error) {
		return `{"repo":"acme/widget","branch":"mine"}`, true, nil
	})
	if written {
		t.Fatal("expected written=false when retries exhausted")
	}
	if !errors.Is(err, ErrJobPayloadCASExhausted) {
		t.Fatalf("err = %v, want ErrJobPayloadCASExhausted", err)
	}
}

func TestModifyJobPayloadAndTransitionWithEvent3071(t *testing.T) {
	ctx := context.Background()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.CreateJob(ctx, Job{
		ID:      "job-cas-transition",
		Agent:   "worker",
		Type:    "review",
		State:   "running",
		Payload: `{"repo":"acme/widget","pull_request":9}`,
	}); err != nil {
		t.Fatal(err)
	}

	var fired atomic.Bool
	store.SetBeforeJobPayloadWriteForTest(func(jobID string) {
		if jobID != "job-cas-transition" || !fired.CompareAndSwap(false, true) {
			return
		}
		if err := store.UpdateJobPayload(ctx, jobID, `{"repo":"acme/widget","pull_request":9,"sender":"concurrent"}`); err != nil {
			t.Errorf("concurrent UpdateJobPayload: %v", err)
		}
	})
	t.Cleanup(func() { store.SetBeforeJobPayloadWriteForTest(nil) })

	transitioned, err := store.ModifyJobPayloadAndTransitionWithEvent(
		ctx, "job-cas-transition", "running", "queued", ModifyJobPayloadOptions{},
		JobEvent{JobID: "job-cas-transition", Kind: "blocker_deferred", Message: "retry later"},
		func(current Job) (string, bool, error) {
			var m map[string]any
			if err := json.Unmarshal([]byte(current.Payload), &m); err != nil {
				return "", false, err
			}
			m["blocker_class"] = "runtime_quota"
			encoded, err := json.Marshal(m)
			if err != nil {
				return "", false, err
			}
			return string(encoded), true, nil
		},
	)
	if err != nil || !transitioned {
		t.Fatalf("ModifyJobPayloadAndTransitionWithEvent = (%v, %v), want (true, nil)", transitioned, err)
	}

	got, err := store.GetJob(ctx, "job-cas-transition")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "queued" {
		t.Fatalf("state = %q, want queued", got.State)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(got.Payload), &m); err != nil {
		t.Fatal(err)
	}
	if m["blocker_class"] != "runtime_quota" {
		t.Fatalf("blocker_class = %v, want runtime_quota", m["blocker_class"])
	}
	if m["sender"] != "concurrent" {
		t.Fatalf("sender = %v, want concurrent (lost update!)", m["sender"])
	}
	events, err := store.ListJobEvents(ctx, "job-cas-transition")
	if err != nil {
		t.Fatal(err)
	}
	deferredCount := 0
	for _, ev := range events {
		if ev.Kind == "blocker_deferred" {
			deferredCount++
		}
	}
	if deferredCount != 1 {
		t.Fatalf("blocker_deferred event count = %d, want 1", deferredCount)
	}
}
