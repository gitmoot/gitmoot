package boardevidence

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/github"
)

// The invented history: train ships pull request 1, which brought in 3, and 2.
//
//	root - base - via - head1 - step - train      (step merges head1, train head2)
//	           \- ahead - landedLate              (landedLate merges train)
var (
	trainTestRoot       = trainTestRev(0x10)
	trainTestBaseRev    = trainTestRev(0x11)
	trainTestVia        = trainTestRev(0x21)
	trainTestHead1      = trainTestRev(0x22)
	trainTestHead2      = trainTestRev(0x23)
	trainTestGone       = trainTestRev(0x24)
	trainTestOld        = trainTestRev(0x30)
	trainTestStep       = trainTestRev(0x31)
	trainTestTrain      = trainTestRev(0x32)
	trainTestOther      = trainTestRev(0x33)
	trainTestAhead      = trainTestRev(0x41)
	trainTestLandedLate = trainTestRev(0x42)
	trainTestAfter      = trainTestRev(0x43)

	trainTestHeads  = map[int]string{1: trainTestHead1, 2: trainTestHead2, 3: trainTestVia}
	trainTestTarget = Target{Project: "demo/repo", Attempt: "r1", Revision: trainTestTrain, Epoch: 1}
)

func trainTestRev(n int) string { return fmt.Sprintf("%040x", n) }

func trainTestAt(minute int) time.Time { return time.Date(2030, 1, 2, 3, minute, 0, 0, time.UTC) }

func trainTestRun(run, attempt int64, head, conclusion string) TrainRun {
	return TrainRun{Producer: "github-actions", Repo: "demo/repo", Run: run, Attempt: attempt,
		Workflow: ".github/workflows/ci.yml", Event: "push", Head: head, Status: "completed", Conclusion: conclusion,
		CompletedAt: trainTestAt(10 + int(attempt)), Checks: []TrainCheck{
			{Name: "build", AppID: 15368, Head: head, Conclusion: "success"},
			{Name: "test", AppID: 15368, Head: head, Conclusion: conclusion}}}
}

func trainTestMain(seq int64, tip string) TrainMain {
	return TrainMain{Producer: "git-reader", ID: fmt.Sprintf("main-%d", seq), Seq: seq, Repo: "demo/repo",
		Ref: "refs/heads/main", Tip: tip, At: trainTestAt(20 + int(seq))}
}

func trainTestSnapshot(seq int64, train string, members ...TrainMember) TrainSnapshot {
	return TrainSnapshot{Producer: "roster-run", ID: fmt.Sprintf("roster-%d", seq), Schema: 1, Repo: "demo/repo",
		Release: "r1", Seq: seq, Base: trainTestBaseRev, Train: train, Members: members, State: "open",
		Run: 111, Attempt: 1, At: trainTestAt(int(seq))}
}

func trainTestCommit(id string, parents ...string) TrainCommit {
	return TrainCommit{Producer: "git-reader", Commit: id, Parents: parents,
		Workflows: map[string]string{".github/workflows/ci.yml": trainTestRev(0x99)}}
}

// trainTestHistory is a train that replaced an older one and passed at once.
func trainTestHistory() TrainHistory {
	old := trainTestSnapshot(1, trainTestOld, TrainMember{PR: 2, Head: trainTestHead2}, TrainMember{PR: 4, Head: trainTestGone})
	old.Run = 110
	train := trainTestSnapshot(2, trainTestTrain, TrainMember{PR: 1, Head: trainTestHead1},
		TrainMember{PR: 2, Head: trainTestHead2}, TrainMember{PR: 3, Head: trainTestVia, Via: 1})
	train.Replaces = []string{trainTestOld}
	train.Withdrawn = []TrainWithdrawal{{PR: 4, Head: trainTestGone, At: trainTestAt(2)}}
	return TrainHistory{
		Source: TrainSource{Delivery: "delivery", Roster: "roster-run", CI: "github-actions", Git: "git-reader",
			MainRef: "refs/heads/main", Workflow: ".github/workflows/ci.yml", Event: "push", AppID: 15368,
			Required: []string{"build", "test"}},
		Bindings:  []TrainBinding{{Producer: "delivery", ID: "binding-1", Seq: 1, Target: trainTestTarget, Release: "r1", Train: trainTestTrain}},
		Snapshots: []TrainSnapshot{old, train},
		Runs:      []TrainRun{trainTestRun(111, 1, trainTestTrain, "success")},
		Main:      []TrainMain{trainTestMain(1, trainTestRoot), trainTestMain(2, trainTestBaseRev)},
		Bases:     []TrainBase{{Producer: "git-reader", Repo: "demo/repo", Train: trainTestTrain, Main: 2}},
		Commits: []TrainCommit{
			trainTestCommit(trainTestRoot),
			trainTestCommit(trainTestBaseRev, trainTestRoot),
			trainTestCommit(trainTestVia, trainTestBaseRev),
			trainTestCommit(trainTestHead1, trainTestVia),
			trainTestCommit(trainTestHead2, trainTestBaseRev),
			trainTestCommit(trainTestStep, trainTestBaseRev, trainTestHead1),
			trainTestCommit(trainTestTrain, trainTestStep, trainTestHead2),
			trainTestCommit(trainTestAhead, trainTestBaseRev),
			trainTestCommit(trainTestLandedLate, trainTestAhead, trainTestTrain),
			trainTestCommit(trainTestAfter, trainTestTrain),
		},
	}
}

// trainTestShuffled is the same history read twice and in reverse.
func trainTestShuffled(h TrainHistory) TrainHistory {
	h.Bindings = trainTestTwice(h.Bindings)
	h.Snapshots = trainTestTwice(h.Snapshots)
	h.Runs = trainTestTwice(h.Runs)
	h.Main = trainTestTwice(h.Main)
	h.Bases = trainTestTwice(h.Bases)
	h.Commits = trainTestTwice(h.Commits)
	return h
}

func trainTestTwice[T any](records []T) []T {
	twice := slices.Concat(records, records)
	slices.Reverse(twice)
	return twice
}

type trainTestCase struct {
	name string
	edit func(h *TrainHistory)
	// facts are "outcome source-id now|old"; prs are the members, nil if unknown.
	facts []string
	prs   []int
}

func runTrainTestCases(t *testing.T, cases []trainTestCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := trainTestHistory()
			tc.edit(&h)
			facts, members := TrainFacts(trainTestTarget, h)

			var lines []string
			for _, f := range facts {
				when := "now"
				if f.Historical {
					when = "old"
				}
				lines = append(lines, f.Outcome+" "+f.SourceID+" "+when)
			}
			if !slices.Equal(lines, tc.facts) {
				t.Errorf("facts = %q, want %q", lines, tc.facts)
			}
			var want map[int]string
			for _, pr := range tc.prs {
				if want == nil {
					want = map[int]string{}
				}
				want[pr] = trainTestHeads[pr]
			}
			if !reflect.DeepEqual(members, want) {
				t.Errorf("members = %v, want %v", members, want)
			}

			againFacts, againMembers := TrainFacts(trainTestTarget, trainTestShuffled(h))
			if !reflect.DeepEqual(againFacts, facts) || !reflect.DeepEqual(againMembers, members) {
				t.Errorf("read twice in reverse: %v %v, want %v %v", againFacts, againMembers, facts, members)
			}
		})
	}
}

