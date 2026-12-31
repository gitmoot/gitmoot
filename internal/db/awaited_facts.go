package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/orgrole"
	"github.com/gitmoot/gitmoot/internal/reviewseverity"
)

const (
	AwaitedFactSubjectReviewVerdict = "review_verdict"

	AwaitedFactStateWaiting    = "waiting"
	AwaitedFactStateSatisfied  = "satisfied"
	AwaitedFactStateExpired    = "expired"
	AwaitedFactStateSuperseded = "superseded"
)

// AwaitedFact is one bounded durable interest. Terminal rows remain queryable;
// expiration is never represented by deletion or silent omission.
type AwaitedFact struct {
	ID               int64  `json:"id"`
	WaiterRole       string `json:"waiter_role"`
	SubjectKind      string `json:"subject_kind"`
	SubjectKey       string `json:"subject_key"`
	Deadline         string `json:"deadline"`
	State            string `json:"state"`
	ResolutionDetail string `json:"resolution_detail,omitempty"`
	SatisfiedAt      string `json:"satisfied_at,omitempty"`
	ExpiredAt        string `json:"expired_at,omitempty"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
}

type AwaitedFactSubscription struct {
	WaiterRole  string
	SubjectKind string
	SubjectKey  string
	Deadline    time.Time
	// Precondition, when set on a review verdict subscription, commits it only
	// if Check holds inside the same write transaction, after the INSERT took
	// the write lock; otherwise nothing is written and the call returns
	// ErrAwaitedFactPreconditionFailed (#2854). A caller that decides from the
	// pull request's reviews and the verdict that answers the key can then
	// never commit a wake its decision no longer supports.
	Precondition *AwaitedFactPrecondition
}

// AwaitedFactPrecondition is checked under the subscription's write lock.
// When AbsentReviewRequest names a review request subject key, a claim row
// for it fails the precondition. Check then receives the id of the job whose
// verdict answers the subscription key (empty when none does) and every
// review job of Repo#PullRequest, newest first; it must be a pure function of
// those arguments.
type AwaitedFactPrecondition struct {
	Repo                string
	PullRequest         int
	AbsentReviewRequest string
	Check               func(canonicalJobID string, reviewJobs []Job) bool
}

// ErrAwaitedFactPreconditionFailed reports that an AwaitedFactSubscription's
// precondition did not hold at commit; nothing was committed.
var ErrAwaitedFactPreconditionFailed = errors.New("awaited fact subscription precondition no longer holds")

// AwaitedFactWakePayload is the durable outbox representation. SubjectKey is
// always produced by the same constructor used by subscriptions and review
// producers; delivery never restates it from separate fields.
type AwaitedFactWakePayload struct {
	ID                  int64  `json:"id"`
	WaiterRole          string `json:"waiter_role"`
	SubjectKind         string `json:"subject_kind"`
	SubjectKey          string `json:"subject_key"`
	State               string `json:"state"`
	JobID               string `json:"job_id,omitempty"`
	LifecycleGeneration int64  `json:"lifecycle_generation,omitempty"`
	Detail              string `json:"detail,omitempty"`
	// Alert is what the waiter must not miss (#2483); the delivered prompt
	// renders it first, ahead of the subject key and Detail.
	Alert string `json:"alert,omitempty"`
}

// ReviewVerdictSubjectKey is the single source of truth for a review wait's
// repo/PR/head identity. The exact head is part of the key, so an old verdict
// cannot satisfy a newer-head subscription.
func ReviewVerdictSubjectKey(repo string, pullRequest int, headSHA string) (string, error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	if parts := strings.Split(repo, "/"); len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(repo, "#@ \t\r\n") {
		return "", fmt.Errorf("review verdict repo must be owner/repo")
	}
	if pullRequest <= 0 {
		return "", fmt.Errorf("review verdict pull request must be positive")
	}
	if headSHA == "" || strings.ContainsAny(headSHA, "#@ \t\r\n") {
		return "", fmt.Errorf("review verdict head SHA is required")
	}
	return fmt.Sprintf("%s#%d@%s", repo, pullRequest, headSHA), nil
}

// HasReviewSubscription identifies recipients already owed an exact-head fact
// notice, so the legacy review-verdict observer path cannot notify them twice.
func (s *Store) HasReviewSubscription(ctx context.Context, role, repo string, pr int, head, purpose string) (bool, error) {
	bare, err := ReviewVerdictSubjectKey(repo, pr, head)
	if err != nil {
		return false, err
	}
	scoped, err := ReviewRequestSubjectKey(repo, pr, head, purpose)
	if err != nil {
		return false, err
	}
	var exists bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM awaited_facts
		WHERE waiter_role = ? AND subject_kind = ? AND subject_key IN (?, ?)
		AND state IN ('waiting', 'satisfied'))`,
		strings.ToLower(strings.TrimSpace(role)), AwaitedFactSubjectReviewVerdict, bare, scoped).Scan(&exists)
	return exists, err
}

// parseReviewVerdictSubjectKey is the exact inverse of the two constructors
// above: it accepts the bare repo#pr@head key and the purpose-scoped
// repo#pr@head|purpose key the review router subscribes with.
// ParseReviewVerdictSubjectKey exposes the subject a key names, so a reader
// can render it without re-deriving the key format. Purpose is read separately
// with ReviewVerdictKeyPurpose because the bare key carries none.
func ParseReviewVerdictSubjectKey(key string) (repo string, pullRequest int, headSHA string, err error) {
	return parseReviewVerdictSubjectKey(key)
}

// ReviewVerdictKeyPurpose is the exported form of the purpose a subject key is
// scoped to. A BARE key returns "" - scoped to no purpose means ANY purpose,
// not a shorthand for DefaultReviewPurpose; conflating the two would let a bare
// `org await review` wait be satisfied only by code verdicts.
func ReviewVerdictKeyPurpose(key string) string {
	return reviewVerdictKeyPurpose(key)
}

func parseReviewVerdictSubjectKey(key string) (repo string, pullRequest int, headSHA string, err error) {
	key = strings.TrimSpace(key)
	base, purpose, scoped := strings.Cut(key, "|")
	if scoped {
		purpose = strings.ToLower(strings.TrimSpace(purpose))
		if purpose == "" || strings.ContainsAny(purpose, "#@ \t\r\n") {
			return "", 0, "", fmt.Errorf("invalid review verdict subject key %q", key)
		}
	}
	at := strings.LastIndexByte(base, '@')
	if at <= 0 {
		return "", 0, "", fmt.Errorf("invalid review verdict subject key %q", key)
	}
	hash := strings.LastIndexByte(base[:at], '#')
	if hash <= 0 || hash >= at-1 {
		return "", 0, "", fmt.Errorf("invalid review verdict subject key %q", key)
	}
	pullRequest, err = strconv.Atoi(base[hash+1 : at])
	if err != nil {
		return "", 0, "", fmt.Errorf("invalid review verdict subject key %q", key)
	}
	repo = base[:hash]
	headSHA = base[at+1:]
	want, err := ReviewVerdictSubjectKey(repo, pullRequest, headSHA)
	if err != nil || want != base {
		return "", 0, "", fmt.Errorf("invalid review verdict subject key %q", key)
	}
	return repo, pullRequest, headSHA, nil
}

// reviewVerdictKeyPurpose returns the purpose a subject key is scoped to, or ""
// for the bare any-purpose key that `org await review` uses.
func reviewVerdictKeyPurpose(key string) string {
	_, purpose, scoped := strings.Cut(strings.TrimSpace(key), "|")
	if !scoped {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(purpose))
}

