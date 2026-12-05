package cli

import (
	"regexp"
	"strings"
)

// askPullRequestRef matches a pull request named in an ask message: "#123",
// "owner/repo#123", "PR 123", "PR #123", "pull request 123", or a
// ".../pull/123" URL. A "#" after a word character counts only in the
// owner/repo#N form, so "C#12" and an "&#35;" entity do not match.
var askPullRequestRef = regexp.MustCompile(`(?i)(^|[^\w&])#\d+\b|\b[\w.-]+/[\w.-]+#\d+\b|\bpr\s*#?\d+\b|\bpull\s+request\s*#?\d+\b|/pull/\d+\b`)

// askReviewWord matches "review" as a word, including "reviews", "reviewed"
// and "reviewing", but not "preview".
var askReviewWord = regexp.MustCompile(`(?i)\breview(s|ed|ing)?\b`)

// looksLikePullRequestReview reports whether an ask message requests a review
// of a specific pull request. `ask` binds no head (#2905): a review sent
// through it reviews whatever commit it resolves, and its run records no pull
// request, so such a request belongs to `gitmoot review request`.
func looksLikePullRequestReview(message string) bool {
	message = strings.TrimSpace(message)
	return askReviewWord.MatchString(message) && askPullRequestRef.MatchString(message)
}
