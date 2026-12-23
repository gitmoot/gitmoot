package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/execbackend"
	"github.com/gitmoot/gitmoot/internal/execbackend/e2b"
)

const testAccessToken = "remote-envd-access-token-GITMOOT-IMPL"

func TestRemoteProvisionRequiresTTLAndRecordsOwnership(t *testing.T) {
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	backend.bootID = "boot-test"
	backend.pidNamespace = "pid:[test]"
	backend.ownerPID = 1234
	backend.ownerStart = "5678"

	if instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-zero"}); err == nil || instance != nil || !strings.Contains(err.Error(), "remote execution backend TTL must be positive") {
		t.Fatalf("Provision without TTL = %+v, %v; want refusal", instance, err)
	}
	if got := harness.createCount(); got != 0 {
		t.Fatalf("create calls after zero TTL = %d, want 0", got)
	}

	instance, err := backend.Provision(context.Background(), execbackend.JobScope{
		JobID:               "job-1",
		Attempt:             3,
		LifecycleGeneration: 9,
		DaemonFencingToken:  "daemon-fence-test",
		TTL:                 90 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if instance.ID != "sandbox-1" || instance.Workspace != workspacePath || instance.JobID != "job-1" || instance.LifecycleGeneration != 9 {
		t.Fatalf("instance = %+v", instance)
	}
	request := harness.lastCreate()
	if request.Timeout != 90 || request.Metadata[metadataJobID] != "job-1" || request.Metadata[metadataAttempt] != "3" || request.Metadata[metadataLifecycleGeneration] != "9" || request.Metadata[metadataDaemonFencingToken] != "daemon-fence-test" || request.Metadata[metadataBootID] != "boot-test" || request.Metadata[metadataOwnerPID] != "1234" || request.Metadata[metadataOwnerPIDNamespace] != "pid:[test]" || request.Metadata[metadataOwnerStartTime] != "5678" {
		t.Fatalf("create request = %+v", request)
	}
}

func TestRemoteExecRefusesEscapingDirAndDoesNotForwardOnStart(t *testing.T) {
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance := provisionAndSync(t, backend, testSourceRepo(t))

	for name, dir := range map[string]string{
		"empty":     "",
		"relative":  "relative",
		"sibling":   workspacePath + "-sibling",
		"traversal": workspacePath + "/../outside",
	} {
		t.Run(name, func(t *testing.T) {
			if stream, err := backend.Exec(context.Background(), instance, execbackend.Command{Name: "true", Dir: dir}); err == nil || stream != nil {
				t.Fatalf("Exec Dir %q = %+v, %v; want refusal", dir, stream, err)
			}
		})
	}
	started := false
	stream, err := backend.Exec(context.Background(), instance, execbackend.Command{
		Name:    "sh",
		Args:    []string{"-c", "printf remote-ok"},
		Dir:     workspacePath,
		OnStart: func(int) { started = true },
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := stream.Wait()
	if err != nil || result.Stdout != "remote-ok" {
		t.Fatalf("Wait = %+v, %v", result, err)
	}
	if started {
		t.Fatal("remote Exec forwarded sandbox PID to the host OnStart callback")
	}
}

func TestRemoteDestroyIsIdempotent(t *testing.T) {
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-1", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Destroy(context.Background(), instance); err != nil {
		t.Fatal(err)
	}
	if err := backend.Destroy(context.Background(), instance); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}
	if got := harness.deletedIDs(); !reflect.DeepEqual(got, []string{"sandbox-1"}) {
		t.Fatalf("deleted sandboxes = %v", got)
	}
}

func TestRemoteInstallInstanceFileUploadsInBoundedPartsAndVerifiesTheWhole(t *testing.T) {
	const partBytes = 7
	omp := execbackend.RuntimeOmpExecutablePath
	// GNU sha256sum escapes a file name holding a backslash in its output; the
	// verification must not depend on that.
	backslash := execbackend.RuntimeMaterialDir + `/bin/valid\name`
	for _, tc := range []struct {
		destination string
		size        int
	}{{omp, 5}, {omp, partBytes}, {omp, 4 * partBytes}, {omp, 4*partBytes + 2}, {backslash, 2*partBytes + 1}} {
		destination, size := tc.destination, tc.size
		t.Run(fmt.Sprintf("%s/bytes=%d", filepath.Base(destination), size), func(t *testing.T) {
			harness := newProviderHarness(t)
			backend := harness.backend(t)
			backend.partBytes = partBytes
			instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-parts", TTL: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			content := make([]byte, size)
			for i := range content {
				content[i] = byte('a' + i%26)
			}
			if _, err := backend.InstallInstanceFile(context.Background(), instance, destination, bytes.NewReader(content), 0o700); err != nil {
				t.Fatal(err)
			}
			harness.mu.Lock()
			requests := len(harness.uploads)
			for path, body := range harness.uploads {
				if len(body) > partBytes || len(body) == 0 {
					t.Errorf("upload %s carried %d bytes, want 1..%d", path, len(body), partBytes)
				}
			}
			harness.mu.Unlock()
			if want := (size + partBytes - 1) / partBytes; requests != want {
				t.Errorf("upload requests = %d, want %d", requests, want)
			}
			local := filepath.Join(filepath.Dir(harness.workspace), filepath.FromSlash(strings.TrimPrefix(destination, "/home/user/")))
			got, err := os.ReadFile(local)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, content) {
				t.Fatalf("assembled file = %q, want %q", got, content)
			}
			info, err := os.Stat(local)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o700 {
				t.Errorf("assembled file mode = %04o, want 0700", info.Mode().Perm())
			}
			leftovers, err := filepath.Glob(local + ".part-*")
			if err != nil {
				t.Fatal(err)
			}
			if len(leftovers) != 0 {
				t.Errorf("parts left beside the file: %v", leftovers)
			}
		})
	}
}

