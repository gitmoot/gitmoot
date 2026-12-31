package boardevidence

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardid"
)

// TrainHistory is everything the trusted readers hold about one target, from
// the beginning. Order and repetition do not matter: records carry their own
// order. Each Producer is the identity the reader authenticated for the record,
// never a name found in its content. Each Repo must be the canonical lowercase
// owner/name, as in Target.Project; records of another repository are ignored.
//
// No roster producer that is independent of repository writers exists yet.
// Without one Bindings and Snapshots stay empty: membership is unknown, while
// checks and landing still follow from the CI and Git records.
type TrainHistory struct {
	Source    TrainSource
	Bindings  []TrainBinding
	Snapshots []TrainSnapshot
	Runs      []TrainRun
	Main      []TrainMain
	Bases     []TrainBase
	Commits   []TrainCommit
}

// TrainSource is local configuration: which producer may state what, and which
// run counts as the train's test. An empty value trusts nobody.
type TrainSource struct {
	Delivery, Roster, CI, Git string

	// MainRef is the full ref that trains land on.
	MainRef string
	// Workflow, Event, AppID and Required identify the run and its checks.
	// The event matters: a pull_request run tests a merge, not its head.
	Workflow string
	Event    string
	AppID    int64
	Required []string
}

// TrainBinding is Delivery's statement that a target ships a train. Seq counts
// per project and attempt, and the latest binding replaces the earlier ones.
type TrainBinding struct {
	Producer, ID   string
	Seq            int64
	Target         Target
	Release, Train string
	Withdrawn      bool
}

// TrainSnapshot is the complete roster of one train. Seq counts per repository
// and release label; the label is optional. Run and Attempt name the test run
// at that time: a repeated run gets a new attempt, not a new snapshot.
type TrainSnapshot struct {
	Producer, ID  string
	Schema        int
	Repo, Release string
	Seq           int64
	Base, Train   string
	Members       []TrainMember
	Withdrawn     []TrainWithdrawal
	Replaces      []string
	Split         *TrainSplit
	// After is the train this one stands on; it is then also the Base.
	After        string
	State        string
	Run, Attempt int64
	At           time.Time
}

// TrainMember is a pull request at an exact head. Via is the member whose
// branch brought it in, or 0.
type TrainMember struct {
	PR   int
	Head string
	Via  int
}

// TrainWithdrawal is a pull request head taken out of the train.
type TrainWithdrawal struct {
	PR   int
	Head string
	At   time.Time
}

// TrainSplit links the Of trains that together replace a train.
type TrainSplit struct {
	ID string
	Of int
}

// TrainRun is a workflow run attempt as GitHub reports it, with all its checks.
type TrainRun struct {
	Producer, Repo     string
	Run, Attempt       int64
	Workflow, Event    string
	Head               string
	Status, Conclusion string
	CompletedAt        time.Time
	Checks             []TrainCheck
}

// TrainCheck is one check of a run attempt.
type TrainCheck struct {
	Name       string
	AppID      int64
	Head       string
	Conclusion string
}

// TrainMain is one update of the main ref. Seq counts updates per ref.
type TrainMain struct {
	Producer, ID   string
	Seq            int64
	Repo, Ref, Tip string
	At             time.Time
}

// TrainBase names the main update that was current when the train was tested.
// It is recorded then, because it cannot be derived once main has moved.
type TrainBase struct {
	Producer, Repo string
	Train          string
	Main           int64
}

// TrainCommit is a Git commit. The reader supplies those between a train, its
// base and main; ancestry that they do not show is unknown, neither assumed nor
// ruled out. Empty Parents therefore says that the commit is a root; one with
// unknown parents must be left out. The history of a base must reach back far
// enough to show that it does not hold a member. Workflows maps a path to its blob
// and is needed for trains and their bases.
type TrainCommit struct {
	Producer, Commit string
	Parents          []string
	Workflows        map[string]string
}

const (
	trainRunning   = "running"
	trainCompleted = "completed"
	trainConflict  = "conflict"

	trainPassed = "check_passed"
	trainFailed = "check_failed"
)

