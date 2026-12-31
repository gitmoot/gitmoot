package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/boardid"
	"github.com/gitmoot/gitmoot/internal/orgrole"
)

// Release boards (#3464) are scoped views for one release team, off by
// default. The contract is skills/gitmoot/references/BOARDS.md. A board never
// changes another table, except that ending board work retires board wakes that
// were not sent yet.

const (
	// BoardRetention bounds both a board's lifetime and how long an ended one
	// is kept. The lifetime bound is what makes a purge safe: a delayed retry
	// of the original open names an expiry that has passed by then.
	BoardRetention = 30 * 24 * time.Hour

	// WakeOutboxSourceBoard is the wake_outbox source_kind of a board wake; its
	// source_id is "<epoch>:<sequence>".
	WakeOutboxSourceBoard = "board_change"
	// WakeOutboxKindBoard is the first part of a board wake's coalesce key, so
	// that it never shares a batch with ordinary mail.
	WakeOutboxKindBoard = "board"

	BoardModeOff       = "off"
	BoardModeShadow    = "shadow"
	BoardModeShared    = "shared"
	BoardModeSelective = "selective"

	BoardStateOpen       = "open"
	BoardStateClosed     = "closed"
	BoardStateSuperseded = "superseded"
	BoardStateExpired    = "expired"
	BoardStateRolledBack = "rolled_back"

	BoardKindClaim      = "claim"
	BoardKindFinding    = "finding"
	BoardKindWarning    = "warning"
	BoardKindQuestion   = "question"
	BoardKindBlocked    = "blocked"
	BoardKindReady      = "ready"
	BoardKindDone       = "done"
	BoardKindSuperseded = "superseded"

	BoardBasisObserved   = "observed"
	BoardBasisHypothesis = "hypothesis"
	BoardBasisVerified   = "verified"

	BoardClaimReserve  = "reserve"
	BoardClaimRelease  = "release"
	BoardClaimAbandon  = "abandon"
	BoardClaimTransfer = "transfer"

	BoardClaimExclusive = "exclusive"
	BoardClaimAdvisory  = "advisory"

	// BoardActionAcceptTransfer is the next action of a ready post that offers
	// a claim to its recipient.
	BoardActionAcceptTransfer = "accept_transfer"

	boardMaxChanges = 10000
	boardMaxItems   = 64
	boardMaxPage    = 200
)

var (
	// ErrBoardUnavailable is the one answer for a board that is switched off,
	// absent or not open to this caller. It never says which.
	ErrBoardUnavailable = errors.New("board unavailable")
	// ErrBoardStale tells an authorized caller that its epoch or cursor is not
	// the current one: read the current view again.
	ErrBoardStale = errors.New("board epoch or cursor is stale; read the current view again")
	// ErrBoardClosed tells an authorized caller that the board has ended.
	ErrBoardClosed = errors.New("board has ended")
	// ErrBoardConflict reports a reused operation ID with other input, an
	// exclusive claim that overlaps, or an item that is no longer current.
	ErrBoardConflict = errors.New("board conflict")
	// ErrBoardInvalid reports input the board contract does not allow.
	ErrBoardInvalid = errors.New("invalid board input")
)

var (
	boardNextActions = []string{"", "answer", "fix", "install", "merge", "retry", "roll_back", "unblock", "verify", BoardActionAcceptTransfer}
	boardSourceKinds = []string{"awaited_fact", "check", "directive", "install", "issue", "job", "merge", "message", "note", "pull_request", "review", "rollback", "verification"}
	boardOutcomes    = []string{"check_passed", "check_failed", "approved", "merged", "installed", "verified", "rolled_back"}
)

