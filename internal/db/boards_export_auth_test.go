package db

import (
	"context"
	"testing"
)

func TestAuthorizeBoardExportEnforcesOptInOwnerAndIsolation(t *testing.T) {
	ctx := context.Background()
	f := newBoardFixture(t)

	// Default AllowExport=false denies even the release owner.
	wantBoardErr(t, "default off", f.s.AuthorizeBoardExport(ctx, f.as("lead"), boardTestProject, boardTestNow), ErrBoardUnavailable)

	// Opt in AllowExport=true: owner succeeds, member and zero principal fail.
	f.policy.AllowExport = true
	if err := f.s.AuthorizeBoardExport(ctx, f.as("lead"), boardTestProject, boardTestNow); err != nil {
		t.Fatalf("authorized owner denied: %v", err)
	}
	wantBoardErr(t, "non-owner member", f.s.AuthorizeBoardExport(ctx, f.as("ann"), boardTestProject, boardTestNow), ErrBoardUnavailable)
	wantBoardErr(t, "zero principal", f.s.AuthorizeBoardExport(ctx, BoardPrincipal{}, boardTestProject, boardTestNow), ErrBoardUnavailable)
	wantBoardErr(t, "cross-project", f.s.AuthorizeBoardExport(ctx, f.as("lead"), "example/other", boardTestNow), ErrBoardUnavailable)

	// Reviewing owner, archived owner, and off policy all fail closed.
	lead := f.as("lead")
	f.policy.Reviewers = []string{"lead"}
	wantBoardErr(t, "reviewing owner", f.s.AuthorizeBoardExport(ctx, lead, boardTestProject, boardTestNow), ErrBoardUnavailable)
	f.policy.Reviewers = nil

	if err := f.s.UpsertOrgRoleArchived(ctx, OrgRoleArchived{Role: "lead"}); err != nil {
		t.Fatal(err)
	}
	wantBoardErr(t, "archived owner", f.s.AuthorizeBoardExport(ctx, lead, boardTestProject, boardTestNow), ErrBoardUnavailable)
	if _, err := f.s.DeleteOrgRoleArchived(ctx, "lead"); err != nil {
		t.Fatal(err)
	}

	f.policy.Mode = BoardModeOff
	wantBoardErr(t, "mode off", f.s.AuthorizeBoardExport(ctx, lead, boardTestProject, boardTestNow), ErrBoardUnavailable)
}
