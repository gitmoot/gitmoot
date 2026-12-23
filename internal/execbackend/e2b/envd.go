package e2b

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/subprocess"
	"github.com/gitmoot/gitmoot/internal/workflow"
)

const (
	envdPort                 = 49983
	envdDefaultUser          = "user"
	maxConnectFrameBytes     = 16 << 20
	connectEndStreamFlag     = byte(2)
	connectCompressedFlag    = byte(1)
	connectProtocolMediaType = "application/connect+json"

	// DefaultEnvdReattachWindow is how long a dropped process stream keeps
	// trying to reattach (#3047). A provider proxy restart drops every open
	// envd stream while the sandbox process keeps running (AnySandbox,
	// 2026-12-09: SIGTERM, a 90 s drain, then SIGKILL), so the window covers a
	// drain plus a restart.
	DefaultEnvdReattachWindow  = 3 * time.Minute
	defaultEnvdReattachBackoff = time.Second
	maxEnvdReattachBackoff     = 15 * time.Second
	// maxEnvdReattaches bounds reattaches per process, so a stream that keeps
	// dropping cannot hold a run open indefinitely.
	maxEnvdReattaches = 8
)

// EnvdOptions configures sandbox envd calls. Zero RequestTimeout selects the
// bounded control-plane default. EndpointResolver is an offline-test seam.
type EnvdOptions struct {
	HTTPClient     *http.Client
	RequestTimeout time.Duration
	// UploadTimeout bounds bulk file uploads only. Zero selects
	// DefaultUploadTimeout; it is deliberately separate from RequestTimeout so a
	// tight control-plane deadline cannot truncate a workspace transfer.
	UploadTimeout    time.Duration
	EndpointResolver func(sandboxID string, port int) string
	// FixedHostRouting sends E2B Embed-style sandbox routing headers to an
	// explicitly configured shared HTTPS origin. Default wildcard routing does
	// not send these headers.
	FixedHostRouting bool

	// OnUnknownEndEventFields, when set, is called once when a decoded process
	// end event carries keys this client does not model. It runs before the
	// Connect terminal frame is validated and never affects the result.
	//
	// The callback receives names, not values. It makes additive wire changes
	// observable, but the client still applies its existing interpretation if an
	// unknown field changes the meaning of a modeled field.
	OnUnknownEndEventFields func(fields []string)

	// ReattachWindow bounds how long a dropped process stream retries
	// reattaching to its still-running process (#3047). Zero selects
	// DefaultEnvdReattachWindow; a negative value disables reattaching.
	ReattachWindow time.Duration
}

// Envd calls one sandbox's authenticated envd endpoint.
type Envd struct {
	sandboxID        string
	credential       EnvdCredential
	fixedHostRouting bool
	httpClient       *http.Client
	requestTimeout   time.Duration
	uploadTimeout    time.Duration
	uploadRetryDelay time.Duration
	// uploadClient replaces httpClient for uploads once an upload had to be
	// sent again, so later parts do not return to the failed connection.
	uploadClient            atomic.Pointer[http.Client]
	onUnknownEndEventFields func(fields []string)
	resolveEndpoint         func(string, int) string
	reattachWindow          time.Duration
	reattachBackoff         time.Duration
}

// NewEnvd constructs an authenticated envd client. A missing credential is a
// construction error, so no request can accidentally fall back to public envd.
func NewEnvd(sandbox Sandbox, credential EnvdCredential, options EnvdOptions) (*Envd, error) {
	sandboxID := strings.TrimSpace(sandbox.ID)
	if sandboxID == "" {
		return nil, errors.New("E2B sandbox ID is required for envd")
	}
	if strings.TrimSpace(credential.token) == "" {
		return nil, errors.New("E2B envd credential is required")
	}
	uploadTimeout := options.UploadTimeout
	if uploadTimeout <= 0 {
		uploadTimeout = DefaultUploadTimeout
	}
	timeout := options.RequestTimeout
	if timeout == 0 {
		timeout = DefaultRequestTimeout
	}
	if timeout < 0 {
		return nil, errors.New("E2B envd request timeout must be positive")
	}

	reattachWindow := options.ReattachWindow
	if reattachWindow == 0 {
		reattachWindow = DefaultEnvdReattachWindow
	}

	resolver := options.EndpointResolver
	if resolver == nil {
		domain := sandbox.Domain
		if domain == "" {
			domain = DefaultSandboxDomain
		}
		// The domain comes from the provider's response (#2917) and is
		// interpolated into the URL that carries the access token, so it is
		// checked strictly and as-is, before any URL is built. The refusal
		// names only the reason, never the value, which may carry anything.
		if err := execbackend.ValidateResponseDomain(domain); err != nil {
			return nil, fmt.Errorf("E2B sandbox %s: provider envd domain refused: %v", sandboxID, err)
		}
		resolver = func(id string, port int) string {
			return fmt.Sprintf("https://%d-%s.%s", port, id, domain)
		}
	}
	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	httpClientCopy := *httpClient
	// A redirect must never receive the sandbox-scoped access token.
	httpClientCopy.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	envd := &Envd{
		sandboxID:        sandboxID,
		credential:       credential,
		httpClient:       &httpClientCopy,
		requestTimeout:   timeout,
		uploadTimeout:    uploadTimeout,
		uploadRetryDelay: envdUploadRetryDelay,
		fixedHostRouting: options.FixedHostRouting,
		resolveEndpoint:  resolver,
		reattachWindow:   reattachWindow,
		reattachBackoff:  defaultEnvdReattachBackoff,

		onUnknownEndEventFields: options.OnUnknownEndEventFields,
	}
	if _, err := envd.endpoint(""); err != nil {
		return nil, err
	}
	return envd, nil
}