// TrainFacts derives the checks and the landing of the train at t.Revision, and
// the pull request heads it ships. Checks and landing stand on CI and Git alone;
// a roster only selects the run or shows that a newer attempt or run exists.
// members is nil unless Delivery binds exactly t to the train and the roster is
// complete, current and consistent with Git and CI. It holds only the train's
// own list, not that of a train it stands on.
func TrainFacts(t Target, h TrainHistory) (facts []Fact, members map[int]string) {
	if t.Epoch < 1 || !boardid.ValidProject(t.Project) || !boardid.Valid(t.Attempt) || !boardid.ValidRevision(t.Revision) {
		return nil, nil
	}
	release := trainRelease(t, h)
	v := newTrainView(t.Project, release, h)
	r := newTrainRoster(v, release)

	facts = v.checkFacts(t.Revision, r.verdict(v, t.Revision))
	facts = append(facts, v.landingFacts(t.Revision)...)

	if r.active(v, t.Revision, map[string]bool{}) {
		members = map[int]string{}
		for _, m := range r.latest[t.Revision].record.Members {
			members[m.PR] = m.Head
		}
	}
	return facts, members
}

func trainFrom(configured, producer string) bool {
	return configured != "" && configured == producer
}

// trainEntry is one place in a numbered stream. It is not ok if its record is
// malformed or contradicts another one.
type trainEntry[T any] struct {
	seq    int64
	record T
	ok     bool
}

// trainStream orders records and folds repeated ones. A record without a usable
// number sorts last, as it may be newer than everything else.
func trainStream[T any](records []T, meta func(T) (seq int64, id string, ok bool)) []trainEntry[T] {
	bySeq := map[int64]*trainEntry[T]{}
	byID := map[string]int64{}
	for _, record := range records {
		seq, id, ok := meta(record)
		if seq < 1 {
			seq, ok = math.MaxInt64, false
		}
		entry := bySeq[seq]
		if entry == nil {
			entry = &trainEntry[T]{seq: seq, record: record, ok: ok}
			bySeq[seq] = entry
		} else if !reflect.DeepEqual(entry.record, record) {
			entry.ok = false
		}
		if first, seen := byID[id]; !seen {
			byID[id] = seq
		} else if first != seq {
			entry.ok, bySeq[first].ok = false, false
		}
	}
	stream := make([]trainEntry[T], 0, len(bySeq))
	for _, seq := range slices.Sorted(maps.Keys(bySeq)) {
		stream = append(stream, *bySeq[seq])
	}
	return stream
}

// trainRelease returns the release that Delivery currently binds to exactly t,
// or "". A release that installs a commit inside a train, not the train itself,
// is not bound: the roster does not say which members that commit holds.
func trainRelease(t Target, h TrainHistory) string {
	var records []TrainBinding
	for _, b := range h.Bindings {
		if trainFrom(h.Source.Delivery, b.Producer) && b.Target.Project == t.Project && b.Target.Attempt == t.Attempt {
			records = append(records, b)
		}
	}
	stream := trainStream(records, func(b TrainBinding) (int64, string, bool) {
		return b.Seq, b.ID, boardid.ValidSource(b.ID) && boardid.ValidSource(b.Release)
	})
	if len(stream) == 0 {
		return ""
	}
	last := stream[len(stream)-1]
	if !last.ok || last.record.Withdrawn || last.record.Target != t || last.record.Train != t.Revision {
		return ""
	}
	return last.record.Release
}

// trainRunHistory holds the attempts of one run, reduced to its latest status.
type trainRunHistory struct {
	workflow, event, head string
	attempts              map[int64]TrainRun
}

