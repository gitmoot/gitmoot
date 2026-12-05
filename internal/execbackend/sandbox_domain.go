package execbackend

import (
	"errors"
	"strings"
)

// ValidateSandboxDomain checks a CONFIGURED envd host suffix: empty means
// unset, surrounding whitespace is ignored, and anything else must be a bare
// ASCII DNS name without a trailing dot.
func ValidateSandboxDomain(domain string) error {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return nil
	}
	return validateDNSName(domain)
}

// ValidateResponseDomain checks the envd host suffix a provider RESPONSE
// names, which is interpolated into https://<port>-<sandbox>.<domain>, the
// URL that carries the sandbox's access token (#2917). It is strict: nothing
// is trimmed, one terminal root dot (an absolute DNS name) is the only
// allowance, and the name before it must be a non-empty bare ASCII DNS name.
// Errors never include the value, which may carry anything.
func ValidateResponseDomain(domain string) error {
	return validateDNSName(strings.TrimSuffix(domain, "."))
}

func validateDNSName(name string) error {
	if name == "" {
		return errors.New("must be a non-empty DNS name")
	}
	if len(name) > 253 {
		return errors.New("must be a DNS name of at most 253 bytes")
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("must be a DNS name whose labels are 1-63 bytes, none empty, none starting or ending with a hyphen")
		}
		for i := 0; i < len(label); i++ {
			char := label[i]
			if char != '-' && (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') {
				return errors.New("must be an ASCII DNS name")
			}
		}
	}
	return nil
}
