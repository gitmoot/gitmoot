package cli

import (
	"context"
	"errors"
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
	// createdLabels are the labels a created issue carries: CreateIssue labels
	// only best effort, so nil is a creation whose labelling failed.
	createdLabels []string
	added         [][]string
	addErr        error
	// addResult, when not nil, is the issue's labels after an add; otherwise
	// the add leaves createdLabels plus the labels it was asked for, as
	// GitHub's add returns every label the issue carries.
	addResult []string
}

func (f *followUpGitHub) ListIssues(_ context.Context, _ github.Repository, state string) ([]github.Issue, error) {
	f.states = append(f.states, state)
	return f.issues, nil
}

func (f *followUpGitHub) CreateIssue(_ context.Context, input github.CreateIssueInput) (github.Issue, error) {
	f.created = append(f.created, input)
	return github.Issue{Number: 99, URL: "https://github.com/gitmoot/gitmoot/issues/new", Labels: f.createdLabels}, nil
}

func (f *followUpGitHub) AddIssueLabels(_ context.Context, _ github.Repository, _ int64, labels []string) ([]string, error) {
	f.added = append(f.added, labels)
	if f.addErr != nil {
		return nil, f.addErr
	}
	if f.addResult != nil {
		return f.addResult, nil
	}
	return append(append([]string{}, f.createdLabels...), labels...), nil
}

// #2821: a deferral filing requires its labels. Whether the uid marker matched
// an existing issue or a new one was created, a missing label is added once,
// and an add that fails or leaves one missing fails the filing, so the stop
// round takes no receipt and the findings keep blocking.
func TestReviewFollowUpIssueConfirmsRequiredLabels(t *testing.T) {
	ctx := context.Background()
	required := []string{"review-deferred", "agent:gitmoot"}
	file := func(gh *followUpGitHub, requireLabels bool) (string, error) {
		t.Helper()
		var engine workflow.Engine
		followUpIssueMemo.reset()
		wireReviewPostMergeIssues(&engine, gh)
		return engine.PostMergeFollowUpIssue(ctx, workflow.FollowUpIssue{Repo: "gitmoot/gitmoot", UID: "job@1/0:stop",
			Title: "title", Body: "body\n", Labels: required, RequireLabels: requireLabels})
	}
	unlabeled := func() []github.Issue {
		return []github.Issue{{Number: 5, URL: "https://github.com/gitmoot/gitmoot/issues/5", Body: "old\n\nfinding-uid: job@1/0:stop\n"}}
	}

	t.Run("a reused unlabeled issue gets its labels, then the receipt", func(t *testing.T) {
		gh := &followUpGitHub{issues: unlabeled()}
		url, err := file(gh, true)
		if err != nil || url != "https://github.com/gitmoot/gitmoot/issues/5" {
			t.Fatalf("url = %q err = %v, want the reused issue once labelled", url, err)
		}
		if len(gh.created) != 0 || len(gh.added) != 1 || strings.Join(gh.added[0], ",") != "review-deferred,agent:gitmoot" {
			t.Fatalf("created = %d added = %v, want one add of both labels to the reused issue", len(gh.created), gh.added)
		}
	})

	t.Run("a reused issue already labelled needs no add", func(t *testing.T) {
		issues := unlabeled()
		issues[0].Labels = []string{"Review-Deferred", "agent:gitmoot", "bug"}
		gh := &followUpGitHub{issues: issues}
		if url, err := file(gh, true); err != nil || url != "https://github.com/gitmoot/gitmoot/issues/5" || len(gh.added) != 0 {
			t.Fatalf("url = %q err = %v added = %v, want the labelled issue reused as is", url, err, gh.added)
		}
	})

	t.Run("a created issue whose best-effort labelling failed gets only the missing label", func(t *testing.T) {
		gh := &followUpGitHub{createdLabels: []string{"review-deferred"}}
		url, err := file(gh, true)
		if err != nil || url != "https://github.com/gitmoot/gitmoot/issues/new" {
			t.Fatalf("url = %q err = %v, want the new issue once labelled", url, err)
		}
		if len(gh.added) != 1 || strings.Join(gh.added[0], ",") != "agent:gitmoot" {
			t.Fatalf("added = %v, want one add of the missing agent label", gh.added)
		}
	})

	t.Run("a failed label add fails the filing", func(t *testing.T) {
		gh := &followUpGitHub{issues: unlabeled(), addErr: errors.New("HTTP 403")}
		url, err := file(gh, true)
		if err == nil || url != "" || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("url = %q err = %v, want no receipt when the labels cannot be added", url, err)
		}
		if len(gh.added) != 1 {
			t.Fatalf("added = %v, want exactly one attempt", gh.added)
		}
	})

	t.Run("an add that still leaves a label missing fails the filing", func(t *testing.T) {
		gh := &followUpGitHub{issues: unlabeled(), addResult: []string{"review-deferred"}}
		if url, err := file(gh, true); err == nil || url != "" || !strings.Contains(err.Error(), "agent:gitmoot") {
			t.Fatalf("url = %q err = %v, want a failed filing naming the missing label", url, err)
		}
	})

	t.Run("a filing that does not require labels is unchanged", func(t *testing.T) {
		gh := &followUpGitHub{issues: unlabeled(), addErr: errors.New("HTTP 403")}
		if url, err := file(gh, false); err != nil || url != "https://github.com/gitmoot/gitmoot/issues/5" || len(gh.added) != 0 {
			t.Fatalf("url = %q err = %v added = %v, want the unlabeled issue reused without a label check", url, err, gh.added)
		}
	})
}

