package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	dashboard "github.com/gitmoot/gitmoot-dashboard"
)

// The public dashboard (#1623) shows what the types below name, nothing else.
// Every payload it serves is one of them: a value reaches the public listener
// only by being named here, so a field added to the full dashboard stays
// private until someone adds it. Job instructions and answers, org messages,
// campaign names and notes, failure reasons and settings are served on --addr
// only.

var errPublicDashboard = errors.New("dashboard data is not available")

// publicDashboardSource backs the module's change ping, which sends a failing
// cursor's error text to the client; that text can name files on this host.
type publicDashboardSource struct{ *webDataSource }

func (d publicDashboardSource) ChangeCursor(ctx context.Context) (string, error) {
	cursor, err := d.webDataSource.ChangeCursor(ctx)
	if err != nil {
		return "", errPublicDashboard
	}
	return cursor, nil
}

type publicDashboardRun struct {
	ID               string              `json:"id"`
	Title            string              `json:"title"`
	Agent            string              `json:"reviewer,omitempty"`
	Runtime          string              `json:"runtime,omitempty"`
	Repo             string              `json:"repo,omitempty"`
	Kind             string              `json:"kind,omitempty"`
	State            dashboard.NodeState `json:"state"`
	Depth            int                 `json:"depth"`
	Run              string              `json:"root,omitempty"`
	PR               int                 `json:"pr,omitempty"`
	Started          int64               `json:"started,omitempty"`
	Updated          int64               `json:"updated,omitempty"`
	Duration         int64               `json:"duration,omitempty"`
	TokensIn         int                 `json:"tokensIn,omitempty"`
	TokensOut        int                 `json:"tokensOut,omitempty"`
	CacheReadTokens  int                 `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int                 `json:"cacheWriteTokens,omitempty"`
}

type publicDashboardPR struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Repo      string `json:"repo"`
	State     string `json:"state"`
	Agent     string `json:"reviewer,omitempty"`
	PRNumber  int    `json:"pr_number,omitempty"`
	CI        string `json:"ci,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
	AgeS      int64  `json:"age_s"`
}

type publicDashboardReviewer struct {
	Name           string   `json:"name"`
	Runtime        string   `json:"runtime"`
	RepoScope      []string `json:"repoScope,omitempty"`
	JobCount       int      `json:"runCount"`
	RunningCount   int      `json:"runningCount"`
	SucceededCount int      `json:"succeededCount"`
	FailedCount    int      `json:"failedCount"`
	LastActive     int64    `json:"lastActive,omitempty"`
}

// publicDashboardOverview has no needs_you (failure reasons and coordinator
// notes) and no campaigns; the page renders a missing list as an empty one.
type publicDashboardOverview struct {
	Activity struct {
		Queued int `json:"queued"`
	} `json:"activity"`
	Today struct {
		Completed        int     `json:"completed"`
		Failed           int     `json:"failed"`
		Cancelled        int     `json:"cancelled"`
		TokensIn         int     `json:"tokens_in"`
		TokensOut        int     `json:"tokens_out"`
		CacheReadTokens  int     `json:"cache_read_tokens"`
		CacheWriteTokens int     `json:"cache_write_tokens"`
		PerHour          [24]int `json:"per_hour"`
		Notable          []struct {
			Agent    string `json:"reviewer"`
			Title    string `json:"title"`
			Outcome  string `json:"outcome"`
			ElapsedS int64  `json:"elapsed_s"`
			AgeS     int64  `json:"age_s"`
		} `json:"notable"`
	} `json:"today"`
	Fleet []struct {
		Agent     string `json:"reviewer"`
		Runtime   string `json:"runtime"`
		Running   bool   `json:"running"`
		JobsToday int    `json:"runs_today"`
	} `json:"fleet"`
}

