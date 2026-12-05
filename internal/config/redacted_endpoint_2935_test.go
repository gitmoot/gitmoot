package config

import (
	"math/rand"
	"strings"
	"testing"
)

// Seeded property pass over embedded credentials with the characters that
// end a URL authority early (#2935): whatever the parser makes of them, the
// diagnostic rendering and the validation error never carry the secret.
func TestRedactedEndpointNeverEchoesCredentials2935(t *testing.T) {
	const alphabet = "abcXYZ019-._~/?#:@%[]! "
	rng := rand.New(rand.NewSource(2935))
	for i := 0; i < 500; i++ {
		piece := func() string {
			var b strings.Builder
			for n := 1 + rng.Intn(6); n > 0; n-- {
				b.WriteByte(alphabet[rng.Intn(len(alphabet))])
			}
			return b.String()
		}
		// The marker is unique and plain, so finding it anywhere in the
		// output is a leak however the rest was mangled.
		secret := piece() + "SECRETmark" + piece()
		userinfo := secret
		if rng.Intn(2) == 0 {
			userinfo = "relayuser:" + secret
		}
		scheme := []string{"http", "https"}[rng.Intn(2)]
		host := []string{"relay.example", "127.0.0.1:7700", "[::1]:7700"}[rng.Intn(3)]
		raw := scheme + "://" + userinfo + "@" + host + "/gitmoot/anysandbox/e2b"
		if got := RedactedEndpoint(raw); strings.Contains(got, "SECRETmark") {
			t.Fatalf("RedactedEndpoint(%q) = %q, leaks the credentials", raw, got)
		}
		if err := validateE2BBaseURL(raw); err != nil && strings.Contains(err.Error(), "SECRETmark") {
			t.Fatalf("validateE2BBaseURL(%q) error %q leaks the credentials", raw, err)
		}
	}
}
