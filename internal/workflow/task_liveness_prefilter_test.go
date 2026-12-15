package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"

	"github.com/gitmoot/gitmoot/internal/db"
)

// TestTaskPayloadNeedlesCoverEveryMatchingPayload is the prefilter's safety
// property (#3073, #3213): whenever jobMatchesTask accepts a payload, the
// payload text written by encoding/json.Marshal — and after a SQLite json_set
// round trip updating another field — contains one of taskPayloadNeedles,
// however the stored value is padded. A miss would hide a live job and let its
// task be retired.
func TestTaskPayloadNeedlesCoverEveryMatchingPayload(t *testing.T) {
	rawDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()

	alphabet := []rune("ab-_/.:#09<>&\"\\'é漢\u2028\u2029\t ")
	padding := []string{"", " ", "\t", " \n"}
	random := rand.New(rand.NewSource(3073))
	value := func() string {
		var b strings.Builder
		for n := 1 + random.Intn(12); n > 0; n-- {
			b.WriteRune(alphabet[random.Intn(len(alphabet))])
		}
		return strings.TrimSpace(b.String())
	}
	marshalPayload := func(p JobPayload) string {
		encoded, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	encoders := map[string]func(JobPayload) string{
		"json.Marshal": marshalPayload,
		"json_set": func(p JobPayload) string {
			var rewritten string
			if err := rawDB.QueryRow(`SELECT json_set(?, '$.admitted_review_requester', 'lead')`, marshalPayload(p)).Scan(&rewritten); err != nil {
				t.Fatal(err)
			}
			return rewritten
		},
	}
	checked := 0
	for i := 0; i < 400; i++ {
		id, branch := value(), value()
		if id == "" || branch == "" {
			continue
		}
		task := db.Task{ID: id, RepoFullName: "owner/repo", Branch: branch}
		needles := taskPayloadNeedles(task)
		pad := padding[random.Intn(len(padding))]
		for _, payload := range []JobPayload{
			{Repo: "owner/repo", TaskID: pad + id + pad},
			{Repo: "owner/repo", Branch: pad + branch + pad},
		} {
			if !jobMatchesTask(payload, task) {
				t.Fatalf("seed payload %+v does not match task %+v", payload, task)
			}
			for name, encode := range encoders {
				text := encode(payload)
				found := false
				for _, needle := range needles {
					if strings.Contains(text, needle) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("%s payload %q matches task %+v but contains none of %q", name, text, task, needles)
				}
				checked++
			}
		}
	}
	if checked < 1000 {
		t.Fatalf("checked only %d payloads; the generator lost its coverage", checked)
	}
}

// TestFindLiveTaskJobFindsEscapedTaskIdentity runs the prefilter through the
// store: a task whose id and branch hold characters JSON escapes is still
// found, and a job of the same repo naming neither is not returned.
func TestFindLiveTaskJobFindsEscapedTaskIdentity(t *testing.T) {
	ctx := context.Background()
	store := openEngineStore(t)
	task := db.Task{ID: `task<&>"1`, RepoFullName: "owner/repo", Branch: "feature/é\u2028x"}
	for _, seed := range []struct {
		id      string
		payload JobPayload
	}{
		{id: "a-other", payload: JobPayload{Repo: "owner/repo", Branch: "feature/other", TaskID: "task-2"}},
		{id: "b-by-id", payload: JobPayload{Repo: "owner/repo", Branch: "feature/other", TaskID: " " + task.ID}},
		{id: "c-by-branch", payload: JobPayload{Repo: "owner/repo", Branch: task.Branch}},
	} {
		encoded, err := json.Marshal(seed.payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateJob(ctx, db.Job{ID: seed.id, Type: "implement", State: string(JobQueued), Payload: string(encoded)}); err != nil {
			t.Fatalf("CreateJob(%s): %v", seed.id, err)
		}
	}
	got, live, err := FindLiveTaskJob(ctx, store, task)
	if err != nil || !live || got.ID != "b-by-id" {
		t.Fatalf("FindLiveTaskJob = %q live=%v err=%v; want b-by-id", got.ID, live, err)
	}
	if _, live, err := FindLiveTaskJob(ctx, store, db.Task{ID: "task-2-missing", RepoFullName: "owner/repo"}); err != nil || live {
		t.Fatalf("a task no payload names was found live (err %v)", err)
	}
	branchOnly := db.Task{RepoFullName: "owner/repo", Branch: task.Branch}
	if got, live, err := FindLiveTaskJob(ctx, store, branchOnly); err != nil || !live || got.ID != "c-by-branch" {
		t.Fatalf("FindLiveTaskJob(branch) = %q live=%v err=%v; want c-by-branch", got.ID, live, err)
	}
}
