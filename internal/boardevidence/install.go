package boardevidence

import (
	"cmp"
	"regexp"
	"slices"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardid"
)

var installArtifact = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// InstallHistory holds the complete installer and verifier logs of one
// repository, each from its first receipt and including other releases: any
// later installation at a destination ends an earlier one. The reader pins and
// authenticates both logs. Receipts may be repeated or out of order.
type InstallHistory struct {
	Release InstallRelease
	// Installer and Verifier are the configured producer identities. They must
	// differ, or nothing counts as verified.
	Installer, Verifier string
	// Installations holds the kinds installed, rolled_back and withdrawn;
	// Verifications holds verified and withdrawn.
	Installations, Verifications []InstallReceipt
}

// InstallRelease says which installer runs belong to a target. It comes from
// the delivery record, not from the receipts it is compared with.
type InstallRelease struct {
	Target        Target
	Repo, Release string
	// Tree is the git tree of Target.Revision.
	Tree string
	// Attempts are the installer's attempt IDs for this target. A receipt of
	// any other attempt can end an installation but never prove one.
	Attempts []string
}

// InstallReceipt is one event in an installer or verifier log.
type InstallReceipt struct {
	Producer, ID string
	// Seq counts from 1 without gaps per producer, component and destination.
	Seq                          int64
	Kind                         string
	Repo, Component, Destination string
	// Release, Revision, Tree and Artifact name what the destination runs after
	// the event; for a rollback that is the restored installation. Attempt is
	// the installer run, in a verification the one that was verified.
	Release, Attempt, Revision, Tree, Artifact string
	// Replaces is the previous event with the same producer, component and
	// destination; empty only in the first.
	Replaces string
	// Restores is the earlier installer event that a rollback brings back.
	Restores string
	// Verifies is the installer event that a verification examined.
	Verifies string
	At       time.Time
}

type installSlot struct{ component, destination string }

// installChain is the part of a slot's log before its first gap or
// contradiction. Unless it is complete, the slot's present state is unknown.
type installChain struct {
	events   []InstallReceipt
	complete bool
}

// InstallFacts returns the installation, rollback and verification facts about
// t, sorted by subject and version. The last installer event at a destination
// decides its state: only that event, and a verification of exactly that event,
// can be current. Unusable input leaves the state unknown, with no current fact.
// So does a verification of an installer event that is not in the log, even if
// that verification is itself unusable as proof.
//
// A rollback counts as rolled_back for the release it removes and as installed
// for the release it restores, which then needs a new verification. If both are
// t, it counts as rolled_back only.
func InstallFacts(t Target, h InstallHistory) []Fact {
	if h.Release.Target != t || h.Release.Repo != t.Project || !boardid.ValidProject(t.Project) || !boardid.Valid(t.Attempt) ||
		!boardid.ValidRevision(t.Revision) || t.Epoch < 1 || !identifier.MatchString(h.Installer) {
		return nil
	}
	installations := installChains(h.Release.Repo, h.Installer, h.Installations, "installed", "rolled_back", "withdrawn")
	var verifications map[installSlot]installChain
	var behind map[installSlot]bool
	if identifier.MatchString(h.Verifier) && h.Verifier != h.Installer {
		behind = installsBehind(h)
		verifications = installChains(h.Release.Repo, h.Verifier, h.Verifications, "verified", "withdrawn")
	}
	var facts []Fact
	for slot, chain := range installations {
		chain.complete = chain.complete && !behind[slot] && !behind[installSlot{}]
		facts = append(facts, installSlotFacts(h.Release, slot, chain, verifications[slot])...)
	}
	slices.SortFunc(facts, func(a, b Fact) int {
		return cmp.Or(cmp.Compare(a.Subject, b.Subject), cmp.Compare(a.SourceVersion, b.SourceVersion))
	})
	return facts
}

// installChains checks one producer's log and splits it by slot. A receipt that
// cannot be assigned to a slot could concern any of them, so it discards all.
func installChains(repo, producer string, receipts []InstallReceipt, kinds ...string) map[installSlot]installChain {
	first := map[string]InstallReceipt{}
	reused := map[string]bool{}
	slots := map[installSlot][]InstallReceipt{}
	for _, r := range receipts {
		if r.Repo != repo || r.Producer != producer || !identifier.MatchString(r.Component) || !identifier.MatchString(r.Destination) {
			return nil
		}
		r.At = r.At.Round(0).UTC() // comparable with ==
		if earlier, ok := first[r.ID]; !ok {
			first[r.ID] = r
		} else if earlier == r {
			continue
		} else {
			reused[r.ID] = true
		}
		slot := installSlot{r.Component, r.Destination}
		slots[slot] = append(slots[slot], r)
	}
	chains := make(map[installSlot]installChain, len(slots))
	for slot, events := range slots {
		slices.SortStableFunc(events, func(a, b InstallReceipt) int { return cmp.Compare(a.Seq, b.Seq) })
		usable, previous := 0, ""
		for i, r := range events {
			if r.Seq != int64(i)+1 || i+1 < len(events) && events[i+1].Seq == r.Seq || reused[r.ID] ||
				r.Replaces != previous || !slices.Contains(kinds, r.Kind) || !validInstallReceipt(r) {
				break
			}
			usable, previous = i+1, r.ID
		}
		chains[slot] = installChain{events[:usable], usable == len(events)}
	}
	return chains
}

