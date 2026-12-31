package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const boardChangeColumns = `b.project, b.attempt, b.epoch, b.revision, b.state, b.expires_at,
	c.seq, c.kind, c.basis, c.scope, c.actor, c.responsible, c.recipient, c.unblocker, c.next_action,
	c.claim_id, c.claim_action, c.claim_mode, c.claim_from, c.successor, c.depends_on,
	c.source_kind, c.source_id, c.source_version, c.subject, c.outcome, c.replaces,
	c.occurred_at, c.observed_at, c.expires_at, c.retired_seq, c.fallback_kind, c.fallback_id`

// queryBoardChanges selects changes as c, joined with their board as b.
func queryBoardChanges(ctx context.Context, tx *sql.Tx, now time.Time, where string, args ...any) ([]BoardChange, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+boardChangeColumns+`
		FROM board_changes c JOIN boards b ON b.epoch = c.epoch WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var changes []BoardChange
	for rows.Next() {
		c, err := scanBoardChange(rows, now)
		if err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, rows.Err()
}

func scanBoardChange(row agentScanner, now time.Time) (BoardChange, error) {
	var c BoardChange
	var state, boardExpires, scope, dependsOn, occurred, observed, expires string
	if err := row.Scan(&c.Project, &c.Attempt, &c.Epoch, &c.Revision, &state, &boardExpires,
		&c.Seq, &c.Kind, &c.Basis, &scope, &c.Actor, &c.Responsible, &c.Recipient, &c.Unblocker, &c.NextAction,
		&c.ClaimID, &c.ClaimAction, &c.ClaimMode, &c.ClaimFrom, &c.Successor, &dependsOn,
		&c.SourceKind, &c.SourceID, &c.SourceVersion, &c.Subject, &c.Outcome, &c.Replaces,
		&occurred, &observed, &expires, &c.RetiredBy, &c.FallbackKind, &c.FallbackID); err != nil {
		return c, err
	}
	c.EventID = boardEventID(c.Epoch, c.Seq)
	err := errors.Join(json.Unmarshal([]byte(scope), &c.Scope), json.Unmarshal([]byte(dependsOn), &c.DependsOn))
	var boardExpiresAt time.Time
	for _, field := range []struct {
		text string
		into *time.Time
	}{{occurred, &c.OccurredAt}, {observed, &c.ObservedAt}, {expires, &c.ExpiresAt}, {boardExpires, &boardExpiresAt}} {
		if err == nil {
			*field.into, err = parseWorkspaceTime(field.text)
		}
	}
	if c.RetiredBy == 0 && state == BoardStateOpen && now.Before(boardExpiresAt) {
		c.Holder = c.claimHolderAt(now)
	}
	return c, err
}

func (c *BoardChange) claimHolderAt(at time.Time) string {
	if (c.ClaimAction == BoardClaimReserve || c.ClaimAction == BoardClaimTransfer) &&
		(c.ExpiresAt.IsZero() || at.Before(c.ExpiresAt)) {
		return c.Responsible
	}
	return ""
}

func boardEventID(epoch, seq int64) string { return fmt.Sprintf("b%d-%d", epoch, seq) }

func parseBoardEventID(epoch int64, id string) (int64, bool) {
	text, ok := strings.CutPrefix(id, fmt.Sprintf("b%d-", epoch))
	seq, err := strconv.ParseInt(text, 10, 64)
	return seq, ok && err == nil && seq > 0 && id == boardEventID(epoch, seq)
}

// boardActionable drops claim offers nobody can accept any more, because the
// offer or its claim has expired or has no holder. They stay in the history,
// and the claim itself stays visible as unowned. It takes the time twice.
const boardActionable = `(c.kind != 'ready' OR c.claim_id = '' OR (c.expires_at = '' OR c.expires_at > ?)
	AND EXISTS(SELECT 1 FROM board_changes held WHERE held.epoch = c.epoch AND held.claim_id = c.claim_id
		AND held.kind = 'claim' AND held.retired_seq = 0 AND held.claim_action IN ('reserve', 'transfer')
		AND (held.expires_at = '' OR held.expires_at > ?)))`

// currentBoardChangeTx returns one item that is still current.
func currentBoardChangeTx(ctx context.Context, a *boardAccess, eventID string) (BoardChange, error) {
	seq, ok := parseBoardEventID(a.board.Epoch, eventID)
	if !ok {
		return BoardChange{}, fmt.Errorf("%w: event ID", ErrBoardInvalid)
	}
	stamp := formatWorkspaceTime(a.now)
	found, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? AND c.seq = ? AND c.retired_seq = 0 AND `+boardActionable,
		a.board.Epoch, seq, stamp, stamp)
	if err != nil {
		return BoardChange{}, err
	}
	if len(found) == 0 {
		return BoardChange{}, fmt.Errorf("%w: %s is not current", ErrBoardConflict, eventID)
	}
	return found[0], nil
}

