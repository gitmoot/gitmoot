package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func TestUnreadableReviewPolicyTurnsTheRoundCapOff(t *testing.T) {
	home := t.TempDir()
	if got := loadReviewConfig(home).For("gitmoot/gitmoot").RoundCap; got != config.DefaultReviewRoundCap {
		t.Fatalf("round cap with no config file = %d, want the default %d", got, config.DefaultReviewRoundCap)
	}
	if err := os.WriteFile(filepath.Join(home, config.ConfigName), []byte("[review\nround_cap = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadReviewConfig(home).For("gitmoot/gitmoot").RoundCap; got != 0 {
		t.Fatalf("round cap with an unreadable [review] section = %d, want 0: the cap relaxes blocking", got)
	}
}

// followUpGitHub fakes the issue calls the follow-up hook makes; every other
// github.Client method panics through the nil embedded interface.
type followUpGitHub struct {
	github.Client
	open     []github.Issue
	labelled []github.Issue
	labels   [][]string
	created  []github.CreateIssueInput
}

func (f *followUpGitHub) ListIssues(context.Context, github.Repository, string) ([]github.Issue, error) {
	return f.open, nil
}

func (f *followUpGitHub) ListIssuesWithLabels(_ context.Context, _ github.Repository, state string, labels []string) ([]github.Issue, error) {
	if state != "all" {
		return nil, nil
	}
	f.labels = append(f.labels, labels)
	return f.labelled, nil
}

func (f *followUpGitHub) CreateIssue(_ context.Context, input github.CreateIssueInput) (github.Issue, error) {
	f.created = append(f.created, input)
	return github.Issue{URL: "https://github.com/gitmoot/gitmoot/issues/new"}, nil
}

func TestReviewFollowUpIssueDeduplicatesOnTheTrailingUIDLine(t *testing.T) {
	ctx := context.Background()
	labels := []string{"review-deferred", "agent:gitmoot"}
	file := func(gh *followUpGitHub) string {
		t.Helper()
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		url, err := engine.PostMergeFollowUpIssue(ctx, "gitmoot/gitmoot", "job@1/0", "title", "body\n\nfinding-uid: job@1/0\n", labels)
		if err != nil {
			t.Fatal(err)
		}
		return url
	}

	t.Run("a closed issue carrying the label and the marker is reused", func(t *testing.T) {
		gh := &followUpGitHub{labelled: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/5", Body: "old\n\nfinding-uid: job@1/0\n\n"}}}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/5" || len(gh.created) != 0 {
			t.Fatalf("url = %q created = %d, want the closed issue reused", got, len(gh.created))
		}
		if len(gh.labels) != 1 || len(gh.labels[0]) != 1 || gh.labels[0][0] != "review-deferred" {
			t.Fatalf("closed-issue search labels = %v, want only the issue-kind label", gh.labels)
		}
	})

	t.Run("a marker quoted inside another issue's prose does not match", func(t *testing.T) {
		gh := &followUpGitHub{open: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/6",
			Body: "finding-uid: job@1/0\nquoted above, then more text\nfinding-uid: other@1/3"}}}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/new" || len(gh.created) != 1 {
			t.Fatalf("url = %q created = %d, want a new issue", got, len(gh.created))
		}
	})

	t.Run("a uid that is a prefix of another does not match", func(t *testing.T) {
		gh := &followUpGitHub{open: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/7", Body: "x\nfinding-uid: job@1/01"}}}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/new" {
			t.Fatalf("url = %q, want a new issue", got)
		}
	})
}
