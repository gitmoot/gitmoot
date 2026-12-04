package cli

import (
	"context"
	"errors"
	"fmt"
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
	policy := loadReviewConfigFile(rootConfigFile(home)).For("gitmoot/gitmoot")
	if policy.RoundCap != config.DefaultReviewRoundCap {
		t.Fatalf("round cap with no config file = %d, want the default %d", policy.RoundCap, config.DefaultReviewRoundCap)
	}
	if policy.StopRound != config.DefaultReviewStopRound {
		t.Fatalf("stop round with no config file = %d, want the default %d", policy.StopRound, config.DefaultReviewStopRound)
	}
	if err := os.WriteFile(filepath.Join(home, config.ConfigName), []byte("[review\nround_cap = 4\nstop_round = 6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy = loadReviewConfigFile(rootConfigFile(home)).For("gitmoot/gitmoot")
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

// searchingFollowUpGitHub adds the cheap lookups (issue search, newest page)
// and the issue re-read to followUpGitHub.
type searchingFollowUpGitHub struct {
	*followUpGitHub
	found       []github.Issue
	incomplete  bool
	searchErr   error
	searches    []string
	newest      []github.Issue
	newestErr   error
	newestReads int
	// byNumber is what GetIssue returns; a number absent from it is a 404.
	byNumber map[int64]github.Issue
	reads    []int64
}

func (s *searchingFollowUpGitHub) SearchIssuesByBody(_ context.Context, _ github.Repository, text string) ([]github.Issue, bool, error) {
	s.searches = append(s.searches, text)
	return s.found, !s.incomplete, s.searchErr
}

func (s *searchingFollowUpGitHub) ListNewestIssues(_ context.Context, _ github.Repository, n int) ([]github.Issue, error) {
	s.newestReads++
	if n != followUpNewestIssues {
		return nil, fmt.Errorf("newest page of %d, want %d", n, followUpNewestIssues)
	}
	return s.newest, s.newestErr
}

func (s *searchingFollowUpGitHub) GetIssue(_ context.Context, repo github.Repository, number int64) (github.Issue, error) {
	s.reads = append(s.reads, number)
	issue, ok := s.byNumber[number]
	if !ok {
		return github.Issue{}, fmt.Errorf("gh: Not Found (HTTP 404): %s#%d", repo.FullName(), number)
	}
	return issue, nil
}

// The filer looks a uid up by issue search (search quota), confirms a miss
// against the newest issues, and lists every issue (core quota) only when the
// cheap lookups cannot answer (#2841).
func TestReviewFollowUpIssueLookupPrefersSearch(t *testing.T) {
	ctx := context.Background()
	request := workflow.FollowUpIssue{Repo: "gitmoot/gitmoot", UID: "job@1/0", Title: "title", Body: "body\n"}
	issue5 := github.Issue{Number: 5, URL: "https://github.com/gitmoot/gitmoot/issues/5", Body: "old\n\nfinding-uid: job@1/0\n"}
	file := func(gh *searchingFollowUpGitHub) string {
		t.Helper()
		followUpIssueMemo.reset()
		t.Cleanup(followUpIssueMemo.reset)
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		url, err := engine.PostMergeFollowUpIssue(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		return url
	}
	const created = "https://github.com/gitmoot/gitmoot/issues/new"
	cases := []struct {
		name       string
		gh         *searchingFollowUpGitHub
		want       string
		newest     int
		listings   string
		wantCreate int
	}{
		{name: "a search hit is final", want: issue5.URL, gh: &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{},
			found: []github.Issue{{URL: "https://github.com/gitmoot/gitmoot/issues/6", Body: "finding-uid: job@1/0\nquoted, then prose"}, issue5}}},
		{name: "a complete search miss found among the newest issues is reused", want: issue5.URL, newest: 1,
			gh: &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{}, newest: []github.Issue{issue5}}},
		{name: "a complete search miss absent from the newest issues creates", want: created, newest: 1, wantCreate: 1,
			gh: &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{}, found: []github.Issue{{Body: "x\nfinding-uid: job@1/01"}}}},
		{name: "an incomplete search falls back to the listing", want: issue5.URL, listings: "all",
			gh: &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{issues: []github.Issue{issue5}}, incomplete: true}},
		{name: "a search error falls back to the listing", want: issue5.URL, listings: "all",
			gh: &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{issues: []github.Issue{issue5}}, searchErr: errors.New("HTTP 422")}},
		{name: "a failed newest-page read falls back to the listing", want: issue5.URL, newest: 1, listings: "all",
			gh: &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{issues: []github.Issue{issue5}}, newestErr: errors.New("HTTP 502")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := file(tc.gh); got != tc.want || len(tc.gh.created) != tc.wantCreate {
				t.Fatalf("url = %q created = %d, want %q and %d created", got, len(tc.gh.created), tc.want, tc.wantCreate)
			}
			if len(tc.gh.searches) != 1 || tc.gh.newestReads != tc.newest || strings.Join(tc.gh.states, ",") != tc.listings {
				t.Fatalf("searches = %d newest reads = %d listings = %v, want 1, %d, %q", len(tc.gh.searches), tc.gh.newestReads, tc.gh.states, tc.newest, tc.listings)
			}
		})
	}
}

