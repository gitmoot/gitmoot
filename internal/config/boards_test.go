package config

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestBoardPolicyIsolation(t *testing.T) {
	paths := PathsForHome(t.TempDir())
	if err := Initialize(paths); err != nil {
		t.Fatal(err)
	}
	const project = "example/widget"
	if b, err := LoadBoard(paths, project); err != nil || b.Mode != "off" {
		t.Fatalf("default policy: %+v, %v", b, err)
	}
	const policy = `[org.roles."owner"]
scope = ["*"]
[org.roles."lead"]
parent = "owner"
scope = ["example/*"]
[org.roles."build"]
parent = "lead"
scope = ["example/other"]
[boards."example/other"]
mode = "off"
activation = 9
preserve = ["r2"]
[boards."example/widget"]
mode = "shadow"
activation = 8
attempt = "r7"
owner = "lead"
roster_source = "consent-7"
members = ["lead", "build", "unknown"]
reviewers = ["review"]
[boards."example/widget".seats.lead]
boot_id = "boot"
pid = 32
start_ticks = 77
`
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(paths.ConfigFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(policy)
	for range 2 {
		b, err := LoadBoard(paths, project)
		if err != nil || b.Mode != "shadow" || b.AllowExport || !slices.Equal(b.Members, []string{"lead", "build", "unknown"}) ||
			!b.InScope("lead") || !b.InScope("owner") ||
			b.InScope("build") || b.InScope("unknown") || b.Seats["lead"].PID != 32 || !slices.Equal(b.Reviewers, []string{"review"}) {
			t.Fatalf("eligible roles or isolation changed: %+v, %v", b, err)
		}
		b.Members[0] = "unknown"
		b.Reviewers[0] = "lead"
		delete(b.Seats, "lead")
	}
	if b, err := LoadBoard(paths, "example/other"); err != nil || b.Mode != "off" || b.Activation != 9 || !slices.Equal(b.Preserve, []string{"r2"}) {
		t.Fatalf("off must preserve holds: %+v, %v", b, err)
	}
	if b, err := LoadBoard(paths, "example/else"); err != nil || b.Mode != "off" || b.Activation != 0 {
		t.Fatalf("unconfigured project inherited opt-in: %+v, %v", b, err)
	}
	write(strings.Replace(policy, `"shadow"`, `"off"`, 1))
	if b, err := LoadBoard(paths, project); err != nil || b.Mode != "off" || !b.InScope("lead") || b.InScope("build") || b.Seats[b.Owner].PID != 32 {
		t.Fatalf("stop lost the pinned owner's reconciliation scope: %+v, %v", b, err)
	}
	for _, invalid := range []string{
		strings.ReplaceAll(policy, project, "example/*"),
		strings.ReplaceAll(policy, "mode =", "Mode ="),
		strings.ReplaceAll(policy, "preserve =", "preserv ="),
		strings.ReplaceAll(policy, "shadow", "direct"),
		strings.ReplaceAll(policy, `"r2"`, `"not a reference"`),
		strings.ReplaceAll(policy, "activation = 8", "activation = 0"),
		strings.ReplaceAll(policy, "unknown", "lead"),
		policy + "[boards.\"example/widget\".seats.build]\nboot_id = \"boot\"\npid = 32\nstart_ticks = 77\n",
		policy + "secret = \"unrelated-private-data\"\n",
	} {
		write(invalid)
		if _, err := LoadBoard(paths, project); err == nil || strings.Contains(err.Error(), "unrelated-private-data") {
			t.Fatalf("invalid policy must fail without echoing values: %v", err)
		}
	}
	// Exercise both sides of the opaque-ID boundary through the policy loader.
	rng := rand.New(rand.NewPCG(3467, 1))
	for i := range 256 {
		n := rng.IntN(69)
		id := strings.Repeat("a", n)
		invalid := n == 0 || n > 64
		if i%3 == 0 {
			id += []string{" ", "/", "@", "é", "*"}[rng.IntN(5)]
			invalid = true
		}
		write(strings.Replace(policy, `attempt = "r7"`, fmt.Sprintf("attempt = %q", id), 1))
		b, err := LoadBoard(paths, project)
		if (err != nil) != invalid || (!invalid && b.Attempt != id) {
			t.Fatalf("case %d: attempt %q resolved as %q: %v", i, id, b.Attempt, err)
		}
	}
}
