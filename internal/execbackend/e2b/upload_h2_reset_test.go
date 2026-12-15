package e2b

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// resetFirstStreamH2 is a raw-frame cleartext HTTP/2 server. It resets the
// first request stream with PROTOCOL_ERROR once that request's whole body has
// arrived (so a resend needs Request.GetBody), and answers every later stream
// 200 after recording its body: the proxy behaviour behind #3214.
type resetFirstStreamH2 struct {
	t       *testing.T
	ln      net.Listener
	streams atomic.Int32
	mu      sync.Mutex
	bodies  [][]byte
}

func newResetFirstStreamH2(t *testing.T) *resetFirstStreamH2 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &resetFirstStreamH2{t: t, ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *resetFirstStreamH2) completed() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.bodies...)
}

func writeH2Frame(w io.Writer, kind, flags byte, stream uint32, payload []byte) error {
	header := make([]byte, 9, 9+len(payload))
	header[0], header[1], header[2] = byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
	header[3], header[4] = kind, flags
	binary.BigEndian.PutUint32(header[5:], stream&0x7fffffff)
	_, err := w.Write(append(header, payload...))
	return err
}

func (s *resetFirstStreamH2) serve(conn net.Conn) {
	defer conn.Close()
	preface := make([]byte, len(http2ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil || string(preface) != http2ClientPreface {
		return
	}
	if writeH2Frame(conn, 0x4, 0, 0, nil) != nil { // SETTINGS
		return
	}
	reset := map[uint32]bool{}
	bodies := map[uint32][]byte{}
	header := make([]byte, 9)
	for {
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		length := int(header[0])<<16 | int(header[1])<<8 | int(header[2])
		kind, flags := header[3], header[4]
		stream := binary.BigEndian.Uint32(header[5:]) & 0x7fffffff
		payload := make([]byte, length)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return
		}
		switch kind {
		case 0x4: // SETTINGS
			if flags&0x1 == 0 && writeH2Frame(conn, 0x4, 0x1, 0, nil) != nil {
				return
			}
		case 0x1: // HEADERS
			if s.streams.Add(1) == 1 {
				reset[stream] = true
			}
			bodies[stream] = []byte{}
		case 0x0: // DATA
			if _, open := bodies[stream]; !open {
				continue
			}
			bodies[stream] = append(bodies[stream], payload...)
			if flags&0x1 == 0 {
				continue
			}
			body := bodies[stream]
			delete(bodies, stream)
			if reset[stream] {
				code := binary.BigEndian.AppendUint32(nil, 0x1) // PROTOCOL_ERROR
				if writeH2Frame(conn, 0x3, 0, stream, code) != nil {
					return
				}
				continue
			}
			s.mu.Lock()
			s.bodies = append(s.bodies, body)
			s.mu.Unlock()
			// HPACK static index 8 is ":status: 200"; END_STREAM|END_HEADERS.
			if writeH2Frame(conn, 0x1, 0x5, stream, []byte{0x88}) != nil {
				return
			}
		case 0x7: // GOAWAY
			return
		}
	}
}

const http2ClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

// withoutGetBody hides Request.GetBody from the transport below, so it cannot
// resend after a stream reset: how Go releases after 1.26 behave for a peer
// PROTOCOL_ERROR. Only Upload's own resend can then recover.
type withoutGetBody struct {
	base  http.RoundTripper
	calls atomic.Int32
}

func (w *withoutGetBody) RoundTrip(req *http.Request) (*http.Response, error) {
	w.calls.Add(1)
	clone := req.Clone(req.Context())
	clone.GetBody = nil
	return w.base.RoundTrip(clone)
}

func TestUploadResendsAfterARealHTTP2StreamReset(t *testing.T) {
	content := strings.Repeat("omp-runtime-", 4096)
	for _, tc := range []struct {
		name       string
		hideRetry  bool
		body       func() io.Reader
		wantErr    bool
		wantCalls  int32
		wantStream int32
	}{
		// Whichever layer resends, the upload lands once and whole.
		{name: "section", body: func() io.Reader { return io.NewSectionReader(strings.NewReader(content), 0, int64(len(content))) }, wantStream: 2},
		// With the transport unable to resend, Upload must.
		{name: "upload_resends_section", hideRetry: true, body: func() io.Reader { return io.NewSectionReader(strings.NewReader(content), 0, int64(len(content))) }, wantCalls: 2, wantStream: 2},
		{name: "upload_resends_bytes", hideRetry: true, body: func() io.Reader { return bytes.NewReader([]byte(content)) }, wantCalls: 2, wantStream: 2},
		// A body that cannot be rewound is never resent.
		{name: "stream_is_sent_once", hideRetry: true, body: func() io.Reader { return struct{ io.Reader }{strings.NewReader(content)} }, wantErr: true, wantCalls: 1, wantStream: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newResetFirstStreamH2(t)
			transport := &http.Transport{Protocols: new(http.Protocols)}
			transport.Protocols.SetUnencryptedHTTP2(true)
			t.Cleanup(transport.CloseIdleConnections)
			var rt http.RoundTripper = transport
			hidden := &withoutGetBody{base: transport}
			if tc.hideRetry {
				rt = hidden
			}
			envd, err := NewEnvd(Sandbox{ID: "sbx-h2"}, EnvdCredential{token: testEnvdToken}, EnvdOptions{
				HTTPClient:       &http.Client{Transport: rt},
				RequestTimeout:   5 * time.Second,
				UploadTimeout:    10 * time.Second,
				EndpointResolver: func(string, int) string { return "http://" + server.ln.Addr().String() },
			})
			if err != nil {
				t.Fatal(err)
			}
			err = envd.Upload(context.Background(), "/home/user/bin/omp", tc.body())
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "PROTOCOL_ERROR") {
					t.Fatalf("Upload error = %v, want the stream reset", err)
				}
			} else if err != nil {
				t.Fatalf("Upload: %v", err)
			}
			if tc.hideRetry && hidden.calls.Load() != tc.wantCalls {
				t.Errorf("transport round trips = %d, want %d", hidden.calls.Load(), tc.wantCalls)
			}
			if got := server.streams.Load(); got != tc.wantStream {
				t.Errorf("request streams = %d, want %d", got, tc.wantStream)
			}
			got := server.completed()
			if tc.wantErr {
				if len(got) != 0 {
					t.Fatalf("server answered %d uploads, want none", len(got))
				}
				return
			}
			if len(got) != 1 || string(got[0]) != content {
				t.Fatalf("server completed %d uploads (first %d bytes), want one of %d bytes", len(got), len(firstOrNil(got)), len(content))
			}
		})
	}
}

func firstOrNil(b [][]byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b[0]
}
