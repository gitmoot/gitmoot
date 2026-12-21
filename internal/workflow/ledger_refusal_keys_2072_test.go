package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
)

// #2072: A REFUSAL THAT DOES NOT NAME THE ACCEPTED KEYS CANNOT TEACH ANYONE.
//
// Measured on gitmoot/gitmoot#2069-f1: a reviewer emitted a legible P3 under
// `description` and `location`, keys this reader does not take text from. The
// finding was refused, correctly, and lost - and the refusal said only "restate
// the concern with a title and a detail", so the producer learned nothing about
// which spellings would have worked.
//
// Four producers, four spellings, each previously repaired by teaching the
// reader one more. This asserts the other direction: the producer is told.

func refuseContentlessFinding(t *testing.T, raw json.RawMessage) []db.JobEvent {
	t.Helper()
	ctx := context.Background()
	store := openEngineStore(t)
	seedAgent(t, store, "rev", []string{"review"}, "gitmoot/gitmoot")
	engine := testEngine(store)
	job := db.Job{ID: "rev-2072", Agent: "rev", Type: "review"}
	payload := JobPayload{
		Repo: "gitmoot/gitmoot", Branch: "b", PullRequest: 2072,
		HeadSHA: strings.Repeat("e", 40), TaskID: "t", ReviewRound: "review-1",
		Result: &AgentResult{
			Decision: "approved", Severity: "P3", Summary: "s",
			TestsRun: []string{"go test ./internal/workflow/"}, Evidence: "EXECUTED",
			Findings: []json.RawMessage{raw},
		},
	}
	insertCompletedJob(t, store, job, payload)
	if err := engine.RecordReviewFindingsToLedger(ctx, mustJob(t, store, job.ID), payload); err != nil {
		t.Fatalf("RecordReviewFindingsToLedger: %v", err)
	}
	events, err := store.ListJobEvents(ctx, job.ID)
	if err != nil {
		t.Fatalf("ListJobEvents: %v", err)
	}
	return events
}

func refusalMessage(t *testing.T, events []db.JobEvent) string {
	t.Helper()
	for _, event := range events {
		if event.Kind == "findings_ledger_refused" {
			return event.Message
		}
	}
	t.Fatal("no findings_ledger_refused event: the contentless finding was not refused")
	return ""
}

// f1's exact shape, verbatim keys.
func TestContentRefusalNamesTheAcceptedKeys(t *testing.T) {
	events := refuseContentlessFinding(t, json.RawMessage(
		// `description` USED TO BE THE CONTENTLESS FILLER HERE, chosen because
		// nothing read it. #2073 now reads it: of 51 in-era findings carrying
		// `description`, SIXTEEN carry it as their only prose key and so recorded
		// an empty detail. Keeping it here would have asserted that a real,
		// content-bearing reviewer shape must be refused.
		//
		// The 51-of-51 figure this comment first carried was wrong: the query
		// behind it omitted `title` and `summary` from its own list of prose keys.
		//
		// The filler is now drawn only from ledgerNonContentKeys, which is what a
		// genuinely contentless finding looks like. This comment is the reverse
		// drift the block below predicted, arriving from the direction it named.
		//
		// The location carries a SENTINEL rather than a real path. The echo
		// assertion below needs a token that can ONLY have come from the verbatim
		// echo: any real key name now appears in the message as an ADVERTISED key
		// too, so asserting on one proves nothing about echoing (#2077 review F6).
		refusalEchoFixture))
	message := refusalMessage(t, events)
	for _, key := range ledgerContentKeys {
		if !strings.Contains(message, key) {
			t.Fatalf("refusal does not name accepted key %q, so the producer cannot learn it: %s", key, message)
		}
	}
	// The reviewer's own finding must still be echoed, or they cannot tell which
	// of their findings was dropped.
	//
	// ASSERTED ON A SENTINEL, NOT A KEY NAME. This previously checked for
	// "description", which was then a key nothing read, so its presence in the
	// message could only have come from the echo. Now that the reader accepts
	// `description`, the refusal names it in its ADVERTISED-KEYS list and the
	// assertion would pass whether or not anything was echoed - and the loop above
	// already covers advertisement. The sentinel appears nowhere but the raw
	// finding.
	//
	// #2077 review F8: A DECODED FIELD IS NOT AN ECHO. The sentinel used to sit in
	// both `location` and `file`, so a mutant that echoed only the DECODED `file`
	// value still contained it and the assertion passed - the test could not tell
	// a verbatim echo from one reconstructed field. The contract is the whole
	// reviewer object, so the assertion is now the whole raw object: JSON keys,
	// quotes and separators included. No decoded single value can produce that.
	if !strings.Contains(message, refusalEchoFixture) {
		t.Fatalf("refusal did not echo the reviewer's finding VERBATIM.\nwant substring: %s\ngot: %s",
			refusalEchoFixture, message)
	}
	// Guard the guard: the fixture must not be reconstructible from any single
	// decoded value, or the assertion above is satisfiable without an echo.
	for _, decoded := range []string{"P3", "echo-sentinel-2072/only-here.go"} {
		if strings.Contains(decoded, refusalEchoFixture) {
			t.Fatalf("fixture %q is a single decoded value, so it cannot discriminate an echo", refusalEchoFixture)
		}
	}
}

