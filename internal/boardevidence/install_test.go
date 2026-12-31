package boardevidence

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	installTestTarget = Target{Project: "demo/repo", Attempt: "b7", Revision: strings.Repeat("a", 40), Epoch: 1}
	installTestStart  = time.Date(2030, 1, 2, 10, 0, 0, 0, time.UTC)
)

// installTestHistory binds release r1 and the installer attempts a1 and a2 to
// the target. Release r0 and later attempts belong to other work.
func installTestHistory(installations, verifications []InstallReceipt) InstallHistory {
	return InstallHistory{
		Release: InstallRelease{Target: installTestTarget, Repo: "demo/repo", Release: "r1",
			Tree: strings.Repeat("c", 40), Attempts: []string{"a1", "a2"}},
		Installer: "demo-installer", Verifier: "demo-verifier",
		Installations: installations, Verifications: verifications,
	}
}

func installTestEvent(kind string, seq int, release string) InstallReceipt {
	r := InstallReceipt{Producer: "demo-installer", ID: fmt.Sprintf("e%d", seq), Seq: int64(seq), Kind: kind,
		Repo: "demo/repo", Component: "web", Destination: "d1", Release: release, Attempt: fmt.Sprintf("a%d", seq),
		Revision: strings.Repeat("b", 40), Tree: strings.Repeat("d", 40), Artifact: "sha256:" + strings.Repeat("0", 64),
		At: installTestStart.Add(time.Duration(seq) * time.Hour)}
	if release == "r1" {
		r.Revision, r.Tree, r.Artifact = strings.Repeat("a", 40), strings.Repeat("c", 40), "sha256:"+strings.Repeat("1", 64)
	}
	if seq > 1 {
		r.Replaces = fmt.Sprintf("e%d", seq-1)
	}
	return r
}

func installTestRollback(seq int, to string, release string) InstallReceipt {
	r := installTestEvent("rolled_back", seq, release)
	r.Restores = to
	return r
}

func installTestVerification(kind string, seq int, of InstallReceipt) InstallReceipt {
	r := of
	r.Producer, r.ID, r.Seq, r.Kind = "demo-verifier", fmt.Sprintf("v%d", seq), int64(seq), kind
	r.Replaces, r.Restores, r.Verifies = "", "", of.ID
	r.At = of.At.Add(time.Minute)
	if seq > 1 {
		r.Replaces = fmt.Sprintf("v%d", seq-1)
	}
	return r
}

func installTestEdit(r InstallReceipt, edit func(*InstallReceipt)) InstallReceipt {
	edit(&r)
	return r
}

func installTestLines(facts []Fact) []string {
	var lines []string
	for _, f := range facts {
		line := fmt.Sprintf("%s %s %d %s/%s", f.Subject, f.SourceID, f.SourceVersion, f.SourceKind, f.Outcome)
		if f.Historical {
			line += " old"
		}
		lines = append(lines, line)
	}
	return lines
}

