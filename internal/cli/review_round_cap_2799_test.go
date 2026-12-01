package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	open    []github.Issue
	closed  []github.Issue
	since   []time.Time
	created []github.CreateIssueInput
}

func (f *followUpGitHub) ListIssues(context.Context, github.Repository, string) ([]github.Issue, error) {
	return f.open, nil
}

func (f *followUpGitHub) ListClosedIssuesUpdatedSince(_ context.Context, _ github.Repository, since time.Time) ([]github.Issue, error) {
	f.since = append(f.since, since)
	return f.closed, nil
}

func (f *followUpGitHub) CreateIssue(_ context.Context, input github.CreateIssueInput) (github.Issue, error) {
	f.created = append(f.created, input)
	return github.Issue{URL: "https://github.com/gitmoot/gitmoot/issues/new"}, nil
}

func TestReviewFollowUpIssueDeduplicatesOnTheTrailingUIDLine(t *testing.T) {
	ctx := context.Background()
	labels := []string{"review-deferred", "agent:gitmoot"}
	jobCreated := time.Now().Add(-40 * 24 * time.Hour)
	file := func(gh *followUpGitHub) string {
		t.Helper()
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		url, err := engine.PostMergeFollowUpIssue(ctx, workflow.FollowUpIssue{Repo: "gitmoot/gitmoot", UID: "job@1/0",
			NotBefore: jobCreated, Title: "title", Body: "body\n\nfinding-uid: job@1/0\n", Labels: labels})
		if err != nil {
			t.Fatal(err)
		}
		return url
	}

	t.Run("an issue closed since the job was created is reused, whatever its labels", func(t *testing.T) {
		gh := &followUpGitHub{closed: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/5", State: "closed", Body: "old\n\nfinding-uid: job@1/0\n\n"}}}
		if got := file(gh); got != "https://github.com/gitmoot/gitmoot/issues/5" || len(gh.created) != 0 {
			t.Fatalf("url = %q created = %d, want the closed issue reused", got, len(gh.created))
		}
		if len(gh.since) != 1 || !gh.since[0].Equal(jobCreated.Add(-followUpClockSkew)) {
			t.Fatalf("closed listing since = %v, want the job's creation less the clock skew, however long ago", gh.since)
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

	t.Run("a client that cannot list closed issues files nothing", func(t *testing.T) {
		gh := &openOnlyGitHub{}
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		if _, err := engine.PostMergeFollowUpIssue(ctx, workflow.FollowUpIssue{Repo: "gitmoot/gitmoot", UID: "job@1/0", Title: "t", Body: "b"}); err == nil || gh.creates != 0 {
			t.Fatalf("err = %v creates = %d, want an error and no issue", err, gh.creates)
		}
	})
}

type openOnlyGitHub struct {
	github.Client
	creates int
}

func (f *openOnlyGitHub) ListIssues(context.Context, github.Repository, string) ([]github.Issue, error) {
	return nil, nil
}

func (f *openOnlyGitHub) CreateIssue(context.Context, github.CreateIssueInput) (github.Issue, error) {
	f.creates++
	return github.Issue{}, nil
}
