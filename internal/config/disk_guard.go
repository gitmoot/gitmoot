package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultDiskGuardMinFreeBytes leaves enough absolute headroom for SQLite,
	// logs, and ordinary checkout growth on small filesystems.
	DefaultDiskGuardMinFreeBytes uint64 = 2 << 30
	// DefaultDiskGuardMinFreePercent scales the floor on larger filesystems where
	// a fixed byte reserve would be too small relative to agent cache growth.
	DefaultDiskGuardMinFreePercent = 5.0
	// DefaultReviewWorktreeMinFreeBytes is the free space an exact-head review
	// needs before it allocates its read-only worktree (checkout plus the
	// builds and tests the reviewer runs in it).
	DefaultReviewWorktreeMinFreeBytes uint64 = 5 << 30
	// MinReviewWorktreeMinFreeBytes is the lowest accepted setting (#2513):
	// small single-tenant homes may lower the review floor, not remove it.
	MinReviewWorktreeMinFreeBytes uint64 = 1 << 30
)

// DiskGuardPolicy controls the default-on dispatch guard for the filesystem
// holding the Gitmoot home and its worktrees.
type DiskGuardPolicy struct {
	Enabled        bool
	MinFreeBytes   uint64
	MinFreePercent float64
	// RemoteReviews ([disk_guard] remote_reviews, default false) lets queued
	// reviews move to E2B in the warning band, within the [remote_exec] cost cap.
	// The hard dispatch floor still blocks remote controller writes.
	RemoteReviews bool
	// RemoteReviewsBelowBytes ([disk_guard] remote_reviews_below_bytes, default
	// 0 = off) moves queued REVIEWS to the remote backend once free space is
	// below this many bytes, before the dispatch floor above pauses anything
	// (#2372). Other jobs keep dispatching locally until MinFreeBytes /
	// MinFreePercent. It requires RemoteReviews and must be above MinFreeBytes.
	RemoteReviewsBelowBytes uint64
	// ReviewWorktreeMinFreeBytes ([disk_guard] review_worktree_min_free_bytes,
	// default 5 GiB, at least 1 GiB) is the free space a review needs before
	// it allocates its read-only worktree (#2513).
	ReviewWorktreeMinFreeBytes uint64
}

func DefaultDiskGuardPolicy() DiskGuardPolicy {
	return DiskGuardPolicy{
		Enabled:        true,
		MinFreeBytes:   DefaultDiskGuardMinFreeBytes,
		MinFreePercent: DefaultDiskGuardMinFreePercent,

		ReviewWorktreeMinFreeBytes: DefaultReviewWorktreeMinFreeBytes,
	}
}

// LoadDiskGuardPolicy reads the independent [disk_guard] section. Missing
// configuration keeps the guard enabled with conservative defaults.
func LoadDiskGuardPolicy(paths Paths) (DiskGuardPolicy, error) {
	policy := DefaultDiskGuardPolicy()
	content, err := readConfigFile(paths.ConfigFile)
	if err != nil {
		if os.IsNotExist(err) {
			return policy, nil
		}
		return DiskGuardPolicy{}, fmt.Errorf("read disk guard config: %w", err)
	}

	current := ""
	for _, raw := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(stripConfigComment(raw))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasSuffix(line, "]") {
				current = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
			} else {
				current = ""
			}
			continue
		}
		if current != "disk_guard" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "enabled":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return DiskGuardPolicy{}, fmt.Errorf("parse [disk_guard].enabled: %w", err)
			}
			policy.Enabled = parsed
		case "min_free_bytes":
			parsed, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return DiskGuardPolicy{}, fmt.Errorf("parse [disk_guard].min_free_bytes: %w", err)
			}
			policy.MinFreeBytes = parsed
		case "remote_reviews":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return DiskGuardPolicy{}, fmt.Errorf("parse [disk_guard].remote_reviews: %w", err)
			}
			policy.RemoteReviews = parsed
		case "remote_reviews_below_bytes":
			parsed, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return DiskGuardPolicy{}, fmt.Errorf("parse [disk_guard].remote_reviews_below_bytes: %w", err)
			}
			policy.RemoteReviewsBelowBytes = parsed
		case "review_worktree_min_free_bytes":
			parsed, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return DiskGuardPolicy{}, fmt.Errorf("parse [disk_guard].review_worktree_min_free_bytes: %w", err)
			}
			policy.ReviewWorktreeMinFreeBytes = parsed
		case "min_free_percent":
			parsed, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return DiskGuardPolicy{}, fmt.Errorf("parse [disk_guard].min_free_percent: %w", err)
			}
			policy.MinFreePercent = parsed
		}
	}
	if err := validateDiskGuardPolicy(policy); err != nil {
		return DiskGuardPolicy{}, err
	}
	return policy, nil
}

func validateDiskGuardPolicy(policy DiskGuardPolicy) error {
	if math.IsNaN(policy.MinFreePercent) || math.IsInf(policy.MinFreePercent, 0) ||
		policy.MinFreePercent < 0 || policy.MinFreePercent > 100 {
		return fmt.Errorf("disk_guard.min_free_percent must be between 0 and 100")
	}
	if policy.Enabled && policy.MinFreeBytes == 0 && policy.MinFreePercent == 0 {
		return fmt.Errorf("disk_guard requires min_free_bytes or min_free_percent when enabled")
	}
	if policy.ReviewWorktreeMinFreeBytes < MinReviewWorktreeMinFreeBytes {
		return fmt.Errorf("disk_guard.review_worktree_min_free_bytes (%d) must be at least %d (1 GiB)", policy.ReviewWorktreeMinFreeBytes, MinReviewWorktreeMinFreeBytes)
	}
	if policy.RemoteReviewsBelowBytes > 0 {
		if !policy.RemoteReviews {
			return fmt.Errorf("disk_guard.remote_reviews_below_bytes requires remote_reviews = true")
		}
		if policy.RemoteReviewsBelowBytes <= policy.MinFreeBytes {
			return fmt.Errorf("disk_guard.remote_reviews_below_bytes (%d) must be above min_free_bytes (%d)", policy.RemoteReviewsBelowBytes, policy.MinFreeBytes)
		}
	}
	return nil
}
