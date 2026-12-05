package cli

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Production code execs `gh` by name with the inherited environment. Under
// go test that must reach TestMain's failing stub with no credential in
// sight, never the operator's authenticated gh: tests driving fake
// repositories spent ~420 REST calls of the shared quota in 20 minutes (#2918).
func TestGHUnderGoTestIsTheHermeticStub2918(t *testing.T) {
	output, err := exec.Command("gh", "auth", "status").CombinedOutput()
	if err == nil {
		t.Fatalf("gh auth status succeeded under go test; a real, authenticated gh is reachable:\n%s", output)
	}
	if !strings.Contains(string(output), "disabled under go test (#2918)") {
		t.Fatalf("gh under go test is not the hermetic stub: %v\n%s", err, output)
	}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if _, set := os.LookupEnv(name); set {
			t.Fatalf("%s is visible to tests; a gh reached by a rebuilt PATH would spend the operator's quota", name)
		}
	}
	configDir := os.Getenv("GH_CONFIG_DIR")
	if configDir == "" {
		t.Fatal("GH_CONFIG_DIR is unset; a real gh would read the operator's ~/.config/gh credentials")
	}
	if entries, err := os.ReadDir(configDir); err != nil || len(entries) != 0 {
		t.Fatalf("GH_CONFIG_DIR %s = %d entries, %v; want an empty, readable dir", configDir, len(entries), err)
	}
}