// BoardPolicy is the trusted configuration of one project. The zero value
// denies everything.
type BoardPolicy struct {
	// Mode is off, shadow, shared or selective. Only an explicit off lets
	// maintenance end open boards; an empty or unknown mode just denies access.
	// An off policy that is otherwise complete, with LocalRole, still lets the
	// owner reconcile retired boards (AuthenticateBoardReconciler), nothing else.
	Mode string
	// Activation is positive and rises whenever boards are switched on again. A
	// board belongs to the activation and mode it was opened under and is dead
	// under any other, so switching back on revives nothing.
	Activation int64
	// Attempt is the one release attempt of the project that may have a board.
	Attempt string
	// Owner is the one role that may open, replace and close; also in Members.
	Owner string
	// Members is the opt-in roster, and RosterSource says where it is recorded.
	Members      []string
	RosterSource string
	// InScope checks the current org assignment independently of opt-in.
	// A missing lookup denies everyone.
	InScope func(role string) bool
	// Reviewers are roles that review this project; they are always denied.
	Reviewers []string
	// LocalRole is the role proven for the calling process, never one the caller
	// named. Empty means no proof, and no local access.
	LocalRole string
	// IsBound reports whether a role's own process is proven alive right now. It
	// gets a lowercase role and is asked only before a delivery. nil denies.
	IsBound func(role string) bool
	// AllowExport approves ExportBoard.
	AllowExport bool
	// Preserve lists attempts under a preservation hold: they are not purged.
	// It is read from an off policy too, but only if Activation is positive:
	// otherwise the project counts as unconfigured, its holds are unknown and
	// none of its boards is purged.
	Preserve []string
}

// BoardPolicyResolver returns the current policy of one lowercase owner/repo.
// It runs inside board transactions on the store's only connection, so it must
// not use the Store.
type BoardPolicyResolver func(ctx context.Context, project string) (BoardPolicy, error)

// SetBoardPolicy installs the policy resolver. Without one, or while it fails,
// every board operation answers ErrBoardUnavailable.
func (s *Store) SetBoardPolicy(resolve BoardPolicyResolver) { s.boardPolicy = resolve }

// BoardPrincipal is an authenticated acting role, bound to one project, attempt
// and activation. Only the store makes one, and each operation verifies it
// again.
type BoardPrincipal struct {
	project    string
	attempt    string
	activation int64
	role       string
}

// Role is the authenticated role.
func (p BoardPrincipal) Role() string { return p.role }

// Project is the normalized owner/repo the principal is bound to.
func (p BoardPrincipal) Project() string { return p.project }

// AuthenticateLocalBoard returns the principal of the calling process: the
// policy's proven LocalRole. It takes no role, so a caller cannot choose one.
func (s *Store) AuthenticateLocalBoard(ctx context.Context, project string) (BoardPrincipal, error) {
	project = strings.ToLower(strings.TrimSpace(project))
	policy, err := s.currentBoardPolicy(ctx, project)
	if err != nil {
		return BoardPrincipal{}, err
	}
	p := BoardPrincipal{project: project, attempt: policy.Attempt, activation: policy.Activation, role: policy.LocalRole}
	if !p.matches(policy, project) {
		return BoardPrincipal{}, ErrBoardUnavailable
	}
	return p, nil
}

// BoardReconciler is the release owner, authenticated only to reconcile retired
// boards. It works while boards are explicitly off too, and it is a type of its
// own so that no ordinary operation accepts it.
type BoardReconciler struct{ principal BoardPrincipal }

// AuthenticateBoardReconciler returns the reconciler of the calling process if
// the policy, off or not, is complete and proves the owner as its LocalRole.
func (s *Store) AuthenticateBoardReconciler(ctx context.Context, project string) (BoardReconciler, error) {
	project = strings.ToLower(strings.TrimSpace(project))
	policy, err := s.boardReconcilerPolicy(ctx, project)
	if err != nil {
		return BoardReconciler{}, err
	}
	p := BoardPrincipal{project: project, attempt: policy.Attempt, activation: policy.Activation, role: policy.LocalRole}
	if !p.matches(policy, project) || p.role != policy.Owner {
		return BoardReconciler{}, ErrBoardUnavailable
	}
	return BoardReconciler{p}, nil
}

// matches reports whether the policy still proves the principal.
func (p BoardPrincipal) matches(policy BoardPolicy, project string) bool {
	return p.role != "" && p.role == policy.LocalRole && p.project == project &&
		p.attempt == policy.Attempt && p.activation == policy.Activation
}

// BoardRef names one generation of a board. Epochs rise with every generation
// in the store and are never reused, also after a purge; they are not
// consecutive within an attempt.
type BoardRef struct {
	Project string `json:"project"`
	Attempt string `json:"attempt"`
	Epoch   int64  `json:"epoch"`
}

