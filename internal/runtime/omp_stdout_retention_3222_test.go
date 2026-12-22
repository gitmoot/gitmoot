package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/subprocess"
)

// ompParse is every output of parseOmpStreamJSONWithProvider, with the error as
// text so two parses compare by value.
type ompParse struct {
	Content   string
	SessionID string
	Usage     ompUsage
	Final     ompFinalModel
	Err       string
}

func parseOmpForCompare(output string) ompParse {
	content, sessionID, usage, final, err := parseOmpStreamJSONWithProvider(output)
	parsed := ompParse{Content: content, SessionID: sessionID, Usage: usage, Final: final}
	if err != nil {
		parsed.Err = err.Error()
	}
	return parsed
}

// The rows a sandbox may leave out of its copy of the output are rows the
// parser never reads (#3262).
func TestOmpStdoutSkipPrefixesNameNoRetainedRow3262(t *testing.T) {
	retention := &ompStdoutRetention{}
	prefixes := subprocess.StdoutSkipPrefixes(retention.context(context.Background()))
	if len(prefixes) == 0 {
		t.Fatal("no skip prefixes; a sandbox would copy every partial-message row")
	}
	for _, prefix := range prefixes {
		if row := prefix + `,"message":{}}`; retention.keep([]byte(row)) {
			t.Errorf("the parser reads %s, which a sandbox leaves out", row)
		}
	}
}

// retainOmpStdout passes stream through the omp stdout retention the way a
// runner's capture does, in the given chunks.
func retainOmpStdout(t *testing.T, chunks [][]byte) (string, *ompStdoutRetention) {
	t.Helper()
	retention := &ompStdoutRetention{}
	var buf bytes.Buffer
	capture, text := subprocess.RetainStdout(retention.context(context.Background()), &buf)
	for _, chunk := range chunks {
		if n, err := capture.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("retention Write = %d, %v; want %d, nil", n, err, len(chunk))
		}
	}
	return text(), retention
}

// ompMessageUpdateRow is the row omp re-emits on every streamed delta: the whole
// partial message so far. pad sizes that partial message.
func ompMessageUpdateRow(text string) string {
	return fmt.Sprintf(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"x"},`+
		`"message":{"role":"assistant","content":[{"type":"text","text":%s}],"stopReason":"stop"}}`, ompJSONString(text))
}

// ompRetentionRow draws one stream row (without its line terminator) of the
// shapes the parser reads, skips, or must fail on.
func ompRetentionRow(rng *rand.Rand, rows []string) string {
	word := func() string {
		words := []string{"done", "LGTM", "needs work", `quote " inside`, "type message_end role assistant", "ünïcode", ""}
		return words[rng.IntN(len(words))]
	}
	stops := []string{"stop", "length", "error", "toolUse", "aborted"}
	switch rng.IntN(24) {
	case 0:
		return strings.TrimSuffix(ompHeaderLine(fmt.Sprintf("sess-%d", rng.IntN(3))), "\n")
	case 1, 2:
		return strings.TrimSuffix(ompAssistantEndStopping(word(), stops[rng.IntN(len(stops))], rng.IntN(50), rng.IntN(50)), "\n")
	case 3:
		return strings.TrimSuffix(ompFailedAssistantEnd("error", "overloaded", 529), "\n")
	case 4:
		return strings.TrimSuffix(ompToolResultEnd(), "\n")
	case 5:
		// A user message_end with plain-string content: undecodable, never read.
		return `{"type":"message_end","message":{"role":"user","content":"plain string"}}`
	case 6:
		return strings.TrimSuffix(ompAutoRetryStart(rng.IntN(3)+1, "overloaded"), "\n")
	case 7:
		return strings.TrimSuffix(ompAutoRetryEnd(rng.IntN(2) == 0, rng.IntN(3)+1), "\n")
	case 8:
		return strings.TrimSuffix(ompAgentEnd(), "\n")
	case 9:
		return strings.TrimSuffix(ompAgentEndContinuation(), "\n")
	case 10:
		return strings.TrimSuffix(ompAgentEndTelemetryContinuation(rng.IntN(50), rng.IntN(50)), "\n")
	case 11, 12, 13:
		return ompMessageUpdateRow(strings.Repeat(word()+" ", rng.IntN(400)))
	case 14:
		// A message_update whose payload does not decode into ompStreamEvent.
		return `{"type":"message_update","id":7,"message":{"role":"assistant","content":"partial"}}`
	case 15:
		return `{"type":"tool_execution_update","toolCallId":"c1","partialResult":{"content":[{"type":"text","text":"` + strings.Repeat("y", rng.IntN(200)) + `"}]}}`
	case 16:
		return `{"type":"message_start","message":{"role":"assistant","content":[]}}`
	case 17:
		return "not json at all"
	case 18:
		// A row cut mid-write, possibly an assistant message_end the parser
		// must fail on.
		if len(rows) == 0 {
			return strings.TrimSuffix(ompMalformedAssistantMessageEndLine(), "\n")
		}
		row := rows[rng.IntN(len(rows))]
		return row[:rng.IntN(len(row)+1)]
	case 19:
		return []string{"", "   ", "\t"}[rng.IntN(3)]
	case 20:
		return []string{"null", "[1,2]", `{"type":5}`, `"str"`, "{}", "42"}[rng.IntN(6)]
	case 21:
		// encoding/json matches keys case-insensitively, so this is an agent_end.
		return `{"TYPE":"agent_end","messages":[],"isTerminal":true}`
	case 22:
		return `{"type":"agent_end","isTerminal":"yes"}`
	default:
		return strings.TrimSuffix(ompAssistantEndMixedParts(word()), "\n")
	}
}

