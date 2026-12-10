package workflow

import (
	"testing"
)

func TestClassifyRiskDefaultRoutine(t *testing.T) {
	got := ClassifyRisk(nil, "", "", nil, []string{"README.md", "internal/report/report.go"})
	if got.Tier != RiskTierRoutine {
		t.Fatalf("tier = %q, want routine", got.Tier)
	}
	if got.Source != "default" {
		t.Fatalf("source = %q, want default", got.Source)
	}
}

func TestClassifyRiskHighByPath(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{"auth", "internal/auth/session.go"},
		{"security", "pkg/security/tls.go"},
		{"payment", "billing/payment/charge.go"},
		{"migration", "db/migration/0007_add_col.sql"},
		{"gomod", "go.mod"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyRisk(nil, "", "", nil, []string{"docs/x.md", tc.path})
			if got.Tier != RiskTierHigh {
				t.Fatalf("path %q tier = %q, want high", tc.path, got.Tier)
			}
			if got.Source != "path" {
				t.Fatalf("path %q source = %q, want path", tc.path, got.Source)
			}
		})
	}
}

func TestClassifyRiskLabelWinsOverPath(t *testing.T) {
	// A routine label de-escalates even when a high-risk path is present.
	got := ClassifyRisk(nil, "", "", []string{"risk:routine"}, []string{"internal/auth/session.go"})
	if got.Tier != RiskTierRoutine {
		t.Fatalf("tier = %q, want routine (label wins over path)", got.Tier)
	}
	if got.Source != "label" {
		t.Fatalf("source = %q, want label", got.Source)
	}
}

func TestClassifyRiskHighLabelEscalatesCleanPaths(t *testing.T) {
	got := ClassifyRisk(nil, "", "", []string{"risk:high"}, []string{"README.md"})
	if got.Tier != RiskTierHigh || got.Source != "label" {
		t.Fatalf("classification = %+v, want high/label", got)
	}
}

func TestClassifyRiskHighLabelBeatsRoutineLabel(t *testing.T) {
	// Safety-biased tie-break: both labels present -> high wins.
	got := ClassifyRisk(nil, "", "", []string{"risk:routine", "risk:high"}, nil)
	if got.Tier != RiskTierHigh {
		t.Fatalf("tier = %q, want high on conflicting labels", got.Tier)
	}
}

func TestClassifyRiskCustomLabelsAndPaths(t *testing.T) {
	got := ClassifyRisk([]string{"cmd/**"}, "sev:1", "sev:routine", []string{"sev:1"}, nil)
	if got.Tier != RiskTierHigh || got.Source != "label" {
		t.Fatalf("custom high label: %+v", got)
	}
	got = ClassifyRisk([]string{"cmd/**"}, "sev:1", "sev:routine", nil, []string{"cmd/root/main.go"})
	if got.Tier != RiskTierHigh || got.Source != "path" {
		t.Fatalf("custom path glob: %+v", got)
	}
	// The built-in defaults must NOT apply once a custom list is provided.
	got = ClassifyRisk([]string{"cmd/**"}, "sev:1", "sev:routine", nil, []string{"internal/auth/x.go"})
	if got.Tier != RiskTierRoutine {
		t.Fatalf("custom list must not match built-in auth glob: %+v", got)
	}
}

func TestClassifyRiskLabelCaseInsensitive(t *testing.T) {
	got := ClassifyRisk(nil, "", "", []string{"RISK:HIGH"}, nil)
	if got.Tier != RiskTierHigh {
		t.Fatalf("label match must be case-insensitive: %+v", got)
	}
}