type publicDashboardCharts struct {
	Days []struct {
		Date             string `json:"date"`
		Succeeded        int    `json:"succeeded"`
		Failed           int    `json:"failed"`
		Cancelled        int    `json:"cancelled"`
		Blocked          int    `json:"blocked"`
		Queued           int    `json:"queued"`
		Running          int    `json:"running"`
		TokensIn         int    `json:"tokensIn"`
		TokensOut        int    `json:"tokensOut"`
		CacheReadTokens  int    `json:"cacheReadTokens"`
		CacheWriteTokens int    `json:"cacheWriteTokens"`
	} `json:"days"`
	Agents []struct {
		Name      string `json:"name"`
		Runtime   string `json:"runtime,omitempty"`
		Jobs      int    `json:"runs"`
		TokensOut int    `json:"tokensOut,omitempty"`
	} `json:"reviewers"`
	Repos []struct {
		Repo string `json:"repo"`
		Jobs int    `json:"runs"`
	} `json:"repos"`
	Totals struct {
		Jobs             int `json:"runs"`
		Succeeded        int `json:"succeeded"`
		Failed           int `json:"failed"`
		TokensIn         int `json:"tokensIn"`
		TokensOut        int `json:"tokensOut"`
		CacheReadTokens  int `json:"cacheReadTokens"`
		CacheWriteTokens int `json:"cacheWriteTokens"`
		ActiveAgents     int `json:"activeReviewers"`
	} `json:"totals"`
}

// newPublicDashboardHandler serves the public subset of the full dashboard
// handler. Any other API or Comms path is a 404, including routes added later.
func newPublicDashboardHandler(ds *webDataSource) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/runs", publicDashboardJSON[[]publicDashboardRun](ds.handleJobs))
	mux.HandleFunc("GET /api/prs", publicDashboardJSON[[]publicDashboardPR](ds.handleTasks))
	mux.HandleFunc("GET /api/reviewers", publicDashboardJSON[[]publicDashboardReviewer](ds.handleAgents))
	mux.HandleFunc("GET /api/overview", publicDashboardJSON[publicDashboardOverview](ds.handleOverview))
	mux.HandleFunc("GET /api/charts", publicDashboardJSON[publicDashboardCharts](ds.handleCharts))
	mux.HandleFunc("/api/", http.NotFound)
	mux.HandleFunc("/comms", http.NotFound)
	mux.HandleFunc("/comms/", http.NotFound)
	// The module page and its assets carry no data. /api/events is its change
	// ping: event counters only.
	module := dashboard.Serve(publicDashboardSource{ds})
	mux.Handle("GET /api/events", module)
	mux.Handle("/", module)
	return mux
}

// dashboardBodyCapture keeps the full handler's body by reference, so an
// unchanged cached body is recognizable without comparing its bytes. A handler
// that writes in parts is only reduced again each time. A handler behind it must
// not write from a buffer it uses again: the kept body would change with it.
type dashboardBodyCapture struct {
	header http.Header
	status int
	body   []byte
}

func (c *dashboardBodyCapture) Header() http.Header { return c.header }

func (c *dashboardBodyCapture) WriteHeader(status int) { c.status = status }

func (c *dashboardBodyCapture) Write(body []byte) (int, error) {
	if c.body == nil {
		c.body = body
	} else {
		c.body = append(c.body[:len(c.body):len(c.body)], body...)
	}
	return len(body), nil
}

// publicDashboardJSON answers with the full handler's payload reduced to T.
// The last reduction is kept: the full handlers return the same cached bytes
// until the data changes, and /api/runs is tens of megabytes.
func publicDashboardJSON[T any](full http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	var source, reduced []byte
	return func(w http.ResponseWriter, r *http.Request) {
		capture := &dashboardBodyCapture{header: http.Header{}, status: http.StatusOK}
		full(capture, r)
		if capture.status != http.StatusOK {
			// The full handler's error text can name files and settings.
			http.Error(w, errPublicDashboard.Error(), http.StatusInternalServerError)
			return
		}
		mu.Lock()
		if len(source) == 0 || len(source) != len(capture.body) || &source[0] != &capture.body[0] {
			var public T
			err := json.Unmarshal(capture.body, &public)
			var body []byte
			if err == nil {
				body, err = marshalDashboardJSON(public)
			}
			if err != nil {
				mu.Unlock()
				http.Error(w, errPublicDashboard.Error(), http.StatusInternalServerError)
				return
			}
			source, reduced = capture.body, body
		}
		body := reduced
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(body)
	}
}
