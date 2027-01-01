package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// WorkflowMetaTextMax is the byte cap shared by summary, description, and
	// status. It is enforced in the store so daemon and CLI writes cannot diverge.
	WorkflowMetaTextMax = 300
	// WorkflowAutoNoteAuthor makes machine lifecycle breadcrumbs visibly distinct
	// from coordinator handoff notes and scopes the partial dedupe index.
	WorkflowAutoNoteAuthor = "daemon"
)

// WorkflowStatus is the canonical lifecycle vocabulary accepted by new writes.
// Legacy values remain readable; validation is intentionally write-only.
type WorkflowStatus string

const (
	WorkflowStatusActive       WorkflowStatus = "active"
	WorkflowStatusBlocked      WorkflowStatus = "blocked"
	WorkflowStatusReadyToMerge WorkflowStatus = "ready_to_merge"
	WorkflowStatusDone         WorkflowStatus = "done"
	WorkflowStatusSettled      WorkflowStatus = "settled"
	WorkflowStatusParked       WorkflowStatus = "parked"
)

// ValidateWorkflowStatus accepts the canonical lifecycle values and the empty
// string, which means unset. Existing legacy values are never validated on read.
func ValidateWorkflowStatus(status string) error {
	switch WorkflowStatus(status) {
	case "", WorkflowStatusActive, WorkflowStatusBlocked, WorkflowStatusReadyToMerge,
		WorkflowStatusDone, WorkflowStatusSettled, WorkflowStatusParked:
		return nil
	default:
		return fmt.Errorf("workflow status must be empty or one of active, blocked, ready_to_merge, done, settled, parked")
	}
}

// IsTerminalWorkflowStatus reports the only statuses that leave the active
// workflow lifecycle: explicit completion and quiescent settlement.
func IsTerminalWorkflowStatus(status string) bool {
	switch WorkflowStatus(status) {
	case WorkflowStatusDone, WorkflowStatusSettled:
		return true
	default:
		return false
	}
}

var workflowIssueReferencePattern = regexp.MustCompile(`#([1-9][0-9]*)`)

// WorkflowNote is one append-only external-coordinator journal entry.
type WorkflowNote struct {
	ID         int64  `json:"id"`
	WorkflowID string `json:"workflow_id"`
	Author     string `json:"author,omitempty"`
	Body       string `json:"body"`
	Repo       string `json:"repo,omitempty"`
	// AddressedTarget is write-only routing metadata. The CLI parses typed note
	// bodies and sets it; db must not import workflow merely to rediscover it.
	AddressedTarget string `json:"-"`
	// AddressedWakeKind selects the durable addressed-note route. Empty keeps
	// the established reply route for every existing caller.
	AddressedWakeKind string `json:"-"`
	// Inbox carries structured conversation metadata from an authorized producer.
	// Ordinary message text is never parsed as a directive or escalation.
	Inbox *Message `json:"-"`
	// DirectiveDoneTTLSeconds is evaluator-only metadata. When Set is false the
	// row stores -1 and inherits [org].directive_done_ttl; zero explicitly turns
	// completion nudges off for this directive.
	DirectiveDoneTTLSeconds int64  `json:"-"`
	DirectiveDoneTTLSet     bool   `json:"-"`
	CreatedAt               string `json:"created_at"`
}

// OrgDirectiveObligation is the evaluator projection for one open directive.
// AckedAt is empty until a typed ack receipt exists. Cancelled and completed
// directives are excluded by the query.
// directiveSweepCeiling is a SAFETY ceiling on the sweep window, not the working
// limit — callers size the window from the live population (#1352).
const directiveSweepCeiling = 200

type OrgDirectiveObligation struct {
	WorkflowNote
	AckedAt string
	// Delivery markers can be journal-only. Use the same receipt projection
	// as the pre-206 sweep to avoid reopening that cohort on upgrade.
	LegacyReceipt          bool
	NudgeCount             int
	LastNudgedAt           string
	DoneTTLOverrideSeconds int64
	// #1352: the completion phase counts separately, because NudgeCount is
	// cumulative across both phases and never resets at ack. ExhaustedAt is the
	// terminal stamp — non-empty means the ladder ended and the obligation
	// stays open and VISIBLE in this list.
	DoneNudgeCount int
	ExhaustedAt    string
	// SenderNotifiedAt is when the sender was told, once, that the completion
	// time passed (#3447). Only ListOpenOrgDirectiveObligations fills it.
	SenderNotifiedAt string
	// #1635: a non-empty ParkedAt suspends the nudge ladder while the target
	// seat is out of rotation — distinct from ExhaustedAt (terminal) and from
	// done/cancel (obligation ended). Parked rows leave the open sweep entirely
	// and are listed by ListParkedOrgDirectives instead.
	ParkedAt     string
	ParkedReason string
}