// trainView is what the CI, Git and roster producers say about the project.
type trainView struct {
	source    TrainSource
	parents   map[string][]string
	children  map[string][]string
	workflow  map[string]string
	main      []trainEntry[TrainMain]
	tip       string
	bases     map[string]string
	runs      map[int64]trainRunHistory
	snapshots []TrainSnapshot
	// replaced holds the trains that a roster of the bound release replaces. A
	// roster without a label may belong to it. Without a bound release every
	// roster counts, as any of them may be the one that ended the train. A
	// disputed roster counts too, so this only withholds proof for a train; that
	// it no longer matters to others takes trainRoster.ended.
	replaced map[string]bool
	// named holds, per train and run, the last attempt that any roster named.
	// That the attempt exists stays known when the roster no longer holds.
	named     map[string]map[int64]int64
	ancestors map[string]map[string]bool
	landings  map[string]trainLanding
}

// trainLanding points into trainView.main. updates brought the train into main;
// current is the one that still counts, or -1. tested reports that main went
// straight from a state inside the train to one that holds it, so that nothing
// the train was not tested with came in between.
type trainLanding struct {
	updates []int
	current int
	tested  bool
}

// trainVerdict is what the checks of a train say now. state is trainRunning, a
// current outcome, or "" for unknown. run and attempt name the attempt with
// that outcome, if there is one.
type trainVerdict struct {
	testable     bool
	state        string
	run, attempt int64
}

func newTrainView(project, release string, h TrainHistory) *trainView {
	v := &trainView{source: h.Source, ancestors: map[string]map[string]bool{}, landings: map[string]trainLanding{}}
	v.readCommits(h.Commits)
	v.readMain(project, h.Main, h.Bases)
	v.readRuns(project, h.Runs)

	v.replaced, v.named = map[string]bool{}, map[string]map[int64]int64{}
	for _, s := range h.Snapshots {
		if !trainFrom(h.Source.Roster, s.Producer) || s.Repo != project {
			continue
		}
		s = normalTrainSnapshot(s)
		v.snapshots = append(v.snapshots, s)
		if validTrainSnapshot(s) {
			if release == "" || s.Release == "" || s.Release == release {
				for _, train := range s.Replaces {
					v.replaced[train] = true
				}
			}
			if v.named[s.Train] == nil {
				v.named[s.Train] = map[int64]int64{}
			}
			v.named[s.Train][s.Run] = max(v.named[s.Train][s.Run], s.Attempt)
		}
	}
	return v
}

func (v *trainView) readCommits(commits []TrainCommit) {
	known := map[string]TrainCommit{}
	conflicts := map[string]bool{}
	for _, c := range commits {
		if !trainFrom(v.source.Git, c.Producer) || !boardid.ValidRevision(c.Commit) {
			continue
		}
		if prev, seen := known[c.Commit]; seen && !(slices.Equal(prev.Parents, c.Parents) && maps.Equal(prev.Workflows, c.Workflows)) {
			conflicts[c.Commit] = true
		}
		known[c.Commit] = c
	}
	v.parents, v.children, v.workflow = map[string][]string{}, map[string][]string{}, map[string]string{}
	for id, c := range known {
		if conflicts[id] {
			continue
		}
		v.parents[id] = c.Parents
		v.workflow[id] = c.Workflows[v.source.Workflow]
		for _, parent := range c.Parents {
			v.children[parent] = append(v.children[parent], id)
		}
	}
}

func (v *trainView) readMain(project string, updates []TrainMain, bases []TrainBase) {
	var records []TrainMain
	for _, m := range updates {
		if trainFrom(v.source.Git, m.Producer) && m.Repo == project && v.source.MainRef != "" && m.Ref == v.source.MainRef {
			m.At = m.At.UTC()
			records = append(records, m)
		}
	}
	v.main = trainStream(records, func(m TrainMain) (int64, string, bool) {
		return m.Seq, m.ID, boardid.ValidSource(m.ID) && boardid.ValidRevision(m.Tip) && !m.At.IsZero()
	})
	tips := map[int64]string{}
	for _, e := range v.main {
		v.tip = ""
		if e.ok {
			v.tip = e.record.Tip
			tips[e.seq] = v.tip
		}
	}

	recorded := map[string]int64{}
	for _, b := range bases {
		if !trainFrom(v.source.Git, b.Producer) || b.Repo != project {
			continue
		}
		if prev, seen := recorded[b.Train]; seen && prev != b.Main {
			b.Main = 0
		}
		recorded[b.Train] = b.Main
	}
	v.bases = map[string]string{}
	for train, seq := range recorded {
		v.bases[train] = tips[seq]
	}
}