func currentBoardClaimsTx(ctx context.Context, tx *sql.Tx, epoch int64, now time.Time) ([]BoardChange, error) {
	return queryBoardChanges(ctx, tx, now, `c.epoch = ? AND c.retired_seq = 0 AND c.kind = 'claim' ORDER BY c.seq`, epoch)
}

// requireRoom bounds what a generation can hold. Ending a claim is exempt, so a
// full board can still be wound down.
func (a *boardAccess) requireRoom() error {
	if a.board.lastSeq >= boardMaxChanges {
		return fmt.Errorf("%w: the board holds its maximum of %d changes; replace it", ErrBoardConflict, boardMaxChanges)
	}
	return nil
}

// appendBoardChangeTx gives the change the next sequence of the generation and
// stores it. A change with ClaimAction reserve and no ClaimID starts a claim.
func appendBoardChangeTx(ctx context.Context, a *boardAccess, c BoardChange) (BoardChange, error) {
	c.BoardRef, c.Revision, c.ObservedAt = a.board.BoardRef, a.board.revision, a.now
	if err := a.tx.QueryRowContext(ctx, `UPDATE boards SET last_seq = last_seq + 1 WHERE epoch = ? RETURNING last_seq`,
		c.Epoch).Scan(&c.Seq); err != nil {
		return BoardChange{}, err
	}
	a.board.lastSeq = c.Seq
	c.EventID = boardEventID(c.Epoch, c.Seq)
	if c.ClaimAction == BoardClaimReserve {
		c.ClaimID = fmt.Sprintf("c%d-%d", c.Epoch, c.Seq)
	}
	c.Holder = c.claimHolderAt(a.now)
	if c.ClaimAction == BoardClaimRelease || c.Kind == BoardKindSuperseded {
		c.RetiredBy = c.Seq // history only: it leaves nothing to act on
	}
	scope, err := json.Marshal(c.Scope)
	if err != nil {
		return BoardChange{}, err
	}
	dependsOn, err := json.Marshal(c.DependsOn)
	if err != nil {
		return BoardChange{}, err
	}
	_, err = a.tx.ExecContext(ctx, `INSERT INTO board_changes(epoch, seq, kind, basis, scope, actor, responsible, recipient,
		unblocker, next_action, claim_id, claim_action, claim_mode, claim_from, successor, depends_on, source_kind, source_id,
		source_version, subject, outcome, replaces, occurred_at, observed_at, expires_at, retired_seq)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Epoch, c.Seq, c.Kind, c.Basis, string(scope), c.Actor, c.Responsible, c.Recipient,
		c.Unblocker, c.NextAction, c.ClaimID, c.ClaimAction, c.ClaimMode, c.ClaimFrom, c.Successor, string(dependsOn),
		c.SourceKind, c.SourceID, c.SourceVersion, c.Subject, c.Outcome, c.Replaces,
		formatWorkspaceTime(c.OccurredAt), formatWorkspaceTime(c.ObservedAt), formatWorkspaceTime(c.ExpiresAt), c.RetiredBy)
	return c, err
}

// retireBoardChangeTx takes an item out of the current view and retires its
// unsent wakes. The item stays in the history.
func retireBoardChangeTx(ctx context.Context, a *boardAccess, seq, by int64) error {
	if _, err := a.tx.ExecContext(ctx, `UPDATE board_changes SET retired_seq = ? WHERE epoch = ? AND seq = ? AND retired_seq = 0`,
		by, a.board.Epoch, seq); err != nil {
		return err
	}
	return retireBoardWakesTx(ctx, a.tx, a.board.Epoch, seq, "", "board item is no longer current", a.now)
}

// requireBoardPeerTx returns the membership of a role somebody wants to address.
func requireBoardPeerTx(ctx context.Context, a *boardAccess, role string) (*boardMember, error) {
	member, err := boardMemberTx(ctx, a.tx, a.board.Epoch, role)
	if err != nil {
		return nil, err
	}
	ok := member != nil
	if ok {
		if ok, err = boardRoleEligibleTx(ctx, a.tx, a.policy, a.board.BoardRef, "", role, a.now); err != nil {
			return nil, err
		}
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s is not an eligible member", ErrBoardInvalid, role)
	}
	return member, nil
}

// requireBoardExpiry checks an optional expiry against the board's own.
func (a *boardAccess) requireBoardExpiry(at time.Time) error {
	if !at.IsZero() && (!at.After(a.now) || at.After(a.board.expiresAt)) {
		return fmt.Errorf("%w: expiry must be in the future and within the board's", ErrBoardInvalid)
	}
	return nil
}

// BoardPost records anything but a claim. All text fields are identifiers.
type BoardPost struct {
	OperationID string
	Ref         BoardRef
	Kind        string
	// Basis is observed or hypothesis. Verified comes from RecordBoardEvidence.
	Basis string
	// Scope is taken from the replaced item for kind superseded.
	Scope       []string
	Responsible string
	Recipient   string
	Unblocker   string
	NextAction  string
	// ClaimID offers the caller's claim to Recipient: kind ready with next
	// action accept_transfer.
	ClaimID    string
	DependsOn  []string
	SourceKind string
	SourceID   string
	Subject    string
	// Replaces retires a current item the caller posted, owns or was asked
	// about.
	Replaces   string
	OccurredAt time.Time
	// ExpiresAt or TTL sets an optional item deadline within the board's own.
	// TTL is resolved inside the first committed execution so retries keep it.
	ExpiresAt time.Time
	TTL       time.Duration
}

func (in *BoardPost) normalize() error {
	if err := normalizeBoardOperation(&in.Ref, in.OperationID); err != nil {
		return err
	}
	for _, role := range []*string{&in.Responsible, &in.Recipient, &in.Unblocker} {
		if err := normalizeBoardRole(role); err != nil {
			return err
		}
	}
	var err error
	if in.Scope, err = normalizeBoardIDs("scopes", in.Scope); err != nil {
		return err
	}
	if in.DependsOn, err = normalizeBoardIDs("dependencies", in.DependsOn); err != nil {
		return err
	}
	in.OccurredAt, in.ExpiresAt = in.OccurredAt.UTC(), in.ExpiresAt.UTC()
	hasSource := in.SourceKind != "" || in.SourceID != ""
	invalid := ""
	switch {
	case (!in.ExpiresAt.IsZero() && in.TTL != 0) || in.TTL < 0 || in.TTL > BoardRetention:
		invalid = "use either expiry timestamp or positive ttl within board retention"
	case in.Basis != BoardBasisObserved && in.Basis != BoardBasisHypothesis:
		invalid = "basis must be observed or hypothesis"
	case hasSource && (!slices.Contains(boardSourceKinds, in.SourceKind) || !boardSourcePattern.MatchString(in.SourceID)):
		invalid = "source"
	case in.Subject != "" && !boardSourcePattern.MatchString(in.Subject):
		invalid = "subject"
	case !slices.Contains(boardNextActions, in.NextAction):
		invalid = "next action"
	case (len(in.Scope) == 0) != (in.Kind == BoardKindSuperseded):
		invalid = "scope is required, except for superseded, which takes none"
	case (in.ClaimID != "") != (in.NextAction == BoardActionAcceptTransfer), in.ClaimID != "" && in.Kind != BoardKindReady:
		invalid = "a claim is offered by a ready post with next action accept_transfer"
	}
	if invalid == "" {
		switch in.Kind {
		case BoardKindFinding, BoardKindWarning:
		case BoardKindQuestion:
			if in.Recipient == "" {
				invalid = "a question needs a recipient"
			}
		case BoardKindBlocked:
			if in.Unblocker == "" || (len(in.DependsOn) == 0 && !hasSource) {
				invalid = "blocked needs an unblocker and what is missing"
			}
		case BoardKindReady:
			if in.Recipient == "" || in.NextAction == "" || in.Basis != BoardBasisObserved {
				invalid = "ready needs a recipient, a next action and basis observed"
			}
		case BoardKindDone:
			if in.Basis != BoardBasisObserved {
				invalid = "done needs basis observed"
			}
		case BoardKindSuperseded:
			if in.Replaces == "" {
				invalid = "superseded needs the item it replaces"
			}
		default:
			invalid = "kind"
		}
	}
	if invalid != "" {
		return fmt.Errorf("%w: %s", ErrBoardInvalid, invalid)
	}
	return nil
}

// PostBoardChange appends one change. It asserts nothing about gates,
// directives or waits: those keep their own records.
func (s *Store) PostBoardChange(ctx context.Context, p BoardPrincipal, in BoardPost, now time.Time) (BoardChange, error) {
	err := in.normalize()
	if err != nil {
		return BoardChange{}, err
	}
	var out BoardChange
	err = s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if a.member == nil {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "post", in.OperationID, in, func() (BoardChange, int64, error) {
			change, err := postBoardChangeTx(ctx, a, in)
			return change, in.Ref.Epoch, err
		})
		return err
	})
	if err != nil {
		return BoardChange{}, err
	}
	return out, nil
}

func postBoardChangeTx(ctx context.Context, a *boardAccess, in BoardPost) (BoardChange, error) {
	if err := a.requireOpen(in.Ref); err != nil {
		return BoardChange{}, err
	}
	if err := a.requireRoom(); err != nil {
		return BoardChange{}, err
	}
	expiresAt := in.ExpiresAt
	if in.TTL > 0 {
		expiresAt = a.now.Add(in.TTL)
	}
	if err := a.requireBoardExpiry(expiresAt); err != nil {
		return BoardChange{}, err
	}
	if !boardSubset(in.Scope, a.board.scopes) {
		return BoardChange{}, fmt.Errorf("%w: scope is not on this board", ErrBoardInvalid)
	}
	var recipient *boardMember
	for _, role := range []string{in.Responsible, in.Recipient, in.Unblocker} {
		if role == "" {
			continue
		}
		member, err := requireBoardPeerTx(ctx, a, role)
		if err != nil {
			return BoardChange{}, err
		}
		if role == in.Recipient {
			recipient = member
		}
	}
	for _, id := range in.DependsOn {
		seq, ok := parseBoardEventID(a.board.Epoch, id)
		if !ok || seq > a.board.lastSeq {
			return BoardChange{}, fmt.Errorf("%w: dependency %s is not on this board", ErrBoardInvalid, id)
		}
	}
	var retire []int64
	if in.Replaces != "" {
		replaced, err := currentBoardChangeTx(ctx, a, in.Replaces)
		if err != nil {
			return BoardChange{}, err
		}
		if replaced.Kind == BoardKindClaim || replaced.Basis == BoardBasisVerified {
			return BoardChange{}, fmt.Errorf("%w: a claim or verified evidence cannot be replaced by a post", ErrBoardInvalid)
		}
		if !a.isOwner() && !slices.Contains([]string{replaced.Actor, replaced.Responsible, replaced.Recipient, replaced.Unblocker}, a.role) {
			return BoardChange{}, fmt.Errorf("%w: only a role named by the item or the owner may replace it", ErrBoardConflict)
		}
		if in.Kind == BoardKindSuperseded {
			in.Scope = replaced.Scope
		}
		retire = append(retire, replaced.Seq)
	}
	if in.ClaimID != "" {
		claim, err := boardClaimTx(ctx, a, in.ClaimID)
		if err != nil {
			return BoardChange{}, err
		}
		if claim.Holder != a.role {
			return BoardChange{}, fmt.Errorf("%w: only its holder can offer a claim", ErrBoardConflict)
		}
		if in.Recipient == a.role || !slices.Equal(in.Scope, claim.Scope) {
			return BoardChange{}, fmt.Errorf("%w: an offer names another role and the claim's exact scope", ErrBoardInvalid)
		}
		// An offer its recipient could not accept must not replace one that works.
		if !boardSubset(claim.Scope, recipient.scopes) {
			return BoardChange{}, fmt.Errorf("%w: the claim is outside the recipient's assigned scopes", ErrBoardInvalid)
		}
		offers, err := boardClaimOffersTx(ctx, a, in.ClaimID)
		if err != nil {
			return BoardChange{}, err
		}
		for _, offer := range offers {
			retire = append(retire, offer.Seq)
		}
	}
	change, err := appendBoardChangeTx(ctx, a, BoardChange{Kind: in.Kind, Basis: in.Basis, Scope: in.Scope, Actor: a.role,
		Responsible: in.Responsible, Recipient: in.Recipient, Unblocker: in.Unblocker, NextAction: in.NextAction,
		ClaimID: in.ClaimID, DependsOn: in.DependsOn, SourceKind: in.SourceKind, SourceID: in.SourceID, Subject: in.Subject,
		Replaces: in.Replaces, OccurredAt: in.OccurredAt, ExpiresAt: expiresAt})
	if err != nil {
		return BoardChange{}, err
	}
	for _, seq := range retire {
		if err := retireBoardChangeTx(ctx, a, seq, change.Seq); err != nil {
			return BoardChange{}, err
		}
	}
	return change, nil
}

// BoardClaim reserves scope, or ends or takes over a claim.
type BoardClaim struct {
	OperationID string
	Ref         BoardRef
	// Action is reserve, release, abandon or transfer. A transfer is called by
	// the successor and accepts the holder's offer.
	Action string
	// Scopes, Mode, ExpiresAt and TTL are for reserve only, ClaimID for the others.
	// TTL is resolved inside the first committed execution so retries keep it.
	Scopes    []string
	Mode      string
	ExpiresAt time.Time
	TTL       time.Duration
	ClaimID   string
}

// BoardClaimed is the claim's new state, with other held claims on the same
// scope. Those are only reported: they did not exclude this one.
type BoardClaimed struct {
	Claim    BoardChange   `json:"claim"`
	Overlaps []BoardChange `json:"overlaps,omitempty"`
}

// BoardClaimConflict is the ErrBoardConflict of an exclusive claim that
// overlaps others.
type BoardClaimConflict struct {
	Claims []BoardChange
}

func (e *BoardClaimConflict) Error() string {
	ids := make([]string, len(e.Claims))
	for i, claim := range e.Claims {
		ids[i] = claim.ClaimID + " held by " + claim.Holder
	}
	return "board conflict: scope is claimed exclusively: " + strings.Join(ids, ", ")
}

func (e *BoardClaimConflict) Unwrap() error { return ErrBoardConflict }

// ClaimBoardWork records an advisory reservation of work between members. It
// locks nothing outside the board and grants nothing.
func (s *Store) ClaimBoardWork(ctx context.Context, p BoardPrincipal, in BoardClaim, now time.Time) (BoardClaimed, error) {
	err := normalizeBoardOperation(&in.Ref, in.OperationID)
	if err != nil {
		return BoardClaimed{}, err
	}
	if in.Scopes, err = normalizeBoardIDs("scopes", in.Scopes); err != nil {
		return BoardClaimed{}, err
	}
	in.ExpiresAt = in.ExpiresAt.UTC()
	switch in.Action {
	case BoardClaimReserve:
		if len(in.Scopes) == 0 || in.ClaimID != "" || (in.Mode != BoardClaimExclusive && in.Mode != BoardClaimAdvisory) {
			return BoardClaimed{}, fmt.Errorf("%w: reserve needs scopes and mode exclusive or advisory", ErrBoardInvalid)
		}
		if (!in.ExpiresAt.IsZero() && in.TTL != 0) || in.TTL < 0 || in.TTL > BoardRetention {
			return BoardClaimed{}, fmt.Errorf("%w: use either expiry timestamp or positive ttl within %s", ErrBoardInvalid, BoardRetention)
		}
	case BoardClaimRelease, BoardClaimAbandon, BoardClaimTransfer:
		if in.ClaimID == "" || len(in.Scopes) != 0 || in.Mode != "" || !in.ExpiresAt.IsZero() || in.TTL != 0 {
			return BoardClaimed{}, fmt.Errorf("%w: %s takes only a claim ID", ErrBoardInvalid, in.Action)
		}
	default:
		return BoardClaimed{}, fmt.Errorf("%w: claim action", ErrBoardInvalid)
	}
	var out BoardClaimed
	err = s.withBoard(ctx, p, in.Ref, true, now, func(a *boardAccess) error {
		if a.member == nil {
			return ErrBoardUnavailable
		}
		out, err = boardOperation(ctx, a, in.Ref, "claim", in.OperationID, in, func() (BoardClaimed, int64, error) {
			if err := a.requireOpen(in.Ref); err != nil {
				return BoardClaimed{}, 0, err
			}
			claimed, err := claimBoardWorkTx(ctx, a, in)
			return claimed, in.Ref.Epoch, err
		})
		return err
	})
	if err != nil {
		return BoardClaimed{}, err
	}
	return out, nil
}

func claimBoardWorkTx(ctx context.Context, a *boardAccess, in BoardClaim) (BoardClaimed, error) {
	if in.Action == BoardClaimReserve {
		return reserveBoardWorkTx(ctx, a, in)
	}
	var out BoardClaimed
	claim, err := boardClaimTx(ctx, a, in.ClaimID)
	if err != nil {
		return out, err
	}
	switch in.Action {
	case BoardClaimRelease:
		// The owner may also clear a claim nobody holds any more.
		if claim.Holder != a.role && (claim.Holder != "" || !a.isOwner()) {
			return out, fmt.Errorf("%w: only its holder can release a claim", ErrBoardConflict)
		}
	case BoardClaimAbandon:
		if claim.Holder == "" || (claim.Holder != a.role && !a.isOwner()) {
			return out, fmt.Errorf("%w: only its holder or the owner can abandon a held claim", ErrBoardConflict)
		}
	case BoardClaimTransfer:
		offers, err := boardClaimOffersTx(ctx, a, in.ClaimID)
		if err != nil {
			return out, err
		}
		offered := slices.ContainsFunc(offers, func(offer BoardChange) bool {
			return offer.Recipient == a.role && offer.Actor == claim.Holder &&
				(offer.ExpiresAt.IsZero() || a.now.Before(offer.ExpiresAt))
		})
		if !offered {
			return out, fmt.Errorf("%w: its holder has not offered you this claim", ErrBoardConflict)
		}
		if !boardSubset(claim.Scope, a.member.scopes) {
			return out, fmt.Errorf("%w: the claim is outside your assigned scopes", ErrBoardInvalid)
		}
	}
	successor := ""
	if in.Action == BoardClaimTransfer {
		successor = a.role
	}
	out.Claim, err = endBoardClaimTx(ctx, a, claim, in.Action, successor)
	return out, err
}

func reserveBoardWorkTx(ctx context.Context, a *boardAccess, in BoardClaim) (BoardClaimed, error) {
	var out BoardClaimed
	if err := a.requireRoom(); err != nil {
		return out, err
	}
	expiresAt := in.ExpiresAt
	if in.TTL > 0 {
		expiresAt = a.now.Add(in.TTL)
	}
	if err := a.requireBoardExpiry(expiresAt); err != nil {
		return out, err
	}
	if !boardSubset(in.Scopes, a.member.scopes) {
		return out, fmt.Errorf("%w: scope is outside your assigned scopes", ErrBoardInvalid)
	}
	claims, err := currentBoardClaimsTx(ctx, a.tx, a.board.Epoch, a.now)
	if err != nil {
		return out, err
	}
	var exclusive []BoardChange
	var unowned []BoardChange
	for _, claim := range claims {
		switch {
		case claim.Holder == "":
			if boardSubset(claim.Scope, in.Scopes) {
				unowned = append(unowned, claim)
			}
		case boardOverlaps(claim.Scope, in.Scopes):
			out.Overlaps = append(out.Overlaps, claim)
			if in.Mode == BoardClaimExclusive && claim.ClaimMode == BoardClaimExclusive {
				exclusive = append(exclusive, claim)
			}
		}
	}
	if len(exclusive) > 0 {
		return BoardClaimed{}, &BoardClaimConflict{Claims: exclusive}
	}
	out.Claim, err = appendBoardChangeTx(ctx, a, BoardChange{Kind: BoardKindClaim, Basis: BoardBasisObserved, Scope: in.Scopes,
		Actor: a.role, Responsible: a.role, ClaimAction: BoardClaimReserve, ClaimMode: in.Mode, ExpiresAt: expiresAt})
	if err != nil {
		return BoardClaimed{}, err
	}
	for _, claim := range unowned {
		if err := retireBoardClaimTx(ctx, a, claim, out.Claim.Seq); err != nil {
			return BoardClaimed{}, err
		}
	}
	return out, nil
}

// retireBoardClaimTx retires a claim's state together with its offers, which
// mean nothing without it.
func retireBoardClaimTx(ctx context.Context, a *boardAccess, claim BoardChange, by int64) error {
	retire, err := boardClaimOffersTx(ctx, a, claim.ClaimID)
	if err != nil {
		return err
	}
	for _, old := range append(retire, claim) {
		if err := retireBoardChangeTx(ctx, a, old.Seq, by); err != nil {
			return err
		}
	}
	return nil
}

// boardClaimTx returns the current state of a claim.
func boardClaimTx(ctx context.Context, a *boardAccess, claimID string) (BoardChange, error) {
	found, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? AND c.retired_seq = 0 AND c.kind = 'claim' AND c.claim_id = ?`,
		a.board.Epoch, claimID)
	if err != nil {
		return BoardChange{}, err
	}
	if len(found) == 0 {
		return BoardChange{}, fmt.Errorf("%w: no current claim has that ID", ErrBoardConflict)
	}
	return found[0], nil
}

