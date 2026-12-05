package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
)

func insertWorktreeRefJob(t *testing.T, store *Store, id, state, payload string) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(),
		`INSERT INTO jobs (id, agent, type, state, payload, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?)`,
		id, "a", "review", state, payload, "2026-09-01 00:00:00", "2026-09-02 00:00:00"); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

func refsByID(t *testing.T, store *Store) map[string]JobWorktreeRef {
	t.Helper()
	refs, _, err := store.ListJobWorktreeRefs(context.Background())
	if err != nil {
		t.Fatalf("ListJobWorktreeRefs: %v", err)
	}
	byID := make(map[string]JobWorktreeRef, len(refs))
	for _, ref := range refs {
		byID[ref.ID] = ref
	}
	return byID
}

// TestListJobWorktreeRefsMatchesEncodingJSONNotJSONExtract is the regression
// for #2149's review finding, and it is a SAFETY test rather than a
// formatting one.
//
// The first version of this query asked SQLite for the path with
// json_extract. That is not encoding/json: json_extract returns the FIRST
// duplicate key and is case-SENSITIVE, while encoding/json keeps the LAST
// duplicate and matches field names case-insensitively. Both payloads below
// are valid JSON, and both were dropped by the json_extract predicate while
// the decoder the caller replaced would have seen them.
//
// A dropped row is a co-owner the reclaim guard cannot see. If it is still
// running, its checkout is deleted underneath it.
func TestListJobWorktreeRefsMatchesEncodingJSONNotJSONExtract(t *testing.T) {
	store := openStoreOperationsTestStore(t)

	// json_extract returns "" for this; encoding/json returns /live/dup.
	insertWorktreeRefJob(t, store, "duplicate-key", "running",
		`{"worktree_path":"","worktree_path":"/live/dup"}`)
	// json_extract returns NULL for this; encoding/json returns /live/case.
	insertWorktreeRefJob(t, store, "upper-case-key", "running",
		`{"WORKTREE_PATH":"/live/case"}`)
	insertWorktreeRefJob(t, store, "canonical", "succeeded",
		`{"worktree_path":"/plain/one","prompt":"x"}`)

	refs := refsByID(t, store)
	for _, want := range []struct{ id, path string }{
		{"duplicate-key", "/live/dup"},
		{"upper-case-key", "/live/case"},
		{"canonical", "/plain/one"},
	} {
		got, ok := refs[want.id]
		if !ok {
			t.Errorf("%s is missing: a co-owner invisible to the guard is a worktree deleted underneath a live job", want.id)
			continue
		}
		if got.WorktreePath != want.path {
			t.Errorf("%s path = %q, want %q (encoding/json semantics, not json_extract's)", want.id, got.WorktreePath, want.path)
		}
	}
}

// TestListJobWorktreeRefsSkipsRowsWithNoUsablePath keeps the query from
// handing the guard rows it would only discard, and pins that an unparseable
// payload is skipped rather than failing the call - which is what the caller
// did with a ParseJobPayload error.
func TestListJobWorktreeRefsSkipsRowsWithNoUsablePath(t *testing.T) {
	store := openStoreOperationsTestStore(t)

	insertWorktreeRefJob(t, store, "no-key", "succeeded", `{"prompt":"x"}`)
	insertWorktreeRefJob(t, store, "empty-value", "succeeded", `{"worktree_path":""}`)
	insertWorktreeRefJob(t, store, "blank-value", "succeeded", `{"worktree_path":"   "}`)
	// Mentions the key but only inside a nested object, so the top-level field
	// is empty. The text prefilter selects it; the decode must discard it.
	insertWorktreeRefJob(t, store, "nested-only", "succeeded", `{"meta":{"worktree_path":"/nested"}}`)
	// Not JSON, but it DOES mention the key, so the prefilter selects it and
	// the decoder is the thing that must cope. The first version of this
	// fixture omitted the key, so SQL dropped the row and the skip branch was
	// never reached - its mutant survived, returning an error instead of
	// skipping, without failing a single test.
	insertWorktreeRefJob(t, store, "not-json", "succeeded", `{"worktree_path": "/truncated`)
	insertWorktreeRefJob(t, store, "real", "running", `{"worktree_path":"/real"}`)

	refs := refsByID(t, store)
	if len(refs) != 1 {
		t.Fatalf("got %d refs, want only the usable one: %+v", len(refs), refs)
	}
	got, ok := refs["real"]
	if !ok {
		t.Fatalf("the usable row is missing: %+v", refs)
	}
	if got.WorktreePath != "/real" || got.State != "running" {
		t.Errorf("ref = %+v, want /real in state running", got)
	}
	if got.UpdatedAt == "" || got.CreatedAt == "" {
		t.Errorf("ref = %+v, want the age fields the guard needs to compare against the cutoff", got)
	}
}