// The omp program is only uploaded when the image has no identical copy (#3296).
func TestRemoteInstallOmpUsesAnIdenticalCopyInTheImage(t *testing.T) {
	const host = "the omp program"
	for _, tc := range []struct {
		name, image string
		mode        os.FileMode
		uploads     int
	}{
		{"same", host, 0o644, 0},
		{"older and longer", "an older omp program", 0o755, 1},
		{"older and read-only", "an older omp program", 0o444, 1},
		{"cut short", host[:5], 0o755, 1},
		{"empty", "", 0o755, 1},
		{"none", "", 0, 1},
		{"unreadable", "/proc/self/mem", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newProviderHarness(t)
			backend := harness.backend(t)
			backend.imageOmp = filepath.Join(t.TempDir(), "omp")
			if tc.mode == 0 && tc.image != "" {
				backend.imageOmp = tc.image // a regular file whose read fails
			}
			if tc.mode != 0 {
				if err := os.WriteFile(backend.imageOmp, []byte(tc.image), tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-image-omp", TTL: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := backend.InstallInstanceFile(context.Background(), instance, execbackend.RuntimeOmpExecutablePath, strings.NewReader(host), 0o700); err != nil {
				t.Fatal(err)
			}
			harness.mu.Lock()
			uploads := len(harness.uploads)
			harness.mu.Unlock()
			if uploads != tc.uploads {
				t.Errorf("uploads = %d, want %d", uploads, tc.uploads)
			}
			local := filepath.Join(filepath.Dir(harness.workspace), strings.TrimPrefix(execbackend.RuntimeOmpExecutablePath, "/home/user/"))
			got, err := os.ReadFile(local)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(local)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != host || info.Mode().Perm() != 0o700 {
				t.Errorf("installed %q with mode %04o", got, info.Mode().Perm())
			}
			if _, err := os.Stat(local + ".image"); !os.IsNotExist(err) {
				t.Errorf("the image's copy was left beside omp: %v", err)
			}
		})
	}
}

func TestRemoteInstallInstanceFileRefusesAPartDamagedInFlight(t *testing.T) {
	destination := execbackend.RuntimeOmpExecutablePath
	for _, tc := range []struct {
		name    string
		damaged string
		content string
	}{
		{"later_part", destination + ".part-0002", "0123456789ab"},
		{"first_of_several", destination, "0123456789ab"},
		{"only_part", destination, "012"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newProviderHarness(t)
			harness.mutateUpload = func(path string, data []byte) []byte {
				if path == tc.damaged {
					return data[:len(data)-1]
				}
				return data
			}
			backend := harness.backend(t)
			backend.partBytes = 4
			instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-damaged", TTL: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			_, err = backend.InstallInstanceFile(context.Background(), instance, destination, strings.NewReader(tc.content), 0o700)
			if err == nil || !strings.Contains(err.Error(), "sha256") {
				t.Fatalf("InstallInstanceFile error = %v, want a sha256 mismatch", err)
			}
			local := filepath.Join(filepath.Dir(harness.workspace), filepath.FromSlash(strings.TrimPrefix(destination, "/home/user/")))
			if info, statErr := os.Stat(local); statErr == nil && info.Mode().Perm()&0o100 != 0 {
				t.Fatalf("damaged file was made executable (mode %04o)", info.Mode().Perm())
			}
		})
	}
}

// cancelAtEOF yields its data, then cancels the caller's context just before
// reporting EOF: a source that finishes while the upload is being cancelled.
type cancelAtEOF struct {
	data   *strings.Reader
	cancel context.CancelFunc
}

func (r *cancelAtEOF) Read(p []byte) (int, error) {
	n, err := r.data.Read(p)
	if err == io.EOF {
		r.cancel()
	}
	return n, err
}

func TestRemoteInstallInstanceFileHonorsCancellationAtAPartBoundary(t *testing.T) {
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	backend.partBytes = 4
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-cancel", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := &cancelAtEOF{data: strings.NewReader("0123"), cancel: cancel}
	if _, err := backend.InstallInstanceFile(ctx, instance, execbackend.RuntimeOmpExecutablePath, source, 0o700); !errors.Is(err, context.Canceled) {
		t.Fatalf("InstallInstanceFile error = %v, want context.Canceled", err)
	}
}

// resetOnceTransport models the proxy resetting an upload stream mid-body.
// The first attempt of each upload has sent some of its body when the stream
// is reset; Go's HTTP/2 transport then resends the request only when
// Request.GetBody can rewind it, and otherwise fails with the error
// AnySandbox reviews hit on 2026-12-15.
type resetOnceTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	seen map[string]bool
}

func (rt *resetOnceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Path != "/files" {
		return rt.base.RoundTrip(req)
	}
	path := req.URL.Query().Get("path")
	rt.mu.Lock()
	if rt.seen == nil {
		rt.seen = make(map[string]bool)
	}
	first := !rt.seen[path]
	rt.seen[path] = true
	rt.mu.Unlock()
	if !first {
		return rt.base.RoundTrip(req)
	}
	if req.Body != nil {
		_, _ = io.CopyN(io.Discard, req.Body, 2)
		_ = req.Body.Close()
	}
	if req.GetBody == nil {
		return nil, errors.New("http2: Transport: cannot retry err [stream error: stream ID 1; PROTOCOL_ERROR; received from peer] after Request.Body was written; define Request.GetBody to avoid this error")
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	retry := req.Clone(req.Context())
	retry.Body = body
	return rt.base.RoundTrip(retry)
}

// noSizeSeeker is seekable from where it stands but cannot report its end,
// like a pipe wrapped in a file type: the upload reads it as a stream.
type noSizeSeeker struct{ *bytes.Reader }

func (s noSizeSeeker) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return 0, errors.New("size unknown")
	}
	return s.Reader.Seek(offset, whence)
}