func boardClaimOffersTx(ctx context.Context, a *boardAccess, claimID string) ([]BoardChange, error) {
	return queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? AND c.retired_seq = 0 AND c.kind = 'ready' AND c.claim_id = ?`,
		a.board.Epoch, claimID)
}

// withdrawBoardOffersTx ends the claim offers that role could still accept. Each
// gets its own superseded entry, so a reader that follows the history learns of
// it. Like ending a claim it needs no room: an offer ends only once.
func withdrawBoardOffersTx(ctx context.Context, a *boardAccess, role string) error {
	stamp := formatWorkspaceTime(a.now)
	offers, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? AND c.retired_seq = 0 AND c.kind = 'ready'
		AND c.claim_id != '' AND c.recipient = ? AND `+boardActionable+` ORDER BY c.seq`, a.board.Epoch, role, stamp, stamp)
	if err != nil {
		return err
	}
	for _, offer := range offers {
		ended, err := appendBoardChangeTx(ctx, a, BoardChange{Kind: BoardKindSuperseded, Basis: BoardBasisObserved,
			Scope: offer.Scope, Actor: a.role, Replaces: offer.EventID})
		if err != nil {
			return err
		}
		if err := retireBoardChangeTx(ctx, a, offer.Seq, ended.Seq); err != nil {
			return err
		}
	}
	return nil
}