// StartRequest describes one envd process and its streaming capture. Output
// receives stdout and stderr in event order while Wait retains separate tails;
// a non-nil ErrOutput receives stderr instead, so the two stay apart. Stdin
// opens the process's stdin as a pipe fed by SendInput; otherwise the process
// has no stdin.
type StartRequest struct {
	Name           string
	Args           []string
	Dir            string
	Env            []string
	Output         io.Writer
	ErrOutput      io.Writer
	MaxOutputBytes int
	OnStart        func(pid int)
	Stdin          bool
}

// ExitError reports a provider-confirmed non-zero process exit.
type ExitError struct {
	Code          int
	Status        string
	ProviderError string
}

func (e *ExitError) Error() string {
	detail := strings.TrimSpace(e.Status)
	providerError := strings.TrimSpace(e.ProviderError)
	if providerError != "" && providerError != detail {
		if detail == "" {
			detail = providerError
		} else {
			detail += ": " + providerError
		}
	}
	if detail == "" {
		return fmt.Sprintf("remote command exited with code %d", e.Code)
	}
	return fmt.Sprintf("remote command exited with code %d: %s", e.Code, detail)
}

// ExitCode matches os/exec's ExitError, so a caller can tell a process that
// reported its own exit from a sandbox that went away under it.
func (e *ExitError) ExitCode() int { return e.Code }

type streamResult struct {
	result execbackend.ExecResult
	err    error
}

// Stream is an in-flight envd process stream.
type Stream struct {
	result chan streamResult
}

// Wait consumes the terminal process result.
func (s *Stream) Wait() (execbackend.ExecResult, error) {
	if s == nil || s.result == nil {
		return execbackend.ExecResult{}, errors.New("E2B envd stream is nil")
	}
	result := <-s.result
	return result.result, result.err
}

type startPayload struct {
	Process processPayload `json:"process"`
	Stdin   bool           `json:"stdin"`
}

type processPayload struct {
	Command string            `json:"cmd"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"envs,omitempty"`
	Dir     string            `json:"cwd,omitempty"`
}

// Start launches a process through Connect's server-streaming JSON protocol.
func (e *Envd) Start(ctx context.Context, request StartRequest) (*Stream, error) {
	if e == nil {
		return nil, errors.New("E2B envd client is nil")
	}
	if strings.TrimSpace(request.Name) == "" {
		return nil, errors.New("E2B envd command is required")
	}
	if request.MaxOutputBytes < 0 {
		return nil, errors.New("E2B envd max output bytes must not be negative")
	}
	env, err := envMap(request.Env)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(startPayload{
		Process: processPayload{
			Command: request.Name,
			Args:    append([]string(nil), request.Args...),
			Env:     env,
			Dir:     request.Dir,
		},
		Stdin: request.Stdin,
	})
	if err != nil {
		return nil, e.errorf(err, "encode envd Start request")
	}
	body := connectFrame(0, payload)
	stream, cancel, err := e.openProcessStream(ctx, "Start", body, e.requestTimeout)
	if err != nil {
		var rejected *processStreamRejection
		if !errors.As(err, &rejected) {
			return nil, err
		}
		switch {
		case rejected.readErr != nil:
			return nil, e.unreadableError(ctx, rejected.status, OperationEnvdStart, "Start", rejected.readErr)
		case rejected.oversized:
			return nil, e.statusError(rejected.status, OperationEnvdStart, e.errorf(nil, "envd Start returned HTTP %d with an oversized response", rejected.status))
		case rejected.status == http.StatusUnsupportedMediaType:
			return nil, e.statusError(rejected.status, OperationEnvdStart, e.errorf(nil, "envd Start reached the route but HTTP 415 rejected the Connect codec: %s", rejected.body))
		default:
			return nil, e.statusError(rejected.status, OperationEnvdStart, e.errorf(nil, "envd Start returned HTTP %d: %s", rejected.status, rejected.body))
		}
	}

	result := &Stream{result: make(chan streamResult, 1)}
	go func() {
		defer stream.Close()
		defer cancel()
		res, readErr := e.readStartStream(ctx, stream, request)
		result.result <- streamResult{result: res, err: readErr}
	}()
	return result, nil
}

// processStreamRejection is a streaming process RPC that envd's route answered
// with a non-200 status. The body is read under the handshake bound.
type processStreamRejection struct {
	status    int
	body      []byte
	oversized bool
	readErr   error
}

func (r *processStreamRejection) Error() string {
	return fmt.Sprintf("envd returned HTTP %d: %s", r.status, r.body)
}

// processStreamCodecError is a 200 answer in the wrong codec: an answer about
// the route, not a gateway restart, so Connect does not retry it.
type processStreamCodecError struct{ err error }

