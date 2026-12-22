//go:build e2e

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
	"github.com/gitmoot/gitmoot/internal/runtime"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// Provider-loss texts measured on failed AnySandbox reviews in the 24h Lizard
// trial (#3132).
const (
	providerLossStreamDrop = `read envd Start stream: stream error: stream ID 69; INTERNAL_ERROR; received from peer`
	providerLossTerminated = `envd Start terminal error: {"error":{"code":"unavailable","message":"lizard: unavailable: terminated"}}`
)

// providerLost is the error the remote backend returns for a command whose
// own stream the provider lost: the envd loss, marked as the command's.
func providerLost(reason string, err error) error {
	return &execbackend.CommandLostError{Reason: reason, Err: helperLost(reason, err)}
}

// providerOutputLost is the error the remote backend returns for a command that
// finished after a reattach and whose output copy could not be read (#3262).
func providerOutputLost() error {
	return &execbackend.CommandLostError{Reason: execbackend.CommandLostOutput,
		Err: fmt.Errorf("%w; reading the sandbox's copy of its output failed: %w", &e2b.StreamGapError{PID: 42, Gaps: 1},
			helperLost(e2b.ProviderLostStreamDropped, errors.New(providerLossStreamDrop)))}
}

// helperLost is an envd provider loss the backend did not mark as the
// requested command's (#3141).
func helperLost(reason string, err error) error {
	return &e2b.ProviderLostError{Reason: reason, Err: err}
}

// providerLossBackend is a fake remote provider whose sandboxes provision and
// sync, and whose agent command (the reviewer's script) fails with the n-th
// configured error: the stream of a review that was running when the
// provider lost it. Every other command succeeds.
type providerLossBackend struct {
	mu         sync.Mutex
	agentErrs  []error
	agentRuns  int
	provisions int
}

func (*providerLossBackend) Name() execbackend.Backend { return execbackend.Remote }

func (b *providerLossBackend) Provision(_ context.Context, scope execbackend.JobScope) (*execbackend.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.provisions++
	return &execbackend.Instance{
		ID: fmt.Sprintf("sbx-%d", b.provisions), JobID: scope.JobID, LifecycleGeneration: scope.LifecycleGeneration,
		Workspace: "/home/user/workspace",
	}, nil
}

func (*providerLossBackend) Attach(context.Context, string) (*execbackend.Instance, error) {
	return nil, errors.New("unexpected Attach")
}

func (*providerLossBackend) SyncIn(context.Context, *execbackend.Instance, execbackend.Materials) error {
	return nil
}

type providerLossStream struct {
	result execbackend.ExecResult
	err    error
}

func (s providerLossStream) Wait() (execbackend.ExecResult, error) { return s.result, s.err }

