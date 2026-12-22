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
		{name: "quoted key", body: section + "\"message_filter\" = \"/opt/mask\"\n", repo: "owner/private", want: ReviewPrivacy{MessageFilter: "/opt/mask"}},
		{name: "inline table", body: "[repos.\"owner/private\"]\nreview = { message_filter = \"/opt/mask\", private_evidence = \"refuse\" }\n", repo: "owner/private",
			want: ReviewPrivacy{RefusePrivateEvidence: true, MessageFilter: "/opt/mask"}},
		{name: "dotted key", body: "[repos.\"owner/private\"]\nreview.message_filter = \"/opt/mask\"\n", repo: "owner/private", want: ReviewPrivacy{MessageFilter: "/opt/mask"}},
		{name: "outside review", body: "[repos.\"owner/private\"]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "top level", body: "private_evidence = \"refuse\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "another repository's mistake", body: "[repos.\"owner/other\"]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private"},
		{name: "no equals sign", body: section + "message_filter \"/opt/mask\"\n", repo: "Owner/Private", wantErr: "not valid TOML"},
		{name: "colon", body: section + "private_evidence: \"refuse\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "declared twice", body: section + "private_evidence = \"refuse\"\nprivate_evidence = \"allowed\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "valid line in a broken file", body: "stray\n" + section + "message_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "broken file, inline under repos", body: "stray\n[repos]\n\"owner/private\" = { review = { message_filter = \"/opt/mask\" } }\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "array of repository tables", body: "[[repos.\"owner/private\"]]\nreview.message_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "section under an array of tables", body: "[[repos.\"owner/private\"]]\n[repos.\"owner/private\".review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "array of repos", body: "[[repos]]\n[repos.\"owner/private\".review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "header without its first bracket", body: "[repos.\"owner/other\".review]\nlevel = \"level2_background\"\nrepos.\"owner/private\".review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "header without its last bracket", body: "[repos.\"owner/other\".review]\n[repos.\"owner/private\".review\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "header without any bracket", body: "[repos.\"owner/other\".review]\nrepos.\"owner/private\".review\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "broken file, another repository", body: "stray\n" + section + "message_filter = \"/opt/mask\"\n", repo: "owner/other"},
		{name: "broken file, only a comment", body: "stray\n" + section + "# message_filter = \"/opt/mask\"\n", repo: "owner/private"},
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