// WorkflowMeta is the latest external-coordinator handoff identity recorded for
// one workflow. Empty fields are meaningful and remain empty on the wire.
type WorkflowMeta struct {
	WorkflowID string `json:"workflow_id"`
	Author     string `json:"author,omitempty"`
	Pane       string `json:"pane,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	WorkDir    string `json:"workdir,omitempty"`
	Summary    string `json:"summary,omitempty"`
	// SummarySet distinguishes an omitted --summary flag from an explicit empty
	// value, which clears the stored summary.
	SummarySet     bool   `json:"-"`
	Description    string `json:"description,omitempty"`
	DescriptionSet bool   `json:"-"`
	Status         string `json:"status,omitempty"`
	StatusSet      bool   `json:"-"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

// WorkflowSummary is the indexed jobs aggregate rendered by workflow list/show.
// Token counts are best-effort because not every runtime reports usage.
type WorkflowSummary struct {
	WorkflowID       string `json:"workflow_id"`
	JobCount         int    `json:"job_count"`
	Queued           int    `json:"queued"`
	Running          int    `json:"running"`
	Succeeded        int    `json:"succeeded"`
	Failed           int    `json:"failed"`
	Blocked          int    `json:"blocked"`
	Cancelled        int    `json:"cancelled"`
	InputTokens      int    `json:"input_tokens"`
	OutputTokens     int    `json:"output_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
	NoteCount        int    `json:"note_count"`
	FirstAt          string `json:"first_activity"`
	LastAt           string `json:"last_activity"`
	LastNote         string `json:"last_note,omitempty"`
	LastAuthor       string `json:"last_author,omitempty"`
	// LastNote and LastAuthor describe the literal latest journal entry, including
	// daemon receipts. LastFailureAt/LastHumanNoteAt/LastMergedReceiptAt let the
	// dashboard apply the acknowledgment rule: daemon lifecycle receipts remain
	// activity, but merged daemon receipts may acknowledge like human notes.
	LastFailureAt       string `json:"last_failure_at,omitempty"`
	LastNoteAt          string `json:"last_note_at,omitempty"`
	LastHumanAuthor     string `json:"last_human_author,omitempty"`
	LastHumanNoteAt     string `json:"last_human_note_at,omitempty"`
	LastMergedReceiptAt string `json:"last_merged_receipt_at,omitempty"`
}

// Exported query constants keep production SQL and EXPLAIN regression tests on
// exactly the same statements.
const ListWorkflowNotesSQL = `SELECT id, workflow_id, author, body, repo, created_at
FROM workflow_notes INDEXED BY idx_workflow_notes_wid
WHERE workflow_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`

// SQLite LIKE is ASCII-case-insensitive but harmless here: the sole writer path
// (InsertWorkflowAutoNoteWithMeta) validates the lowercase "[auto:pr:" prefix.
// Matching only the first bracketed key keeps the anchored ":merged]" from
// matching opened/ready/closed receipt prose.
const workflowSummarySelectSQL = `WITH job_summary AS (
	SELECT j.workflow_id,
		COUNT(*) AS job_count,
		SUM(CASE WHEN j.state = 'queued' THEN 1 ELSE 0 END) AS queued,
		SUM(CASE WHEN j.state = 'running' THEN 1 ELSE 0 END) AS running,
		SUM(CASE WHEN j.state = 'succeeded' THEN 1 ELSE 0 END) AS succeeded,
		SUM(CASE WHEN j.state = 'failed' THEN 1 ELSE 0 END) AS failed,
		SUM(CASE WHEN j.state = 'blocked' THEN 1 ELSE 0 END) AS blocked,
		SUM(CASE WHEN j.state = 'cancelled' THEN 1 ELSE 0 END) AS cancelled,
		COALESCE(SUM(j.input_tokens), 0) AS input_tokens,
		COALESCE(SUM(j.output_tokens), 0) AS output_tokens,
		COALESCE(SUM(j.cache_read_tokens), 0) AS cache_read_tokens,
		COALESCE(SUM(j.cache_write_tokens), 0) AS cache_write_tokens,
		MIN(j.created_at) AS first_at,
		MAX(j.updated_at) AS last_at,
		MAX(CASE WHEN j.state IN ('failed','blocked') THEN j.updated_at END) AS last_failure_at
	FROM jobs j INDEXED BY idx_jobs_workflow_id
	WHERE j.workflow_id != ''
	GROUP BY j.workflow_id
), note_summary AS (
	SELECT n.workflow_id,
		COUNT(*) AS note_count,
		MIN(n.created_at) AS first_at,
		MAX(n.created_at) AS last_at,
		COALESCE((SELECT latest.body FROM workflow_notes latest
			WHERE latest.workflow_id = n.workflow_id
			ORDER BY latest.created_at DESC, latest.id DESC LIMIT 1), '') AS last_note,
		COALESCE((SELECT latest.author FROM workflow_notes latest
			WHERE latest.workflow_id = n.workflow_id
			ORDER BY latest.created_at DESC, latest.id DESC LIMIT 1), '') AS last_author,
		COALESCE((SELECT latest.author FROM workflow_notes latest
			WHERE latest.workflow_id = n.workflow_id AND latest.author != 'daemon'
				AND substr(latest.body, 1, length('[org:escalate ')) != '[org:escalate '
			ORDER BY latest.created_at DESC, latest.id DESC LIMIT 1), '') AS last_human_author,
		MAX(CASE WHEN n.author != 'daemon' AND substr(n.body, 1, length('[org:escalate ')) != '[org:escalate ' THEN n.created_at END) AS last_human_at,
		MAX(CASE WHEN n.author = 'daemon' AND substr(n.body, 1, instr(n.body, ']')) LIKE '[auto:pr:%:merged]' THEN n.created_at END) AS last_merged_at
	FROM workflow_notes n INDEXED BY idx_workflow_notes_wid
	WHERE n.workflow_id != ''
	GROUP BY n.workflow_id
), labels AS (
	SELECT workflow_id FROM job_summary
	UNION
	SELECT workflow_id FROM note_summary
	UNION
	SELECT workflow_id FROM workflow_meta
)
SELECT labels.workflow_id,
	COALESCE(j.job_count, 0), COALESCE(j.queued, 0), COALESCE(j.running, 0),
	COALESCE(j.succeeded, 0), COALESCE(j.failed, 0), COALESCE(j.blocked, 0),
	COALESCE(j.cancelled, 0), COALESCE(j.input_tokens, 0), COALESCE(j.output_tokens, 0),
	COALESCE(j.cache_read_tokens, 0), COALESCE(j.cache_write_tokens, 0),
	COALESCE(n.note_count, 0),
	COALESCE(CASE
		WHEN j.first_at IS NULL THEN n.first_at
		WHEN n.first_at IS NULL THEN j.first_at
		WHEN j.first_at <= n.first_at THEN j.first_at ELSE n.first_at
	END, m.updated_at) AS first_at,
	COALESCE(CASE
		WHEN j.last_at IS NULL THEN n.last_at
		WHEN n.last_at IS NULL THEN j.last_at
		WHEN j.last_at >= n.last_at THEN j.last_at ELSE n.last_at
	END, m.updated_at) AS last_at,
	COALESCE(n.last_note, ''), COALESCE(n.last_author, ''), COALESCE(n.last_human_author, ''),
	COALESCE(j.last_failure_at, ''), COALESCE(n.last_at, ''), COALESCE(n.last_human_at, ''), COALESCE(n.last_merged_at, '')
FROM labels
LEFT JOIN job_summary j ON j.workflow_id = labels.workflow_id
LEFT JOIN note_summary n ON n.workflow_id = labels.workflow_id
LEFT JOIN workflow_meta m ON m.workflow_id = labels.workflow_id`

const ListWorkflowSummariesSQL = workflowSummarySelectSQL + `
ORDER BY last_at DESC, labels.workflow_id`

const WorkflowSummarySQL = workflowSummarySelectSQL + `
WHERE labels.workflow_id = ?`

const ListJobsByWorkflowSQL = `SELECT id, agent, type, state, model, workflow_id, repo, pull_request,
	blocker_retry_at, blocker_suggested_action, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, created_at, updated_at
FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND workflow_id = ?
ORDER BY created_at DESC, id DESC LIMIT ?`

// ListDetailedJobsByWorkflowSQL is the job-list variant of the workflow query.
// Unlike workflow show's intentionally scalar projection above, job list needs
// the payload and externally_driven bit to derive display-only operational
// fields. It remains label-bounded and index-backed.
const ListDetailedJobsByWorkflowSQL = `SELECT ` + jobColumns + `
FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND workflow_id = ?
ORDER BY created_at DESC, id DESC LIMIT ?`

// ListWorkflowGraphJobsSQL is the workflow dashboard's bounded payload
// projection. Unlike the scalar CLI list above, the workflow forest needs each
// labeled job's payload to render titles, dependency edges, runtime overrides,
// and models. The workflow_id predicate keeps that payload scan scoped to one
// indexed label instead of materializing payloads globally.
const ListWorkflowGraphJobsSQL = `SELECT id, agent, type, state, payload, model, parent_job_id,
	delegation_id, delegation_depth, root_id, workflow_id, input_tokens, output_tokens,
	cache_read_tokens, cache_write_tokens, created_at, updated_at
FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND workflow_id = ?
ORDER BY created_at, id`

const CountJobsByWorkflowSQL = `SELECT COUNT(*) FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND workflow_id = ?`

// WorkflowReposSQL is the distinct non-empty repo set for one workflow. Its
// Store method went with `--remember` repo inference (#2202); the live consumer
// is workflow_lifecycle_store.go, which runs it inside a lifecycle transaction.
const WorkflowReposSQL = `SELECT DISTINCT repo
FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND workflow_id = ? AND repo != ''
ORDER BY repo`

const ListWorkflowReposSQL = `SELECT workflow_id, repo
FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND repo != ''
GROUP BY workflow_id, repo
ORDER BY workflow_id, repo`

func workflowQueryLimit(limit int) int {
	if limit <= 0 {
		return -1
	}
	return limit
}

func (s *Store) InsertWorkflowNote(ctx context.Context, note WorkflowNote) (WorkflowNote, error) {
	stored, err := s.insertWorkflowNoteWithMeta(ctx, note, WorkflowMeta{}, false)
	return stored, err
}

const maxDirectiveReceiptRetries = 16

// InsertOrgDirectiveReceipt atomically records one typed directive receipt and
// retires any still-pending wake for the phase it satisfies. Replays are
// successful no-ops: repeated delivery prompts must not append duplicate audit
// rows, and an acknowledgement after done/cancel must not reopen ceremony.
func (s *Store) InsertOrgDirectiveReceipt(
	ctx context.Context,
	note WorkflowNote,
	directiveID int64,
	kind string,
) (bool, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if directiveID <= 0 {
		return false, errors.New("directive receipt requires a positive directive id")
	}
	switch kind {
	case "ack", "done", "cancel", "delivered":
	default:
		return false, fmt.Errorf("unsupported directive receipt kind %q", kind)
	}
	var lastConflict error
	for attempt := range maxDirectiveReceiptRetries {
		inserted, err := s.insertOrgDirectiveReceiptOnce(ctx, note, directiveID, kind)
		if err == nil {
			return inserted, nil
		}
		if !isRetryableSQLiteSnapshot(err) {
			return false, err
		}
		lastConflict = err
		if attempt < maxDirectiveReceiptRetries-1 {
			seqConflictBackoff(attempt)
		}
	}
	return false, fmt.Errorf(
		"record directive receipt after %d attempts: %w",
		maxDirectiveReceiptRetries, lastConflict,
	)
}

// seqConflictBackoff sleeps a short JITTERED interval between retry attempts.
// Without it, a cross-process read->write upgrade deadlock (SQLITE_BUSY /
// SQLITE_BUSY_SNAPSHOT — which busy_timeout returns immediately rather than
// waiting out) livelocks: two symmetric processes both re-run their read and
// collide again on the very next tick. The randomized backoff breaks that
// symmetry so contending writers drain instead of exhausting the retry budget in
// lockstep. Growth is capped so the worst case stays bounded.
func seqConflictBackoff(attempt int) {
	const capMs = 40
	ms := 1 << attempt // 1,2,4,8,16,32,...
	if ms > capMs {
		ms = capMs
	}
	// Full jitter in [0, ms] milliseconds.
	time.Sleep(time.Duration(mrand.IntN(ms+1)) * time.Millisecond)
}

// isRetryableSQLiteSnapshot accepts only the immediate stale-WAL conflict.
// Ordinary SQLITE_BUSY has already waited for busy_timeout and must not be
// multiplied by the retry budget.
func isRetryableSQLiteSnapshot(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "SQLITE_BUSY_SNAPSHOT") ||
		strings.Contains(message, "(517)")
}

func (s *Store) insertOrgDirectiveReceiptOnce(
	ctx context.Context,
	note WorkflowNote,
	directiveID int64,
	kind string,
) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	inserted, err := insertOrgDirectiveReceiptTx(ctx, tx, note, directiveID, kind)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return inserted, nil
}

// InsertReplacingOrgDirective saves directive and cancels the directives it
// replaces in one transaction, so neither can stand without the other (#1779).
// receipt formats the cancel receipt of one replaced directive once the id of
// the new one is known. The ids that already had a done or cancel receipt keep
// it and are returned.
func (s *Store) InsertReplacingOrgDirective(ctx context.Context, directive WorkflowNote, replaces []int64, receipt func(replaced, by int64) string) (WorkflowNote, []int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowNote{}, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// The insert comes first and takes the writer lock, so the receipt reads
	// below cannot meet a stale snapshot.
	id, err := insertWorkflowNoteTx(ctx, tx, directive)
	if err != nil {
		return WorkflowNote{}, nil, err
	}
	var settled []int64
	for _, replaced := range replaces {
		note := WorkflowNote{Author: directive.Author, Body: receipt(replaced, id)}
		if err := tx.QueryRowContext(ctx, `SELECT workflow_id, repo FROM workflow_notes WHERE id = ?`, replaced).Scan(&note.WorkflowID, &note.Repo); err != nil {
			return WorkflowNote{}, nil, fmt.Errorf("read directive %d: %w", replaced, err)
		}
		inserted, err := insertOrgDirectiveReceiptTx(ctx, tx, note, replaced, "cancel")
		if err != nil {
			return WorkflowNote{}, nil, fmt.Errorf("cancel directive %d: %w", replaced, err)
		}
		if !inserted {
			settled = append(settled, replaced)
		}
	}
	if err := tx.Commit(); err != nil {
		return WorkflowNote{}, nil, err
	}
	stored, err := s.getWorkflowNote(ctx, id)
	return stored, settled, err
}

func insertOrgDirectiveReceiptTx(ctx context.Context, tx *sql.Tx, note WorkflowNote, directiveID int64, kind string) (bool, error) {
	prefix := fmt.Sprintf("[org:directive-%s id=%d ", kind, directiveID)
	if !strings.HasPrefix(note.Body, prefix) {
		return false, fmt.Errorf("directive %s receipt body does not identify directive %d", kind, directiveID)
	}
	// Acquire the SQLite writer lock before reading receipt markers. Separate
	// Stores then serialize here instead of both reading absence from WAL
	// snapshots that one can no longer upgrade after the other commits.
	result, err := tx.ExecContext(ctx, `
UPDATE workflow_notes SET workflow_id = workflow_id WHERE id = ?`, directiveID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected != 1 {
		return false, fmt.Errorf("directive %d not found", directiveID)
	}
	var workflowID, directiveBody string
	if err := tx.QueryRowContext(ctx,
		`SELECT workflow_id, body FROM workflow_notes WHERE id = ?`, directiveID,
	).Scan(&workflowID, &directiveBody); err != nil {
		return false, err
	}
	workflowID = strings.TrimSpace(workflowID)
	if strings.TrimSpace(note.WorkflowID) != workflowID {
		return false, fmt.Errorf(
			"directive %d belongs to workflow %q, not %q",
			directiveID, workflowID, strings.TrimSpace(note.WorkflowID),
		)
	}

	targetRole := orgDirectiveTargetRole(directiveBody)
	author := strings.ToLower(strings.TrimSpace(note.Author))
	isRecipientAck := kind == "ack" && isExactOrgDirectiveRecipientAck(note.Body, author, directiveID, targetRole)

	// Completion and cancellation are terminal and block every receipt kind.
	for _, terminalKind := range []string{"done", "cancel"} {
		exists, err := orgDirectiveReceiptExistsTx(ctx, tx, workflowID, directiveID, terminalKind)
		if err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
	}

	switch kind {
	case "ack":
		if isRecipientAck {
			// Recipient receipt is idempotent on its own trusted marker and
			// is never blocked by an earlier ancestor/supervisor ack (#3516).
			exists, err := orgDirectiveRecipientAckExistsTx(ctx, tx, workflowID, directiveID, targetRole)
			if err != nil {
				return false, err
			}
			if exists {
				return false, nil
			}
		} else {
			// Legacy supervisor/ancestor ack is idempotent once any ack exists
			// (an earlier supervisor ack or a recipient receipt).
			exists, err := orgDirectiveReceiptExistsTx(ctx, tx, workflowID, directiveID, "ack")
			if err != nil {
				return false, err
			}
			if exists {
				return false, nil
			}
		}
	case "delivered":
		// A delivered marker is at-most-once per directive (#1980) and adds
		// nothing once the actual recipient has acknowledged. An ancestor/supervisor
		// ack records legacy receipt only and never prevents original delivery (#3516).
		exists, err := orgDirectiveReceiptExistsTx(ctx, tx, workflowID, directiveID, "delivered")
		if err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
		if targetRole != "" {
			accepted, err := orgDirectiveRecipientAckExistsTx(ctx, tx, workflowID, directiveID, targetRole)
			if err != nil {
				return false, err
			}
			if accepted {
				return false, nil
			}
		}
	}

	if kind != "delivered" {
		if err := linkMessageReceiptTx(ctx, tx, &note, directiveID, false); err != nil {
			return false, err
		}
	}
	if _, err := insertWorkflowNoteTx(ctx, tx, note); err != nil {
		return false, err
	}
	// A delivered marker is written WHILE its own wake is being delivered, so
	// there is no pending row to retire and the supersede reason would be a
	// falsehood ("recorded before wake delivery"). An ancestor/supervisor ack
	// records legacy receipt only and must not retire the recipient's pending
	// delivery wake (#3516).
	if kind == "done" || kind == "cancel" || isRecipientAck {
		if err := supersedeDirectiveWakeOutboxTx(ctx, tx, directiveID, kind); err != nil {
			return false, err
		}
	}
	return true, nil
}

// orgDirectiveAckMarkerPrefix is the shared prefix for directive ack markers in
// internal/db (internal/workflow imports internal/db, so db keeps its own single
// source of truth matching workflow.FormatOrgDirectiveAckNote).
const orgDirectiveAckMarkerPrefix = "[org:directive-ack id="

func orgDirectiveReceiptPrefix(kind string, directiveID int64) string {
	return fmt.Sprintf("[org:directive-%s id=%d ", kind, directiveID)
}

func orgDirectiveAckMarker(directiveID int64, by string) string {
	return fmt.Sprintf("%s%d by=%s]", orgDirectiveAckMarkerPrefix, directiveID, by)
}

func orgDirectiveAckMarkerSQLExpr(idExpr, byExpr string) string {
	return `'` + orgDirectiveAckMarkerPrefix + `' || ` + idExpr + ` || ' by=' || ` + byExpr + ` || ']'`
}

func orgDirectiveTargetRole(body string) string {
	kind, attrs, _ := inboxNoteHeader(body)
	if kind != "directive" {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(attrs["to"]))
}

func isExactOrgDirectiveRecipientAck(body, author string, directiveID int64, targetRole string) bool {
	if targetRole == "" || author == "" || author != targetRole {
		return false
	}
	return body == orgDirectiveAckMarker(directiveID, targetRole)
}

func orgDirectiveRecipientAckExistsTx(
	ctx context.Context,
	tx *sql.Tx,
	workflowID string,
	directiveID int64,
	targetRole string,
) (bool, error) {
	if targetRole == "" {
		return false, nil
	}
	exactBody := orgDirectiveAckMarker(directiveID, targetRole)
	var exists bool
	err := tx.QueryRowContext(ctx, `
SELECT EXISTS(
	SELECT 1 FROM workflow_notes
	WHERE workflow_id = ? AND lower(trim(author)) = ? AND body = ?
)`, workflowID, targetRole, exactBody).Scan(&exists)
	return exists, err
}

func orgDirectiveReceiptExistsTx(
	ctx context.Context,
	tx *sql.Tx,
	workflowID string,
	directiveID int64,
	kind string,
) (bool, error) {
	prefix := orgDirectiveReceiptPrefix(kind, directiveID)
	var exists bool
	err := tx.QueryRowContext(ctx, `
SELECT EXISTS(
	SELECT 1 FROM workflow_notes
	WHERE workflow_id = ? AND substr(body, 1, length(?)) = ?
)`, workflowID, prefix, prefix).Scan(&exists)
	return exists, err
}

// FindOrgDirectiveRecipientAck returns the workflow_notes row ID of the
// directive's recipient acknowledgment receipt (author equals the directive's
// addressed target and exact ack marker body), or sql.ErrNoRows if none exists.
func (s *Store) FindOrgDirectiveRecipientAck(
	ctx context.Context,
	workflowID string,
	directiveID int64,
) (int64, error) {
	var directiveBody string
	err := s.db.QueryRowContext(ctx, `
SELECT body FROM workflow_notes
WHERE id = ? AND workflow_id = ?`, directiveID, workflowID).Scan(&directiveBody)
	if err != nil {
		return 0, err
	}
	targetRole := orgDirectiveTargetRole(directiveBody)
	if targetRole == "" {
		return 0, sql.ErrNoRows
	}
	exactBody := orgDirectiveAckMarker(directiveID, targetRole)
	var id int64
	err = s.db.QueryRowContext(ctx, `
SELECT id FROM workflow_notes
WHERE workflow_id = ? AND lower(trim(author)) = ? AND body = ?
ORDER BY id ASC
LIMIT 1`, workflowID, targetRole, exactBody).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// FindOrgDirectiveReceipt returns the first recorded receipt matching any of
// kinds in order, along with its workflow_notes row ID, or sql.ErrNoRows.
func (s *Store) FindOrgDirectiveReceipt(
	ctx context.Context,
	workflowID string,
	directiveID int64,
	kinds []string,
) (kind string, noteID int64, err error) {
	for _, candidate := range kinds {
		prefix := orgDirectiveReceiptPrefix(candidate, directiveID)
		var id int64
		err := s.db.QueryRowContext(ctx, `
SELECT id FROM workflow_notes
WHERE workflow_id = ? AND substr(body, 1, length(?)) = ?
ORDER BY id ASC
LIMIT 1`, workflowID, prefix, prefix).Scan(&id)
		if err == nil {
			return candidate, id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", 0, err
		}
	}
	return "", 0, sql.ErrNoRows
}

// InsertWorkflowNoteWithMeta atomically appends a note and updates the
// workflow's coordinator handoff metadata with the values from this note.
func (s *Store) InsertWorkflowNoteWithMeta(ctx context.Context, note WorkflowNote, meta WorkflowMeta) (WorkflowNote, error) {
	stored, err := s.insertWorkflowNoteWithMeta(ctx, note, meta, true)
	return stored, err
}

// InsertWorkflowAutoNoteWithMeta atomically appends one structured daemon note
// and updates metadata. The partial unique index makes the bracketed receipt
// prefix an at-most-once key across repeated polls and concurrent writers.
// inserted=false is a successful replay and leaves a later manual status alone.
func (s *Store) InsertWorkflowAutoNoteWithMeta(ctx context.Context, note WorkflowNote, meta WorkflowMeta) (stored WorkflowNote, inserted bool, err error) {
	if note.Author != WorkflowAutoNoteAuthor || !strings.HasPrefix(note.Body, "[auto:pr:") || !strings.Contains(note.Body, "]") {
		return WorkflowNote{}, false, fmt.Errorf("workflow auto note requires author %q and a bracketed [auto:pr: receipt", WorkflowAutoNoteAuthor)
	}
	if err := validateWorkflowMeta(meta); err != nil {
		return WorkflowNote{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowNote{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO workflow_notes(workflow_id, author, body, repo)
VALUES (?, ?, ?, ?)`, note.WorkflowID, note.Author, note.Body, note.Repo)
	if err != nil {
		return WorkflowNote{}, false, fmt.Errorf("insert workflow auto note: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return WorkflowNote{}, false, err
	}
	if affected == 0 {
		return WorkflowNote{}, false, tx.Commit()
	}
	noteID, err := result.LastInsertId()
	if err != nil {
		return WorkflowNote{}, false, err
	}
	meta.WorkflowID = note.WorkflowID
	if err := upsertWorkflowMetaConditionalStatusTx(ctx, tx, meta); err != nil {
		return WorkflowNote{}, false, err
	}
	if !meta.DescriptionSet {
		if err := ensureWorkflowDescriptionTx(ctx, tx, note.WorkflowID); err != nil {
			return WorkflowNote{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return WorkflowNote{}, false, err
	}
	stored, err = s.getWorkflowNote(ctx, noteID)
	return stored, err == nil, err
}

// WorkflowAutoNoteExists checks one structured receipt key using the same
// expression as idx_workflow_notes_daemon_auto.
func (s *Store) WorkflowAutoNoteExists(ctx context.Context, workflowID, key string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
	SELECT 1 FROM workflow_notes
	WHERE workflow_id = ? AND author = ?
		AND substr(body, 1, instr(body, ']')) = ?
)`, strings.TrimSpace(workflowID), WorkflowAutoNoteAuthor, strings.TrimSpace(key)).Scan(&exists)
	return exists, err
}

func (s *Store) insertWorkflowNoteWithMeta(ctx context.Context, note WorkflowNote, meta WorkflowMeta, writeMeta bool) (WorkflowNote, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowNote{}, err
	}
	defer func() { _ = tx.Rollback() }()
	journalOnly := note.Inbox == nil && note.AddressedTarget == ""
	if (writeMeta || journalOnly) && (!writeMeta || !meta.StatusSet) {
		status, err := workflowMetaStatusTx(ctx, tx, note.WorkflowID)
		if err != nil {
			return WorkflowNote{}, err
		}
		if IsTerminalWorkflowStatus(status) {
			if _, err := insertWorkflowNoteTx(ctx, tx, WorkflowNote{
				WorkflowID: note.WorkflowID,
				Author:     WorkflowAutoNoteAuthor,
				Body:       fmt.Sprintf("[auto:workflow:reopened] reopened from %s", status),
				Repo:       note.Repo,
			}); err != nil {
				return WorkflowNote{}, err
			}
			if err := upsertWorkflowMetaTx(ctx, tx, WorkflowMeta{
				WorkflowID: note.WorkflowID,
				Status:     string(WorkflowStatusActive),
				StatusSet:  true,
			}); err != nil {
				return WorkflowNote{}, err
			}
		}
	}
	noteID, err := insertWorkflowNoteTx(ctx, tx, note)
	if err != nil {
		return WorkflowNote{}, err
	}
	if writeMeta {
		meta.WorkflowID = note.WorkflowID
		if err := upsertWorkflowMetaTx(ctx, tx, meta); err != nil {
			return WorkflowNote{}, err
		}
	}
	if note.WorkflowID != "" && (writeMeta || journalOnly) && (!writeMeta || !meta.DescriptionSet) {
		if err := ensureWorkflowDescriptionTx(ctx, tx, note.WorkflowID); err != nil {
			return WorkflowNote{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return WorkflowNote{}, err
	}
	return s.getWorkflowNote(ctx, noteID)
}

func workflowMetaStatusTx(ctx context.Context, tx *sql.Tx, workflowID string) (string, error) {
	var status string
	err := tx.QueryRowContext(ctx, `SELECT status FROM workflow_meta WHERE workflow_id = ?`, workflowID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, err
}

func insertWorkflowNoteTx(ctx context.Context, tx *sql.Tx, note WorkflowNote) (int64, error) {
	doneTTLSeconds := int64(-1)
	if note.DirectiveDoneTTLSet {
		if note.DirectiveDoneTTLSeconds < 0 {
			return 0, fmt.Errorf("directive done TTL seconds must not be negative")
		}
		doneTTLSeconds = note.DirectiveDoneTTLSeconds
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO workflow_notes(workflow_id, author, body, repo, directive_done_ttl_seconds, explicit_handoff_protocol)
VALUES (?, ?, ?, ?, ?, 1)`, note.WorkflowID, note.Author, note.Body, note.Repo, doneTTLSeconds)
	if err != nil {
		return 0, fmt.Errorf("insert workflow note: %w", err)
	}
	noteID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if note.Inbox != nil {
		message := *note.Inbox
		message.ID = noteID
		if err := insertInboxMessageTx(ctx, tx, message); err != nil {
			return 0, err
		}
	}
	if IsMailboxKey(note.AddressedTarget) {
		_, err := tx.ExecContext(ctx, `INSERT INTO mailbox_notifications(message_id) VALUES (?)`, noteID)
		return noteID, err
	}
	if note.AddressedTarget != "" {
		wakeKind := note.AddressedWakeKind
		if strings.TrimSpace(wakeKind) == "" {
			wakeKind = WakeOutboxKindReply
		}
		if err := insertWorkflowNoteWakeOutboxTx(ctx, tx, noteID, note.AddressedTarget, wakeKind); err != nil {
			return 0, err
		}
	}
	return noteID, nil
}

func upsertWorkflowMetaTx(ctx context.Context, tx *sql.Tx, meta WorkflowMeta) error {
	return upsertWorkflowMetaTxWithStatusGuard(ctx, tx, meta, false)
}

// upsertWorkflowMetaConditionalStatusTx preserves operator-owned lifecycle
// states while allowing daemon PR receipts to canonicalize stale machine-owned
// status. Only the status field is guarded; coordinator metadata keeps the same
// last-write-wins behavior as upsertWorkflowMetaTx.
func upsertWorkflowMetaConditionalStatusTx(ctx context.Context, tx *sql.Tx, meta WorkflowMeta) error {
	return upsertWorkflowMetaTxWithStatusGuard(ctx, tx, meta, true)
}

func upsertWorkflowMetaTxWithStatusGuard(ctx context.Context, tx *sql.Tx, meta WorkflowMeta, protectStatus bool) error {
	if err := validateWorkflowMeta(meta); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO workflow_meta(workflow_id, author, pane, session_id, workdir, summary, description, status, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
ON CONFLICT(workflow_id) DO UPDATE SET
	author = CASE WHEN excluded.author != '' THEN excluded.author ELSE workflow_meta.author END,
	pane = CASE WHEN excluded.pane != '' THEN excluded.pane ELSE workflow_meta.pane END,
	session_id = CASE WHEN excluded.session_id != '' THEN excluded.session_id ELSE workflow_meta.session_id END,
	workdir = CASE WHEN excluded.workdir != '' THEN excluded.workdir ELSE workflow_meta.workdir END,
	summary = CASE WHEN ? THEN excluded.summary ELSE workflow_meta.summary END,
	description = CASE WHEN ? THEN excluded.description ELSE workflow_meta.description END,
	status = CASE
		WHEN ? AND (NOT ? OR workflow_meta.status NOT IN ('blocked', 'parked', 'done', 'settled'))
			THEN excluded.status
		ELSE workflow_meta.status
	END,
	updated_at = CURRENT_TIMESTAMP`, meta.WorkflowID, meta.Author, meta.Pane, meta.SessionID, meta.WorkDir,
		meta.Summary, meta.Description, meta.Status, meta.SummarySet, meta.DescriptionSet, meta.StatusSet, protectStatus)
	return err
}

func validateWorkflowMeta(meta WorkflowMeta) error {
	if meta.StatusSet {
		if err := ValidateWorkflowStatus(meta.Status); err != nil {
			return err
		}
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{name: "summary", value: meta.Summary},
		{name: "description", value: meta.Description},
		{name: "status", value: meta.Status},
	} {
		if len(field.value) > WorkflowMetaTextMax {
			return fmt.Errorf("workflow %s must be at most %d bytes", field.name, WorkflowMetaTextMax)
		}
	}
	return nil
}

// SetWorkflowDescription updates the stable human intent and mirrors it into
// legacy summary so older CLI/API consumers keep seeing the human "what" line.
func (s *Store) SetWorkflowDescription(ctx context.Context, workflowID, description string) error {
	if len(description) > WorkflowMetaTextMax {
		return fmt.Errorf("workflow description must be at most %d bytes", WorkflowMetaTextMax)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO workflow_meta(workflow_id, summary, description, updated_at)
VALUES (?, ?, ?, CURRENT_TIMESTAMP)
ON CONFLICT(workflow_id) DO UPDATE SET
	summary = excluded.summary,
	description = excluded.description,
	updated_at = CURRENT_TIMESTAMP`, strings.TrimSpace(workflowID), description, description)
	return err
}

// WorkflowExists accepts explicitly registered workflows as well as workflows
// established by jobs or notes; a job is not an existence requirement.
func (s *Store) WorkflowExists(ctx context.Context, workflowID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM workflow_meta WHERE workflow_id = ?) OR
		EXISTS(SELECT 1 FROM jobs WHERE workflow_id = ?) OR
		EXISTS(SELECT 1 FROM workflow_notes WHERE workflow_id = ?)`,
		workflowID, workflowID, workflowID).Scan(&exists)
	return exists, err
}

// RegisterWorkflow creates durable intent without fabricating a job. Repeating
// registration never overwrites an existing description or lifecycle state.
func (s *Store) RegisterWorkflow(ctx context.Context, workflowID, description string) error {
	if strings.TrimSpace(workflowID) == "" || strings.TrimSpace(description) == "" || len(description) > WorkflowMetaTextMax {
		return fmt.Errorf("workflow registration requires a label and description of at most %d bytes", WorkflowMetaTextMax)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO workflow_meta(workflow_id, summary, description, updated_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP) ON CONFLICT(workflow_id) DO NOTHING`,
		workflowID, description, description)
	return err
}