func TestBoardEvidencePermutationAndRetries(t *testing.T) {
	rng := rand.New(rand.NewPCG(3469, 7))
	for n := range 300 {
		h := trainTestHistory()
		h.Runs = nil
		count := rng.IntN(10) + 1
		last := ""
		for i := 1; i <= count; i++ {
			last = []string{"success", "failure", "cancelled"}[rng.IntN(3)]
			run := trainTestRun(111, int64(i), trainTestTrain, last)
			h.Runs = append(h.Runs, run, run)
		}
		rng.Shuffle(len(h.Runs), func(i, j int) { h.Runs[i], h.Runs[j] = h.Runs[j], h.Runs[i] })
		facts, members := TrainFacts(trainTestTarget, h)
		current := 0
		var prev int64
		for _, f := range facts {
			if prev >= f.SourceVersion {
				t.Fatalf("case %d: duplicate or unsorted occurrence: %v", n, facts)
			}
			prev = f.SourceVersion
			if !f.Historical {
				current++
				if f.SourceVersion != int64(count) || (f.Outcome == "check_passed") != (last == "success") {
					t.Fatalf("case %d: stale or wrong result: %v", n, f)
				}
			}
		}
		if current > 1 || (current == 0) != (last == "cancelled") || (len(members) > 0) != (last == "success") {
			t.Fatalf("case %d: last %s, got %v and %v", n, last, facts, members)
		}
	}
}

func TestBoardTrainFactsNameTheirEvents(t *testing.T) {
	h := trainTestHistory()
	h.Runs = []TrainRun{trainTestRun(111, 1, trainTestTrain, "failure"), trainTestRun(111, 2, trainTestTrain, "success")}
	h.Main = append(h.Main, trainTestMain(3, trainTestTrain))

	facts, _ := TrainFacts(trainTestTarget, h)
	checks, landing := "train:"+trainTestTrain+":checks", "train:"+trainTestTrain+":main"
	want := []Fact{
		{SourceKind: "check", SourceID: "actions/runs/111/attempts/1", SourceVersion: 1, Subject: checks,
			Outcome: "check_failed", OccurredAt: trainTestAt(11), Historical: true},
		{SourceKind: "check", SourceID: "actions/runs/111/attempts/2", SourceVersion: 2, Subject: checks,
			Outcome: "check_passed", OccurredAt: trainTestAt(12)},
		{SourceKind: "merge", SourceID: "main-3", SourceVersion: 3, Subject: landing,
			Outcome: "merged", OccurredAt: trainTestAt(23)},
	}
	if !reflect.DeepEqual(facts, want) {
		t.Fatalf("facts = %+v\nwant %+v", facts, want)
	}
}

func TestBoardTrainChecksAndLanding(t *testing.T) {
	const passed, passedOld = "check_passed actions/runs/111/attempts/1 now", "check_passed actions/runs/111/attempts/1 old"
	all := []int{1, 2, 3}
	retry := func(first, second string) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Runs = []TrainRun{trainTestRun(111, 1, trainTestTrain, first), trainTestRun(111, 2, trainTestTrain, second)}
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"passed", func(h *TrainHistory) {}, []string{passed}, all},
		{"failed, retry running", func(h *TrainHistory) {
			retry("failure", "")(h)
			h.Runs[1].Status = "in_progress"
		}, []string{"check_failed actions/runs/111/attempts/1 old"}, all},
		{"failed, retry passed", retry("failure", "success"),
			[]string{"check_failed actions/runs/111/attempts/1 old", "check_passed actions/runs/111/attempts/2 now"}, all},
		{"passed, retry failed", retry("success", "failure"),
			[]string{passedOld, "check_failed actions/runs/111/attempts/2 now"}, nil},
		{"passed, retry cancelled", retry("success", "cancelled"), []string{passedOld}, nil},
		{"passed, retry only named by the roster", func(h *TrainHistory) { h.Snapshots[1].Attempt = 2 }, []string{passedOld}, nil},
		{"late pass of the replaced train", func(h *TrainHistory) {
			h.Runs[0].Status = "queued"
			h.Runs = append(h.Runs, trainTestRun(110, 1, trainTestOld, "success"))
		}, nil, all},
		{"a part was skipped", func(h *TrainHistory) {
			h.Runs[0].Checks = append(h.Runs[0].Checks, TrainCheck{Name: "race", AppID: 15368, Head: trainTestTrain, Conclusion: "skipped"})
		}, nil, nil},
		{"required check from another app", func(h *TrainHistory) { h.Runs[0].Checks[1].AppID = 99 }, nil, nil},
		{"check of another head", func(h *TrainHistory) { h.Runs[0].Checks[1].Head = trainTestOld }, nil, nil},
		{"train changed the workflow", func(h *TrainHistory) {
			i := slices.IndexFunc(h.Commits, func(c TrainCommit) bool { return c.Commit == trainTestTrain })
			h.Commits[i].Workflows = map[string]string{".github/workflows/ci.yml": trainTestRev(0x98)}
		}, nil, nil},
		{"run of another event", func(h *TrainHistory) { h.Runs[0].Event = "pull_request" }, nil, nil},
		{"run of another workflow", func(h *TrainHistory) { h.Runs[0].Workflow = ".github/workflows/docs.yml" }, nil, nil},
		{"run from another producer", func(h *TrainHistory) { h.Runs[0].Producer = "some-seat" }, nil, nil},
		{"run of another project", func(h *TrainHistory) { h.Runs[0].Repo = "demo/other" }, nil, nil},
		{"no CI producer configured", func(h *TrainHistory) { h.Source.CI, h.Runs[0].Producer = "", "" }, nil, nil},
		{"two results for one attempt", func(h *TrainHistory) {
			h.Runs = append(h.Runs, trainTestRun(111, 1, trainTestTrain, "failure"))
		}, nil, nil},
		{"base was not recorded", func(h *TrainHistory) { h.Bases = nil }, nil, nil},
		{"roster names one of two runs", func(h *TrainHistory) {
			h.Runs = append(h.Runs, trainTestRun(222, 1, trainTestTrain, "failure"))
		}, []string{passed, "check_failed actions/runs/222/attempts/1 old"}, all},
		{"nothing names one of two runs", func(h *TrainHistory) {
			h.Snapshots = nil
			h.Runs = append(h.Runs, trainTestRun(222, 1, trainTestTrain, "success"))
		}, []string{passedOld, "check_passed actions/runs/222/attempts/1 old"}, nil},
		{"main moved on", func(h *TrainHistory) {
			h.Main = append(h.Main, trainTestMain(3, trainTestAhead))
		}, []string{passedOld}, nil},
		{"landed, then main moved on", func(h *TrainHistory) {
			h.Main = append(h.Main, trainTestMain(3, trainTestTrain), trainTestMain(4, trainTestAfter))
		}, []string{passed, "merged main-3 now"}, all},
		{"landed on a main it was not tested with", func(h *TrainHistory) {
			h.Main = append(h.Main, trainTestMain(3, trainTestAhead), trainTestMain(4, trainTestLandedLate))
		}, []string{passedOld, "merged main-4 now"}, nil},
		{"landing undone", func(h *TrainHistory) {
			h.Main = append(h.Main, trainTestMain(3, trainTestTrain), trainTestMain(4, trainTestAhead))
		}, []string{passedOld, "merged main-3 old"}, nil},
		{"landing hidden by a gap", func(h *TrainHistory) {
			h.Main = append(h.Main, trainTestMain(4, trainTestAfter))
		}, []string{passedOld}, nil},
		{"two tips for one main update", func(h *TrainHistory) {
			h.Main = append(h.Main, trainTestMain(3, trainTestTrain), trainTestMain(3, trainTestAhead))
		}, []string{passedOld}, nil},
	})
}

