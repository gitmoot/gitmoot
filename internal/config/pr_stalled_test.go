package config

import (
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