func TestRemoteInstallInstanceFileStreamsASourceWhoseSizeIsUnknown(t *testing.T) {
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	backend.partBytes = 4
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-nosize", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("0123456789")
	destination := execbackend.RuntimeOmpExecutablePath
	if _, err := backend.InstallInstanceFile(context.Background(), instance, destination, noSizeSeeker{bytes.NewReader(content)}, 0o700); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(filepath.Dir(harness.workspace), filepath.FromSlash(strings.TrimPrefix(destination, "/home/user/")))
	got, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("assembled file = %q, want %q", got, content)
	}
}

// readOnly hides every interface but Read, so the upload cannot cut
// it in place and must buffer it part by part.
type readOnly struct{ io.Reader }

func TestRemoteInstallInstanceFileResendsAPartAfterAStreamReset(t *testing.T) {
	const partBytes = 7
	content := []byte("0123456789abcdefghijklmnopqrstu") // 31 bytes: five parts
	for _, tc := range []struct {
		name   string
		source func() io.Reader
	}{
		{"seekable", func() io.Reader { return bytes.NewReader(content) }},
		{"seekable_from_offset", func() io.Reader {
			r := bytes.NewReader(append([]byte("skip"), content...))
			_, _ = r.Seek(4, io.SeekStart)
			return r
		}},
		{"stream", func() io.Reader { return readOnly{bytes.NewReader(content)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newProviderHarness(t)
			harness.resetUploads = true
			backend := harness.backend(t)
			backend.partBytes = partBytes
			instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-reset", TTL: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			destination := execbackend.RuntimeOmpExecutablePath
			if _, err := backend.InstallInstanceFile(context.Background(), instance, destination, tc.source(), 0o700); err != nil {
				t.Fatal(err)
			}
			local := filepath.Join(filepath.Dir(harness.workspace), filepath.FromSlash(strings.TrimPrefix(destination, "/home/user/")))
			got, err := os.ReadFile(local)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, content) {
				t.Fatalf("assembled file = %q, want %q", got, content)
			}
		})
	}
}

// failingUploads fails the first uploads: it holds a request until its
// deadline (status 0) or answers it with status.
type failingUploads struct {
	base     http.RoundTripper
	failures int
	status   int
	requests int
}

func (rt *failingUploads) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/files" {
		return rt.base.RoundTrip(req)
	}
	rt.requests++
	if rt.requests > rt.failures {
		return rt.base.RoundTrip(req)
	}
	_, _ = io.Copy(io.Discard, req.Body)
	if rt.status == 0 {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: rt.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("no")), Request: req}, nil
}

// #3304: a part that gets no answer, or a server error, is sent again whole.
// It ends after a few attempts, at once on a refusal, and when the run is
// cancelled.
func TestUploadPartSendsAStalledPartAgain3304(t *testing.T) {
	content := "0123456789"
	for _, tc := range []struct {
		name             string
		failures, status int
		cancelled, ok    bool
		requests         int
	}{
		{name: "stalled once", failures: 1, ok: true, requests: 2},
		{name: "bad gateway once", failures: 1, status: 502, ok: true, requests: 2},
		{name: "always stalled", failures: 100, requests: uploadPartAttempts},
		{name: "refused", failures: 1, status: 413, requests: 1},
		{name: "run cancelled", failures: 100, cancelled: true, requests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newProviderHarness(t)
			client := harness.envd.Client()
			transport := &failingUploads{base: client.Transport, failures: tc.failures, status: tc.status}
			client.Transport = transport
			backend := harness.backend(t)
			instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-stall", TTL: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			state, err := backend.stateFor(instance)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := 500 * time.Millisecond
			if tc.cancelled {
				timeout = time.Minute
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			part := io.NewSectionReader(strings.NewReader("skip"+content), 4, int64(len(content)))
			err = uploadPart(ctx, state.envd, "/home/user/part", part, timeout)
			if (err == nil) != tc.ok || transport.requests != tc.requests {
				t.Fatalf("uploadPart = %v after %d requests, want ok=%v after %d", err, transport.requests, tc.ok, tc.requests)
			}
			if got := string(harness.uploads["/home/user/part"]); tc.ok && got != content {
				t.Fatalf("uploaded %q, want %q", got, content)
			}
		})
	}
}

func TestPathBelowHandlesRootAndTrailingSlashHomes(t *testing.T) {
	for _, tc := range []struct {
		home, destination, relative string
		ok                          bool
	}{
		{"/home/user", "/home/user/.gitmoot/runtime/bin/omp", ".gitmoot/runtime/bin/omp", true},
		{"/home/user/", "/home/user/f", "f", true},
		{"/", "/f", "f", true},
		{"/", "/home/user/f", "home/user/f", true},
		{"/home/user", "/home/user", "", false},
		{"/home/user", "/home/username/f", "", false},
		{"/home/user", "/etc/passwd", "", false},
	} {
		_, relative, ok := pathBelow(tc.home, tc.destination)
		if ok != tc.ok || (ok && relative != tc.relative) {
			t.Errorf("pathBelow(%q, %q) = %q, %v; want %q, %v", tc.home, tc.destination, relative, ok, tc.relative, tc.ok)
		}
	}
}