// endBoardClaimTx records release, abandon or transfer as the claim's new state
// and retires the previous state and any open offer.
func endBoardClaimTx(ctx context.Context, a *boardAccess, claim BoardChange, action, successor string) (BoardChange, error) {
	next := BoardChange{Kind: BoardKindClaim, Basis: BoardBasisObserved, Scope: claim.Scope, Actor: a.role,
		ClaimID: claim.ClaimID, ClaimAction: action, ClaimMode: claim.ClaimMode, Replaces: claim.EventID}
	if action == BoardClaimTransfer {
		next.Responsible, next.Successor, next.ClaimFrom, next.ExpiresAt = successor, successor, claim.Holder, claim.ExpiresAt
	}
	next, err := appendBoardChangeTx(ctx, a, next)
	if err != nil {
		return BoardChange{}, err
	}
	return next, retireBoardClaimTx(ctx, a, claim, next.Seq)
}

// BoardEvidence is an occurrence that an authoritative record in this store
// proves.
type BoardEvidence struct {
	Ref BoardRef
	// Revision must be the board's: evidence for another revision never counts.
	Revision   string
	SourceKind string
	SourceID   string
	// SourceVersion orders records of one source about one subject; 0 when the
	// source has no order.
	SourceVersion int64
	// Subject is what the outcome is about: a check, artifact or destination.
	Subject    string
	Outcome    string
	Scope      []string
	OccurredAt time.Time
}