// installsBehind returns the slots whose installer log lacks an event that the
// verifier names. It reads every receipt of the verifier, not only the usable
// chains: a gap or contradiction there voids the proof, not the reference. The
// zero slot stands for a missing event whose slot is unknown, so it concerns all.
func installsBehind(h InstallHistory) map[installSlot]bool {
	slots := make(map[string]installSlot, len(h.Installations))
	for _, r := range h.Installations {
		slots[r.ID] = installSlot{r.Component, r.Destination}
	}
	behind := map[installSlot]bool{}
	for _, v := range h.Verifications {
		if v.Repo != h.Release.Repo || v.Producer != h.Verifier || v.Kind != "verified" || v.Verifies == "" {
			continue
		}
		slot := installSlot{v.Component, v.Destination}
		at, known := slots[v.Verifies]
		if !identifier.MatchString(v.Component) || !identifier.MatchString(v.Destination) {
			if !known {
				behind[installSlot{}] = true
			}
		} else if !known || at != slot {
			behind[slot] = true
		}
	}
	return behind
}

func validInstallReceipt(r InstallReceipt) bool {
	return boardid.ValidSource(r.ID) && !r.At.IsZero() &&
		identifier.MatchString(r.Release) && identifier.MatchString(r.Attempt) &&
		boardid.ValidRevision(r.Revision) && boardid.ValidRevision(r.Tree) && installArtifact.MatchString(r.Artifact) &&
		(r.Kind == "withdrawn" ||
			(r.Restores != "") == (r.Kind == "rolled_back") && (r.Verifies != "") == (r.Kind == "verified"))
}

// installOrigins returns, for each event, the installed receipt whose content
// is in place after it, or a zero receipt after a withdrawal. It cuts the chain
// before a rollback that does not match what it restores.
func installOrigins(chain *installChain) []InstallReceipt {
	restorable := map[string]InstallReceipt{}
	origins := make([]InstallReceipt, 0, len(chain.events))
	for i, r := range chain.events {
		origin := r
		switch r.Kind {
		case "rolled_back":
			var ok bool
			origin, ok = restorable[r.Restores]
			if !ok || r.Restores == r.Replaces || !sameInstalled(r, origin) {
				chain.events, chain.complete = chain.events[:i], false
				return origins
			}
		case "withdrawn":
			delete(restorable, r.Replaces)
			origins = append(origins, InstallReceipt{})
			continue
		}
		restorable[r.ID] = origin
		origins = append(origins, origin)
	}
	return origins
}

func installSlotFacts(release InstallRelease, slot installSlot, installs, verifies installChain) []Fact {
	origins := installOrigins(&installs)
	index := make(map[string]int, len(installs.events))
	for i, r := range installs.events {
		index[r.ID] = i
	}
	name := slot.component + "@" + slot.destination
	var facts []Fact
	installed := make([]bool, len(installs.events))
	for i, r := range installs.events {
		kind, outcome := "install", "installed"
		switch {
		case r.Kind == "rolled_back" && release.owns(origins[i-1]):
			kind, outcome = "rollback", "rolled_back"
		case release.owns(origins[i]):
			installed[i] = true
		default:
			continue
		}
		facts = append(facts, installFact(r, kind, "deploy:"+name, outcome, installs.complete && i == len(installs.events)-1))
	}
	for i, v := range verifies.events {
		if v.Kind != "verified" {
			continue
		}
		at, ok := index[v.Verifies]
		if !ok || !installed[at] {
			continue
		}
		r := installs.events[at]
		if !sameInstalled(v, r) || v.Attempt != r.Attempt || v.At.Before(r.At) {
			continue
		}
		facts = append(facts, installFact(v, "verification", "verify:"+name, "verified",
			installs.complete && at == len(installs.events)-1 && verifies.complete && i == len(verifies.events)-1))
	}
	return facts
}

func (r InstallRelease) owns(origin InstallReceipt) bool {
	return origin.Release == r.Release && origin.Revision == r.Target.Revision && origin.Tree == r.Tree &&
		slices.Contains(r.Attempts, origin.Attempt)
}

func sameInstalled(a, b InstallReceipt) bool {
	return a.Release == b.Release && a.Revision == b.Revision && a.Tree == b.Tree && a.Artifact == b.Artifact
}

func installFact(r InstallReceipt, kind, subject, outcome string, current bool) Fact {
	return Fact{SourceKind: kind, SourceID: r.ID, SourceVersion: r.Seq, Subject: subject, Outcome: outcome,
		OccurredAt: r.At, Historical: !current}
}