func TestRemoteInstallCredentialMaterialUploadsProtectedBrokerOnlyBundle(t *testing.T) {
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-credential", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	material := execbackend.CredentialMaterial{
		CACertificate: []byte("ca-certificate"), ClientCertificate: []byte("client-certificate"),
		ClientPrivateKey: []byte("ephemeral-client-private-key"), ClientConfig: []byte("broker-client-config"),
	}
	if err := backend.InstallCredentialMaterial(context.Background(), instance, material); err != nil {
		t.Fatal(err)
	}
	harness.mu.Lock()
	defer harness.mu.Unlock()
	want := map[string][]byte{
		execbackend.CredentialCACertificatePath:     material.CACertificate,
		execbackend.CredentialClientCertificatePath: material.ClientCertificate,
		execbackend.CredentialClientPrivateKeyPath:  material.ClientPrivateKey,
		execbackend.CredentialClientConfigPath:      material.ClientConfig,
	}
	if !reflect.DeepEqual(harness.uploads, want) {
		t.Fatalf("credential uploads = %#v, want paths and byte-identical material", harness.uploads)
	}
	if !harness.credentialModeApplied {
		t.Fatal("credential material permissions were not applied")
	}
}

func TestRemoteReapScopesOwnerLivenessToPIDNamespace(t *testing.T) {
	harness := newProviderHarness(t)
	reaper := harness.backend(t)
	if reaper.bootID == "" || reaper.pidNamespace == "" || reaper.ownerStart == "" {
		t.Fatalf("owner identity is incomplete: boot=%q namespace=%q start=%q", reaper.bootID, reaper.pidNamespace, reaper.ownerStart)
	}

	const foreignPID = 2147483646
	foreignOwner := harness.backend(t)
	foreignOwner.bootID = reaper.bootID
	foreignOwner.pidNamespace = "pid:[foreign-container]"
	foreignOwner.ownerPID = foreignPID
	foreignOwner.ownerStart = "foreign-start"
	if _, err := foreignOwner.Provision(context.Background(), execbackend.JobScope{JobID: "foreign-live", TTL: time.Minute}); err != nil {
		t.Fatal(err)
	}
	foreignMetadata := harness.lastCreate().Metadata

	realOwnerAlive := reaper.ownerAlive
	reaper.ownerAlive = func(pid int, bootID, startTime string) bool {
		if pid == foreignPID {
			// This models a live PID that is invisible from the reaper's namespace.
			return false
		}
		return realOwnerAlive(pid, bootID, startTime)
	}
	ownerPID := fmt.Sprintf("%d", reaper.ownerPID)
	harness.setInventory([]e2b.Sandbox{
		{ID: "foreign-boot", TemplateID: "template-test", State: "running", Metadata: map[string]string{
			metadataBootID: "boot-foreign", metadataOwnerPIDNamespace: reaper.pidNamespace, metadataOwnerPID: "2147483647", metadataOwnerStartTime: "1",
		}},
		{ID: "foreign-namespace-live", TemplateID: "template-test", State: "running", Metadata: foreignMetadata},
		{ID: "missing-namespace", TemplateID: "template-test", State: "paused", Metadata: map[string]string{
			metadataBootID: reaper.bootID, metadataOwnerPID: "2147483647", metadataOwnerStartTime: "1",
		}},
		{ID: "live-local", TemplateID: "template-test", State: "running", Metadata: map[string]string{
			metadataBootID: reaper.bootID, metadataOwnerPIDNamespace: reaper.pidNamespace, metadataOwnerPID: ownerPID, metadataOwnerStartTime: reaper.ownerStart,
		}},
		{ID: "stale-local", TemplateID: "template-test", State: "paused", Metadata: map[string]string{
			metadataBootID: reaper.bootID, metadataOwnerPIDNamespace: reaper.pidNamespace, metadataOwnerPID: "2147483647", metadataOwnerStartTime: "2",
		}},
		{ID: "missing-start", TemplateID: "template-test", State: "running", Metadata: map[string]string{
			metadataBootID: reaper.bootID, metadataOwnerPIDNamespace: reaper.pidNamespace, metadataOwnerPID: "2147483647",
		}},
		{ID: "invalid-owner", TemplateID: "template-test", State: "running", Metadata: map[string]string{
			metadataBootID: reaper.bootID, metadataOwnerPIDNamespace: reaper.pidNamespace, metadataOwnerPID: "0", metadataOwnerStartTime: "2",
		}},
		{ID: "malformed-generation", TemplateID: "template-test", State: "running", Metadata: map[string]string{
			metadataJobID: "malformed", metadataAttempt: "1", metadataLifecycleGeneration: "not-an-integer",
			metadataDaemonFencingToken: "fence-malformed", metadataBootID: reaper.bootID,
		}},
	})

	report, err := reaper.ReapInventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !report.InventoryObserved || report.InventoryComplete {
		t.Fatalf("E2B inventory authority = observed:%v complete:%v, want true/false", report.InventoryObserved, report.InventoryComplete)
	}
	if len(report.Destroyed) != 0 {
		t.Fatalf("provider deleted without ledger authority: %v", report.Destroyed)
	}
	var foundForeignOwner, foundMalformedGeneration, foundOldBoot, foundStaleLocal bool
	for _, instance := range report.Inventory {
		switch instance.ID {
		case "foreign-boot":
			foundOldBoot = true
			if !instance.Reapable {
				t.Fatal("prior boot was not identified as a candidate for ledger-gated recovery")
			}
		case "foreign-namespace-live":
			foundForeignOwner = true
			if instance.JobID != "foreign-live" || instance.Attempt != 1 || instance.LifecycleGeneration != 0 || instance.BootID != reaper.bootID || instance.Reapable {
				t.Fatalf("inventory identity = %+v", instance)
			}
		case "stale-local":
			foundStaleLocal = true
			if !instance.Reapable {
				t.Fatal("dead local owner was not identified as a recovery candidate")
			}
		case "live-local", "missing-namespace", "missing-start", "invalid-owner":
			if instance.Reapable {
				t.Fatalf("live or unprovable owner was marked reapable: %+v", instance)
			}
		case "malformed-generation":
			foundMalformedGeneration = true
			if instance.LifecycleGeneration != -1 {
				t.Fatalf("malformed generation identity = %+v, want unmatchable generation -1", instance)
			}
		}
	}
	if !foundForeignOwner || !foundMalformedGeneration || !foundOldBoot || !foundStaleLocal {
		t.Fatalf("inventory omitted a sandbox: %+v", report.Inventory)
	}
	if got := harness.deletedIDs(); len(got) != 0 {
		t.Fatalf("provider deleted without local ledger ownership: %v", got)
	}

	// GITMOOT-IMPL: kills R34, which makes two absent namespace identities
	// compare equal and reopens cross-container reaping.
	blindHarness := newProviderHarness(t)
	blindHarness.setInventory([]e2b.Sandbox{{
		ID: "legacy-no-ns", TemplateID: "template-test", State: "running", Metadata: map[string]string{
			metadataBootID: "boot-blind", metadataOwnerPID: "2147483647", metadataOwnerStartTime: "1",
		},
	}})
	blindReaper := blindHarness.backend(t)
	blindReaper.bootID = "boot-blind"
	blindReaper.pidNamespace = ""
	blindReaper.ownerAlive = func(int, string, string) bool { return false }
	blindReport, err := blindReaper.ReapInventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(blindReport.Inventory) != 1 || blindReport.Inventory[0].Reapable || len(blindHarness.deletedIDs()) != 0 {
		t.Fatalf("blind reaper admitted namespace-less sandbox: %+v deleted=%v", blindReport, blindHarness.deletedIDs())
	}
}