func (e *processStreamCodecError) Error() string { return e.err.Error() }

// openProcessStream posts one Connect-protocol streaming process RPC (Start or
// Connect) and returns its accepted stream with the request's cancel. bound
// limits the whole handshake: the request, a rejection's error body, and the
// codec check. An accepted stream is not limited, because the caller's
// context owns a live process. A failure is a *processStreamRejection, a
// *processStreamCodecError, or the transport or bound error; nothing is left
// open.
func (e *Envd) openProcessStream(ctx context.Context, method string, frame []byte, bound time.Duration) (io.ReadCloser, context.CancelFunc, error) {
	endpoint, err := e.endpoint("/process.Process/" + method)
	if err != nil {
		return nil, nil, err
	}
	requestCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(frame))
	if err != nil {
		cancel()
		return nil, nil, e.errorf(err, "build envd %s request", method)
	}
	e.authenticate(req)
	req.Header.Set("Content-Type", connectProtocolMediaType)
	req.Header.Set("Accept", connectProtocolMediaType)
	req.Header.Set("connect-protocol-version", "1")
	timer := time.AfterFunc(bound, cancel)
	resp, err := e.httpClient.Do(req)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, nil, noResponse(ctx, e.errorf(err, "envd %s request failed", method))
	}
	if resp.StatusCode != http.StatusOK {
		data, oversized, readErr := readProviderResponseBody(resp.Body)
		timer.Stop()
		resp.Body.Close()
		cancel()
		return nil, nil, &processStreamRejection{status: resp.StatusCode, body: data, oversized: oversized, readErr: readErr}
	}
	if err := requireConnectMediaType(resp.Header); err != nil {
		timer.Stop()
		resp.Body.Close()
		cancel()
		return nil, nil, &processStreamCodecError{err: e.errorf(err, "envd %s response has the wrong codec", method)}
	}
	if !timer.Stop() {
		resp.Body.Close()
		cancel()
		return nil, nil, e.errorf(context.DeadlineExceeded, "envd %s handshake timed out", method)
	}
	return resp.Body, cancel, nil
}

const (
	// envdUploadAttempts bounds how many times Upload sends a rewindable body.
	envdUploadAttempts = 4
	// envdUploadRetryDelay is the wait before the second attempt; it grows by
	// itself with each further one.
	envdUploadRetryDelay = time.Second
)

// Upload streams one file into the same user account envd uses for Start.
//
// A body Upload can rewind (a section, bytes or strings reader, or a file) is
// sent again, over a new connection, when an attempt got no answer within the
// upload timeout, lost its connection, or was answered by a gateway error
// (#3214, #3215, #3304). An abandoned attempt can still finish writing path
// later, so a caller that checks the content must check a copy of it. Any other
// reader is sent once.
func (e *Envd) Upload(ctx context.Context, path string, reader io.Reader) error {
	if e == nil {
		return errors.New("E2B envd client is nil")
	}
	if strings.TrimSpace(path) == "" {
		return errors.New("E2B envd upload path is required")
	}
	if reader == nil {
		return errors.New("E2B envd upload reader is required")
	}
	query := url.Values{"path": []string{path}, "username": []string{envdDefaultUser}}
	endpoint, err := e.endpoint("/files?" + query.Encode())
	if err != nil {
		return err
	}
	section, rewindable := rewindableBody(reader)
	for attempt := 1; ; attempt++ {
		if rewindable {
			reader = io.NewSectionReader(section, 0, section.Size())
		}
		client := e.uploadClient.Load()
		if client == nil {
			client = e.httpClient
		}
		err := e.uploadOnce(ctx, client, endpoint, reader)
		if err == nil || !rewindable || attempt == envdUploadAttempts || !resendableUpload(err) {
			return err
		}
		// The connection may be what failed, and HTTP/2 would send the next
		// attempt over it again.
		e.uploadClient.Store(clientWithNewConnections(client))
		select {
		case <-ctx.Done():
			return e.errorf(ctx.Err(), "envd upload stopped before attempt %d: %v", attempt+1, ctx.Err())
		case <-time.After(time.Duration(attempt) * e.uploadRetryDelay):
		}
	}
}

// uploadOnce sends one upload request.
func (e *Envd) uploadOnce(ctx context.Context, client *http.Client, endpoint string, reader io.Reader) error {
	// The UPLOAD deadline, not the control-plane one. See DefaultUploadTimeout.
	requestCtx, cancel := context.WithTimeout(ctx, e.uploadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, reader)
	if err != nil {
		return e.errorf(err, "build envd upload request")
	}
	// http.NewRequest does not know a section's size or how to rewind it.
	if section, ok := reader.(*io.SectionReader); ok {
		size := section.Size()
		req.ContentLength = size
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(io.NewSectionReader(section, 0, size)), nil
		}
	}
	e.authenticate(req)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return noResponse(ctx, e.errorf(err, "envd upload request failed"))
	}
	defer resp.Body.Close()
	data, oversized, readErr := readProviderResponseBody(resp.Body)
	if readErr != nil {
		return e.unreadableError(ctx, resp.StatusCode, OperationEnvdUpload, "upload", readErr)
	}
	if oversized {
		return e.statusError(resp.StatusCode, OperationEnvdUpload, e.errorf(nil, "envd upload returned HTTP %d with an oversized response", resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		return e.statusError(resp.StatusCode, OperationEnvdUpload, e.errorf(nil, "envd upload returned HTTP %d: %s", resp.StatusCode, data))
	}
	return nil
}

// rewindableBody returns what is left of reader as a section that can be read
// more than once.
func rewindableBody(reader io.Reader) (*io.SectionReader, bool) {
	source, ok := reader.(interface {
		io.ReaderAt
		io.Seeker
	})
	if !ok {
		return nil, false
	}
	start, err := source.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, false
	}
	end, err := source.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, false
	}
	if _, err := source.Seek(start, io.SeekStart); err != nil {
		return nil, false
	}
	return io.NewSectionReader(source, start, end-start), true
}