func TestBoardTrainLandingAcrossMainGap(t *testing.T) {
	const passed, passedOld = "check_passed actions/runs/111/attempts/1 now", "check_passed actions/runs/111/attempts/1 old"
	updates := func(updates ...TrainMain) func(*TrainHistory) {
		return func(h *TrainHistory) { h.Main = append(h.Main, updates...) }
	}
	landed := trainTestMain(3, trainTestTrain)
	runTrainTestCases(t, []trainTestCase{
		{"update missing after the landing", updates(landed, trainTestMain(5, trainTestLandedLate)),
			[]string{passedOld, "merged main-3 old"}, nil},
		{"contradiction after the landing", updates(landed, trainTestMain(4, trainTestTrain), trainTestMain(4, trainTestAhead),
			trainTestMain(5, trainTestLandedLate)), []string{passedOld, "merged main-3 old"}, nil},
		{"missing update was a removal", updates(landed, trainTestMain(4, trainTestAhead), trainTestMain(5, trainTestLandedLate)),
			[]string{passedOld, "merged main-3 old", "merged main-5 now"}, nil},
		{"landed again after the gap", updates(landed, trainTestMain(5, trainTestAhead), trainTestMain(6, trainTestLandedLate)),
			[]string{passedOld, "merged main-3 old", "merged main-6 now"}, nil},
		// The tip alone proves that main has nothing the train was not tested with.
		{"main is the train itself after the gap", updates(landed, trainTestMain(5, trainTestTrain)),
			[]string{passed, "merged main-3 old"}, []int{1, 2, 3}},
	})
}

// trainTestDrop leaves out the records of one commit.
func trainTestDrop(h *TrainHistory, id string) {
	h.Commits = slices.DeleteFunc(h.Commits, func(c TrainCommit) bool { return c.Commit == id })
}

func TestBoardTrainLandingNeedsProvenExclusion(t *testing.T) {
	const passed, passedOld = "check_passed actions/runs/111/attempts/1 now", "check_passed actions/runs/111/attempts/1 old"
	between, first, second := trainTestRev(0x44), trainTestRev(0x45), trainTestRev(0x46)
	// Main 3 and 4 both hold the train: train - between - first - second, and
	// second also merges a child of the train directly.
	both := func(edit func(*TrainHistory)) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Commits = append(h.Commits, trainTestCommit(between, trainTestTrain), trainTestCommit(first, between),
				trainTestCommit(second, first, trainTestAfter))
			h.Main = append(h.Main, trainTestMain(3, first), trainTestMain(4, second))
			edit(h)
		}
	}
	late := func(missing string) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Main = append(h.Main, trainTestMain(3, trainTestAhead), trainTestMain(4, trainTestLandedLate))
			trainTestDrop(h, missing)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"both tips are known to hold the train", both(func(*TrainHistory) {}),
			[]string{passed, "merged main-3 now"}, []int{1, 2, 3}},
		{"commit below the first tip is missing", both(func(h *TrainHistory) { trainTestDrop(h, between) }),
			[]string{passedOld}, nil},
		{"commit below the first tip is contradictory", both(func(h *TrainHistory) {
			h.Commits = append(h.Commits, trainTestCommit(between, trainTestBaseRev))
		}), []string{passedOld}, nil},
		{"tip before the landing is missing", late(trainTestAhead), []string{passedOld}, nil},
		// What is missing is older than the train, so it cannot hold the train.
		{"history before the base is missing", late(trainTestRoot), []string{passedOld, "merged main-4 now"}, nil},
	})
}

// Compare allocated bytes across history sizes without asserting process-wide
// memory totals in unit tests.
func BenchmarkBoardTrainLandingHistory(b *testing.B) {
	for _, tc := range []struct {
		name string
		// grow adds the updates and returns how often the train landed.
		grow func(h *TrainHistory, updates int) int
	}{
		{"main builds on one landing", func(h *TrainHistory, updates int) int {
			tip := trainTestTrain
			h.Main = append(h.Main, trainTestMain(3, tip))
			for i := range updates {
				next := trainTestRev(0x10000 + i)
				h.Commits = append(h.Commits, trainTestCommit(next, tip))
				h.Main = append(h.Main, trainTestMain(int64(4+i), next))
				tip = next
			}
			return 1
		}},
		{"every second update takes the train out again", func(h *TrainHistory, updates int) int {
			side := trainTestAhead
			for i := range updates / 2 {
				next, landed := trainTestRev(0x10000+i), trainTestRev(0x20000+i)
				h.Commits = append(h.Commits, trainTestCommit(next, side), trainTestCommit(landed, next, trainTestTrain))
				h.Main = append(h.Main, trainTestMain(int64(3+2*i), next), trainTestMain(int64(4+2*i), landed))
				side = next
			}
			return updates / 2
		}},
	} {
		for _, updates := range []int{500, 2000} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, updates), func(b *testing.B) {
				h := trainTestHistory()
				want := tc.grow(&h, updates)
				b.ReportAllocs()
				for b.Loop() {
					facts, _ := TrainFacts(trainTestTarget, h)
					landings, current := 0, 0
					for _, f := range facts {
						if f.Outcome == "merged" {
							landings++
							if !f.Historical {
								current++
							}
						}
					}
					if landings != want || current != 1 || facts[len(facts)-1].Historical {
						b.Fatalf("%d landings with %d current, want %d with the last one current", landings, current, want)
					}
				}
			})
		}
	}
}