// GITMOOT-IMPL: kills MA, removal of git apply from syncWorkspaceScript.
func TestRemoteSyncInAppliesHostChanges(t *testing.T) {
	source := testSourceRepo(t)
	harness := newProviderHarness(t)
	provisionAndSync(t, harness.backend(t), source)

	for name, want := range map[string]string{
		"input.txt":           "host input change\n",
		"input-untracked.txt": "host untracked input\n",
	} {
		data, err := os.ReadFile(filepath.Join(harness.workspace, name))
		if err != nil {
			t.Fatalf("read synced %s: %v", name, err)
		}
		if string(data) != want {
			t.Fatalf("synced %s = %q, want %q", name, data, want)
		}
	}
}

// #3040: a workspace archive larger than one upload request still lands whole,
// so the real sync script unpacks it and the host changes arrive.
func TestRemoteSyncInAssemblesAnArchiveSentInParts(t *testing.T) {
	source := testSourceRepo(t)
	harness := newProviderHarness(t)
	backend := harness.backend(t)
	backend.partBytes = 512
	provisionAndSync(t, backend, source)

	harness.mu.Lock()
	parts := 0
	for path := range harness.uploads {
		if strings.HasPrefix(path, syncArchivePath+".part-") {
			parts++
		}
	}
	harness.mu.Unlock()
	if parts == 0 {
		t.Fatal("archive went up in one request; lower partBytes so this test exercises assembly")
	}
	data, err := os.ReadFile(filepath.Join(harness.workspace, "input.txt"))
	if err != nil {
		t.Fatalf("read synced input.txt: %v", err)
	}
	if string(data) != "host input change\n" {
		t.Fatalf("synced input.txt = %q", data)
	}
}