func (b *providerLossBackend) Exec(_ context.Context, _ *execbackend.Instance, command execbackend.Command) (execbackend.Stream, error) {
	result := execbackend.ExecResult{Command: command.Name, Args: command.Args}
	if !strings.Contains(strings.Join(append([]string{command.Name}, command.Args...), " "), "gitmoot_result") {
		return providerLossStream{result: result}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.agentRuns++
	if b.agentRuns > len(b.agentErrs) {
		return nil, fmt.Errorf("unexpected agent run %d", b.agentRuns)
	}
	return providerLossStream{result: result, err: b.agentErrs[b.agentRuns-1]}, nil
}

// InstallInstanceFile accepts the prior-verdict list and any other file a
// remote review installs into its sandbox.
func (*providerLossBackend) InstallInstanceFile(_ context.Context, instance *execbackend.Instance, name string, _ io.Reader, _ os.FileMode) (string, error) {
	return instance.Workspace + "/../" + name, nil
}

func (*providerLossBackend) InstallCredentialMaterial(context.Context, *execbackend.Instance, execbackend.CredentialMaterial) error {
	return nil
}

func (*providerLossBackend) Cancel(context.Context, *execbackend.Instance) error  { return nil }
func (*providerLossBackend) Destroy(context.Context, *execbackend.Instance) error { return nil }

// newProviderLossFixture is a review of owner/repo routed to AnySandbox
// preferring Lizard, as the trial routed efm, whose provider fails its agent
// runs with errs in order. It records the provider view of every provision.
func newProviderLossFixture(t *testing.T, errs ...error) (*producerReviewFixture, *providerLossBackend) {
	t.Helper()
	f := newRouterPreferFixture(t)
	backend := &providerLossBackend{agentErrs: errs}
	f.worker.ExecutionBackendFactory = func(name execbackend.Backend, cfg config.RemoteExecConfig) (execbackend.ExecutionBackend, error) {
		f.backends = append(f.backends, name)
		f.views = append(f.views, cfg)
		return backend, nil
	}
	return f, backend
}

func (f *producerReviewFixture) runAndReload(t *testing.T) (state string, generation int64, payload workflow.JobPayload) {
	t.Helper()
	f.run(t)
	job, err := f.store.GetJob(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.job = job
	payload, err = daemonJobPayload(job)
	if err != nil {
		t.Fatal(err)
	}
	return job.State, job.LifecycleGeneration, payload
}

// #3132 acceptance: an AnySandbox review whose stream drops mid-run is
// requeued once, as a new lifecycle generation pinned to E2B; remote
// admission grants that generation its cloud attempt and the next provision
// is E2B, with no router preference. A second drop, on E2B, fails the job.
func TestAnySandboxReviewStreamDropRequeuesOnceOnE2B3132(t *testing.T) {
	drop := providerLost(e2b.ProviderLostStreamDropped, errors.New(providerLossStreamDrop))
	f, backend := newProviderLossFixture(t, drop, drop)

	state, generation, payload := f.runAndReload(t)
	if state != string(workflow.JobQueued) || generation != 1 {
		t.Fatalf("after the AnySandbox drop: state=%s generation=%d; want queued at generation 1", state, generation)
	}
	if payload.ExecProviderFallback != config.RemoteExecProviderE2B || payload.ExecProvider != "" || payload.ExecRouterPrefer != "" {
		t.Fatalf("requeued payload fallback=%q provider=%q router_prefer=%q; want pinned to e2b without a preference",
			payload.ExecProviderFallback, payload.ExecProvider, payload.ExecRouterPrefer)
	}
	_, _, events := f.jobAndEvents(t)
	if fallbacks := eventsOfKind(events, remoteReviewProviderFallbackEventKind); len(fallbacks) != 1 ||
		!strings.HasPrefix(fallbacks[0].Message, "lifecycle_generation=1; ") || !strings.Contains(fallbacks[0].Message, "anysandbox (router_prefer=lizard)") {
		t.Fatalf("%s events = %+v; want one naming anysandbox and lifecycle_generation=1", remoteReviewProviderFallbackEventKind, fallbacks)
	}
	if hasJobEvent(events, string(workflow.JobFailed)) {
		t.Fatalf("the requeued review recorded a failure: %+v", events)
	}
	// The substituted backend bypasses the cost ledger, so record the cloud
	// attempt the first lifecycle consumed, as production does: remote
	// admission must grant the requeued generation a new one from the event.
	if attempts, err := f.store.ListExecBackendAttemptsForJob(f.ctx, f.job.ID); err != nil || len(attempts) != 0 {
		t.Fatalf("ledger attempts before seeding = %+v (%v); want none recorded by the substituted backend", attempts, err)
	}
	if err := f.store.ReserveExecBackendAttempt(f.ctx, db.ExecBackendAttemptReservation{
		ExecBackendAttemptKey: db.ExecBackendAttemptKey{JobID: f.job.ID, Attempt: 1, LifecycleGeneration: 0},
		Provider:              config.RemoteExecProviderAnySandbox, DaemonFencingToken: "test-fence", BootID: "test-boot",
		TTLExpiresAt: time.Now().UTC().Add(time.Minute), CostReservedUSD: 1,
	}, db.ExecBackendCostCap{Configured: true, MaxReservedUSD: 25, PerAttemptUSD: 1}); err != nil {
		t.Fatal(err)
	}

	state, _, _ = f.runAndReload(t)
	if state != string(workflow.JobFailed) {
		t.Fatalf("after the second drop: state=%s; want failed", state)
	}
	if backend.provisions != 2 || backend.agentRuns != 2 {
		t.Fatalf("provisions=%d agent runs=%d; want 2/2", backend.provisions, backend.agentRuns)
	}
	if len(f.views) != 2 || f.views[0].Provider != config.RemoteExecProviderAnySandbox || f.views[0].RouterPrefer != "lizard" ||
		f.views[1].Provider != config.RemoteExecProviderE2B || f.views[1].RouterPrefer != "" {
		t.Fatalf("provisioned views = %+v; want anysandbox (lizard) then e2b without a preference", f.views)
	}
	_, _, events = f.jobAndEvents(t)
	if fallbacks := eventsOfKind(events, remoteReviewProviderFallbackEventKind); len(fallbacks) != 1 {
		t.Fatalf("%s events after the second drop = %+v; want still exactly one", remoteReviewProviderFallbackEventKind, fallbacks)
	}
}

// #3132: a review that failed on its own time, or on its own turn, is never
// moved to another provider, and neither is one whose output merely names a
// provider loss: only the envd client's typed error counts. A typed deadline
// and a turn error fail the job; the others keep AnySandbox whatever the
// generic blocker path then does with them.
func TestAnySandboxReviewFailureThatIsNotAProviderLossIsNotRetried3132(t *testing.T) {
	for _, test := range []struct {
		name      string
		cause     error
		wantState string
	}{
		{name: "deadline", cause: fmt.Errorf("read envd Start stream: %w", context.DeadlineExceeded), wantState: string(workflow.JobFailed)},
		{name: "omp turn error", cause: errors.New("omp turn failed (stopReason error): the model refused the request"), wantState: string(workflow.JobFailed)},
		{name: "provider loss text in stderr", cause: errors.New("exit status 1: " + providerLossTerminated)},
		{name: "provider loss cut by the deadline", cause: providerLost(e2b.ProviderLostStreamDropped, fmt.Errorf("read envd Start stream: %w", context.DeadlineExceeded))},
		// The reviewer exited (its stream reattached and reported the end);
		// only the helper that reads its output back was lost.
		{name: "output replay lost after the reviewer exited", cause: fmt.Errorf("%w; reading the sandbox's copy of its output failed: %w",
			&e2b.StreamGapError{PID: 42, Gaps: 1, ProcessErr: errors.New("exit status 1")},
			helperLost(e2b.ProviderLostStreamDropped, errors.New("envd Start stream ended without a terminal frame")))},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, backend := newProviderLossFixture(t, test.cause)
			state, _, payload := f.runAndReload(t)
			if test.wantState != "" && state != test.wantState {
				t.Fatalf("state = %s; want %s", state, test.wantState)
			}
			if payload.ExecProviderFallback != "" || payload.ExecProvider != config.RemoteExecProviderAnySandbox || payload.ExecRouterPrefer != "lizard" {
				t.Fatalf("payload fallback=%q provider=%q router_prefer=%q; want anysandbox (lizard) kept with no fallback",
					payload.ExecProviderFallback, payload.ExecProvider, payload.ExecRouterPrefer)
			}
			if backend.provisions != 1 {
				t.Fatalf("provisions = %d; want 1", backend.provisions)
			}
			_, _, events := f.jobAndEvents(t)
			if fallbacks := eventsOfKind(events, remoteReviewProviderFallbackEventKind); len(fallbacks) != 0 {
				t.Fatalf("%s events = %+v; want none", remoteReviewProviderFallbackEventKind, fallbacks)
			}
		})
	}
}

