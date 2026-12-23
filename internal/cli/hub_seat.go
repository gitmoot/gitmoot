package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/hub"
	workflowpkg "github.com/gitmoot/gitmoot/internal/workflow"
)

type hubOrgChart struct {
	Roles    []orgStatusOutput `json:"roles"`
	Warnings []string          `json:"warnings,omitempty"`
}

type hubCampaign struct {
	Campaign workflowShowJSON `json:"campaign"`
	// Hidden counts the campaign's entries the caller's role may not read.
	Hidden int `json:"hidden,omitempty"`
}

type hubNoteInput struct {
	Campaign string `json:"campaign"`
	Body     string `json:"body"`
	Repo     string `json:"repo"`
	Author   string `json:"author,omitempty"`
}

// registerHubSeatEndpoints adds what a seat without access to the org database
// needs besides messages and reviews (#3278):
//
//	GET  /v1/org/chart                              org chart
//	GET  /v1/reviews/status?repo=OWNER/REPO&pr=N    review status
//	GET  /v1/campaigns?label=LABEL&limit=N          campaign show
//	GET  /v1/notes/{id}                             note show
//	POST /v1/notes {"campaign","body","repo"}       note add
//
// A note or run is served only to a role that may read it: see hubNoteVisible.
func registerHubSeatEndpoints(handle func(string, hubHandler), home string, paths config.Paths, store *db.Store) {
	handle("GET /v1/org/chart", func(ctx context.Context, _ hub.Caller, _ config.OrgConfig, _ *http.Request) (int, any, error) {
		shared, err := loadOrgSharedState(ctx, paths, store, time.Now().UTC())
		if err != nil {
			return http.StatusInternalServerError, nil, errors.New("org state unavailable")
		}
		rows, err := buildOrgStatusRows(ctx, &shared, herdrOrgLiveSource, "chart", false)
		if err != nil {
			return http.StatusBadGateway, nil, errors.New("live agent state unavailable")
		}
		return http.StatusOK, hubOrgChart{Roles: rows, Warnings: shared.Warnings}, nil
	})
	handle("GET /v1/reviews/status", func(ctx context.Context, caller hub.Caller, org config.OrgConfig, r *http.Request) (int, any, error) {
		repo, err := github.ParseRepository(r.URL.Query().Get("repo"))
		pr, prErr := strconv.Atoi(r.URL.Query().Get("pr"))
		if err != nil || prErr != nil || pr <= 0 {
			return http.StatusBadRequest, nil, errors.New("repo OWNER/REPO and pr > 0 are required")
		}
		if status, err := hubRequireScope(org, caller.Role, repo.FullName()); err != nil {
			return status, nil, err
		}
		output, err := loadReviewStatus(ctx, home, store, repo.FullName(), pr)
		if err != nil {
			return http.StatusInternalServerError, nil, errors.New("review status unavailable")
		}
		return http.StatusOK, output, nil
	})
	// The label is a query parameter: it holds slashes.
	handle("GET /v1/campaigns", func(ctx context.Context, caller hub.Caller, org config.OrgConfig, r *http.Request) (int, any, error) {
		label := strings.TrimSpace(r.URL.Query().Get("label"))
		if err := workflowpkg.ValidateWorkflowID(label); err != nil {
			return http.StatusBadRequest, nil, err
		}
		limit, err := strconv.Atoi(firstNonEmpty(r.URL.Query().Get("limit"), "100"))
		if err != nil || limit < 0 {
			return http.StatusBadRequest, nil, errors.New("limit must be 0 or more")
		}
		notFound := fmt.Errorf("campaign %q not found, or it holds nothing role %s may read", label, caller.Role)
		if exists, err := store.WorkflowExists(ctx, label); err != nil {
			return http.StatusInternalServerError, nil, errors.New("campaign unavailable")
		} else if !exists {
			return http.StatusNotFound, nil, notFound
		}
		// Every entry is loaded, because the limit counts readable ones.
		data, err := workflowShowLoader(ctx, store, label, 0)
		if err != nil {
			return http.StatusInternalServerError, nil, errors.New("campaign unavailable")
		}
		out := hubVisibleCampaign(org, caller.Role, data)
		if len(out.Campaign.Entries) == 0 && out.Hidden > 0 {
			return http.StatusNotFound, nil, notFound
		}
		if limit > 0 && len(out.Campaign.Entries) > limit {
			out.Campaign.Entries = out.Campaign.Entries[len(out.Campaign.Entries)-limit:]
			out.Campaign.Truncated = true
		}
		return http.StatusOK, out, nil
	})
	handle("GET /v1/notes/{id}", func(ctx context.Context, caller hub.Caller, org config.OrgConfig, r *http.Request) (int, any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			return http.StatusBadRequest, nil, errors.New("note id must be a positive number")
		}
		note, err := store.GetWorkflowNote(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return http.StatusInternalServerError, nil, errors.New("note unavailable")
		}
		if err != nil || !hubNoteVisible(org, caller.Role, note) {
			return http.StatusNotFound, nil, fmt.Errorf("note %d not found or not visible to this role", id)
		}
		return http.StatusOK, newCampaignNoteJSON(note), nil
	})
	handle("POST /v1/notes", func(ctx context.Context, caller hub.Caller, org config.OrgConfig, r *http.Request) (int, any, error) {
		var input hubNoteInput
		if err := decodeHubBody(r, &input); err != nil {
			return http.StatusBadRequest, nil, err
		}
		label := strings.TrimSpace(input.Campaign)
		if err := workflowpkg.ValidateWorkflowID(label); err != nil {
			return http.StatusBadRequest, nil, err
		}
		if input.Body == "" || len(input.Body) > workflowNoteBodyMax {
			return http.StatusBadRequest, nil, fmt.Errorf("body must be non-empty and at most %d bytes", workflowNoteBodyMax)
		}
		if input.Author != "" && input.Author != caller.Role {
			return http.StatusForbidden, nil, fmt.Errorf("a note from this machine is written by role %s, not %q", caller.Role, input.Author)
		}
		// Required: a note without a repository is read as a note about every
		// repository, which no scoped role may write.
		repo, err := github.ParseRepository(input.Repo)
		if err != nil {
			return http.StatusBadRequest, nil, errors.New("a repo OWNER/REPO is required (note add --repo)")
		}
		if status, err := hubRequireScope(org, caller.Role, repo.FullName()); err != nil {
			return status, nil, err
		}
		if err := store.RecordHubWrite(ctx, caller.Machine.ID, caller.Role, "note.add", label+" "+repo.FullName(), time.Now().UTC()); err != nil {
			return http.StatusInternalServerError, nil, errors.New("could not record the hub write; no note was saved")
		}
		note, err := addCampaignNote(ctx, store,
			db.WorkflowNote{WorkflowID: label, Author: caller.Role, Body: input.Body, Repo: repo.FullName()},
			db.WorkflowMeta{WorkflowID: label, Author: caller.Role})
		if errors.Is(err, errCampaignNotRegistered) {
			return http.StatusNotFound, nil, err
		}
		if err != nil {
			return http.StatusInternalServerError, nil, errors.New("note not saved")
		}
		return http.StatusCreated, campaignNoteAddJSON{Note: newCampaignNoteJSON(note)}, nil
	})
}