func TestReviewFollowUpIssueDeduplicatesOnTheTrailingUIDLine(t *testing.T) {
	ctx := context.Background()
	file := func(gh *followUpGitHub) string {
		t.Helper()
		var engine workflow.Engine
		followUpIssueMemo.reset()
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

// searchingFollowUpGitHub adds the issue-search capability to followUpGitHub.
type searchingFollowUpGitHub struct {
	*followUpGitHub
	found     []github.Issue
	searchErr error
	searches  []string
}

func (s *searchingFollowUpGitHub) SearchIssuesByBody(_ context.Context, _ github.Repository, text string) ([]github.Issue, error) {
	s.searches = append(s.searches, text)
	return s.found, s.searchErr
}

// The filer looks a uid up by issue search (search quota) before the full
// listing (core quota), and remembers what it filed for the process.
func TestReviewFollowUpIssueLookupPrefersSearchAndMemory(t *testing.T) {
	ctx := context.Background()
	request := workflow.FollowUpIssue{Repo: "gitmoot/gitmoot", UID: "job@1/0", Title: "title", Body: "body\n"}
	fileWith := func(engine *workflow.Engine) string {
		t.Helper()
		followUpIssueMemo.reset()
		url, err := engine.PostMergeFollowUpIssue(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		return url
	}

	t.Run("search finds the issue without a listing", func(t *testing.T) {
		gh := &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{}, found: []github.Issue{
			{URL: "https://github.com/gitmoot/gitmoot/issues/6", Body: "finding-uid: job@1/0\nquoted, then prose"},
			{URL: "https://github.com/gitmoot/gitmoot/issues/5", Body: "old\n\nfinding-uid: job@1/0\n"},
		}}
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		if got := fileWith(&engine); got != "https://github.com/gitmoot/gitmoot/issues/5" || len(gh.created) != 0 {
			t.Fatalf("url = %q created = %d, want issue #5 reused", got, len(gh.created))
		}
		if len(gh.states) != 0 || strings.Join(gh.searches, ",") != "finding-uid: job@1/0" {
			t.Fatalf("listings = %v searches = %v, want one search and no listing", gh.states, gh.searches)
		}
	})

	t.Run("search with no exact match creates without a listing", func(t *testing.T) {
		gh := &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{}, found: []github.Issue{{Body: "x\nfinding-uid: job@1/01"}}}
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		if got := fileWith(&engine); got != "https://github.com/gitmoot/gitmoot/issues/new" || len(gh.states) != 0 {
			t.Fatalf("url = %q listings = %v, want a new issue and no listing", got, gh.states)
		}
	})

	t.Run("a search error falls back to the listing", func(t *testing.T) {
		gh := &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{issues: []github.Issue{
			{URL: "https://github.com/gitmoot/gitmoot/issues/5", Body: "old\n\nfinding-uid: job@1/0\n"},
		}}, searchErr: errors.New("HTTP 422")}
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		if got := fileWith(&engine); got != "https://github.com/gitmoot/gitmoot/issues/5" || len(gh.created) != 0 {
			t.Fatalf("url = %q created = %d, want issue #5 reused", got, len(gh.created))
		}
		if len(gh.searches) != 1 || strings.Join(gh.states, ",") != "all" {
			t.Fatalf("searches = %v listings = %v, want a search then one listing", gh.searches, gh.states)
		}
	})

	t.Run("a second filing of the same uid makes no lookup, across an engine rebuild", func(t *testing.T) {
		gh := &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{}}
		followUpIssueMemo.reset()
		t.Cleanup(followUpIssueMemo.reset)
		file := func() string { // a fresh engine per filing, as the daemon builds one per tick
			t.Helper()
			var engine workflow.Engine
			wireReviewPostMergeIssues(&engine, gh)
			url, err := engine.PostMergeFollowUpIssue(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			return url
		}
		first, second := file(), file()
		if first != second || len(gh.created) != 1 {
			t.Fatalf("urls = %q, %q created = %d, want one issue", first, second, len(gh.created))
		}
		if len(gh.searches) != 1 || len(gh.states) != 0 {
			t.Fatalf("searches = %v listings = %v, want only the first filing's search", gh.searches, gh.states)
		}
	})
}