func TestBoardTrainWithdrawalNeedsProvenExclusion(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	extra := trainTestRev(0x47)
	// The train also merges a commit that belongs to no listed member.
	merged := func(parent, missing string) func(*TrainHistory) {
		return func(h *TrainHistory) {
			i := slices.IndexFunc(h.Commits, func(c TrainCommit) bool { return c.Commit == trainTestTrain })
			h.Commits[i].Parents = append(h.Commits[i].Parents, extra)
			h.Commits = append(h.Commits, trainTestCommit(extra, parent), trainTestCommit(trainTestGone, trainTestBaseRev))
			trainTestDrop(h, missing)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"withdrawn head is known to be out", merged(trainTestBaseRev, ""), passed, all},
		{"withdrawn head is known to be inside", merged(trainTestGone, ""), passed, nil},
		{"missing commit may hold the withdrawn head", merged(trainTestGone, extra), passed, nil},
		{"history before the base is missing", merged(trainTestBaseRev, trainTestRoot), passed, all},
	})
}

func TestBoardTrainWithdrawalTellsInheritedFromShipped(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	extra := trainTestRev(0x47)
	// The head trainTestGone of a pull request was withdrawn. It is a parent of
	// child, or that child has a parent whose record is missing.
	withdrawn := func(pr int, child, parent string) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Snapshots[1].Withdrawn = []TrainWithdrawal{{PR: pr, Head: trainTestGone, At: trainTestAt(2)}}
			h.Commits = append(h.Commits, trainTestCommit(trainTestGone, trainTestRoot))
			if child != "" {
				i := slices.IndexFunc(h.Commits, func(c TrainCommit) bool { return c.Commit == child })
				h.Commits[i].Parents = append(h.Commits[i].Parents, parent)
			}
		}
	}
	// Pull request 1 is listed again with trainTestHead1; 4 is not listed.
	runTrainTestCases(t, []trainTestCase{
		{"listed again, old head is out", withdrawn(1, "", ""), passed, all},
		{"listed again on top of the old head", withdrawn(1, trainTestVia, trainTestGone), passed, all},
		{"listed again, old head merged separately", withdrawn(1, trainTestTrain, trainTestGone), passed, nil},
		{"listed again, missing commit elsewhere may hold the old head", withdrawn(1, trainTestTrain, extra), passed, nil},
		{"listed again, missing commit is below the new head", withdrawn(1, trainTestVia, extra), passed, all},
		{"not listed, only the base holds the head", withdrawn(4, trainTestBaseRev, trainTestGone), passed, all},
	})
}

func TestBoardTrainWithdrawalIgnoresOlderGap(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	older, missing, extra := trainTestRev(0x47), trainTestRev(0x48), trainTestRev(0x49)
	// The withdrawn head trainTestGone builds on older. The train also merges
	// the given commits, but nothing shows that it holds the withdrawn head.
	withdrawn := func(pr int, merged []string, more ...TrainCommit) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Snapshots[1].Withdrawn = []TrainWithdrawal{{PR: pr, Head: trainTestGone, At: trainTestAt(2)}}
			i := slices.IndexFunc(h.Commits, func(c TrainCommit) bool { return c.Commit == trainTestTrain })
			h.Commits[i].Parents = append(h.Commits[i].Parents, merged...)
			h.Commits = append(h.Commits, more...)
		}
	}
	gone := trainTestCommit(trainTestGone, older)
	runTrainTestCases(t, []trainTestCase{
		{"listed again, missing commit is older than the old head", withdrawn(1, []string{older}, gone), passed, all},
		{"listed again, missing commit is further below the old head",
			withdrawn(1, []string{older}, gone, trainTestCommit(older, missing)), passed, all},
		{"not listed, missing commit is older than the head", withdrawn(4, []string{older}, gone), passed, all},
		{"another missing commit may hold the old head", withdrawn(1, []string{older, extra}, gone), passed, nil},
		{"nothing shows what the old head builds on", withdrawn(1, []string{older}), passed, nil},
		{"the parents of the old head are contradictory",
			withdrawn(1, []string{older}, gone, trainTestCommit(trainTestGone, trainTestRoot)), passed, nil},
	})
}

func TestBoardTrainMemberMustNotComeFromBase(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	extra := trainTestRev(0x47)
	listed := func(head string) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Snapshots[1].Members = append(h.Snapshots[1].Members, TrainMember{PR: 8, Head: head})
		}
	}
	// Pull request 2 started before the base, which has further parents.
	forked := func(missing string, baseParents ...string) func(*TrainHistory) {
		return func(h *TrainHistory) {
			for i := range h.Commits {
				switch c := &h.Commits[i]; c.Commit {
				case trainTestHead2:
					c.Parents = []string{trainTestRoot}
				case trainTestBaseRev:
					c.Parents = append(c.Parents, baseParents...)
				}
			}
			trainTestDrop(h, missing)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"head was already below the base", listed(trainTestRoot), passed, nil},
		{"head is the base", listed(trainTestBaseRev), passed, nil},
		{"carried head was already below the base", func(h *TrainHistory) {
			h.Snapshots[1].Members[2].Head = trainTestRoot
		}, passed, nil},
		{"head started before the base", forked(""), passed, all},
		{"missing commit is older than the head", forked(trainTestRoot), passed, all},
		{"missing commit in the base may hold the head", forked("", extra), passed, nil},
		{"missing commit in the base, every head builds on the base", func(h *TrainHistory) {
			i := slices.IndexFunc(h.Commits, func(c TrainCommit) bool { return c.Commit == trainTestBaseRev })
			h.Commits[i].Parents = append(h.Commits[i].Parents, extra)
		}, passed, all},
	})
}

func TestBoardTrainInheritedMemberYieldsNoMerge(t *testing.T) {
	merged := func(pr int64, head string) Pull {
		return Pull{Repo: "demo/repo", PR: github.PullRequest{Number: pr, State: "closed", HeadSHA: head, Merged: true,
			MergedAt: "2030-01-02T03:30:00Z", MergeSHA: trainTestRev(0x50 + int(pr))}}
	}
	for _, tc := range []struct {
		name      string
		inherited bool
		want      []string
	}{
		{"every member came with the train", false, []string{"pull/2/merge/" + trainTestRev(0x52)}},
		{"one member came with the base", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := trainTestHistory()
			if tc.inherited {
				h.Snapshots[1].Members = append(h.Snapshots[1].Members, TrainMember{PR: 8, Head: trainTestRoot})
			}
			facts, members, _ := Snapshot{Target: trainTestTarget, Position: 1, Complete: true, Train: h,
				Pulls: []Pull{merged(2, trainTestHead2), merged(8, trainTestRoot)}}.Facts()
			var got []string
			for _, f := range facts {
				if f.Outcome == "merged" {
					got = append(got, f.SourceID)
				}
			}
			if !slices.Equal(got, tc.want) || (members == nil) != tc.inherited {
				t.Errorf("merges = %q with members %v, want %q", got, members, tc.want)
			}
		})
	}
}