// hubNoteVisible says whether role may read note through the hub: its own
// notes, those on its own org campaign, and those bound to a repository in its
// scope. A note bound to no repository can be about any of them, so it stays
// on the hub machine.
func hubNoteVisible(org config.OrgConfig, roleName string, note db.WorkflowNote) bool {
	if note.Author == roleName || note.WorkflowID == "org/"+roleName {
		return true
	}
	return hubRepoInScope(org, roleName, note.Repo)
}

func hubRepoInScope(org config.OrgConfig, roleName, repo string) bool {
	if strings.TrimSpace(repo) == "" {
		return false
	}
	_, err := hubRequireScope(org, roleName, repo)
	return err == nil
}

// hubVisibleCampaign is campaign show's output limited to the entries role may
// read. The summary is rebuilt from those entries, because the stored one
// quotes the latest note. The description can come from the first note, so it
// and the status are given only when nothing is hidden. The coordinator's
// pane, session and directory describe the hub machine and are never given.
func hubVisibleCampaign(org config.OrgConfig, roleName string, data workflowShowData) hubCampaign {
	var jobs []db.Job
	var notes []db.WorkflowNote
	summary := db.WorkflowSummary{WorkflowID: data.summary.WorkflowID}
	for _, job := range data.jobs {
		if !hubRepoInScope(org, roleName, job.Repo) {
			continue
		}
		jobs = append(jobs, job)
		summary.InputTokens += job.InputTokens
		summary.OutputTokens += job.OutputTokens
	}
	for _, note := range data.notes {
		if hubNoteVisible(org, roleName, note) {
			notes = append(notes, note)
		}
	}
	entries := mergeWorkflowTimeline(jobs, notes)
	summary.JobCount, summary.NoteCount = len(jobs), len(notes)
	if len(entries) > 0 {
		summary.FirstAt, summary.LastAt = entries[0].CreatedAt, entries[len(entries)-1].CreatedAt
	}
	hidden := len(data.jobs) + len(data.notes) - len(entries)
	meta := db.WorkflowMeta{}
	if hidden == 0 {
		meta.Summary, meta.Description, meta.Status = data.meta.Summary, data.meta.Description, data.meta.Status
	}
	meta.Description = workflowDisplayDescription(summary.WorkflowID, meta.Description)
	return hubCampaign{Hidden: hidden, Campaign: workflowShowJSON{
		Summary: newCampaignSummaryJSON(summary),
		Meta:    campaignMetaJSON{Campaign: summary.WorkflowID, WorkflowMeta: meta},
		Entries: entries,
	}}
}
