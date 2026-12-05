package config

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gitmoot/gitmoot/internal/execbackend"
)

// RemoteExecProviderAnySandbox is AnySandbox (#2852): a hosted E2B-compatible
// API in front of other sandbox clouds. A job runs there only when it opts in
// with --exec-provider anysandbox; E2B stays the default.
const RemoteExecProviderAnySandbox = "anysandbox"

// AnySandboxProviderConfig is the [remote_exec.anysandbox] section. AnySandbox
// speaks the E2B protocol, so a job on it takes the cloud E2B path: source
// upload, the host's omp, dollar admission and a one-hour sandbox lifetime.
// Unlike cloud E2B it has its own endpoint, key, templates and caps, and its
// attempts are ledgered and reconciled under their own provider name.
type AnySandboxProviderConfig struct {
	APIKeyFile  string
	Template    string
	OMPTemplate string
	// BaseURL is the control-plane URL and may carry a path, such as a local
	// keyring relay route (http://127.0.0.1:7700/<role>/anysandbox/e2b).
	BaseURL string
	// Domain is the envd host suffix (https://<port>-<sandbox>.<domain>) used
	// when a create or connect response names no domain. A response's own
	// domain wins: AnySandbox answers e2b.app for a sandbox E2B runs (#2917).
	// It is required so a response without a domain never sends the sandbox
	// token to E2B's default domain.
	Domain string
	// Cost is this provider's own compute-dollar cap, separate from cloud
	// E2B's. Its zero value denies every provision, as for E2B.
	Cost ExecBackendCostConfig
}

// AnySandboxProviderSection names the provider's config.toml section.
func AnySandboxProviderSection() string {
	return "[remote_exec." + RemoteExecProviderAnySandbox + "]"
}

// parseAnySandboxProviderKey parses one key of the section, named in errors
// as it was written. Unknown keys are ignored so the section stays
// forward-compatible, like the other provider sections.
func parseAnySandboxProviderKey(anySandbox *AnySandboxProviderConfig, section, key, value string) error {
	switch key {
	case "cost_max_reserved_usd", "cost_per_attempt_usd", "cost_per_hour_usd":
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return fmt.Errorf("parse %s.%s: expected a number: %w", section, key, err)
		}
		switch key {
		case "cost_max_reserved_usd":
			anySandbox.Cost.MaxReservedUSD = parsed
		case "cost_per_attempt_usd":
			anySandbox.Cost.PerAttemptUSD = parsed
		default:
			anySandbox.Cost.PerHourUSD = parsed
		}
		return nil
	case "cost_max_concurrent":
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("parse %s.cost_max_concurrent: expected an integer: %w", section, err)
		}
		anySandbox.Cost.MaxConcurrent = parsed
		return nil
	}
	fields := map[string]*string{
		"api_key_file": &anySandbox.APIKeyFile, "template": &anySandbox.Template, "omp_template": &anySandbox.OMPTemplate,
		"base_url": &anySandbox.BaseURL, "domain": &anySandbox.Domain,
	}
	field, ok := fields[key]
	if !ok {
		return nil
	}
	parsed, err := parseConfigString(value)
	if err != nil {
		return fmt.Errorf("parse %s.%s: %w", section, key, err)
	}
	*field = strings.TrimSpace(parsed)
	return nil
}

// validate checks the section without reading its API key, so a declared
// AnySandbox provider cannot break a home that never uses it.
func (anySandbox AnySandboxProviderConfig) validate() error {
	section := AnySandboxProviderSection()
	if anySandbox.APIKeyFile == "" || !filepath.IsAbs(anySandbox.APIKeyFile) {
		return fmt.Errorf("%s.api_key_file must be an absolute path", section)
	}
	if anySandbox.Template == "" {
		return fmt.Errorf("%s.template is required", section)
	}
	if anySandbox.BaseURL == "" {
		return fmt.Errorf("%s.base_url is required: AnySandbox has no default endpoint", section)
	}
	if err := validateE2BBaseURL(anySandbox.BaseURL); err != nil {
		return fmt.Errorf("%s.base_url: %w", section, err)
	}
	if anySandbox.Domain == "" {
		return fmt.Errorf("%s.domain is required: it is the envd host suffix when a response names no domain, and without it the sandbox token would go to E2B's domain", section)
	}
	if err := execbackend.ValidateSandboxDomain(anySandbox.Domain); err != nil {
		return fmt.Errorf("%s.domain: %w", section, err)
	}
	if err := anySandbox.Cost.Validate(); err != nil {
		return fmt.Errorf("%s: %w", section, err)
	}
	return nil
}