// #2281: a remote review must sit ON the exact head commit, with the review
// base present locally, or it can only end blocked ("commit <head> is absent
// locally"). The guest gets that history without anything from which a
// credential could be read: no host .git directory, config or remote.
func TestRemoteSyncInShipsExactHeadAndReviewBase(t *testing.T) {
	const secret = "ghs_GITMOOT2281secretTOKEN"
	source := testSourceRepo(t)
	testGit(t, source, "add", "-A")
	testGit(t, source, "commit", "-q", "-m", "review base")
	base := strings.TrimSpace(testGit(t, source, "rev-parse", "HEAD"))
	// A merged side branch puts more than one path between head and base.
	testGit(t, source, "switch", "-q", "-c", "side")
	testWriteFile(t, source, "side.txt", []byte("side change\n"), 0o644)
	testGit(t, source, "add", "-A")
	testGit(t, source, "commit", "-q", "-m", "side change")
	testGit(t, source, "switch", "-q", "-")
	testWriteFile(t, source, "input.txt", []byte("reviewed change\n"), 0o644)
	testWriteFile(t, source, "review-new.txt", []byte("new review file\n"), 0o644)
	testGit(t, source, "add", "-A")
	testGit(t, source, "commit", "-q", "-m", "review change")
	testGit(t, source, "merge", "-q", "--no-ff", "-m", "merge side", "side")
	head := strings.TrimSpace(testGit(t, source, "rev-parse", "HEAD"))
	testGit(t, source, "remote", "add", "origin", "https://x-access-token:"+secret+"@github.com/owner/repo.git")
	testGit(t, source, "config", "http.https://github.com/.extraheader", "AUTHORIZATION: basic "+secret)

	harness := newProviderHarness(t)
	backend := harness.backend(t)
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "review-job", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	// Host scratch can be unavailable while the review worktree's mounted
	// filesystem is healthy. Exact-history transport must use that workspace
	// rather than requiring another local-disk copy.
	t.Setenv("TMPDIR", filepath.Join(source, "unavailable-host-tmp"))
	if err := backend.SyncIn(context.Background(), instance, execbackend.Materials{
		SourceWorktree: source,
		DiffBaseHEAD:   base,
	}); err != nil {
		t.Fatal(err)
	}

	if got := strings.TrimSpace(testGit(t, harness.workspace, "rev-parse", "HEAD")); got != head {
		t.Fatalf("instance HEAD = %s, want exact head %s", got, head)
	}
	testGit(t, harness.workspace, "cat-file", "-e", base+"^{commit}")
	// Ordinary git, with no remote, names the review base and its diff.
	if got := strings.TrimSpace(testGit(t, harness.workspace, "rev-parse", "@{upstream}")); got != base {
		t.Fatalf("instance @{upstream} = %s, want review base %s", got, base)
	}
	changed := strings.Fields(testGit(t, harness.workspace, "diff", "--name-only", "@{upstream}", "HEAD", "--"))
	if want := []string{"input.txt", "review-new.txt", "side.txt"}; !reflect.DeepEqual(changed, want) {
		t.Fatalf("instance review diff %s..HEAD files = %v, want %v", base, changed, want)
	}
	if got, want := testGit(t, harness.workspace, "rev-list", base+"..HEAD"), testGit(t, source, "rev-list", base+".."+head); got != want {
		t.Fatalf("instance review history =\n%s\nwant\n%s", got, want)
	}
	if status := testGit(t, harness.workspace, "status", "--porcelain"); status != "" {
		t.Fatalf("instance exact-head checkout is dirty: %q", status)
	}
	if remotes := testGit(t, harness.workspace, "remote"); remotes != "" {
		t.Fatalf("instance repository has remotes %q", remotes)
	}
	guestConfig, err := os.ReadFile(filepath.Join(harness.workspace, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(guestConfig), secret) {
		t.Fatalf("instance git config carries the host credential:\n%s", guestConfig)
	}
	archive := harness.uploads[syncArchivePath]
	if len(archive) == 0 {
		t.Fatal("workspace archive was not uploaded")
	}
	for name, content := range readTestArchive(t, archive) {
		if name != "objects" && !strings.HasPrefix(name, "objects/") && name != "shallow" && name != "changes.patch" {
			t.Fatalf("workspace archive carries %q outside the object store", name)
		}
		if bytes.Contains(content, []byte(secret)) {
			t.Fatalf("workspace archive entry %q carries the host credential", name)
		}
	}
}

// A workspace that did not land on the exact host commit is refused rather
// than handed to a runtime that would review something else as that head.
func TestRemoteSyncInRefusesWorkspaceOffExactHead(t *testing.T) {
	source := testSourceRepo(t)
	harness := newProviderHarness(t)
	harness.syncReportsHEAD = strings.Repeat("a", 40)
	backend := harness.backend(t)
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "review-job", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.SyncIn(context.Background(), instance, execbackend.Materials{SourceWorktree: source}); err == nil {
		t.Fatal("SyncIn accepted an instance HEAD that is not the exact host HEAD")
	}
	if _, err := backend.Exec(context.Background(), instance, execbackend.Command{Name: "true", Dir: workspacePath}); err == nil || !strings.Contains(err.Error(), "has not been synced") {
		t.Fatal("Exec ran in a workspace whose sync was refused")
	}
}

func provisionAndSync(t *testing.T, backend *Backend, source string) *execbackend.Instance {
	t.Helper()
	instance, err := backend.Provision(context.Background(), execbackend.JobScope{JobID: "job-1", LifecycleGeneration: 2, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.SyncIn(context.Background(), instance, execbackend.Materials{SourceWorktree: source}); err != nil {
		t.Fatal(err)
	}
	return instance
}

func testSourceRepo(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "source")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, root, "init", "-q")
	testGit(t, root, "config", "user.email", "tests@gitmoot.local")
	testGit(t, root, "config", "user.name", "Gitmoot Tests")
	testWriteFile(t, root, "tracked.txt", []byte("original\n"), 0o644)
	testWriteFile(t, root, "deleted.txt", []byte("delete me\n"), 0o644)
	testWriteFile(t, root, "script.sh", []byte("#!/bin/sh\n"), 0o644)
	testWriteFile(t, root, "input.txt", []byte("base input\n"), 0o644)
	if err := os.Symlink("deleted.txt", filepath.Join(root, "tracked-link")); err != nil {
		t.Fatal(err)
	}
	testGit(t, root, "add", "-A")
	testGit(t, root, "commit", "-q", "-m", "base")
	testWriteFile(t, root, "input.txt", []byte("host input change\n"), 0o644)
	testWriteFile(t, root, "input-untracked.txt", []byte("host untracked input\n"), 0o644)
	return root
}

func testWriteFile(t *testing.T, root, name string, data []byte, mode os.FileMode) {
	t.Helper()
	filePath := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, data, mode); err != nil {
		t.Fatal(err)
	}
}

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

type createRequest struct {
	TemplateID string            `json:"templateID"`
	Timeout    int               `json:"timeout"`
	Metadata   map[string]string `json:"metadata"`
	// RouterPrefer is the create request's X-Router-Prefer header (#3033).
	RouterPrefer string `json:"-"`
}

