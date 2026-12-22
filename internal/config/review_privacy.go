package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Values of [repos."owner/repo".review] private_evidence (#3270).
const (
	ReviewPrivateEvidenceAllowed = "allowed"
	ReviewPrivateEvidenceRefuse  = "refuse"
)

// ReviewPrivacy is what a repository declares about the text and files a
// review request may hand to a reviewer (#3270). The zero value, no limits, is
// the default.
type ReviewPrivacy struct {
	// RefusePrivateEvidence refuses `review request --evidence-manifest`.
	RefusePrivateEvidence bool
	// MessageFilter is the absolute path of a program that receives the
	// requester's text on stdin and returns the text to use on stdout.
	MessageFilter string
}

// ReviewPrivacy returns repo's review privacy settings. Repository names match
// case-insensitively, as GitHub's do. A declaration that could not be read, or
// sections in different casing that name different filters, is an error:
// whoever wrote it meant to restrict what reviews carry, so callers must
// refuse the request.
func (c ReviewConfig) ReviewPrivacy(repo string) (ReviewPrivacy, error) {
	var privacy ReviewPrivacy
	repo = strings.TrimSpace(repo)
	for name, override := range c.repos {
		if !strings.EqualFold(name, repo) {
			continue
		}
		if override.privacyErr != nil {
			return ReviewPrivacy{}, fmt.Errorf("[repos.%q.review] %w", name, override.privacyErr)
		}
		if override.privateEvidence == ReviewPrivateEvidenceRefuse {
			privacy.RefusePrivateEvidence = true
		}
		if override.messageFilter == "" {
			continue
		}
		if privacy.MessageFilter != "" && privacy.MessageFilter != override.messageFilter {
			return ReviewPrivacy{}, fmt.Errorf("[repos.%q.review] is declared more than once with different message_filter programs", name)
		}
		privacy.MessageFilter = override.messageFilter
	}
	return privacy, nil
}

// LoadReviewPrivacy reads repo's review privacy settings from the config file.
// Like LoadReviewExecution it fails closed: an unreadable config file, or
// either key misplaced in the global [review] section, is an error.
func LoadReviewPrivacy(paths Paths, repo string) (ReviewPrivacy, error) {
	cfg, err := LoadReviewConfig(paths)
	if err != nil && cfg.repos == nil {
		return ReviewPrivacy{}, fmt.Errorf("load review privacy settings: %w", err)
	}
	for _, key := range []string{"private_evidence", "message_filter"} {
		if misplaced := findReviewConfigFieldError(err, key); misplaced != nil {
			return ReviewPrivacy{}, misplaced
		}
	}
	return cfg.ReviewPrivacy(repo)
}

// applyReviewPrivacyField reads private_evidence or message_filter. An error is
// sticky, so a later valid line never lifts it, and stays on this repository.
func applyReviewPrivacyField(override *reviewPolicyOverride, key, value string) {
	parsed, err := parseConfigString(value)
	parsed = strings.TrimSpace(parsed)
	if err == nil {
		switch key {
		case "private_evidence":
			if parsed != ReviewPrivateEvidenceAllowed && parsed != ReviewPrivateEvidenceRefuse {
				err = fmt.Errorf("unsupported value %q: use %q or %q", parsed, ReviewPrivateEvidenceAllowed, ReviewPrivateEvidenceRefuse)
			}
		case "message_filter":
			if !filepath.IsAbs(parsed) {
				err = fmt.Errorf("%q is not an absolute path to a program", parsed)
			}
		}
	}
	if err != nil {
		override.privacyErr = errors.Join(override.privacyErr, fmt.Errorf("%s: %w", key, err))
		return
	}
	if key == "private_evidence" {
		override.privateEvidence = parsed
	} else {
		override.messageFilter = parsed
	}
}