// #3262: a finished reviewer whose output is lost is requeued once on E2B at
// the same head, and that lifecycle posts nothing and stores no result.
func TestAnAnySandboxReviewWhoseOutputIsLostRequeuesOnceOnE2B3262(t *testing.T) {
	f, _ := newProviderLossFixture(t, providerOutputLost(), providerOutputLost())
	before, err := daemonJobPayload(f.job)
	if err != nil {
		t.Fatal(err)
	}
	state, generation, payload := f.runAndReload(t)
	if state != string(workflow.JobQueued) || generation != 1 || payload.ExecProviderFallback != config.RemoteExecProviderE2B {
		t.Fatalf("state=%s generation=%d fallback=%q; want queued at generation 1 on e2b", state, generation, payload.ExecProviderFallback)
	}
	if payload.HeadSHA != before.HeadSHA || payload.Result != nil || f.commentCalls != 0 {
		t.Fatalf("head=%q result=%v comments=%d; want head %q, no result and no comment", payload.HeadSHA, payload.Result, f.commentCalls, before.HeadSHA)
	}
	if state, _, _ = f.runAndReload(t); state != string(workflow.JobFailed) {
		t.Fatalf("after a second loss on E2B: state=%s; want failed", state)
	}
}

// #3132: a review on AnySandbox only by the [review] remote_provider default
// stays on E2B once it fell back: the worker's routing does not stamp the
// default again and a dispatch scan does not see it as stale. Without the
// fallback the same review takes the default, so the check can tell.
func TestTheRemoteProviderDefaultLeavesAFallenBackReviewOnE2B3132(t *testing.T) {
	for _, fellBack := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%v", fellBack), func(t *testing.T) {
			f := remoteReviewDefaultFixture(t, "", func(payload *workflow.JobPayload) {
				payload.ExecBackend = string(execbackend.Remote)
				payload.ExecProviderIntent = workflow.ExecProviderIntentOpen
				if fellBack {
					payload.ExecProviderFallback = config.RemoteExecProviderE2B
				}
			})
			payload, err := daemonJobPayload(f.job)
			if err != nil {
				t.Fatal(err)
			}
			reviewConfig, _ := config.LoadReviewConfig(f.paths)
			stale := remoteDefaultStale(reviewConfig, payload, func(string) bool { return true })
			_, routed, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
			if err != nil || !owned {
				t.Fatalf("route: owned=%v err=%v", owned, err)
			}
			wantProvider, wantPrefer := config.RemoteExecProviderAnySandbox, "lizard"
			if fellBack {
				wantProvider, wantPrefer = "", ""
			}
			if routed.ExecProvider != wantProvider || routed.ExecRouterPrefer != wantPrefer || stale != !fellBack {
				t.Fatalf("routed provider=%q router_prefer=%q, scan stale=%v; want %q/%q, stale=%v",
					routed.ExecProvider, routed.ExecRouterPrefer, stale, wantProvider, wantPrefer, !fellBack)
			}
		})
	}
}

