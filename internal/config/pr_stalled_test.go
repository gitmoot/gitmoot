package config

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadPRStalledPolicyRefusesInvalidValues(t *testing.T) {
	for _, body := range []string{
		"[pr_stalled]\ninterval = \"0s\"\n",
		"[pr_stalled]\nci_red_after = \"-1h\"\n",
		"[pr_stalled]\nenabled = yes\n",
		"[pr_stalled]\nrepos = [\"not a repo\"]\n",
		"[pr_stalled]\ndraft_after = \"1h\"\n",
		"[pr_stalled]\nci_red_skip_labels = \"ci:batch\"\n",
		"[pr_stalled\nenabled = true\n",
	} {
		if _, err := LoadPRStalledPolicy(writeGateConfig(t, body)); err == nil {
			t.Fatalf("LoadPRStalledPolicy accepted %q", body)
		}
	}
	policy, err := LoadPRStalledPolicy(writeGateConfig(t, "[pr_stalled]\nenabled = true\ninterval = \"45m\"\nskip_repos = [\"gitmoot/*\"]\n[disk_guard\nmin_free_bytes = 1\n"))
	if err != nil || !policy.Enabled || policy.Interval != 45*time.Minute || policy.Covers("gitmoot/gitmoot") || !policy.Covers("other/repo") {
		t.Fatalf("policy = %+v err=%v", policy, err)
	}
}

func TestLoadPRStalledPolicyReadsCIRedSkipLabels(t *testing.T) {
	policy, err := LoadPRStalledPolicy(writeGateConfig(t, "[pr_stalled]\nci_red_skip_labels = [\"ci:batch\", \"train\"]\n"))
	if err != nil || len(policy.CIRedSkipLabels) != 2 || policy.CIRedSkipLabels[0] != "ci:batch" || policy.CIRedSkipLabels[1] != "train" {
		t.Fatalf("policy = %+v err=%v, want ci_red_skip_labels [ci:batch train]", policy, err)
	}
}

// #2855 review: a comma inside a quoted label is part of the label.
func TestLoadPRStalledPolicyKeepsACommaInsideAQuotedLabel(t *testing.T) {
	policy, err := LoadPRStalledPolicy(writeGateConfig(t, "[pr_stalled]\nci_red_skip_labels = [\"area: db,cache\", \"ci:batch\"]\n"))
	if err != nil || len(policy.CIRedSkipLabels) != 2 || policy.CIRedSkipLabels[0] != "area: db,cache" || policy.CIRedSkipLabels[1] != "ci:batch" {
		t.Fatalf("policy = %+v err=%v, want [\"area: db,cache\" \"ci:batch\"]", policy, err)
	}
}

// splitConfigArrayElements splits exactly as strings.Split did whenever no
// quoted element holds a comma, and never panics on any input (seeded).
func TestSplitConfigArrayElementsMatchesPlainSplitWithoutQuotedCommas(t *testing.T) {
	rng := rand.New(rand.NewPCG(2855, 1))
	alphabet := []string{"a", "b", " ", ",", "\"", "\\", "`", "'", ":", "é"}
	for range 400 {
		var b strings.Builder
		for range rng.IntN(24) {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		inner := b.String()
		got := splitConfigArrayElements(inner)
		if strings.Join(got, ",") != inner {
			t.Fatalf("split(%q) = %q does not rejoin to the input", inner, got)
		}
		quotedComma := false
		for _, part := range got {
			if strings.Contains(part, ",") {
				quotedComma = true
			}
		}
		if want := strings.Split(inner, ","); !quotedComma && !reflect.DeepEqual(got, want) {
			t.Fatalf("split(%q) = %q, want %q", inner, got, want)
		}
	}
}
