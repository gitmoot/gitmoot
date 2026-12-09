package cli

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// applyMergeGatePolicyForTest composes the two live production steps exactly as
// daemonMergeGate.Evaluate does (daemon_workflow.go): resolve the [merge_gate]
// policy for `home`/`repo`, and apply it only when resolution succeeded. An
// empty home, a missing config, or a parse error therefore leaves the gate
// untouched, which is the fail-safe property the tests below pin.
func applyMergeGatePolicyForTest(gate *workflow.PolicyMergeGate, home string, repo string) {
	policy, ok := resolvedMergeGatePolicy(home, repo)
	if !ok {
		return
	}
	applyResolvedMergeGatePolicy(gate, policy)
}

func TestApplyMergeGatePolicyEnabledByDefault(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize returned error: %v", err)
	}

	gate := workflow.PolicyMergeGate{}
	applyMergeGatePolicyForTest(&gate, paths.Home, "jerryfane/noted")
	if gate.RequireExternalCI {
		t.Fatalf("RequireExternalCI = true, want off by default")
	}
	if !gate.AutoMerge {
		t.Fatalf("AutoMerge = false, want true by default")
	}
	if gate.MinCIWait != config.DefaultMinCIWait {
		t.Fatalf("MinCIWait = %v, want default %v", gate.MinCIWait, config.DefaultMinCIWait)
	}
	if gate.MaxCIWait != config.DefaultMaxCIWait {
		t.Fatalf("MaxCIWait = %v, want default %v", gate.MaxCIWait, config.DefaultMaxCIWait)
	}
}

func TestApplyMergeGatePolicyReadsPerRepoKnob(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize returned error: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[merge_gate]
auto_merge = true
min_ci_wait = "45s"
max_ci_wait = "7m"

[repos."jerryfane/noted".merge_gate]
require_external_ci = true
`), 0o600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}

	noted := workflow.PolicyMergeGate{}
	applyMergeGatePolicyForTest(&noted, paths.Home, "jerryfane/noted")
	if !noted.RequireExternalCI {
		t.Fatalf("noted RequireExternalCI = false, want true from per-repo override")
	}
	if !noted.AutoMerge {
		t.Fatalf("noted AutoMerge = false, want true from global policy")
	}
	if noted.MinCIWait != 45*time.Second {
		t.Fatalf("noted MinCIWait = %v, want inherited 45s", noted.MinCIWait)
	}
	if noted.MaxCIWait != 7*time.Minute {
		t.Fatalf("noted MaxCIWait = %v, want inherited 7m", noted.MaxCIWait)
	}

	other := workflow.PolicyMergeGate{}
	applyMergeGatePolicyForTest(&other, paths.Home, "gitmoot/gitmoot")
	if other.RequireExternalCI {
		t.Fatalf("non-override repo RequireExternalCI = true, want false")
	}
	if !other.AutoMerge {
		t.Fatalf("other AutoMerge = false, want global true")
	}
	if other.MinCIWait != 45*time.Second {
		t.Fatalf("non-override repo MinCIWait = %v, want global 45s", other.MinCIWait)
	}
	if other.MaxCIWait != 7*time.Minute {
		t.Fatalf("non-override repo MaxCIWait = %v, want global 7m", other.MaxCIWait)
	}
}

func TestApplyMergeGatePolicyEmptyHomeIsNoop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := config.DefaultPaths(); err != nil {
		t.Fatal(err)
	}

	gate := workflow.PolicyMergeGate{}
	applyMergeGatePolicyForTest(&gate, "", "jerryfane/noted")
	if gate.AutoMerge || gate.RequireExternalCI || gate.MinCIWait != 0 || gate.MaxCIWait != 0 {
		t.Fatalf("empty home must leave the gate untouched, got %+v", gate)
	}
}

func TestAutoMergeEnabledResolverRereadsConfig(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	resolver := autoMergeEnabledResolver(paths.Home)
	if !resolver("owner/repo") {
		t.Fatal("default auto_merge resolved false")
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[repos."owner/repo".merge_gate]
auto_merge = false
`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if resolver("owner/repo") {
		t.Fatal("resolver did not observe auto_merge kill-switch")
	}
}