// ompBenignRetentionRow draws a row a healthy run carries between its header and
// its answer: mostly the rows the retention drops.
func ompBenignRetentionRow(rng *rand.Rand) string {
	switch rng.IntN(6) {
	case 0:
		return `{"type":"tool_execution_update","toolCallId":"c1","partialResult":{"content":[]}}`
	case 1:
		return strings.TrimSuffix(ompToolResultEnd(), "\n")
	case 2:
		return `{"type":"message_end","message":{"role":"user","content":"plain string"}}`
	case 3:
		return ""
	default:
		return ompMessageUpdateRow(strings.Repeat("partial ", rng.IntN(300)))
	}
}

// TestOmpStdoutRetentionPreservesParse is the equivalence the retention rests on
// (#3222): over generated streams that mix every row shape, line terminator and
// write chunking, parsing the retained stdout gives exactly what parsing the whole
// stdout gives, on every output and on the error text, while the message_update
// rows the parser skips are gone from the retained text.
func TestOmpStdoutRetentionPreservesParse(t *testing.T) {
	rng := rand.New(rand.NewPCG(3222, 3222))
	dropped, succeeded, failed := 0, 0, 0
	for iteration := range 400 {
		var full strings.Builder
		var rows []string
		if rng.IntN(2) == 0 {
			// A run shaped like a healthy one, so the success path is reached
			// too: a header, benign rows, the answer and the terminal agent_end,
			// with now and then one arbitrary row dropped in.
			rows = append(rows, strings.TrimSuffix(ompHeaderLine(ompFixtureSessionID), "\n"))
			for range rng.IntN(20) {
				rows = append(rows, ompBenignRetentionRow(rng))
			}
			rows = append(rows, strings.TrimSuffix(ompAssistantEnd("the answer", rng.IntN(50), rng.IntN(50)), "\n"))
			for range rng.IntN(4) {
				rows = append(rows, ompBenignRetentionRow(rng))
			}
			rows = append(rows, strings.TrimSuffix(ompAgentEnd(), "\n"))
			if rng.IntN(4) == 0 {
				at := rng.IntN(len(rows) + 1)
				rows = slices.Insert(rows, at, ompRetentionRow(rng, rows))
			}
		} else {
			for range rng.IntN(40) {
				rows = append(rows, ompRetentionRow(rng, rows))
			}
		}
		count := len(rows)
		for i, row := range rows {
			if rng.IntN(6) == 0 {
				row = " " + row + " "
			}
			full.WriteString(row)
			if i < count-1 || rng.IntN(3) > 0 {
				if rng.IntN(4) == 0 {
					full.WriteString("\r\n")
				} else {
					full.WriteString("\n")
				}
			}
		}
		stream := []byte(full.String())
		var chunks [][]byte
		for rest := stream; len(rest) > 0; {
			n := 1 + rng.IntN(min(len(rest), 1+rng.IntN(512)))
			chunks = append(chunks, rest[:n])
			rest = rest[n:]
		}
		retained, retention := retainOmpStdout(t, chunks)
		got, want := parseOmpForCompare(retained), parseOmpForCompare(full.String())
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("iteration %d: parse of retained stdout = %+v\nparse of full stdout = %+v\nstream:\n%s\nretained:\n%s", iteration, got, want, full.String(), retained)
		}
		if want.Err == "" {
			succeeded++
		} else {
			failed++
		}
		if seen, want := retention.seen.Load(), strings.TrimSpace(full.String()) != ""; seen != want {
			t.Fatalf("iteration %d: seen = %t, want %t for stream %q", iteration, seen, want, full.String())
		}
		for _, line := range strings.Split(retained, "\n") {
			var probe ompEventTypeProbe
			if json.Unmarshal([]byte(strings.TrimSpace(line)), &probe) == nil && probe.Type == "message_update" {
				t.Fatalf("iteration %d: retained stdout kept a message_update row %q", iteration, line)
			}
		}
		dropped += len(stream) - len(retained)
	}
	// The equivalence means little unless the generated streams reach both
	// outcomes and the retention actually drops rows.
	if dropped == 0 || succeeded < 20 || failed < 20 {
		t.Fatalf("generated streams dropped %d bytes, parsed %d successes and %d failures; want drops and at least 20 of each", dropped, succeeded, failed)
	}
}

