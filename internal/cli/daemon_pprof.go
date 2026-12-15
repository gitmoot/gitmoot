package cli

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/pprof"
	"strings"
	"time"
)

// startPprofServer starts an off-by-default localhost diagnostics listener
// exposing net/http/pprof so a running process (daemon or web dashboard) can be
// profiled (goroutine dumps, CPU/heap profiles) without a restart or a crashing
// SIGQUIT (#1111).
//
// It trims addr and treats an empty address as disabled (returning a no-op stop
// func). It serves ONLY a dedicated ServeMux and never http.DefaultServeMux, so
// the pprof handlers can never leak onto another server that happens to serve
// the default mux. Pass a loopback address such as 127.0.0.1:6060 (profile a
// remote host over an SSH tunnel). The returned stop func is safe for a
// deferred close; the listener also shuts down when ctx is cancelled.
func startPprofServer(ctx context.Context, addr string, stdout io.Writer) func() {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return func() {}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		writeLine(stdout, "pprof: listener error: %v", err)
		return func() {}
	}
	srv := &http.Server{Handler: newPprofMux(), ReadHeaderTimeout: 5 * time.Second}
	writeLine(stdout, "pprof: diagnostics listener on http://%s/debug/pprof/ (enabled by --pprof-addr; omit it to disable)", ln.Addr())
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			writeLine(stdout, "pprof: listener error: %v", err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownPprofServer(srv)
	}()
	return func() { shutdownPprofServer(srv) }
}

// newPprofMux builds the dedicated pprof mux (never DefaultServeMux).
func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	// pprof.Index also dispatches /debug/pprof/<name> (goroutine, heap, block,
	// mutex, threadcreate, ...), so this one handler covers the named profiles.
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

func shutdownPprofServer(srv *http.Server) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
