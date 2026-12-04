package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func TestUnreadableReviewPolicyTurnsTheRoundCapOff(t *testing.T) {
	home := t.TempDir()
	policy := loadReviewConfig(home).For("gitmoot/gitmoot")
	if policy.RoundCap != config.DefaultReviewRoundCap {
		t.Fatalf("round cap with no config file = %d, want the default %d", policy.RoundCap, config.DefaultReviewRoundCap)
	}
	if policy.StopRound != config.DefaultReviewStopRound {
		t.Fatalf("stop round with no config file = %d, want the default %d", policy.StopRound, config.DefaultReviewStopRound)
	}
	if err := os.WriteFile(filepath.Join(home, config.ConfigName), []byte("[review\nround_cap = 4\nstop_round = 6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy = loadReviewConfig(home).For("gitmoot/gitmoot")
	if policy.RoundCap != 0 {
		t.Fatalf("round cap with an unreadable [review] section = %d, want 0: the cap relaxes blocking", policy.RoundCap)
	}
	if policy.StopRound != 0 {
		t.Fatalf("stop round with an unreadable [review] section = %d, want 0: the stop round relaxes blocking", policy.StopRound)
	}
}

// followUpGitHub fakes the issue calls the follow-up hook makes; every other
// github.Client method panics through the nil embedded interface.
type followUpGitHub struct {
	github.Client
	issues  []github.Issue
	states  []string
	created []github.CreateIssueInput
}

func (f *followUpGitHub) ListIssues(_ context.Context, _ github.Repository, state string) ([]github.Issue, error) {
	f.states = append(f.states, state)
	return f.issues, nil
}

func (f *followUpGitHub) CreateIssue(_ context.Context, input github.CreateIssueInput) (github.Issue, error) {
	f.created = append(f.created, input)
	return github.Issue{URL: "https://github.com/gitmoot/gitmoot/issues/new"}, nil
}

func TestReviewFollowUpIssueDeduplicatesOnTheTrailingUIDLine(t *testing.T) {
	ctx := context.Background()
	file := func(gh *followUpGitHub) string {
		t.Helper()
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		url, err := engine.PostMergeFollowUpIssue(ctx, workflow.FollowUpIssue{Repo: "gitmoot/gitmoot", UID: "job@1/0",
			Title: "title", Body: "body\n", Labels: []string{"review-deferred", "agent:gitmoot"}})
		if err != nil {
			t.Fatal(err)
		}
		return url
	}

	t.Run("a new issue ends with the canonical marker", func(t *testing.T) {
		gh := &followUpGitHub{}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/new" || len(gh.created) != 1 {
			t.Fatalf("url = %q created = %d, want one new issue", got, len(gh.created))
		}
		if body := gh.created[0].Body; body != "body\n\nfinding-uid: job@1/0\n" {
			t.Fatalf("body = %q, want the marker appended by the filer", body)
		}
	})

	t.Run("an issue in any state, whatever its labels, is reused", func(t *testing.T) {
		gh := &followUpGitHub{issues: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/5", State: "closed", Body: "old\n\nfinding-uid: job@1/0\n\n"}}}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/5" || len(gh.created) != 0 {
			t.Fatalf("url = %q created = %d, want the closed issue reused", got, len(gh.created))
		}
		if strings.Join(gh.states, ",") != "all" {
			t.Fatalf("listed states = %v, want one listing of every issue", gh.states)
		}
	})

	t.Run("a marker quoted inside another issue's prose does not match", func(t *testing.T) {
		gh := &followUpGitHub{issues: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/6",
			Body: "finding-uid: job@1/0\nquoted above, then more text\nfinding-uid: other@1/3"}}}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/new" || len(gh.created) != 1 {
			t.Fatalf("url = %q created = %d, want a new issue", got, len(gh.created))
		}
	})

	t.Run("a uid that is a prefix of another does not match", func(t *testing.T) {
		gh := &followUpGitHub{issues: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/7", Body: "x\nfinding-uid: job@1/01"}}}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/new" {
			t.Fatalf("url = %q, want a new issue", got)
		}
	})
}