// WorkflowIDForPullRequest resolves the newest workflow-linked job for a PR.
// The indexed workflow subset is small; branch remains payload-only, so it is
// decoded only for rows in the requested repo. Pull-request equality wins and
// the head branch is the compatibility fallback for pre-finalizer job payloads.
func (s *Store) WorkflowIDForPullRequest(ctx context.Context, repo string, pullRequest int, branch string) (string, error) {
	repo = strings.TrimSpace(repo)
	// Pull-request equality wins over the head-branch fallback: the newest job
	// stamped with the PR number answers, and only when no job anywhere carries
	// it does the newest job on the head branch. One newest-first scan that
	// returned on either could let a newer job of another workflow on a reused
	// branch name beat the PR-stamped one.
	if pullRequest > 0 {
		var workflowID string
		err := s.db.QueryRowContext(ctx, `SELECT workflow_id
FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND repo = ? AND pull_request = ?
ORDER BY updated_at DESC, id DESC
LIMIT 1`, repo, pullRequest).Scan(&workflowID)
		if err == nil {
			return workflowID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return "", nil
	}
	// The branch is extracted in SQLite, so the scan never copies a payload
	// into Go (#3073): the full-payload read of every workflow job in the repo
	// was the daemon's largest allocation. Only a payload that is valid JSON
	// with a string "branch" member can match (SQLite's $.branch is
	// case-sensitive and first-key-wins, unlike encoding/json, which matches
	// gitmoot's marshaled payloads); the comparison stays in Go to keep
	// TrimSpace semantics.
	rows, err := s.db.QueryContext(ctx, `SELECT workflow_id,
	CASE WHEN json_valid(payload) AND json_type(payload, '$.branch') = 'text'
		THEN json_extract(payload, '$.branch') ELSE '' END
FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND repo = ?
ORDER BY updated_at DESC, id DESC`, repo)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var workflowID, storedBranch string
		if err := rows.Scan(&workflowID, &storedBranch); err != nil {
			return "", err
		}
		if strings.TrimSpace(storedBranch) == branch {
			return workflowID, nil
		}
	}
	return "", rows.Err()
}