// #2977: an approval carry is an explicit repository-scoped opt-in. A repo
// without it, a malformed section header, an unreadable value or the key in
// the global [review] section never carries.
func TestCarryApprovalAllowedOnlyOnAnExplicitRepoOptIn(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	allowed := func(body string, repo string) bool {
		t.Helper()
		if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+body), 0o600); err != nil {
			t.Fatal(err)
		}
		var engine workflow.Engine
		applyReviewPolicy(&engine, paths.ConfigFile)
		return engine.CarryApprovalAllowed(repo)
	}
	optIn := "\n[repos.\"jerryfane/efm\".review]\ncarry_approval_across_base_merge = true\n"
	if !allowed(optIn, "jerryfane/efm") {
		t.Fatal("the opted-in repository does not carry")
	}
	// #3084: the [review] key opts every repository in.
	global := "\n[review]\ncarry_approval_across_base_merge = true\n"
	for _, repo := range []string{"jerryfane/efm", "gitmoot/gitmoot"} {
		if !allowed(global, repo) {
			t.Fatalf("the global opt-in does not carry %s", repo)
		}
	}
	for name, tc := range map[string]struct{ body, repo string }{
		"another repository": {optIn, "jerryfane/noted"},
		"undeclared":         {"", "jerryfane/efm"},
		"malformed header":   {"\n[repos.\"jerryfane/efm\".review]]\ncarry_approval_across_base_merge = true\n", "jerryfane/efm"},
		"unreadable value":   {"\n[repos.\"jerryfane/efm\".review]\ncarry_approval_across_base_merge = yes\n", "jerryfane/efm"},
		// #3084: a repository's false wins over the global true, and the
		// global key follows the repository key's strictness.
		"global true, repository false": {global + "\n[repos.\"JerryFane/EFM\".review]\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		"global unreadable value":       {"\n[review]\ncarry_approval_across_base_merge = yes\n", "jerryfane/efm"},
		"global false then true":        {"\n[review]\ncarry_approval_across_base_merge = false\ncarry_approval_across_base_merge = true\n", "jerryfane/efm"},
		"global true beside a bad key":  {global + "round_cap = many\n", "jerryfane/efm"},
		"global quoted key false":       {global + "\"carry_approval_across_base_merge\" = false\n", "jerryfane/efm"},
		"global true only in a string":  {"note = '''\n[review]\ncarry_approval_across_base_merge = true\n# '''\n", "jerryfane/efm"},
		"global key as a dotted table":  {global + "\n[review.carry_approval_across_base_merge]\nenabled = false\n", "jerryfane/efm"},
		"opt-in beside a bad key":       {optIn + "round_cap = many\n", "jerryfane/efm"},
		// The shared loader keeps other fields on a bad blocking_severity;
		// the carry must not.
		"opt-in beside a bad severity": {optIn + "blocking_severity = \"P9\"\n", "jerryfane/efm"},
		// Per-repository errors stay out of the joined load error.
		"opt-in beside a bad execution": {optIn + "execution = \"sometimes\"\n", "jerryfane/efm"},
		// A skipped malformed header would otherwise hide its false override.
		"malformed false after a valid true":     {optIn + "\n[repos.\"jerryfane/efm\".review]]\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		"trailing-text false after a valid true": {optIn + "\n[repos.\"jerryfane/efm\".review] x\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		"spaced trailing-text false":             {optIn + "\n[repos.\"jerryfane/efm\".review ] x\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		"false then true in one section":         {"\n[repos.\"jerryfane/efm\".review]\ncarry_approval_across_base_merge = false\ncarry_approval_across_base_merge = true\n", "jerryfane/efm"},
		"conflicting capitalizations":            {optIn + "\n[repos.\"JerryFane/EFM\".review]\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		// r9: a header the loader does not resolve hides its false whatever
		// its shape, and so does a quoted key.
		"quoted review key false":     {optIn + "\n[repos.\"jerryfane/efm\".\"review\"]\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		"quoted opt-in key false":     {optIn + "\"carry_approval_across_base_merge\" = false\n", "jerryfane/efm"},
		"false in a non-review table": {optIn + "\n[repos.\"jerryfane/efm\"]\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		// The opt-in is read from the section For reads, so the blocking
		// severity that judges a carried verdict comes from the same place.
		"declared under another capitalization": {optIn, "JerryFane/EFM"},
		// r7: an invalid declaration refuses even when a later line or the
		// loader's leniency would otherwise hide it.
		"misplaced global level":           {optIn + "\n[review]\nlevel = \"level3_required\"\n", "jerryfane/efm"},
		"invalid level overwritten":        {optIn + "level = \"sometimes\"\nlevel = \"level3_required\"\n", "jerryfane/efm"},
		"invalid execution overwritten":    {optIn + "execution = \"sometimes\"\nexecution = \"allowed\"\n", "jerryfane/efm"},
		"false without an assignment":      {optIn + "carry_approval_across_base_merge false\n", "jerryfane/efm"},
		"false without an assignment, alt": {optIn + "\n[repos.\"jerryfane/efm\".review]\ncarry_approval_across_base_merge false\n", "jerryfane/efm"},
		// r10: a TOML escape spells the key or the repository without its
		// text, and the line loader does not decode it.
		"escaped key false":              {optIn + "\n[repos.\"JerryFane/EFM\".review]\n\"\\u0063arry_approval_across_base_merge\" = false\n", "jerryfane/efm"},
		"escaped repository name":        {optIn + "\n[repos.\"jerryfane/\\u0065fm\".review]\ncarry_approval_across_base_merge = false\n", "jerryfane/efm"},
		"escaped key in an inline table": {optIn + "\n[repos.\"JerryFane/EFM\"]\nreview = { \"\\u0063arry_approval_across_base_merge\" = false }\n", "jerryfane/efm"},
		// A # inside a literal string, single or triple quoted, is not a
		// comment.
		"escaped key after a literal #":             {optIn + "\n[repos.\"JerryFane/EFM\"]\nreview = { checks_upload_gate_command = '/opt/review/check#1', \"\\u0063arry_approval_across_base_merge\" = false }\n", "jerryfane/efm"},
		"escaped key after a triple-quoted literal": {optIn + "\n[repos.\"JerryFane/EFM\"]\nreview = { checks_upload_gate_command = '''echo \"isn't #1\"''', \"\\u0063arry_approval_across_base_merge\" = false }\n", "jerryfane/efm"},
		// A file the TOML parser rejects never carries.
		"invalid TOML elsewhere": {optIn + "\n[repos.\"jerryfane/other\"]\nnote = \"unterminated\n", "jerryfane/efm"},
		// r3: the key in any shape but a boolean in a review table refuses,
		// and only a true under the exact name opts in.
		"key as a table heading":  {optIn + "\n[repos.\"jerryfane/other\".review.carry_approval_across_base_merge]\nenabled = false\n", "jerryfane/efm"},
		"key as a dotted table":   {optIn + "\n[repos.\"jerryfane/other\".review]\ncarry_approval_across_base_merge.enabled = false\n", "jerryfane/efm"},
		"key in an array element": {optIn + "\n[repos.\"JerryFane/EFM\"]\nreview = [{ carry_approval_across_base_merge = false }]\n", "jerryfane/efm"},
		// The string closes on a line the loader reads as a comment.
		"exact-name true only inside a string": {"note = '''\n[repos.\"jerryfane/efm\".review]\ncarry_approval_across_base_merge = true\n# '''\n[repos.\"JerryFane/EFM\".review]\ncarry_approval_across_base_merge = true\n", "jerryfane/efm"},
		// r4: after a table array under repos, a review heading belongs to
		// an array element.
		"review table of an array element":   {"[[repos]]\nname = \"x\"\n[repos.\"jerryfane/efm\".review]\ncarry_approval_across_base_merge = true\n", "jerryfane/efm"},
		"review table of a repository array": {"[[repos.\"jerryfane/efm\"]]\nname = \"x\"\n[repos.\"jerryfane/efm\".review]\ncarry_approval_across_base_merge = true\n", "jerryfane/efm"},
	} {
		if allowed(tc.body, tc.repo) {
			t.Fatalf("%s: carry allowed on %s", name, tc.repo)
		}
	}
	// Names and other sections that only contain the word review do not
	// refuse: quoted names (basic or literal) and longer keys.
	for _, body := range []string{
		"\n[repos.\"jerryfane/notes.review.tools\"]\nmax_parallel = 1\n",
		"\n[repos.'jerryfane/notes.review']\nmax_parallel = 1\n",
		"\n[review_router]\n",
		// The parser tolerates this stray bracket, so it does not refuse.
		"\n[repos.\"jerryfane/other\".review]]\nblocking_severity = \"P1\"\n",
		// Continues optIn's table: a second heading for it is invalid TOML.
		"execution = \"allowed\" # a\\b\n",
		// Braces and escapes inside string values, and a comment naming
		// the key, declare nothing.
		"\n[repos.\"jerryfane/other\".workspace]\nrequire = [\"test -f \\\"${HOME}/.cache/toolchain/version\\\"\"]\n",
		"\n[repos.\"jerryfane/other\"]\nmetadata = { command = \"echo \\\"hello\\\"\" }\n",
		// A table array that is no ancestor of a review table.
		"\n[[repos.\"jerryfane/other\".hooks]]\nname = \"x\"\n",
		"\n# carry_approval_across_base_merge = false is the default\n",
	} {
		if !allowed(optIn+body, "jerryfane/efm") {
			t.Fatalf("carry refused beside %q", body)
		}
	}
}

func TestMergeRuleRefusalNamesActingRoleAndRemedy(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[org]
enforce = "block"
[org.roles."owner"]
scope = ["*"]
merge_rule = "owner"
[org.roles."gm-integrity"]
parent = "owner"
scope = ["gitmoot/*"]
merge_rule = "owner"
`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	denied, reason := mergeRuleRefusal(paths.Home, "gm-integrity")
	if !denied {
		t.Fatal("mergeRuleRefusal denied = false, want true")
	}
	for _, want := range []string{
		"PR implementer role `gm-integrity`",
		"`merge_rule = \"owner\"`",
		"owner role `owner`",
		"Remedy:",
	} {
		if !strings.Contains(reason, want) {
			t.Fatalf("reason %q does not contain %q", reason, want)
		}
	}
}

func TestMergeRuleRefusalAllowsWarningOnlyEnforcement(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(config.DefaultConfig(paths)+`
[org]
enforce = "warn"
[org.roles."owner"]
scope = ["*"]
merge_rule = "owner"
[org.roles."gm-integrity"]
parent = "owner"
scope = ["gitmoot/*"]
merge_rule = "none"
`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if denied, reason := mergeRuleRefusal(paths.Home, "gm-integrity"); denied || reason != "" {
		t.Fatalf("mergeRuleRefusal = (%v, %q), want (false, empty) under warning-only enforcement", denied, reason)
	}
}

func TestMergeRuleRefusalAllowsUnreadableOrganizationConfig(t *testing.T) {
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("[org\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if denied, reason := mergeRuleRefusal(paths.Home, "gm-integrity"); denied || reason != "" {
		t.Fatalf("mergeRuleRefusal = (%v, %q), want (false, empty) for unreadable organization config", denied, reason)
	}
}
