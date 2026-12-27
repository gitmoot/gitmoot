package cli

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

var sentDirectiveID = regexp.MustCompile(`directive message (\d+) queued`)

func runDirectiveCLI(t *testing.T, home, role string, wantCode int, args ...string) (int64, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args = append([]string{"directive", args[0], "--home", home, "--role", role}, args[1:]...)
	if code := runMessage(args, &stdout, &stderr); code != wantCode {
		t.Fatalf("%v: exit = %d, want %d, stdout = %q, stderr = %q", args, code, wantCode, stdout.String(), stderr.String())
	}
	var id int64
	if match := sentDirectiveID.FindStringSubmatch(stdout.String()); match != nil {
		id, _ = strconv.ParseInt(match[1], 10, 64)
	}
	return id, stderr.String()
}

func openDirectiveIDs(t *testing.T, store *db.Store) map[int64]db.OrgDirectiveObligation {
	t.Helper()
	items, err := store.ListOpenOrgDirectiveObligations(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	open := map[int64]db.OrgDirectiveObligation{}
	for _, item := range items {
		open[item.ID] = item
	}
	return open
}

// #1779: work that moved to a newer directive kept being nudged under the old
// one until it was exhausted. The directive nobody replaced is the control: it
// must still be nudged and still exhaust.
func TestReplacedDirectiveIsNoLongerNudged(t *testing.T) {
	home := t.TempDir()
	cfg := writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, 10*time.Minute, 1)
	store := openDirectiveTTLStore(t, home)
	defer store.Close()

	// The hint is about one sender and one target; neither of these two is.
	runDirectiveCLI(t, home, "supervisor", 0, "send", "--to", "sender", "other target")
	if _, hint := runDirectiveCLI(t, home, "supervisor", 0, "send", "--to", "worker", "other sender"); strings.Contains(hint, "still open") {
		t.Fatalf("hint = %q, want none: the open directive goes to another seat", hint)
	}
	replaced, _ := runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "--campaign", "release/one", "build it")
	stalled, hint := runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "--campaign", "release/two", "something else")
	if !strings.Contains(hint, "still open from sender to worker: "+strconv.FormatInt(replaced, 10)+".") {
		t.Fatalf("send did not name the directive that is still open: %q", hint)
	}
	for _, id := range []int64{replaced, stalled} {
		runDirectiveCLI(t, home, "worker", 0, "ack", strconv.FormatInt(id, 10))
	}
	// The newer one is in another campaign than the one it replaces.
	newer, hint := runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "--campaign", "release/three",
		"--replaces", strconv.FormatInt(replaced, 10), "build it, with the new scope")
	if !strings.Contains(hint, "still open from sender to worker: "+strconv.FormatInt(stalled, 10)+".") {
		t.Fatalf("hint = %q, want only the directive that was not replaced", hint)
	}

	open := openDirectiveIDs(t, store)
	if _, ok := open[replaced]; ok {
		t.Fatalf("replaced directive %d is still open", replaced)
	}
	if _, ok := open[newer]; !ok {
		t.Fatalf("new directive %d is not open", newer)
	}
	notes, err := store.ListWorkflowNotes(t.Context(), "release/one", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := workflow.FormatOrgDirectiveReplacedNote(replaced, "sender", newer)
	found := false
	for _, note := range notes {
		found = found || note.Body == want
	}
	if !found {
		t.Fatalf("no receipt %q beside the replaced directive: %+v", want, notes)
	}
	message, err := store.GetMessage(t.Context(), replaced, "worker")
	if err != nil || message.Lifecycle != "cancelled" {
		t.Fatalf("message lifecycle = %q, err = %v, want cancelled", message.Lifecycle, err)
	}

	now := time.Now().UTC().Add(time.Hour)
	for step := range 4 {
		if err := evaluateOrgDirectiveTTLs(context.Background(), store, &recordingSink{}, cfg, io.Discard,
			now.Add(time.Duration(step)*time.Hour), directiveTTLDependencies{}); err != nil {
			t.Fatal(err)
		}
	}
	control := openDirectiveIDs(t, store)[stalled]
	if control.DoneNudgeCount == 0 || control.ExhaustedAt == "" {
		t.Fatalf("the directive nobody replaced was not nudged to exhaustion: %+v", control)
	}
	after, err := store.ListWorkflowNotes(t.Context(), "release/one", 0)
	if err != nil || len(after) != len(notes) {
		t.Fatalf("the sweep wrote about the replaced directive: %+v, err = %v", after, err)
	}
}

