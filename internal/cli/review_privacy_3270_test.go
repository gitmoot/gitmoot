package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/github/githubtest"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const privateValue3270 = "marie.dupont-3270"

// privacyFixture3270 is a home whose owner/repo declares the review settings
// in body, with FILTER replaced by a program made of script.
func privacyFixture3270(t *testing.T, script, body string) (string, func() string, string) {
	home, _, stored, head := privacyStoreFixture3270(t, script, body)
	return home, stored, head
}

func privacyStoreFixture3270(t *testing.T, script, body string) (string, *db.Store, func() string, string) {
	t.Helper()
	home, store, head := agentReviewJSONFixture(t)
	program := filepath.Join(t.TempDir(), "mask")
	if err := os.WriteFile(program, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(config.PathsForHome(home).ConfigFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	// The section is spelled in another casing than the requests below.
	if _, err := file.WriteString("\n[repos.\"Owner/Repo\".review]\n" + strings.ReplaceAll(body, "FILTER", program) + "\n"); err != nil {
		t.Fatal(err)
	}
	// stored returns every job payload and job event the request left.
	stored := func() string {
		jobs, err := store.ListJobs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var all strings.Builder
		for _, job := range jobs {
			all.WriteString(job.Payload + "\n")
			events, err := store.ListJobEvents(context.Background(), job.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				all.WriteString(event.Kind + ": " + event.Message + "\n")
			}
		}
		return all.String()
	}
	return home, store, stored, head
}

// #3270: a review a pull request comment asks for obeys the same settings: its
// text is filtered, and one that cannot be filtered is not queued.
func TestReviewMessageFilterCoversCommentReviews3270(t *testing.T) {
	for _, tc := range []struct{ name, script, saved, posted string }{
		{"filtered", "echo 'email: 1' >&2\nsed 's/" + privateValue3270 + "/[MASKED]/g'\n", "Check [MASKED] please.", "queued `review` run"},
		{"filter fails", "cat\nexit 1\n", "", "did not queue the review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, store, stored, head := privacyStoreFixture3270(t, tc.script, `message_filter = "FILTER"`)
			gh := &cliPollFakeGitHub{
				pulls: []github.PullRequest{{Number: 12, Title: "PR 12", State: "open", HeadRef: "feature/review", BaseRef: "main", HeadSHA: head}},
				comments: map[int64][]github.IssueComment{
					12: {{ID: 77, Author: "alice", Body: "/gitmoot run-reviewer review Check " + privateValue3270 + " please."}},
				},
			}
			poller := defaultRegisteredRepoPoller(store, 1, false, io.Discard, home, config.PathsForHome(home).Home)
			poller.GitHubClient = func(string) github.Client { return gh }
			record := db.Repo{Owner: "owner", Name: "repo", CheckoutPath: t.TempDir(), Enabled: true}
			if result, err := poller.pollRepo(context.Background(), record, time.Now().UTC()); err != nil || result.LastError != "" {
				t.Fatalf("poll: %+v, %v", result, err)
			}
			posted := ""
			for _, comment := range gh.posted {
				posted += comment.body + "\n"
			}
			saved := stored()
			if !strings.Contains(posted, tc.posted) || !strings.Contains(saved, tc.saved) || strings.Contains(saved+posted, privateValue3270) {
				t.Fatalf("posted %q, stored:\n%s\nwant %q posted and only the filtered text stored", posted, saved, tc.posted)
			}
			if queued := saved != ""; queued != (tc.saved != "") || queued != strings.Contains(saved, reviewMessageFilteredEventKind+": ") {
				t.Fatalf("want a queued review with its counts only when the filter worked, stored:\n%s", saved)
			}
		})
	}
}

// #3270: the daemon reads the exact config file, so an unrelated config.toml
// beside the state directory does not turn the filter off, and a file that
// cannot be located refuses the review.
func TestReviewTextFilterReadsTheStoresConfigFile3270(t *testing.T) {
	home, _, _ := privacyFixture3270(t, "sed 's/"+privateValue3270+"/[MASKED]/g'\n", `message_filter = "FILTER"`)
	if err := os.WriteFile(filepath.Join(home, config.ConfigName), []byte("# unrelated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved := config.PathsForHome(home).Home
	poller := defaultRegisteredRepoPoller(nil, 1, false, io.Discard, home, resolved)
	single := newSingleRepoSupervisorDaemon(github.Repository{Owner: "owner", Name: "repo"}, nil, nil, workflow.Engine{}, home, resolved, "", io.Discard, time.Minute, false)
	for name, filter := range map[string]func(context.Context, string, string) (string, []db.JobEvent, error){
		"raw home": single.FilterReviewText, "resolved home": poller.FilterReviewText,
	} {
		if text, events, err := filter(context.Background(), "owner/repo", "ask "+privateValue3270); err != nil || text != "ask [MASKED]" || len(events) != 1 {
			t.Errorf("%s: filtered text = %q, events %v, err %v; want the masked text and its event", name, text, events, err)
		}
	}
	if _, _, err := reviewTextFilter("")(context.Background(), "owner/repo", "ask"); err == nil {
		t.Error("a config file that cannot be located filtered nothing without an error")
	}
}

// privacyPullGitHub3270 answers the pull request a hub request names no branch
// for.
type privacyPullGitHub3270 struct {
	githubtest.NoopClient
	head string
}

func (f privacyPullGitHub3270) GetPullRequest(_ context.Context, _ github.Repository, number int64) (github.PullRequest, error) {
	return github.PullRequest{Number: number, State: "open", HeadRef: "feature/review", BaseRef: "main", HeadSHA: f.head}, nil
}

// #3270: on a hub client the text leaves the machine, so the client's own
// settings apply before the hub gets it.
func TestReviewMessageFilterRunsBeforeTheHubGetsTheText3270(t *testing.T) {
	for _, tc := range []struct{ name, script, repo, saved, stderr string }{
		{"filtered", "sed 's/" + privateValue3270 + "/[MASKED]/g'\n", "owner/repo", "About [MASKED]", "message filter"},
		{"filter fails", "cat\nexit 1\n", "owner/repo", "", "message filter"},
		{"no repository", "cat\n", "", "", "--repo: repo must be owner/repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubHome, stored, head := privacyFixture3270(t, "", "")
			// The fixture restores the factory it replaced.
			newAgentDispatchGitHubClient = func(string) github.Client { return privacyPullGitHub3270{head: head} }
			clientHome, _ := clientTestHome(t, hubHome, "laptop", "joltra", "")
			program := filepath.Join(t.TempDir(), "mask")
			if err := os.WriteFile(program, []byte("#!/bin/sh\n"+tc.script), 0o700); err != nil {
				t.Fatal(err)
			}
			configFile := config.PathsForHome(clientHome).ConfigFile
			client, err := os.ReadFile(configFile)
			if err != nil {
				t.Fatal(err)
			}
			client = append(client, "\n[repos.\"owner/repo\".review]\nmessage_filter = \""+program+"\"\n"...)
			if err := os.WriteFile(configFile, client, 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := runReviewRequest([]string{"--repo", tc.repo, "--pr", "12", "--head", head,
				"--reviewer", "run-reviewer", "--message", "About " + privateValue3270, "--home", clientHome}, &stdout, &stderr)
			saved := stored()
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Fatalf("stderr %q, want %q", stderr.String(), tc.stderr)
			}
			if (code == 0) != (tc.saved != "") || (saved == "") != (tc.saved == "") || !strings.Contains(saved, tc.saved) {
				t.Fatalf("exit %d, stderr %q, hub stored:\n%s\nwant %q", code, stderr.String(), saved, tc.saved)
			}
			if strings.Contains(saved+stderr.String(), privateValue3270) {
				t.Fatalf("the private value reached the hub or stderr:\n%s%s", saved, stderr.String())
			}
		})
	}
}

// #3270: with a message_filter, the reviewer's instructions carry the filter's
// output on both the routed and the direct path, and nothing stores or prints
// the original value, not even when the filter echoes it on stderr.
func TestReviewMessageFilterReplacesTheRequestText3270(t *testing.T) {
	const script = "echo \"found " + privateValue3270 + "\" >&2\necho 'lines left out: 1' >&2\necho 'email: 2' >&2\nsed 's/" + privateValue3270 + "/[MASKED]/g'\n"
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"routed", nil},
		{"direct", []string{"--foreground"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, stored, head := privacyFixture3270(t, script, `message_filter = "FILTER"`)
			var stdout, stderr bytes.Buffer
			args := append([]string{"run-reviewer", "Check the case of " + privateValue3270 + " please.",
				"--repo", "owner/repo", "--pr", "12", "--head-sha", head, "--branch", "feature/review",
				"--org-role", "joltra", "--home", home}, tc.args...)
			if code := runAgentReview(args, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d, stderr %q", code, stderr.String())
			}
			saved := stored()
			if !strings.Contains(saved, "Check the case of [MASKED] please.") {
				t.Fatalf("the review does not carry the filtered message:\n%s", saved)
			}
			if strings.Contains(saved+stdout.String()+stderr.String(), privateValue3270) {
				t.Fatalf("the private value was stored or printed:\n%s%s%s", saved, stdout.String(), stderr.String())
			}
			const counts = "the request text passed owner/repo's message filter: email: 2, lines left out: 1\n"
			if !strings.Contains(saved, reviewMessageFilteredEventKind+": "+counts) {
				t.Fatalf("the counts were not recorded:\n%s", saved)
			}
			if !strings.Contains(stderr.String(), counts) {
				t.Fatalf("stderr = %q, want the counts told to the requester", stderr.String())
			}
		})
	}
}