// TestListJobWorktreeRefsPrefilterIsASuperset pins the property the whole
// design rests on: SQL must never decide that a row has no path. It may only
// drop rows that cannot mention one.
//
// Asserted by construction rather than by reading the plan: every row whose
// payload contains the key in ANY case must survive the prefilter and reach
// the decoder, and the decoder alone decides.
func TestListJobWorktreeRefsPrefilterIsASuperset(t *testing.T) {
	store := openStoreOperationsTestStore(t)

	insertWorktreeRefJob(t, store, "mixed-case", "running", `{"WorkTree_Path":"/mixed"}`)
	insertWorktreeRefJob(t, store, "trailing-ws", "running", `{"worktree_path":"/ws   "}`)
	// A row with no mention of the key at all is the ONLY thing SQL may drop.
	insertWorktreeRefJob(t, store, "unrelated", "running", `{"prompt":"nothing here"}`)

	refs := refsByID(t, store)
	if _, ok := refs["mixed-case"]; !ok {
		t.Error("a mixed-case key was dropped before the decoder saw it")
	}
	if got := refs["trailing-ws"].WorktreePath; got != "/ws   " {
		t.Errorf("path = %q, want the stored value verbatim: trimming belongs to the caller's comparison, not here", got)
	}
	if _, ok := refs["unrelated"]; ok {
		t.Error("a row that never mentions the key was returned")
	}
}

