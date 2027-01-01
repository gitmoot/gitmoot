package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/events"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

func inboxWakeDetail(ctx context.Context, store any, batch []db.WakeOutboxObligation, event *events.Event) {
	// Use the recipient's inbox rows, not outbox IDs or preview text. Even
	// when only the latest fact is shown, all claimed mail stays retrievable.
	var ids []string
	for _, entry := range batch {
		if entry.MessageID > 0 {
			if ids == nil {
				ids = make([]string, 0, len(batch))
			}
			ids = append(ids, strconv.FormatInt(entry.MessageID, 10))
		}
	}
	event.MessageIDs = ids
	// A refusal already has a notice built from the current fact. Replacing
	// it with a clipped inbox preview loses the escalation and identifiers.
	if event.Type == events.EventOrgDirective || event.Cause == awaitedFactWakeCause(db.ReviewPolicyRefusedNoticeState) {
		return
	}
	var detail strings.Builder
	if event.Type == events.EventOrgFact && len(batch) > 1 {
		batch = batch[len(batch)-1:]
	}
	shown := 0
	for _, entry := range batch {
		if entry.MessageID == 0 {
			continue
		}
		if detail.Len() == 0 {
			detail.WriteString("New inbox activity; gitmoot message inbox. ")
			if len(ids) > 1 {
				fmt.Fprintf(&detail, "%d messages: %s. ", len(ids), strings.Join(ids, ", "))
			}
		}
		preview := truncateForWake(terminalSafeWorkflowText(workflow.RedactCommentText(entry.MessageBody)), 180)
		fmt.Fprintf(&detail, "message %d [%s] thread %d from %s; gitmoot message show %d: %s. ", entry.MessageID, wakeMessageKind(entry), entry.MessageThreadID, messageSenderName(ctx, store, entry.MessageSender), entry.MessageID, preview)
		shown++
		if detail.Len() > 1400 && shown < len(ids) {
			fmt.Fprintf(&detail, "%d more not previewed; their IDs are listed above.", len(ids)-shown)
			break
		}
	}
	if detail.Len() != 0 {
		event.Detail = detail.String()
	}
}

// wakeMessageKind is the kind a notice shows for row, with its sender's --fyi
// mark.
func wakeMessageKind(row db.WakeOutboxObligation) string {
	if row.MessageFYI {
		return row.MessageKind + ", no answer needed"
	}
	return row.MessageKind
}