func (v *trainView) readRuns(project string, runs []TrainRun) {
	v.runs = map[int64]trainRunHistory{}
	for _, r := range runs {
		if !trainFrom(v.source.CI, r.Producer) || r.Repo != project || r.Run < 1 || r.Attempt < 1 {
			continue
		}
		r = normalTrainRun(r)
		run, seen := v.runs[r.Run]
		if !seen {
			run = trainRunHistory{workflow: r.Workflow, event: r.Event, head: r.Head, attempts: map[int64]TrainRun{}}
			v.runs[r.Run] = run
		} else if run.workflow != r.Workflow || run.event != r.Event || run.head != r.Head {
			// One run cannot have two identities, so this source is not reliable.
			v.runs = nil
			return
		}
		prev, seen := run.attempts[r.Attempt]
		switch {
		case !seen || trainRank(r.Status) > trainRank(prev.Status):
			run.attempts[r.Attempt] = r
		case prev.Status == trainCompleted && r.Status == trainCompleted && !reflect.DeepEqual(prev, r):
			prev.Status = trainConflict
			run.attempts[r.Attempt] = prev
		}
	}
}

func trainRank(status string) int {
	switch status {
	case trainRunning:
		return 0
	case trainCompleted:
		return 1
	}
	return 2
}

// normalTrainRun copies what it changes, so that equal reports compare equal.
func normalTrainRun(r TrainRun) TrainRun {
	switch r.Status {
	case "queued", "requested", "waiting", "pending", "in_progress":
		r.Status = trainRunning
	case trainCompleted:
	default:
		r.Status = trainConflict
	}
	r.CompletedAt = r.CompletedAt.UTC()
	r.Checks = append([]TrainCheck(nil), r.Checks...)
	slices.SortFunc(r.Checks, func(a, b TrainCheck) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.AppID, b.AppID), cmp.Compare(a.Head, b.Head), cmp.Compare(a.Conclusion, b.Conclusion))
	})
	return r
}

func trainWalk(edges map[string][]string, from ...string) map[string]bool {
	seen := map[string]bool{}
	for _, commit := range from {
		seen[commit] = true
	}
	for todo := slices.Clone(from); len(todo) > 0; {
		commit := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for _, next := range edges[commit] {
			if !seen[next] {
				seen[next] = true
				todo = append(todo, next)
			}
		}
	}
	return seen
}

// within reports whether Git proves that commit is in the history of from.
func (v *trainView) within(commit, from string) bool {
	return commit != "" && from != "" && v.history(from)[commit]
}

// history returns from and every commit that Git shows below it.
func (v *trainView) history(from string) map[string]bool {
	reached, seen := v.ancestors[from]
	if !seen {
		reached = trainWalk(v.parents, from)
		v.ancestors[from] = reached
	}
	return reached
}

// gaps returns the commits in the history of from, but not in that of base,
// whose parents are unknown. Any other commit could be hidden below them.
func (v *trainView) gaps(from, base string) (unknown []string) {
	for commit := range v.history(from) {
		if _, known := v.parents[commit]; !known && !v.within(commit, base) {
			unknown = append(unknown, commit)
		}
	}
	return unknown
}

// mayHide reports whether commit could be hidden below one of the gaps. It
// cannot be below a gap that it builds on itself. The walk is not kept, so that
// memory does not grow with the number of commits asked about.
func (v *trainView) mayHide(gaps []string, commit string) bool {
	if len(gaps) == 0 {
		return false
	}
	older := trainWalk(v.parents, commit)
	return slices.ContainsFunc(gaps, func(gap string) bool { return !older[gap] })
}