// #2913: the indexed hint column answers only where json_extract provably
// agrees with encoding/json and defers everything else to the decoder. A
// seeded pass over the payload shapes that separate the two (duplicate keys,
// case variants, a KELVIN SIGN key beside the real one, nested keys, values
// that are not printable-ASCII strings, broken JSON) requires the store to
// return exactly what decoding every row with encoding/json returns.
func TestListJobWorktreeRefsMatchesEncodingJSONOnGeneratedPayloads2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	rng := rand.New(rand.NewSource(2913))
	// Member names as JSON text. The NUL-suffixed name is one SQLite's JSON
	// functions read as "worktree_path" (#2942 review).
	keys := []string{`"worktree_path"`, `"WORKTREE_PATH"`, `"Worktree_Path"`, `"worktree_path\u0000evil"`, `"prompt"`, `"note"`}
	values := []string{`"/w/a"`, `"/w/b"`, `"/w/\u00e9"`, `"/w/é"`, `"?"`, `""`, `"   "`, `"/w\/c"`, `7`, `null`, `"mentions worktree_path"`, `{"worktree_path":"/nested"}`}
	generate := func(i int) (string, string, bool) {
		var fields []string
		ascii := false
		for n := rng.Intn(4); n >= 0; n-- {
			key := keys[rng.Intn(len(keys))]
			ascii = ascii || strings.EqualFold(key, `"worktree_path"`)
			fields = append(fields, key+":"+values[rng.Intn(len(values))])
		}
		// Spellings only encoding/json reads as the key ride beside an ASCII
		// spelling: a payload whose ONLY spelling is one of them is the
		// documented prefilter gap, which this change neither opens nor closes.
		if ascii && rng.Intn(3) == 0 {
			hidden := []string{"wor\u212atree_path", `wor\u212atree_path`, `\u0077orktree_path`, `worktree\u005fpath`}[rng.Intn(4)]
			fields = append(fields, `"`+hidden+`":"/w/hidden"`)
		}
		payload := "{" + strings.Join(fields, ",") + "}"
		switch rng.Intn(10) {
		case 0:
			payload = payload[:len(payload)-1]
		case 1:
			// A raw NUL ends the text for SQLite but not for encoding/json.
			payload += "\x00" + `,"worktree_path":"/w/after-nul"}`
		}
		id := fmt.Sprintf("gen-%03d", i)
		if rng.Intn(2) == 0 {
			insertWorktreeRefJob(t, store, id, "running", payload)
		} else {
			// The payload trigger, not the insert trigger, writes this row's
			// hint, starting from a different path so every outcome changes it.
			insertWorktreeRefJob(t, store, id, "running", `{"worktree_path":"/w/stale"}`)
			if _, err := store.db.ExecContext(context.Background(),
				`UPDATE jobs SET payload = ? WHERE id = ?`, payload, id); err != nil {
				t.Fatal(err)
			}
		}
		var decoded struct {
			WorktreePath string `json:"worktree_path"`
		}
		ok := json.Unmarshal([]byte(payload), &decoded) == nil && strings.TrimSpace(decoded.WorktreePath) != ""
		return id, decoded.WorktreePath, ok
	}
	compare := func(label string, want map[string]string, refs []JobWorktreeRef) {
		t.Helper()
		got := make(map[string]string, len(refs))
		for _, ref := range refs {
			got[ref.ID] = ref.WorktreePath
		}
		for id, path := range want {
			if got[id] != path {
				t.Errorf("%s %s: store path %q, encoding/json path %q", label, id, got[id], path)
			}
		}
		for id, path := range got {
			if _, ok := want[id]; !ok {
				t.Errorf("%s %s: store returned %q, encoding/json records no path", label, id, path)
			}
		}
	}
	want := map[string]string{}
	for i := 0; i < 300; i++ {
		if id, path, ok := generate(i); ok {
			want[id] = path
		}
	}
	refs, last, err := store.ListJobWorktreeRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	compare("full", want, refs)
	// The rows read are exactly the old prefilter's candidates, so the cursor
	// lands where the pre-index statement left it (#2942 review r4).
	var baseLast int64
	if err := store.db.QueryRowContext(context.Background(),
		`SELECT max(rowid) FROM jobs WHERE payload LIKE '%worktree_path%'`).Scan(&baseLast); err != nil {
		t.Fatal(err)
	}
	if last != baseLast {
		t.Errorf("full read cursor %d, pre-index statement cursor %d", last, baseLast)
	}
	// The incremental read plans differently (rowid seek), so it gets the
	// same check over rows inserted after the full read.
	added := map[string]string{}
	for i := 300; i < 400; i++ {
		if id, path, ok := generate(i); ok {
			added[id] = path
		}
	}
	refs, _, err = store.ListJobWorktreeRefsAfter(context.Background(), last)
	if err != nil {
		t.Fatal(err)
	}
	compare("incremental", added, refs)
}

// The #2942 review's shapes, pinned: each is a payload where SQLite's answer
// differs from encoding/json's, so each must take the encoding/json path.
func TestListJobWorktreeRefsDefersSQLiteMisreadsToEncodingJSON2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	cases := map[string]string{
		"escaped-duplicate": `{"worktree_path":"/w/first","\u0077orktree_path":"/w/last"}`,
		"nul-in-key":        `{"worktree_path\u0000evil":"/w/other"}`,
		"raw-nul-trailer":   `{"worktree_path":"/w/a"}` + "\x00junk",
		"raw-nul-duplicate": `{"worktree_path":"/w/a"` + "\x00" + `,"worktree_path":"/w/b"}`,
		// The old LIKE's '_' wildcard admitted this row through the prompt.
		"like-wildcard-only": `{"prompt":"worktree-path","\u0077orktree_path":"/w/owner"}`,
	}
	for id, payload := range cases {
		insertWorktreeRefJob(t, store, id, "running", payload)
	}
	got := refsByID(t, store)
	for id, payload := range cases {
		var decoded struct {
			WorktreePath string `json:"worktree_path"`
		}
		want := ""
		if json.Unmarshal([]byte(payload), &decoded) == nil {
			want = decoded.WorktreePath
		}
		if got[id].WorktreePath != want {
			t.Errorf("%s: store path %q, encoding/json path %q", id, got[id].WorktreePath, want)
		}
	}
}

