package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// seedStopRoundDeferral records an open P1 at an earlier head and a review at
// deferredAt, under task and branch, whose stop round defers a finding
// continuing it into a filed issue. It returns the P1's uid.
func seedStopRoundDeferral(t *testing.T, store *db.Store, earlier, deferredAt, task, branch string) string {
	t.Helper()
	uid, err := store.RecordReviewFindingObservation(context.Background(), db.ReviewFindingObservation{
		Repo: "owner/repo", PullRequest: 7, HeadSHA: earlier,
		ObserverJob: "review-1", SourceJob: "review-1", State: db.FindingOpen, Severity: "P1",
		Title: "a real defect", Detail: "with a concern", EvidenceKind: db.EvidenceQuoted,
	})
	if err != nil {
		t.Fatalf("RecordReviewFindingObservation: %v", err)
	}
	seedStopRoundFiler(t, store, "review-stop", "auditor", uid, deferredAt, task, branch)
	return uid
}

// seedStopRoundFiler records a review at deferredAt, under task and branch,
// whose stop round defers a finding continuing uid into a filed issue.
func seedStopRoundFiler(t *testing.T, store *db.Store, id, agent, uid, deferredAt, task, branch string) {
	t.Helper()
	seedDaemonMergeGateJob(t, store, db.Job{
		ID: id, Agent: agent, Type: "review", State: string(workflow.JobSucceeded),
	}, workflow.JobPayload{
		Repo: "owner/repo", PullRequest: 7, HeadSHA: deferredAt, TaskID: task, Branch: branch, Result: &workflow.AgentResult{
			Decision: "approved", Summary: "stop round", Evidence: "static_only",
			Findings: []json.RawMessage{json.RawMessage(`{"severity":"P2","title":"a real defect","detail":"still there","continues_uid":"` + uid + `","regression_vs_base":false}`)},
			RoundCap: &workflow.ReviewRoundCap{Round: 6, Cap: 4, Stop: 6, Deferred: []int{0}, Issues: []string{"https://github.com/owner/repo/issues/9"}},
		},
	})
}

func findingsAtHeadReport(t *testing.T, home, head string) findingsObligationsReport {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := runFindings([]string{"--home", home, "--repo", "owner/repo", "--pr", "7", "--at-head", head, "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("findings --at-head %s exited %d: %s", head, code, stderr.String())
	}
	var out findingsObligationsReport
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode report: %v\nraw: %s", err, stdout.String())
	}
	return out
}