// obscured returns the commits that may hold the train without Git showing it,
// because the parents of a commit in their history are unknown. A gap in the
// train's own history does not count: it is older than the train.
func (v *trainView) obscured(train string) map[string]bool {
	var unknown []string
	for commit := range v.children {
		if _, known := v.parents[commit]; !known && !v.within(commit, train) {
			unknown = append(unknown, commit)
		}
	}
	return trainWalk(v.children, unknown...)
}

// landing finds the updates that brought the train into main. The last one is
// current while every later update is known and holds the train: a gap or a
// contradiction may hide its removal. For the same reason an update is a landing
// only if Git proves that the one before it did not hold the train. The number
// of walks through the commits does not depend on the number of updates.
func (v *trainView) landing(train string) trainLanding {
	if l, seen := v.landings[train]; seen {
		return l
	}
	holds := trainWalk(v.children, train)
	var obscured map[string]bool
	l := trainLanding{current: -1}
	for i, e := range v.main {
		follows := i > 0 && v.main[i-1].ok && e.seq == v.main[i-1].seq+1
		if !follows || !e.ok || !holds[e.record.Tip] {
			l.current, l.tested = -1, false
			continue
		}
		prev := v.main[i-1].record.Tip
		if holds[prev] {
			continue
		}
		// A commit inside the train is older and cannot hold it.
		inside := v.within(prev, train)
		if !inside {
			if obscured == nil {
				obscured = v.obscured(train)
			}
			if _, known := v.parents[prev]; !known || obscured[prev] {
				continue
			}
		}
		l.updates = append(l.updates, i)
		l.current, l.tested = i, inside
	}
	v.landings[train] = l
	return l
}

func (v *trainView) landingFacts(train string) []Fact {
	l := v.landing(train)
	facts := make([]Fact, 0, len(l.updates))
	for _, i := range l.updates {
		e := v.main[i]
		facts = append(facts, Fact{SourceKind: "merge", SourceID: e.record.ID, SourceVersion: e.seq,
			Subject: "train:" + train + ":main", Outcome: "merged", OccurredAt: e.record.At, Historical: i != l.current})
	}
	return facts
}

// fresh reports that main has nothing the train lacks, or that the train landed
// while that was so.
func (v *trainView) fresh(train string) bool {
	return v.within(v.tip, train) || v.landing(train).tested
}

// testable reports that the train stands on a recorded main commit and leaves
// the workflow as it is there: a changed workflow could check anything.
func (v *trainView) testable(train string) bool {
	if v.source.Workflow == "" || v.source.Event == "" || v.source.AppID < 1 || len(v.source.Required) == 0 {
		return false
	}
	base := v.bases[train]
	blob := v.workflow[base]
	return base != train && v.within(base, train) && boardid.ValidRevision(blob) && blob == v.workflow[train]
}

// tests reports whether a run is the configured test of exactly this train.
func (v *trainView) tests(run trainRunHistory, train string) bool {
	return run.head == train && run.workflow == v.source.Workflow && run.event == v.source.Event
}

// verdict reads the last attempt of the chosen run. Without a choice the run
// must be the only one that CI or any roster names for the train. A result
// older than an attempt that a roster named is not current.
func (v *trainView) verdict(train string, chosen int64) trainVerdict {
	if !v.testable(train) {
		return trainVerdict{}
	}
	now := trainVerdict{testable: true}
	if chosen == 0 {
		for id, run := range v.runs {
			if !v.tests(run, train) {
				continue
			}
			if chosen != 0 {
				return now
			}
			chosen = id
		}
		for id := range v.named[train] {
			if id != chosen {
				return now
			}
		}
	}
	run := v.runs[chosen]
	if !v.tests(run, train) {
		return now
	}
	var last int64
	for attempt := range run.attempts {
		last = max(last, attempt)
	}
	if last < v.named[train][chosen] {
		return now
	}
	if run.attempts[last].Status == trainRunning {
		now.state = trainRunning
		return now
	}
	outcome := v.outcome(run.attempts[last])
	if outcome == trainFailed || outcome == trainPassed && !v.replaced[train] && v.fresh(train) {
		now.state, now.run, now.attempt = outcome, chosen, last
	}
	return now
}