// TestOmpDeliverRetainsOnlyParsedStdout runs a real child through the default
// runtime runner stack (TeeRunner over GroupRunner): Deliver still returns the
// content, session and usage, the live transcript receives every byte, and a
// failed run's Raw carries the rows the parser reads without the message_update
// rows it skips.
func TestOmpDeliverRetainsOnlyParsedStdout(t *testing.T) {
	update := ompMessageUpdateRow(strings.Repeat("partial ", 64<<10/8))
	body := ompHeaderLine(ompFixtureSessionID) + update + "\n" + update + "\n" +
		ompAssistantEnd("verdict text", 11, 7) + update + "\r\n"
	for _, test := range []struct {
		name   string
		stream string
	}{
		{name: "complete run", stream: body + ompAgentEnd()},
		{name: "truncated run", stream: body},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			streamPath := filepath.Join(dir, "stream.jsonl")
			if err := os.WriteFile(streamPath, []byte(test.stream), 0o600); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\nexec cat " + streamPath + "\n"
			if err := os.WriteFile(filepath.Join(dir, "omp"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

			var transcript bytes.Buffer
			adapter := OmpAdapter{Runner: subprocess.TeeRunner{Out: &transcript}, Dir: dir}
			result, err := adapter.Deliver(context.Background(), ompTestAgent(), Job{Prompt: "review"})
			if transcript.String() != test.stream {
				t.Fatalf("transcript got %d bytes, want every one of the %d stdout bytes unchanged", transcript.Len(), len(test.stream))
			}
			if result.InputTokens != 11 || result.OutputTokens != 7 {
				t.Fatalf("usage = %d/%d, want 11/7", result.InputTokens, result.OutputTokens)
			}
			if result.SessionDiag == nil || result.SessionDiag.SessionID != ompFixtureSessionID || !result.SessionDiag.StdoutSeen {
				t.Fatalf("SessionDiag = %+v, want session %s with stdout seen", result.SessionDiag, ompFixtureSessionID)
			}
			if test.stream == body {
				if err == nil {
					t.Fatal("Deliver of a stream without agent_end succeeded")
				}
				if want := ompHeaderLine(ompFixtureSessionID) + ompAssistantEnd("verdict text", 11, 7); result.Raw != want {
					t.Fatalf("failed run Raw has %d bytes, want only the %d bytes of rows the parser reads:\n%.300s", len(result.Raw), len(want), result.Raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("Deliver: %v", err)
			}
			if result.Summary != "verdict text" || result.ExecutedModel != "anthropic/claude-opus-4" {
				t.Fatalf("result = summary %q model %q, want the final assistant text and model", result.Summary, result.ExecutedModel)
			}
		})
	}
}
