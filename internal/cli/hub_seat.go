package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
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
	handle("GET /v1/org/chart", func(ctx context.Context, caller hub.Caller, _ config.OrgConfig, _ *http.Request) (int, any, error) {
		shared, err := loadOrgSharedState(ctx, paths, store, time.Now().UTC())
		if err != nil {
			return http.StatusInternalServerError, nil, errors.New("org state unavailable")
		}
		rows, err := buildOrgStatusRows(ctx, &shared, herdrOrgLiveSource, "chart", false)
		if err != nil {
			return http.StatusBadGateway, nil, errors.New("live agent state unavailable")
		}
		// The structure and state are for every role. What another role is
		// working on, and where, can name repositories the caller may not see.
		for i := range rows {
			if rows[i].Role != caller.Role {
				rows[i].Pane, rows[i].LastCommand, rows[i].ProviderDetail = "", "", ""
				rows[i].ProviderWait, rows[i].ProviderResetUnixMS = "", 0
				rows[i].FlagReason, rows[i].UndeliveredAlerts = "", nil
			}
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
		out, status, err := loadHubCampaign(ctx, store, org, caller.Role, label)
		if err != nil {
			return status, nil, err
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
		// A line that starts with [name is how the hub machine writes control
		// records (directives, review receipts), which are trusted for the
		// machine they come from. None is taken from remote.
		if hubControlLine.MatchString(input.Body) {
			return http.StatusForbidden, nil, errors.New("a note added through the hub may not have a line that starts with [ and a letter: such lines are control records")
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
		// A role adds only where it can read. The store reopens a finished
		// campaign on any new note, and that is for the hub machine to decide.
		// Its status is read apart: a campaign with entries the role may not
		// read is returned without one.
		if _, status, err := loadHubCampaign(ctx, store, org, caller.Role, label); err != nil {
			return status, nil, err
		}
		if meta, err := store.GetWorkflowMeta(ctx, label); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return http.StatusInternalServerError, nil, errors.New("campaign unavailable")
		} else if db.IsTerminalWorkflowStatus(meta.Status) {
			return http.StatusConflict, nil, fmt.Errorf("campaign %q is %s; it is reopened on the hub machine", label, meta.Status)
		}
		if err := store.RecordHubWrite(ctx, caller.Machine.ID, caller.Role, "note.add", label+" "+repo.FullName(), time.Now().UTC()); err != nil {
			return http.StatusInternalServerError, nil, errors.New("could not record the hub write; no note was saved")
		}
		note, err := addCampaignNote(ctx, store,
			db.WorkflowNote{WorkflowID: label, Author: caller.Role, Body: input.Body, Repo: repo.FullName()},
			db.WorkflowMeta{WorkflowID: label})
		if err != nil {
			return http.StatusInternalServerError, nil, errors.New("note not saved")
		}
		return http.StatusCreated, campaignNoteAddJSON{Note: newCampaignNoteJSON(note)}, nil
	})
}

var hubControlLine = regexp.MustCompile(`(?m)^\s*\[\s*[A-Za-z]`)

// loadHubCampaign returns the part of a campaign role may read. One that holds
// nothing for the role is reported as not found, whether it is empty or not;
// its own org campaign always exists for it.
func loadHubCampaign(ctx context.Context, store *db.Store, org config.OrgConfig, roleName, label string) (hubCampaign, int, error) {
	notFound := fmt.Errorf("campaign %q not found, or it holds nothing role %s may read", label, roleName)
	if exists, err := store.WorkflowExists(ctx, label); err != nil {
		return hubCampaign{}, http.StatusInternalServerError, errors.New("campaign unavailable")
	} else if !exists {
		return hubCampaign{}, http.StatusNotFound, notFound
	}
	// Every entry is loaded: a limit counts readable ones.
	data, err := workflowShowLoader(ctx, store, label, 0)
	if err != nil {
		return hubCampaign{}, http.StatusInternalServerError, errors.New("campaign unavailable")
	}
	out := hubVisibleCampaign(org, roleName, data)
	if len(out.Campaign.Entries) == 0 && label != "org/"+roleName {
		return hubCampaign{}, http.StatusNotFound, notFound
	}
	return out, http.StatusOK, nil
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
// quotes the latest note; that quote is left out. The description can come
// from the first note, so it and the status are given only when nothing is
// hidden. The coordinator's pane, session and directory describe the hub
// machine and are never given.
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
		summary.CacheReadTokens += job.CacheReadTokens
		summary.CacheWriteTokens += job.CacheWriteTokens
		summary.LastAt = max(summary.LastAt, job.UpdatedAt)
		switch job.State {
		case string(workflowpkg.JobQueued):
			summary.Queued++
		case string(workflowpkg.JobRunning):
			summary.Running++
		case string(workflowpkg.JobSucceeded):
			summary.Succeeded++
		case string(workflowpkg.JobFailed):
			summary.Failed++
			summary.LastFailureAt = max(summary.LastFailureAt, job.UpdatedAt)
		case string(workflowpkg.JobBlocked):
			summary.Blocked++
			summary.LastFailureAt = max(summary.LastFailureAt, job.UpdatedAt)
		case string(workflowpkg.JobCancelled):
			summary.Cancelled++
		}
	}
	for _, note := range data.notes {
		if hubNoteVisible(org, roleName, note) {
			notes = append(notes, note)
			if note.CreatedAt >= summary.LastNoteAt {
				summary.LastNoteAt, summary.LastAuthor = note.CreatedAt, note.Author
			}
		}
	}
	summary.LastAt = max(summary.LastAt, summary.LastNoteAt)
	entries := mergeWorkflowTimeline(jobs, notes)
	summary.JobCount, summary.NoteCount = len(jobs), len(notes)
	if len(entries) > 0 {
		summary.FirstAt = entries[0].CreatedAt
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
