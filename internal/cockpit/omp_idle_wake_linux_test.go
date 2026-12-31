package cockpit

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func allowWake(context.Context, OMPPeer) error { return nil }

func TestIdleWakeReceiptDecidesOutcome(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		reply                func(id string) string
		delivered, uncertain bool
		deferredReason       string
	}{
		{name: "idle session", reply: func(id string) string {
			return `{"v":1,"id":"` + id + `","status":"accepted","mode":"idle"}`
		}, delivered: true},
		{name: "joined a running turn", reply: func(id string) string {
			return `{"v":1,"id":"` + id + `","status":"accepted","mode":"working"}`
		}, uncertain: true},
		{name: "busy session", reply: func(id string) string {
			return `{"v":1,"id":"` + id + `","status":"deferred","reason":"busy","detail":"not_idle"}`
		}, deferredReason: "busy (not_idle)"},
		{name: "add-on without idle wakes", reply: func(id string) string {
			return `{"v":1,"id":"` + id + `","status":"deferred","reason":"invalid"}`
		}, deferredReason: "invalid"},
		{name: "receipt lost after write", reply: func(string) string { return "" }, uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, pid := newOMPRegistry(t), os.Getpid()
			addon := startFakeOMPAddon(t, dir, "rt1", pid, tc.reply)
			var peers []OMPPeer
			delivered, uncertain, err := paneProcesses(t, testPane, pid).wakeIdleOMP(context.Background(), dir, ompTestTarget(), "wait 7 cleared",
				func(_ context.Context, peer OMPPeer) error {
					peers = append(peers, peer)
					return nil
				})
			var deferred *NotificationDeferred
			if delivered != tc.delivered || uncertain != tc.uncertain || (err == nil) != tc.delivered ||
				errors.As(err, &deferred) != (tc.deferredReason != "") || (deferred != nil && deferred.Reason != tc.deferredReason) {
				t.Fatalf("delivered=%v uncertain=%v err=%v; want delivered=%v uncertain=%v deferral %q", delivered, uncertain, err, tc.delivered, tc.uncertain, tc.deferredReason)
			}
			if want := (OMPPeer{PID: pid, RuntimeID: "rt1", SessionID: "session-rt1", Generation: 3}); len(peers) != 1 || peers[0] != want {
				t.Fatalf("authorized peers = %+v, want exactly %+v", peers, want)
			}
			_, requests := addon.seen()
			if len(requests) != 1 {
				t.Fatalf("requests = %v; an unsettled or refused wake must not be resent", requests)
			}
			request := requests[0]
			target, _ := request["target"].(map[string]any)
			// An older add-on accepts "deliver" while working, whatever else the
			// request says, so the wake must not use that method.
			if request["v"] != float64(1) || request["method"] != "wake_idle" || request["content"] != "wait 7 cleared" ||
				target["runtimeId"] != "rt1" || target["sessionId"] != "session-rt1" || target["generation"] != float64(3) {
				t.Fatalf("wake is not an idle-only request pinned to the session: %v", request)
			}
		})
	}
}

// The endpoint accepts only after the call returns, so whatever the wake wrote,
// at any time, is still readable from the queued connection.
func TestIdleWakeWritesNothingToUnauthorizedPeer(t *testing.T) {
	revoked := errors.New("revoked")
	pid := os.Getpid()
	for _, tc := range []struct {
		name          string
		registeredPID int
		authorize     func(cancel context.CancelFunc) error
		want          error
	}{
		{name: "authorization refused", registeredPID: pid, authorize: func(context.CancelFunc) error { return revoked }, want: revoked},
		{name: "cancelled during authorization", registeredPID: pid, authorize: func(cancel context.CancelFunc) error {
			cancel()
			return nil
		}, want: context.Canceled},
		{name: "listener is not the registered process", registeredPID: pid + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newOMPRegistry(t)
			addon := &fakeOMPAddon{endpoint: filepath.Join(dir, "rt1.sock"), registration: filepath.Join(dir, "rt1.json")}
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: addon.endpoint, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			chmod(t, addon.endpoint, 0o600)
			addon.writeRegistration(t, map[string]any{
				"version": 1, "runtimeId": "rt1", "sessionId": "s", "generation": 0,
				"pid": tc.registeredPID, "endpoint": addon.endpoint,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			delivered, uncertain, err := paneProcesses(t, testPane, tc.registeredPID).wakeIdleOMP(ctx, dir, ompTestTarget(), "wait 7 cleared",
				func(context.Context, OMPPeer) error {
					if tc.authorize == nil {
						t.Error("asked to authorize a process that is not the registered one")
						return nil
					}
					return tc.authorize(cancel)
				})
			var deferred *NotificationDeferred
			if delivered || uncertain || !errors.As(err, &deferred) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("delivered=%v uncertain=%v err=%v; want a deferral caused by %v", delivered, uncertain, err, tc.want)
			}
			if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			conn, err := listener.Accept()
			if err != nil {
				t.Fatalf("wake never connected, so the check proved nothing: %v", err)
			}
			defer conn.Close()
			if got, err := io.ReadAll(conn); err != nil || len(got) != 0 {
				t.Fatalf("unauthorized peer received %q (%v)", got, err)
			}
		})
	}
}

func TestIdleWakeRefusesWithoutTouchingThePane(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*NotificationTarget)
		authorize func(context.Context, OMPPeer) error
	}{
		{name: "hibernated pane", change: func(target *NotificationTarget) { target.Hibernated = true }, authorize: allowWake},
		{name: "remote recipient", change: func(target *NotificationTarget) { target.Machine = "box" }, authorize: allowWake},
		{name: "agy recipient", change: func(target *NotificationTarget) { target.Kind = "agy" }, authorize: allowWake},
		{name: "claude recipient", change: func(target *NotificationTarget) { target.Kind = "claude" }, authorize: allowWake},
		{name: "no pane", change: func(target *NotificationTarget) { target.PaneID = "" }, authorize: allowWake},
		{name: "no authorization check", change: func(*NotificationTarget) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newOMPRegistry(t)
			addon := startFakeOMPAddon(t, dir, "rt1", os.Getpid(), func(id string) string {
				return `{"v":1,"id":"` + id + `","status":"accepted","mode":"idle"}`
			})
			client := herdrClient{run: func(_ context.Context, args ...string) (string, error) {
				t.Errorf("herdr called with %q", args)
				return "", errors.New("unexpected herdr call")
			}}
			target := ompTestTarget()
			tc.change(&target)
			delivered, uncertain, err := client.wakeIdleOMP(context.Background(), dir, target, "wait 7 cleared", tc.authorize)
			var deferred *NotificationDeferred
			if delivered || uncertain || !errors.As(err, &deferred) {
				t.Fatalf("delivered=%v uncertain=%v err=%v; want deferral", delivered, uncertain, err)
			}
			if conns, _ := addon.seen(); conns != 0 {
				t.Fatalf("refused wake dialed the endpoint %d times", conns)
			}
		})
	}
}