// refusalEchoFixture is asserted VERBATIM, so it is a const rather than an
// inline literal: the assertion and the input cannot drift apart.
const refusalEchoFixture = `{"severity":"P3","location":"echo-sentinel-2072/only-here.go","file":"echo-sentinel-2072/only-here.go"}`

// THE LIST MUST DESCRIBE THE PARSER, NOT A COMMENT ABOUT IT. Every name in
// ledgerContentKeys has to be a real json tag on reviewFindingWire, so the
// refusal cannot advertise a key the reader does not read.
func TestAdvertisedKeysExistOnTheWire(t *testing.T) {
	tags := map[string]bool{}
	wire := reflect.TypeOf(reviewFindingWire{})
	for i := range wire.NumField() {
		tag := wire.Field(i).Tag.Get("json")
		if name, _, _ := strings.Cut(tag, ","); name != "" && name != "-" {
			tags[name] = true
		}
	}
	// #2078 f3: EVERY CLASSIFIED KEY, not only the advertised ones. This test
	// used to check the content keys alone, so a PHANTOM entry in the non-content
	// list was invisible - and there was one: "disposition", which is a real wire
	// field on the #2069 branch and does not exist here. A classification list
	// naming a field that does not exist gives false confidence in exactly the
	// direction this file is about: it looks like a decision was made about a
	// field, and no such field was ever there.
	//
	// The three directions now all hold: every tag is classified (below), every
	// classified key is a tag (here), and every advertised key rescues a finding.
	all := append(append(append([]string{}, ledgerContentKeys...),
		ledgerConditionalContentKeys...), ledgerNonContentKeys...)
	for _, key := range all {
		if !tags[key] {
			t.Fatalf("%q is classified but is not a json tag on reviewFindingWire; either the "+
				"refusal would send reviewers to a key the reader ignores, or the classification "+
				"records a decision about a field that does not exist", key)
		}
	}
}

// NEGATIVE CONTROL: a finding WITH content must not be refused at all, so the
// advertisement cannot be satisfied by refusing everything.
func TestFindingWithContentIsNotRefused(t *testing.T) {
	events := refuseContentlessFinding(t, json.RawMessage(
		`{"severity":"P3","title":"state beats disposition","detail":"no audit event is emitted"}`))
	for _, event := range events {
		if event.Kind == "findings_ledger_refused" {
			t.Fatalf("a finding carrying title and detail was refused: %s", event.Message)
		}
	}
}

// ledgerNonContentKeys are the wire's string fields that are NOT finding text:
// identity, classification, and locators. Named explicitly so the classification
// test below is a decision rather than a filter.
var ledgerNonContentKeys = []string{
	"id", "uid", "severity", "file", "continues_uid", "state", "disposition", "evidence_kind", "evidence_locator", "locator", "location", "withdraw_reason", "line", "relevance_keys", "lens", "in_delta", "regression_vs_base", "trigger", "trigger_source", "base_vs_head", "downgrade_reason",
}

// THE REVERSE DRIFT, which the advertised-keys test alone does not catch.
//
// TestAdvertisedKeysExistOnTheWire proves the message never names a key the
// reader ignores. It cannot prove the opposite: that a NEW content field gets
// advertised. A future `description` field read for prose but absent from
// ledgerContentKeys would reintroduce exactly #2072 - the reader takes a
// spelling the refusal never mentions.
//
// So every string field on the wire must be classified. Adding one fails here
// until somebody decides whether it carries finding text.
func TestEveryWireStringFieldIsClassified(t *testing.T) {
	classified := map[string]bool{}
	for _, key := range append(append(append([]string{}, ledgerContentKeys...),
		ledgerConditionalContentKeys...), ledgerNonContentKeys...) {
		classified[key] = true
	}
	wire := reflect.TypeOf(reviewFindingWire{})
	for i := range wire.NumField() {
		// #2078 review, P3: EVERY TAGGED FIELD, not only strings. The first
		// version skipped non-string kinds, so a future content-bearing field of
		// another type - a []string of notes, say - would have slipped the guard
		// silently, which is the drift this test exists to stop.
		field := wire.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		// #2078 f4: AN ABSENT TAG IS NOT AN EXCLUSION DECISION. `json:"-"` is one -
		// somebody wrote it. A MISSING tag is silence, and encoding/json does not
		// read silence as "ignore this": it matches an untagged exported field by
		// NAME, case-insensitively. So a content field added without a tag would be
		// decoded from reviewer payloads and skip this guard entirely.
		//
		// The two cases are now distinguished: `-` is honoured as the decision it
		// is, and an untagged exported field must be classified under the key
		// encoding/json would actually use.
		if name == "-" {
			continue
		}
		if name == "" {
			if !field.IsExported() {
				continue
			}
			name = strings.ToLower(field.Name)
		}
		if !classified[name] {
			t.Fatalf("reviewFindingWire field %q (json %q) is neither in ledgerContentKeys nor "+
				"ledgerNonContentKeys. If the reader takes finding text from it, the refusal must "+
				"advertise it or #2072 returns; if not, list it as non-content.", field.Name, name)
		}
	}
}