func (r *BoardRef) normalize() error {
	r.Project = strings.ToLower(strings.TrimSpace(r.Project))
	if !boardid.ValidProject(r.Project) || !boardid.Valid(r.Attempt) || r.Epoch < 0 {
		return fmt.Errorf("%w: project, attempt or epoch", ErrBoardInvalid)
	}
	return nil
}

// BoardChange is one entry of a board's ordered history: typed metadata and
// references, never free text.
type BoardChange struct {
	BoardRef
	Revision string   `json:"revision"`
	Seq      int64    `json:"sequence"`
	EventID  string   `json:"event_id"`
	Kind     string   `json:"kind"`
	Basis    string   `json:"basis"`
	Scope    []string `json:"scope,omitempty"`
	// Actor is empty for evidence recorded by the trusted verifier.
	Actor       string `json:"actor,omitempty"`
	Responsible string `json:"responsible,omitempty"`
	Recipient   string `json:"recipient,omitempty"`
	Unblocker   string `json:"unblocker,omitempty"`
	NextAction  string `json:"next_action,omitempty"`
	ClaimID     string `json:"claim_id,omitempty"`
	ClaimAction string `json:"claim_action,omitempty"`
	ClaimMode   string `json:"claim_mode,omitempty"`
	// ClaimFrom and Successor are both sides of an accepted transfer.
	ClaimFrom     string    `json:"claim_from,omitempty"`
	Successor     string    `json:"successor,omitempty"`
	DependsOn     []string  `json:"dependency_ids,omitempty"`
	SourceKind    string    `json:"source_kind,omitempty"`
	SourceID      string    `json:"source_id,omitempty"`
	SourceVersion int64     `json:"source_version,omitempty"`
	Subject       string    `json:"subject,omitempty"`
	Outcome       string    `json:"outcome,omitempty"`
	Replaces      string    `json:"replaces,omitempty"`
	OccurredAt    time.Time `json:"occurred_at,omitzero"`
	ObservedAt    time.Time `json:"observed_at"`
	ExpiresAt     time.Time `json:"expires_at,omitzero"`
	// RetiredBy is the sequence that ended this item; 0 while it is current.
	RetiredBy int64 `json:"retired_by,omitempty"`
	// RestoredFrom links a fresh observation to the original verified source.
	RestoredFrom  int64 `json:"restored_from,omitempty"`
	receiptDigest string
	// Holder is who holds a current claim. A current claim without a holder was
	// abandoned or has expired: it is unowned, not done.
	Holder string `json:"holder,omitempty"`
	// Receipts are filled in by BoardCurrent and BoardChanges only.
	Receipts []BoardReceipt `json:"receipts,omitempty"`
	// FallbackKind and FallbackID name the direct route that took over an item
	// left unresolved when its board ended.
	FallbackKind string `json:"fallback_kind,omitempty"`
	FallbackID   string `json:"fallback_id,omitempty"`
}

// BoardReceipt records that a role confirmed one stage of an item. No stage
// implies another.
type BoardReceipt struct {
	Role  string    `json:"role"`
	Stage string    `json:"stage"`
	At    time.Time `json:"at"`
}

type boardRow struct {
	BoardRef
	revision, owner, mode, state  string
	rosterSource, assignmentBlock string
	activation, lastSeq           int64
	scopes                        []string
	openedAt, expiresAt, endedAt  time.Time
}

const boardColumns = `epoch, project, attempt, revision, owner_role, mode, state, roster_source, assignment_block,
	activation, last_seq, scopes, opened_at, expires_at, ended_at`

func scanBoard(row agentScanner) (boardRow, error) {
	var b boardRow
	var scopes, opened, expires, ended string
	if err := row.Scan(&b.Epoch, &b.Project, &b.Attempt, &b.revision, &b.owner, &b.mode, &b.state, &b.rosterSource,
		&b.assignmentBlock, &b.activation, &b.lastSeq, &scopes, &opened, &expires, &ended); err != nil {
		return b, err
	}
	err := json.Unmarshal([]byte(scopes), &b.scopes)
	for _, field := range []struct {
		text string
		into *time.Time
	}{{opened, &b.openedAt}, {expires, &b.expiresAt}, {ended, &b.endedAt}} {
		if err == nil {
			*field.into, err = parseWorkspaceTime(field.text)
		}
	}
	return b, err
}

