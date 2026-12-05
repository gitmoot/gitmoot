package execbackend

import (
	"fmt"
	"strings"
)

// ValidateSandboxDomain accepts an empty value or a bare ASCII DNS name: the
// envd host suffix, configured or named by a provider response, that is
// interpolated into https://<port>-<sandbox>.<domain>. That URL carries the
// sandbox's access token, so anything else (a "user@host", a path, a port) is
// refused rather than allowed to redirect it.
func ValidateSandboxDomain(domain string) error {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return nil
	}
	if len(domain) > 253 || strings.Trim(domain, ".") != domain {
		return fmt.Errorf("must be a DNS name without a trailing dot")
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("must be a DNS name")
		}
		for _, char := range label {
			if char != '-' && (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') {
				return fmt.Errorf("must be an ASCII DNS name")
			}
		}
	}
	return nil
}