// checkFacts returns one fact per finished attempt of the train's runs. Only
// the one that the verdict names is current.
func (v *trainView) checkFacts(train string, now trainVerdict) (facts []Fact) {
	if !now.testable {
		return nil
	}
	var ids []int64
	for id, run := range v.runs {
		if v.tests(run, train) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		attempts := v.runs[id].attempts
		for _, attempt := range slices.Sorted(maps.Keys(attempts)) {
			run := attempts[attempt]
			current := id == now.run && attempt == now.attempt
			outcome := now.state
			if !current {
				outcome = v.outcome(run)
			}
			if outcome == "" {
				continue
			}
			facts = append(facts, Fact{SourceKind: "check", SourceID: fmt.Sprintf("actions/runs/%d/attempts/%d", id, attempt),
				SourceVersion: attempt, Subject: "train:" + train + ":checks", Outcome: outcome,
				OccurredAt: run.CompletedAt, Historical: !current})
		}
	}
	return facts
}

// outcome reads a finished attempt. It passed only if every check of the app
// passed, none was skipped and no required one is missing. An attempt that was
// cancelled, or whose run and checks disagree, has no outcome.
func (v *trainView) outcome(r TrainRun) string {
	if r.Status != trainCompleted || r.CompletedAt.IsZero() {
		return ""
	}
	clean, failed := true, false
	found := map[string]bool{}
	for _, c := range r.Checks {
		if c.AppID != v.source.AppID {
			continue
		}
		if c.Head != r.Head || c.Name == "" || found[c.Name] {
			return ""
		}
		found[c.Name] = true
		clean = clean && c.Conclusion == "success"
		failed = failed || c.Conclusion == "failure" || c.Conclusion == "timed_out"
	}
	for _, name := range v.source.Required {
		clean = clean && found[name]
	}
	switch r.Conclusion {
	case "success":
		if clean {
			return trainPassed
		}
	case "failure", "timed_out":
		if failed {
			return trainFailed
		}
	}
	return ""
}

func normalTrainSnapshot(s TrainSnapshot) TrainSnapshot {
	s.At = s.At.UTC()
	s.Members = append([]TrainMember(nil), s.Members...)
	slices.SortFunc(s.Members, func(a, b TrainMember) int {
		return cmp.Or(cmp.Compare(a.PR, b.PR), cmp.Compare(a.Head, b.Head), cmp.Compare(a.Via, b.Via))
	})
	s.Withdrawn = append([]TrainWithdrawal(nil), s.Withdrawn...)
	for i := range s.Withdrawn {
		s.Withdrawn[i].At = s.Withdrawn[i].At.UTC()
	}
	slices.SortFunc(s.Withdrawn, func(a, b TrainWithdrawal) int {
		return cmp.Or(cmp.Compare(a.PR, b.PR), cmp.Compare(a.Head, b.Head), a.At.Compare(b.At))
	})
	s.Replaces = append([]string(nil), s.Replaces...)
	slices.Sort(s.Replaces)
	return s
}

// validTrainSnapshot checks a snapshot on its own, without Git, CI or others.
func validTrainSnapshot(s TrainSnapshot) bool {
	if s.Schema != 1 || !boardid.ValidSource(s.ID) || !boardid.ValidRevision(s.Train) || !boardid.ValidRevision(s.Base) ||
		s.Base == s.Train || s.State == "" || s.Run < 1 || s.Attempt < 1 || s.At.IsZero() {
		return false
	}
	members := map[int]TrainMember{}
	for _, m := range s.Members {
		if _, seen := members[m.PR]; seen || m.PR < 1 || !boardid.ValidRevision(m.Head) {
			return false
		}
		members[m.PR] = m
	}
	for _, m := range s.Members {
		// Every via chain ends at a member that was merged itself.
		for steps := 0; m.Via != 0; steps++ {
			carrier, listed := members[m.Via]
			if !listed || steps == len(members) {
				return false
			}
			m = carrier
		}
	}
	for _, w := range s.Withdrawn {
		if w.PR < 1 || !boardid.ValidRevision(w.Head) || w.At.IsZero() || members[w.PR].Head == w.Head {
			return false
		}
	}
	for _, train := range s.Replaces {
		if !boardid.ValidRevision(train) || train == s.Train || train == s.After {
			return false
		}
	}
	if s.Split != nil && (!boardid.ValidSource(s.Split.ID) || s.Split.Of < 2 || len(s.Replaces) == 0) {
		return false
	}
	// A train that stands on another one has it as its base.
	return s.After == "" || s.After == s.Base
}

