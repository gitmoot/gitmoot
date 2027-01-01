package cockpit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// IdleAgent is the one agent a message may reach: the agent ID and session the
// herdr server reported for the pane. Another one in the same pane gets nothing.
type IdleAgent struct {
	Pane, Kind, ID, Session string
}

// NotificationRefused proves that nothing was written and that herdr will never
// write it to this agent.
type NotificationRefused struct {
	Reason string
}

func (e *NotificationRefused) Error() string { return "notification refused: " + e.Reason }

// DeliverIdle hands a notice to agent only while it is idle, and never wakes a
// sleeping one. OMP and Antigravity take it through their own endpoints, every
// other kind through `herdr agent deliver`, which checks and writes in one step.
//
// claim runs after the preparatory reads and before the first step that can
// write; its error stops the delivery. Unless uncertain is set, an error proves
// that nothing was written. An uncertain outcome must never be sent again.
func (c *Cockpit) DeliverIdle(ctx context.Context, agent IdleAgent, notice Notification, claim func(context.Context) error) (delivered bool, uncertain bool, err error) {
	if agent.Pane == "" || agent.ID == "" || agent.Session == "" {
		return false, false, &NotificationDeferred{Reason: "recipient has no pane, agent id or session"}
	}
	notice.IdleOnly = true
	var readyAtMS int64
	guard := func(ctx context.Context) error {
		// Start the clock before the server read. Time spent in the lookup,
		// claim or transport must not extend the two-second focus observation.
		start := time.Now()
		ready, err := c.client.verifyIdleAgent(ctx, agent)
		if err != nil {
			return err
		}
		if err := claim(ctx); err != nil {
			return err
		}
		if ready && time.Since(start) <= 2*time.Second {
			readyAtMS = start.UnixMilli()
		}
		return nil
	}
	switch strings.ToLower(agent.Kind) {
	case "omp":
		registration, err := c.client.paneOMPRegistration(ctx, c.ompRuntimeDir, agent.Pane)
		if err != nil {
			return false, false, err
		}
		if err := guard(ctx); err != nil {
			return false, false, err
		}
		return sendOMPRequest(ctx, registration, ompDeliverRequest{
			Method: "deliver_idle", Content: notice.Prompt, MessageIDs: notice.MessageIDs,
			MailboxReadyAtMS: readyAtMS, LocalMail: notice.LocalMail,
		}, nil)
	case "agy":
		return c.client.deliverIdleAgy(ctx, c.agyRuntimeDir, agent.Pane, notice, guard, agyNotifyDeps{})
	default:
		if err := claim(ctx); err != nil {
			return false, false, err
		}
		return c.client.agentDeliver(ctx, agent, notice.Prompt)
	}
}

// verifyIdleAgent asks the mailbox's own server who is in the pane now. Every
// value must be there and equal as a whole.
func (c herdrClient) verifyIdleAgent(ctx context.Context, want IdleAgent) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, herdrCallTimeout)
	defer cancel()
	out, err := c.run(ctx, "agent", "get", want.Pane)
	if err != nil {
		return false, &NotificationDeferred{Reason: "recipient identity unavailable: " + err.Error()}
	}
	var reply struct {
		Result struct {
			Agent struct {
				PaneID     string `json:"pane_id"`
				Hibernated bool   `json:"hibernated"`
				Mailbox    struct {
					ID      string `json:"id"`
					Session string `json:"session"`
					Ready   bool   `json:"ready"`
				} `json:"mailbox"`
			} `json:"agent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil {
		return false, &NotificationDeferred{Reason: "recipient identity unreadable"}
	}
	got := reply.Result.Agent
	switch {
	case got.Mailbox.ID == "" || got.Mailbox.Session == "":
		return false, capabilityUnavailable("this herdr does not report the agent's session")
	case got.PaneID != want.Pane || got.Mailbox.ID != want.ID || got.Mailbox.Session != want.Session:
		return false, &NotificationDeferred{Reason: "another agent or session is in the pane"}
	case got.Hibernated:
		return false, &NotificationDeferred{Reason: "asleep"}
	}
	return got.Mailbox.Ready, nil
}

func (c herdrClient) deliverIdleAgy(ctx context.Context, registryDir, pane string, notice Notification, guard func(context.Context) error, deps agyNotifyDeps) (delivered bool, uncertain bool, err error) {
	if registryDir == "" {
		return false, false, capabilityUnavailable("")
	}
	pids, err := c.paneForegroundPIDs(ctx, pane)
	if err != nil {
		return false, false, &NotificationDeferred{Reason: "recipient process unavailable: " + err.Error()}
	}
	registration, convFromPin, err := findAgyRegistration(registryDir, pids, deps)
	if err != nil {
		return false, false, err
	}
	return deliverAgyNotification(ctx, registration, convFromPin, notice, guard, deps)
}

// agentDeliver runs `herdr agent deliver`. Only an explicit answer, or proof
// that the request never reached the server, settles the attempt.
func (c herdrClient) agentDeliver(ctx context.Context, agent IdleAgent, text string) (delivered bool, uncertain bool, err error) {
	cmd := exec.CommandContext(ctx, c.bin, "agent", "deliver", agent.Pane,
		"--text-file", "-", "--expect", agent.ID+"/"+agent.Session, "--json")
	cmd.Env = append(os.Environ(), c.env...)
	cmd.Stdin = strings.NewReader(text)
	cmd.WaitDelay = time.Second
	out, runErr := cmd.Output()
	if cmd.Process == nil {
		return false, false, &NotificationDeferred{Reason: "herdr did not start: " + runErr.Error()}
	}
	var reply struct {
		Delivered *bool  `json:"delivered"`
		Retry     *bool  `json:"retry"`
		Reason    string `json:"reason"`
	}
	if json.Unmarshal(out, &reply) == nil {
		switch {
		case reply.Delivered != nil && *reply.Delivered:
			return true, false, nil
		case reply.Delivered != nil && reply.Retry != nil && *reply.Retry:
			return false, false, &NotificationDeferred{Reason: reply.Reason}
		case reply.Delivered != nil && reply.Retry != nil:
			return false, false, &NotificationRefused{Reason: reply.Reason}
		case reply.Reason != "":
			return false, true, errors.New("herdr could not confirm the delivery: " + reply.Reason)
		}
	}
	// herdr exits 2 for a command line it does not understand, before it
	// connects, and names a server it could not connect to.
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 2 {
		return false, false, capabilityUnavailable("this herdr cannot deliver messages yet")
	}
	switch herdrErrorCode(runErr) {
	case "server_not_running":
		return false, false, &NotificationDeferred{Reason: "herdr server is not running"}
	case "unknown_method":
		return false, false, capabilityUnavailable("this herdr server cannot deliver messages yet")
	}
	if runErr != nil {
		return false, true, errors.New("herdr gave no answer: " + runErr.Error())
	}
	return false, true, errors.New("herdr gave an unreadable answer")
}