func ensureWorkflowDescriptionTx(ctx context.Context, tx *sql.Tx, workflowID string) error {
	workflowID = strings.TrimSpace(workflowID)
	if workflowID == "" {
		return nil
	}
	var description, legacySummary string
	err := tx.QueryRowContext(ctx, `SELECT description, summary FROM workflow_meta WHERE workflow_id = ?`, workflowID).Scan(&description, &legacySummary)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if strings.TrimSpace(description) != "" {
		return nil
	}
	seed := strings.TrimSpace(legacySummary)
	if seed == "" {
		var kickoff string
		_ = tx.QueryRowContext(ctx, `SELECT body FROM workflow_notes
WHERE workflow_id = ? AND author != ? ORDER BY created_at, id LIMIT 1`, workflowID, WorkflowAutoNoteAuthor).Scan(&kickoff)
		seed = workflowDescriptionSeedTx(ctx, tx, workflowID, kickoff)
	}
	seed = truncateWorkflowMetaText(seed)
	_, err = tx.ExecContext(ctx, `INSERT INTO workflow_meta(workflow_id, description, updated_at)
VALUES (?, ?, CURRENT_TIMESTAMP)
ON CONFLICT(workflow_id) DO UPDATE SET
	description = CASE WHEN workflow_meta.description = '' THEN excluded.description ELSE workflow_meta.description END,
	updated_at = CASE WHEN workflow_meta.description = '' THEN CURRENT_TIMESTAMP ELSE workflow_meta.updated_at END`, workflowID, seed)
	return err
}