// trainSplitState describes one split by the latest roster of each train.
// children counts the open trains whose known roster carries it and that no
// roster may have replaced; an older roster does not show that they still do. It
// is broken if the rosters disagree about it, except those of trains that have
// ended or are known to be closed: a train closed before a gap may be open again.
// It is also broken if a train that does not count may be one more open child.
type trainSplitState struct {
	of       int
	replaces []string
	children int
	broken   bool
}

// trainRoster is the snapshot stream of one release.
type trainRoster struct {
	latest map[string]trainEntry[TrainSnapshot]
	// ended holds the trains that an undisputed roster replaces and that no later
	// one shows open again.
	ended map[string]bool
	// disputed holds the usable versions of contradictory rosters that may still
	// be true, as no later undisputed roster names or replaces their train. They
	// only withhold proof.
	disputed []TrainSnapshot
	splits   map[string]*trainSplitState
	// settled is the first number after the last gap or contradiction. An older
	// snapshot may have been replaced by what is missing.
	settled  int64
	verdicts map[string]trainVerdict
}

func newTrainRoster(v *trainView, release string) *trainRoster {
	r := &trainRoster{latest: map[string]trainEntry[TrainSnapshot]{}, ended: map[string]bool{},
		splits: map[string]*trainSplitState{}, settled: math.MaxInt64, verdicts: map[string]trainVerdict{}}
	if release == "" {
		return r
	}
	var records []TrainSnapshot
	for _, s := range v.snapshots {
		if s.Release != "" && s.Release != release {
			continue
		}
		records = append(records, s)
		if s.Release != records[0].Release {
			// Two streams with their own numbers cannot be put in one order.
			return r
		}
	}
	stream := trainStream(records, func(s TrainSnapshot) (int64, string, bool) {
		return s.Seq, s.ID, validTrainSnapshot(s)
	})
	for i := len(stream) - 1; i >= 0 && stream[i].ok; i-- {
		if i < len(stream)-1 && stream[i+1].seq != stream[i].seq+1 {
			break
		}
		r.settled = stream[i].seq
	}
	contradicted := map[int64]bool{}
	// decided is the last undisputed number that names or replaces a train.
	decided := map[string]int64{}
	for _, e := range stream {
		if !e.ok {
			contradicted[e.seq] = true
			continue
		}
		r.latest[e.record.Train] = e
		decided[e.record.Train] = e.seq
		if e.record.State == "open" {
			delete(r.ended, e.record.Train)
		}
		for _, train := range e.record.Replaces {
			r.ended[train] = true
			decided[train] = e.seq
		}
	}
	r.disputed = slices.DeleteFunc(records, func(s TrainSnapshot) bool {
		return !contradicted[s.Seq] || s.Seq < decided[s.Train] || !validTrainSnapshot(s)
	})
	for _, e := range r.latest {
		s := e.record
		settled := e.seq >= r.settled
		if s.Split == nil || r.ended[s.Train] || settled && s.State != "open" {
			continue
		}
		r.addToSplit(s, settled && !v.replaced[s.Train])
	}
	for _, s := range r.disputed {
		// A version that closes its train is harmless if nothing is missing or
		// disputed after it.
		if s.Split == nil || s.State != "open" && s.Seq == r.settled-1 {
			continue
		}
		r.addToSplit(s, false)
	}
	return r
}