// reviewPayloadServesPurpose reports whether a verdict answers the question a
// waiter asked. A bare key accepts any purpose, preserving the historical
// contract; a purposed key accepts only its own. A verdict that recorded no
// purpose is treated as the default review purpose, so router waits and
// pre-router verdicts still meet.
func reviewPayloadServesPurpose(payload reviewVerdictPayload, want string) bool {
	if want == "" {
		// A whole-head wait is never answered by one part of a split review
		// (#2372).
		return NormalizeReviewPart(payload.ReviewPart) == ""
	}
	return ReviewRequestPurpose(payload.ReviewPurpose, payload.PostMergeReview, payload.ReviewPart) == want
}

// postMergePurposeSuffix scopes a post-merge review (#2265) apart from the
// pre-merge review of the same head and purpose. Without it the post-merge
// request would attach to the earlier claim and its verdict, and never run.
const postMergePurposeSuffix = "-post-merge"

// ReviewRequestPurpose is the purpose component of a review request's claim and
// purpose-scoped verdict key. Every site that builds that key from a request or
// a stored review payload must go through it, so claim, subscription, verdict
// resolution and release always agree.
func ReviewRequestPurpose(purpose string, postMerge bool, part string) string {
	purpose = strings.ToLower(strings.TrimSpace(purpose))
	if purpose == "" {
		purpose = DefaultReviewPurpose
	}
	if postMerge {
		purpose += postMergePurposeSuffix
	}
	if part = NormalizeReviewPart(part); part != "" {
		purpose += reviewPartSeparator + part
	}
	return purpose
}

// reviewPartSeparator scopes one part of a split review (#2372) apart from the
// other parts of the same head and purpose. Without it every part after the
// first attaches to the first part's claim and is refused as a duplicate by
// remote admission. The same part twice is still one subject.
const reviewPartSeparator = "~"

// reviewPartPattern is the accepted part label after lowercasing: a short slug
// of letters, digits and dashes (for example "mm-12-mm-15" or "cross"). It can
// never contain a key separator ("|", "#", "@", "~") or whitespace.
var reviewPartPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

// NormalizeReviewPart lowercases and trims a part label. It returns "" for no
// part. Callers validate with ValidReviewPart before storing one.
func NormalizeReviewPart(part string) string {
	return strings.ToLower(strings.TrimSpace(part))
}

// ValidReviewPart reports whether a non-empty part label is acceptable.
func ValidReviewPart(part string) bool {
	return reviewPartPattern.MatchString(NormalizeReviewPart(part))
}

// verdictHistoryPurpose is the purpose a stored verdict is indexed under in
// verdict history (loop detection, reviewer selection, delta baselines). A
// post-merge verdict gets the scoped purpose, so it neither blocks nor answers
// a pre-merge request at the same head, and vice versa. An unrecorded purpose
// on a pre-merge verdict stays "" so legacy consumers keep defaulting it.
func verdictHistoryPurpose(purpose string, postMerge bool, part string) string {
	if postMerge || NormalizeReviewPart(part) != "" {
		return ReviewRequestPurpose(purpose, postMerge, part)
	}
	return strings.ToLower(strings.TrimSpace(purpose))
}

// DefaultReviewPurpose is the purpose a review carries when none was recorded.
const DefaultReviewPurpose = "code"

func normalizeAwaitedFactSubscription(request AwaitedFactSubscription) (AwaitedFactSubscription, error) {
	request.WaiterRole = strings.ToLower(strings.TrimSpace(request.WaiterRole))
	request.SubjectKind = strings.ToLower(strings.TrimSpace(request.SubjectKind))
	request.SubjectKey = strings.TrimSpace(request.SubjectKey)
	if request.WaiterRole == "" {
		return request, errors.New("awaited fact waiter role is required")
	}
	if request.Deadline.IsZero() {
		return request, errors.New("awaited fact deadline is required")
	}
	request.Deadline = request.Deadline.UTC()
	if !request.Deadline.After(time.Now().UTC()) {
		return request, errors.New("awaited fact deadline must be in the future")
	}
	switch request.SubjectKind {
	case AwaitedFactSubjectReviewVerdict:
		if _, _, _, err := parseReviewVerdictSubjectKey(request.SubjectKey); err != nil {
			return request, err
		}
	default:
		return request, fmt.Errorf("unsupported awaited fact subject kind %q", request.SubjectKind)
	}
	return request, nil
}