// resendableUpload reports a failed attempt that another one may cure: no
// answer at all while the caller still waits, or a gateway error. envd answers
// 507 when the sandbox disk is full, which a repeat does not change.
func resendableUpload(err error) bool {
	if IsTransportFailure(err) {
		return true
	}
	var status *HTTPStatusError
	return errors.As(err, &status) && status.StatusCode >= 500 && status.StatusCode != http.StatusInsufficientStorage
}

// clientWithNewConnections returns client with an empty connection pool. A
// transport of another type is kept, because its pool cannot be reached.
func clientWithNewConnections(client *http.Client) *http.Client {
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	standard, ok := transport.(*http.Transport)
	if !ok {
		return client
	}
	fresh := *client
	fresh.Transport = standard.Clone()
	return &fresh
}

type processSelector struct {
	PID int `json:"pid"`
}

// SendInput writes data to the stdin of a process started with Stdin.
func (e *Envd) SendInput(ctx context.Context, pid int, data []byte) error {
	return e.unary(ctx, "SendInput", struct {
		Process processSelector `json:"process"`
		Input   struct {
			Stdin []byte `json:"stdin"`
		} `json:"input"`
	}{Process: processSelector{PID: pid}, Input: struct {
		Stdin []byte `json:"stdin"`
	}{Stdin: data}})
}

