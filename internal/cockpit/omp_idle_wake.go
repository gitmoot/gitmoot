package cockpit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
)

// ompWakeIdleMethod asks the add-on to admit a note only while its session is
// idle. It is a separate method, not a field on "deliver": an add-on that
// predates it ignores unknown fields but refuses unknown methods as "invalid".
const ompWakeIdleMethod = "wake_idle"

// OMPPeer is the process listening on a wake connection and the session the
// request is pinned to. PID comes from the kernel, not only the registration.
type OMPPeer struct {
	PID        int
	RuntimeID  string
	SessionID  string
	Generation uint64
}

// WakeIdleOMP starts one turn in an idle local OMP session. Outcomes are those
// of AgentNotify, but it never relaunches a hibernated pane, joins a running
// turn or falls back to another delivery path. authorize runs on the open
// connection immediately before the only write; its error defers the wake and
// stays in the returned chain. It must honor its context.
func (c *Cockpit) WakeIdleOMP(ctx context.Context, target NotificationTarget, prompt string, authorize func(context.Context, OMPPeer) error) (delivered bool, uncertain bool, err error) {
	if c == nil {
		return false, false, errors.New("cockpit is nil")
	}
	return c.client.wakeIdleOMP(ctx, c.ompRuntimeDir, target, prompt, authorize)
}

func (c herdrClient) wakeIdleOMP(ctx context.Context, registryDir string, target NotificationTarget, prompt string, authorize func(context.Context, OMPPeer) error) (delivered bool, uncertain bool, err error) {
	switch {
	case authorize == nil:
		return false, false, &NotificationDeferred{Reason: "idle wake has no authorization check"}
	case target.Machine != "":
		return false, false, &NotificationDeferred{Reason: NotificationRemotePending}
	case !strings.EqualFold(strings.TrimSpace(target.Kind), "omp"):
		return false, false, capabilityUnavailable("idle wake needs an OMP session")
	case target.Hibernated:
		return false, false, &NotificationDeferred{Reason: "recipient pane is hibernated"}
	}
	registration, err := c.paneOMPRegistration(ctx, registryDir, target.PaneID)
	if err != nil {
		return false, false, err
	}
	return sendOMPRequest(ctx, registration, ompDeliverRequest{Method: ompWakeIdleMethod, Content: prompt}, func(conn net.Conn) error {
		pid, err := unixPeerPID(conn)
		if err != nil {
			return &NotificationDeferred{Reason: "runtime notification peer unverified: " + err.Error()}
		}
		if pid != registration.PID {
			return &NotificationDeferred{Reason: fmt.Sprintf("runtime notification peer is pid %d, not registered pid %d", pid, registration.PID)}
		}
		authorizeCtx, cancel := context.WithTimeout(ctx, ompConnectTimeout)
		defer cancel()
		err = authorize(authorizeCtx, OMPPeer{
			PID: pid, RuntimeID: registration.RuntimeID,
			SessionID: registration.SessionID, Generation: *registration.Generation,
		})
		if err == nil {
			// The write itself does not observe cancellation.
			err = authorizeCtx.Err()
		}
		if err != nil {
			return fmt.Errorf("%w: %w", &NotificationDeferred{Reason: "idle wake not authorized"}, err)
		}
		return nil
	})
}