func workflowDescriptionSeedTx(ctx context.Context, tx *sql.Tx, workflowID, kickoff string) string {
	for _, candidate := range []string{workflowID, kickoff} {
		for _, match := range workflowIssueReferencePattern.FindAllStringSubmatch(candidate, -1) {
			if len(match) == 2 {
				if title := workflowIssueTitleTx(ctx, tx, workflowID, match[1]); title != "" {
					return title
				}
			}
		}
	}
	if sentence := firstWorkflowSentence(kickoff); sentence != "" {
		return sentence
	}
	if _, campaign, ok := strings.Cut(workflowID, "/"); ok {
		return strings.TrimSpace(campaign)
	}
	return workflowID
}

func workflowIssueTitleTx(ctx context.Context, tx *sql.Tx, workflowID, issueNumber string) string {
	rows, err := tx.QueryContext(ctx, `SELECT payload FROM jobs INDEXED BY idx_jobs_workflow_id
WHERE workflow_id != '' AND workflow_id = ? ORDER BY created_at, id`, workflowID)
	if err != nil {
		return ""
	}
	var taskIDs []string
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			return ""
		}
		var payload struct {
			TaskID       string `json:"task_id"`
			TaskTitle    string `json:"task_title"`
			Instructions string `json:"instructions"`
		}
		if json.Unmarshal([]byte(raw), &payload) != nil {
			continue
		}
		if textReferencesWorkflowIssue(payload.TaskID, issueNumber) || textReferencesWorkflowIssue(payload.Instructions, issueNumber) {
			if title := strings.TrimSpace(payload.TaskTitle); title != "" {
				_ = rows.Close()
				return title
			}
			if taskID := strings.TrimSpace(payload.TaskID); taskID != "" {
				taskIDs = append(taskIDs, taskID)
			}
		}
	}
	_ = rows.Close()
	// Imported task rows are another cheap local title source. They cover jobs
	// whose payload carries task_id but predates the task_title projection.
	for _, taskID := range taskIDs {
		var title string
		if tx.QueryRowContext(ctx, `SELECT title FROM tasks WHERE id = ?`, taskID).Scan(&title) == nil && strings.TrimSpace(title) != "" {
			return strings.TrimSpace(title)
		}
	}
	return ""
}

func textReferencesWorkflowIssue(value, issueNumber string) bool {
	for _, match := range workflowIssueReferencePattern.FindAllStringSubmatch(value, -1) {
		if len(match) == 2 && match[1] == issueNumber {
			return true
		}
	}
	needle := "issue-" + issueNumber
	lower := strings.ToLower(value)
	index := strings.Index(lower, needle)
	if index < 0 {
		return false
	}
	end := index + len(needle)
	return end == len(lower) || lower[end] < '0' || lower[end] > '9'
}

func firstWorkflowSentence(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	for i, r := range value {
		if r == '.' || r == '!' || r == '?' {
			return strings.TrimSpace(value[:i+1])
		}
	}
	return strings.TrimSpace(value)
}

func truncateWorkflowMetaText(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= WorkflowMetaTextMax {
		return value
	}
	value = value[:WorkflowMetaTextMax]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return strings.TrimSpace(value)
}

// GetWorkflowMeta returns one workflow's latest coordinator handoff metadata.
func (s *Store) GetWorkflowMeta(ctx context.Context, workflowID string) (WorkflowMeta, error) {
	var meta WorkflowMeta
	err := s.db.QueryRowContext(ctx, `SELECT workflow_id, author, pane, session_id, workdir, summary, description, status, updated_at
FROM workflow_meta WHERE workflow_id = ?`, strings.TrimSpace(workflowID)).Scan(
		&meta.WorkflowID, &meta.Author, &meta.Pane, &meta.SessionID, &meta.WorkDir,
		&meta.Summary, &meta.Description, &meta.Status, &meta.UpdatedAt)
	return meta, err
}