// BoardEvidenceVerifier returns nil only if the record named by the evidence
// exists and proves every field of it. It reads through tx, the store's only
// connection, and must not use the Store.
type BoardEvidenceVerifier func(ctx context.Context, tx *sql.Tx, evidence BoardEvidence) error

// SetBoardEvidenceVerifier installs the verifier. Without one no evidence is
// accepted.
func (s *Store) SetBoardEvidenceVerifier(verify BoardEvidenceVerifier) { s.boardEvidence = verify }

// RecordBoardEvidence records verified evidence. It is the only source of basis
// verified and is for the daemon, not for a role: the verifier decides, not the
// caller, and it decides every time, so evidence that was withdrawn since is not
// answered from memory. The same evidence again returns the original item; with
// another scope or time it is a conflict, as a correction needs its own version.
// A newer version retires older ones, a late older version is kept as history
// only, and contradicting outcomes that cannot be ordered both stay current:
// unknown.
func (s *Store) RecordBoardEvidence(ctx context.Context, in BoardEvidence, now time.Time) (BoardChange, error) {
	err := in.Ref.normalize()
	if err != nil {
		return BoardChange{}, err
	}
	if in.Scope, err = normalizeBoardIDs("scopes", in.Scope); err != nil {
		return BoardChange{}, err
	}
	if !slices.Contains(boardSourceKinds, in.SourceKind) || !boardSourcePattern.MatchString(in.SourceID) || in.SourceVersion < 0 ||
		!boardSourcePattern.MatchString(in.Subject) || !slices.Contains(boardOutcomes, in.Outcome) || in.OccurredAt.IsZero() {
		return BoardChange{}, fmt.Errorf("%w: evidence", ErrBoardInvalid)
	}
	if s.boardEvidence == nil {
		return BoardChange{}, ErrBoardUnavailable
	}
	var out BoardChange
	err = s.withBoardTx(ctx, in.Ref, true, now, func(a *boardAccess) error {
		if a.board == nil {
			return ErrBoardUnavailable
		}
		if err := a.requireOpen(in.Ref); err != nil {
			return err
		}
		if in.Revision != a.board.revision || !boardSubset(in.Scope, a.board.scopes) {
			return fmt.Errorf("%w: evidence is for another revision or scope", ErrBoardInvalid)
		}
		// The verifier's reason may quote the record, so it stays with the verifier.
		if s.boardEvidence(ctx, a.tx, in) != nil {
			return fmt.Errorf("%w: evidence was not proven", ErrBoardInvalid)
		}
		out, err = recordBoardEvidenceTx(ctx, a, in)
		return err
	})
	if err != nil {
		return BoardChange{}, err
	}
	return out, nil
}