// #3132 review: a review that fell back to E2B follows a route an operator
// has since moved to another provider. A route derived from the repository
// takes the new provider; one fixed at dispatch is refused for re-dispatch.
// Neither is run on E2B.
func TestAFallenBackReviewFollowsARouteMovedToSandboxd3132(t *testing.T) {
	sandboxdKey := t.TempDir() + "/sandboxd.key"
	if err := os.WriteFile(sandboxdKey, []byte("sandboxd-test-key-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	sandboxdRoute := "\n[remote_exec.sandboxd]\napi_key_file = \"" + sandboxdKey + "\"\ntemplate = \"review-arm64\"\nbase_url = \"https://sandboxd.example:8443\"\nenvd_base_url = \"https://sandboxd.example:8443\"\nmax_concurrent = 1\ncost_max_reserved_usd = 5.0\ncost_per_attempt_usd = 0.5\n" +
		"\n[repos.\"owner/repo\".review]\nchecks_backend = \"remote\"\nchecks_provider = \"sandboxd\"\n"
	for _, derived := range []bool{true, false} {
		t.Run(fmt.Sprintf("derived=%v", derived), func(t *testing.T) {
			f := newRouterPreferFixture(t)
			payload, err := daemonJobPayload(f.job)
			if err != nil {
				t.Fatal(err)
			}
			job, payload, owned, err := f.worker.routeReviewChecks(f.ctx, f.job, payload)
			if err != nil || !owned || payload.ExecProvider != config.RemoteExecProviderAnySandbox {
				t.Fatalf("route: owned=%v err=%v provider=%q; want anysandbox", owned, err, payload.ExecProvider)
			}
			// What requeueRemoteReviewOnE2B leaves behind.
			payload.ExecProviderFallback = config.RemoteExecProviderE2B
			payload.ExecProvider, payload.ExecRouterPrefer, payload.ExecProviderDefaulted = "", "", false
			payload.ReviewChecksRouteDerived = derived
			rewriteRouterPreferConfig(t, f, routerPreferRoute, sandboxdRoute)
			_, routed, owned, err := f.worker.routeReviewChecks(f.ctx, job, payload)
			if !owned {
				t.Fatal("route after the move: not owned")
			}
			if derived {
				if err != nil || routed.ExecProvider != "sandboxd" {
					t.Fatalf("derived route after the move: err=%v provider=%q; want sandboxd", err, routed.ExecProvider)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "re-dispatch it") {
				t.Fatalf("fixed route after the move: err=%v provider=%q; want the re-dispatch refusal", err, routed.ExecProvider)
			}
		})
	}
}

// #3132 review: only a loss of the reviewer's own process authorizes the E2B
// attempt, or of its output once it finished (#3262). A helper the runtime ran
// before the reviewer (staging an oversize prompt) being lost does not.
func TestOnlyTheReviewersOwnProcessLossCounts3132(t *testing.T) {
	lost := providerLost(e2b.ProviderLostStreamDropped, errors.New(providerLossStreamDrop))
	agent := func(err error) error { return &runtime.AgentProcessError{Err: err} }
	delivery := func(err error) error {
		return workflow.DeliveryError{Err: fmt.Errorf("delivery failed: %w", err)}
	}
	for _, test := range []struct {
		name  string
		cause error
		want  bool
	}{
		{name: "reviewer lost", cause: delivery(agent(fmt.Errorf("omp stream ended: %w", lost))), want: true},
		{name: "prompt staging helper lost", cause: delivery(fmt.Errorf("stage oversize omp prompt for runner: %w", lost))},
		{name: "finished reviewer's output lost", want: true, cause: delivery(agent(providerOutputLost()))},
		// #3141: only the backend's marker counts, not an envd loss alone,
		// whatever wraps it.
		{name: "unmarked envd loss", cause: delivery(agent(fmt.Errorf("omp stream ended: %w", helperLost(e2b.ProviderLostStreamDropped, errors.New(providerLossStreamDrop)))))},
		{name: "not a delivery failure", cause: agent(lost)},
		{name: "reviewer cancelled", cause: delivery(agent(fmt.Errorf("%w: %w", context.Canceled, lost)))},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, got := reviewerLostByProvider(test.cause); got != test.want {
				t.Fatalf("reviewerLostByProvider(%v) = %v, want %v", test.cause, got, test.want)
			}
		})
	}
}