// unary calls one Connect unary process RPC with the JSON codec. Its
// deadline is the control-plane request timeout.
func (e *Envd) unary(ctx context.Context, method string, input any) error {
	if e == nil {
		return errors.New("E2B envd client is nil")
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return e.errorf(err, "encode envd %s request", method)
	}
	endpoint, err := e.endpoint("/process.Process/" + method)
	if err != nil {
		return err
	}
	requestCtx, cancel := context.WithTimeout(ctx, e.requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return e.errorf(err, "build envd %s request", method)
	}
	e.authenticate(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("connect-protocol-version", "1")
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return noResponse(ctx, e.errorf(err, "envd %s request failed", method))
	}
	defer resp.Body.Close()
	data, oversized, readErr := readProviderResponseBody(resp.Body)
	if readErr != nil {
		return e.errorf(readErr, "envd %s returned HTTP %d and its response could not be read", method, resp.StatusCode)
	}
	if oversized {
		return e.errorf(nil, "envd %s returned HTTP %d with an oversized response", method, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return &HTTPStatusError{StatusCode: resp.StatusCode, Operation: "envd_" + strings.ToLower(method), Err: e.errorf(nil, "envd %s returned HTTP %d: %s", method, resp.StatusCode, data)}
	}
	return nil
}

// readStartStream follows a started process to its end. When its stream drops
// after the start event, it reattaches to the same pid with Connect instead of
// failing a run that may be an hour in (#3047). A process that ended after a
// reattach reports a StreamGapError, because its captured output is missing
// whatever it wrote while detached.
func (e *Envd) readStartStream(ctx context.Context, reader io.Reader, request StartRequest) (execbackend.ExecResult, error) {
	stdout := &outputTail{max: request.MaxOutputBytes}
	stdoutCapture, stdoutText := subprocess.RetainStdout(ctx, stdout)
	p := &processStream{
		request: request,
		stdout:  stdoutCapture,
		stderr:  outputTail{max: request.MaxOutputBytes},
	}
	err := e.consume(p, reader, "Start")
	for reattaches := 0; err != nil; reattaches++ {
		var drop *streamDropError
		if !errors.As(err, &drop) {
			break
		}
		if ctx.Err() != nil {
			err = canceledAfterDrop(ctx, drop.err)
			break
		}
		if p.pid == 0 || p.ended || e.reattachWindow <= 0 || reattaches >= maxEnvdReattaches {
			err = drop.err
			if !p.ended {
				err = &ProviderLostError{Reason: ProviderLostStreamDropped, Err: drop.err}
			}
			break
		}
		err = e.reattach(ctx, p, drop.err)
	}
	result := execbackend.ExecResult{
		Command: request.Name,
		Args:    append([]string(nil), request.Args...),
		Stdout:  stdoutText(),
		Stderr:  p.stderr.String(),
	}
	if err != nil {
		return result, err
	}
	if !p.ended {
		return result, e.errorf(nil, "envd Start stream ended without a process result")
	}
	processErr := e.endEventError(p.processEnd)
	if p.gaps > 0 {
		return result, &StreamGapError{PID: p.pid, Gaps: p.gaps, ProcessErr: processErr}
	}
	return result, processErr
}

// canceledAfterDrop reports a caller cancellation or deadline that stopped
// recovery from a dropped stream. It matches the context's error, so callers
// still see their own cancellation, and keeps the drop for diagnosis.
func canceledAfterDrop(ctx context.Context, drop error) error {
	return fmt.Errorf("%w; envd process stream had dropped: %w", ctx.Err(), drop)
}

// The ProviderLostError reasons.
const (
	// ProviderLostStreamDropped is a process stream that dropped before the
	// process reported its end and could not be reattached.
	ProviderLostStreamDropped = "stream_dropped"
	// ProviderLostUnavailable is a stream the provider ended with the
	// Connect error code "unavailable": its backing sandbox is gone.
	ProviderLostUnavailable = "unavailable"
	// ProviderLostReattachUnimplemented is a reattach the provider answered
	// with the Connect error code "unimplemented": it cannot reattach at all,
	// so the dropped stream that needed it is lost.
	ProviderLostReattachUnimplemented = "reattach_unimplemented"
	// ProviderLostProcessGone is a reattach the provider answered with the
	// Connect error code "not_found": it no longer knows the process, so the
	// dropped stream cannot be recovered, as with a handshake refused with
	// HTTP 404.
	ProviderLostProcessGone = "process_gone"
)

// ProviderLostError reports a process the provider lost before the process
// reported its end (#3132). It is set only here, from what the envd stream
// itself said: a process that exited, whatever its status or stderr, is never
// lost, and neither is one its caller cancelled. Err is the envd error.
type ProviderLostError struct {
	Reason string
	Err    error
}

func (e *ProviderLostError) Error() string { return e.Err.Error() }
func (e *ProviderLostError) Unwrap() error { return e.Err }

// StreamGapError reports a process that ran to its end while its output stream
// was detached at least once (#3047). Connect does not replay what the process
// wrote while detached, so the captured output is incomplete and must not be
// read as the process's output. ProcessErr is the process's own result, nil
// for a zero exit. It is deliberately not unwrapped: a caller that cannot
// recover the output another way must fail rather than trust an exit status
// paired with output that is missing parts. Remote Exec recovers it from the
// sandbox and then returns ProcessErr.
type StreamGapError struct {
	PID        int
	Gaps       int
	ProcessErr error
}

func (e *StreamGapError) Error() string {
	message := fmt.Sprintf("envd process %d finished, but its output stream was detached %d time(s) and Connect does not replay output written while detached, so the captured output is incomplete", e.PID, e.Gaps)
	if e.ProcessErr != nil {
		message += "; process result: " + e.ProcessErr.Error()
	}
	return message
}

// processStream is one envd process as seen across its Start stream and the
// Connect streams that reattach to it (#3047). Output the process wrote while
// no stream was attached is lost, because Connect does not replay it; gaps
// counts the reattaches, so the result can say so. stdout is the capture of
// the process's stdout tail, narrowed by the caller's stdout retention
// (subprocess.WithStdoutRetention) when its context carries one.
type processStream struct {
	request    StartRequest
	stdout     io.Writer
	stderr     outputTail
	pid        int
	ended      bool
	gaps       int
	processEnd endEvent
}

// streamDropError is a process stream that broke before envd's terminal frame:
// the connection failed or closed early. The process may still be running.
type streamDropError struct{ err error }

func (e *streamDropError) Error() string { return e.err.Error() }
func (e *streamDropError) Unwrap() error { return e.err }

// consume reads one Connect-protocol process stream into p. method names the
// RPC in errors. A reattached stream may open with one start event, and only
// for the pid it reattached to.
func (e *Envd) consume(p *processStream, reader io.Reader, method string) error {
	reattached := p.pid > 0
	restarted := false
	for {
		flag, data, err := readConnectFrame(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if _, oversized := err.(*connectFrameSizeError); oversized {
				return e.errorf(err, "read envd %s stream", method)
			}
			return &streamDropError{err: e.errorf(err, "read envd %s stream", method)}
		}
		if flag&connectCompressedFlag != 0 {
			return e.errorf(nil, "envd %s returned an unsupported compressed Connect frame", method)
		}
		if flag&connectEndStreamFlag != 0 {
			err := e.endStreamError(method, data)
			// A process that already reported its end was not lost.
			var lost *ProviderLostError
			if p.ended && errors.As(err, &lost) {
				return lost.Err
			}
			return err
		}
		if flag != 0 {
			return e.errorf(nil, "envd %s returned unsupported Connect frame flags %d", method, flag)
		}

		var response startResponse
		decoder := json.NewDecoder(bytes.NewReader(data))
		if err := decoder.Decode(&response); err != nil {
			return e.errorf(err, "decode envd %s event", method)
		}
		if err := requireJSONEOF(decoder); err != nil {
			return e.errorf(err, "decode envd %s event", method)
		}
		switch {
		case response.Event.Start != nil:
			pid := response.Event.Start.PID
			switch {
			case !reattached && p.pid == 0 && pid > 0:
				p.pid = pid
				if p.request.OnStart != nil {
					p.request.OnStart(pid)
				}
			case reattached && !restarted && pid == p.pid:
				restarted = true
			default:
				return e.errorf(nil, "envd %s returned an invalid start event", method)
			}
		case response.Event.Data != nil:
			if p.pid == 0 || p.ended {
				return e.errorf(nil, "envd %s returned process data outside its lifetime", method)
			}
			if len(response.Event.Data.Stdout) > 0 {
				if err := writeProcessOutput(p.stdout, p.request.Output, response.Event.Data.Stdout); err != nil {
					return e.errorf(err, "stream envd stdout")
				}
			}
			if len(response.Event.Data.Stderr) > 0 {
				errOutput := p.request.Output
				if p.request.ErrOutput != nil {
					errOutput = p.request.ErrOutput
				}
				if err := writeProcessOutput(&p.stderr, errOutput, response.Event.Data.Stderr); err != nil {
					return e.errorf(err, "stream envd stderr")
				}
			}
		case response.Event.End != nil:
			if p.pid == 0 || p.ended {
				return e.errorf(nil, "envd %s returned an invalid end event", method)
			}
			p.ended = true
			p.processEnd = *response.Event.End
			if len(p.processEnd.UnknownFields) > 0 && e.onUnknownEndEventFields != nil {
				e.onUnknownEndEventFields(p.processEnd.UnknownFields)
			}
		case response.Event.Keepalive != nil:
			continue
		default:
			return e.errorf(nil, "envd %s returned an unknown process event", method)
		}
	}
	return &streamDropError{err: e.errorf(nil, "envd %s stream ended without a terminal frame", method)}
}

// endStreamError reads a Connect end-of-stream envelope. A successful stream
// may end with only trailing metadata; only an "error" member is an RPC error
// (https://connectrpc.com/docs/protocol/#streaming-response). An envelope that
// is not a JSON object is refused rather than read as success.
func (e *Envd) endStreamError(method string, data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil
	}
	// Unmarshal reads a literal null into the struct as an empty object; the
	// envelope must be an object.
	if trimmed[0] != '{' {
		return e.errorf(nil, "envd %s end-of-stream frame is not a JSON object: %s", method, string(trimmed))
	}
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return e.errorf(err, "decode envd %s end-of-stream frame", method)
	}
	if detail := bytes.TrimSpace(envelope.Error); len(detail) > 0 && string(detail) != "null" {
		err := e.errorf(nil, "envd %s terminal error: %s", method, strings.TrimSpace(string(data)))
		var rpc struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(detail, &rpc)
		switch {
		case rpc.Code == "unavailable":
			return &ProviderLostError{Reason: ProviderLostUnavailable, Err: err}
		case rpc.Code == "unimplemented" && method == "Connect":
			return &ProviderLostError{Reason: ProviderLostReattachUnimplemented, Err: err}
		case rpc.Code == "not_found" && method == "Connect":
			return &ProviderLostError{Reason: ProviderLostProcessGone, Err: err}
		case rpc.Code == "deadline_exceeded" && method == "Connect":
			// The provider gave up waiting for its own backend, which says
			// nothing about the process: reattach again (#3262).
			return &streamDropError{err: err}
		}
		return err
	}
	return nil
}

