package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func directiveTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	configBody := `[org.roles."owner"]
scope=["*"]
pane="owner-pane"
[org.roles."worker"]
parent="owner"
scope=["*"]
pane="worker-pane"
[org.roles."peer"]
parent="owner"
scope=["*"]
pane="peer-pane"
[org.roles."helper"]
parent="worker"
scope=["*"]
pane="helper-pane"
`
	if err := os.WriteFile(paths.ConfigFile, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestOrgDirectiveSendBodySourcesAndDirectionPolicy(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	tests := []struct {
		name string
		args func(string) []string
		body string
	}{
		{"text", func(home string) []string {
			return []string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/text", "use `a=b` [now]"}
		}, "use `a=b` [now]"},
		{"file", func(home string) []string {
			path := filepath.Join(home, "directive.txt")
			if err := os.WriteFile(path, []byte("line one\n`$HOME` ] line two"), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/file", "-F", path}
		}, "line one\n`$HOME` ] line two"},
		{"stdin", func(home string) []string {
			return []string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/stdin", "--stdin"}
		}, "$(printf unsafe)\nnext"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := directiveTestHome(t)
			oldStdin := orgDirectiveStdin
			orgDirectiveStdin = strings.NewReader(test.body)
			t.Cleanup(func() { orgDirectiveStdin = oldStdin })
			var stdout, stderr bytes.Buffer
			if code := runMessage(test.args(home), &stdout, &stderr); code != 0 {
				t.Fatalf("send code=%d out=%q err=%q", code, stdout.String(), stderr.String())
			}
			store, err := dbtest.Open(t, config.PathsForHome(home).Database)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			notes, err := store.ListWorkflowNotes(context.Background(), "release/"+test.name, 0)
			if err != nil || len(notes) != 1 {
				t.Fatalf("notes=%+v err=%v", notes, err)
			}
			_, to, _, body, ok := workflow.ParseOrgDirectiveNote(notes[0].Body)
			if !ok || to != "worker" || body != test.body {
				t.Fatalf("directive parse=(to=%q body=%q ok=%v), want body %q", to, body, ok, test.body)
			}
		})
	}

	// MUTANT: allowing a non-ancestor sender would make this peer send succeed.
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "peer")
	var stdout, stderr bytes.Buffer
	code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/peer", "must fail"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "peer and upward directives are refused") {
		t.Fatalf("peer send code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestOrgDirectiveSendRefusesUpward(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "worker")
	var stdout, stderr bytes.Buffer
	code := runMessage([]string{"directive", "send", "--home", home, "--to", "owner", "--campaign", "release/upward", "must fail"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "peer and upward directives are refused") {
		t.Fatalf("upward send code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestOrgDirectiveAckAuthorizationAndUnackedQuery(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/ack", "inspect the result"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d err=%q", code, stderr.String())
	}
	fields := strings.Fields(stdout.String())
	directiveID, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	// MUTANT: trusting --by without checking the addressed target would accept peer.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(directiveID), "--home", home, "--role", "peer"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "cannot acknowledge") {
		t.Fatalf("unauthorized ack code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	unacked, err := store.ListUnacknowledgedOrgDirectives(context.Background(), "worker")
	if err != nil || len(unacked) != 1 || unacked[0].ID != directiveID {
		t.Fatalf("unacked=%+v err=%v", unacked, err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(directiveID), "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("ack code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	unacked, err = store.ListUnacknowledgedOrgDirectives(context.Background(), "worker")
	if err != nil || len(unacked) != 0 {
		t.Fatalf("unacked after ack=%+v err=%v", unacked, err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/ancestor-ack", "inspect another result"}, &stdout, &stderr); code != 0 {
		t.Fatalf("second send code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	ancestorDirectiveID := strings.Fields(stdout.String())[2]
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", ancestorDirectiveID, "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("ancestor ack code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestOrgDirectiveReceiptsAreIdempotentAndRetireStaleWakes(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	send := func(workflowID string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker",
			"--campaign", workflowID, "deliver the result"}, &stdout, &stderr); code != 0 {
			t.Fatalf("send code=%d out=%q err=%q", code, stdout.String(), stderr.String())
		}
		return strings.Fields(stdout.String())[2]
	}
	receipt := func(kind, id string) {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := runMessage([]string{"directive", kind, id, "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
			t.Fatalf("%s %s code=%d out=%q err=%q", kind, id, code, stdout.String(), stderr.String())
		}
	}

	ackedThenDone := send("release/idempotent-receipts")
	receipt("ack", ackedThenDone)
	receipt("ack", ackedThenDone)
	receipt("done", ackedThenDone)
	receipt("done", ackedThenDone)
	receipt("ack", ackedThenDone)

	doneBeforeAck := send("release/terminal-before-receipt")
	receipt("done", doneBeforeAck)
	receipt("ack", doneBeforeAck)

	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var notes []db.WorkflowNote
	for _, workflowID := range []string{"release/idempotent-receipts", "release/terminal-before-receipt"} {
		found, err := store.ListWorkflowNotes(context.Background(), workflowID, 0)
		if err != nil {
			t.Fatal(err)
		}
		notes = append(notes, found...)
	}
	counts := map[string]int{}
	for _, note := range notes {
		if id, _, ok := workflow.ParseOrgDirectiveAckNote(note.Body); ok {
			counts[fmt.Sprintf("ack:%d", id)]++
		}
		if id, _, ok := workflow.ParseOrgDirectiveDoneNote(note.Body); ok {
			counts[fmt.Sprintf("done:%d", id)]++
		}
	}
	if got := counts["ack:"+ackedThenDone]; got != 1 {
		t.Fatalf("ack rows for %s = %d, want 1 after replay", ackedThenDone, got)
	}
	if got := counts["done:"+ackedThenDone]; got != 1 {
		t.Fatalf("done rows for %s = %d, want 1 after replay", ackedThenDone, got)
	}
	if got := counts["ack:"+doneBeforeAck]; got != 0 {
		t.Fatalf("ack rows for terminal directive %s = %d, want 0", doneBeforeAck, got)
	}
	if got := counts["done:"+doneBeforeAck]; got != 1 {
		t.Fatalf("done rows for %s = %d, want 1", doneBeforeAck, got)
	}

	wakes, err := store.ListWakeOutbox(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	directiveWakes, receiptWakes := 0, 0
	for _, wake := range wakes {
		if wake.TargetRole == "worker" {
			directiveWakes++
			if wake.State != db.WakeOutboxStateSuperseded {
				t.Fatalf("directive wake %d state = %q, want superseded", wake.ID, wake.State)
			}
		} else {
			receiptWakes++
			if wake.TargetRole != "owner" || wake.State != db.WakeOutboxStatePending {
				t.Fatalf("receipt wake = %+v, want one queued issuer notification", wake)
			}
		}
	}
	if directiveWakes != 2 || receiptWakes != 3 {
		t.Fatalf("wake rows = %+v, want two retired directives and three distinct receipts, without replay", wakes)
	}
}

func TestOrgDirectiveReceiptRequiresActingRole(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/actorless", "inspect the result"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	directiveID := strings.Fields(stdout.String())[2]
	t.Setenv("GITMOOT_ORG_ROLE", "")

	for _, kind := range []string{"ack", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			code := runMessage([]string{"directive", kind, directiveID, "--home", home}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("actorless %s code=%d out=%q err=%q", kind, code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestOrgDirectiveCancelIsRestrictedToSender(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/cancel", "stop if obsolete"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d err=%q", code, stderr.String())
	}
	id := strings.Fields(stdout.String())[2]
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "cancel", id, "--home", home, "--role", "worker"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "cannot cancel") {
		t.Fatalf("target cancel code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "cancel", id, "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("sender cancel code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestDirectiveWakeOutboxDeliversWithoutRule(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/inert", "act"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	notes, err := store.ListWorkflowNotes(context.Background(), "release/inert", 0)
	if err != nil || len(notes) != 1 {
		t.Fatalf("stored directives=%+v err=%v", notes, err)
	}
	directive := notes[0]
	wake := &fakeEventWake{labelToPane: map[string]string{"worker-pane": "w1:p1"}}
	deliverySink := synchronousEventRuleTestSink{sink: &eventRuleSink{store: store, home: home, wake: wake}}
	pending, err := store.ListWakeOutbox(context.Background(), db.WakeOutboxStatePending)
	if err != nil || len(pending) != 1 ||
		pending[0].SourceKind != db.WakeOutboxSourceWorkflowNote ||
		pending[0].SourceID != fmt.Sprint(directive.ID) ||
		pending[0].TargetRole != "worker" ||
		pending[0].CoalesceKey != db.WakeOutboxDirectiveCoalescePrefix+"worker" {
		t.Fatalf("stored directive=%+v pending=%+v err=%v", directive, pending, err)
	}
	createdAt, _ := time.Parse(time.RFC3339Nano, pending[0].CreatedAt)

	if err := drainReplyWakeAfterAllRowsAreDueResult(t, store, deliverySink); err != nil {
		t.Fatalf("directive %d direct drain: %v", directive.ID, err)
	}
	health, err := wakeOutboxObligationHealth(
		context.Background(),
		store,
		createdAt.Add(-time.Minute),
		createdAt.Add(replyWakeCoalescingWindow+time.Second),
		replyWakeCoalescingWindow,
		replyWakeTestDeliveryResolver(deliverySink),
	)
	if err != nil || health.pending != 0 || health.inert != 0 {
		t.Fatalf("directive delivery health: %s err=%v", health, err)
	}
	delivered, err := store.ListWakeOutbox(context.Background(), db.WakeOutboxStateDelivered)
	if err != nil || len(delivered) != 1 || wake.promptCalls != 1 ||
		wake.pane != "w1:p1" || !strings.Contains(wake.prompt, fmt.Sprintf("directive %d", directive.ID)) {
		t.Fatalf("delivered=%+v prompts=%q pane=%q err=%v", delivered, wake.prompts, wake.pane, err)
	}
}

func TestOrgEventRuleAddAcceptsDirective(t *testing.T) {
	home := directiveTestHome(t)
	var stdout, stderr bytes.Buffer
	if code := runOrg([]string{"events", "rule", "add", "--home", home, "--on", "directive", "--wake", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("rule add code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestDirectiveWakeOutboxUsesSeparateCoalesceNamespace(t *testing.T) {
	store, deliverySink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{{name: "owner", pane: "w1:p1"}})
	ctx := context.Background()
	if err := store.AddEventRule(ctx, db.EventRule{ID: "directive-owner", OnKind: "directive", WakeRole: "owner", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		if _, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
			WorkflowID: "release/coalesce", Author: "worker",
			Body:            fmt.Sprintf("@owner reply %d", index),
			AddressedTarget: "owner",
		}); err != nil {
			t.Fatal(err)
		}
	}
	directive, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: "release/coalesce", Author: "worker", Body: workflow.FormatOrgDirectiveNote("worker", "owner", "release/coalesce", "act"),
		AddressedTarget: "owner", AddressedWakeKind: db.WakeOutboxKindDirective,
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
	if err != nil || len(pending) != 3 {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	keys := map[string]int{}
	for _, row := range pending {
		keys[row.CoalesceKey]++
	}
	if keys["reply:owner"] != 2 || keys["directive:owner"] != 1 {
		t.Fatalf("coalesce namespaces=%v", keys)
	}

	latest, _ := time.Parse(time.RFC3339Nano, pending[len(pending)-1].CreatedAt)
	if _, err := drainReplyWakeOutboxWithHealth(ctx, store, latest.Add(replyWakeCoalescingWindow+time.Second), replyWakeCoalescingWindow, replyWakeTestDeliveryResolver(deliverySink)); err != nil {
		t.Fatalf("coalesced drain: %v", err)
	}
	delivered, err := store.ListWakeOutbox(ctx, db.WakeOutboxStateDelivered)
	if err != nil || len(delivered) != 2 {
		t.Fatalf("delivered independent obligations=%+v err=%v", delivered, err)
	}
	directiveDelivered := false
	for _, row := range delivered {
		if row.SourceKind == db.WakeOutboxSourceWorkflowNote && row.SourceID == fmt.Sprint(directive.ID) {
			directiveDelivered = true
		}
	}
	if wake.promptCalls != 2 || !directiveDelivered {
		t.Fatalf("directive was coalesced into ordinary mail: calls=%d rows=%+v", wake.promptCalls, delivered)
	}
}

// TestDeliveredDirectiveRecordsReceiptWithoutASeatTurn is #1980's
// reproduction. An acknowledgement is a state transition the transport can
// observe: it is the pane accepting the prompt. Asking the seat to run
// `gitmoot message directive ack` spent a whole turn boundary on bookkeeping, and
// the turn boundary is the scarce resource. Measured on this fleet: 3,306 ack
// markers all-time, 125 in one day, and 124 of those 125 were recorded by the
// addressed seat itself with a median 96 seconds from directive to receipt.
func TestDeliveredDirectiveRecordsReceiptWithoutASeatTurn(t *testing.T) {
	store, deliverySink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{
		{name: "owner", pane: "w1:p1"},
		{name: "worker", pane: "w1:p2"},
	})
	ctx := context.Background()
	if err := store.AddEventRule(ctx, db.EventRule{
		ID: "directive-worker", OnKind: db.WakeOutboxKindDirective, WakeRole: "worker", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	directive, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: "release/receipt", Author: "owner",
		Body:              workflow.FormatOrgDirectiveNote("owner", "worker", "release/receipt", "carry this"),
		AddressedTarget:   "worker",
		AddressedWakeKind: db.WakeOutboxKindDirective,
	})
	if err != nil {
		t.Fatal(err)
	}
	drainReplyWakeAfterAllRowsAreDue(t, store, deliverySink)

	if wake.promptCalls != 1 {
		t.Fatalf("directive wake calls = %d, want one; prompts=%q", wake.promptCalls, wake.prompts)
	}
	// The preview is never the source of the verification command.
	if wake.pendingIDs[0] != directive.ID || strings.Contains(wake.prompt, "directive ack") {
		t.Fatalf("verification IDs=%v preview=%q", wake.pendingIDs, wake.prompt)
	}
	receipts, err := store.ListWorkflowNotes(ctx, "release/receipt", 100)
	if err != nil {
		t.Fatal(err)
	}
	want := workflow.FormatOrgDirectiveDeliveredNote(directive.ID, "worker")
	found := 0
	for _, note := range receipts {
		if note.Body == want {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("delivered receipt notes = %d, want exactly one %q in %+v", found, want, receipts)
	}
	// The obligation that remains is COMPLETION, so the receipt question must be
	// closed for every reader that asks it.
	outstanding, err := store.ListUnacknowledgedOrgDirectives(ctx, "worker")
	if err != nil || len(outstanding) != 0 {
		t.Fatalf("unacknowledged directives = %+v, err=%v, want none after proven delivery", outstanding, err)
	}
	open, err := store.ListOpenOrgDirectiveObligations(ctx, 50)
	if err != nil || len(open) != 1 || open[0].AckedAt == "" {
		t.Fatalf("open obligations = %+v, err=%v, want directive %d with a receipt time", open, err, directive.ID)
	}
}

// TestUndeliveredDirectiveRecordsNoReceipt is the control that keeps the
// receipt honest: the marker means the TRANSPORT observed the pane accept the
// prompt. A stalled wake proves nothing, so the acknowledgment ladder keeps
// running and now means exactly "delivery is not proven".
func TestUndeliveredDirectiveRecordsNoReceipt(t *testing.T) {
	store, deliverySink, wake, _ := replyWakeTestHarness(t, []replyWakeTestRole{
		{name: "owner", pane: "w1:p1"},
		{name: "worker", pane: "w1:p2"},
	})
	wake.stalled = true
	ctx := context.Background()
	if err := store.AddEventRule(ctx, db.EventRule{
		ID: "directive-worker", OnKind: db.WakeOutboxKindDirective, WakeRole: "worker", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	directive, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: "release/unproven", Author: "owner",
		Body:              workflow.FormatOrgDirectiveNote("owner", "worker", "release/unproven", "carry this"),
		AddressedTarget:   "worker",
		AddressedWakeKind: db.WakeOutboxKindDirective,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A stalled wake is retryable now (#1982), so the drain reports the row as
	// an outstanding obligation rather than succeeding.
	if err := drainReplyWakeAfterAllRowsAreDueResult(t, store, deliverySink); err == nil {
		t.Fatal("stalled directive drain reported healthy; the obligation is outstanding")
	}

	notes, err := store.ListWorkflowNotes(ctx, "release/unproven", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range notes {
		if strings.HasPrefix(note.Body, workflow.OrgDirectiveDeliveredPrefix) {
			t.Fatalf("stalled wake recorded a delivery receipt: %q", note.Body)
		}
	}
	outstanding, err := store.ListUnacknowledgedOrgDirectives(ctx, "worker")
	if err != nil || len(outstanding) != 1 || outstanding[0].ID != directive.ID {
		t.Fatalf("unacknowledged directives = %+v, err=%v, want directive %d still outstanding", outstanding, err, directive.ID)
	}
}

func TestDirectiveWakeDrainDoesNotCoalesceDifferentObligations(t *testing.T) {
	store, deliverySink, wake, _ := replyWakeTestHarness(
		t,
		[]replyWakeTestRole{
			{name: "owner", pane: "w1:p1"},
			{name: "worker", pane: "w1:p2"},
		},
	)
	ctx := context.Background()
	if err := store.AddEventRule(ctx, db.EventRule{
		ID: "directive-worker", OnKind: db.WakeOutboxKindDirective,
		WakeRole: "worker", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	completion, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID:        "release/mixed-completion",
		Author:            "owner",
		Body:              workflow.FormatOrgDirectiveNote("owner", "worker", "release/mixed-completion", "finish"),
		AddressedTarget:   "worker",
		AddressedWakeKind: db.WakeOutboxKindDirective,
	})
	if err != nil {
		t.Fatal(err)
	}
	if inserted, err := store.InsertOrgDirectiveReceipt(ctx, db.WorkflowNote{
		WorkflowID: completion.WorkflowID,
		Author:     "worker",
		Body:       workflow.FormatOrgDirectiveAckNote(completion.ID, "worker"),
	}, completion.ID, "ack"); err != nil || !inserted {
		t.Fatalf("ack completion directive inserted=%v err=%v", inserted, err)
	}
	nag := events.NewEvent(
		events.EventOrgDirective,
		strconv.FormatInt(completion.ID, 10),
		db.WakeOutboxSourceWorkflowNote+":"+strconv.FormatInt(completion.ID, 10),
		"gitmoot/gitmoot",
		"overdue",
		fmt.Sprintf("directive %d to worker awaits completion", completion.ID),
		time.Now().UTC(),
		workflow.RedactCommentText,
	)
	nag.Cause = directiveCompletionOverdueCause
	nag.WakeTargetRole = "worker"
	deliverySink.sink.Emit(ctx, nag)

	pending, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID:        "release/mixed-ack",
		Author:            "owner",
		Body:              workflow.FormatOrgDirectiveNote("owner", "worker", "release/mixed-ack", "start"),
		AddressedTarget:   "worker",
		AddressedWakeKind: db.WakeOutboxKindDirective,
	})
	if err != nil {
		t.Fatal(err)
	}
	drainReplyWakeAfterAllRowsAreDue(t, store, deliverySink)

	byPane := map[string]int{}
	for _, pane := range wake.panes {
		byPane[pane]++
	}
	if wake.promptCalls != 3 || byPane["w1:p2"] != 2 || byPane["w1:p1"] != 1 {
		t.Fatalf("distinct obligations or issuer receipt were coalesced away: panes=%v", wake.panes)
	}
	hints := make(map[int64]string)
	for i, id := range wake.pendingIDs {
		hints[id] = wake.panes[i]
	}
	if hints[pending.ID] != "w1:p2" || hints[completion.ID] != "w1:p2" || hints[0] != "w1:p1" {
		t.Fatalf("worker must verify both open assignments, issuer receipt neither: hints=%v", hints)
	}
	delivered, err := store.ListWakeOutbox(ctx, db.WakeOutboxStateDelivered)
	if err != nil || len(delivered) != 3 {
		t.Fatalf("delivered directive rows=%+v err=%v", delivered, err)
	}
}

// #1352 SITE 1 of 2: the `done` VERB and its authorization. Completion previously
// had no CLI surface at all — the persistence layer (FormatOrgDirectiveDoneNote,
// the sweep's NOT EXISTS on [org:directive-done) was already built and simply
// unexposed, so completing a directive meant hand-writing a raw marker note.
//
// `done` carries ACK's discipline, not cancel's: the role that owes the work, or
// an ancestor overseeing it, declares it finished. The sender may cancel but may
// not mark another role's obligation complete on its behalf.
func TestOrgDirectiveDoneVerbAuthorizationAndCompletion(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/done", "finish the thing"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d err=%q", code, stderr.String())
	}
	directiveID := strings.Fields(stdout.String())[2]

	// A peer with no relationship to the target cannot complete it.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "done", directiveID, "--home", home, "--role", "peer"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "cannot record done") {
		t.Fatalf("unauthorized done code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// The target may. The confirmation must read "completed", not "doneed".
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "done", directiveID, "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("done code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "completed directive") || strings.Contains(got, "doneed") {
		t.Fatalf("confirmation wording = %q, want \"completed directive\"", got)
	}

	// COMPLETION SEMANTICS, not just the exit code. Rewriting the done branch to
	// write FormatOrgDirectiveAckNote left the earlier version of this test green:
	// the CLI would report "completed" while persisting only RECEIPT, leaving the
	// obligation open. Assert the persisted marker is a done marker naming this
	// directive, and that no ack marker was written in its place.
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id64, err := strconv.ParseInt(directiveID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := store.ListWorkflowNotes(context.Background(), "release/done", 100)
	if err != nil {
		t.Fatalf("ListWorkflowNotes returned error: %v", err)
	}
	doneMarkers, ackMarkers := 0, 0
	for _, note := range notes {
		if parsed, by, ok := workflow.ParseOrgDirectiveDoneNote(note.Body); ok && parsed == id64 {
			if by != "worker" {
				t.Fatalf("done marker recorded by %q, want worker", by)
			}
			doneMarkers++
		}
		if parsed, _, ok := workflow.ParseOrgDirectiveAckNote(note.Body); ok && parsed == id64 {
			ackMarkers++
		}
	}
	if doneMarkers != 1 || ackMarkers != 0 {
		t.Fatalf("persisted markers: done=%d ack=%d — `done` must record COMPLETION, not receipt", doneMarkers, ackMarkers)
	}

	// A role BELOW the target may complete — someone who plausibly did the work.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/done-subtree", "and this one"}, &stdout, &stderr); code != 0 {
		t.Fatalf("second send code=%d err=%q", code, stderr.String())
	}
	secondID := strings.Fields(stdout.String())[2]
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "done", secondID, "--home", home, "--role", "helper"}, &stdout, &stderr); code != 0 {
		t.Fatalf("subtree done code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

// #1352, the finding that survived round 1 and is the reason the predicate
// changed: SENDER COMPLETION MUST BE REFUSED.
//
// MUTANT = the previous behaviour (ancestor-permission). In a tree, `send`
// requires the sender to be an ancestor of the target, so permitting ancestors
// IS permitting the sender under another name — a role could issue a directive
// and then certify its own work as done. That is the self-approved merge.
//
// Ancestors keep `cancel`, which asserts something different: not that the work
// happened, but that it is no longer needed.
func TestOrgDirectiveDoneRefusesSenderAndAncestors(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/no-self-complete", "do the work"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d err=%q", code, stderr.String())
	}
	directiveID := strings.Fields(stdout.String())[2]

	// The SENDER — necessarily an ancestor — must not be able to complete it.
	stdout.Reset()
	stderr.Reset()
	code := runMessage([]string{"directive", "done", directiveID, "--home", home, "--role", "owner"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("the SENDER completed its own directive: self-certification is exactly what this predicate forbids (out=%q)", stdout.String())
	}
	if !strings.Contains(stderr.String(), "cannot record done") || !strings.Contains(stderr.String(), "an ancestor may cancel instead") {
		t.Fatalf("refusal must name the alternative verb; err=%q", stderr.String())
	}

	// And no completion marker may have been persisted by the refused attempt.
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id64, err := strconv.ParseInt(directiveID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := store.ListWorkflowNotes(context.Background(), "release/no-self-complete", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range notes {
		if parsed, _, ok := workflow.ParseOrgDirectiveDoneNote(note.Body); ok && parsed == id64 {
			t.Fatalf("a refused sender completion still persisted a done marker: %q", note.Body)
		}
	}

	// The ancestor's real recourse still works: it may CANCEL.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "cancel", directiveID, "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("ancestor cancel code=%d err=%q; excluding ancestors from done must not strand them", code, stderr.String())
	}
}

// #1352 SITE 2 of 2: the lister gap the verb EXPOSES. `done` terminates the
// obligation even with NO prior ack, so a completed-but-never-acked directive
// must stop reading as outstanding. Before the verb shipped this was unreachable
// in practice, which is why it survived.
//
// Deliberately a SEPARATE guard from the verb test: mutating the CLI verb must
// not fail this one, and mutating the lister must not fail that one — otherwise
// the two are one aggregate wearing two names.
func TestOrgDirectiveDoneClearsUnackedListWithoutAck(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/done-noack", "do it"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d err=%q", code, stderr.String())
	}
	directiveID, err := strconv.ParseInt(strings.Fields(stdout.String())[2], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// PRECONDITION. Without this the guard is vacuous: `AND 0` on the lister makes
	// it semantically dead, every ID is absent, and an absence-only assertion stays
	// green. Prove the directive IS listed before completion, so the test measures
	// a TRANSITION rather than a permanent emptiness.
	before, err := store.ListUnacknowledgedOrgDirectives(context.Background(), "worker")
	if err != nil {
		t.Fatalf("ListUnacknowledgedOrgDirectives (before) returned error: %v", err)
	}
	listedBefore := false
	for _, note := range before {
		if note.ID == directiveID {
			listedBefore = true
		}
	}
	if !listedBefore {
		t.Fatalf("precondition failed: directive %d is not outstanding before completion; the lister is dead, not filtering (before=%+v)", directiveID, before)
	}

	// Write the completion marker directly: this guard is about the LISTER, so it
	// must not depend on the CLI verb's behaviour.
	if _, err := store.InsertWorkflowNote(context.Background(), db.WorkflowNote{
		WorkflowID: "release/done-noack",
		Author:     "worker",
		Body:       workflow.FormatOrgDirectiveDoneNote(directiveID, "worker"),
	}); err != nil {
		t.Fatalf("insert done marker: %v", err)
	}

	unacked, err := store.ListUnacknowledgedOrgDirectives(context.Background(), "worker")
	if err != nil {
		t.Fatalf("ListUnacknowledgedOrgDirectives returned error: %v", err)
	}
	for _, note := range unacked {
		if note.ID == directiveID {
			t.Fatalf("a completed directive still reads as outstanding with no ack recorded: %+v", note)
		}
	}
}

// #1352 SITE 3 of 3 (g7-review finding 2): the atomic nudge claim is a third
// obligation-state site. ListOpenOrgDirectiveObligations can return an open row,
// a terminator can commit in the gap, and MarkOrgDirectiveNudged would still
// claim it — after which the evaluator emits a nudge for an obligation that has
// already ended, so `done` did not reliably end TTL nudges as documented.
//
// This reproduces the exact race the reviewer probed: list -> insert terminator
// -> claim. The claim must refuse.
func TestOrgDirectiveNudgeClaimRefusesTerminatedObligation(t *testing.T) {
	ctx := context.Background()
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/race", "race me"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d err=%q", code, stderr.String())
	}
	directiveID, err := strconv.ParseInt(strings.Fields(stdout.String())[2], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// LIST: the evaluator observes the obligation as open.
	open0, err := store.ListOpenOrgDirectiveObligations(ctx, 200)
	if err != nil {
		t.Fatalf("ListOpenOrgDirectiveObligations returned error: %v", err)
	}
	var item db.OrgDirectiveObligation
	found := false
	for _, o := range open0 {
		if o.ID == directiveID {
			item, found = o, true
		}
	}
	if !found {
		t.Fatalf("precondition failed: directive %d not returned as open", directiveID)
	}

	// The terminator commits in the gap between list and claim.
	if _, err := store.InsertWorkflowNote(ctx, db.WorkflowNote{
		WorkflowID: "release/race",
		Author:     "worker",
		Body:       workflow.FormatOrgDirectiveDoneNote(directiveID, "worker"),
	}); err != nil {
		t.Fatalf("insert done marker: %v", err)
	}

	// CLAIM: must refuse, or a nudge fires for a completed obligation.
	_, claimed, err := store.MarkOrgDirectiveNudged(ctx, item.ID, item.NudgeCount, item.LastNudgedAt, time.Now().UTC())
	if err != nil {
		t.Fatalf("MarkOrgDirectiveNudged returned error: %v", err)
	}
	if claimed {
		t.Fatal("nudge claim succeeded on a COMPLETED directive; `done` does not end TTL nudges")
	}

	// And the claim must still work for an obligation that is genuinely open.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/race2", "still open"}, &stdout, &stderr); code != 0 {
		t.Fatalf("second send code=%d err=%q", code, stderr.String())
	}
	openID, err := strconv.ParseInt(strings.Fields(stdout.String())[2], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	open1, err := store.ListOpenOrgDirectiveObligations(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range open1 {
		if o.ID != openID {
			continue
		}
		_, ok, err := store.MarkOrgDirectiveNudged(ctx, o.ID, o.NudgeCount, o.LastNudgedAt, time.Now().UTC())
		if err != nil {
			t.Fatalf("MarkOrgDirectiveNudged (open) returned error: %v", err)
		}
		if !ok {
			t.Fatal("terminator check refused a genuinely OPEN obligation; nudging is now dead")
		}
	}
}

func TestOrgDirectiveReceiptReportsStandingTerminalReceipt(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/receipt-conflict", "do work"}, &stdout, &stderr); code != 0 {
		t.Fatalf("send code=%d err=%q", code, stderr.String())
	}
	directiveID := strings.Fields(stdout.String())[2]

	// Cancel first as owner.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "cancel", directiveID, "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("cancel code=%d err=%q", code, stderr.String())
	}

	// Worker attempts done: blocked by earlier cancel receipt, must NOT print completion.
	stdout.Reset()
	stderr.Reset()
	code := runMessage([]string{"directive", "done", directiveID, "--home", home, "--role", "worker"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("done after cancel exit=0, want non-zero; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "completed directive") {
		t.Fatalf("done after cancel printed completion: stdout=%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "cancel receipt") || !strings.Contains(stderr.String(), "no done receipt recorded") {
		t.Fatalf("done after cancel stderr=%q, want standing cancel receipt message", stderr.String())
	}

	// Repeating the same receipt (cancel again) stays exit 0.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "cancel", directiveID, "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repeat cancel exit=%d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "already has a cancel receipt") {
		t.Fatalf("repeat cancel stdout=%q, want already-has-cancel notice", stdout.String())
	}

	// Control: normal done succeeds and prints completion; repeating done stays exit 0.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/receipt-ok", "do work 2"}, &stdout, &stderr); code != 0 {
		t.Fatalf("second send code=%d err=%q", code, stderr.String())
	}
	secondID := strings.Fields(stdout.String())[2]
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", secondID, "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("ack exit=%d err=%q", code, stderr.String())
	}
	stdout.Reset()
	if code := runMessage([]string{"directive", "done", secondID, "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("normal done exit=%d err=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "completed directive") {
		t.Fatalf("normal done stdout=%q, want completed directive", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "done", secondID, "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repeat done exit=%d, want 0; stderr=%q", code, stderr.String())
	}
	if code := runMessage([]string{"directive", "ack", secondID, "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repeat ack after done exit=%d, want 0; stderr=%q", code, stderr.String())
	}
}

func TestOrgDirectiveSendDoneTTLFlag(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")

	sendAndID := func(extra ...string) int64 {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args := append([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", "release/done-ttl"}, extra...)
		args = append(args, "task body")
		if code := runMessage(args, &stdout, &stderr); code != 0 {
			t.Fatalf("send(%v) code=%d stderr=%q", extra, code, stderr.String())
		}
		id, err := strconv.ParseInt(strings.Fields(stdout.String())[2], 10, 64)
		if err != nil {
			t.Fatalf("parse directive id from %q: %v", stdout.String(), err)
		}
		return id
	}

	zeroID := sendAndID("--done-ttl", "0s")
	twoHourID := sendAndID("--done-ttl", "2h")
	defaultID := sendAndID()

	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()
	open, err := store.ListOpenOrgDirectiveObligations(context.Background(), 50)
	if err != nil {
		t.Fatalf("ListOpenOrgDirectiveObligations: %v", err)
	}
	ttlByID := map[int64]int64{}
	for _, item := range open {
		ttlByID[item.ID] = item.DoneTTLOverrideSeconds
	}
	if got, ok := ttlByID[zeroID]; !ok || got != 0 {
		t.Fatalf("directive %d (--done-ttl 0s) DoneTTLSeconds = (%d, %v), want (0, true)", zeroID, got, ok)
	}
	if got, ok := ttlByID[twoHourID]; !ok || got != 7200 {
		t.Fatalf("directive %d (--done-ttl 2h) DoneTTLSeconds = (%d, %v), want (7200, true)", twoHourID, got, ok)
	}
	if got, ok := ttlByID[defaultID]; !ok || got != -1 {
		t.Fatalf("directive %d (default) DoneTTLSeconds = (%d, %v), want (-1, true)", defaultID, got, ok)
	}

	// Invalid values are refused with exit 2.
	for _, bad := range []string{"-5m", "500ms", "notaduration"} {
		var stdout, stderr bytes.Buffer
		if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--done-ttl", bad, "body"}, &stdout, &stderr); code != 2 {
			t.Fatalf("send --done-ttl %q exit=%d, want 2; stderr=%q", bad, code, stderr.String())
		}
	}
}

func TestOrgDirectiveAncestorAckDoesNotBlockDeliveryOrRecipientAcceptance(t *testing.T) {
	home := directiveTestHome(t)
	t.Setenv("GITMOOT_ORG_ROLE", "owner")

	send := func(wf string) int64 {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runMessage([]string{"directive", "send", "--home", home, "--to", "worker", "--campaign", wf, "execute work"}, &stdout, &stderr); code != 0 {
			t.Fatalf("send(%s) code=%d stderr=%q", wf, code, stderr.String())
		}
		id, err := strconv.ParseInt(strings.Fields(stdout.String())[2], 10, 64)
		if err != nil {
			t.Fatalf("parse directive id from %q: %v", stdout.String(), err)
		}
		return id
	}

	// 1. Ancestor ack records supervisor receipt only, leaves wake pending,
	// and allows the recipient to accept afterwards.
	d1 := send("release/ancestor-then-accept")
	var stdout, stderr bytes.Buffer
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(d1), "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("ancestor ack code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "supervisor receipt only") || strings.Contains(stdout.String(), "accepted directive") {
		t.Fatalf("ancestor ack stdout=%q, want supervisor receipt wording without acceptance", stdout.String())
	}

	store, err := dbtest.Open(t, config.PathsForHome(home).Database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()

	wakes, err := store.ListWakeOutbox(ctx, db.WakeOutboxStatePending)
	if err != nil || !slices.ContainsFunc(wakes, func(w db.WakeOutboxEntry) bool { return w.TargetRole == "worker" && w.SourceID == fmt.Sprint(d1) }) {
		t.Fatalf("worker wakes after ancestor ack = %+v, err=%v; want 1 pending wake", wakes, err)
	}
	open, err := store.ListOpenOrgDirectiveObligations(ctx, 10)
	if err != nil || len(open) != 1 || open[0].AckedAt == "" {
		t.Fatalf("open obligations after ancestor ack = %+v, err=%v; want AckedAt set", open, err)
	}

	// An explicit recipient receipt still does not accept ownership.
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(d1), "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("recipient ack code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "receipt only") {
		t.Fatalf("recipient ack stdout=%q, want receipt only", stdout.String())
	}
	m, err := store.GetMessage(ctx, d1, "worker")
	if err != nil || m.Lifecycle != "pending" {
		t.Fatalf("generic ack changed ownership: %+v %v", m, err)
	}
	wakes, err = store.ListWakeOutbox(ctx, db.WakeOutboxStateSuperseded)
	if err != nil || len(wakes) != 1 || wakes[0].State != db.WakeOutboxStateSuperseded {
		t.Fatalf("worker wakes after recipient ack = %+v, err=%v; want superseded", wakes, err)
	}

	// Repeat recipient ack reports the standing recipient receipt, not the ancestor's.
	_, acceptNoteID, err := store.FindOrgDirectiveReceipt(ctx, "release/ancestor-then-accept", d1, []string{"recipient-ack"})
	if err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(d1), "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repeat recipient ack code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), fmt.Sprintf("recipient ack receipt (entry %d)", acceptNoteID)) {
		t.Fatalf("repeat recipient ack stdout=%q, want standing recipient receipt entry %d", stdout.String(), acceptNoteID)
	}

	// 2. Ancestor ack followed by cancel: recipient ack must fail reporting cancel,
	// not exit 0 on the standing ancestor ack.
	d2 := send("release/ancestor-then-cancel")
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(d2), "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("d2 ancestor ack code=%d err=%q", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "cancel", fmt.Sprint(d2), "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("d2 cancel code=%d err=%q", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(d2), "--home", home, "--role", "worker"}, &stdout, &stderr); code != 1 {
		t.Fatalf("recipient ack after ancestor ack + cancel code=%d, want 1; out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "cancel receipt") {
		t.Fatalf("recipient ack after cancel stderr=%q, want standing cancel receipt", stderr.String())
	}

	// 3. Ancestor ack followed by done: recipient ack exits 0 reporting done,
	// not the ancestor's ack.
	d3 := send("release/ancestor-then-done")
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(d3), "--home", home, "--role", "owner"}, &stdout, &stderr); code != 0 {
		t.Fatalf("d3 ancestor ack code=%d err=%q", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "done", fmt.Sprint(d3), "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("d3 done code=%d err=%q", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runMessage([]string{"directive", "ack", fmt.Sprint(d3), "--home", home, "--role", "worker"}, &stdout, &stderr); code != 0 {
		t.Fatalf("recipient ack after ancestor ack + done code=%d, want 0; out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "done receipt") {
		t.Fatalf("recipient ack after done stdout=%q, want standing done receipt", stdout.String())
	}
}
