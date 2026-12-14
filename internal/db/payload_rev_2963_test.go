package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// payloadAssignment matches SQL that assigns a job's payload.
var payloadAssignment = regexp.MustCompile(`(?i)\bpayload\s*=\s*(\?|json_)`)

// #2963: prior-verdict staging trusts payload_rev to name a payload's
// version, so every statement in the tree that writes payload must also
// increment it, in the same string literal.
func TestEveryPayloadWriteBumpsRevision2963(t *testing.T) {
	writes := 0
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if !ok || literal.Kind != token.STRING || !payloadAssignment.MatchString(literal.Value) {
				return true
			}
			writes++
			if !strings.Contains(literal.Value, "payload_rev = payload_rev + 1") {
				t.Errorf("%s: payload write does not increment payload_rev:\n%s", path, literal.Value)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Positive control: the scan finds the writers it exists to check.
	if writes < 12 {
		t.Fatalf("found %d payload writes; want at least the 12 known ones", writes)
	}
}

// #2963: a payload write changes payload_rev even when the new payload has
// the old one's length and result: a current writer by exactly one, and a
// writer that does not know the column - an older binary on the same store -
// through the trigger.
func TestPayloadWriteIncrementsRevision2963(t *testing.T) {
	ctx := t.Context()
	store, err := openCachedTestStore(t, filepath.Join(t.TempDir(), "gitmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateJob(ctx, Job{ID: "review-1", Agent: "r", Type: "review", State: "succeeded",
		Payload: `{"repo":"acme/widget","pull_request":101,"result":{"decision":"approved"}}`}); err != nil {
		t.Fatal(err)
	}
	revision := func() int64 {
		t.Helper()
		keys, err := store.ReviewJobPayloads(ctx, "acme/widget", func(ReviewJobKey) bool { return false }, func(ReviewJobKey, string) error { return nil })
		if err != nil || len(keys) != 1 {
			t.Fatalf("keys %v, err %v", keys, err)
		}
		return keys[0].PayloadRev
	}
	first := revision()
	if err := store.UpdateJobPayload(ctx, "review-1", `{"repo":"acme/widget","pull_request":102,"result":{"decision":"approved"}}`); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != first+1 {
		t.Fatalf("a current writer moved payload_rev from %d to %d; want one step, with no trigger write", first, got)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET payload = ?, state = 'succeeded' WHERE id = ?`,
		`{"repo":"acme/widget","pull_request":103,"result":{"decision":"approved"}}`, "review-1"); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != first+2 {
		t.Fatalf("a writer that does not set payload_rev left it at %d; want %d", got, first+2)
	}
}