// effectiveState is the state policy and clock give the board now, whether or
// not maintenance has recorded it yet.
func (b boardRow) effectiveState(policy BoardPolicy, now time.Time) string {
	switch {
	case b.state != BoardStateOpen:
		return b.state
	case policy.Activation != b.activation || policy.Mode != b.mode || policy.Attempt != b.Attempt:
		return BoardStateRolledBack
	case !now.Before(b.expiresAt):
		return BoardStateExpired
	}
	return BoardStateOpen
}

// resolveBoardPolicy returns the project's policy, normalized. A policy that is
// missing, incomplete or contradictory is an error, which is not the same as
// off: it denies access but ends no board.
func (s *Store) resolveBoardPolicy(ctx context.Context, project string) (BoardPolicy, error) {
	return s.loadBoardPolicy(ctx, project, false)
}

// loadBoardPolicy is resolveBoardPolicy, which strips an off policy of its
// roster. With reconcile an off policy must be as complete as any other.
func (s *Store) loadBoardPolicy(ctx context.Context, project string, reconcile bool) (BoardPolicy, error) {
	if s.boardPolicy == nil {
		return BoardPolicy{}, errors.New("no board policy is configured")
	}
	p, err := s.boardPolicy(ctx, project)
	if err != nil {
		return BoardPolicy{}, err
	}
	if p.Mode == BoardModeOff && !reconcile {
		return BoardPolicy{Mode: BoardModeOff, Activation: p.Activation, Preserve: p.Preserve}, nil
	}
	for _, list := range []*[]string{&p.Members, &p.Reviewers} {
		roles := make([]string, 0, len(*list))
		for _, role := range *list {
			if role = orgrole.Normalize(role); role != "" {
				if !orgrole.Valid(role) {
					return BoardPolicy{}, errors.New("invalid board role")
				}
				roles = append(roles, role)
			}
		}
		*list = roles
	}
	p.Owner = orgrole.Normalize(p.Owner)
	p.LocalRole = orgrole.Normalize(p.LocalRole)
	switch {
	case p.Mode != BoardModeOff && p.Mode != BoardModeShadow && p.Mode != BoardModeShared && p.Mode != BoardModeSelective:
		return BoardPolicy{}, errors.New("board mode is not off, shadow, shared or selective")
	case p.Activation <= 0:
		return BoardPolicy{}, errors.New("board activation is not positive")
	case !boardid.Valid(p.Attempt):
		return BoardPolicy{}, errors.New("board attempt is missing or malformed")
	case !boardid.Valid(p.RosterSource):
		return BoardPolicy{}, errors.New("board roster source is missing or malformed")
	case p.Owner == "" || !slices.Contains(p.Members, p.Owner):
		return BoardPolicy{}, errors.New("board owner is not in the roster")
	}
	return p, nil
}

// currentBoardPolicy is the policy an operation applies. Off and broken look
// the same to the caller.
func (s *Store) currentBoardPolicy(ctx context.Context, project string) (BoardPolicy, error) {
	policy, err := s.resolveBoardPolicy(ctx, project)
	if err != nil || policy.Mode == BoardModeOff {
		return BoardPolicy{}, ErrBoardUnavailable
	}
	return policy, nil
}

// boardReconcilerPolicy is currentBoardPolicy for reconciliation, which an
// explicit off does not stop.
func (s *Store) boardReconcilerPolicy(ctx context.Context, project string) (BoardPolicy, error) {
	policy, err := s.loadBoardPolicy(ctx, project, true)
	if err != nil {
		return BoardPolicy{}, ErrBoardUnavailable
	}
	return policy, nil
}

// boardAccess is what one transaction may do: the policy, the verified role and
// the attempt's newest generation.
type boardAccess struct {
	tx     *sql.Tx
	now    time.Time
	policy BoardPolicy
	role   string
	// board is nil when the attempt has no generation.
	board *boardRow
	// member is nil for an owner who is not a member of the generation.
	member *boardMember
}