// #3392: the open list is oldest first over all roles; a store with more open
// directives than its default window hid the newer ones from the hint.
func TestOpenDirectiveHintSeesPastTheDefaultWindow(t *testing.T) {
	home := t.TempDir()
	writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, 10*time.Minute, 1)
	store := openDirectiveTTLStore(t, home)
	defer store.Close()
	for range 201 {
		if _, err := store.InsertWorkflowNote(t.Context(), db.WorkflowNote{WorkflowID: "release/old", Author: "supervisor",
			Body: workflow.FormatOrgDirectiveNote("supervisor", "sender", "release/old", "older work")}); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "one")
	_, hint := runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "two")
	if want := "still open from sender to worker: " + strconv.FormatInt(first, 10) + "."; !strings.Contains(hint, want) {
		t.Fatalf("hint = %q, want %q", hint, want)
	}
}

func TestReplacesIsRefusedOrLeavesASettledDirectiveAlone(t *testing.T) {
	home := t.TempDir()
	writeDirectiveTTLConfig(t, home, "supervisor", 10*time.Minute, 10*time.Minute, 1)
	store := openDirectiveTTLStore(t, home)
	defer store.Close()
	mine, _ := runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "one")
	foreign, _ := runDirectiveCLI(t, home, "supervisor", 0, "send", "--to", "worker", "two")
	plain, err := store.InsertWorkflowNote(t.Context(), db.WorkflowNote{WorkflowID: "release/x", Author: "sender", Body: "a note"})
	if err != nil {
		t.Fatal(err)
	}
	before := len(openDirectiveIDs(t, store))
	for _, test := range []struct {
		id   string
		code int
		want string
	}{
		{strconv.FormatInt(foreign, 10), 1, `sent by "supervisor"`},
		{strconv.FormatInt(plain.ID, 10), 1, "not a directive"},
		{"999999", 1, "directive not found"},
		{"0", 2, "invalid --replaces id"},
		{"abc", 2, "invalid --replaces id"},
	} {
		// The good id comes first: a refusal must leave that one alone too.
		_, stderr := runDirectiveCLI(t, home, "sender", test.code, "send", "--to", "worker",
			"--replaces", strconv.FormatInt(mine, 10), "--replaces", test.id, "new")
		if !strings.Contains(stderr, test.want) {
			t.Errorf("--replaces %s: stderr = %q, want %q", test.id, stderr, test.want)
		}
	}
	if open := openDirectiveIDs(t, store); len(open) != before || open[mine].ID != mine {
		t.Fatalf("a refused send changed the open directives: %+v", open)
	}

	runDirectiveCLI(t, home, "worker", 0, "done", strconv.FormatInt(mine, 10))
	newer, stderr := runDirectiveCLI(t, home, "sender", 0, "send", "--to", "worker", "--replaces", strconv.FormatInt(mine, 10), "new")
	if newer == 0 || !strings.Contains(stderr, "was already done or cancelled") {
		t.Fatalf("id = %d, stderr = %q", newer, stderr)
	}
	message, err := store.GetMessage(t.Context(), mine, "worker")
	if err != nil || message.Lifecycle != "completed" {
		t.Fatalf("message lifecycle = %q, err = %v, want the done receipt to stand", message.Lifecycle, err)
	}
}
