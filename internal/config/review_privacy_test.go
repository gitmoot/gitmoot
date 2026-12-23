package config

import (
	"os"
	"path/filepath"
	"reflect"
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
		{name: "key in capitals", body: section + "Message_Filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "written message_filter"},
		{name: "key in capitals at top level", body: "Private_Evidence = \"refuse\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "key in capitals one level too high", body: "[repos.\"owner/private\"]\nx = { PRIVATE_EVIDENCE = \"refuse\" }\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "another repository's mistake", body: "[repos.\"owner/other\"]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private"},
		{name: "no equals sign", body: section + "message_filter \"/opt/mask\"\n", repo: "Owner/Private", wantErr: "not valid TOML"},
		{name: "colon", body: section + "private_evidence: \"refuse\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "declared twice", body: section + "private_evidence = \"refuse\"\nprivate_evidence = \"allowed\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "valid line in a broken file", body: "stray\n" + section + "message_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "broken file, inline under repos", body: "stray\n[repos]\n\"owner/private\" = { review = { message_filter = \"/opt/mask\" } }\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "array of repository tables", body: "[[repos.\"owner/private\"]]\nreview.message_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "section under an array of tables", body: "[[repos.\"owner/private\"]]\n[repos.\"owner/private\".review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "array of repos", body: "[[repos]]\n[repos.\"owner/private\".review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "damaged header", body: "[repos.\"owner/other\".review]\n\"owner/private\".review\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "header turned into a key", body: "[repos.\"owner/other\".review]\nrepos.\"owner/private\".review =\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "not valid TOML"},
		{name: "broken file, another repository", body: "stray\n" + section + "message_filter = \"/opt/mask\"\n", repo: "owner/other", wantErr: "not valid TOML"},
		{name: "broken file, no key", body: "stray\n" + section + "level = \"level2_background\"\n", repo: "owner/private"},
		{name: "section name with a host", body: "[repos.\"github.com/owner/private\".review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "section name with a trailing slash", body: "[repos.\"owner/private/\".review]\nmessage_filter = \"/opt/mask\"\n", repo: "owner/private", wantErr: "repository-scoped"},
		{name: "no repository asked for", body: section + "message_filter = \"/opt/mask\"\n", wantErr: "not an owner/repo name"},
		{name: "withheld paths", body: section + "judge_withheld_paths = [\"data/**\", \"*.csv\"]\n", repo: "Owner/Private", want: ReviewPrivacy{JudgeWithheldPaths: []string{"data/**", "*.csv"}}},
		{name: "withheld paths, one string", body: section + "judge_withheld_paths = \"data/**\"\n", repo: "owner/private", wantErr: "not a list of paths"},
		{name: "withheld paths, empty list", body: section + "judge_withheld_paths = []\n", repo: "owner/private", wantErr: "not a list of paths"},
		{name: "withheld paths, malformed glob", body: section + "judge_withheld_paths = [\"data/**\", \"data/\"]\n", repo: "owner/private", wantErr: "not a valid path glob"},
		{name: "withheld paths, not a string", body: section + "judge_withheld_paths = [1]\n", repo: "owner/private", wantErr: "not a valid path glob"},
		{name: "global withheld paths", body: "[review]\njudge_withheld_paths = [\"data/**\"]\n", repo: "owner/private", wantErr: "repository-scoped"},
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
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("LoadReviewPrivacy = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}
