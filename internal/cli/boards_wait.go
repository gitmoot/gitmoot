package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
)

func runBoardWait(command string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("board "+command, flag.ContinueOnError)
	var ref db.BoardRef
	fs.StringVar(&ref.Project, "project", "", "canonical owner/repo project")
	fs.StringVar(&ref.Attempt, "attempt", "", "opaque release attempt ID")
	fs.Int64Var(&ref.Epoch, "epoch", 0, "open board epoch")
	home := fs.String("home", "", "home directory to use instead of the current user's home")
	jsonOutput := fs.Bool("json", false, "print structured JSON output")
	var op, expires string
	var id int64
	var ttl time.Duration
	var conditions, scope boardListFlag
	var req db.BoardWaitRequest
	open := withBoardWriteStore
	if command != "waits" {
		fs.StringVar(&op, "op", "", "stable caller operation ID for idempotent retries")
	}
	usage := "gitmoot board " + command + " --project owner/repo --attempt id --epoch n"
	notes := "List your waits and delivery outcomes. The release owner sees all waits."
	switch command {
	case "wait":
		usage += " --condition kind:outcome:subject --scope id --next-action action --unblocker role (--ttl duration | --expires timestamp)"
		notes = "Wait for all exact conditions on this revision. Selective mode only. Other work continues."
		fs.Var(&conditions, "condition", "required verified outcome, e.g. check:check_passed:build:api (repeatable)")
		fs.Var(&scope, "scope", "work scopes (repeatable)")
		fs.StringVar(&req.NextAction, "next-action", "", "action to take when all conditions clear")
		fs.StringVar(&req.Unblocker, "unblocker", "", "role expected to clear the dependency")
		fs.StringVar(&req.Escalation, "escalation", "", "role to notify on expiry (default: release owner)")
		fs.StringVar(&expires, "expires", "", "deadline (RFC3339)")
		fs.DurationVar(&ttl, "ttl", 0, "duration until expiry")
	case "cancel":
		usage += " --wait-id n"
		notes = "Cancel an unclaimed wait you own or manage as release owner."
		fs.Int64Var(&id, "wait-id", 0, "wait number from board waits")
	case "waits":
		open = withBoardReadOnlyStore
	}
	if code, ok := parseBoardFlags(fs, usage+" [flags]", notes, args, stdout, stderr); !ok {
		return code
	}
	fail := func(err error) int { return reportBoardError(stdout, stderr, *jsonOutput, err) }
	if ref.Epoch <= 0 || command == "cancel" && id <= 0 {
		return fail(fmt.Errorf("%w: epoch and wait ID must be positive", db.ErrBoardInvalid))
	}
	if command != "waits" {
		var err error
		op, err = resolveBoardOpID(op)
		if err != nil {
			return fail(err)
		}
	}
	if command == "wait" {
		var err error
		req.Ref, req.OperationID, req.Scope = ref, op, scope.values
		req.ExpiresAt, req.TTL, err = parseBoardDeadline(expires, ttl, boardFlagWasSet(fs, "ttl"), true)
		if err != nil {
			return fail(err)
		}
		for _, raw := range conditions.values {
			kind, rest, _ := strings.Cut(raw, ":")
			outcome, subject, _ := strings.Cut(rest, ":")
			req.Conditions = append(req.Conditions, db.BoardCondition{SourceKind: kind, Outcome: outcome, Subject: subject})
		}
	}
	var waits []db.BoardWait
	ctx := context.Background()
	err := open(*home, func(s *db.Store) error {
		p, err := s.AuthenticateLocalBoard(ctx, ref.Project)
		if err != nil {
			return err
		}
		var w db.BoardWait
		switch command {
		case "waits":
			waits, err = s.BoardWaits(ctx, p, ref, boardNow())
			return err
		case "wait":
			w, err = s.WaitBoard(ctx, p, req, boardNow())
		case "cancel":
			w, err = s.CancelBoardWait(ctx, p, db.BoardWaitCancel{OperationID: op, Ref: ref, WaitID: id}, boardNow())
		}
		waits = []db.BoardWait{w}
		return err
	})
	if err != nil {
		return fail(err)
	}
	if *jsonOutput {
		var out any = waits
		if command != "waits" {
			out = waits[0]
		}
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	for _, w := range waits {
		fmt.Fprintf(stdout, "wait %d %s %s revision=%s event=%s scope=%s next=%s unblocker=%s deadline=%s escalation=%s delivery=%s %s %s\n", w.WaitID, w.Role, w.State, w.Revision, w.EventID, strings.Join(w.Scope, ","), w.NextAction, w.Unblocker, w.Deadline.Format(time.RFC3339Nano), w.Escalation, w.Delivery, w.Detail, w.DeliveryDetail)
		for _, c := range w.Conditions {
			fmt.Fprintf(stdout, "  %s\n", c)
		}
	}
	return 0
}