// THE ADVERTISEMENT MUST BE TRUE OF EACH KEY ALONE.
//
// This is the test that caught the bug in my own fix: the first version
// advertised `rationale`, and a rationale-only finding is REFUSED, because
// obs.Rationale is copied only on the STATIC arm (which requires a file). A
// refusal that names a key which does not work is worse than the silence it
// replaced - it sends the reviewer to a second failure.
func TestEveryAdvertisedKeyAloneRescuesAFinding(t *testing.T) {
	for _, key := range ledgerContentKeys {
		t.Run(key, func(t *testing.T) {
			raw := json.RawMessage(fmt.Sprintf(`{"severity":"P3","%s":"the boundary check is inverted"}`, key))
			for _, event := range refuseContentlessFinding(t, raw) {
				if event.Kind == "findings_ledger_refused" {
					t.Fatalf("the refusal advertises %q, but a finding carrying only %q was refused: %s", key, key, event.Message)
				}
			}
		})
	}
}

// THE CONDITIONAL KEY, PINNED IN BOTH DIRECTIONS. `rationale` is advertised only
// alongside a file, because that is exactly what the writer requires: it is
// copied on the STATIC arm, which needs a locator. Both arms matter - the first
// is why the qualification exists, the second is why the key is still offered
// instead of hidden.
func TestRationaleRescuesOnlyWithALocator(t *testing.T) {
	alone := refuseContentlessFinding(t, json.RawMessage(`{"severity":"P3","rationale":"the boundary check is inverted"}`))
	if refusalPresent(alone) != true {
		t.Fatal("a rationale-only finding was recorded; the qualification in the refusal is now wrong")
	}
	withFile := refuseContentlessFinding(t, json.RawMessage(`{"severity":"P3","file":"internal/x.go","rationale":"the boundary check is inverted"}`))
	if refusalPresent(withFile) {
		t.Fatal("a rationale WITH a file was refused; the refusal advertises a combination that does not work")
	}
}

func refusalPresent(events []db.JobEvent) bool {
	for _, event := range events {
		if event.Kind == "findings_ledger_refused" {
			return true
		}
	}
	return false
}

// nonContentProbeValues gives every non-content key a TYPE-CORRECT value. The
// first version of this probe sent a string for every key, which put a string in
// `line` (int) and `relevance_keys` ([]string) and DUPLICATED `severity` - all
// malformed JSON, which then rescued through the bare-prose path and reported
// FIVE false misclassifications beside the one real one. The map is exhaustive
// by assertion so a new key cannot silently reintroduce that.
var nonContentProbeValues = map[string]string{
	"id": `"F1"`, "uid": `"gitmoot/gitmoot#1-f1"`, "file": `"internal/x.go"`,
	"continues_uid": `"gitmoot/gitmoot#1-f1"`, "state": `"open"`, "disposition": `"answered"`,
	"evidence_kind": `"EXECUTED"`, "evidence_locator": `"internal/x.go:1"`,
	"locator": `"internal/x.go:1"`, "location": `"internal/x.go:1"`,
	"withdraw_reason": `"no longer applies"`, "line": `42`,
	"relevance_keys": `["k"]`, "lens": `"security"`, "severity": `"P3"`, "in_delta": `false`, "regression_vs_base": `false`,
	"trigger": `"POST /items with empty body"`, "trigger_source": `"observed"`, "base_vs_head": `{"base":"returns 200","head":"returns 500"}`, "downgrade_reason": `"P1 downgraded to P2: missing trigger"`,
}

// THE FIFTH DIRECTION (#2078 f5). Every previous guard ran advertised -> works.
// None ran works -> advertised, so a key that RESCUES while classified
// non-content was invisible: `evidence` is an unconditional source of Detail
// prose (findings_ledger_writer.go:241-246), so {"evidence":"..."} alone is
// recorded, and the refusal never told anyone it would be.
func TestNoNonContentKeyRescuesAFindingAlone(t *testing.T) {
	for _, key := range ledgerNonContentKeys {
		value, ok := nonContentProbeValues[key]
		if !ok {
			t.Fatalf("no typed probe value for %q; a string default would send malformed JSON "+
				"and rescue through the bare-prose path, reporting a misclassification that is not one", key)
		}
		if key == "severity" {
			continue // present in the base payload; duplicating it is malformed
		}
		t.Run(key, func(t *testing.T) {
			raw := json.RawMessage(`{"severity":"P3","` + key + `":` + value + `}`)
			refused := false
			for _, event := range refuseContentlessFinding(t, raw) {
				if event.Kind == "findings_ledger_refused" {
					refused = true
				}
			}
			if !refused {
				t.Fatalf("%q is classified non-content but a finding carrying only %q is RECORDED, "+
					"so the refusal hides a key that works", key, key)
			}
		})
	}
}