type providerHarness struct {
	t *testing.T

	mu                    sync.Mutex
	creates               []createRequest
	deleted               []string
	inventory             []e2b.Sandbox
	uploads               map[string][]byte
	credentialModeApplied bool

	// mutateUpload, when set, rewrites an upload's bytes before they land:
	// a request the proxy or provider damaged in flight.
	mutateUpload func(path string, data []byte) []byte

	// syncReportsHEAD, when set, is what the instance claims its synced HEAD
	// is instead of running the sync script: a provider-side workspace that
	// did not land on the exact host commit.
	syncReportsHEAD string

	// dropStart, when it matches a Start request's args, cuts that Start
	// stream after half of the process's stdout, the way a provider restart
	// cut a live review (#3047); Connect then reports only the process end, so
	// the rest of its output is lost from the stream.
	dropStart func(args []string) bool
	detached  *testDetachedProcess
	// refuseConnect answers Connect with a 404: the process cannot be
	// reattached, so the run ends with what was streamed before the cut.
	refuseConnect bool
	// garbleStart, when it matches a Start request's args, answers that Start
	// with an event envd's client does not know after the start event, and
	// no end: a protocol error while the process may still run.
	garbleStart func(args []string) bool
	// resetUploads makes the envd transport reset every upload stream once,
	// after part of its body was sent, then retry it the way Go's HTTP/2
	// transport retries a peer PROTOCOL_ERROR: only through Request.GetBody.
	resetUploads bool

	workspace string
	control   *httptest.Server
	envd      *httptest.Server
}

func newProviderHarness(t *testing.T) *providerHarness {
	t.Helper()
	harness := &providerHarness{t: t, workspace: filepath.Join(t.TempDir(), "workspace"), uploads: make(map[string][]byte)}
	harness.control = httptest.NewServer(http.HandlerFunc(harness.serveControl))
	harness.envd = httptest.NewServer(http.HandlerFunc(harness.serveEnvd))
	t.Cleanup(harness.control.Close)
	t.Cleanup(harness.envd.Close)
	return harness
}