func recordBoardEvidenceTx(ctx context.Context, a *boardAccess, in BoardEvidence) (BoardChange, error) {
	known, err := queryBoardChanges(ctx, a.tx, a.now, `c.epoch = ? AND c.basis = 'verified'
		AND c.source_kind = ? AND c.source_id = ? AND c.subject = ? ORDER BY c.seq`,
		a.board.Epoch, in.SourceKind, in.SourceID, in.Subject)
	if err != nil {
		return BoardChange{}, err
	}
	var older []BoardChange
	var newer int64
	for _, item := range known {
		switch {
		case item.SourceVersion == in.SourceVersion:
			if item.Outcome != in.Outcome {
				continue
			}
			if !slices.Equal(item.Scope, in.Scope) || !item.OccurredAt.Equal(in.OccurredAt) {
				return BoardChange{}, fmt.Errorf("%w: this evidence is recorded with another scope or time", ErrBoardConflict)
			}
			return item, nil
		case item.RetiredBy != 0 || item.SourceVersion == 0 || in.SourceVersion == 0:
		case item.SourceVersion < in.SourceVersion:
			older = append(older, item)
		default:
			newer = item.Seq
		}
	}
	if err := a.requireRoom(); err != nil {
		return BoardChange{}, err
	}
	change := BoardChange{Kind: BoardKindDone, Basis: BoardBasisVerified, Scope: in.Scope, SourceKind: in.SourceKind,
		SourceID: in.SourceID, SourceVersion: in.SourceVersion, Subject: in.Subject, Outcome: in.Outcome,
		OccurredAt: in.OccurredAt.UTC(), RetiredBy: newer}
	switch in.Outcome {
	case "check_passed", "check_failed", "approved":
		change.Kind = BoardKindFinding
	}
	if len(older) > 0 {
		change.Replaces = older[len(older)-1].EventID
	}
	if change, err = appendBoardChangeTx(ctx, a, change); err != nil {
		return BoardChange{}, err
	}
	for _, item := range older {
		if err := retireBoardChangeTx(ctx, a, item.Seq, change.Seq); err != nil {
			return BoardChange{}, err
		}
	}
	return change, nil
}