// ListWorkflowMeta returns all coordinator metadata keyed by workflow id.
func (s *Store) ListWorkflowMeta(ctx context.Context) (map[string]WorkflowMeta, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT workflow_id, author, pane, session_id, workdir, summary, description, status, updated_at FROM workflow_meta ORDER BY workflow_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]WorkflowMeta{}
	for rows.Next() {
		var meta WorkflowMeta
		if err := rows.Scan(&meta.WorkflowID, &meta.Author, &meta.Pane, &meta.SessionID, &meta.WorkDir,
			&meta.Summary, &meta.Description, &meta.Status, &meta.UpdatedAt); err != nil {
			return nil, err
		}
		out[meta.WorkflowID] = meta
	}
	return out, rows.Err()
}

func (s *Store) getWorkflowNote(ctx context.Context, id int64) (WorkflowNote, error) {
	var note WorkflowNote
	err := s.db.QueryRowContext(ctx, `
SELECT id, workflow_id, author, body, repo, created_at
FROM workflow_notes WHERE id = ?`, id).Scan(
		&note.ID, &note.WorkflowID, &note.Author, &note.Body, &note.Repo,
		&note.CreatedAt)
	return note, err
}

// GetWorkflowNote returns the globally identified workflow journal entry.
func (s *Store) GetWorkflowNote(ctx context.Context, id int64) (WorkflowNote, error) {
	return s.getWorkflowNote(ctx, id)
}