type boardMember struct {
	scopes     []string
	subscribed bool
}

func (a *boardAccess) isOwner() bool { return a.role == a.policy.Owner }

// requireOpen is the check of every write that needs the live generation.
func (a *boardAccess) requireOpen(ref BoardRef) error {
	if ref.Epoch != a.board.Epoch {
		return ErrBoardStale
	}
	if a.board.effectiveState(a.policy, a.now) != BoardStateOpen {
		return ErrBoardClosed
	}
	return nil
}

// withBoardTx runs fn in one transaction for the attempt the policy allows. It
// proves no caller: only withBoard and the daemon's own operations use it. The
// switch is read once before the transaction, so a disabled board costs no
// lock, and again inside it.
func (s *Store) withBoardTx(ctx context.Context, ref BoardRef, write bool, now time.Time, fn func(*boardAccess) error) error {
	return s.withBoardPolicyTx(ctx, s.currentBoardPolicy, ref, write, now, fn)
}

func (s *Store) withBoardPolicyTx(ctx context.Context, resolve BoardPolicyResolver, ref BoardRef, write bool, now time.Time, fn func(*boardAccess) error) (err error) {
	defer func() { err = maskBoardError(err) }()
	if _, err := resolve(ctx, ref.Project); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if write {
		if err := lockBoardsTx(ctx, tx); err != nil {
			return err
		}
	}
	a := &boardAccess{tx: tx, now: now.UTC()}
	if a.policy, err = resolve(ctx, ref.Project); err != nil {
		return err
	}
	if ref.Attempt != a.policy.Attempt {
		return ErrBoardUnavailable
	}
	board, err := latestBoardTx(ctx, tx, ref)
	if err == nil {
		a.board = &board
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := fn(a); err != nil || !write {
		return err
	}
	return tx.Commit()
}

// boardStorageError is any failure that is not a board answer. Its text is safe
// to print; the cause is there for errors.Is and errors.As.
type boardStorageError struct{ cause error }

func (e *boardStorageError) Error() string { return "board storage failed" }
func (e *boardStorageError) Unwrap() error { return e.cause }

func maskBoardError(err error) error {
	if err == nil {
		return nil
	}
	for _, answer := range []error{ErrBoardUnavailable, ErrBoardStale, ErrBoardClosed, ErrBoardConflict, ErrBoardInvalid} {
		if errors.Is(err, answer) {
			return err
		}
	}
	return &boardStorageError{cause: err}
}

// withBoard is withBoardTx for a principal: it verifies the binding and the
// role's access to the attempt before fn sees anything.
func (s *Store) withBoard(ctx context.Context, p BoardPrincipal, ref BoardRef, write bool, now time.Time, fn func(*boardAccess) error) error {
	return s.withBoardTx(ctx, ref, write, now, func(a *boardAccess) error {
		if err := a.enter(ctx, p, ref); err != nil {
			return err
		}
		return fn(a)
	})
}

// withBoardReconciler is withBoard for the owner's reconciliation, also while
// boards are off. fn must touch only what retiredBoardTx returns.
func (s *Store) withBoardReconciler(ctx context.Context, r BoardReconciler, ref BoardRef, write bool, now time.Time, fn func(*boardAccess) error) error {
	return s.withBoardPolicyTx(ctx, s.boardReconcilerPolicy, ref, write, now, func(a *boardAccess) error {
		if err := a.enter(ctx, r.principal, ref); err != nil {
			return err
		}
		if !a.isOwner() || a.board == nil {
			return ErrBoardUnavailable
		}
		return fn(a)
	})
}

func (a *boardAccess) enter(ctx context.Context, p BoardPrincipal, ref BoardRef) error {
	if !p.matches(a.policy, ref.Project) {
		return ErrBoardUnavailable
	}
	a.role = p.role
	var err error
	if a.board != nil {
		if a.member, err = boardMemberTx(ctx, a.tx, a.board.Epoch, a.role); err != nil {
			return err
		}
	}
	if a.member == nil && !a.isOwner() {
		return ErrBoardUnavailable
	}
	if ok, err := boardRoleEligibleTx(ctx, a.tx, a.policy, ref, "", a.role, a.now); err != nil {
		return err
	} else if !ok {
		return ErrBoardUnavailable
	}
	return nil
}

// lockBoardsTx takes the write lock before anything is read: a transaction
// that reads first fails at once when another process commits in between.
func lockBoardsTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM boards WHERE epoch = 0`)
	return err
}

func latestBoardTx(ctx context.Context, tx *sql.Tx, ref BoardRef) (boardRow, error) {
	return scanBoard(tx.QueryRowContext(ctx, `SELECT `+boardColumns+` FROM boards
		WHERE project = ? AND attempt = ? ORDER BY epoch DESC LIMIT 1`, ref.Project, ref.Attempt))
}

// boardMemberTx returns the unrevoked membership, or nil.
func boardMemberTx(ctx context.Context, tx *sql.Tx, epoch int64, role string) (*boardMember, error) {
	var m boardMember
	var scopes string
	err := tx.QueryRowContext(ctx, `SELECT scopes, subscribed FROM board_members
		WHERE epoch = ? AND role = ? AND revoked_at = ''`, epoch, role).Scan(&scopes, &m.subscribed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, json.Unmarshal([]byte(scopes), &m.scopes)
}

// A direct obligation does not require board membership, but it does need
// an active org role assigned to this project. The bound agent is also
// needed for the separate reviewer exclusion on board access.
func boardOrgRoleTx(ctx context.Context, tx *sql.Tx, policy BoardPolicy, role string) (bool, string, error) {
	if policy.InScope == nil || !policy.InScope(role) {
		return false, "", nil
	}
	var archived bool
	var bound string
	err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM org_role_archived WHERE lower(role) = ?)
		OR EXISTS(SELECT 1 FROM org_archive_pending WHERE lower(role) = ?),
		COALESCE((SELECT agent_name FROM org_seat_agent_identity WHERE lower(role) = ?), '')`,
		role, role, role).Scan(&archived, &bound)
	return err == nil && !archived, bound, err
}