func TestBoardTrainKnownRetryOutlivesRoster(t *testing.T) {
	const passed, passedOld = "check_passed actions/runs/111/attempts/1 now", "check_passed actions/runs/111/attempts/1 old"
	gap := func(h *TrainHistory) {
		h.Snapshots = append(h.Snapshots, trainTestSnapshot(4, trainTestOther, TrainMember{PR: 8, Head: trainTestRev(0x28)}))
	}
	unbound := func(h *TrainHistory) { h.Bindings = nil }
	named := func(run, attempt int64, lose func(*TrainHistory)) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Snapshots[1].Run, h.Snapshots[1].Attempt = run, attempt
			lose(h)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"no retry named before the gap", named(111, 1, gap), []string{passed}, nil},
		{"retry named before the gap", named(111, 2, gap), []string{passedOld}, nil},
		{"retry named without a release binding", named(111, 2, unbound), []string{passedOld}, nil},
		{"new run named before the gap", named(222, 1, gap), []string{passedOld}, nil},
		{"later roster names an older attempt", named(111, 2, func(h *TrainHistory) {
			next := h.Snapshots[1]
			next.ID, next.Seq, next.Attempt = "roster-3", 3, 1
			h.Snapshots = append(h.Snapshots, next)
		}), []string{passedOld}, nil},
	})

	// The same retries with the complete CI log and with its end missing.
	rng := rand.New(rand.NewPCG(3488, 3))
	for n := range 200 {
		count := rng.IntN(5) + 2
		for _, logged := range []int{count, rng.IntN(count-1) + 1} {
			h := trainTestHistory()
			lose := gap
			if n%2 == 1 {
				lose = unbound
			}
			named(111, int64(count), lose)(&h)
			h.Runs = nil
			for i := 1; i <= logged; i++ {
				run := trainTestRun(111, int64(i), trainTestTrain, "success")
				h.Runs = append(h.Runs, run, run)
			}
			rng.Shuffle(len(h.Runs), func(i, j int) { h.Runs[i], h.Runs[j] = h.Runs[j], h.Runs[i] })
			rng.Shuffle(len(h.Snapshots), func(i, j int) { h.Snapshots[i], h.Snapshots[j] = h.Snapshots[j], h.Snapshots[i] })

			facts, members := TrainFacts(trainTestTarget, h)
			if len(facts) != logged || members != nil {
				t.Fatalf("case %d: %d of %d attempts logged, got %v and %v", n, logged, count, facts, members)
			}
			for i, f := range facts {
				if current := i+1 == count; f.SourceVersion != int64(i+1) || f.Historical == current {
					t.Fatalf("case %d: %d of %d attempts logged, wrong attempt or state: %+v", n, logged, count, f)
				}
			}
		}
	}
}

func TestBoardTrainLeavingSplitUsesLatestRoster(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	sibling := func(seq int64, train string, pr int, split TrainSplit) TrainSnapshot {
		s := trainTestSnapshot(seq, train, TrainMember{PR: pr, Head: trainTestRev(0x20 + pr)})
		s.Replaces, s.Split, s.Run = []string{trainTestOld}, &split, 105+int64(pr)
		return s
	}
	first, second := TrainSplit{ID: "s1", Of: 2}, TrainSplit{ID: "s2", Of: 2}
	// The other child has number 2 and the train 3. Then the train's own roster
	// comes again with number seq and another split, or none.
	then := func(seq int64, split *TrainSplit, more ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			train := h.Snapshots[1]
			train.ID, train.Seq, train.Split = "roster-3", 3, &first
			next := train
			next.ID, next.Seq, next.Split = fmt.Sprintf("roster-%d", seq), seq, split
			h.Snapshots = append([]TrainSnapshot{h.Snapshots[0], sibling(2, trainTestOther, 8, first), train, next}, more...)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"stays in the complete split", then(4, &first), passed, all},
		{"leaves the split", then(4, nil), passed, all},
		{"leaves the split after a gap", then(5, nil), passed, all},
		{"moves to a split with a part missing", then(4, &second), passed, nil},
		{"moves to a complete split", then(4, &second, sibling(5, trainTestRev(0x34), 9, second)), passed, all},
		{"other child disagrees about the split", then(4, &first, sibling(5, trainTestOther, 8, TrainSplit{ID: "s1", Of: 3})), passed, nil},
	})
}

func TestBoardTrainSplitAcrossRosterGap(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	child := func(seq int64) TrainSnapshot {
		s := trainTestSnapshot(seq, trainTestOther, TrainMember{PR: 8, Head: trainTestRev(0x28)})
		s.Replaces, s.Split, s.Run = []string{trainTestOld}, &TrainSplit{ID: "s1", Of: 2}, 113
		return s
	}
	left := func(seq int64) TrainSnapshot {
		s := child(seq)
		s.Split = nil
		return s
	}
	unrelated := trainTestSnapshot(3, trainTestRev(0x34), TrainMember{PR: 9, Head: trainTestRev(0x29)})
	// The other child has number 2 and the train, which does not stand on it, 4.
	split := func(more ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			train := h.Snapshots[1]
			train.ID, train.Seq, train.Split = "roster-4", 4, &TrainSplit{ID: "s1", Of: 2}
			h.Snapshots = append([]TrainSnapshot{h.Snapshots[0], child(2), train}, more...)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"other child only known before the gap", split(), passed, nil},
		{"gap filled", split(unrelated), passed, all},
		{"missing roster took the other child out", split(left(3)), passed, nil},
		{"other child confirmed after the gap", split(child(5)), passed, all},
		{"other child out of the split after the gap", split(left(5)), passed, nil},
	})
}

func TestBoardTrainSplitCountsLiveChildren(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	child := func(seq int64, train, state string) TrainSnapshot {
		s := trainTestSnapshot(seq, train, TrainMember{PR: 8, Head: trainTestRev(0x28)})
		s.Replaces, s.Split, s.Run, s.State = []string{trainTestOld}, &TrainSplit{ID: "s1", Of: 2}, 113, state
		return s
	}
	standalone := trainTestSnapshot(4, trainTestRev(0x34), TrainMember{PR: 8, Head: trainTestRev(0x28)})
	standalone.Replaces, standalone.Run = []string{trainTestOther}, 114
	// The other child has number 2 and the train 3, which completes the split.
	then := func(more ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			train := h.Snapshots[1]
			train.ID, train.Seq, train.Split = "roster-3", 3, &TrainSplit{ID: "s1", Of: 2}
			h.Snapshots = append([]TrainSnapshot{h.Snapshots[0], child(2, trainTestOther, "open"), train}, more...)
		}
	}
	closed := child(4, trainTestOther, "closed")
	runTrainTestCases(t, []trainTestCase{
		{"both children live", then(), passed, all},
		{"other child closed", then(closed), passed, nil},
		{"other child closed and opened again", then(closed, child(5, trainTestOther, "open")), passed, all},
		{"new child takes the place of the closed one", then(closed, child(5, trainTestRev(0x34), "open")), passed, all},
		{"other child replaced by a standalone train", then(standalone), passed, nil},
	})
}