func TestBoardInstallFactsFollowTheDestination(t *testing.T) {
	other1, new1 := installTestEvent("installed", 1, "r0"), installTestEvent("installed", 1, "r1")
	other2, new2 := installTestEvent("installed", 2, "r0"), installTestEvent("installed", 2, "r1")
	verify := func(of InstallReceipt) InstallReceipt { return installTestVerification("verified", 1, of) }
	restored := installTestRollback(3, "e1", "r1")
	rebuilt := installTestEdit(new2, func(r *InstallReceipt) { r.Artifact = "sha256:" + strings.Repeat("2", 64) })
	db := func(r InstallReceipt) InstallReceipt {
		return installTestEdit(r, func(r *InstallReceipt) {
			r.Component, r.ID = "db", "db-"+r.ID
			if r.Replaces != "" {
				r.Replaces = "db-" + r.Replaces
			}
		})
	}
	const (
		installedNow  = "deploy:web@d1 e2 2 install/installed"
		installedOnce = installedNow + " old"
		verifiedNow   = "verify:web@d1 v1 1 verification/verified"
		verifiedOnce  = verifiedNow + " old"
		firstOnce     = "deploy:web@d1 e1 1 install/installed old"
	)
	for name, tc := range map[string]struct {
		installations, verifications []InstallReceipt
		want                         []string
	}{
		"installed is not verified": {[]InstallReceipt{other1, new2}, nil, []string{installedNow}},
		"independently verified":    {[]InstallReceipt{other1, new2}, []InstallReceipt{verify(new2)}, []string{installedNow, verifiedNow}},
		"retry needs a new verification": {[]InstallReceipt{new1, new2}, []InstallReceipt{verify(new1)},
			[]string{firstOnce, installedNow, verifiedOnce}},
		"same release installed by another attempt": {[]InstallReceipt{other1, new2, installTestEvent("installed", 3, "r1")},
			[]InstallReceipt{verify(new2)}, []string{installedOnce, verifiedOnce}},
		"rolled back": {[]InstallReceipt{other1, new2, installTestRollback(3, "e1", "r0")}, []InstallReceipt{verify(new2)},
			[]string{installedOnce, "deploy:web@d1 e3 3 rollback/rolled_back", verifiedOnce}},
		"replaced after rollback": {[]InstallReceipt{other1, new2, installTestRollback(3, "e1", "r0"), installTestEvent("installed", 4, "r0")}, nil,
			[]string{installedOnce, "deploy:web@d1 e3 3 rollback/rolled_back old"}},
		"restored, old verification": {[]InstallReceipt{new1, other2, restored}, []InstallReceipt{verify(new1)},
			[]string{firstOnce, "deploy:web@d1 e3 3 install/installed", verifiedOnce}},
		"restored and verified again": {[]InstallReceipt{new1, other2, restored},
			[]InstallReceipt{verify(new1), installTestVerification("verified", 2, restored)},
			[]string{firstOnce, "deploy:web@d1 e3 3 install/installed", verifiedOnce, "verify:web@d1 v2 2 verification/verified"}},
		"restored through an earlier rollback": {[]InstallReceipt{new1, other2, restored, installTestEvent("installed", 4, "r0"),
			installTestRollback(5, "e3", "r1")}, nil,
			[]string{firstOnce, "deploy:web@d1 e3 3 install/installed old", "deploy:web@d1 e5 5 install/installed"}},
		"restored after a withdrawal": {[]InstallReceipt{new1, other2, installTestEvent("withdrawn", 3, "r0"),
			installTestRollback(4, "e1", "r1")}, nil,
			[]string{firstOnce, "deploy:web@d1 e4 4 install/installed"}},
		"rolled back to an earlier build of the target": {[]InstallReceipt{new1, rebuilt, restored}, []InstallReceipt{verify(restored)},
			[]string{firstOnce, installedOnce, "deploy:web@d1 e3 3 rollback/rolled_back"}},
		"rollback content differs from what it restores": {[]InstallReceipt{new1, other2, installTestEdit(restored, func(r *InstallReceipt) {
			r.Artifact = other2.Artifact
		})}, nil, []string{firstOnce}},
		"rollback to a withdrawn installation": {[]InstallReceipt{new1, installTestEvent("withdrawn", 2, "r1"), restored}, nil, []string{firstOnce}},
		"installation withdrawn": {[]InstallReceipt{other1, new2, installTestEvent("withdrawn", 3, "r1")}, []InstallReceipt{verify(new2)},
			[]string{installedOnce, verifiedOnce}},
		"verification withdrawn": {[]InstallReceipt{other1, new2},
			[]InstallReceipt{verify(new2), installTestVerification("withdrawn", 2, new2)}, []string{installedNow, verifiedOnce}},
		"late and repeated receipts": {[]InstallReceipt{new2, other1, installTestEdit(new2, func(r *InstallReceipt) {
			r.At = r.At.In(time.FixedZone("demo", 3600))
		})}, []InstallReceipt{verify(new2), verify(new2)}, []string{installedNow, verifiedNow}},
		"missing receipt": {[]InstallReceipt{other1, new2, installTestEvent("installed", 4, "r1")}, []InstallReceipt{verify(new2)},
			[]string{installedOnce, verifiedOnce}},
		"missing verification receipt": {[]InstallReceipt{other1, new2}, []InstallReceipt{verify(new2), installTestVerification("verified", 3, new2)},
			[]string{installedNow, verifiedOnce}},
		"two events with one number": {[]InstallReceipt{new1, new2, installTestEdit(other2, func(r *InstallReceipt) { r.ID = "e2b" })}, nil,
			[]string{firstOnce}},
		"one ID for two events": {[]InstallReceipt{new1, installTestEdit(new2, func(r *InstallReceipt) { r.ID = "e1" })}, nil, nil},
		"replaces an unknown event": {[]InstallReceipt{new1, installTestEdit(new2, func(r *InstallReceipt) { r.Replaces = "e9" })}, nil,
			[]string{firstOnce}},
		"unsupported kind": {[]InstallReceipt{new1, installTestEvent("paused", 2, "r1")}, nil, []string{firstOnce}},
		"installer log behind the verifier": {[]InstallReceipt{other1, new2}, []InstallReceipt{verify(installTestEvent("installed", 3, "r0"))},
			[]string{installedOnce}},
		"gap in one component": {[]InstallReceipt{other1, new2, db(new1), db(installTestEvent("installed", 3, "r1"))}, nil,
			[]string{"deploy:db@d1 db-e1 1 install/installed old", installedNow}},
		"receipt for an unknown component": {[]InstallReceipt{other1, new2, installTestEdit(new1, func(r *InstallReceipt) {
			r.ID, r.Component = "x1", ""
		})}, nil, nil},
		"verified without installation": {nil, []InstallReceipt{verify(new1)}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got := installTestLines(InstallFacts(installTestTarget, installTestHistory(tc.installations, tc.verifications)))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// The verifier can prove that the installer log is behind even when its own log
// is too damaged to prove a verification.
func TestBoardInstallFactsVerifierGapAheadOfInstaller(t *testing.T) {
	first := installTestEvent("installed", 1, "r1")
	next, retry := installTestEvent("installed", 2, "r0"), installTestEvent("installed", 2, "r1")
	verify := func(seq int, of InstallReceipt) InstallReceipt { return installTestVerification("verified", seq, of) }
	edit := func(r InstallReceipt, id string, change func(*InstallReceipt)) InstallReceipt {
		r.ID = id
		return installTestEdit(r, change)
	}
	move := func(r InstallReceipt, component, destination string) InstallReceipt {
		return installTestEdit(r, func(r *InstallReceipt) {
			r.Component, r.Destination = component, destination
			for _, id := range []*string{&r.ID, &r.Replaces, &r.Verifies} {
				if *id != "" {
					*id = component + "-" + destination + "-" + *id
				}
			}
		})
	}
	noComponent := func(r *InstallReceipt) { r.Component = "" }
	const (
		installedNow  = "deploy:web@d1 e1 1 install/installed"
		installedOnce = installedNow + " old"
		verifiedOnce  = "verify:web@d1 v1 1 verification/verified old"
	)
	for name, tc := range map[string]struct {
		installations, verifications []InstallReceipt
		want                         []string
	}{
		"missing installation named after a gap": {[]InstallReceipt{first}, []InstallReceipt{verify(1, first), verify(3, next)},
			[]string{installedOnce, verifiedOnce}},
		"missing installation named without earlier receipts": {[]InstallReceipt{first}, []InstallReceipt{verify(3, next)},
			[]string{installedOnce}},
		"missing installation named in a contradiction": {[]InstallReceipt{first},
			[]InstallReceipt{verify(1, first), verify(2, first), edit(verify(2, next), "v2b", func(*InstallReceipt) {})},
			[]string{installedOnce, verifiedOnce}},
		"missing installation named beside an unusable receipt": {[]InstallReceipt{first},
			[]InstallReceipt{verify(1, first), verify(2, next), edit(verify(1, first), "x1", noComponent)}, []string{installedOnce}},
		"missing installation named for an unknown component": {[]InstallReceipt{first},
			[]InstallReceipt{verify(1, first), edit(verify(1, next), "x1", noComponent)}, []string{installedOnce}},
		"each destination on its own": {
			[]InstallReceipt{first, move(first, "web", "d2"), move(first, "db", "d1")},
			[]InstallReceipt{verify(1, first), verify(3, next),
				move(verify(1, first), "web", "d2"), move(verify(3, next), "web", "d2"), move(verify(1, first), "db", "d1")},
			[]string{"deploy:db@d1 db-d1-e1 1 install/installed", installedOnce, "deploy:web@d2 web-d2-e1 1 install/installed old",
				"verify:db@d1 db-d1-v1 1 verification/verified", verifiedOnce, "verify:web@d2 web-d2-v1 1 verification/verified old"}},

		// Controls: these say nothing about a missing installation.
		"known installation named after a gap": {[]InstallReceipt{first}, []InstallReceipt{verify(1, first), verify(3, first)},
			[]string{installedNow, verifiedOnce}},
		"withdrawal after a gap": {[]InstallReceipt{first},
			[]InstallReceipt{verify(1, first), installTestVerification("withdrawn", 3, next)}, []string{installedNow, verifiedOnce}},
		"missing installation named by another producer": {[]InstallReceipt{first},
			[]InstallReceipt{edit(verify(1, next), "x1", func(r *InstallReceipt) { r.Producer = "demo-writer" })}, []string{installedNow}},
		"known installation named for an unknown component": {[]InstallReceipt{first},
			[]InstallReceipt{edit(verify(1, first), "x1", noComponent)}, []string{installedNow}},
		"both logs complete": {[]InstallReceipt{first, retry}, []InstallReceipt{verify(1, first), verify(2, first), verify(3, retry)},
			[]string{installedOnce, "deploy:web@d1 e2 2 install/installed", verifiedOnce,
				"verify:web@d1 v2 2 verification/verified old", "verify:web@d1 v3 3 verification/verified"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := installTestLines(InstallFacts(installTestTarget, installTestHistory(tc.installations, tc.verifications)))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// A verifier receipt that lacks part of its slot still contradicts the installer
// log if the event it names is known to be somewhere else.
func TestBoardInstallFactsVerifierPartialSlot(t *testing.T) {
	at := func(component, destination string) InstallReceipt {
		return installTestEdit(installTestEvent("installed", 1, "r1"), func(r *InstallReceipt) {
			r.ID, r.Component, r.Destination = component+"-"+destination, component, destination
		})
	}
	shared := func(r InstallReceipt) InstallReceipt {
		return installTestEdit(r, func(r *InstallReceipt) { r.ID = "shared" })
	}
	everywhere := []InstallReceipt{at("web", "d1"), at("web", "d2"), at("db", "d1"), at("db", "d2")}
	for name, tc := range map[string]struct {
		installations          []InstallReceipt
		component, destination string
		verifies               string
		want                   []string // slots with a current installation
	}{
		"event of another component, no destination":       {everywhere, "web", "", "db-d2", []string{"db@d1", "db@d2"}},
		"event of another component, unusable destination": {everywhere, "web", "d 1", "db-d2", []string{"db@d1", "db@d2"}},
		"event of another destination, no component":       {everywhere, "", "d1", "db-d2", []string{"db@d2", "web@d2"}},

		// Controls.
		"event of the same component":   {everywhere, "web", "", "web-d2", []string{"db@d1", "db@d2", "web@d1", "web@d2"}},
		"event of the same destination": {everywhere, "", "d1", "db-d1", []string{"db@d1", "db@d2", "web@d1", "web@d2"}},
		"known event, no slot":          {everywhere, "", "", "db-d2", []string{"db@d1", "db@d2", "web@d1", "web@d2"}},
		"missing event":                 {everywhere, "web", "", "web-d3", nil},
		"one ID in two slots, one of which matches": {[]InstallReceipt{at("web", "d1"), shared(at("web", "d2")), shared(at("db", "d2"))},
			"web", "", "shared", []string{"web@d1"}},
	} {
		t.Run(name, func(t *testing.T) {
			v := installTestEdit(installTestVerification("verified", 1, at("web", "d1")), func(r *InstallReceipt) {
				r.Component, r.Destination, r.Verifies = tc.component, tc.destination, tc.verifies
			})
			reversed := slices.Clone(tc.installations)
			slices.Reverse(reversed)
			for _, installations := range [][]InstallReceipt{tc.installations, reversed} {
				var got []string
				for _, f := range InstallFacts(installTestTarget, installTestHistory(installations, []InstallReceipt{v})) {
					if !f.Historical {
						got = append(got, strings.TrimPrefix(f.Subject, "deploy:"))
					}
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("current installations: got %q, want %q", got, tc.want)
				}
			}
		})
	}
}

// Whoever compares facts must see that a receipt changed under the same event
// ID, even where the outcome is the same.
func TestBoardInstallFactsShowChangedReceipts(t *testing.T) {
	facts := func(edit func(*InstallReceipt)) []Fact {
		install := installTestEvent("installed", 1, "r1")
		verification := installTestVerification("verified", 1, install)
		edit(&install)
		edit(&verification)
		return InstallFacts(installTestTarget, installTestHistory([]InstallReceipt{install}, []InstallReceipt{verification}))
	}
	original := facts(func(*InstallReceipt) {})
	for name, tc := range map[string]struct {
		edit func(*InstallReceipt)
		same bool
	}{
		"another artifact": {func(r *InstallReceipt) { r.Artifact = "sha256:" + strings.Repeat("2", 64) }, false},
		"another attempt":  {func(r *InstallReceipt) { r.Attempt = "a2" }, false},
		"same time in another zone": {func(r *InstallReceipt) {
			r.At = r.At.In(time.FixedZone("demo", 3600))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			got := facts(tc.edit)
			if !slices.Equal(installTestLines(got), installTestLines(original)) || len(got) != 2 {
				t.Fatalf("got %+v\nwant the outcomes of %+v", got, original)
			}
			for i := range got {
				if (got[i] == original[i]) != tc.same {
					t.Errorf("%s: equal facts = %t, want %t", got[i].Subject, !tc.same, tc.same)
				}
			}
		})
	}
}

func TestBoardInstallFactsRequireTheExactTuple(t *testing.T) {
	install := installTestEvent("installed", 1, "r1")
	verification := installTestVerification("verified", 1, install)
	deployed := Fact{SourceKind: "install", SourceID: "e1", SourceVersion: 1, Subject: "deploy:web@d1", Outcome: "installed", OccurredAt: install.At}
	verified := Fact{SourceKind: "verification", SourceID: "v1", SourceVersion: 1, Subject: "verify:web@d1", Outcome: "verified", OccurredAt: verification.At}
	otherRevision, otherArtifact := strings.Repeat("e", 40), "sha256:"+strings.Repeat("e", 64)
	for name, tc := range map[string]struct {
		edit func(h *InstallHistory, install, verification *InstallReceipt)
		want []Fact
	}{
		"exact": {func(*InstallHistory, *InstallReceipt, *InstallReceipt) {}, []Fact{deployed, verified}},

		"binding of another epoch":   {func(h *InstallHistory, _, _ *InstallReceipt) { h.Release.Target.Epoch = 2 }, nil},
		"binding of another attempt": {func(h *InstallHistory, _, _ *InstallReceipt) { h.Release.Target.Attempt = "b6" }, nil},
		"attempt not in the binding": {func(h *InstallHistory, _, _ *InstallReceipt) { h.Release.Attempts = []string{"a2"} }, nil},
		"another release":            {func(_ *InstallHistory, i, v *InstallReceipt) { i.Release, v.Release = "r2", "r2" }, nil},
		"another revision":           {func(_ *InstallHistory, i, v *InstallReceipt) { i.Revision, v.Revision = otherRevision, otherRevision }, nil},
		"another tree":               {func(_ *InstallHistory, i, v *InstallReceipt) { i.Tree, v.Tree = otherRevision, otherRevision }, nil},
		"another repository":         {func(_ *InstallHistory, i, v *InstallReceipt) { i.Repo, v.Repo = "demo/other", "demo/other" }, nil},
		"entire log for a different project": {func(h *InstallHistory, i, v *InstallReceipt) {
			h.Release.Repo, i.Repo, v.Repo = "demo/other", "demo/other", "demo/other"
		}, nil},
		"another installer":  {func(_ *InstallHistory, i, _ *InstallReceipt) { i.Producer = "demo-writer" }, nil},
		"no artifact digest": {func(_ *InstallHistory, i, v *InstallReceipt) { i.Artifact, v.Artifact = "", "" }, nil},
		"no source time":     {func(_ *InstallHistory, i, _ *InstallReceipt) { i.At = time.Time{} }, nil},

		"verified by another producer": {func(_ *InstallHistory, _, v *InstallReceipt) { v.Producer = "demo-writer" }, []Fact{deployed}},
		"verified by the installer": {func(h *InstallHistory, _, v *InstallReceipt) {
			h.Verifier, v.Producer = h.Installer, h.Installer
		}, []Fact{deployed}},
		"verified another artifact":    {func(_ *InstallHistory, _, v *InstallReceipt) { v.Artifact = otherArtifact }, []Fact{deployed}},
		"verified another revision":    {func(_ *InstallHistory, _, v *InstallReceipt) { v.Revision = otherRevision }, []Fact{deployed}},
		"verified another destination": {func(_ *InstallHistory, _, v *InstallReceipt) { v.Destination = "d2" }, []Fact{deployed}},
		"verified another attempt":     {func(_ *InstallHistory, _, v *InstallReceipt) { v.Attempt = "a2" }, []Fact{deployed}},
		"verified before installation": {func(_ *InstallHistory, i, v *InstallReceipt) { v.At = i.At.Add(-time.Second) }, []Fact{deployed}},
		"names no installation":        {func(_ *InstallHistory, _, v *InstallReceipt) { v.Verifies = "" }, []Fact{deployed}},
	} {
		t.Run(name, func(t *testing.T) {
			i, v := install, verification
			h := installTestHistory(nil, nil)
			tc.edit(&h, &i, &v)
			h.Installations, h.Verifications = []InstallReceipt{i}, []InstallReceipt{v}
			var got []Fact // without the identity of the receipt's content
			for _, f := range InstallFacts(installTestTarget, h) {
				got = append(got, Fact{SourceKind: f.SourceKind, SourceID: f.SourceID, SourceVersion: f.SourceVersion,
					Subject: f.Subject, Outcome: f.Outcome, OccurredAt: f.OccurredAt, Historical: f.Historical})
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}