func (h *providerHarness) backend(t *testing.T) *Backend {
	t.Helper()
	client, err := e2b.NewClient("api-key-GITMOOT-IMPL", e2b.Options{BaseURL: h.control.URL, HTTPClient: h.control.Client()})
	if err != nil {
		t.Fatal(err)
	}
	envdClient := h.envd.Client()
	if h.resetUploads {
		copied := *envdClient
		copied.Transport = &resetOnceTransport{base: envdClient.Transport}
		envdClient = &copied
	}
	backend, err := NewBackend(client, Options{
		TemplateID: "template-test",
		Envd: e2b.EnvdOptions{
			HTTPClient:       envdClient,
			EndpointResolver: func(string, int) string { return h.envd.URL },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func (h *providerHarness) serveControl(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
		var request createRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			h.t.Errorf("decode create request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		request.RouterPrefer = r.Header.Get(e2b.RouterPreferHeader)
		h.mu.Lock()
		h.creates = append(h.creates, request)
		id := fmt.Sprintf("sandbox-%d", len(h.creates))
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sandboxID": id, "templateID": request.TemplateID, "envdAccessToken": testAccessToken, "domain": nil,
		})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
		id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
		h.mu.Lock()
		h.deleted = append(h.deleted, id)
		h.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
		h.mu.Lock()
		inventory := append([]e2b.Sandbox(nil), h.inventory...)
		h.mu.Unlock()
		items := make([]map[string]any, 0, len(inventory))
		for _, sandbox := range inventory {
			items = append(items, listedSandboxJSON(sandbox))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(items)
	default:
		h.t.Errorf("unexpected control request: %s %s", r.Method, r.URL.String())
		http.NotFound(w, r)
	}
}

func (h *providerHarness) serveEnvd(w http.ResponseWriter, r *http.Request) {
	if got := r.Header.Get("X-Access-Token"); got != testAccessToken {
		h.t.Errorf("X-Access-Token = %q", got)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/files":
		if got := r.URL.Query().Get("username"); got != "user" {
			h.t.Errorf("upload username = %q", got)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			h.t.Errorf("read upload: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		remotePath := r.URL.Query().Get("path")
		if h.mutateUpload != nil {
			data = h.mutateUpload(remotePath, data)
		}
		// Land the upload where the instance would see it, so the REAL sync
		// script runs against it instead of a Go re-implementation.
		if strings.HasPrefix(remotePath, "/home/user/") {
			local := filepath.Join(filepath.Dir(h.workspace), filepath.FromSlash(strings.TrimPrefix(remotePath, "/home/user/")))
			if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
				h.t.Errorf("stage upload: %v", err)
			} else if err := os.WriteFile(local, data, 0o600); err != nil {
				h.t.Errorf("stage upload: %v", err)
			}
		}
		h.mu.Lock()
		h.uploads[remotePath] = append([]byte(nil), data...)
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
		h.serveStart(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Connect":
		h.serveConnect(w)
	default:
		h.t.Errorf("unexpected envd request: %s %s", r.Method, r.URL.String())
		http.NotFound(w, r)
	}
}

func (h *providerHarness) serveStart(w http.ResponseWriter, r *http.Request) {
	_, body, err := readTestConnectFrame(r.Body)
	if err != nil {
		h.t.Errorf("read Start frame: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var request struct {
		Process struct {
			Command string            `json:"cmd"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"envs"`
			Dir     string            `json:"cwd"`
		} `json:"process"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		h.t.Errorf("decode Start request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	stdout, stderr, exitCode, providerError := h.runProcess(r.Context(), request.Process.Command, request.Process.Args, request.Process.Dir, request.Process.Env)
	w.Header().Set("Content-Type", "application/connect+json")
	writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 42}}})
	// Flushed at once, as envd sends it: a test that then stalls the stream
	// stalls an established one, past the client's handshake.
	w.(http.Flusher).Flush()
	h.mu.Lock()
	garble := h.garbleStart != nil && h.garbleStart(request.Process.Args)
	h.mu.Unlock()
	if garble {
		writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"bogus": map[string]any{}}})
		writeTestConnectJSON(h.t, w, 2, map[string]any{})
		return
	}
	status := fmt.Sprintf("exit status %d", exitCode)
	h.mu.Lock()
	const testDataFrameBytes = 1 << 20
	drop := h.dropStart != nil && h.dropStart(request.Process.Args)
	if drop {
		h.detached = &testDetachedProcess{exitCode: exitCode, status: status, providerError: providerError}
	}
	h.mu.Unlock()
	if drop {
		for half := range slices.Chunk(stdout[:len(stdout)/2], testDataFrameBytes) {
			writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"data": map[string]any{"stdout": half}}})
		}
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	for len(stdout) > 0 {
		count := min(len(stdout), testDataFrameBytes)
		writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"data": map[string]any{"stdout": stdout[:count]}}})
		stdout = stdout[count:]
	}
	for len(stderr) > 0 {
		count := min(len(stderr), testDataFrameBytes)
		writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"data": map[string]any{"stderr": stderr[:count]}}})
		stderr = stderr[count:]
	}
	writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"end": map[string]any{
		"exitCode": exitCode, "exited": true, "status": status, "error": providerError,
	}}})
	writeTestConnectJSON(h.t, w, 2, map[string]any{})
}

// testDetachedProcess is the end of a process whose Start stream dropStart cut.
type testDetachedProcess struct {
	exitCode      int
	status        string
	providerError string
}

// serveConnect reattaches to the process dropStart detached. The process has
// already ended, so the new stream carries only its end: every byte it wrote
// after the cut is gone from the stream.
func (h *providerHarness) serveConnect(w http.ResponseWriter) {
	h.mu.Lock()
	detached, refuse := h.detached, h.refuseConnect
	h.detached = nil
	h.mu.Unlock()
	if refuse {
		http.NotFound(w, nil)
		return
	}
	if detached == nil {
		h.t.Errorf("Connect with no detached process")
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "application/connect+json")
	writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 42}}})
	writeTestConnectJSON(h.t, w, 0, map[string]any{"event": map[string]any{"end": map[string]any{
		"exitCode": detached.exitCode, "exited": true, "status": detached.status, "error": detached.providerError,
	}}})
	writeTestConnectJSON(h.t, w, 2, map[string]any{})
}

func (h *providerHarness) runProcess(ctx context.Context, command string, args []string, remoteDir string, env map[string]string) ([]byte, []byte, int, string) {
	if command == "sh" && len(args) == 2 && args[0] == "-c" && strings.Contains(args[1], "chmod 700 "+execbackend.CredentialMaterialDir) {
		h.mu.Lock()
		h.credentialModeApplied = true
		h.mu.Unlock()
		return nil, nil, 0, ""
	}
	if command == "sh" && len(args) >= 2 && args[1] == syncWorkspaceScript {
		h.mu.Lock()
		reported := h.syncReportsHEAD
		h.mu.Unlock()
		if reported != "" {
			return []byte(reported + "\n"), nil, 0, ""
		}
	}
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = h.localDir(remoteDir)
	cmd.Env = os.Environ()
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		cmd.Env = append(cmd.Env, key+"="+env[key])
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), stderr.Bytes(), 0, ""
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// Real envd reports "exit status N" here; stderr arrives only as data frames.
		return stdout.Bytes(), stderr.Bytes(), exitErr.ExitCode(), exitErr.Error()
	}
	return stdout.Bytes(), stderr.Bytes(), 1, err.Error()
}

func (h *providerHarness) localDir(remoteDir string) string {
	if remoteDir == workspacePath {
		return h.workspace
	}
	if strings.HasPrefix(remoteDir, workspacePath+"/") {
		return filepath.Join(h.workspace, filepath.FromSlash(strings.TrimPrefix(remoteDir, workspacePath+"/")))
	}
	return filepath.Dir(h.workspace)
}

func (h *providerHarness) setInventory(inventory []e2b.Sandbox) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.inventory = append([]e2b.Sandbox(nil), inventory...)
}

func (h *providerHarness) createCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.creates)
}

func (h *providerHarness) lastCreate() createRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.creates[len(h.creates)-1]
}

func (h *providerHarness) deletedIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.deleted...)
}

func listedSandboxJSON(sandbox e2b.Sandbox) map[string]any {
	return map[string]any{
		"sandboxID": sandbox.ID, "templateID": sandbox.TemplateID,
		"startedAt": time.Unix(1, 0).UTC().Format(time.RFC3339),
		"endAt":     time.Unix(3601, 0).UTC().Format(time.RFC3339),
		"cpuCount":  1, "memoryMB": 128, "diskSizeMB": 512,
		"envdVersion": "test", "state": sandbox.State, "metadata": sandbox.Metadata,
	}
}

func readTestConnectFrame(reader io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(header[1:])
	body := make([]byte, int(length))
	if _, err := io.ReadFull(reader, body); err != nil {
		return 0, nil, err
	}
	return header[0], body, nil
}

func writeTestConnectJSON(t *testing.T, writer io.Writer, flag byte, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var header [5]byte
	header[0] = flag
	binary.BigEndian.PutUint32(header[1:], uint32(len(body)))
	if _, err := writer.Write(append(header[:], body...)); err != nil {
		t.Fatal(err)
	}
}

// readTestArchive returns every entry of an uploaded workspace archive.
func readTestArchive(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	gzipReader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	entries := make(map[string][]byte)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(tarReader)
		if err != nil {
			t.Fatal(err)
		}
		entries[header.Name] = content
	}
}