func TestBoardTrainDepartedChildDoesNotVetoSplit(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	third, unrelated := trainTestRev(0x34), trainTestRev(0x35)
	child := func(seq int64, train string, pr int, replaces ...string) TrainSnapshot {
		s := trainTestSnapshot(seq, train, TrainMember{PR: pr, Head: trainTestRev(0x20 + pr)})
		s.Replaces, s.Split, s.Run = replaces, &TrainSplit{ID: "s1", Of: 2}, 105+int64(pr)
		return s
	}
	closed := child(4, trainTestOther, 8, trainTestOld)
	closed.State = "closed"
	// The other child has number 2 and the train 3; both replace the old train.
	// With seq the train's roster comes again and also replaces the given ones.
	then := func(seq int64, replaces []string, more ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			train := h.Snapshots[1]
			train.ID, train.Seq, train.Split = "roster-3", 3, &TrainSplit{ID: "s1", Of: 2}
			h.Snapshots = append([]TrainSnapshot{h.Snapshots[0], child(2, trainTestOther, 8, trainTestOld), train}, more...)
			if seq > 0 {
				train.ID, train.Seq, train.Replaces = fmt.Sprintf("roster-%d", seq), seq, replaces
				h.Snapshots = append(h.Snapshots, train)
			}
		}
	}
	both, others := []string{trainTestOld, trainTestOther}, []string{trainTestOld, unrelated}
	runTrainTestCases(t, []trainTestCase{
		{"live children agree after the replacement", then(5, both, child(4, third, 9, both...)), passed, all},
		{"train does not confirm the replacement", then(0, nil, child(4, third, 9, both...)), passed, nil},
		{"live children agree after the other one closed", then(6, others, closed, child(5, third, 9, others...)), passed, all},
		{"closed child may have been opened again in a gap", then(7, others, closed, child(6, third, 9, others...)), passed, nil},
		{"child that disagrees is still open", then(5, others, child(4, third, 9, others...)), passed, nil},
	})
}

func TestBoardTrainDisputedReplacementDoesNotExclude(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	child := func(seq int64, train string, pr, of int) TrainSnapshot {
		s := trainTestSnapshot(seq, train, TrainMember{PR: pr, Head: trainTestRev(0x20 + pr)})
		s.Replaces, s.Split, s.Run = []string{trainTestOld}, &TrainSplit{ID: "s1", Of: of}, 105+int64(pr)
		return s
	}
	unrelated := func(seq int64, replaces ...string) TrainSnapshot {
		s := trainTestSnapshot(seq, trainTestRev(0x35), TrainMember{PR: 10, Head: trainTestRev(0x2a)})
		s.Replaces, s.Run = replaces, 115
		return s
	}
	// An earlier child, number 2, names a split of three. The given rosters
	// follow. Then the train, number 5, and a sibling name a split of two.
	split := func(between ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			train := h.Snapshots[1]
			train.ID, train.Seq, train.Split = "roster-5", 5, &TrainSplit{ID: "s1", Of: 2}
			h.Snapshots = append([]TrainSnapshot{h.Snapshots[0], child(2, trainTestOther, 8, 3)}, between...)
			h.Snapshots = append(h.Snapshots, train, child(6, trainTestRev(0x34), 9, 2))
		}
	}
	// Here the earlier train holds pull request 2, as the train does.
	overlap := func(between ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			train := h.Snapshots[1]
			train.ID, train.Seq = "roster-5", 5
			other := trainTestSnapshot(2, trainTestOther, TrainMember{PR: 2, Head: trainTestHead2})
			h.Snapshots = append([]TrainSnapshot{h.Snapshots[0], other}, between...)
			h.Snapshots = append(h.Snapshots, train)
		}
	}
	replaces, keeps := unrelated(3, trainTestOther), unrelated(3)
	sameID := unrelated(4, trainTestOther)
	sameID.ID = replaces.ID
	closed := child(4, trainTestOther, 8, 3)
	closed.State = "closed"
	runTrainTestCases(t, []trainTestCase{
		{"replacement is undisputed", split(replaces, unrelated(4)), passed, all},
		{"undisputed replacement before a gap", split(replaces), passed, all},
		{"nothing replaces the child", split(keeps, unrelated(4)), passed, nil},
		{"replacing version comes first", split(replaces, keeps, unrelated(4)), passed, nil},
		{"replacing version comes last", split(keeps, replaces, unrelated(4)), passed, nil},
		{"replacing roster shares its ID with another", split(replaces, sameID), passed, nil},
		{"undisputed roster confirms the replacement", split(replaces, keeps, unrelated(4, trainTestOther)), passed, all},
		{"replaced child is open again later", split(replaces, child(4, trainTestOther, 8, 3)), passed, nil},
		{"replaced child is closed later", split(replaces, closed), passed, all},
		{"replaced train held the same pull request", overlap(replaces, unrelated(4)), passed, all},
		{"disputed replacement of a train with the same pull request", overlap(replaces, keeps, unrelated(4)), passed, nil},
	})
}

func TestBoardTrainDisputedRosterMayHideSplitChild(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	child := func(seq int64, train string, pr, of int, state string) TrainSnapshot {
		s := trainTestSnapshot(seq, train, TrainMember{PR: pr, Head: trainTestRev(0x20 + pr)})
		s.Replaces, s.Split, s.Run, s.State = []string{trainTestOld}, &TrainSplit{ID: "s1", Of: of}, 105+int64(pr), state
		return s
	}
	third := func(seq int64, of int, state string) TrainSnapshot { return child(seq, trainTestOther, 8, of, state) }
	unrelated := func(seq int64, replaces ...string) TrainSnapshot {
		s := trainTestSnapshot(seq, trainTestRev(0x35), TrainMember{PR: 10, Head: trainTestRev(0x2a)})
		s.Replaces, s.Run = replaces, 115
		return s
	}
	standalone := third(7, 2, "open")
	standalone.Split = nil
	// The train, number 5, and a sibling, number 6, name a split of two. The
	// given rosters take the other numbers; two with one number are a dispute.
	split := func(others ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			train := h.Snapshots[1]
			train.ID, train.Seq, train.Split = "roster-5", 5, &TrainSplit{ID: "s1", Of: 2}
			h.Snapshots = append([]TrainSnapshot{h.Snapshots[0], train, child(6, trainTestRev(0x34), 9, 2, "open")}, others...)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"no dispute", split(unrelated(2), unrelated(3), unrelated(4)), passed, all},
		{"one version is a child that disagrees", split(unrelated(2), unrelated(3), unrelated(4), third(4, 3, "open")), passed, nil},
		{"one version is a child too many", split(unrelated(2), unrelated(3), unrelated(4), third(4, 2, "open")), passed, nil},
		{"both versions are a child too many", split(unrelated(2), unrelated(3), third(4, 2, "open"), third(4, 3, "open")), passed, nil},
		{"one version is a closed child", split(unrelated(2), unrelated(3), unrelated(4), third(4, 3, "closed")), passed, all},
		{"one version is a child closed before a gap", split(unrelated(2), unrelated(3), third(3, 3, "closed")), passed, nil},
		{"one version opens a replaced child again", split(third(2, 3, "open"), unrelated(3, trainTestOther),
			unrelated(4), third(4, 3, "open")), passed, nil},
		{"one version opens a closed child again", split(third(2, 3, "open"), third(3, 3, "closed"),
			unrelated(4), third(4, 3, "open")), passed, nil},
		{"one version closes a child", split(third(2, 2, "open"), unrelated(3), unrelated(4), third(4, 2, "closed")), passed, nil},
		{"one version replaces a child", split(third(2, 2, "open"), unrelated(3), unrelated(4), unrelated(4, trainTestOther)), passed, nil},
		{"disputed child is closed later", split(unrelated(2), unrelated(3), unrelated(4), third(4, 3, "open"), third(7, 3, "closed")), passed, all},
		{"disputed child is replaced later", split(unrelated(2), unrelated(3), unrelated(4), third(4, 3, "open"), unrelated(7, trainTestOther)), passed, all},
		{"disputed child is outside the split later", split(unrelated(2), unrelated(3), unrelated(4), third(4, 3, "open"), standalone), passed, all},
		{"disputed child is confirmed later", split(unrelated(2), unrelated(3), unrelated(4), third(4, 3, "open"), third(7, 3, "open")), passed, nil},
	})
}

