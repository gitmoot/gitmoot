package db

import (
	"context"
	"slices"
	"testing"
)

// #2784: ListRecentReviewJobsByActingRole's SQL date filter must restrict its
// fast-path exclusion to canonical UTC timestamps and leave non-canonical forms
// (such as leading tabs or non-UTC offsets) to Go's exact time-window filter.
func TestListRecentReviewJobsByActingRoleCanonicalFastPath(t *testing.T) {
	ctx := context.Background()
	store := openHeadlessTestStore(t)

	type fixture struct {
		id        string
		state     string
		createdAt string
		updatedAt string
		want      bool
	}
	cases := []fixture{
		// Canonical UTC strictly before sinceDate: excluded by SQL fast path.
		{id: "old-sqlite", state: "succeeded", createdAt: "2026-11-26 23:59:59", updatedAt: "2026-11-26 23:59:59", want: false},
		{id: "old-sqlite-frac", state: "succeeded", createdAt: "2026-11-26 23:59:59.999999999", updatedAt: "2026-11-26 23:59:59.999999999", want: false},
		{id: "old-rfc3339z", state: "succeeded", createdAt: "2026-11-26T23:59:59Z", updatedAt: "2026-11-26T23:59:59Z", want: false},
		{id: "old-rfc3339z-frac", state: "succeeded", createdAt: "2026-11-26T23:59:59.5Z", updatedAt: "2026-11-26T23:59:59.5Z", want: false},
		{id: "old-empty-updated", state: "succeeded", createdAt: "2026-11-26 12:00:00", updatedAt: "", want: false},
		// Canonical UTC on or after sinceDate: included.
		{id: "recent-sqlite", state: "succeeded", createdAt: "2026-11-27 00:00:00", updatedAt: "2026-11-27 00:00:00", want: true},
		{id: "recent-sqlite-frac", state: "succeeded", createdAt: "2026-11-27 00:00:00.123", updatedAt: "2026-11-27 00:00:00.123", want: true},
		{id: "recent-rfc3339z", state: "succeeded", createdAt: "2026-11-27T00:00:00Z", updatedAt: "2026-11-27T00:00:00Z", want: true},
		{id: "recent-rfc3339z-frac", state: "succeeded", createdAt: "2026-11-27T00:00:00.123Z", updatedAt: "2026-11-27T00:00:00.123Z", want: true},
		// Non-canonical timestamps: passed through to Go's exact filter.
		{id: "tab-offset", state: "succeeded", createdAt: "\t2026-11-26T23:00:01-13:00", updatedAt: "\t2026-11-26T23:00:01-13:00", want: true},
		{id: "space-offset", state: "succeeded", createdAt: " 2026-11-26T23:00:01-13:00", updatedAt: " 2026-11-26T23:00:01-13:00", want: true},
		{id: "non-utc-offset", state: "succeeded", createdAt: "2026-11-25T23:00:01-14:00", updatedAt: "2026-11-25T23:00:01-14:00", want: true},
		// Queued/running always included regardless of timestamp.
		{id: "old-queued", state: "queued", createdAt: "2026-11-01 00:00:00", updatedAt: "2026-11-01 00:00:00", want: true},
		{id: "old-running", state: "running", createdAt: "2026-11-01 00:00:00", updatedAt: "2026-11-01 00:00:00", want: true},
	}

	var wantIDs []string
	for _, tc := range cases {
		if err := store.CreateJob(ctx, Job{
			ID:      tc.id,
			Agent:   "reviewer",
			Type:    "review",
			State:   tc.state,
			Payload: `{"repo":"acme/widget","pull_request":1,"acting_org_role":"builder"}`,
		}); err != nil {
			t.Fatalf("CreateJob %s: %v", tc.id, err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET created_at = ?, updated_at = ? WHERE id = ?`, tc.createdAt, tc.updatedAt, tc.id); err != nil {
			t.Fatalf("update timestamps %s: %v", tc.id, err)
		}
		if tc.want {
			wantIDs = append(wantIDs, tc.id)
		}
	}

	jobs, err := store.ListRecentReviewJobsByActingRole(ctx, "builder", "2026-11-27")
	if err != nil {
		t.Fatalf("ListRecentReviewJobsByActingRole: %v", err)
	}
	gotIDs := make([]string, 0, len(jobs))
	for _, j := range jobs {
		gotIDs = append(gotIDs, j.ID)
	}
	slices.Sort(gotIDs)
	slices.Sort(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("got IDs = %v, want %v", gotIDs, wantIDs)
	}
}
