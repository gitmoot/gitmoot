package boardevidence

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardid"
	"github.com/gitmoot/gitmoot/internal/github"
)

// Snapshot is an authenticated local cut, never deserialized from a post.
// Position orders complete cuts of this target, not individual events. The
// reader must include intervening history even after a restart. Incomplete
// cuts carry only the high-water mark, never a partial success.
type Snapshot struct {
	Target   Target
	Position int64
	Complete bool
	Train    TrainHistory
	Install  InstallHistory
	Pulls    []Pull
}

// Pull is the result of an existing single-PR GitHub read, with the repository
// from the request (which need not be the repository of the head branch).
type Pull struct {
	Repo string
	PR   github.PullRequest
}

// Facts exposes no PR result without a current authoritative roster. A merge
// identifies the PR head and the actual resulting commit, never a synthetic
// test merge. The GitHub response is not a source of installation evidence.
// The last map distinguishes no merge assertion from an inconsistent one
// (present with a zero Fact), which cannot establish a pre-merge boundary.
func (s Snapshot) Facts() ([]Fact, map[int]string, map[int]Fact) {
	if !s.Complete || s.Position < 1 || s.Target.Epoch < 1 {
		return nil, nil, nil
	}
	facts, members := TrainFacts(s.Target, s.Train)
	facts = append(facts, InstallFacts(s.Target, s.Install)...)
	merged := make(map[int]Fact)
	for _, p := range s.Pulls {
		pr := p.PR
		n := int(pr.Number)
		if !strings.EqualFold(p.Repo, s.Target.Project) || members[n] == "" || !pr.Merged {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, pr.MergedAt)
		var f Fact
		// Another merged head contradicts the roster even if a second
		// observation matches it. Neither can establish a cutoff.
		if pr.HeadSHA == members[n] && err == nil && !at.IsZero() && pr.State == "closed" && boardid.ValidRevision(pr.MergeSHA) {
			f = Fact{SourceKind: "merge", SourceID: fmt.Sprintf("pull/%d/merge/%s", n, pr.MergeSHA),
				SourceVersion: 1, Subject: fmt.Sprintf("pr:%d:%s:merge", n, pr.HeadSHA), Outcome: "merged", OccurredAt: at.UTC()}
		}
		if prior, ok := merged[n]; ok && prior != f {
			f = Fact{}
		}
		merged[n] = f
	}
	for _, n := range slices.Sorted(maps.Keys(merged)) {
		if f := merged[n]; f.Outcome != "" {
			facts = append(facts, f)
		}
	}
	return facts, members, merged
}
