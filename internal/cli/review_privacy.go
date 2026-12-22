package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
)

// reviewMessageFilteredEventKind records, on the review job, how many values
// the repository's message_filter masked, by kind and never the values (#3270).
const reviewMessageFilteredEventKind = "review_message_filtered"

var (
	reviewMessageFilterTimeout = 60 * time.Second
	reviewMessageFilterCount   = regexp.MustCompile(`^([a-z][a-z0-9_ ]{0,31}): ([0-9]{1,9})$`)
)

// applyReviewPrivacy enforces repo's review privacy settings on a request
// (#3270) before anything is claimed, stored or sent: it refuses private
// evidence where the repository does, and replaces every non-empty text with
// the output of the repository's message_filter. It returns the counts the
// filter reported as the event to record on the job, or none when no text was
// filtered.
func applyReviewPrivacy(ctx context.Context, paths config.Paths, repo string, privateEvidence bool, texts ...*string) ([]db.JobEvent, error) {
	privacy, err := config.LoadReviewPrivacy(paths, repo)
	if err != nil {
		return nil, fmt.Errorf("review of %s refused: its privacy settings are unreadable: %w", repo, err)
	}
	if privateEvidence && privacy.RefusePrivateEvidence {
		return nil, fmt.Errorf("review of %s refused: its configuration does not allow private evidence files (private_evidence = %q)", repo, config.ReviewPrivateEvidenceRefuse)
	}
	if privacy.MessageFilter == "" {
		return nil, nil
	}
	ran := false
	totals := map[string]int{}
	for _, text := range texts {
		if strings.TrimSpace(*text) == "" {
			continue
		}
		filtered, err := runReviewMessageFilter(ctx, privacy.MessageFilter, *text, totals)
		if err != nil {
			return nil, fmt.Errorf("review of %s refused: its message filter %s failed, so the message was not sent: %w", repo, privacy.MessageFilter, err)
		}
		*text, ran = filtered, true
	}
	if !ran {
		return nil, nil
	}
	parts := make([]string, 0, len(totals))
	for kind, count := range totals {
		parts = append(parts, fmt.Sprintf("%s: %d", kind, count))
	}
	slices.Sort(parts)
	counts := strings.Join(parts, ", ")
	if counts == "" {
		counts = "it reported no counts"
	}
	return []db.JobEvent{{Kind: reviewMessageFilteredEventKind,
		Message: fmt.Sprintf("the request text passed %s's message filter: %s", repo, counts)}}, nil
}

// reviewTextFilter is the engine's FilterReviewText: the same rules, read from
// configFile, for a review that a pull request comment asks for. The caller
// names the exact file; an empty name means it could not be resolved.
func reviewTextFilter(configFile string) func(context.Context, string, string) (string, *db.JobEvent, error) {
	return func(ctx context.Context, repo, text string) (string, *db.JobEvent, error) {
		if configFile == "" {
			return text, nil, fmt.Errorf("review of %s refused: the config file with its privacy settings could not be located", repo)
		}
		events, err := applyReviewPrivacy(ctx, config.Paths{ConfigFile: configFile}, repo, false, &text)
		if err != nil || len(events) == 0 {
			return text, nil, err
		}
		return text, &events[0], nil
	}
}

// runReviewMessageFilter runs the filter once and adds its `kind: N` stderr
// lines to totals. Nothing else the program printed may leave this function:
// its output can hold the very values it was asked to mask.
func runReviewMessageFilter(ctx context.Context, program, text string, totals map[string]int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, reviewMessageFilterTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program)
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader(text)
	// A descendant holding the pipes open must not outlive the timeout.
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("it did not finish: %w", ctx.Err())
		}
		return "", err
	}
	filtered := strings.TrimSpace(stdout.String())
	if filtered == "" {
		return "", errors.New("it returned no text")
	}
	if !utf8.ValidString(filtered) {
		return "", errors.New("it returned text that is not UTF-8")
	}
	for _, line := range strings.Split(stderr.String(), "\n") {
		if match := reviewMessageFilterCount.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			count, _ := strconv.Atoi(match[2])
			totals[match[1]] += count
		}
	}
	return filtered, nil
}
