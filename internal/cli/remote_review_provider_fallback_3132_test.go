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
	"github.com/gitmoot/gitmoot/internal/workflow"
)

// Provider-loss texts measured on failed AnySandbox reviews in the 24h Lizard
// trial (#3132): the envd client's rendering of each, as the delivery error
// carried it.
const (
	providerLossStreamDrop = `read envd Start stream: stream error: stream ID 69; INTERNAL_ERROR; received from peer`
	providerLossGoaway     = `read envd Start stream: http2: server sent GOAWAY and closed the connection; LastStreamID=69, ErrCode=NO_ERROR, debug=""`
	providerLossTerminated = `envd Start terminal error: {"error":{"code":"unavailable","message":"lizard: unavailable: terminated"}}`
	providerLossStatus     = `envd Start terminal error: {"error":{"code":"unavailable","message":"lizard: unavailable: detached status check in bronze-mammal-qn89 returned unexpected output"}}`
	providerLossConnect    = `envd Connect terminal error: {"error":{"code":"unimplemented","message":"process.Process/Connect is not supported by AnySandbox"}}`
)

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
	drop := errors.New(providerLossStreamDrop)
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
		!strings.Contains(fallbacks[0].Message, "lifecycle_generation=1") || !strings.Contains(fallbacks[0].Message, "anysandbox (router_prefer=lizard)") {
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
// moved to another provider. A typed deadline and a turn error fail the job;
// a deadline that reached the error only as text keeps AnySandbox whatever
// the generic blocker path then does with it.
func TestAnySandboxReviewFailureThatIsNotAProviderLossIsNotRetried3132(t *testing.T) {
	for _, test := range []struct {
		name      string
		cause     error
		wantState string
	}{
		{name: "deadline", cause: fmt.Errorf("read envd Start stream: %w", context.DeadlineExceeded), wantState: string(workflow.JobFailed)},
		{name: "omp turn error", cause: errors.New("omp turn failed (stopReason error): the model refused the request"), wantState: string(workflow.JobFailed)},
		{name: "deadline as text", cause: errors.New("read envd Start stream: stream error: stream ID 69; INTERNAL_ERROR; context deadline exceeded")},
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

// #3132: every measured provider-loss shape is recognised, and neither a
// generic transport failure nor a refused model is.
func TestRemoteProviderLostMessage3132(t *testing.T) {
	for _, text := range []string{providerLossStreamDrop, providerLossGoaway, providerLossTerminated, providerLossStatus, providerLossConnect} {
		if !remoteProviderLostMessage("delivery failed: omp stream ended without an agent_end event: the CLI died mid-stream or its --mode=json envelope changed: " + text) {
			t.Errorf("not recognised as a provider loss: %s", text)
		}
	}
	for _, text := range []string{
		`envd Start terminal error: {"error":{"code":"internal"}}`,
		`envd Connect terminal error: {"error":{"code":"not_found","message":"process 42 not found"}}`,
		`read envd Start stream: unexpected EOF`,
		`stream error: stream ID 69; INTERNAL_ERROR; received from peer`,
		`omp turn failed (stopReason error): Provider stream stalled while waiting for the next event`,
	} {
		if remoteProviderLostMessage(text) {
			t.Errorf("recognised as a provider loss: %s", text)
		}
	}
}