// SubscribeAwaitedFact atomically inserts the interest and rechecks canonical
// state before commit. SQLite serializes a concurrent producer against this
// write transaction: either its fact is visible to the recheck, or its commit
// runs afterward and resolves the newly committed waiting row.
// SubscribeAwaitedFact also returns the headless review rows the resolver passed
// over, so the caller - which can reach workflow, as this package cannot - can
// state each exclusion instead of leaving the row silently invisible (#2008).
func (s *Store) SubscribeAwaitedFact(ctx context.Context, request AwaitedFactSubscription) (AwaitedFact, []HeadlessReviewSkip, error) {
	request, err := normalizeAwaitedFactSubscription(request)
	if err != nil {
		return AwaitedFact{}, nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AwaitedFact{}, nil, err
	}
	defer tx.Rollback()

	// One live wait per (role, subject) - idx_awaited_facts_live_subject. Callers
	// dedup by reading the waiting rows first, but two concurrent requesters can
	// both read empty and both insert. #2172 round 3: the loser surfaced the raw
	// SQLite constraint error, which reads as a bug to the caller; the correct
	// answer is the attach the dedup would have produced. ON CONFLICT keeps this
	// one statement, so the resolution is atomic rather than a read-after-error
	// that a third writer could invalidate.
	//
	// #2176: the deadline only ever EXTENDS. Overwriting it with the joiner's
	// shortened the winner's wait - a requester that asked for an hour could be
	// expired early by a later requester asking for a minute.
	row := tx.QueryRowContext(ctx, `
INSERT INTO awaited_facts(waiter_role, subject_kind, subject_key, deadline)
VALUES (?, ?, ?, ?)
ON CONFLICT(waiter_role, subject_kind, subject_key) WHERE state = 'waiting'
DO UPDATE SET deadline = CASE
	WHEN excluded.deadline > awaited_facts.deadline THEN excluded.deadline
	ELSE awaited_facts.deadline END
RETURNING id`, request.WaiterRole, request.SubjectKind, request.SubjectKey, request.Deadline.Format(time.RFC3339Nano))
	// RETURNING, not LastInsertId: SQLite leaves last_insert_rowid() untouched on
	// the DO UPDATE arm, so the loser of the race would otherwise attach to some
	// unrelated row this connection inserted earlier.
	var id int64
	if err := row.Scan(&id); err != nil {
		return AwaitedFact{}, nil, err
	}
	if pre := request.Precondition; pre != nil {
		if request.SubjectKind != AwaitedFactSubjectReviewVerdict {
			return AwaitedFact{}, nil, fmt.Errorf("a subscription precondition applies only to review verdict subscriptions, not %q", request.SubjectKind)
		}
		// The INSERT above holds the write lock, so no producer or enqueue
		// commits between this check and the resolution below.
		if key := pre.AbsentReviewRequest; key != "" {
			var claimed int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM review_requests WHERE subject_key = ?`, key).Scan(&claimed); err != nil {
				return AwaitedFact{}, nil, err
			}
			if claimed != 0 {
				return AwaitedFact{}, nil, ErrAwaitedFactPreconditionFailed
			}
		}
		jobID, _, _, _, err := canonicalReviewVerdictTx(ctx, tx, request.SubjectKey, s.blockingSeverityFor)
		if err != nil {
			return AwaitedFact{}, nil, err
		}
		jobs, err := reviewJobsForPullRequest(ctx, tx, pre.Repo, pre.PullRequest)
		if err != nil {
			return AwaitedFact{}, nil, err
		}
		if !pre.Check(jobID, jobs) {
			return AwaitedFact{}, nil, ErrAwaitedFactPreconditionFailed
		}
	}
	detail, ok, skipped, err := canonicalAwaitedFactTx(ctx, tx, request.SubjectKind, request.SubjectKey, s.blockingSeverityFor)
	if err != nil {
		return AwaitedFact{}, nil, err
	}
	if ok {
		if _, err := satisfyAwaitedFactTx(ctx, tx, id, request.WaiterRole, request.SubjectKind, request.SubjectKey, detail, "", time.Now().UTC()); err != nil {
			return AwaitedFact{}, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AwaitedFact{}, nil, err
	}
	fact, err := s.GetAwaitedFact(ctx, id)
	return fact, skipped, err
}

// HeadlessReviewSkip is a succeeded review row a head-keyed resolver passed over
// because it records no head. It is carried RAW - the id and the flag, nothing
// interpreted - because the rule that turns those into a stated reason lives in
// workflow, and workflow depends on db and never the reverse (#2008). A copy of
// that vocabulary here would be the second definition this campaign exists to
// remove.
type HeadlessReviewSkip struct {
	JobID            string
	ExternallyDriven bool
}

// canonicalAwaitedFactTx also reports the headless review rows it passed over,
// so the caller can say it excluded them. It does NOT report rows at a different
// head: those carry an engine-observed head and are simply not this one.
func canonicalAwaitedFactTx(ctx context.Context, tx *sql.Tx, kind, key string, blockingSeverity func(repo string) string) (string, bool, []HeadlessReviewSkip, error) {
	switch kind {
	case AwaitedFactSubjectReviewVerdict:
		_, detail, ok, skipped, err := canonicalReviewVerdictTx(ctx, tx, key, blockingSeverity)
		return detail, ok, skipped, err
	default:
		return "", false, nil, fmt.Errorf("unsupported awaited fact subject kind %q", kind)
	}
}

// CanonicalReviewVerdictJob names the job whose verdict answers a review
// verdict subject key: the same job a subscription to that key is satisfied
// from, so a caller that reports it and subscribes reports what the wake
// says (#2854). An empty id means no verdict answers the key yet.
func (s *Store) CanonicalReviewVerdictJob(ctx context.Context, subjectKey string) (string, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	jobID, _, _, _, err := canonicalReviewVerdictTx(ctx, tx, subjectKey, s.blockingSeverityFor)
	return jobID, err
}

func canonicalReviewVerdictTx(ctx context.Context, tx *sql.Tx, key string, blockingSeverity func(repo string) string) (string, string, bool, []HeadlessReviewSkip, error) {
	repo, pullRequest, headSHA, err := parseReviewVerdictSubjectKey(key)
	if err != nil {
		return "", "", false, nil, err
	}
	wantPurpose := reviewVerdictKeyPurpose(key)
	rows, err := tx.QueryContext(ctx, `
SELECT id, agent, payload, externally_driven
FROM jobs
WHERE type = 'review' AND state = 'succeeded' AND lower(repo) = ? AND pull_request = ?
ORDER BY updated_at DESC, id DESC`, repo, pullRequest)
	if err != nil {
		return "", "", false, nil, err
	}
	defer rows.Close()
	// The scan is keyed to ONE repo, but reviewVerdictFact consults the resolver
	// per row and the resolver re-reads config from disk on every call (it must,
	// to track a live edit). Left unmemoised this is O(history) filesystem reads
	// while holding the transaction. Resolve once here: one fresh read per
	// transaction, which is the same freshness the single-row producer path gets.
	scanSeverity := blockingSeverity(repo)
	memoized := func(string) string { return scanSeverity }
	var skipped []HeadlessReviewSkip
	for rows.Next() {
		var jobID, agent, payload string
		var externallyDriven bool
		if err := rows.Scan(&jobID, &agent, &payload, &externallyDriven); err != nil {
			return "", "", false, nil, err
		}
		// The headless case is captured BEFORE reviewVerdictFact, because that
		// helper folds an empty head in with three unrelated rejections and
		// returns a bare false, so a row skipped for want of a head is
		// indistinguishable there from malformed junk. It is deliberately not
		// loosened: its job is to decide whether a row IS a verdict.
		//
		// This uses the package's own decode and isFanOut rather than
		// re-stating their conditions, so it adds no second copy of that rule.
		var decoded reviewVerdictPayload
		if err := json.Unmarshal([]byte(payload), &decoded); err == nil &&
			decoded.Result != nil && !decoded.isFanOut() &&
			decoded.Repo != "" && decoded.PullRequest > 0 &&
			strings.TrimSpace(decoded.HeadSHA) == "" {
			skipped = append(skipped, HeadlessReviewSkip{JobID: jobID, ExternallyDriven: externallyDriven})
		}
		fact, ok := reviewVerdictFact(jobID, agent, "succeeded", payload, memoized)
		// The recheck must answer the SAME question the subscription asks. A
		// purpose-scoped key asks "reviewed for this purpose at this head",
		// so matching the head alone lets a code verdict satisfy a security
		// waiter that subscribes after it — the producer-side hole closed at
		// resolveAwaitedReviewFactTx, reopened through the subscribe door
		// (#2172 review round 2).
		if ok && fact.headSHA == headSHA && reviewPayloadServesPurpose(decoded, wantPurpose) {
			return jobID, fact.detail, true, skipped, nil
		}
	}
	return "", "", false, skipped, rows.Err()
}

// reviewVerdictFinding decodes one entry of a result's findings array.
//
// Producers write findings as OBJECTS ({severity,title,...}) or as bare
// STRINGS: workflow.AgentResult.Findings is []json.RawMessage and
// workflow.NamedReviewFindings accepts both. This decoder accepted only
// objects, so a string-findings verdict failed to decode and the row was
// dropped from verdict history entirely - 930 of 3,816 terminal verdicts with
// a real pull request, store-wide, at the time of the fix (#2179). Nothing
// upstream rejects the string form, so the rows were always stored correctly
// and only the reader was wrong: no migration and no backfill.
//
// A string carries no severity. Any other shape - number, array, null, object
// with a non-string severity - is still an error, so a genuinely malformed
// payload stays undecodable rather than silently decoding to nothing, which is
// the distinction the delta router's lossy-history guard depends on.
type reviewVerdictFinding struct {
	Severity string
}

func (f *reviewVerdictFinding) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return err
		}
		f.Severity = ""
		return nil
	}
	var object struct {
		Severity string `json:"severity"`
	}
	if err := json.Unmarshal(trimmed, &object); err != nil {
		return err
	}
	f.Severity = object.Severity
	return nil
}

// ReviewerIdentity resolves the two stored fields for both review routing and
// board exclusion. Only a review without an agent is attributed to its role;
// otherwise the role can be the requester. The bool marks a role attribution.
func ReviewerIdentity(agent, actingOrgRole string) (string, bool) {
	if name := strings.TrimSpace(agent); name != "" {
		return name, false
	}
	role := orgrole.Normalize(actingOrgRole)
	return role, role != ""
}

type reviewVerdictPayload struct {
	Repo        string `json:"repo"`
	PullRequest int    `json:"pull_request"`
	HeadSHA     string `json:"head_sha"`
	// EffectiveRuntime is the runtime the review job actually ran on (#1528),
	// persisted by dispatch for every job. Empty for jobs predating #1528; the
	// review-loop family resolver then falls back to the agent registry default.
	EffectiveRuntime string `json:"effective_runtime"`
	// ActingOrgRole is read so a session review authored by a role rather than an
	// agent survives to the caller, which resolves the two into one identity
	// via ReviewerIdentity (#2008).
	ActingOrgRole string `json:"acting_org_role"`
	// Only the mark matters. Older summaries contain obsolete retry advice.
	ReviewPolicyRefusal *struct{} `json:"review_policy_refusal"`
	// ReviewRefusalFallbacks name the verdict's content-refusal model switches
	// (#3253) in the requester's wake.
	ReviewRefusalFallbacks []string `json:"review_refusal_fallbacks"`
	Result                 *struct {
		Decision string `json:"decision"`
		Severity string `json:"severity,omitempty"`
		// Delegations and FanOut mark a stored coordinator announcement (#1685,
		// retired by #2588): it carries decision "approved" and is not a verdict.
		// No new result carries either, but stored rows still do, sometimes
		// FanOut without the delegations.
		Delegations []json.RawMessage `json:"delegations"`
		FanOut      bool              `json:"fan_out,omitempty"`
		// Findings, TestsRun and Evidence feed the requester's wake (#2171) so a
		// woken seat learns what the verdict rests on without a second lookup.
		Findings []reviewVerdictFinding `json:"findings"`
		TestsRun []string               `json:"tests_run"`
		Evidence string                 `json:"evidence"`
		// RoundCap is the engine's review round cap stamp (#2799). When present,
		// its Severity - the highest still-blocking finding, empty for none -
		// decides the fold instead of the verdict's own severity.
		RoundCap *struct {
			Severity string `json:"severity"`
			// Stop is set when the stop-round stage stamped the verdict.
			Stop int `json:"stop,omitempty"`
		} `json:"round_cap,omitempty"`
	} `json:"result"`
	// ReviewPurpose scopes a #2171 router verdict to the question it answers, so
	// a code review cannot satisfy a security waiter at the same head.
	ReviewPurpose string `json:"review_purpose"`
	ReviewPart    string `json:"review_part"`
	// PostMergeReview marks a review of an already-merged head (#2265); it
	// answers only post-merge waiters for its purpose.
	PostMergeReview bool `json:"post_merge_review"`
}

// isFanOut reports whether a stored review result is a historical coordinator
// announcement rather than a verdict. workflow.unmarshalPayload applies the same
// rule at its own decode boundary; it cannot be shared because workflow depends
// on db and never the reverse.
func (p reviewVerdictPayload) isFanOut() bool {
	if p.Result == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(p.Result.Decision)) {
	case "approved", "changes_requested":
	default:
		return false
	}
	return len(p.Result.Delegations) > 0 || p.Result.FanOut
}

type SucceededReviewVerdict struct {
	JobID    string
	Agent    string
	HeadSHA  string
	Decision string
	Severity string
	// ReviewPurpose is the question this verdict answered (#2171). Empty for
	// every verdict that predates the router; consumers default it to
	// DefaultReviewPurpose so a legacy verdict still answers a code request.
	ReviewPurpose string
	// EffectiveRuntime is the runtime the review job ran on, when the dispatch
	// recorded it (#1528). Empty for jobs that predate that recording; callers
	// resolving a runtime family fall back to the agent registry default.
	EffectiveRuntime string
	// ActingOrgRole is the role an externally driven session review recorded IN
	// PLACE OF an agent. Pass both raw fields to ReviewerIdentity: reading
	// Agent alone silently drops such a row (#2008).
	ActingOrgRole string
	// ExternallyDriven is carried RAW for the same reason and with a sharper one:
	// HEADLESS DOES NOT IMPLY SESSION. Measured on this box, 211 review rows have
	// no head - 41 externally driven, 156 failed, 10 cancelled, and 4 ephemeral
	// ask-delegation children (#1962, #1895). A consumer that reports every
	// headless row as a self-rooted session row would commit an over-attribution
	// while trying to improve honesty, so the distinction must reach the caller
	// that phrases the exclusion (#2008).
	ExternallyDriven bool
}

// SucceededReviewVerdicts returns stable approved or changes-requested review
// verdicts for repo/PR, newest first. Head SHA and decision live only in the JSON
// payload, so they are decoded and filtered in Go rather than pretending jobs
// has indexed columns for them. This is a pure read: unlike SubscribeAwaitedFact
// it creates no durable interest or other state. Skipped reviews are abstentions,
// not verdicts, and must remain retryable at the same head.
// UndecodableReviewVerdict places a succeeded review row that
// SucceededReviewVerdicts cannot decode and therefore drops silently (#2179).
// Heads alone were not enough: baseline selection orders by updated_at, so a
// consumer must know WHEN a row would have sorted as well as WHERE it sits,
// and must be able to tell a genuinely head-less row (unselectable, harmless)
// from a payload it could not read at all (#2178 round 3).
type UndecodableReviewVerdict struct {
	// JobID breaks an updated_at tie exactly as the ORDER BY does
	// (updated_at DESC, id DESC), so "would have sorted first" is decided the
	// same way in both places.
	JobID string
	// HeadSHA is empty when the payload declares no head. Such a row can never
	// be a baseline - selection skips an empty head - so it is unselectable
	// rather than dangerous. Mailbox.OpenExternalJob writes exactly this shape.
	HeadSHA string
	// ReviewPurpose scopes the row the same way selection does; a row for
	// another purpose could never have bounded this request.
	ReviewPurpose string
	// UpdatedAt is the jobs column selection orders by, compared as the string
	// SQL compares so the two agree by construction.
	UpdatedAt string
	// Readable is false when the payload is not even valid JSON, so nothing
	// about its position can be established. That is the only shape that
	// disqualifies unconditionally.
	Readable bool
}

// UndecodableReviewVerdicts returns the undecodable succeeded review rows for
// this pull request, placed. It exists so a consumer can tell ABSENT from
// UNDECODABLE (#2179) and, given the placement, tell an invisible verdict that
// would have changed the outcome from one that could never have been chosen.
func (s *Store) UndecodableReviewVerdicts(ctx context.Context, repo string, pullRequest int) ([]UndecodableReviewVerdict, error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if repo == "" {
		return nil, errors.New("review verdict repo is required")
	}
	if pullRequest <= 0 {
		return nil, errors.New("review verdict pull request must be positive")
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, payload, updated_at
FROM jobs
WHERE type = 'review' AND state = 'succeeded' AND lower(repo) = ? AND pull_request = ?`, repo, pullRequest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var undecodable []UndecodableReviewVerdict
	for rows.Next() {
		var jobID, payload, updatedAt string
		if err := rows.Scan(&jobID, &payload, &updatedAt); err != nil {
			return nil, err
		}
		var decoded reviewVerdictPayload
		if err := json.Unmarshal([]byte(payload), &decoded); err == nil {
			continue
		}
		// The decode failure is in the findings shape, so the identifying
		// fields still parse. A payload that is not valid JSON at all fails
		// here too, and that is the unplaceable case.
		var lenient struct {
			HeadSHA         string `json:"head_sha"`
			ReviewPurpose   string `json:"review_purpose"`
			PostMergeReview bool   `json:"post_merge_review"`
			ReviewPart      string `json:"review_part"`
		}
		readable := json.Unmarshal([]byte(payload), &lenient) == nil
		undecodable = append(undecodable, UndecodableReviewVerdict{
			JobID:         jobID,
			HeadSHA:       strings.ToLower(strings.TrimSpace(lenient.HeadSHA)),
			ReviewPurpose: verdictHistoryPurpose(lenient.ReviewPurpose, lenient.PostMergeReview, lenient.ReviewPart),
			UpdatedAt:     updatedAt,
			Readable:      readable,
		})
	}
	return undecodable, rows.Err()
}

func (s *Store) SucceededReviewVerdicts(ctx context.Context, repo string, pullRequest int) ([]SucceededReviewVerdict, error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if repo == "" {
		return nil, errors.New("review verdict repo is required")
	}
	if pullRequest <= 0 {
		return nil, errors.New("review verdict pull request must be positive")
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, agent, payload, externally_driven
FROM jobs
WHERE type = 'review' AND state = 'succeeded' AND lower(repo) = ? AND pull_request = ?
ORDER BY updated_at DESC, id DESC`, repo, pullRequest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	verdicts := make([]SucceededReviewVerdict, 0)
	for rows.Next() {
		var jobID, agent, payload string
		var externallyDriven bool
		if err := rows.Scan(&jobID, &agent, &payload, &externallyDriven); err != nil {
			return nil, err
		}
		var decoded reviewVerdictPayload
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil || decoded.Result == nil {
			continue
		}
		if decoded.isFanOut() {
			// A coordinator announcement is not a verdict, so it must not enter
			// same-head verdict history: doing so let a fan-out suppress the
			// legitimate retry that would have produced a real one (#1685).
			continue
		}
		decision := strings.ToLower(strings.TrimSpace(decoded.Result.Decision))
		if decision != "approved" && decision != "changes_requested" {
			continue
		}
		verdicts = append(verdicts, SucceededReviewVerdict{
			JobID:            strings.TrimSpace(jobID),
			Agent:            strings.TrimSpace(agent),
			ReviewPurpose:    verdictHistoryPurpose(decoded.ReviewPurpose, decoded.PostMergeReview, decoded.ReviewPart),
			HeadSHA:          strings.ToLower(strings.TrimSpace(decoded.HeadSHA)),
			Decision:         decision,
			Severity:         strings.ToUpper(strings.TrimSpace(decoded.Result.Severity)),
			EffectiveRuntime: strings.ToLower(strings.TrimSpace(decoded.EffectiveRuntime)),
			ActingOrgRole:    strings.TrimSpace(decoded.ActingOrgRole),
			ExternallyDriven: externallyDriven,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return verdicts, nil
}

// ReviewEvidenceInspectedEventKind records, per delivery turn of a review with
// pinned private evidence, which files the reviewer's own tool calls named
// (#2483). The daemon writes it; the verdict wake reads it.
const ReviewEvidenceInspectedEventKind = "review_evidence_inspected"

// reviewEvidenceNotOpenedTx returns the pinned files the job's latest
// inspection says the reviewer never opened. The verdict wake carries them so
// a summary claiming a file the reviewer never read is visibly contradicted.
// No inspection (no evidence, or no readable transcript) returns none.
func reviewEvidenceNotOpenedTx(ctx context.Context, tx *sql.Tx, jobID string) ([]string, error) {
	var message string
	err := tx.QueryRowContext(ctx, `
SELECT message FROM job_events
WHERE job_id = ? AND kind = ?
ORDER BY created_at DESC, id DESC LIMIT 1`, jobID, ReviewEvidenceInspectedEventKind).Scan(&message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var inspection struct {
		NotOpened []string `json:"not_opened"`
	}
	if json.Unmarshal([]byte(message), &inspection) != nil {
		return nil, nil
	}
	return inspection.NotOpened, nil
}

// ReviewEvidenceUnopenedLead is the alert of a verdict whose reviewer never
// opened some pinned evidence (#2483): the folded decision word, the count,
// and at most three names. It travels as the wake payload's Alert, which the
// delivered prompt places before the subject key, so a long key or role can
// never push it past the prompt's detail cut. The full list is the job's
// review_evidence_inspected event.
func ReviewEvidenceUnopenedLead(decision string, notOpened []string) string {
	names := notOpened
	more := ""
	if len(names) > 3 {
		names = names[:3]
		more = fmt.Sprintf(" and %d more", len(notOpened)-3)
	}
	return fmt.Sprintf("verdict %s; reviewer never opened %d pinned evidence file(s): %s%s",
		decision, len(notOpened), strings.Join(names, ", "), more)
}

type reviewVerdictObservation struct {
	repo, headSHA, detail string
	// alert leads the satisfied wake (unopened pinned evidence, #2483).
	alert string
	// decision is the folded decision word the gate acts on; label is how it
	// is shown, naming a fold (#2925), and leads every rendered surface.
	decision, label string
	pullRequest     int
}

// reviewVerdictFact renders the awaited-fact observation for one review job.
// The detail reports the EFFECTIVE decision — the raw verdict folded against
// blockingSeverity exactly as the engine folds it — so a coordinator woken
// through this channel cannot dispatch a fix round the engine suppressed.
func reviewVerdictFact(jobID, agent, state, payload string, blockingSeverity func(repo string) string) (reviewVerdictObservation, bool) {
	if state != "succeeded" {
		return reviewVerdictObservation{}, false
	}
	var decoded reviewVerdictPayload
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil || decoded.Result == nil {
		return reviewVerdictObservation{}, false
	}
	if decoded.isFanOut() {
		// Waking a waiter with "review verdict approved" because a coordinator
		// announced a panel reports an answer nobody gave (#1685).
		return reviewVerdictObservation{}, false
	}
	decoded.Repo = strings.ToLower(strings.TrimSpace(decoded.Repo))
	decoded.HeadSHA = strings.ToLower(strings.TrimSpace(decoded.HeadSHA))
	decision := strings.TrimSpace(decoded.Result.Decision)
	if decoded.Repo == "" || decoded.PullRequest <= 0 || decoded.HeadSHA == "" || decision == "" {
		return reviewVerdictObservation{}, false
	}
	// The fold is named wherever the verdict is shown (#2925): the gate acts on
	// the folded decision, but a reader must never take it for a raw approval.
	label := decision
	if decision == "changes_requested" {
		capped, stopRound, cappedSeverity := decoded.Result.RoundCap != nil, false, ""
		if capped {
			stopRound = decoded.Result.RoundCap.Stop > 0
			cappedSeverity = strings.ToUpper(strings.TrimSpace(decoded.Result.RoundCap.Severity))
		}
		severity, threshold := strings.ToUpper(strings.TrimSpace(decoded.Result.Severity)), blockingSeverity(decoded.Repo)
		if !reviewseverity.VerdictBlocks(severity, capped, cappedSeverity, threshold) {
			decision = "approved"
			label = "approved (folded from changes_requested: " + reviewseverity.FoldReason(severity, capped, stopRound, cappedSeverity, threshold) + ")"
		}
	}
	verdict := label
	if n := len(decoded.ReviewRefusalFallbacks); n > 0 {
		// #3253: the verdict came from another model after a content refusal.
		verdict += " (" + decoded.ReviewRefusalFallbacks[n-1] + ")"
	}
	detail := fmt.Sprintf("review verdict %s from %s job %s at head %s; findings=%d executed_checks=%d evidence=%s; inspect with gitmoot run show %s",
		verdict, strings.TrimSpace(agent), strings.TrimSpace(jobID), decoded.HeadSHA,
		len(decoded.Result.Findings), len(decoded.Result.TestsRun), firstNonEmptyString(strings.TrimSpace(decoded.Result.Evidence), "undeclared"), strings.TrimSpace(jobID))
	return reviewVerdictObservation{repo: decoded.Repo, pullRequest: decoded.PullRequest, headSHA: decoded.HeadSHA, detail: detail, decision: decision, label: label}, true
}

func resolveStoredAwaitedReviewFactTx(ctx context.Context, tx *sql.Tx, jobID, state string, blockingSeverity func(repo string) string, now time.Time) error {
	switch state {
	case "succeeded", "failed", "blocked", "cancelled":
	default:
		return nil
	}
	var agent, jobType, payload string
	var lifecycleGeneration int64
	if err := tx.QueryRowContext(ctx, `
SELECT agent, type, payload, lifecycle_generation
FROM jobs
WHERE id = ?`, jobID).Scan(&agent, &jobType, &payload, &lifecycleGeneration); err != nil {
		return err
	}
	return resolveAwaitedReviewFactTx(
		ctx, tx, jobID, agent, jobType, state, payload, lifecycleGeneration,
		blockingSeverity, now,
	)
}

// ReviewPolicyRefusedNoticeState is the awaited-fact notice for a review a
// provider refused on content with no verdict (#3253).
const ReviewPolicyRefusedNoticeState = "review_policy_refused"

const ReviewPolicyRefusalLabel = "policy refusal, no verdict"

// ReviewPolicyRefusalNotice uses the review identity, not free text from a
// previously saved job or wake, which may still suggest a provider switch.
func ReviewPolicyRefusalNotice(subjectKey, jobID string) string {
	return fmt.Sprintf("%s. Keep the gate pending. Do not retry or switch providers to avoid the refusal. Escalate to the coordinator: %s, job %s.",
		ReviewPolicyRefusalLabel, subjectKey, jobID)
}

func resolveAwaitedReviewFactTx(ctx context.Context, tx *sql.Tx, jobID, agent, jobType, state, payload string, lifecycleGeneration int64, blockingSeverity func(repo string) string, now time.Time) error {
	if strings.TrimSpace(jobType) != "review" {
		return nil
	}
	var decoded reviewVerdictPayload
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		return nil
	}
	var fact reviewVerdictObservation
	noticeState := ""
	var key string
	switch state {
	case "succeeded":
		var ok bool
		fact, ok = reviewVerdictFact(jobID, agent, state, payload, blockingSeverity)
		if !ok {
			return nil
		}
		var err error
		key, err = ReviewVerdictSubjectKey(fact.repo, fact.pullRequest, fact.headSHA)
		if err != nil {
			return nil
		}
		notOpened, err := reviewEvidenceNotOpenedTx(ctx, tx, jobID)
		if err != nil {
			return err
		}
		if len(notOpened) > 0 {
			fact.alert = ReviewEvidenceUnopenedLead(fact.label, notOpened)
		}
	case "failed", "blocked", "cancelled":
		var err error
		key, err = ReviewVerdictSubjectKey(decoded.Repo, decoded.PullRequest, decoded.HeadSHA)
		if err != nil {
			return nil
		}
		noticeState = "review_" + state
	default:
		return nil
	}

	// TWO keys are resolved, and the distinction is the point. The BARE key is
	// every historical waiter (`org await review`), which asks "is this head
	// reviewed" and is answered by a verdict of any purpose. The PURPOSE-SCOPED
	// key belongs to the #2171 review router, which asks "is this head reviewed
	// FOR THIS PURPOSE": a code verdict must never terminally satisfy a security
	// waiter, because the router deliberately runs those as separate reviews.
	//
	// A PART of a split review (#2372) answers only its own purpose-scoped key:
	// it reviewed a slice of the head, so it must not tell a whole-head waiter
	// that the head is reviewed.
	var keys []any
	if NormalizeReviewPart(decoded.ReviewPart) == "" {
		keys = append(keys, key)
	}
	purpose := ReviewRequestPurpose(decoded.ReviewPurpose, decoded.PostMergeReview, decoded.ReviewPart)
	if purposed, purposeErr := ReviewRequestSubjectKey(decoded.Repo, decoded.PullRequest, decoded.HeadSHA, purpose); purposeErr == nil {
		keys = append(keys, purposed)
	}
	if len(keys) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
	rows, err := tx.QueryContext(ctx, `
SELECT id, waiter_role, subject_key
FROM awaited_facts
WHERE state = 'waiting' AND subject_kind = ? AND subject_key IN (`+placeholders+`)
ORDER BY id`, append([]any{AwaitedFactSubjectReviewVerdict}, keys...)...)
	if err != nil {
		return err
	}
	type target struct {
		id   int64
		role string
		key  string
	}
	var targets []target
	for rows.Next() {
		var item target
		if err := rows.Scan(&item.id, &item.role, &item.key); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, item)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}

	if state == "succeeded" {
		for _, target := range targets {
			if _, err := satisfyAwaitedFactTx(ctx, tx, target.id, target.role, AwaitedFactSubjectReviewVerdict, target.key, fact.detail, fact.alert, now); err != nil {
				return err
			}
		}
		return nil
	}

	// A terminal review that stored a verdict DID answer the question; only the
	// advancement around it failed. Saying otherwise sent requesters chasing a
	// verdict that was sitting in the payload.
	detail := fmt.Sprintf(
		"review job %s %s without an exact-head verdict; the awaited fact remains unresolved",
		strings.TrimSpace(jobID), state,
	)
	if decoded.Result != nil {
		if decision := strings.TrimSpace(decoded.Result.Decision); decision != "" && !decoded.isFanOut() {
			detail = fmt.Sprintf(
				"review job %s %s carrying verdict %s at head %s; the awaited fact remains unresolved because the job did not reach succeeded — inspect with gitmoot run show %s",
				strings.TrimSpace(jobID), state, decision, decoded.HeadSHA, strings.TrimSpace(jobID),
			)
		}
	}
	// A policy refusal leaves the wait unresolved, without a retry prompt.
	if state == "failed" && decoded.Result == nil && decoded.ReviewPolicyRefusal != nil {
		noticeState = ReviewPolicyRefusedNoticeState
		detail = ReviewPolicyRefusalNotice(key, jobID)
	}
	for _, target := range targets {
		if err := insertAwaitedFactNoticeWakeTx(
			ctx, tx, target.id, target.role, target.role, AwaitedFactSubjectReviewVerdict, target.key,
			noticeState, jobID, lifecycleGeneration, detail, "",
		); err != nil {
			return err
		}
	}
	return nil
}

// satisfyAwaitedFactTx ends a wait as satisfied. alert, when set, is the part
// of the answer the requester must not miss (#2483): it leads the stored
// resolution_detail and rides the wake as Alert, rendered before the key.
func satisfyAwaitedFactTx(ctx context.Context, tx *sql.Tx, id int64, waiterRole, subjectKind, subjectKey, detail, alert string, now time.Time) (bool, error) {
	stamp := now.UTC().Format(time.RFC3339Nano)
	resolution := detail
	if alert = strings.TrimSpace(alert); alert != "" {
		resolution = alert + "; " + detail
	}
	result, err := tx.ExecContext(ctx, `
UPDATE awaited_facts
SET state = 'satisfied', resolution_detail = ?, satisfied_at = ?, updated_at = ?
WHERE id = ? AND state = 'waiting'`, resolution, stamp, stamp, id)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected == 0 {
		return false, err
	}
	if err := supersedePendingAwaitedFactWakesTx(ctx, tx, id, AwaitedFactStateSatisfied, now); err != nil {
		return false, err
	}
	// The satisfaction wake carries the resolution detail (verdict, findings
	// count, executed-check count, evidence, job id): the woken requester reads
	// the answer from the prompt rather than only learning that one exists.
	return true, insertAwaitedFactNoticeWakeTx(ctx, tx, id, waiterRole, waiterRole, subjectKind, subjectKey, AwaitedFactStateSatisfied, "", 0, detail, alert)
}

func supersedePendingAwaitedFactWakesTx(ctx context.Context, tx *sql.Tx, factID int64, terminalState string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
SELECT id, source_id
FROM wake_outbox
WHERE source_kind = ? AND state = ?`,
		WakeOutboxSourceAwaitedFact, WakeOutboxStatePending,
	)
	if err != nil {
		return err
	}
	var stale []int64
	for rows.Next() {
		var id int64
		var sourceID string
		if err := rows.Scan(&id, &sourceID); err != nil {
			rows.Close()
			return err
		}
		var payload AwaitedFactWakePayload
		if json.Unmarshal([]byte(sourceID), &payload) == nil && payload.ID == factID {
			stale = append(stale, id)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	reason := fmt.Sprintf("awaited fact %d reached %s before wake delivery", factID, terminalState)
	for _, id := range stale {
		if _, err := tx.ExecContext(ctx, `
UPDATE wake_outbox
SET state = ?, coalesced_into = NULL, last_error = ?, finished_at = ?, updated_at = ?
WHERE id = ? AND state = ?`,
			WakeOutboxStateSuperseded, reason, stamp, stamp, id, WakeOutboxStatePending,
		); err != nil {
			return err
		}
	}
	return nil
}

func insertAwaitedFactWakeTx(ctx context.Context, tx *sql.Tx, id int64, waiterRole, targetRole, subjectKind, subjectKey, state string) error {
	return insertAwaitedFactNoticeWakeTx(ctx, tx, id, waiterRole, targetRole, subjectKind, subjectKey, state, "", 0, "", "")
}

func insertAwaitedFactNoticeWakeTx(ctx context.Context, tx *sql.Tx, id int64, waiterRole, targetRole, subjectKind, subjectKey, state, jobID string, lifecycleGeneration int64, detail, alert string) error {
	payload, err := json.Marshal(AwaitedFactWakePayload{
		ID: id, WaiterRole: waiterRole, SubjectKind: subjectKind, SubjectKey: subjectKey,
		State: state, JobID: strings.TrimSpace(jobID), LifecycleGeneration: lifecycleGeneration,
		Detail: strings.TrimSpace(detail), Alert: strings.TrimSpace(alert),
	})
	if err != nil {
		return err
	}
	return insertWakeOutboxTx(ctx, tx, WakeOutboxSourceAwaitedFact, string(payload), WakeOutboxKindFact, targetRole)
}

func (s *Store) GetAwaitedFact(ctx context.Context, id int64) (AwaitedFact, error) {
	var fact AwaitedFact
	err := s.db.QueryRowContext(ctx, `
SELECT id, waiter_role, subject_kind, subject_key, deadline, state,
	resolution_detail, satisfied_at, expired_at, created_at, updated_at
FROM awaited_facts WHERE id = ?`, id).Scan(
		&fact.ID, &fact.WaiterRole, &fact.SubjectKind, &fact.SubjectKey, &fact.Deadline,
		&fact.State, &fact.ResolutionDetail, &fact.SatisfiedAt, &fact.ExpiredAt,
		&fact.CreatedAt, &fact.UpdatedAt,
	)
	return fact, err
}

// ListAwaitedFacts leaves out board waits: only BoardWaits shows them, to those
// the board admits.
func (s *Store) ListAwaitedFacts(ctx context.Context, waiterRole, state string) ([]AwaitedFact, error) {
	waiterRole = strings.ToLower(strings.TrimSpace(waiterRole))
	state = strings.ToLower(strings.TrimSpace(state))
	if state != "" && state != AwaitedFactStateWaiting && state != AwaitedFactStateSatisfied && state != AwaitedFactStateExpired && state != AwaitedFactStateSuperseded {
		return nil, fmt.Errorf("invalid awaited fact state %q", state)
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, waiter_role, subject_kind, subject_key, deadline, state,
	resolution_detail, satisfied_at, expired_at, created_at, updated_at
FROM awaited_facts
WHERE (? = '' OR waiter_role = ?) AND (? = '' OR state = ?) AND subject_kind != ?
ORDER BY created_at ASC, id ASC`, waiterRole, waiterRole, state, state, awaitedFactSubjectBoard)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var facts []AwaitedFact
	for rows.Next() {
		var fact AwaitedFact
		if err := rows.Scan(&fact.ID, &fact.WaiterRole, &fact.SubjectKind, &fact.SubjectKey, &fact.Deadline, &fact.State, &fact.ResolutionDetail, &fact.SatisfiedAt, &fact.ExpiredAt, &fact.CreatedAt, &fact.UpdatedAt); err != nil {
			return nil, err
		}
		facts = append(facts, fact)
	}
	return facts, rows.Err()
}

// awaitedFactDue is true for a wait whose deadline has passed at the time it
// takes. It is NULL for a malformed deadline, so neither it nor its negation
// selects that row.
const awaitedFactDue = `julianday(deadline) <= julianday(?)`

func (s *Store) ListDueAwaitedFacts(ctx context.Context, now time.Time) ([]AwaitedFact, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, waiter_role, subject_kind, subject_key, deadline, state,
	resolution_detail, satisfied_at, expired_at, created_at, updated_at
FROM awaited_facts
WHERE state = 'waiting' AND `+awaitedFactDue+`
ORDER BY deadline ASC, id ASC`, now.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var facts []AwaitedFact
	for rows.Next() {
		var fact AwaitedFact
		if err := rows.Scan(&fact.ID, &fact.WaiterRole, &fact.SubjectKind, &fact.SubjectKey, &fact.Deadline, &fact.State, &fact.ResolutionDetail, &fact.SatisfiedAt, &fact.ExpiredAt, &fact.CreatedAt, &fact.UpdatedAt); err != nil {
			return nil, err
		}
		facts = append(facts, fact)
	}
	return facts, rows.Err()
}

// ExpireAwaitedFact ends a due wait in one transaction and reports whether it
// changed. A review wait the pull request has moved past ends superseded, with
// the reason as its resolution detail, and wakes nobody: expiring it alerted a
// role about a question nobody was still asking (macserve#2/#3, 2026-10-09).
// Any other due wait gets a queryable expired state and durably addresses
// escalationRole. A concurrent producer wins or loses the same state CAS; it
// can never emit both satisfaction and expiry.
func (s *Store) ExpireAwaitedFact(ctx context.Context, id int64, escalationRole string, now time.Time) (bool, error) {
	escalationRole = strings.ToLower(strings.TrimSpace(escalationRole))
	if escalationRole == "" {
		return false, errors.New("awaited fact escalation role is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	fact, err := scanAwaitedFactSubject(tx.QueryRowContext(ctx, awaitedFactSubjectQuery, id))
	if err != nil {
		return false, err
	}
	reason, err := awaitedFactSupersededTx(ctx, tx, fact)
	if err != nil {
		return false, err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	state := AwaitedFactStateExpired
	update := `
UPDATE awaited_facts
SET state = 'expired', resolution_detail = 'deadline expired', expired_at = ?, updated_at = ?
WHERE id = ? AND state = 'waiting'`
	args := []any{stamp, stamp, id}
	if reason != "" {
		state = AwaitedFactStateSuperseded
		update = `
UPDATE awaited_facts
SET state = 'superseded', resolution_detail = ?, updated_at = ?
WHERE id = ? AND state = 'waiting'`
		args = []any{reason, stamp, id}
	}
	result, err := tx.ExecContext(ctx, update, args...)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected == 0 {
		return false, err
	}
	if err := supersedePendingAwaitedFactWakesTx(ctx, tx, id, state, now); err != nil {
		return false, err
	}
	if state == AwaitedFactStateExpired {
		if err := insertAwaitedFactWakeTx(ctx, tx, id, fact.WaiterRole, escalationRole, fact.SubjectKind, fact.SubjectKey, AwaitedFactStateExpired); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// ErrAwaitedFactNotWithdrawable reports a withdraw of a wait that is not the
// caller's or is no longer waiting.
var ErrAwaitedFactNotWithdrawable = errors.New("awaited fact cannot be withdrawn")

// WithdrawAwaitedFact ends a waiting fact on its waiter's request (#2484), for
// example after the waiter cancelled the review on purpose. It ends as
// superseded with "withdrawn by <role>: <reason>" as its resolution detail,
// supersedes any undelivered wake for it, and wakes nobody: the waiter is the
// one who stopped asking. Only the waiter role may withdraw, and only while
// the fact is waiting; the state CAS keeps a concurrent verdict or expiry from
// being overwritten.
func (s *Store) WithdrawAwaitedFact(ctx context.Context, id int64, role, reason string, now time.Time) (AwaitedFact, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	reason = strings.TrimSpace(reason)
	if role == "" || reason == "" {
		return AwaitedFact{}, errors.New("withdrawing an awaited fact requires the waiter role and a reason")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AwaitedFact{}, err
	}
	defer tx.Rollback()
	var waiter, state string
	// A board wait is cancelled on its board, with CancelBoardWait.
	if err := tx.QueryRowContext(ctx, `SELECT waiter_role, state FROM awaited_facts WHERE id = ? AND subject_kind != ?`,
		id, awaitedFactSubjectBoard).Scan(&waiter, &state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AwaitedFact{}, fmt.Errorf("%w: awaited fact %d does not exist", ErrAwaitedFactNotWithdrawable, id)
		}
		return AwaitedFact{}, err
	}
	if waiter != role {
		return AwaitedFact{}, fmt.Errorf("%w: awaited fact %d is waited on by %s, not %s", ErrAwaitedFactNotWithdrawable, id, waiter, role)
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `
UPDATE awaited_facts
SET state = 'superseded', resolution_detail = ?, updated_at = ?
WHERE id = ? AND state = 'waiting'`, "withdrawn by "+role+": "+reason, stamp, id)
	if err != nil {
		return AwaitedFact{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return AwaitedFact{}, err
	}
	if affected == 0 {
		var current string
		_ = tx.QueryRowContext(ctx, `SELECT state FROM awaited_facts WHERE id = ?`, id).Scan(&current)
		return AwaitedFact{}, fmt.Errorf("%w: awaited fact %d is already %s", ErrAwaitedFactNotWithdrawable, id, firstNonEmptyString(current, state))
	}
	if err := supersedePendingAwaitedFactWakesTx(ctx, tx, id, AwaitedFactStateSuperseded, now); err != nil {
		return AwaitedFact{}, err
	}
	if err := tx.Commit(); err != nil {
		return AwaitedFact{}, err
	}
	return s.GetAwaitedFact(ctx, id)
}

// Expiry and direct handoff must judge the same wait against the same
// mirror recency boundary, even when the caller filters out due waits.
type awaitedFactSubject struct {
	ID                                  int64
	WaiterRole, SubjectKind, SubjectKey string
	CreatedAt, State                    string
}

const awaitedFactSubjectQuery = `SELECT id, waiter_role, subject_kind, subject_key, created_at, state FROM awaited_facts WHERE id = ?`

func scanAwaitedFactSubject(row *sql.Row) (awaitedFactSubject, error) {
	var f awaitedFactSubject
	err := row.Scan(&f.ID, &f.WaiterRole, &f.SubjectKind, &f.SubjectKey, &f.CreatedAt, &f.State)
	return f, err
}

// awaitedFactSupersededTx names why a review wait no longer asks a live
// question, or returns "" when it still does. Nothing else retires a wait
// whose head was replaced: a blocked review leaves it waiting, and the
// daemon's stale-head and closed-PR sweeps retire review JOBS only.
//
// A wait is superseded when its waiter later awaited the same pull request at
// another head (the waiter's own statement that this head is no longer the one
// under review), when the pull request is merged, or when the PR mirror,
// observed after the wait began, shows it closed or at another head. The
// recency guard keeps a lagging mirror from retiring a wait on a head it has
// not seen yet; merged needs none because it is irreversible. A post-merge
// wait asks about a merged PR by definition, so the mirror never retires it.
// Heads compare by prefix because `org await review` accepts an abbreviated
// SHA, and an abbreviation of the same commit is not a move.
func awaitedFactSupersededTx(ctx context.Context, tx *sql.Tx, fact awaitedFactSubject) (string, error) {
	if fact.SubjectKind != AwaitedFactSubjectReviewVerdict {
		return "", nil
	}
	repo, pullRequest, head, err := parseReviewVerdictSubjectKey(fact.SubjectKey)
	if err != nil {
		return "", nil
	}
	prefix := fmt.Sprintf("%s#%d@", repo, pullRequest)
	rows, err := tx.QueryContext(ctx, `
SELECT id, subject_key
FROM awaited_facts
WHERE waiter_role = ? AND subject_kind = ? AND id > ? AND substr(subject_key, 1, ?) = ?
ORDER BY id`, fact.WaiterRole, fact.SubjectKind, fact.ID, len(prefix), prefix)
	if err != nil {
		return "", err
	}
	reason := ""
	for rows.Next() {
		var laterID int64
		var laterKey string
		if err := rows.Scan(&laterID, &laterKey); err != nil {
			rows.Close()
			return "", err
		}
		_, _, laterHead, parseErr := parseReviewVerdictSubjectKey(laterKey)
		if parseErr == nil && !sameCommitHead(head, laterHead) {
			reason = fmt.Sprintf("superseded: %s later awaited %s#%d at head %s (awaited fact %d)",
				fact.WaiterRole, repo, pullRequest, laterHead, laterID)
			break
		}
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	if reason != "" || strings.HasSuffix(reviewVerdictKeyPurpose(fact.SubjectKey), postMergePurposeSuffix) {
		return reason, nil
	}
	var prState, prHead string
	var observedAfterWait bool
	err = tx.QueryRowContext(ctx, `
SELECT state, head_sha, COALESCE(julianday(updated_at) >= julianday(?), 0)
FROM pull_requests
WHERE lower(repo_full_name) = ? AND number = ?`, fact.CreatedAt, repo, pullRequest).Scan(&prState, &prHead, &observedAfterWait)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	prState = strings.ToLower(strings.TrimSpace(prState))
	prHead = strings.ToLower(strings.TrimSpace(prHead))
	switch {
	case prState == "merged":
		return fmt.Sprintf("superseded: %s#%d is merged", repo, pullRequest), nil
	case !observedAfterWait:
		return "", nil
	case prState == "closed":
		return fmt.Sprintf("superseded: %s#%d is closed", repo, pullRequest), nil
	case prHead != "" && !sameCommitHead(head, prHead):
		return fmt.Sprintf("superseded: %s#%d moved from head %s to %s", repo, pullRequest, head, prHead), nil
	}
	return "", nil
}

// sameCommitHead reports whether two recorded heads can name the same commit:
// equal, or one an abbreviation of the other.
func sameCommitHead(a, b string) bool {
	return a != "" && b != "" && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))
}

// firstNonEmptyString returns the first value that is not blank after trimming,
// or "" when every value is blank. It outlived the memory store that defined it
// (#2202) and now lives beside its remaining caller.
func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