// reattach connects to p's process after its stream dropped with cause. It
// retries a failed request or a gateway answer with backoff until the reattach
// window closes, then reads the new stream. Every wait and every handshake,
// including a failed one's error body, is bounded by what is left of the
// window; an established stream is not. It returns that stream's outcome: nil,
// another drop (which the caller reattaches again), or a final error.
func (e *Envd) reattach(ctx context.Context, p *processStream, cause error) error {
	deadline := time.Now().Add(e.reattachWindow)
	delay := e.reattachBackoff
	if delay <= 0 {
		delay = defaultEnvdReattachBackoff
	}
	var lastErr error
	for {
		timer := time.NewTimer(min(delay, max(time.Until(deadline), 0)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return canceledAfterDrop(ctx, cause)
		case <-timer.C:
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return &ProviderLostError{Reason: ProviderLostStreamDropped, Err: e.errorf(nil, "%v; reattach to process %d gave up after %s: %v", cause, p.pid, e.reattachWindow, lastErr)}
		}
		body, cancel, retryable, err := e.connect(ctx, p.pid, min(e.requestTimeout, remaining))
		if err == nil {
			p.gaps++
			err = e.consume(p, body, "Connect")
			body.Close()
			cancel()
			return err
		}
		if ctx.Err() != nil {
			return canceledAfterDrop(ctx, cause)
		}
		if !retryable {
			return &ProviderLostError{Reason: ProviderLostStreamDropped, Err: e.errorf(nil, "%v; reattach to process %d failed: %v", cause, p.pid, err)}
		}
		lastErr = err
		delay = min(delay*2, maxEnvdReattachBackoff)
	}
}

// connect opens a Connect stream to a running process (#3047). bound limits the
// handshake, including a failed answer's error body; an established stream is
// not limited. retryable reports whether the failure was the transport, a
// gateway answer or the bound, which a restarting provider proxy produces,
// rather than an answer about the process.
func (e *Envd) connect(ctx context.Context, pid int, bound time.Duration) (body io.ReadCloser, cancel context.CancelFunc, retryable bool, err error) {
	payload, err := json.Marshal(struct {
		Process processSelector `json:"process"`
	}{Process: processSelector{PID: pid}})
	if err != nil {
		return nil, nil, false, e.errorf(err, "encode envd Connect request")
	}
	body, cancel, err = e.openProcessStream(ctx, "Connect", connectFrame(0, payload), bound)
	if err == nil {
		return body, cancel, true, nil
	}
	var rejected *processStreamRejection
	switch {
	case errors.As(err, &rejected):
		status := rejected.status
		retryable := status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
		return nil, nil, retryable, e.errorf(nil, "envd Connect returned HTTP %d: %s", status, rejected.body)
	case errors.As(err, new(*processStreamCodecError)):
		return nil, nil, false, err
	default:
		return nil, nil, true, err
	}
}

func (e *Envd) endEventError(event endEvent) error {
	if !event.Exited {
		return e.errorf(nil, "envd Start end event did not confirm process termination")
	}
	providerError := strings.TrimSpace(event.Error)
	if providerError != "" {
		if event.ExitCode == 0 {
			return e.errorf(nil, "envd process failed: %s", providerError)
		}
		return &ExitError{Code: event.ExitCode, Status: event.Status, ProviderError: providerError}
	}
	if event.ExitCode != 0 {
		return &ExitError{Code: event.ExitCode, Status: event.Status}
	}
	return nil
}

type startResponse struct {
	Event struct {
		Start     *startEvent `json:"start"`
		Data      *dataEvent  `json:"data"`
		End       *endEvent   `json:"end"`
		Keepalive *struct{}   `json:"keepalive"`
	} `json:"event"`
}

type startEvent struct {
	PID int `json:"pid"`
}

type dataEvent struct {
	Stdout []byte `json:"stdout"`
	Stderr []byte `json:"stderr"`
}

// Every field must be read by endEventError or carry an envd:"ignored: reason"
// tag; TestEndEventFieldsHaveExplicitHandling derives that check from this type.
type endEvent struct {
	ExitCode int    `json:"exitCode"`
	Exited   bool   `json:"exited"`
	Status   string `json:"status"`
	Error    string `json:"error"`

	// Not a wire field: the provider keys this client does not model, recorded
	// so a wire change is observable. Deliberately never consulted when
	// deciding success — see UnmarshalJSON for why rejecting them is worse.
	UnknownFields []string `json:"-" envd:"ignored: recorded for observability and surfaced via EnvdOptions.OnUnknownEndEventFields; never used to decide success"`
}

// GITMOOT-IMPL: wireEndEvent avoids recursively invoking endEvent.UnmarshalJSON when
// encoding/json is used to derive the fields it can address.
type wireEndEvent endEvent

// UnmarshalJSON ACCEPTS terminal fields this client does not model rather than
// rejecting them. Additive fields are how wire protocols normally evolve, so
// failing on one would turn every SUCCESSFUL exec into an outage on the
// provider's release schedule — and no test of ours could ever go red first,
// because our fixtures only ever carry fields we already know about. Unknown
// keys are recorded and surfaced through EnvdOptions.OnUnknownEndEventFields so
// a provider change is observable instead of silent.
//
// TestEndEventFieldsHaveExplicitHandling separately prevents a field added to
// this struct from bypassing endEventError; that guard's subject is OUR struct
// and it fires in CI, which is the difference that makes it worth having.
func (e *endEvent) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode((*wireEndEvent)(e)); err != nil {
		return err
	}
	if err := requireJSONEOF(decoder); err != nil {
		return err
	}
	e.UnknownFields = unknownEndEventKeys(data)
	return nil
}