// #2942 review: the full read must walk the covering hint index, and an
// incremental read must seek past its cursor instead of walking every
// historical index entry.
func TestListJobWorktreeRefsPlans2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	// The r2 review's shape: a large history with a few hints, analyzed, so
	// the planner has the statistics that made it prefer the hint index.
	if _, err := store.db.ExecContext(context.Background(), `
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 40000)
INSERT INTO jobs (id, agent, type, state, payload, created_at, updated_at)
SELECT 'plan-' || i, 'a', 'review', 'succeeded',
	CASE WHEN i % 100 = 0 THEN '{"worktree_path":"/w/' || i || '"}' ELSE '{"prompt":"x"}' END,
	'2026-09-01 00:00:00', '2026-09-02 00:00:00'
FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(context.Background(), `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if plan := explainPlan(t, store, listJobWorktreeRefsFullSQL, int64(math.MinInt64)); !strings.Contains(plan, "idx_jobs_worktree_ref_hint") {
		t.Errorf("full read does not use the hint index:\n%s", plan)
	}
	var last int64
	if err := store.db.QueryRowContext(context.Background(), `SELECT max(rowid) FROM jobs`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	if plan := explainPlan(t, store, listJobWorktreeRefsAfterSQL, last); !strings.Contains(plan, "INTEGER PRIMARY KEY (rowid>?)") {
		t.Errorf("incremental read does not seek by rowid:\n%s", plan)
	}
	// #2942 review r3: the incremental read must not compute the hint for
	// fresh rows; its json_* calls cost 2.4 s on 500 large payloads.
	if call := bytecodeCall(t, store, "json_", listJobWorktreeRefsAfterSQL, last); call != "" {
		t.Fatalf("incremental read computes the hint column: bytecode calls %q", call)
	}
	// #2942 review r4: a transition must not evaluate the hint. The index
	// covers state and updated_at, so a VIRTUAL hint was evaluated twice per
	// transition (1.38 s against 93 ms for 100 large payloads). The statement
	// writes updated_at alone: it takes the same index maintenance as a state
	// write, which tests may not issue directly (the lifecycle seam guard).
	if call := bytecodeCall(t, store, "json_", `UPDATE jobs SET updated_at = ? WHERE id = ?`,
		"2026-09-03 00:00:00", "plan-100"); call != "" {
		t.Fatalf("a transition evaluates the hint column: bytecode calls %q", call)
	}
}

// bytecodeCall returns the first cell of EXPLAIN query's bytecode that
// contains fn, or "" when none does.
func bytecodeCall(t *testing.T, store *Store, fn, query string, args ...any) string {
	t.Helper()
	rows, err := store.db.QueryContext(context.Background(), "EXPLAIN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		cells := make([]sql.NullString, len(columns))
		targets := make([]any, len(cells))
		for i := range cells {
			targets[i] = &cells[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		for _, cell := range cells {
			if strings.Contains(cell.String, fn) {
				return cell.String
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ""
}

// #2942 review r4: with a path on every row and large payloads, ANALYZE led
// the planner to scan jobs for the full read (6.36 s against 1.12 ms).
func TestListJobWorktreeRefsDenseFullReadUsesHintIndex2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	if _, err := store.db.ExecContext(context.Background(), `
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 500)
INSERT INTO jobs (id, agent, type, state, payload, created_at, updated_at)
SELECT 'dense-' || i, 'a', 'review', 'running',
	'{"prompt":"' || printf('%.*c', 16384, 'x') || '","worktree_path":"/w/' || i || '"}',
	'2026-09-01 00:00:00', '2026-09-02 00:00:00'
FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(context.Background(), `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if plan := explainPlan(t, store, listJobWorktreeRefsFullSQL, int64(math.MinInt64)); !strings.Contains(plan, "USING INDEX idx_jobs_worktree_ref_hint") {
		t.Errorf("dense full read does not use the hint index:\n%s", plan)
	}
	if refs := refsByID(t, store); len(refs) != 500 || refs["dense-500"].WorktreePath != "/w/500" {
		t.Errorf("dense full read returned %d refs, dense-500 %+v; want 500 and /w/500", len(refs), refs["dense-500"])
	}
}

// #2942 review r4 (P3): a raw-NUL payload the old prefilter rejected (its key
// only after the NUL, where LIKE stops) is not read: the cursor stays on the
// last candidate, as the pre-index statement left it.
func TestListJobWorktreeRefsSkipsRawNULNonCandidates2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	insertWorktreeRefJob(t, store, "keyed", "running", `{"worktree_path":"/w/k"}`)
	insertWorktreeRefJob(t, store, "nul", "running", `{"prompt":"x"}`+"\x00"+`,"worktree_path":"/w/after"}`)
	var keyed int64
	if err := store.db.QueryRowContext(context.Background(), `SELECT rowid FROM jobs WHERE id = 'keyed'`).Scan(&keyed); err != nil {
		t.Fatal(err)
	}
	refs, last, err := store.ListJobWorktreeRefs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].ID != "keyed" || last != keyed {
		t.Errorf("refs %+v, cursor %d; want only keyed, cursor %d", refs, last, keyed)
	}
}

// #2942 review r3: a row recording an explicit empty path is not a reference,
// but the cursor must still pass it, or every later incremental read visits
// it again. Both the fast-path empty-string hint and a '?' row that decodes to
// an empty path count.
func TestListJobWorktreeRefsCursorPassesEmptyPaths2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	ctx := context.Background()
	insertWorktreeRefJob(t, store, "a", "running", `{"worktree_path":"/w/a"}`)
	var first int64
	if err := store.db.QueryRowContext(ctx, `SELECT max(rowid) FROM jobs`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	// The fast-path empty row goes last: it alone must carry the cursor.
	insertWorktreeRefJob(t, store, "empty-undecided", "running", `{"worktree_path":"/w/x","worktree_path":""}`)
	insertWorktreeRefJob(t, store, "empty", "running", `{"worktree_path":""}`)
	var tail int64
	if err := store.db.QueryRowContext(ctx, `SELECT max(rowid) FROM jobs`).Scan(&tail); err != nil {
		t.Fatal(err)
	}
	refs, last, err := store.ListJobWorktreeRefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].ID != "a" || last != tail {
		t.Errorf("full read: refs %+v, cursor %d; want only a, cursor %d", refs, last, tail)
	}
	refs, last, err = store.ListJobWorktreeRefsAfter(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 0 || last != tail {
		t.Errorf("incremental read: refs %+v, cursor %d; want none, cursor %d", refs, last, tail)
	}
}

// A job gets its worktree path at dispatch, after insert: the indexed column
// must follow the update, or the guard loses sight of a live co-owner.
func TestListJobWorktreeRefsSeesAPathSetAfterInsert2913(t *testing.T) {
	store := openStoreOperationsTestStore(t)
	insertWorktreeRefJob(t, store, "late", "queued", `{"prompt":"x"}`)
	if _, ok := refsByID(t, store)["late"]; ok {
		t.Fatal("a job without a path was returned")
	}
	for _, step := range []struct{ label, payload, want string }{
		{"dispatch", `{"prompt":"x","worktree_path":"/w/late"}`, "/w/late"},
		{"move", `{"prompt":"x","worktree_path":"/w/moved"}`, "/w/moved"},
		{"clear", `{"prompt":"y"}`, ""},
	} {
		if _, err := store.db.ExecContext(context.Background(),
			`UPDATE jobs SET payload = ? WHERE id = 'late'`, step.payload); err != nil {
			t.Fatal(err)
		}
		if got := refsByID(t, store)["late"]; got.WorktreePath != step.want {
			t.Fatalf("after %s the store returned %+v, want path %q", step.label, got, step.want)
		}
	}
	// INSERT OR REPLACE deletes and reinserts, so the insert trigger writes it.
	if _, err := store.db.ExecContext(context.Background(),
		`INSERT OR REPLACE INTO jobs (id, agent, type, state, payload, created_at, updated_at)
		 VALUES ('late', 'a', 'review', 'running', '{"worktree_path":"/w/replaced"}', '2026-09-01 00:00:00', '2026-09-02 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if got := refsByID(t, store)["late"]; got.WorktreePath != "/w/replaced" {
		t.Fatalf("after replace the store returned %+v, want path /w/replaced", got)
	}
}
