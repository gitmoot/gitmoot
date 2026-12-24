package config

import (
	"strings"
	"testing"
)

// #3080, #2992, #2997, #3119: GitHub repository names are case-insensitive, so
// every per-repository setting applies whatever spelling the caller or the
// config file uses.
func TestRepositorySettingsIgnoreNameCase3080(t *testing.T) {
	body := `[repos."Owner/Repo".review]
blocking_severity = "P1"
execution = "none"
carry_approval_across_base_merge = true

[repos."other/repo".review]
blocking_severity = "P0"
`
	cfg, err := LoadReviewConfig(writeReviewConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"Owner/Repo", "owner/repo", " OWNER/REPO "} {
		if got := cfg.For(repo).BlockingSeverity; got != "P1" {
			t.Errorf("For(%q).BlockingSeverity = %q, want P1", repo, got)
		}
		if got, err := cfg.ReviewExecution(repo); got != ReviewExecutionNone || err != nil {
			t.Errorf("ReviewExecution(%q) = %q, %v; want none", repo, got, err)
		}
		if !cfg.CarryApprovalAcrossBaseMerge(repo) {
			t.Errorf("CarryApprovalAcrossBaseMerge(%q) = false", repo)
		}
	}
	// The exact spelling wins over another one.
	cfg, err = LoadReviewConfig(writeReviewConfig(t, "[repos.\"A/b\".review]\nblocking_severity = \"P0\"\n[repos.\"a/b\".review]\nblocking_severity = \"P1\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a, b := cfg.For("A/b").BlockingSeverity, cfg.For("a/b").BlockingSeverity; a != "P0" || b != "P1" {
		t.Errorf("exact spellings read %s and %s, want P0 and P1", a, b)
	}
}

func TestRepoConcurrencyIgnoresNameCase(t *testing.T) {
	list := []RepoConcurrency{{Repo: "Owner/Repo", MaxParallel: 2}, {Repo: "a/B", MaxParallel: 3}, {Repo: "a/b", MaxParallel: 4}}
	for repo, want := range map[string]int{"owner/repo": 2, "a/b": 4, "a/B": 3, "A/B": 3} {
		if got, ok := RepoConcurrencyFor(list, repo); !ok || got.MaxParallel != want {
			t.Errorf("RepoConcurrencyFor(%q) = %+v, %v; want max_parallel %d", repo, got, ok, want)
		}
	}
}

func TestCarryIsRefusedForEverySpellingOfADoubt(t *testing.T) {
	const optIn = "[review]\ncarry_approval_across_base_merge = true\n"
	for name, body := range map[string]string{
		"an escaped false under a padded name (#2997)": optIn + "[repos.\"owner/repo\".review]\nblocking_severity = \"P1\"\n" +
			"[repos.\"owner/repo \".review]\n\"carry_approval\\u005facross_base_merge\" = false\n",
		"an inline false under a padded name (#2997)": optIn + "[repos.\"owner/repo \"]\nreview = { carry_approval_across_base_merge = false }\n",
		"background_paths that disagree by case (#3119)": optIn + "[repos.\"owner/repo\".review]\nbackground_paths = [\"docs/**\"]\n" +
			"[repos.\"Owner/Repo\".review]\nbackground_paths = [\"**\"]\n",
		"background_paths after a header inside a string, invalid file (#3119)": optIn +
			"[repos.\"owner/repo\".review]\nchecks_command = \"\"\"\n[not_review]\n\"\"\"\nbackground_paths = [\"docs/**\"]\n[a]\nx = 1\n[a]\n",
	} {
		cfg, _ := LoadReviewConfig(writeReviewConfig(t, body))
		if cfg.CarryApprovalAcrossBaseMerge("owner/repo") {
			t.Errorf("%s: the carry still counts", name)
		}
	}
	if cfg, err := LoadReviewConfig(writeReviewConfig(t, optIn)); err != nil || !cfg.CarryApprovalAcrossBaseMerge("owner/repo") {
		t.Fatalf("the opt-in alone does not carry (%v), so the cases above prove nothing", err)
	}
}

// #3130: an editor's byte order mark must not hide the first heading, even
// where the file needs the line reader (a multi-line inline table).
func TestByteOrderMarkDoesNotHideTheFirstHeading3130(t *testing.T) {
	for _, rest := range []string{"", "[x]\ny = {a = 1,\nb = 2}\n"} {
		body := "[repos.\"owner/repo\".review]\nblocking_severity = \"P1\"\n" + rest
		plain, plainErr := LoadReviewConfig(writeReviewConfig(t, body))
		marked, markedErr := LoadReviewConfig(writeReviewConfig(t, "\ufeff"+body))
		if (plainErr == nil) != (markedErr == nil) {
			t.Fatalf("%q: error %v without the mark, %v with it", rest, plainErr, markedErr)
		}
		if got, want := marked.For("owner/repo").BlockingSeverity, plain.For("owner/repo").BlockingSeverity; got != want || !strings.EqualFold(want, "P1") {
			t.Fatalf("%q: blocking severity %q with the mark, %q without", rest, got, want)
		}
	}
}