// unknownEndEventKeys reports the object keys the endEvent struct does not
// model, in a stable order. It never fails the decode.
func unknownEndEventKeys(data []byte) []string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	known := jsonWireFieldNames(reflect.TypeOf(wireEndEvent{}))
	unknown := make([]string, 0, len(raw))
	for key := range raw {
		// A key that can drive the verdict is modeled and must not also be
		// reported as unknown.
		if !jsonWireFieldNameKnown(known, key) {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	if len(unknown) == 0 {
		return nil
	}
	return unknown
}

func jsonWireFieldNames(structType reflect.Type) map[string]struct{} {
	for structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}
	if structType.Kind() != reflect.Struct {
		return nil
	}
	candidates := make(map[string]struct{}, structType.NumField())
	collectJSONWireFieldCandidates(structType, make(map[reflect.Type]bool), candidates)
	known := make(map[string]struct{}, len(candidates))
	for name := range candidates {
		if encodingJSONAcceptsWireField(structType, name) {
			known[name] = struct{}{}
		}
	}
	return known
}

func collectJSONWireFieldCandidates(structType reflect.Type, visited map[reflect.Type]bool, candidates map[string]struct{}) {
	for structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}
	if structType.Kind() != reflect.Struct || visited[structType] {
		return
	}
	visited[structType] = true
	for i := 0; i < structType.NumField(); i++ {
		field := structType.Field(i)
		fieldType := field.Type
		for fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}
		if field.Anonymous {
			if !field.IsExported() && fieldType.Kind() != reflect.Struct {
				continue
			}
		} else if !field.IsExported() {
			continue
		}
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		candidates[field.Name] = struct{}{}
		if name != "" {
			candidates[name] = struct{}{}
		}
		if field.Anonymous && fieldType.Kind() == reflect.Struct {
			collectJSONWireFieldCandidates(fieldType, visited, candidates)
		}
	}
}