func TestBoardTrainDisputedRosterMayHideOverlap(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	// The other train holds pull request 2, as the train does.
	other := func(seq int64, state string) TrainSnapshot {
		s := trainTestSnapshot(seq, trainTestOther, TrainMember{PR: 2, Head: trainTestHead2})
		s.State, s.Run = state, 113
		return s
	}
	unrelated := func(seq int64, replaces ...string) TrainSnapshot {
		s := trainTestSnapshot(seq, trainTestRev(0x35), TrainMember{PR: 10, Head: trainTestRev(0x2a)})
		s.Replaces, s.Run = replaces, 115
		return s
	}
	without := other(6, "open")
	without.Members = []TrainMember{{PR: 8, Head: trainTestRev(0x28)}}
	// The train has number 5; two given rosters with one number are a dispute.
	history := func(others ...TrainSnapshot) func(*TrainHistory) {
		return func(h *TrainHistory) {
			h.Snapshots[1].ID, h.Snapshots[1].Seq = "roster-5", 5
			h.Snapshots = append(h.Snapshots, others...)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"one version holds the same pull request", history(unrelated(2), unrelated(3), unrelated(4), other(4, "open")), passed, nil},
		{"one version holds it in a closed train", history(unrelated(2), unrelated(3), unrelated(4), other(4, "closed")), passed, all},
		{"one version opens the replaced train again", history(other(2, "open"), unrelated(3, trainTestOther),
			unrelated(4), other(4, "open")), passed, nil},
		{"other train is closed later", history(unrelated(2), unrelated(3), unrelated(4), other(4, "open"), other(6, "closed")), passed, all},
		{"other train is replaced later", history(unrelated(2), unrelated(3), unrelated(4), other(4, "open"), unrelated(6, trainTestOther)), passed, all},
		{"other train no longer holds it later", history(unrelated(2), unrelated(3), unrelated(4), other(4, "open"), without), passed, all},
	})
}

// Whatever a disputed history proves must hold however the authority resolves it.
func TestBoardTrainDisputeProvesOnlyWhatEveryVersionProves(t *testing.T) {
	rng := rand.New(rand.NewPCG(3511, 3))
	spare, sibling := trainTestRev(0x36), trainTestRev(0x34)
	version := func(seq int64) TrainSnapshot {
		train, rival := trainTestOther, spare
		if rng.IntN(2) == 0 {
			train, rival = rival, train
		}
		member := TrainMember{PR: 8, Head: trainTestRev(0x28)}
		if rng.IntN(4) == 0 {
			member = TrainMember{PR: 2, Head: trainTestHead2}
		}
		s := trainTestSnapshot(seq, train, member)
		s.Replaces, s.Run = []string{trainTestOld}, 113
		if of := rng.IntN(3) + 1; of > 1 {
			s.Split = &TrainSplit{ID: "s1", Of: of}
		}
		if rng.IntN(3) == 0 {
			s.Replaces = append(s.Replaces, rival)
		}
		if rng.IntN(2) == 0 {
			s.State = "closed"
		}
		return s
	}
	published := 0
	for n := range 400 {
		h := trainTestHistory()
		train := h.Snapshots[1]
		train.ID, train.Seq, train.Split = "roster-5", 5, &TrainSplit{ID: "s1", Of: 2}
		second := trainTestSnapshot(6, sibling, TrainMember{PR: 9, Head: trainTestRev(0x29)})
		second.Replaces, second.Split, second.Run = []string{trainTestOld}, &TrainSplit{ID: "s1", Of: 2}, 114

		disputed := []TrainSnapshot{h.Snapshots[0], train, second}
		resolutions := [][]TrainSnapshot{slices.Clone(disputed)}
		for seq := int64(2); seq < 5; seq++ {
			versions := []TrainSnapshot{version(seq)}
			if rng.IntN(2) == 0 {
				versions = append(versions, version(seq))
			}
			disputed = append(disputed, versions...)
			var next [][]TrainSnapshot
			for _, resolution := range resolutions {
				for _, s := range versions {
					next = append(next, append(slices.Clone(resolution), s))
				}
			}
			resolutions = next
		}
		rng.Shuffle(len(disputed), func(i, j int) { disputed[i], disputed[j] = disputed[j], disputed[i] })

		h.Snapshots = disputed
		_, members := TrainFacts(trainTestTarget, h)
		if members == nil || len(resolutions) == 1 {
			continue
		}
		published++
		for _, resolution := range resolutions {
			h.Snapshots = resolution
			if _, resolved := TrainFacts(trainTestTarget, h); !reflect.DeepEqual(resolved, members) {
				t.Fatalf("case %d: dispute proves %v, but one resolution proves %v:\n%+v", n, members, resolved, resolution)
			}
		}
	}
	if published == 0 {
		t.Fatal("no disputed history proved a membership")
	}
}