// addToSplit adds what a roster says about its split. child reports that its
// train is known to be a live child, not only possibly one.
func (r *trainRoster) addToSplit(s TrainSnapshot, child bool) {
	split := r.splits[s.Split.ID]
	if split == nil {
		split = &trainSplitState{of: s.Split.Of, replaces: s.Replaces}
		r.splits[s.Split.ID] = split
	}
	if split.of != s.Split.Of || !slices.Equal(split.replaces, s.Replaces) {
		split.broken = true
	}
	if child {
		split.children++
	} else if s.State == "open" {
		split.broken = true
	}
}

// known returns the last snapshot of a train if nothing is missing after it.
func (r *trainRoster) known(train string) (TrainSnapshot, bool) {
	e, ok := r.latest[train]
	return e.record, ok && e.seq >= r.settled
}

// verdict returns what the checks of a train say now, using the run that its
// roster names if that is known.
func (r *trainRoster) verdict(v *trainView, train string) trainVerdict {
	now, seen := r.verdicts[train]
	if !seen {
		var run int64
		if s, ok := r.known(train); ok {
			run = s.Run
		}
		now = v.verdict(train, run)
		r.verdicts[train] = now
	}
	return now
}

// active reports whether the train's roster holds now: it is open, not replaced,
// complete, true in Git, and its test is running or passed on a current main.
// above holds the trains that stand on this one.
func (r *trainRoster) active(v *trainView, train string, above map[string]bool) bool {
	s, ok := r.known(train)
	if !ok || above[train] || v.replaced[train] || s.State != "open" || len(s.Members) == 0 {
		return false
	}
	if s.Split != nil {
		if split := r.splits[s.Split.ID]; split.broken || split.children != split.of {
			return false
		}
	}
	if s.After == "" && s.Base != v.bases[train] || !v.within(s.Base, train) {
		return false
	}
	if !r.membersHold(v, s) {
		return false
	}
	state := r.verdict(v, train).state
	if state != trainPassed && (state != trainRunning || !v.fresh(train)) {
		return false
	}
	if s.After == "" {
		return true
	}
	above[train] = true
	return r.active(v, s.After, above)
}

// membersHold compares a roster with Git and with the other trains that are or
// may be open. The train brought in a member only if Git proves that its base
// did not hold it.
func (r *trainRoster) membersHold(v *trainView, s TrainSnapshot) bool {
	heads := map[int]string{}
	for _, m := range s.Members {
		heads[m.PR] = m.Head
	}
	baseGaps := v.gaps(s.Base, "")
	for _, m := range s.Members {
		if !v.within(m.Head, s.Train) || m.Via != 0 && !v.within(m.Head, heads[m.Via]) {
			return false
		}
		if v.within(m.Head, s.Base) || v.mayHide(baseGaps, m.Head) {
			return false
		}
	}
	var gaps []string
	if len(s.Withdrawn) > 0 {
		gaps = v.gaps(s.Train, s.Base)
	}
	for _, w := range s.Withdrawn {
		// Git must prove that the train ships a withdrawn head only if the pull
		// request is listed again with a head that builds on it. A train does not
		// ship its base.
		if v.within(w.Head, s.Base) {
			continue
		}
		relisted := heads[w.PR]
		if v.within(w.Head, s.Train) {
			if !v.within(w.Head, relisted) {
				return false
			}
			continue
		}
		// What a gap below the relisted head hides, that head builds on.
		var elsewhere []string
		for _, gap := range gaps {
			if !v.within(gap, relisted) {
				elsewhere = append(elsewhere, gap)
			}
		}
		if v.mayHide(elsewhere, w.Head) {
			return false
		}
	}
	overlaps := func(other TrainSnapshot) bool {
		return other.Train != s.Train && other.State == "open" && slices.ContainsFunc(other.Members, func(m TrainMember) bool {
			_, both := heads[m.PR]
			return both
		})
	}
	for train, other := range r.latest {
		if !r.ended[train] && overlaps(other.record) {
			return false
		}
	}
	return !slices.ContainsFunc(r.disputed, overlaps)
}