// The filer remembers the issue number it filed for a uid across engine
// rebuilds, and re-reads that issue before trusting it (#2841).
func TestReviewFollowUpIssueMemoryIsReReadBeforeUse(t *testing.T) {
	ctx := context.Background()
	required := []string{"review-deferred", "agent:gitmoot"}
	request := workflow.FollowUpIssue{Repo: "gitmoot/gitmoot", UID: "job@1/0", Title: "title", Body: "body\n", Labels: required, RequireLabels: true}
	filed := github.Issue{Number: 99, URL: "https://github.com/gitmoot/gitmoot/issues/99", Body: "body\n\nfinding-uid: job@1/0\n", Labels: required}
	setup := func(t *testing.T) (*searchingFollowUpGitHub, func() string) {
		t.Helper()
		followUpIssueMemo.reset()
		t.Cleanup(followUpIssueMemo.reset)
		gh := &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{createdLabels: required}, byNumber: map[int64]github.Issue{99: filed}}
		return gh, func() string { // a fresh engine per filing, as the daemon builds one per tick
			t.Helper()
			var engine workflow.Engine
			wireReviewPostMergeIssues(&engine, gh)
			url, err := engine.PostMergeFollowUpIssue(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			return url
		}
	}

	t.Run("a remembered issue is re-read instead of looked up", func(t *testing.T) {
		gh, file := setup(t)
		file()
		if got := file(); got != filed.URL || len(gh.created) != 1 {
			t.Fatalf("second url = %q created = %d, want %q from the re-read and one issue", got, len(gh.created), filed.URL)
		}
		if len(gh.searches) != 1 || len(gh.states) != 0 || fmt.Sprint(gh.reads) != "[99]" {
			t.Fatalf("searches = %d listings = %v reads = %v, want the first filing's search and one re-read", len(gh.searches), gh.states, gh.reads)
		}
	})

	t.Run("a remembered issue since deleted is looked up again", func(t *testing.T) {
		gh, file := setup(t)
		file()
		delete(gh.byNumber, 99)
		file()
		if len(gh.searches) != 2 || len(gh.created) != 2 {
			t.Fatalf("searches = %d created = %d, want a fresh lookup and a new issue", len(gh.searches), len(gh.created))
		}
	})

	t.Run("a remembered issue since transferred is looked up again, and nothing is labelled", func(t *testing.T) {
		gh, file := setup(t)
		file()
		// GitHub follows the transfer: the read returns the destination issue,
		// marker and all, under another repository and number.
		gh.byNumber[99] = github.Issue{Number: 7, URL: "https://github.com/other/place/issues/7", Body: filed.Body}
		file()
		if len(gh.searches) != 2 || len(gh.added) != 0 {
			t.Fatalf("searches = %d added = %v, want a fresh lookup and no label write", len(gh.searches), gh.added)
		}
	})

	t.Run("a remembered issue whose marker changed is looked up again", func(t *testing.T) {
		gh, file := setup(t)
		file()
		edited := filed
		edited.Body = "rewritten by a maintainer\n"
		gh.byNumber[99] = edited
		file()
		if len(gh.searches) != 2 {
			t.Fatalf("searches = %d, want a fresh lookup", len(gh.searches))
		}
	})

	t.Run("a label removed since is added from the fresh read", func(t *testing.T) {
		gh, file := setup(t)
		file()
		stripped := filed
		stripped.Labels = []string{"review-deferred"}
		gh.byNumber[99] = stripped
		file()
		if fmt.Sprint(gh.added) != "[[agent:gitmoot]]" {
			t.Fatalf("added = %v, want agent:gitmoot restored", gh.added)
		}
	})

	t.Run("a failed re-read fails the filing", func(t *testing.T) {
		followUpIssueMemo.reset()
		t.Cleanup(followUpIssueMemo.reset)
		followUpIssueMemo.put("gitmoot/gitmoot\x00job@1/0", 99)
		gh := &failingReadFollowUpGitHub{searchingFollowUpGitHub: &searchingFollowUpGitHub{followUpGitHub: &followUpGitHub{}}}
		var engine workflow.Engine
		wireReviewPostMergeIssues(&engine, gh)
		if _, err := engine.PostMergeFollowUpIssue(ctx, request); err == nil || len(gh.created) != 0 {
			t.Fatalf("err = %v created = %d, want the re-read error and no new issue", err, len(gh.created))
		}
	})
}

// failingReadFollowUpGitHub fails every re-read with a transient error.
type failingReadFollowUpGitHub struct{ *searchingFollowUpGitHub }

func (failingReadFollowUpGitHub) GetIssue(context.Context, github.Repository, int64) (github.Issue, error) {
	return github.Issue{}, errors.New("gh: HTTP 502: Bad Gateway")
}