// boardRoleEligibleTx reports whether role may take part in the attempt now: on
// the roster, in org scope, not archived and not reviewing the attempt. A role
// reviews the attempt when it, or the agent its seat is bound to, has a review
// job of the project that is active, began after the attempt was first opened,
// or is on one of its revisions. Who reviews is the rule of
// ReviewerIdentity: the job's agent, and acting_org_role only without
// one. Beside an agent that field names the requester, who may well be the
// release owner. revision is a revision about to be opened.
func boardRoleEligibleTx(ctx context.Context, tx *sql.Tx, policy BoardPolicy, ref BoardRef, revision, role string, now time.Time) (bool, error) {
	if !slices.Contains(policy.Members, role) || slices.Contains(policy.Reviewers, role) {
		return false, nil
	}
	active, bound, err := boardOrgRoleTx(ctx, tx, policy, role)
	if err != nil || !active {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT agent,
		CASE WHEN json_valid(payload) THEN COALESCE(json_extract(payload, '$.acting_org_role'), '') ELSE '' END
		FROM jobs WHERE type = 'review' AND lower(repo) = ?
		AND (state IN ('queued', 'running', 'blocked')
			OR COALESCE(datetime(created_at) >= datetime(COALESCE(
				(SELECT MIN(opened_at) FROM boards WHERE project = ? AND attempt = ?), ?)), 1)
			OR CASE WHEN json_valid(payload) THEN lower(COALESCE(json_extract(payload, '$.head_sha'), '')) ELSE '' END
				IN (SELECT revision FROM boards WHERE project = ? AND attempt = ? UNION SELECT ? WHERE ? != ''))`,
		ref.Project, ref.Project, ref.Attempt, formatWorkspaceTime(now),
		ref.Project, ref.Attempt, revision, revision)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var agent, actingRole string
		if err := rows.Scan(&agent, &actingRole); err != nil {
			return false, err
		}
		reviewer, _ := ReviewerIdentity(agent, actingRole)
		if strings.EqualFold(reviewer, role) || (bound != "" && strings.EqualFold(reviewer, bound)) {
			return false, nil
		}
	}
	return true, rows.Err()
}

// boardOperation runs a write once per (project, attempt, actor, operation ID).
// Equal input returns the result as it was then; other input is a conflict. The
// result is stored with the generation run returns and purged with it. It is no
// way around that generation's end: a role that was enrolled again does not get
// results of a replaced generation, and once the newest has ended only its open
// and close are answered. A reconcile is about an ended generation anyway.
func boardOperation[T any](ctx context.Context, a *boardAccess, ref BoardRef, name, operationID string, input any, run func() (T, int64, error)) (T, error) {
	var result T
	encoded, err := json.Marshal(input)
	if err != nil {
		return result, err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(append([]byte(name+"\n"), encoded...)))
	var storedHash, stored string
	var storedEpoch int64
	err = a.tx.QueryRowContext(ctx, `SELECT input_hash, result, epoch FROM board_operations
		WHERE project = ? AND attempt = ? AND actor = ? AND operation_id = ?`,
		ref.Project, ref.Attempt, a.role, operationID).Scan(&storedHash, &stored, &storedEpoch)
	if err == nil {
		switch {
		case storedHash != hash:
			return result, fmt.Errorf("%w: operation ID was used with other input", ErrBoardConflict)
		case name == "reconcile":
		case a.board == nil || storedEpoch != a.board.Epoch:
			return result, ErrBoardStale
		case name != "open" && name != "close" && a.board.effectiveState(a.policy, a.now) != BoardStateOpen:
			return result, ErrBoardClosed
		}
		return result, json.Unmarshal([]byte(stored), &result)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	result, epoch, err := run()
	if err != nil {
		return result, err
	}
	if encoded, err = json.Marshal(result); err != nil {
		return result, err
	}
	_, err = a.tx.ExecContext(ctx, `INSERT INTO board_operations(project, attempt, actor, operation_id, epoch, input_hash, result)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, ref.Project, ref.Attempt, a.role, operationID, epoch, hash, string(encoded))
	return result, err
}