// #3270: every way the privacy settings can fail refuses the request, queues
// nothing, and never quotes the text or the filter's output.
func TestReviewPrivacyRefusals3270(t *testing.T) {
	previous := reviewMessageFilterTimeout
	reviewMessageFilterTimeout = 500 * time.Millisecond
	t.Cleanup(func() { reviewMessageFilterTimeout = previous })
	for _, tc := range []struct {
		name, script, body, want string
		args                     []string
	}{
		{name: "filter fails after printing", script: "cat; cat >&2; echo " + privateValue3270 + " >&2; exit 3\n", body: `message_filter = "FILTER"`, want: "exit status 3"},
		{name: "filter hangs", script: "cat\nexec tail -f /dev/null\n", body: `message_filter = "FILTER"`, want: "did not finish"},
		{name: "filter returns nothing", script: "cat >/dev/null\n", body: `message_filter = "FILTER"`, want: "returned no text"},
		{name: "filter returns bytes that are not text", script: "printf '\\377\\376'\n", body: `message_filter = "FILTER"`, want: "not UTF-8"},
		{name: "filter is missing", body: `message_filter = "FILTER-absent"`, want: "no such file"},
		{name: "filter path is relative", body: `message_filter = "mask"`, want: "not an absolute path"},
		{name: "a setting without its equals sign", body: `message_filter "FILTER"`, want: "not valid TOML"},
		{name: "a private evidence manifest", body: `private_evidence = "refuse"`, want: "does not allow private evidence files", args: []string{"--evidence-manifest", "/absent/manifest.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, stored, head := privacyFixture3270(t, tc.script, tc.body)
			var stdout, stderr bytes.Buffer
			args := append([]string{"--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review",
				"--role", "joltra", "--reviewer", "run-reviewer", "--message", "About " + privateValue3270, "--home", home}, tc.args...)
			if code := runReviewRequest(args, &stdout, &stderr); code == 0 {
				t.Fatalf("the request was accepted; stdout %q", stdout.String())
			}
			if !strings.Contains(stderr.String(), tc.want) || strings.Contains(stderr.String(), privateValue3270) {
				t.Fatalf("stderr = %q, want %q and never the private value", stderr.String(), tc.want)
			}
			if saved := stored(); saved != "" {
				t.Fatalf("a refused request left a job:\n%s", saved)
			}
		})
	}
}

// #3270: a request without text needs no filter run, and a repository that
// declares nothing sends its text unchanged.
func TestReviewPrivacyLeavesOtherRequestsAlone3270(t *testing.T) {
	for _, tc := range []struct{ name, body, message string }{
		{"no message", `message_filter = "FILTER-absent"`, ""},
		{"nothing declared", "", "About " + privateValue3270},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, stored, head := privacyFixture3270(t, "", tc.body)
			var stdout, stderr bytes.Buffer
			args := []string{"--repo", "owner/repo", "--pr", "12", "--head", head, "--branch", "feature/review",
				"--role", "joltra", "--reviewer", "run-reviewer", "--home", home}
			if tc.message != "" {
				args = append(args, "--message", tc.message)
			}
			if code := runReviewRequest(args, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d, stderr %q", code, stderr.String())
			}
			saved := stored()
			if !strings.Contains(saved, tc.message) || strings.Contains(saved, reviewMessageFilteredEventKind) {
				t.Fatalf("want the message unchanged and no filter event:\n%s", saved)
			}
		})
	}
}
