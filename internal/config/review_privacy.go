package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Values of [repos."owner/repo".review] private_evidence (#3270).
const (
	ReviewPrivateEvidenceAllowed = "allowed"
	ReviewPrivateEvidenceRefuse  = "refuse"
)

const (
	privateEvidenceKey = "private_evidence"
	messageFilterKey   = "message_filter"
)

var reviewPrivacyKeys = []string{privateEvidenceKey, messageFilterKey}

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

// LoadReviewPrivacy reads repo's review privacy settings from the config file.
// Repository names match case-insensitively, as GitHub's do.
//
// It fails closed: whoever names one of these keys meant to restrict what
// reviews carry, so a declaration that sets nothing is an error and the caller
// must refuse the request. For that it reads the strict TOML decode, where
// every spelling of a key (quoted, dotted, inline table) is the same key, and
// not the line-by-line review loader, which skips what it does not recognise.
// In a file that is not valid TOML no value can be trusted, so a line that
// names a key refuses the repositories it may belong to.
func LoadReviewPrivacy(paths Paths, repo string) (ReviewPrivacy, error) {
	content, err := readConfigFile(paths.ConfigFile)
	if err != nil {
		if os.IsNotExist(err) {
			return ReviewPrivacy{}, nil
		}
		return ReviewPrivacy{}, fmt.Errorf("load review privacy settings: %w", err)
	}
	repo = strings.TrimSpace(repo)
	file, _ := loadReviewTOML(paths.ConfigFile, []byte(content))
	if file.err != nil {
		if key := brokenFileNamesReviewPrivacy(content, repo); key != "" {
			return ReviewPrivacy{}, fmt.Errorf("%s cannot be read: the config file is not valid TOML: %w", key, file.err)
		}
		return ReviewPrivacy{}, nil
	}
	var privacy ReviewPrivacy
	for name, value := range file.decoded {
		if name != "repos" {
			if key := namedReviewPrivacyKey(value); key != "" {
				return ReviewPrivacy{}, misplacedReviewPrivacyKey(key)
			}
			if key := reviewPrivacyKeyOf(name); key != "" {
				return ReviewPrivacy{}, misplacedReviewPrivacyKey(key)
			}
			continue
		}
		repos, ok := value.(map[string]any)
		if !ok {
			if key := namedReviewPrivacyKey(value); key != "" {
				return ReviewPrivacy{}, misplacedReviewPrivacyKey(key)
			}
			continue
		}
		for name, value := range repos {
			if !strings.EqualFold(strings.TrimSpace(name), repo) {
				// Another repository's setting, unless the name is not one.
				if key := reviewPrivacyKeyOf(name); key != "" {
					return ReviewPrivacy{}, misplacedReviewPrivacyKey(key)
				}
				if key := namedReviewPrivacyKey(value); key != "" && !strings.Contains(name, "/") {
					return ReviewPrivacy{}, misplacedReviewPrivacyKey(key)
				}
				continue
			}
			section, ok := value.(map[string]any)
			if !ok {
				if key := namedReviewPrivacyKey(value); key != "" {
					return ReviewPrivacy{}, misplacedReviewPrivacyKey(key)
				}
				continue
			}
			if err := addReviewPrivacy(&privacy, section); err != nil {
				return ReviewPrivacy{}, fmt.Errorf("[repos.%q.review] %w", name, err)
			}
		}
	}
	return privacy, nil
}

// addReviewPrivacy adds one repository table's settings to privacy. Sections
// that spell the repository in different casing add up; two different filters
// are an error.
func addReviewPrivacy(privacy *ReviewPrivacy, section map[string]any) error {
	for name, value := range section {
		review, ok := value.(map[string]any)
		if name == "review" && ok {
			for name, value := range review {
				switch name {
				case privateEvidenceKey:
					switch value {
					case ReviewPrivateEvidenceRefuse:
						privacy.RefusePrivateEvidence = true
					case ReviewPrivateEvidenceAllowed:
					default:
						return fmt.Errorf("%s: unsupported value %v: use %q or %q", name, value, ReviewPrivateEvidenceAllowed, ReviewPrivateEvidenceRefuse)
					}
				case messageFilterKey:
					program, _ := value.(string)
					if !filepath.IsAbs(program) {
						return fmt.Errorf("%s: %v is not an absolute path to a program", name, value)
					}
					if privacy.MessageFilter != "" && privacy.MessageFilter != program {
						return fmt.Errorf("%s: the repository is declared more than once with different programs", name)
					}
					privacy.MessageFilter = program
				default:
					if key := namedReviewPrivacyKey(value); key != "" {
						return misplacedReviewPrivacyKey(key)
					}
				}
			}
			continue
		}
		key := reviewPrivacyKeyOf(name)
		if key == "" {
			key = namedReviewPrivacyKey(value)
		}
		if key != "" {
			return misplacedReviewPrivacyKey(key)
		}
	}
	return nil
}

func misplacedReviewPrivacyKey(key string) error {
	return fmt.Errorf("%s is repository-scoped: set it in [repos.\"owner/repo\".review]", key)
}

func reviewPrivacyKeyOf(name string) string {
	for _, key := range reviewPrivacyKeys {
		if strings.TrimSpace(name) == key {
			return key
		}
	}
	return ""
}

// namedReviewPrivacyKey returns a privacy key that value holds at any depth.
func namedReviewPrivacyKey(value any) string {
	for _, key := range reviewPrivacyKeys {
		if valueNamesKey(value, key) {
			return key
		}
	}
	return ""
}

// brokenFileNamesReviewPrivacy returns the privacy key that a line of a file
// TOML rejects names for repo. A line belongs to another repository only under
// an intact section header that names one: after a line that may be a damaged
// header, the owner is unknown and every repository is refused.
func brokenFileNamesReviewPrivacy(content, repo string) string {
	repo = strings.ToLower(repo)
	header := ""
	for _, line := range strings.Split(strings.ToLower(content), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		text, _, _ := strings.Cut(line, "#")
		text = strings.TrimSpace(text)
		switch {
		case strings.HasPrefix(text, "[") && strings.HasSuffix(text, "]"):
			header = text
		case strings.HasPrefix(text, "["), !strings.Contains(text, "=") && strings.Contains(text, "]"),
			!strings.Contains(text, "=") && strings.Contains(text, "repos"):
			header = ""
		}
		for _, key := range reviewPrivacyKeys {
			if !strings.Contains(line, key) {
				continue
			}
			if strings.Contains(header, repo) || strings.Contains(line, repo) || !strings.Contains(header, "/") {
				return key
			}
		}
	}
	return ""
}
