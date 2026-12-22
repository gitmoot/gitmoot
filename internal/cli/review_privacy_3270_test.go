package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
)

const privateValue3270 = "marie.dupont-3270"

// privacyFixture3270 is a home whose owner/repo declares the review settings
// in body, with FILTER replaced by a program made of script.
func privacyFixture3270(t *testing.T, script, body string) (string, func() string, string) {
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
	return home, stored, head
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
			if tc.args == nil && !strings.Contains(saved, reviewMessageFilteredEventKind+": request text passed the repository's message filter: email: 2, lines left out: 1\n") {
				t.Fatalf("the counts were not recorded:\n%s", saved)
			}
			if !strings.Contains(stderr.String(), "message filter: email: 2, lines left out: 1\n") {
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
		{name: "an unreadable value stays refused", body: "private_evidence = \"no\"\nprivate_evidence = \"allowed\"", want: "unsupported value"},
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