func normalizeBoardOperation(ref *BoardRef, operationID string) error {
	if !boardid.Valid(operationID) {
		return fmt.Errorf("%w: operation ID", ErrBoardInvalid)
	}
	return ref.normalize()
}

// normalizeBoardIDs returns the sorted set of identifiers.
func normalizeBoardIDs(what string, ids []string) ([]string, error) {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	if len(ids) > boardMaxItems {
		return nil, fmt.Errorf("%w: more than %d %s", ErrBoardInvalid, boardMaxItems, what)
	}
	for _, id := range ids {
		if !boardid.Valid(id) {
			return nil, fmt.Errorf("%w: %s", ErrBoardInvalid, what)
		}
	}
	return ids, nil
}

func normalizeBoardRole(role *string) error {
	*role = orgrole.Normalize(*role)
	if *role != "" && !orgrole.Valid(*role) {
		return fmt.Errorf("%w: role", ErrBoardInvalid)
	}
	return nil
}

func boardSubset(part, whole []string) bool {
	return !slices.ContainsFunc(part, func(id string) bool { return !slices.Contains(whole, id) })
}

func boardOverlaps(a, b []string) bool {
	return slices.ContainsFunc(a, func(id string) bool { return slices.Contains(b, id) })
}

// boardCursor encodes a position in one stream of one role and generation. It
// is a position, not a credential: every read checks access first.
func boardCursor(ref BoardRef, role, stream string, seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(boardCursorScope(ref, role, stream) + ":" + strconv.FormatInt(seq, 10)))
}

func boardCursorScope(ref BoardRef, role, stream string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%d\n%s\n%s", ref.Project, ref.Attempt, ref.Epoch, role, stream)))
	return fmt.Sprintf("%x", sum[:8])
}

func parseBoardCursor(cursor string, ref BoardRef, role, stream string, lastSeq int64) (int64, error) {
	if cursor == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, ErrBoardStale
	}
	scope, position, _ := strings.Cut(string(raw), ":")
	seq, err := strconv.ParseInt(position, 10, 64)
	if err != nil || scope != boardCursorScope(ref, role, stream) || seq < 0 || seq > lastSeq {
		return 0, ErrBoardStale
	}
	return seq, nil
}