func (s *Store) ListWorkflowNotes(ctx context.Context, workflowID string, limit int) ([]WorkflowNote, error) {
	rows, err := s.db.QueryContext(ctx, ListWorkflowNotesSQL, workflowID, workflowQueryLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []WorkflowNote
	for rows.Next() {
		var note WorkflowNote
		if err := rows.Scan(&note.ID, &note.WorkflowID, &note.Author, &note.Body, &note.Repo, &note.CreatedAt); err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The descending query makes LIMIT select the newest rows; restore the
	// chronological order callers expect from this workflow timeline API.
	slices.Reverse(notes)
	return notes, nil
}

// ListWorkflowNotesByBodyPrefix returns recent journal entries whose body starts
// with prefix. It supports typed org signal feeds without parsing unrelated
// workflow notes.
func (s *Store) ListWorkflowNotesByBodyPrefix(ctx context.Context, prefix string, limit int) ([]WorkflowNote, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, workflow_id, author, body, repo, created_at
FROM workflow_notes
WHERE substr(body, 1, length(?)) = ?
ORDER BY created_at DESC, id DESC
LIMIT ?`, prefix, prefix, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	notes := []WorkflowNote{}
	for rows.Next() {
		var note WorkflowNote
		if err := rows.Scan(&note.ID, &note.WorkflowID, &note.Author, &note.Body, &note.Repo, &note.CreatedAt); err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

// ListAllRepoWorkflowNotesByBodyPrefix returns EVERY note whose body starts
// with prefix and whose repo is repo (COLLATE NOCASE) or empty, newest first,
// with no window. The journal's repo column is optional, so a repo-less note
// is included and the caller decides from the body which repo it names. It is
// for prefixes whose notes are few and must all be seen, such as the
// stalled-PR holds (#2677): a windowed read let notes on one pull request hide
// another pull request's newest hold decision.
func (s *Store) ListAllRepoWorkflowNotesByBodyPrefix(ctx context.Context, prefix string, repo string) ([]WorkflowNote, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, workflow_id, author, body, repo, created_at
FROM workflow_notes
WHERE substr(body, 1, length(?)) = ? AND (repo = ? COLLATE NOCASE OR repo = '')
ORDER BY id DESC`, prefix, prefix, strings.TrimSpace(repo))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	notes := []WorkflowNote{}
	for rows.Next() {
		var note WorkflowNote
		if err := rows.Scan(&note.ID, &note.WorkflowID, &note.Author, &note.Body, &note.Repo, &note.CreatedAt); err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

// ListUnacknowledgedOrgDirectives returns the oldest outstanding directives.
// It is intentionally ASC and unbounded: a newer directive must never push the
// oldest unacknowledged obligation out of a DESC+LIMIT window.
//
// #1352: `done` terminates the obligation even when no ack was ever recorded.
// Completion is strictly stronger than receipt — once the work is finished the
// receipt question is moot — so a completed directive must not keep reading as
// outstanding here. Before the `done` VERB shipped this was unreachable in
// practice, because only a hand-written marker note could produce the state.
func (s *Store) ListUnacknowledgedOrgDirectives(ctx context.Context, targetRole string) ([]WorkflowNote, error) {
	targetRole = strings.ToLower(strings.TrimSpace(targetRole))
	rows, err := s.db.QueryContext(ctx, `SELECT d.id, d.workflow_id, d.author, d.body, d.repo, d.created_at
FROM workflow_notes d
WHERE substr(d.body, 1, length('[org:directive ')) = '[org:directive '
	AND (? = '' OR substr(d.body, 1, length('[org:directive to=' || ? || ' ')) = '[org:directive to=' || ? || ' ')
	AND NOT EXISTS (SELECT 1 FROM messages a WHERE a.thread_id=d.id AND a.kind IN ('handoff_accept','handoff_blocked','handoff_refused'))
	AND NOT EXISTS (
		SELECT 1 FROM workflow_notes r
		WHERE r.workflow_id = d.workflow_id AND (
			(
				substr(d.body, 1, length('[org:directive to=')) = '[org:directive to='
				AND instr(substr(d.body, length('[org:directive to=') + 1), ' ') > 1
				AND lower(trim(r.author)) = lower(substr(d.body, length('[org:directive to=') + 1,
					instr(substr(d.body, length('[org:directive to=') + 1), ' ') - 1))
				AND r.body = `+orgDirectiveAckMarkerSQLExpr("d.id", "lower(trim(r.author))")+`
			)
			OR substr(r.body, 1, length('[org:directive-delivered id=' || d.id || ' ')) = '[org:directive-delivered id=' || d.id || ' '
			OR substr(r.body, 1, length('[org:directive-cancel id=' || d.id || ' ')) = '[org:directive-cancel id=' || d.id || ' '
			OR substr(r.body, 1, length('[org:directive-done id=' || d.id || ' ')) = '[org:directive-done id=' || d.id || ' '
		)
	)
ORDER BY d.created_at ASC, d.id ASC`, targetRole, targetRole, targetRole)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	notes := []WorkflowNote{}
	for rows.Next() {
		var note WorkflowNote
		if err := rows.Scan(&note.ID, &note.WorkflowID, &note.Author, &note.Body, &note.Repo, &note.CreatedAt); err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

// The open-directive predicate, UNCORRELATED (#2138).
//
// The obvious spelling - NOT EXISTS whose marker text is built from d.id - is
// what shipped, and it forces SQLite to rescan every same-workflow sibling note
// for every candidate, because the comparison literal differs per outer row and
// no index can serve it. The plan LOOKS indexed (`SEARCH r USING
// idx_workflow_notes_wid`) and narrows almost nothing: note workflow_id
// cardinality is 443 distinct over 30,141 rows on the live store, and the
// largest bucket holds 8,007 - including every open directive. Measured there:
// 2,887 candidates x 8,007 siblings = 46,232,418 substr evaluations, 16.96s to
// return the number 4, and the sweep runs this predicate TWICE per pass on a
// one-minute ticker, so passes overlap and the daemon burns a core forever.
//
// The substr calls are NOT the cost: one linear pass over all 30,141 notes
// doing the same prefix tests measures 0.042s. The CORRELATION is the cost.
// Materializing the marker set once and anti-joining was proven set-EQUAL in
// both directions over all 2,887 live candidates before it shipped, rather than
// compared by count.
//
// THE SPEEDUP IS 24x, AND WHICH ENGINE MEASURED IT MATTERS. Through the shipped
// modernc pure-Go driver, running these methods against a snapshot of the live
// store: 38.1s -> 1.58s per sweep pass. The same SQL through the C sqlite3 CLI
// measures 0.079s, which is 215x - and 215x was published before anyone noticed
// the benchmark was not the engine that ships. Quote 24x.
//
// The explicit `INDEXED BY idx_workflow_notes_directive_oldest` hint on the LIST
// query was DROPPED here, because the two added LEFT JOINs make the hint a
// constraint on a plan it no longer describes. Review verified the planner still
// auto-selects that partial index for the WHERE plus ORDER BY on a synthetic
// dataset shaped like the live store's cardinality, so the plan is unchanged.
//
// Two details are load-bearing rather than incidental:
//
//   - `wid` is carried and joined. The predicate this replaces required the
//     marker to live in the SAME workflow_id, so dropping it would retire a
//     directive on a FOREIGN marker. A first draft did exactly that.
//   - the target is compared AS TEXT. The old predicate compared
//     '<prefix>' || d.id || ' ', so 'id=007 ' never matched directive 7 and
//     still must not; and the instr() guard leaves a marker with no space after
//     its id unmatched, for the same reason.
//
// Cost is now LINEAR in total notes rather than quadratic: 79ms at 30k notes,
// roughly 0.8s at 10x. That trade was taken deliberately over stamping a
// terminal column at write time, because there is no Go writer of these markers
// at all - they arrive as ordinary note bodies - so a write-time stamp would
// have to infer the same thing from the same text in a place where nothing
// checks it, and a missed path would be silent and permanent. See #2139.
//
// Every arm carries directiveMarkerIndexTerm. The longer prefix implies it, but
// the planner only matches the literal, and without it each arm scanned every
// note: 110,388 notes and 91 MB of bodies on the live store, twice per CTE,
// every minute (#2971).
const directiveTerminalMarkersCTE = `markers AS MATERIALIZED (
	SELECT m.workflow_id AS wid,
		substr(m.body, length('[org:directive-cancel id=') + 1,
			instr(substr(m.body, length('[org:directive-cancel id=') + 1), ' ') - 1) AS target
	FROM workflow_notes m
	WHERE substr(m.body, 1, ` + directiveMarkerIndexTerm + `
		AND substr(m.body, 1, length('[org:directive-cancel id=')) = '[org:directive-cancel id='
		AND instr(substr(m.body, length('[org:directive-cancel id=') + 1), ' ') > 1
	UNION ALL
	SELECT m.workflow_id,
		substr(m.body, length('[org:directive-done id=') + 1,
			instr(substr(m.body, length('[org:directive-done id=') + 1), ' ') - 1)
	FROM workflow_notes m
	WHERE substr(m.body, 1, ` + directiveMarkerIndexTerm + `
		AND substr(m.body, 1, length('[org:directive-done id=')) = '[org:directive-done id='
		AND instr(substr(m.body, length('[org:directive-done id=') + 1), ' ') > 1
)`

// directiveMarkerIndexTerm completes `substr(<alias>.body, 1, ` to the partial
// predicate of idx_workflow_notes_directive_markers. A query uses that index
// only if it spells the predicate exactly like the migration that created it,
// so every query takes it from here (#2973).
const directiveMarkerIndexTerm = `length('[org:directive-')) = '[org:directive-'`

// directiveAckMarkersCTE is the same rewrite for the ack timestamp the sweep
// reads alongside the open set. It was a correlated MIN() per candidate row,
// which is why the LIST half measured 21.16s against the COUNT half's 16.96s.
// Its arms carry the markers index's partial predicate for the same reason.
// A single receipt from the old protocol (even during rollback) preserves
// the legacy exemption until the recipient explicitly takes ownership.
const directiveAckMarkersCTE = `acks AS MATERIALIZED (
	SELECT wid, target, MIN(created_at) AS acked_at, MIN(explicit_handoff_protocol) AS protocol FROM (
		SELECT a.workflow_id AS wid,
			substr(a.body, length('[org:directive-ack id=') + 1,
				instr(substr(a.body, length('[org:directive-ack id=') + 1), ' ') - 1) AS target,
			a.created_at, a.explicit_handoff_protocol
		FROM workflow_notes a
		WHERE substr(a.body, 1, ` + directiveMarkerIndexTerm + `
			AND substr(a.body, 1, length('[org:directive-ack id=')) = '[org:directive-ack id='
			AND instr(substr(a.body, length('[org:directive-ack id=') + 1), ' ') > 1
		UNION ALL
		SELECT a.workflow_id,
			substr(a.body, length('[org:directive-delivered id=') + 1,
				instr(substr(a.body, length('[org:directive-delivered id=') + 1), ' ') - 1),
			a.created_at, a.explicit_handoff_protocol
		FROM workflow_notes a
		WHERE substr(a.body, 1, ` + directiveMarkerIndexTerm + `
			AND substr(a.body, 1, length('[org:directive-delivered id=')) = '[org:directive-delivered id='
			AND instr(substr(a.body, length('[org:directive-delivered id=') + 1), ' ') > 1
	) GROUP BY wid, target
)`

// countOpenOrgDirectiveObligationsSQL and listOpenOrgDirectiveObligationsSQL are
// named so a test can EXPLAIN the SHIPPED text. Asserting on a copy of a query
// proves nothing about the query that runs (#2138).
//
// The terminal anti-join is a membership test against one ephemeral index on
// (wid, target), built once. The LEFT JOIN it replaces got an automatic index
// on wid alone, and nearly every directive shares one workflow, so each
// directive walked every marker: quadratic again, 0.9s per statement through
// modernc on the live store (#2971).
//
// It is spelled CASE WHEN ... IN, not NOT IN, on purpose. NOT IN must tell
// false from UNKNOWN, so on every miss SQLite rewinds the whole marker list
// looking for a NULL, which is open directives times every marker again
// (#2972 review). A CASE condition treats UNKNOWN as false and stops at the
// index probe. No NULL can occur anyway: every column involved is NOT NULL.
const directiveNotTerminalSQL = `CASE WHEN (d.workflow_id, CAST(d.id AS TEXT)) IN (SELECT wid, target FROM markers) THEN 0 ELSE 1 END = 1`

const countOpenOrgDirectiveObligationsSQL = `
WITH ` + directiveTerminalMarkersCTE + `
SELECT COUNT(*)
FROM workflow_notes d
WHERE substr(d.body, 1, length('[org:directive ')) = '[org:directive '
	AND TRIM(d.directive_parked_at) = ''
	AND ` + directiveNotTerminalSQL

const listOpenOrgDirectiveObligationsSQL = `
WITH ` + directiveTerminalMarkersCTE + `,
` + directiveAckMarkersCTE + `
SELECT d.id, d.workflow_id, d.author, d.body, d.repo, d.created_at,
	d.directive_nudge_count, d.directive_last_nudged_at, d.directive_done_ttl_seconds,
	d.directive_done_nudge_count, d.directive_exhausted_at, d.directive_sender_notified_at,
	COALESCE(a.acked_at, ''),
	COALESCE(a.protocol = 0, 0)
FROM workflow_notes d
LEFT JOIN acks a ON a.wid = d.workflow_id AND a.target = CAST(d.id AS TEXT)
WHERE substr(d.body, 1, length('[org:directive ')) = '[org:directive '
	AND TRIM(d.directive_parked_at) = ''
	AND ` + directiveNotTerminalSQL + `
ORDER BY d.created_at ASC, d.id ASC
LIMIT ?`

// CountOpenOrgDirectiveObligations returns how many directives are currently
// open, using the SAME open-predicate as ListOpenOrgDirectiveObligations.
//
// #1352: it exists so the sweep window can be bounded by the LIVE POPULATION
// rather than a fixed oldest-N. This is the remedy the blocked-task evaluator
// already applies (it bounds its stale projection to len(blockedTasks)); a
// second, different mechanism would be worse than reusing the one that works.
func (s *Store) CountOpenOrgDirectiveObligations(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, countOpenOrgDirectiveObligationsSQL).Scan(&count)
	return count, err
}

// ListOpenOrgDirectiveObligations returns open directives oldest-first. The
// bounded ASC window is deliberate: a DESC+LIMIT query would discard exactly
// the oldest, most overdue obligations.
//
// #1352: the CALLER sizes the window from the live population. A fixed oldest-N
// starved newer directives forever once N immortal rows occupied it — and the
// unbounded acked-phase ladder guaranteed such rows existed. The bound here is
// now a SAFETY CEILING against a pathological population, not the working limit.
func (s *Store) ListOpenOrgDirectiveObligations(ctx context.Context, limit int) ([]OrgDirectiveObligation, error) {
	// #1352 B3: NO CEILING on a caller-supplied window. The blocked-task remedy
	// passes the full live population and clamps nothing; clamping to 200 meant a
	// population of 201 still starved directive 201 forever, which is the very
	// defect being fixed. Only an unset/invalid limit falls back to the default.
	if limit <= 0 {
		limit = directiveSweepCeiling
	}
	rows, err := s.db.QueryContext(ctx, listOpenOrgDirectiveObligationsSQL, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	obligations := make([]OrgDirectiveObligation, 0)
	for rows.Next() {
		var item OrgDirectiveObligation
		if err := rows.Scan(
			&item.ID, &item.WorkflowID, &item.Author, &item.Body, &item.Repo,
			&item.CreatedAt, &item.NudgeCount,
			&item.LastNudgedAt, &item.DoneTTLOverrideSeconds,
			&item.DoneNudgeCount, &item.ExhaustedAt, &item.SenderNotifiedAt, &item.AckedAt, &item.LegacyReceipt,
		); err != nil {
			return nil, err
		}
		obligations = append(obligations, item)
	}
	return obligations, rows.Err()
}

// MarkOrgDirectiveDoneNudged is MarkOrgDirectiveNudged for the COMPLETION phase
// (#1352). The completion phase counts separately because directive_nudge_count
// is cumulative across both phases and never resets at ack, so one shared
// counter cannot express a per-phase cap. It also refuses an already-exhausted
// row, so the terminal state cannot be walked back by a racing sweep.
func (s *Store) MarkOrgDirectiveDoneNudged(ctx context.Context, id int64, expectedCount int, expectedLastNudgedAt string, nudgedAt time.Time) (int, bool, error) {
	stamp := nudgedAt.UTC().Format(time.RFC3339Nano)
	result, err := s.db.ExecContext(ctx, `
UPDATE workflow_notes
SET directive_done_nudge_count = directive_done_nudge_count + 1,
	directive_last_nudged_at = ?
WHERE id = ?
	AND directive_done_nudge_count = ?
	AND directive_last_nudged_at = ?
	AND TRIM(directive_exhausted_at) = ''
	AND TRIM(directive_parked_at) = ''
	AND substr(body, 1, length('[org:directive ')) = '[org:directive '
	AND NOT EXISTS (
		SELECT 1 FROM workflow_notes r
		WHERE r.workflow_id = workflow_notes.workflow_id AND (
			substr(r.body, 1, length('[org:directive-cancel id=' || workflow_notes.id || ' ')) = '[org:directive-cancel id=' || workflow_notes.id || ' '
			OR substr(r.body, 1, length('[org:directive-done id=' || workflow_notes.id || ' ')) = '[org:directive-done id=' || workflow_notes.id || ' '
		)
	)`,
		stamp, id, expectedCount, expectedLastNudgedAt)
	if err != nil {
		return expectedCount, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return expectedCount, false, err
	}
	if affected == 0 {
		return expectedCount, false, nil
	}
	return expectedCount + 1, true, nil
}

// MarkOrgDirectiveExhausted stamps the TERMINAL state of the nudge ladder
// (#1352). Deliberately a stamp on the directive row rather than a deletion or
// an exclusion: the obligation stays LISTED and queryable, carrying visible
// evidence that it ended un-completed. A ladder ending in silence would be worse
// than one that never stopped. Idempotent — the first stamp wins.
func (s *Store) MarkOrgDirectiveExhausted(ctx context.Context, id int64, at time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
UPDATE workflow_notes
SET directive_exhausted_at = ?
WHERE id = ?
	AND TRIM(directive_exhausted_at) = ''
	AND substr(body, 1, length('[org:directive ')) = '[org:directive '`,
		at.UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// MarkOrgDirectiveNudged atomically advances one persisted counter. The
// expected values make a repeated or concurrent evaluator pass a no-op rather
// than a duplicate wake.
//
// #1352: it is also the THIRD obligation-state site, and it must be terminator-
// aware. ListOpenOrgDirectiveObligations can return an open row, a done or
// cancel marker can commit in the gap, and the claim would still succeed —
// after which evaluateOrgDirectiveTTLs emits a nudge for an obligation that has
// already ended. Re-checking the terminators inside the SAME atomic UPDATE
// closes that window: the claim is the last point before the wake, so it is the
// correct place to enforce it. Cancel is included alongside done because it
// carries the identical promise and the identical race.
func (s *Store) MarkOrgDirectiveNudged(ctx context.Context, id int64, expectedCount int, expectedLastNudgedAt string, nudgedAt time.Time) (int, bool, error) {
	stamp := nudgedAt.UTC().Format(time.RFC3339Nano)
	result, err := s.db.ExecContext(ctx, `
UPDATE workflow_notes
SET directive_nudge_count = directive_nudge_count + 1,
	directive_last_nudged_at = ?
WHERE id = ?
	AND directive_nudge_count = ?
	AND directive_last_nudged_at = ?
	AND TRIM(directive_parked_at) = ''
	AND substr(body, 1, length('[org:directive ')) = '[org:directive '
	AND NOT EXISTS (
		SELECT 1 FROM workflow_notes r
		WHERE r.workflow_id = workflow_notes.workflow_id AND (
			substr(r.body, 1, length('[org:directive-cancel id=' || workflow_notes.id || ' ')) = '[org:directive-cancel id=' || workflow_notes.id || ' '
			OR substr(r.body, 1, length('[org:directive-done id=' || workflow_notes.id || ' ')) = '[org:directive-done id=' || workflow_notes.id || ' '
		)
	)`,
		stamp, id, expectedCount, expectedLastNudgedAt)
	if err != nil {
		return expectedCount, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return expectedCount, false, err
	}
	if affected == 0 {
		return expectedCount, false, nil
	}
	return expectedCount + 1, true, nil
}

func (s *Store) ListWorkflowSummaries(ctx context.Context) ([]WorkflowSummary, error) {
	rows, err := s.db.QueryContext(ctx, ListWorkflowSummariesSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkflowSummary
	for rows.Next() {
		var item WorkflowSummary
		if err := rows.Scan(&item.WorkflowID, &item.JobCount, &item.Queued, &item.Running,
			&item.Succeeded, &item.Failed, &item.Blocked, &item.Cancelled,
			&item.InputTokens, &item.OutputTokens, &item.CacheReadTokens, &item.CacheWriteTokens,
			&item.NoteCount, &item.FirstAt, &item.LastAt,
			&item.LastNote, &item.LastAuthor, &item.LastHumanAuthor, &item.LastFailureAt,
			&item.LastNoteAt, &item.LastHumanNoteAt, &item.LastMergedReceiptAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListJobsByWorkflow intentionally omits payload: workflow membership, filters,
// rendering, blocker detail, timestamps, and token totals use scalar columns.
func (s *Store) ListJobsByWorkflow(ctx context.Context, workflowID string, limit int) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, ListJobsByWorkflowSQL, workflowID, workflowQueryLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Model, &job.WorkflowID, &job.Repo, &job.PullRequest,
			&job.BlockerRetryAt, &job.BlockerSuggestedAction,
			&job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.CreatedAt, &job.UpdatedAt); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The descending query makes LIMIT select the newest rows; restore the
	// chronological order callers expect from this workflow timeline API.
	slices.Reverse(jobs)
	return jobs, nil
}

// ListDetailedJobsByWorkflow returns full job rows for the workflow-filtered
// `job list` surface. Keep ListJobsByWorkflow scalar for workflow show: payloads
// may contain large prompts/results that its timeline renderer does not use.
func (s *Store) ListDetailedJobsByWorkflow(ctx context.Context, workflowID string, limit int) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, ListDetailedJobsByWorkflowSQL, workflowID, workflowQueryLimit(limit))
	if err != nil {
		return nil, err
	}
	jobs, err := scanJobs(rows)
	if err != nil {
		return nil, err
	}
	// Match ListJobsByWorkflow's chronological return contract after limiting
	// the descending query to the newest rows.
	slices.Reverse(jobs)
	return jobs, nil
}

// ListWorkflowGraphJobs returns every job carrying workflowID, including the
// payload and denormalized root needed to assemble complete run trees. The
// query is intentionally label-bounded and uses idx_jobs_workflow_id.
func (s *Store) ListWorkflowGraphJobs(ctx context.Context, workflowID string) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, ListWorkflowGraphJobsSQL, workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.Agent, &job.Type, &job.State, &job.Payload, &job.Model,
			&job.ParentJobID, &job.DelegationID, &job.DelegationDepth, &job.RootID,
			&job.WorkflowID, &job.InputTokens, &job.OutputTokens, &job.CacheReadTokens, &job.CacheWriteTokens, &job.CreatedAt,
			&job.UpdatedAt); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// WorkflowNoteCounts returns note totals for the requested workflow labels in
// one grouped indexed query. Missing labels are omitted from the result map.
func (s *Store) WorkflowNoteCounts(ctx context.Context, workflowIDs []string) (map[string]int, error) {
	out := make(map[string]int, len(workflowIDs))
	if len(workflowIDs) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(workflowIDs)), ",")
	args := make([]any, len(workflowIDs))
	for i, workflowID := range workflowIDs {
		args[i] = workflowID
	}
	rows, err := s.db.QueryContext(ctx, `SELECT workflow_id, COUNT(*)
FROM workflow_notes INDEXED BY idx_workflow_notes_wid
WHERE workflow_id IN (`+placeholders+`)
GROUP BY workflow_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var workflowID string
		var count int
		if err := rows.Scan(&workflowID, &count); err != nil {
			return nil, err
		}
		out[workflowID] = count
	}
	return out, rows.Err()
}

func (s *Store) CountJobsByWorkflow(ctx context.Context, workflowID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, CountJobsByWorkflowSQL, workflowID).Scan(&count)
	return count, err
}

func (s *Store) WorkflowSummary(ctx context.Context, workflowID string) (WorkflowSummary, error) {
	var item WorkflowSummary
	var firstAt, lastAt sql.NullString
	err := s.db.QueryRowContext(ctx, WorkflowSummarySQL, workflowID).Scan(
		&item.WorkflowID, &item.JobCount, &item.Queued, &item.Running, &item.Succeeded,
		&item.Failed, &item.Blocked, &item.Cancelled, &item.InputTokens,
		&item.OutputTokens, &item.CacheReadTokens, &item.CacheWriteTokens,
		&item.NoteCount, &firstAt, &lastAt, &item.LastNote, &item.LastAuthor,
		&item.LastHumanAuthor, &item.LastFailureAt, &item.LastNoteAt, &item.LastHumanNoteAt,
		&item.LastMergedReceiptAt)
	if err != nil {
		return WorkflowSummary{}, err
	}
	item.FirstAt, item.LastAt = firstAt.String, lastAt.String
	return item, nil
}

// ListWorkflowRepos returns distinct repositories for every indexed workflow
// without reading job payloads.
func (s *Store) ListWorkflowRepos(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, ListWorkflowReposSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var workflowID, repo string
		if err := rows.Scan(&workflowID, &repo); err != nil {
			return nil, err
		}
		out[workflowID] = append(out[workflowID], repo)
	}
	return out, rows.Err()
}