// #2843: a prior finding that a stop round at head H deferred into a filed
// issue holds nothing at H. The ledger never records a deferral, so its last
// row still reads open; the merge gate drops it through its own verdict
// selection (#2814), and `findings --at-head` must show that, at H only. A
// filing review that records no task or branch correlates in every context
// the gate can evaluate, so this discharge is the gate's whatever its context.
func TestFindingsAtHeadMarksAStopRoundDischargeAsTheGateDoes(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	earlier := strings.Repeat("a", 40)
	deferredAt := strings.Repeat("b", 40)
	elsewhere := strings.Repeat("c", 40)

	store := openCLIJobStore(t, home)
	uid := seedStopRoundDeferral(t, store, earlier, deferredAt, "", "")
	// A review of another repository whose result does not decode cannot
	// affect this pull request, so it must not veto the answer.
	if err := store.CreateJob(ctx, db.Job{
		ID: "review-elsewhere", Agent: "auditor", Type: "review", State: string(workflow.JobSucceeded),
		Payload: `{"repo":"other/repo","pull_request":3,"head_sha":"` + deferredAt + `","result":"not an object"}`,
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// Git accepts either case of a SHA; the answer must not depend on it.
	for _, head := range []string{deferredAt, strings.ToUpper(deferredAt)} {
		at := findingsAtHeadReport(t, home, head)
		if len(at.Obligations) != 1 || at.Obligations[0].FindingUID != uid || !at.Obligations[0].Discharged ||
			strings.Contains(strings.Join(at.Degradations, "\n"), "review verdicts") {
			t.Fatalf("findings --at-head %s = %+v, want %s listed, marked discharged, undegraded", head, at, uid)
		}
	}
	if other := findingsAtHeadReport(t, home, elsewhere); len(other.Obligations) != 1 || other.Obligations[0].Discharged {
		t.Fatalf("obligations at another head = %+v, want %s still blocking: a deferral discharges only its own head", other.Obligations, uid)
	}

	// `review request --supersede` never uses a discharge to refuse: the
	// gate's context is not known there, and refusing a needed re-review is
	// the unsafe side.
	for _, head := range []string{deferredAt, elsewhere} {
		if obligations, err := ledgerObligationsAtHead(ctx, store, home, "owner/repo", 7, head); err != nil || len(obligations) != 1 {
			t.Fatalf("supersede obligations at %s = %+v, %v; want the open finding", head, obligations, err)
		}
	}
}

// The gate correlates reviews by the task and branch of the request it
// evaluates, which can be a registered task no review row records. A filing
// that records a task and branch is excluded in such a context, so its
// discharge is not the gate's answer and the finding stays listed as blocking.
func TestFindingsAtHeadKeepsADischargeThatDependsOnTheGateContextBlocking(t *testing.T) {
	home := t.TempDir()
	earlier := strings.Repeat("a", 40)
	deferredAt := strings.Repeat("b", 40)

	store := openCLIJobStore(t, home)
	uid := seedStopRoundDeferral(t, store, earlier, deferredAt, "task-side", "side-branch")

	at := findingsAtHeadReport(t, home, deferredAt)
	if len(at.Obligations) != 1 || at.Obligations[0].FindingUID != uid || at.Obligations[0].Discharged ||
		!strings.Contains(at.Obligations[0].Reason, "the gate may still hold it") {
		t.Fatalf("obligations = %+v, want %s blocking and its reason naming the context-dependent discharge", at.Obligations, uid)
	}
}

// A stored task id that spells the reader's stand-in for "a task no review
// records" must not make that stand-in a recorded one: with filings under an
// empty task and under that spelling, a registered task with another id and
// branch still excludes both.
func TestFindingsAtHeadStandInContextCannotCollideWithAStoredTask(t *testing.T) {
	home := t.TempDir()
	earlier := strings.Repeat("a", 40)
	deferredAt := strings.Repeat("b", 40)

	store := openCLIJobStore(t, home)
	uid := seedStopRoundDeferral(t, store, earlier, deferredAt, "", "side-branch")
	seedStopRoundFiler(t, store, "review-stop-2", "inspector", uid, deferredAt, "\x00unrecorded", "side-branch")

	at := findingsAtHeadReport(t, home, deferredAt)
	if len(at.Obligations) != 1 || at.Obligations[0].Discharged {
		t.Fatalf("obligations = %+v, want %s still blocking", at.Obligations, uid)
	}
}

// The ledger resolves --at-head through git, so an abbreviation, a branch, a
// tag name or a tag object id names the same commit as its full SHA, and the
// discharge must follow: the spelling is resolved as given (a branch name is
// case-sensitive) and peeled in the registered checkout, and the report names
// the commit both halves answered about.
func TestFindingsAtHeadResolvesTheHeadBeforeReadingDischarges(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	checkout := t.TempDir()
	runGit(t, checkout, "init", "-q")
	seedGitHead(t, checkout)
	earlier := strings.TrimSpace(runGitOutput(t, checkout, "rev-parse", "HEAD"))
	runGit(t, checkout, "-c", "user.name=Gitmoot Test", "-c", "user.email=gitmoot@example.invalid", "commit", "--allow-empty", "-q", "-m", "deferral head")
	deferredAt := strings.TrimSpace(runGitOutput(t, checkout, "rev-parse", "HEAD"))
	runGit(t, checkout, "branch", "Deferral", deferredAt)
	runGit(t, checkout, "branch", "deferral", earlier)
	runGit(t, checkout, "-c", "user.name=Gitmoot Test", "-c", "user.email=gitmoot@example.invalid", "tag", "-a", "-m", "annotated", "v1", deferredAt)
	tagObject := strings.TrimSpace(runGitOutput(t, checkout, "rev-parse", "v1"))
	if tagObject == deferredAt {
		t.Fatalf("tag object %s is the commit itself; the fixture needs an annotated tag", tagObject)
	}

	store := openCLIJobStore(t, home)
	if err := store.UpsertRepo(ctx, db.Repo{Owner: "owner", Name: "repo", CheckoutPath: checkout}); err != nil {
		t.Fatal(err)
	}
	uid := seedStopRoundDeferral(t, store, earlier, deferredAt, "", "")

	for _, head := range []string{deferredAt, strings.ToUpper(deferredAt), deferredAt[:12], "Deferral", "v1", tagObject} {
		at := findingsAtHeadReport(t, home, head)
		if at.Head != deferredAt || len(at.Obligations) != 1 || at.Obligations[0].FindingUID != uid || !at.Obligations[0].Discharged {
			t.Fatalf("findings --at-head %s = %+v, want head %s and %s marked discharged", head, at, deferredAt, uid)
		}
	}
	if at := findingsAtHeadReport(t, home, "deferral"); len(at.Obligations) == 1 && at.Obligations[0].Discharged {
		t.Fatalf("findings --at-head deferral = %+v, want no discharge: that branch names the earlier commit", at)
	}
}

// A cold checkout that lacks the requested commit fetches the pull request's
// head first, as the ledger does, so the first query answers like the second.
func TestFindingsAtHeadFetchesThePullRequestHeadForAColdCheckout(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	origin := t.TempDir()
	runGit(t, origin, "init", "-q")
	seedGitHead(t, origin)
	earlier := strings.TrimSpace(runGitOutput(t, origin, "rev-parse", "HEAD"))
	checkout := t.TempDir()
	runGit(t, checkout, "clone", "-q", origin, ".")
	runGit(t, origin, "-c", "user.name=Gitmoot Test", "-c", "user.email=gitmoot@example.invalid", "commit", "--allow-empty", "-q", "-m", "pull request head")
	deferredAt := strings.TrimSpace(runGitOutput(t, origin, "rev-parse", "HEAD"))
	runGit(t, origin, "update-ref", "refs/pull/7/head", deferredAt)
	runGit(t, origin, "reset", "-q", "--hard", earlier)

	store := openCLIJobStore(t, home)
	if err := store.UpsertRepo(ctx, db.Repo{Owner: "owner", Name: "repo", CheckoutPath: checkout}); err != nil {
		t.Fatal(err)
	}
	uid := seedStopRoundDeferral(t, store, earlier, deferredAt, "", "")

	at := findingsAtHeadReport(t, home, deferredAt[:12])
	if at.Head != deferredAt || len(at.Obligations) != 1 || at.Obligations[0].FindingUID != uid || !at.Obligations[0].Discharged {
		t.Fatalf("first findings --at-head on a cold checkout = %+v, want head %s and %s marked discharged", at, deferredAt, uid)
	}
}

// A full SHA the registered checkout cannot recover, such as a commit a
// force-push dropped, still names exactly one commit. Its recorded discharge is
// read at that SHA as written rather than lost to the failed resolution.
func TestFindingsAtHeadKeepsAnUnrecoverableFullSHA(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	origin := t.TempDir()
	runGit(t, origin, "init", "-q")
	seedGitHead(t, origin)
	earlier := strings.TrimSpace(runGitOutput(t, origin, "rev-parse", "HEAD"))
	checkout := t.TempDir()
	runGit(t, checkout, "clone", "-q", origin, ".")
	// The reviewed head exists nowhere: neither the checkout nor any ref
	// origin can serve for the pull request.
	deferredAt := "0123456789abcdef0123456789abcdef01234567"

	store := openCLIJobStore(t, home)
	if err := store.UpsertRepo(ctx, db.Repo{Owner: "owner", Name: "repo", CheckoutPath: checkout}); err != nil {
		t.Fatal(err)
	}
	uid := seedStopRoundDeferral(t, store, earlier, deferredAt, "", "")

	at := findingsAtHeadReport(t, home, strings.ToUpper(deferredAt))
	if at.Head != deferredAt || len(at.Obligations) != 1 || at.Obligations[0].FindingUID != uid || !at.Obligations[0].Discharged {
		t.Fatalf("findings --at-head at an unrecoverable full SHA = %+v, want head %s and %s marked discharged", at, deferredAt, uid)
	}
}

// #2848: the unrecoverable-SHA fallback is for ids the checkout does not have.
// A full id the checkout knows as a tree is diagnosed as a non-commit, the
// same as HEAD^{tree} which names that object, instead of being pinned.
func TestFindingsAtHeadRefusesAKnownTreeID(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	checkout := t.TempDir()
	runGit(t, checkout, "init", "-q")
	seedGitHead(t, checkout)
	head := strings.TrimSpace(runGitOutput(t, checkout, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(runGitOutput(t, checkout, "rev-parse", "HEAD^{tree}"))
	store := openCLIJobStore(t, home)
	if err := store.UpsertRepo(ctx, db.Repo{Owner: "owner", Name: "repo", CheckoutPath: checkout}); err != nil {
		t.Fatal(err)
	}
	seedStopRoundDeferral(t, store, head, head, "", "")

	for spelling, want := range map[string]string{tree: "names a tree in the registered checkout, not a commit", "HEAD^{tree}": "does not name a commit"} {
		at := findingsAtHeadReport(t, home, spelling)
		if !strings.Contains(strings.Join(at.Degradations, "\n"), want) {
			t.Fatalf("findings --at-head %s degradations %q, want %q: the tree must be refused as a non-commit", spelling, at.Degradations, want)
		}
	}
}
