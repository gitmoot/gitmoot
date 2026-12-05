package execbackend

import (
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
)

// A provider response domain becomes the host of the URL that carries the
// sandbox's envd token (#2917). Over seeded hostile inputs, every domain
// ValidateResponseDomain accepts must yield exactly that host (no userinfo,
// port, path, query or fragment), and every refusal must not echo the input.
func TestValidateResponseDomainProperties2917(t *testing.T) {
	pieces := []string{
		"e2b", "app", "anysandbox", "example", "test", "a", "x9", "-", "--", ".", "..",
		" ", "\t", "\n", "@", "/", "?", "#", ":", "443", "%2e", "\\", "[", "]", "*", "_",
		"é", "\u200b", "SECRET-KEY-0123456789", "user:pass@", "evil.example",
	}
	rng := rand.New(rand.NewPCG(2917, 0))
	accepted := 0
	for i := 0; i < 500; i++ {
		var b strings.Builder
		for n := 1 + rng.IntN(6); n > 0; n-- {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		domain := b.String()
		err := ValidateResponseDomain(domain)
		if err != nil {
			// Errors are fixed reasons; a short fragment can occur in that text by
			// chance, so only inputs of 6+ non-blank bytes count as echoed.
			if content := strings.TrimSpace(domain); (len(content) >= 6 && strings.Contains(err.Error(), content)) || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("refusal of %q echoes the input: %v", domain, err)
			}
			continue
		}
		accepted++
		if strings.Trim(domain, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-") != "" {
			t.Fatalf("accepted %q, which has characters outside [A-Za-z0-9.-]", domain)
		}
		if strings.Trim(domain, ".") == "" || strings.Contains(domain, "..") {
			t.Fatalf("accepted %q, which has an empty DNS label", domain)
		}
		host := "49983-sbx-1." + domain
		parsed, parseErr := url.Parse("https://" + host)
		if parseErr != nil || parsed.Host != host || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Port() != "" {
			t.Fatalf("accepted %q but https://%s parses to host %q (err %v)", domain, host, parsed.Host, parseErr)
		}
	}
	if accepted == 0 {
		t.Fatal("no generated domain was accepted; the generator does not exercise the accept path")
	}
	for domain, want := range map[string]bool{
		"e2b.app": true, "example.test.": true, "anysandbox.app": true,
		".": false, "": false, " .": false, "SECRET-KEY-0123456789 .": false, "e2b.app..": false,
		" e2b.app": false, "e2b.app ": false, "e2b.app@evil.example": false, "e2b.app:443": false,
	} {
		if got := ValidateResponseDomain(domain) == nil; got != want {
			t.Errorf("ValidateResponseDomain(%q) accepted = %v, want %v", domain, got, want)
		}
	}
}