func TestBoardTrainReplacementStaysInItsRelease(t *testing.T) {
	const passed, passedOld = "check_passed actions/runs/111/attempts/1 now", "check_passed actions/runs/111/attempts/1 old"
	all := []int{1, 2, 3}
	// The first roster of another release replaces the given train.
	other := func(release, replaces string, more func(*TrainHistory)) func(*TrainHistory) {
		return func(h *TrainHistory) {
			if more != nil {
				more(h)
			}
			s := trainTestSnapshot(1, trainTestRev(0x34), TrainMember{PR: 9, Head: trainTestRev(0x29)})
			s.ID, s.Release, s.Run, s.Replaces = "other-1", release, 114, []string{replaces}
			h.Snapshots = append(h.Snapshots, s)
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"another release replaces the train", other("r2", trainTestTrain, nil), []string{passed}, all},
		{"another release replaces the other child of a split", other("r2", trainTestOther, func(h *TrainHistory) {
			h.Snapshots[1].Split = &TrainSplit{ID: "s1", Of: 2}
			s := trainTestSnapshot(3, trainTestOther, TrainMember{PR: 8, Head: trainTestRev(0x28)})
			s.Replaces, s.Split, s.Run = []string{trainTestOld}, &TrainSplit{ID: "s1", Of: 2}, 113
			h.Snapshots = append(h.Snapshots, s)
		}), []string{passed}, all},
		{"roster that replaces the train has no release label", other("", trainTestTrain, nil), []string{passedOld}, nil},
		{"target is bound to the release that replaces the train", other("r2", trainTestTrain, func(h *TrainHistory) {
			next := h.Bindings[0]
			next.ID, next.Seq, next.Release = "binding-2", 2, "r2"
			h.Bindings = append(h.Bindings, next)
		}), []string{passedOld}, nil},
		{"target is not bound to a release", other("r2", trainTestTrain, func(h *TrainHistory) { h.Bindings = nil }),
			[]string{passedOld}, nil},
	})
}

func TestBoardTrainMembership(t *testing.T) {
	passed := []string{"check_passed actions/runs/111/attempts/1 now"}
	all := []int{1, 2, 3}
	unrelated := func(seq int64) TrainSnapshot {
		return trainTestSnapshot(seq, trainTestOther, TrainMember{PR: 8, Head: trainTestRev(0x28)})
	}
	bind := func(edit func(*TrainBinding)) func(*TrainHistory) {
		return func(h *TrainHistory) {
			next := h.Bindings[0]
			next.ID, next.Seq = "binding-2", 2
			edit(&next)
			h.Bindings = append(h.Bindings, next)
		}
	}
	// split makes the train the second of two that replace the old one. It
	// stands on the first, which holds pull requests 1 and 3.
	split := func(conclusion string) func(*TrainHistory) {
		return func(h *TrainHistory) {
			second := &h.Snapshots[1]
			second.Members = []TrainMember{{PR: 2, Head: trainTestHead2}}
			second.Base, second.After, second.Split = trainTestStep, trainTestStep, &TrainSplit{ID: "s1", Of: 2}
			first := trainTestSnapshot(3, trainTestStep, TrainMember{PR: 1, Head: trainTestHead1}, TrainMember{PR: 3, Head: trainTestVia, Via: 1})
			first.Replaces, first.Split, first.Run = []string{trainTestOld}, &TrainSplit{ID: "s1", Of: 2}, 112
			h.Snapshots = append(h.Snapshots, first)
			h.Runs = append(h.Runs, trainTestRun(112, 1, trainTestStep, conclusion))
			h.Bases = append(h.Bases, TrainBase{Producer: "git-reader", Repo: "demo/repo", Train: trainTestStep, Main: 2})
		}
	}
	runTrainTestCases(t, []trainTestCase{
		{"no roster producer", func(h *TrainHistory) { h.Bindings, h.Snapshots = nil, nil }, passed, nil},
		{"roster without a release binding", func(h *TrainHistory) { h.Bindings = nil }, passed, nil},
		{"binding of another epoch", bind(func(b *TrainBinding) { b.Target.Epoch = 2 }), passed, nil},
		{"binding withdrawn", bind(func(b *TrainBinding) { b.Withdrawn = true }), passed, nil},
		{"binding to a commit inside a train", bind(func(b *TrainBinding) { b.Train = trainTestAfter }), passed, nil},
		{"later binding from somebody else", bind(func(b *TrainBinding) { b.Producer, b.Withdrawn = "some-seat", true }), passed, all},
		{"roster from somebody else", func(h *TrainHistory) { h.Snapshots[1].Producer = "some-seat" }, passed, nil},
		{"roster without a release label", func(h *TrainHistory) {
			h.Snapshots[0].Release, h.Snapshots[1].Release = "", ""
		}, passed, all},
		{"replaced", func(h *TrainHistory) {
			next := unrelated(3)
			next.Replaces = []string{trainTestTrain}
			h.Snapshots = append(h.Snapshots, next)
		}, []string{"check_passed actions/runs/111/attempts/1 old"}, nil},
		{"same train and numbers in another project", func(h *TrainHistory) {
			next := unrelated(3)
			next.Repo, next.Replaces = "demo/other", []string{trainTestTrain}
			h.Snapshots = append(h.Snapshots, next)
		}, passed, all},
		{"gap after the roster", func(h *TrainHistory) { h.Snapshots = append(h.Snapshots, unrelated(4)) }, passed, nil},
		{"gap filled", func(h *TrainHistory) { h.Snapshots = append(h.Snapshots, unrelated(4), unrelated(3)) }, passed, all},
		{"complete roster after a gap", func(h *TrainHistory) {
			next := h.Snapshots[1]
			next.ID, next.Seq = "roster-4", 4
			h.Snapshots = append(h.Snapshots, next)
		}, passed, all},
		{"two rosters with one number", func(h *TrainHistory) { h.Snapshots = append(h.Snapshots, unrelated(2)) }, passed, nil},
		{"unusable later roster", func(h *TrainHistory) {
			next := unrelated(3)
			next.Schema = 2
			h.Snapshots = append(h.Snapshots, next)
		}, passed, nil},
		{"closed", func(h *TrainHistory) { h.Snapshots[1].State = "closed" }, passed, nil},
		{"withdrawn change still inside", func(h *TrainHistory) {
			h.Snapshots[1].Members = slices.Delete(h.Snapshots[1].Members, 1, 2)
			h.Snapshots[1].Withdrawn = []TrainWithdrawal{{PR: 2, Head: trainTestHead2, At: trainTestAt(3)}}
		}, passed, nil},
		{"member head is not in the train", func(h *TrainHistory) { h.Snapshots[1].Members[1].Head = trainTestAhead }, passed, nil},
		{"member did not come in through its carrier", func(h *TrainHistory) { h.Snapshots[1].Members[2].Via = 2 }, passed, nil},
		{"members that carry each other", func(h *TrainHistory) { h.Snapshots[1].Members[0].Via = 3 }, passed, nil},
		{"pull request in two open trains", func(h *TrainHistory) {
			next := unrelated(3)
			next.Members = append(next.Members, TrainMember{PR: 2, Head: trainTestHead2})
			h.Snapshots = append(h.Snapshots, next)
		}, passed, nil},
		{"roster names another base", func(h *TrainHistory) { h.Snapshots[1].Base = trainTestRoot }, passed, nil},
		{"split with a part missing", func(h *TrainHistory) {
			h.Snapshots[1].Split = &TrainSplit{ID: "s1", Of: 2}
		}, passed, nil},
		{"split complete, standing on a passed train", split("success"), passed, []int{2}},
		{"split complete, standing on a failed train", split("failure"), passed, nil},
	})
}
