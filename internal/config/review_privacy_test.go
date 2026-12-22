package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #3270: the settings bind the repository that declares them, in any casing;
// anything unreadable, misplaced or contradictory is an error, never "no
// limits".
func TestLoadReviewPrivacy3270(t *testing.T) {
	const section = "[repos.\"owner/private\".review]\n"
	for _, tc := range []struct {
		name, body, repo string
		want             ReviewPrivacy
		wantErr          string
	}{
		{name: "undeclared", repo: "owner/private"},
		{name: "declared", body: section + "private_evidence = \"refuse\"\nmessage_filter = \"/opt/mask\"\n", repo: "Owner/Private",
			want: ReviewPrivacy{RefusePrivateEvidence: true, MessageFilter: "/opt/mask"}},
		{name: "another repository", body: section + "private_evidence = \"refuse\"\n", repo: "owner/other"},
		{name: "explicitly allowed", body: section + "private_evidence = \"allowed\"\n", repo: "owner/private"},
		{name: "empty filter", body: section + "message_filter = \"\"\n", repo: "owner/private", wantErr: "not an absolute path"},
		{name: "wrong type", body: section + "private_evidence = true\n", repo: "owner/private", wantErr: "private_evidence"},
		{name: "global evidence", body: "[review]\nprivate_evidence = \"refuse\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "global filter", body: "[review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "two casings disagree", body: section + "message_filter = \"/opt/a\"\n[repos.\"Owner/Private\".review]\nmessage_filter = \"/opt/b\"\n",
			repo: "owner/private", wantErr: "more than once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := LoadReviewPrivacy(Paths{ConfigFile: path}, tc.repo)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadReviewPrivacy = %+v, %v; want an error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("LoadReviewPrivacy = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}