// GITMOOT-IMPL: encoding/json exposes no field-selection metadata. Probe decoding delegates
// embedded-field promotion, tags, and shadowing to the codec itself instead of
// maintaining a second approximation of its dominance rules.
func encodingJSONAcceptsWireField(structType reflect.Type, name string) bool {
	data, err := json.Marshal(map[string]any{name: nil})
	if err != nil {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(reflect.New(structType).Interface())
	return err == nil || !strings.HasPrefix(err.Error(), "json: unknown field ")
}

func jsonWireFieldNameKnown(known map[string]struct{}, name string) bool {
	for candidate := range known {
		// GITMOOT-IMPL: strings.EqualFold uses Unicode simple case folding, the same matching
		// relation encoding/json documents for folded field names.
		if strings.EqualFold(candidate, name) {
			return true
		}
	}
	return false
}

type outputTail struct {
	max  int
	data []byte
}

func (b *outputTail) Write(data []byte) (int, error) {
	count := len(data)
	b.data = append(b.data, data...)
	if b.max > 0 && len(b.data) > b.max {
		b.data = append(b.data[:0], b.data[len(b.data)-b.max:]...)
	}
	return count, nil
}

func (b *outputTail) String() string { return string(b.data) }

func writeProcessOutput(capture io.Writer, output io.Writer, data []byte) error {
	if _, err := capture.Write(data); err != nil {
		return err
	}
	if output == nil {
		return nil
	}
	written, err := output.Write(data)
	if err != nil {
		return err
	}
	if written != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

func envMap(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	result := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("invalid E2B envd environment entry %q", entry)
		}
		result[name] = value
	}
	return result, nil
}

func connectFrame(flag byte, payload []byte) []byte {
	framed := make([]byte, 5+len(payload))
	framed[0] = flag
	binary.BigEndian.PutUint32(framed[1:5], uint32(len(payload)))
	copy(framed[5:], payload)
	return framed
}

func readConnectFrame(reader io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(header[1:])
	if length > maxConnectFrameBytes {
		return 0, nil, &connectFrameSizeError{length: length}
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(reader, payload); err != nil {
		return 0, nil, err
	}
	return header[0], payload, nil
}

// connectFrameSizeError is a frame larger than this client accepts: a protocol
// answer, not a broken connection, so it is never reattached.
type connectFrameSizeError struct{ length uint32 }

func (e *connectFrameSizeError) Error() string {
	return fmt.Sprintf("Connect frame length %d exceeds %d bytes", e.length, maxConnectFrameBytes)
}

func requireConnectMediaType(headers http.Header) error {
	raw := strings.TrimSpace(headers.Get("Content-Type"))
	if raw == "" {
		return errors.New("missing Content-Type")
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return fmt.Errorf("invalid Content-Type %q", raw)
	}
	if !strings.EqualFold(mediaType, connectProtocolMediaType) {
		return fmt.Errorf("Content-Type %q is not %s", mediaType, connectProtocolMediaType)
	}
	return nil
}

func (e *Envd) endpoint(suffix string) (string, error) {
	base := strings.TrimSpace(e.resolveEndpoint(e.sandboxID, envdPort))
	parsed, err := url.Parse(base)
	if err != nil {
		return "", e.errorf(err, "parse E2B envd endpoint")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", e.errorf(nil, "E2B envd endpoint must be an absolute HTTP(S) URL without query or fragment")
	}
	return strings.TrimRight(parsed.String(), "/") + suffix, nil
}

func (e *Envd) authenticate(request *http.Request) {
	request.Header.Set("X-Access-Token", e.credential.token)
	if e.fixedHostRouting {
		request.Header.Set("E2b-Sandbox-Id", e.sandboxID)
		request.Header.Set("E2b-Sandbox-Port", strconv.Itoa(envdPort))
	}
}

func (e *Envd) errorf(cause error, format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	if cause != nil {
		message += ": " + cause.Error()
	}
	return &clientError{
		message: workflow.RedactedStderrTail(message, e.credential.token),
		match:   contextErrorIdentity(cause),
	}
}

// unreadableError is a response whose body could not be read. Once an error
// status arrived, a body that outlives the client's own bound is the
// provider's failure: only the caller's own end counts as a cancellation
// (#3275).
func (e *Envd) unreadableError(caller context.Context, status int, operation, call string, readErr error) error {
	err := e.errorf(readErr, "envd %s returned HTTP %d and its response could not be read", call, status)
	var failure *clientError
	if status != http.StatusOK && caller.Err() == nil && errors.As(err, &failure) {
		failure.match = nil
	}
	return e.statusError(status, operation, err)
}

// statusError tags an envd response error with its HTTP status. A read or size
// failure on a 200 is not a status answer, so it stays untagged.
func (e *Envd) statusError(status int, operation string, err error) error {
	if status == http.StatusOK {
		return err
	}
	return &HTTPStatusError{StatusCode: status, Operation: operation, Err: err}
}

var _ execbackend.Stream = (*Stream)(nil)
