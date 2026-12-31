//go:build linux

package cli

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/agyaddon"
	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/db/dbtest"
)

type boardCLIErrorEnvelope struct {
	Error boardErrorPayload `json:"error"`
}

func runBoardCLI(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := Run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func setupBoardCLIHome(t *testing.T) (string, config.Paths, int, uint64) {
	t.Helper()
	t.Setenv("GITMOOT_ORG_ROLE", "")
	if err := os.Unsetenv("GITMOOT_ORG_ROLE"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(t.TempDir(), "herdr.sock"))
	t.Setenv("HERDR_ENV", "")
	if err := os.Unsetenv("HERDR_ENV"); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	paths := config.PathsForHome(home)
	if err := config.Initialize(paths); err != nil {
		t.Fatal(err)
	}
	seed, err := dbtest.Open(t, paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	pid := os.Getppid()
	start, err := agyaddon.ProcessStartTime(pid)
	if err != nil || db.BootID() == "" || pid <= 1 {
		t.Fatalf("need a live test runner: pid=%d err=%v", pid, err)
	}
	return home, paths, pid, start
}

func writeBoardCLIConfig(t *testing.T, paths config.Paths, body string) {
	t.Helper()
	if err := os.WriteFile(paths.ConfigFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func boardCLIConfig(mode string, activation int64, attempt, owner string, members, reviewers []string, seats map[string]config.BoardSeatPin) string {
	var b strings.Builder
	b.WriteString("[org.roles.\"owner\"]\nscope = [\"*\"]\n")
	for _, r := range []string{"build", "package", "test", "review"} {
		fmt.Fprintf(&b, "[org.roles.%q]\nparent = \"owner\"\nscope = [\"example/widget\"]\n", r)
	}
	fmt.Fprintf(&b, "\n[boards.\"example/widget\"]\nmode = %q\nactivation = %d\nattempt = %q\nowner = %q\nroster_source = \"consent-7\"\n",
		mode, activation, attempt, owner)
	fmt.Fprintf(&b, "members = [%s]\n", quoteTOMLList(members))
	fmt.Fprintf(&b, "reviewers = [%s]\n", quoteTOMLList(reviewers))
	for role, pin := range seats {
		fmt.Fprintf(&b, "\n[boards.\"example/widget\".seats.%s]\nboot_id = %q\npid = %d\nstart_ticks = %d\n",
			role, pin.BootID, pin.PID, pin.Start)
	}
	return b.String()
}

func quoteTOMLList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = fmt.Sprintf("%q", item)
	}
	return strings.Join(quoted, ", ")
}

func setBoardClock(t *testing.T, at time.Time) *time.Time {
	t.Helper()
	cur := at.UTC()
	prev := boardNow
	boardNow = func() time.Time { return cur }
	t.Cleanup(func() { boardNow = prev })
	return &cur
}

// boardSeatParent is a live dedicated parent process whose PID and start_ticks
// are pinned to a single board seat role. Commands executed via exec are direct
// children of this parent, so os.Getppid() in the child matches its seat pin.
type boardSeatParent struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner
	pid    int
	start  uint64
	mu     sync.Mutex
}

type boardHelperReq struct {
	Args   []string `json:"args"`
	Nested bool     `json:"nested,omitempty"`
}

type boardHelperResp struct {
	Code   int    `json:"code"`
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
	Err    string `json:"err,omitempty"`
}

func startBoardSeatParent(t *testing.T) *boardSeatParent {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestBoardCLISeatParentHelper$")
	cmd.Env = append(os.Environ(),
		"GITMOOT_BOARD_TEST_HELPER=parent",
		"GITMOOT_ORG_ROLE=",
		"HERDR_ENV=",
		"HERDR_SOCKET_PATH="+filepath.Join(t.TempDir(), "herdr.sock"),
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	if !scanner.Scan() {
		_ = cmd.Process.Kill()
		t.Fatalf("seat parent exited before ready: %v", scanner.Err())
	}
	if line := strings.TrimSpace(scanner.Text()); line != "READY" {
		_ = cmd.Process.Kill()
		t.Fatalf("seat parent unexpected greeting %q", line)
	}
	pid := cmd.Process.Pid
	start, err := agyaddon.ProcessStartTime(pid)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("seat parent start_ticks: %v", err)
	}
	p := &boardSeatParent{cmd: cmd, stdin: stdin, stdout: scanner, pid: pid, start: start}
	t.Cleanup(func() {
		_ = p.stdin.Close()
		_ = p.cmd.Wait()
	})
	return p
}

func (p *boardSeatParent) run(t *testing.T, nested bool, args ...string) boardHelperResp {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	line, err := json.Marshal(boardHelperReq{Args: args, Nested: nested})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.stdin.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	if !p.stdout.Scan() {
		t.Fatalf("seat parent closed stdout: %v", p.stdout.Err())
	}
	var resp boardHelperResp
	if err := json.Unmarshal(p.stdout.Bytes(), &resp); err != nil {
		t.Fatalf("decode helper response %q: %v", p.stdout.Text(), err)
	}
	if resp.Err != "" {
		t.Fatalf("helper internal error: %s", resp.Err)
	}
	return resp
}

func (p *boardSeatParent) pin() config.BoardSeatPin {
	return config.BoardSeatPin{BootID: db.BootID(), PID: p.pid, Start: p.start}
}

// TestBoardCLISeatParentHelper acts as either a dedicated pinned seat parent
// process or its direct/nested child running cli.Run.
func TestBoardCLISeatParentHelper(t *testing.T) {
	mode := os.Getenv("GITMOOT_BOARD_TEST_HELPER")
	switch mode {
	case "":
		return
	case "parent":
		fmt.Fprintln(os.Stdout, "READY")
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			var req boardHelperReq
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				out, _ := json.Marshal(boardHelperResp{Err: err.Error()})
				fmt.Fprintln(os.Stdout, string(out))
				continue
			}
			argsJSON, _ := json.Marshal(req.Args)
			childMode := "child"
			if req.Nested {
				childMode = "nested"
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestBoardCLISeatParentHelper$")
			cmd.Env = append(os.Environ(),
				"GITMOOT_BOARD_TEST_HELPER="+childMode,
				"GITMOOT_BOARD_TEST_ARGS="+string(argsJSON),
			)
			var outBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &outBuf
			if err := cmd.Run(); err != nil {
				resp, _ := json.Marshal(boardHelperResp{Err: fmt.Sprintf("child run failed: %v (%s)", err, outBuf.String())})
				fmt.Fprintln(os.Stdout, string(resp))
				continue
			}
			// Extract the tagged response line produced by the child.
			var respLine string
			for _, l := range strings.Split(outBuf.String(), "\n") {
				if cut, ok := strings.CutPrefix(l, "BOARD_HELPER_JSON:"); ok {
					respLine = cut
				}
			}
			if respLine == "" {
				resp, _ := json.Marshal(boardHelperResp{Err: "missing helper output: " + outBuf.String()})
				fmt.Fprintln(os.Stdout, string(resp))
				continue
			}
			fmt.Fprintln(os.Stdout, respLine)
		}
		os.Exit(0)
	case "nested":
		// Spawn one extra child hop so the CLI process's ppid is NOT the pinned parent.
		cmd := exec.Command(os.Args[0], "-test.run=^TestBoardCLISeatParentHelper$")
		cmd.Env = append(os.Environ(), "GITMOOT_BOARD_TEST_HELPER=child")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "child":
		var args []string
		if err := json.Unmarshal([]byte(os.Getenv("GITMOOT_BOARD_TEST_ARGS")), &args); err != nil {
			os.Exit(1)
		}
		var stdout, stderr bytes.Buffer
		code := Run(args, &stdout, &stderr)
		payload, _ := json.Marshal(boardHelperResp{
			Code:   code,
			Stdout: stdout.String(),
			Stderr: stderr.String(),
		})
		fmt.Fprintln(os.Stdout, "BOARD_HELPER_JSON:"+string(payload))
		os.Exit(0)
	}
}

func TestBoardCLIRaceDisjointAdvisoryAndTransfer(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	buildSeat := startBoardSeatParent(t)
	pkgSeat := startBoardSeatParent(t)

	const (
		project = "example/widget"
		attempt = "r7"
	)
	rev1 := strings.Repeat("a", 40)

	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeShared, 1, attempt, "owner",
		[]string{"owner", "build", "package"}, []string{"review"},
		map[string]config.BoardSeatPin{
			"owner":   {BootID: db.BootID(), PID: pid, Start: start},
			"build":   buildSeat.pin(),
			"package": pkgSeat.pin(),
		},
	))

	// Owner opens generation 1 via CLI.
	code, stdout, stderr := runBoardCLI(
		"board", "open",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--revision", rev1,
		"--assignment-block", "triple-1",
		"--scope", "api,docs",
		"--member", "owner=api,docs",
		"--member", "build=api,docs",
		"--member", "package=api,docs",
		"--ttl", "4h",
		"--op", "open-1",
		"--json",
	)
	if code != 0 {
		t.Fatalf("board open failed (%d): stdout=%s stderr=%s", code, stdout, stderr)
	}
	var opened db.BoardOpened
	if err := json.Unmarshal([]byte(stdout), &opened); err != nil {
		t.Fatalf("decode opened: %v (%s)", err, stdout)
	}
	epoch := fmt.Sprintf("%d", opened.Ref.Epoch)

	// Race two real distinct pinned seat processes for exclusive scope "api".
	var wg sync.WaitGroup
	ready := make(chan struct{})
	results := make([]boardHelperResp, 2)
	seats := []*boardSeatParent{buildSeat, pkgSeat}
	ops := []string{"race-build", "race-pkg"}
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-ready
			results[idx] = seats[idx].run(t, false,
				"board", "claim", "reserve",
				"--home", home,
				"--project", project,
				"--attempt", attempt,
				"--epoch", epoch,
				"--scope", "api",
				"--mode", "exclusive",
				"--ttl", "1h",
				"--op", ops[idx],
				"--json",
			)
		}(i)
	}
	close(ready)
	wg.Wait()

	var winnerIdx, loserIdx int
	switch {
	case results[0].Code == 0 && results[1].Code == 1:
		winnerIdx, loserIdx = 0, 1
	case results[1].Code == 0 && results[0].Code == 1:
		winnerIdx, loserIdx = 1, 0
	default:
		t.Fatalf("expected exactly one exclusive winner and one conflict, got [0]=(%d %s) [1]=(%d %s)",
			results[0].Code, results[0].Stdout, results[1].Code, results[1].Stdout)
	}

	var won db.BoardClaimed
	if err := json.Unmarshal([]byte(results[winnerIdx].Stdout), &won); err != nil {
		t.Fatalf("decode winner claim: %v (%s)", err, results[winnerIdx].Stdout)
	}
	var lost boardCLIErrorEnvelope
	if err := json.Unmarshal([]byte(results[loserIdx].Stdout), &lost); err != nil {
		t.Fatalf("decode loser conflict: %v (%s)", err, results[loserIdx].Stdout)
	}
	if lost.Error.Code != "conflict" || len(lost.Error.Conflicts) != 1 || lost.Error.Conflicts[0].ClaimID != won.Claim.ClaimID {
		t.Fatalf("unexpected conflict envelope: %+v (winner=%s)", lost, won.Claim.ClaimID)
	}

	winnerSeat := seats[winnerIdx]
	loserSeat := seats[loserIdx]
	winnerRole := []string{"build", "package"}[winnerIdx]
	loserRole := []string{"build", "package"}[loserIdx]

	// Human conflict output on another exclusive attempt for the same scope.
	humanConflict := loserSeat.run(t, false,
		"board", "claim", "reserve",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--epoch", epoch,
		"--scope", "api",
		"--mode", "exclusive",
		"--op", "race-human-conflict",
	)
	if humanConflict.Code != 1 || !strings.Contains(humanConflict.Stderr, "conflict") || !strings.Contains(humanConflict.Stderr, won.Claim.ClaimID) || !strings.Contains(humanConflict.Stderr, winnerRole) {
		t.Fatalf("unexpected human conflict output: %+v", humanConflict)
	}

	// Disjoint exclusive claim on "docs" proceeds cleanly for the loser.
	disjoint := loserSeat.run(t, false,
		"board", "claim", "reserve",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--epoch", epoch,
		"--scope", "docs",
		"--mode", "exclusive",
		"--op", "claim-docs",
		"--json",
	)
	if disjoint.Code != 0 {
		t.Fatalf("disjoint exclusive claim failed: %+v", disjoint)
	}

	// Advisory overlap on "api" succeeds and reports the existing exclusive claim in human + JSON output.
	advisory := loserSeat.run(t, false,
		"board", "claim", "reserve",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--epoch", epoch,
		"--scope", "api",
		"--mode", "advisory",
		"--op", "claim-api-advisory",
	)
	if advisory.Code != 0 || !strings.Contains(advisory.Stdout, "overlap") || !strings.Contains(advisory.Stdout, won.Claim.ClaimID) {
		t.Fatalf("advisory overlap human output missing overlap: %+v", advisory)
	}
	// Replay same advisory op with --json to confirm idempotency + overlaps array.
	advisoryReplay := loserSeat.run(t, false,
		"board", "claim", "reserve",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--epoch", epoch,
		"--scope", "api",
		"--mode", "advisory",
		"--op", "claim-api-advisory",
		"--json",
	)
	if advisoryReplay.Code != 0 {
		t.Fatalf("advisory replay failed: %+v", advisoryReplay)
	}
	var advisoryOut db.BoardClaimed
	if err := json.Unmarshal([]byte(advisoryReplay.Stdout), &advisoryOut); err != nil {
		t.Fatalf("decode advisory replay: %v", err)
	}
	if len(advisoryOut.Overlaps) != 1 || advisoryOut.Overlaps[0].ClaimID != won.Claim.ClaimID {
		t.Fatalf("expected advisory overlap with %s, got %+v", won.Claim.ClaimID, advisoryOut.Overlaps)
	}

	// Explicit transfer: winner offers claim via ready --next-action accept_transfer, loser accepts.
	offer := winnerSeat.run(t, false,
		"board", "post",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--epoch", epoch,
		"--kind", "ready",
		"--basis", "observed",
		"--scope", "api",
		"--recipient", loserRole,
		"--next-action", "accept_transfer",
		"--claim-id", won.Claim.ClaimID,
		"--op", "offer-transfer",
		"--json",
	)
	if offer.Code != 0 {
		t.Fatalf("offer transfer failed: %+v", offer)
	}
	accept := loserSeat.run(t, false,
		"board", "claim", "transfer",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--epoch", epoch,
		"--claim-id", won.Claim.ClaimID,
		"--op", "accept-transfer",
		"--json",
	)
	if accept.Code != 0 {
		t.Fatalf("accept transfer failed: %+v", accept)
	}
	var transferred db.BoardClaimed
	if err := json.Unmarshal([]byte(accept.Stdout), &transferred); err != nil {
		t.Fatalf("decode transferred claim: %v", err)
	}
	if transferred.Claim.Holder != loserRole || transferred.Claim.ClaimFrom != winnerRole || transferred.Claim.Successor != loserRole {
		t.Fatalf("unexpected transferred claim: %+v", transferred.Claim)
	}

	// Abandon leaves the claim visibly unowned in board current.
	abandon := loserSeat.run(t, false,
		"board", "claim", "abandon",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--epoch", epoch,
		"--claim-id", won.Claim.ClaimID,
		"--op", "abandon-claim",
	)
	if abandon.Code != 0 || !strings.Contains(abandon.Stdout, "holder=unowned") {
		t.Fatalf("abandon should show holder=unowned: %+v", abandon)
	}
	code, curOut, curErr := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt)
	if code != 0 || !strings.Contains(curOut, "holder=unowned") {
		t.Fatalf("current view should display abandoned claim as unowned (%d): out=%s err=%s", code, curOut, curErr)
	}

	// Owner can release an unowned claim.
	code, relOut, relErr := runBoardCLI("board", "claim", "release", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--claim-id", won.Claim.ClaimID, "--op", "release-unowned")
	if code != 0 || !strings.Contains(relOut, "action=release") {
		t.Fatalf("owner release unowned claim failed (%d): out=%s err=%s", code, relOut, relErr)
	}

	// Nested subprocess (grandchild of pinned seat) must be denied with opaque unavailable.
	nested := buildSeat.run(t, true,
		"board", "current",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--json",
	)
	if nested.Code != 1 {
		t.Fatalf("nested process must be denied, got: %+v", nested)
	}
	var nestedErr boardCLIErrorEnvelope
	if err := json.Unmarshal([]byte(nested.Stdout), &nestedErr); err != nil {
		t.Fatalf("decode nested error: %v (%s)", err, nested.Stdout)
	}
	if nestedErr.Error.Code != "unavailable" || nestedErr.Error.Message != db.ErrBoardUnavailable.Error() {
		t.Fatalf("expected opaque unavailable for nested process, got %+v", nestedErr)
	}
}

func TestBoardCLIAttachOnlyPinnedSubscriber(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	seat := startBoardSeatParent(t)
	const project = "example/widget"
	writeBoardCLIConfig(t, paths, boardCLIConfig(db.BoardModeSelective, 1, "r9", "owner", []string{"owner", "build"}, nil, map[string]config.BoardSeatPin{
		"owner": {BootID: db.BootID(), PID: pid, Start: start}, "build": seat.pin(),
	}))
	code, out, detail := runBoardCLI("board", "open", "--home", home, "--project", project, "--attempt", "r9", "--revision", strings.Repeat("a", 40), "--assignment-block", "triple-9", "--scope", "api", "--member", "owner=api", "--member", "build=api", "--ttl", "2h", "--op", "open", "--json")
	var opened db.BoardOpened
	if code != 0 || json.Unmarshal([]byte(out), &opened) != nil {
		t.Fatalf("open %s %s", out, detail)
	}
	epoch := fmt.Sprint(opened.Ref.Epoch)
	code, _, detail = runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", "r9", "--epoch", epoch, "--kind", "question", "--basis", "observed", "--scope", "api", "--recipient", "build", "--next-action", "answer", "--source-kind", "check", "--source-id", "check-nine", "--op", "ask")
	if code != 0 {
		t.Fatal(detail)
	}
	args := []string{"board", "attach", "--home", home, "--project", project}
	denied := func(nested bool) {
		t.Helper()
		got := seat.run(t, nested, args...)
		if got.Code == 0 || got.Stdout != "" || !strings.Contains(got.Stderr, "board unavailable") {
			t.Fatalf("unbound or unsubscribed: %+v", got)
		}
	}
	denied(false)
	sub := seat.run(t, false, "board", "subscribe", "--home", home, "--project", project, "--attempt", "r9", "--epoch", epoch, "--on", "--op", "join")
	if sub.Code != 0 {
		t.Fatalf("subscribe %+v", sub)
	}
	denied(true)
	got := seat.run(t, false, args...)
	if got.Code != 0 || !strings.Contains(got.Stdout, "check:check-nine ") || !strings.Contains(got.Stdout, "--unread --cursor ") {
		t.Fatalf("missing attachment: %+v", got)
	}
	if retry := seat.run(t, false, args...); retry.Code != 0 || retry.Stdout != "" {
		t.Fatalf("replayed: %+v", retry)
	}
}

func TestBoardCLIHandoffRetryQuestionsBlockersAndReceipts(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	buildSeat := startBoardSeatParent(t)

	const (
		project = "example/widget"
		attempt = "r9"
	)
	rev := strings.Repeat("b", 40)
	expiresAt := time.Now().UTC().Add(4 * time.Hour).Truncate(time.Second).Format(time.RFC3339)

	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeSelective, 1, attempt, "owner",
		[]string{"owner", "build", "test"}, nil,
		map[string]config.BoardSeatPin{
			"owner": {BootID: db.BootID(), PID: pid, Start: start},
			"build": buildSeat.pin(),
		},
	))

	code, stdout, stderr := runBoardCLI(
		"board", "open",
		"--home", home,
		"--project", project,
		"--attempt", attempt,
		"--revision", rev,
		"--assignment-block", "triple-9",
		"--scope", "api,ui",
		"--member", "owner=api,ui",
		"--member", "build=api",
		"--member", "test=api,ui",
		"--expires", expiresAt,
		"--op", "open-r9",
		"--json",
	)
	if code != 0 {
		t.Fatalf("open failed (%d): %s %s", code, stdout, stderr)
	}
	var opened db.BoardOpened
	if err := json.Unmarshal([]byte(stdout), &opened); err != nil {
		t.Fatal(err)
	}
	epoch := fmt.Sprintf("%d", opened.Ref.Epoch)

	// Post finding, warning, question, blocker, done, and superseded.
	code, outFind, errFind := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "finding", "--basis", "observed", "--scope", "api", "--source-kind", "check", "--source-id", "c9", "--op", "p-find", "--json")
	if code != 0 {
		t.Fatalf("finding failed (%d): %s %s", code, outFind, errFind)
	}
	var finding db.BoardChange
	if err := json.Unmarshal([]byte(outFind), &finding); err != nil {
		t.Fatal(err)
	}

	code, _, errWarn := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "warning", "--basis", "hypothesis", "--scope", "api", "--op", "p-warn")
	if code != 0 {
		t.Fatalf("warning failed (%d): %s", code, errWarn)
	}

	code, outQ, errQ := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "question", "--basis", "observed", "--scope", "api", "--recipient", "build", "--next-action", "answer", "--op", "p-q", "--json")
	if code != 0 {
		t.Fatalf("question failed (%d): %s %s", code, outQ, errQ)
	}
	var question db.BoardChange
	if err := json.Unmarshal([]byte(outQ), &question); err != nil {
		t.Fatal(err)
	}

	code, outBlk, errBlk := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "blocked", "--basis", "observed", "--scope", "api", "--unblocker", "owner", "--source-kind", "check", "--source-id", "c9", "--next-action", "unblock", "--op", "p-blk", "--json")
	if code != 0 {
		t.Fatalf("blocked failed (%d): %s %s", code, outBlk, errBlk)
	}
	var blocked db.BoardChange
	if err := json.Unmarshal([]byte(outBlk), &blocked); err != nil {
		t.Fatal(err)
	}

	// Build addresses the question via a ready handoff, and retries the exact same --op idempotently.
	handoffArgs := []string{
		"board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "ready", "--basis", "observed", "--scope", "api",
		"--recipient", "test", "--next-action", "verify", "--replaces", question.EventID,
		"--depends-on", blocked.EventID, "--source-kind", "check", "--source-id", "c9",
		"--op", "handoff-1", "--json",
	}
	first := buildSeat.run(t, false, handoffArgs...)
	if first.Code != 0 {
		t.Fatalf("handoff failed: %+v", first)
	}
	retry := buildSeat.run(t, false, handoffArgs...)
	if retry.Code != 0 {
		t.Fatalf("handoff retry failed: %+v", retry)
	}
	var h1, h2 db.BoardChange
	if err := json.Unmarshal([]byte(first.Stdout), &h1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(retry.Stdout), &h2); err != nil {
		t.Fatal(err)
	}
	if h1.EventID != h2.EventID || h1.Seq != h2.Seq {
		t.Fatalf("idempotent retry diverged: first=%+v retry=%+v", h1, h2)
	}

	// Conflicting input with the same --op must fail with conflict.
	conflictRetry := buildSeat.run(t, false,
		"board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "ready", "--basis", "observed", "--scope", "api",
		"--recipient", "test", "--next-action", "merge", "--replaces", question.EventID,
		"--op", "handoff-1", "--json",
	)
	if conflictRetry.Code != 1 {
		t.Fatalf("changed input with reused op must conflict: %+v", conflictRetry)
	}
	var conflictEnv boardCLIErrorEnvelope
	if err := json.Unmarshal([]byte(conflictRetry.Stdout), &conflictEnv); err != nil {
		t.Fatal(err)
	}
	if conflictEnv.Error.Code != "conflict" {
		t.Fatalf("expected conflict code, got %+v", conflictEnv)
	}

	// Supersede the finding and post done.
	code, _, errSup := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "superseded", "--basis", "observed", "--replaces", finding.EventID, "--op", "p-sup")
	if code != 0 {
		t.Fatalf("superseded failed (%d): %s", code, errSup)
	}
	code, _, errDone := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "done", "--basis", "observed", "--scope", "api", "--op", "p-done")
	if code != 0 {
		t.Fatalf("done failed (%d): %s", code, errDone)
	}

	// Verify human current output includes owner, scope, exact revision, basis/source, next_action, unblocker.
	code, curHuman, curErr := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt)
	if code != 0 {
		t.Fatalf("board current human failed (%d): %s", code, curErr)
	}
	for _, want := range []string{
		"owner: owner",
		"revision=" + rev,
		"scope=api",
		"basis=observed",
		"source=check:c9",
		"unblocker=owner",
		"next_action=verify",
		"recipient=test",
	} {
		if !strings.Contains(curHuman, want) {
			t.Errorf("board current human output missing %q:\n%s", want, curHuman)
		}
	}
	if strings.Contains(curHuman, question.EventID+" kind=question") {
		t.Errorf("addressed question %s should not remain current:\n%s", question.EventID, curHuman)
	}

	// Read JSON current page and verify changes_cursor catches subsequent changes.
	code, curJSON, _ := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if code != 0 {
		t.Fatalf("board current json failed (%d)", code)
	}
	var page db.BoardPage
	if err := json.Unmarshal([]byte(curJSON), &page); err != nil {
		t.Fatal(err)
	}
	if page.ChangesCursor == "" {
		t.Fatalf("expected non-empty changes_cursor in %+v", page)
	}

	// Subscribe + --unread + confirm receipts.
	code, _, _ = runBoardCLI("board", "changes", "--home", home, "--project", project, "--attempt", attempt, "--unread", "--json")
	if code != 1 {
		t.Fatalf("unread before subscribe must fail, got %d", code)
	}
	code, subOut, subErr := runBoardCLI("board", "subscribe", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--on", "--op", "sub-1", "--json")
	if code != 0 {
		t.Fatalf("subscribe --on failed (%d): %s %s", code, subOut, subErr)
	}
	code, unreadOut, unreadErr := runBoardCLI("board", "changes", "--home", home, "--project", project, "--attempt", attempt, "--unread", "--json")
	if code != 0 {
		t.Fatalf("changes --unread failed (%d): %s %s", code, unreadOut, unreadErr)
	}
	var unreadPage db.BoardPage
	if err := json.Unmarshal([]byte(unreadOut), &unreadPage); err != nil {
		t.Fatal(err)
	}
	// Owner posted everything except h1 (posted by build), so unread must contain only h1 (no self-echo).
	if len(unreadPage.Items) != 1 || unreadPage.Items[0].EventID != h1.EventID {
		t.Fatalf("expected only build's handoff %s in owner's unread, got %+v", h1.EventID, unreadPage.Items)
	}

	// Confirm seen receipt and verify it disappears from unread and appears in receipts.
	code, confOut, confErr := runBoardCLI("board", "confirm", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--stage", "seen", "--event", h1.EventID)
	if code != 0 || !strings.Contains(confOut, "stage=seen") {
		t.Fatalf("confirm failed (%d): %s %s", code, confOut, confErr)
	}
	code, unreadAfterOut, _ := runBoardCLI("board", "changes", "--home", home, "--project", project, "--attempt", attempt, "--unread", "--json")
	if code != 0 {
		t.Fatalf("unread after confirm failed (%d)", code)
	}
	var unreadAfter db.BoardPage
	if err := json.Unmarshal([]byte(unreadAfterOut), &unreadAfter); err != nil {
		t.Fatal(err)
	}
	if len(unreadAfter.Items) != 0 {
		t.Fatalf("confirmed item should leave unread: %+v", unreadAfter.Items)
	}
	code, curWithReceipts, _ := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt)
	if code != 0 || !strings.Contains(curWithReceipts, "receipts=owner:seen") {
		t.Fatalf("current view missing confirmed receipt:\n%s", curWithReceipts)
	}

	// Follow changes since page.ChangesCursor after posting one more change.
	code, extraOut, _ := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "finding", "--basis", "observed", "--scope", "ui", "--op", "p-after", "--json")
	if code != 0 {
		t.Fatalf("post after cursor failed (%d)", code)
	}
	var extra db.BoardChange
	if err := json.Unmarshal([]byte(extraOut), &extra); err != nil {
		t.Fatal(err)
	}
	code, deltaOut, deltaErr := runBoardCLI("board", "changes", "--home", home, "--project", project, "--attempt", attempt, "--cursor", page.ChangesCursor, "--json")
	if code != 0 {
		t.Fatalf("changes since cursor failed (%d): %s %s", code, deltaOut, deltaErr)
	}
	var delta db.BoardPage
	if err := json.Unmarshal([]byte(deltaOut), &delta); err != nil {
		t.Fatal(err)
	}
	if len(delta.Items) != 1 || delta.Items[0].EventID != extra.EventID {
		t.Fatalf("expected only new item %s after cursor, got %+v", extra.EventID, delta.Items)
	}

	// Ordinary messages remain independent and usable alongside the board.
	code, msgOut, msgErr := runBoardCLI("message", "send", "build", "private note stays off board", "--role", "owner", "--home", home)
	if code != 0 {
		t.Fatalf("ordinary message send failed (%d): %s %s", code, msgOut, msgErr)
	}
}

func TestBoardCLIReplaceRevisionCloseAndRetiredReconcileWhileOff(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	now := setBoardClock(t, time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC))
	_ = now

	const (
		project = "example/widget"
		attempt = "r11"
	)
	rev1 := strings.Repeat("a", 40)
	rev2 := strings.Repeat("c", 40)
	pin := config.BoardSeatPin{BootID: db.BootID(), PID: pid, Start: start}

	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeShadow, 1, attempt, "owner",
		[]string{"owner", "build"}, nil,
		map[string]config.BoardSeatPin{"owner": pin},
	))

	// Open epoch 1.
	code, out1, err1 := runBoardCLI("board", "open", "--home", home, "--project", project, "--attempt", attempt,
		"--revision", rev1, "--assignment-block", "blk-1", "--scope", "api", "--member", "owner=api", "--member", "build=api",
		"--ttl", "2h", "--op", "open-e1", "--json")
	if code != 0 {
		t.Fatalf("open e1 failed (%d): %s %s", code, out1, err1)
	}
	var e1 db.BoardOpened
	if err := json.Unmarshal([]byte(out1), &e1); err != nil {
		t.Fatal(err)
	}
	e1Str := fmt.Sprintf("%d", e1.Ref.Epoch)

	// Record an open question on epoch 1.
	code, q1Out, _ := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", e1Str,
		"--kind", "question", "--basis", "observed", "--scope", "api", "--recipient", "build", "--next-action", "answer", "--op", "q1", "--json")
	if code != 0 {
		t.Fatalf("post q1 failed (%d): %s", code, q1Out)
	}
	var q1 db.BoardChange
	if err := json.Unmarshal([]byte(q1Out), &q1); err != nil {
		t.Fatal(err)
	}

	// Capture epoch 1 cursor before replacement.
	code, cur1Out, _ := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if code != 0 {
		t.Fatalf("current e1 failed (%d)", code)
	}
	var page1 db.BoardPage
	if err := json.Unmarshal([]byte(cur1Out), &page1); err != nil {
		t.Fatal(err)
	}

	// Wrong expected-epoch fails with stale.
	code, staleOpenOut, _ := runBoardCLI("board", "open", "--home", home, "--project", project, "--attempt", attempt,
		"--expected-epoch", "0", "--revision", rev2, "--assignment-block", "blk-1", "--scope", "api",
		"--member", "owner=api", "--member", "build=api", "--ttl", "2h", "--op", "open-stale", "--json")
	if code != 1 {
		t.Fatalf("expected stale open failure, got %d: %s", code, staleOpenOut)
	}
	var staleEnv boardCLIErrorEnvelope
	if err := json.Unmarshal([]byte(staleOpenOut), &staleEnv); err != nil {
		t.Fatal(err)
	}
	if staleEnv.Error.Code != "stale" {
		t.Fatalf("expected stale code, got %+v", staleEnv)
	}

	// Replace revision with exact expected-epoch.
	code, out2, err2 := runBoardCLI("board", "open", "--home", home, "--project", project, "--attempt", attempt,
		"--expected-epoch", e1Str, "--revision", rev2, "--assignment-block", "blk-1", "--scope", "api",
		"--member", "owner=api", "--member", "build=api", "--ttl", "2h", "--op", "open-e2", "--json")
	if code != 0 {
		t.Fatalf("replace revision failed (%d): %s %s", code, out2, err2)
	}
	var e2 db.BoardOpened
	if err := json.Unmarshal([]byte(out2), &e2); err != nil {
		t.Fatal(err)
	}
	if e2.ReplacedEpoch != e1.Ref.Epoch || e2.ReplacedUnresolved != 1 || e2.Ref.Epoch <= e1.Ref.Epoch {
		t.Fatalf("unexpected replace result: %+v", e2)
	}
	e2Str := fmt.Sprintf("%d", e2.Ref.Epoch)

	// Stale write to epoch 1 and stale cursor on epoch 2 both fail with stale.
	code, stalePost, _ := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", e1Str,
		"--kind", "done", "--basis", "observed", "--scope", "api", "--op", "late-e1", "--json")
	if code != 1 || !strings.Contains(stalePost, `"code": "stale"`) {
		t.Fatalf("expected stale post error, got %d: %s", code, stalePost)
	}
	code, staleCursor, _ := runBoardCLI("board", "changes", "--home", home, "--project", project, "--attempt", attempt, "--cursor", page1.ChangesCursor, "--json")
	if code != 1 || !strings.Contains(staleCursor, `"code": "stale"`) {
		t.Fatalf("expected stale cursor error, got %d: %s", code, staleCursor)
	}

	// Epoch 2 starts clean (nothing carried over from epoch 1).
	code, cur2Out, _ := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if code != 0 {
		t.Fatalf("current e2 failed (%d)", code)
	}
	var page2 db.BoardPage
	if err := json.Unmarshal([]byte(cur2Out), &page2); err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 0 || page2.Revision != rev2 {
		t.Fatalf("epoch 2 must be empty at rev2, got %+v", page2)
	}

	// Create unresolved work on epoch 2, then close it.
	code, blkOut, _ := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", e2Str,
		"--kind", "blocked", "--basis", "observed", "--scope", "api", "--unblocker", "build", "--source-kind", "check", "--source-id", "ci-2", "--op", "blk-e2", "--json")
	if code != 0 {
		t.Fatalf("post blocked e2 failed (%d): %s", code, blkOut)
	}
	var blk db.BoardChange
	if err := json.Unmarshal([]byte(blkOut), &blk); err != nil {
		t.Fatal(err)
	}
	code, closeOut, closeErr := runBoardCLI("board", "close", "--home", home, "--project", project, "--attempt", attempt, "--epoch", e2Str, "--op", "close-e2", "--json")
	if code != 0 {
		t.Fatalf("close e2 failed (%d): %s %s", code, closeOut, closeErr)
	}
	var closed db.BoardClosed
	if err := json.Unmarshal([]byte(closeOut), &closed); err != nil {
		t.Fatal(err)
	}
	if closed.State != db.BoardStateClosed || len(closed.Unresolved) != 1 || closed.Unresolved[0].EventID != blk.EventID {
		t.Fatalf("unexpected close output: %+v", closed)
	}

	// Posting to closed epoch 2 fails with closed.
	code, closedPost, _ := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", e2Str,
		"--kind", "done", "--basis", "observed", "--scope", "api", "--op", "post-closed", "--json")
	if code != 1 || !strings.Contains(closedPost, `"code": "closed"`) {
		t.Fatalf("expected closed error, got %d: %s", code, closedPost)
	}

	// Switch to complete explicit mode = "off".
	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeOff, 1, attempt, "owner",
		[]string{"owner", "build"}, nil,
		map[string]config.BoardSeatPin{"owner": pin},
	))

	// Ordinary read/write denied with opaque unavailable while off.
	for _, cmd := range [][]string{
		{"board", "current", "--home", home, "--project", project, "--attempt", attempt, "--json"},
		{"board", "changes", "--home", home, "--project", project, "--attempt", attempt, "--json"},
		{"board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", e2Str, "--kind", "done", "--basis", "observed", "--scope", "api", "--json"},
	} {
		code, out, _ := runBoardCLI(cmd...)
		if code != 1 || !strings.Contains(out, `"code": "unavailable"`) {
			t.Fatalf("command %v while off must be unavailable, got %d: %s", cmd, code, out)
		}
	}

	// Owner-only unresolved (epoch 0 -> oldest retired with owed items, epoch 1) works while explicitly off!
	code, unres1Out, unres1Err := runBoardCLI("board", "unresolved", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if code != 0 {
		t.Fatalf("unresolved while off failed (%d): %s %s", code, unres1Out, unres1Err)
	}
	var unres1 db.BoardUnresolved
	if err := json.Unmarshal([]byte(unres1Out), &unres1); err != nil {
		t.Fatal(err)
	}
	if unres1.Ref.Epoch != e1.Ref.Epoch || unres1.Remaining != 1 || len(unres1.Items) != 1 || unres1.Items[0].EventID != q1.EventID {
		t.Fatalf("unexpected unresolved epoch 1: %+v", unres1)
	}

	// Seed a real direct directive fallback for build on example/widget and reconcile both retired epochs while off.
	raw, err := sql.Open("sqlite", paths.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	const body = "[org:directive to=build from=owner ts=1] direct handoff"
	if _, err := raw.Exec(`INSERT INTO workflow_notes(id, workflow_id, repo, body) VALUES (1, '', ?, ?)`, project, body); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO messages(id, thread_id, sender, recipient, body, kind, source_id)
		VALUES (1, 1, 'owner', 'build', ?, 'directive', '1')`, body); err != nil {
		t.Fatal(err)
	}

	code, rec1Out, rec1Err := runBoardCLI("board", "reconcile", "--home", home, "--project", project, "--attempt", attempt,
		"--epoch", e1Str, "--fallback", q1.EventID+"=directive:1", "--op", "rec-e1", "--json")
	if code != 0 {
		t.Fatalf("reconcile e1 failed (%d): %s %s", code, rec1Out, rec1Err)
	}
	var rec1 boardReconcileOutput
	if err := json.Unmarshal([]byte(rec1Out), &rec1); err != nil {
		t.Fatal(err)
	}
	if rec1.Remaining != 0 {
		t.Fatalf("expected 0 remaining on e1, got %+v", rec1)
	}

	// Next unresolved --epoch 0 now advances to epoch 2.
	code, unres2Out, _ := runBoardCLI("board", "unresolved", "--home", home, "--project", project, "--attempt", attempt)
	if code != 0 || !strings.Contains(unres2Out, blk.EventID) || !strings.Contains(unres2Out, "remaining=1") {
		t.Fatalf("expected human unresolved output for epoch 2 (%d): %s", code, unres2Out)
	}
	code, rec2Out, rec2Err := runBoardCLI("board", "reconcile", "--home", home, "--project", project, "--attempt", attempt,
		"--epoch", e2Str, "--fallback", blk.EventID+"=directive:1", "--op", "rec-e2")
	if code != 0 || !strings.Contains(rec2Out, "remaining=0") {
		t.Fatalf("reconcile e2 human output failed (%d): %s %s", code, rec2Out, rec2Err)
	}

	// Minimal off switch without full roster must deny reconciliation.
	writeBoardCLIConfig(t, paths, "[boards.\"example/widget\"]\nmode = \"off\"\nactivation = 1\n")
	code, minOut, _ := runBoardCLI("board", "unresolved", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if code != 1 || !strings.Contains(minOut, `"code": "unavailable"`) {
		t.Fatalf("minimal off switch must deny unresolved, got %d: %s", code, minOut)
	}
}

func TestBoardCLIAccessControlAndForbiddenSurfaces(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	buildSeat := startBoardSeatParent(t)
	const (
		project = "example/widget"
		attempt = "r12"
	)
	rev := strings.Repeat("d", 40)

	// Uninitialized home: read and write both fail closed with opaque unavailable and create no files.
	emptyHome := t.TempDir()
	for _, cmd := range [][]string{
		{"board", "current", "--home", emptyHome, "--project", project, "--attempt", attempt, "--json"},
		{"board", "open", "--home", emptyHome, "--project", project, "--attempt", attempt, "--revision", rev, "--assignment-block", "b1", "--scope", "api", "--member", "owner=api", "--ttl", "1h", "--json"},
	} {
		code, out, _ := runBoardCLI(cmd...)
		if code != 1 || !strings.Contains(out, `"code": "unavailable"`) {
			t.Fatalf("empty home %v got %d: %s", cmd, code, out)
		}
	}
	if _, err := os.Stat(config.PathsForHome(emptyHome).ConfigFile); !os.IsNotExist(err) {
		t.Fatalf("denied board command created config.toml in empty home: %v", err)
	}
	if _, err := os.Stat(config.PathsForHome(emptyHome).Database); !os.IsNotExist(err) {
		t.Fatalf("denied board command created gitmoot.db in empty home: %v", err)
	}

	// Forbidden subcommands must not exist.
	for _, forbidden := range []string{"export", "maintain", "evidence"} {
		code, _, stderr := runBoardCLI("board", forbidden)
		if code != 2 || !strings.Contains(stderr, "unknown board subcommand") {
			t.Fatalf("forbidden subcommand %q got code=%d stderr=%s", forbidden, code, stderr)
		}
	}

	// No --role flag exists on board commands.
	code, _, stderr := runBoardCLI("board", "current", "--role", "owner", "--project", project, "--attempt", attempt)
	if code != 2 || !strings.Contains(stderr, "flag provided but not defined: -role") {
		t.Fatalf("--role must be rejected, got code=%d stderr=%s", code, stderr)
	}

	// Env vars alone (GITMOOT_ORG_ROLE, HERDR_PANE_ID) must NEVER authenticate.
	t.Setenv("GITMOOT_ORG_ROLE", "owner")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeShared, 1, attempt, "owner",
		[]string{"owner", "build"}, []string{"review"},
		map[string]config.BoardSeatPin{
			"owner": {BootID: db.BootID(), PID: pid + 99999, Start: start},
		},
	))
	code, envDenied, _ := runBoardCLI("board", "open", "--home", home, "--project", project, "--attempt", attempt,
		"--revision", rev, "--assignment-block", "b1", "--scope", "api", "--member", "owner=api", "--ttl", "1h", "--json")
	if code != 1 || !strings.Contains(envDenied, `"code": "unavailable"`) {
		t.Fatalf("unpinned caller with env vars must be denied, got %d: %s", code, envDenied)
	}

	// Pin owner and build, open board, verify non-owner cannot open/close/unresolved/reconcile,
	// verify basis=verified is refused, and verify revoke cuts off build immediately.
	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeShared, 1, attempt, "owner",
		[]string{"owner", "build"}, []string{"review"},
		map[string]config.BoardSeatPin{
			"owner": {BootID: db.BootID(), PID: pid, Start: start},
			"build": buildSeat.pin(),
		},
	))
	code, openOut, openErr := runBoardCLI("board", "open", "--home", home, "--project", project, "--attempt", attempt,
		"--revision", rev, "--assignment-block", "b1", "--scope", "api", "--member", "owner=api", "--member", "build=api",
		"--ttl", "1h", "--op", "open-12", "--json")
	if code != 0 {
		t.Fatalf("open failed (%d): %s %s", code, openOut, openErr)
	}
	var opened db.BoardOpened
	if err := json.Unmarshal([]byte(openOut), &opened); err != nil {
		t.Fatal(err)
	}
	epoch := fmt.Sprintf("%d", opened.Ref.Epoch)

	// User-supplied basis=verified must be refused.
	code, verOut, _ := runBoardCLI("board", "post", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch,
		"--kind", "done", "--basis", "verified", "--scope", "api", "--json")
	if code != 1 || !strings.Contains(verOut, `"code": "invalid"`) {
		t.Fatalf("basis=verified must be refused, got %d: %s", code, verOut)
	}

	// Non-owner build cannot close or view unresolved.
	for _, cmd := range [][]string{
		{"board", "close", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--json"},
		{"board", "unresolved", "--home", home, "--project", project, "--attempt", attempt, "--json"},
	} {
		resp := buildSeat.run(t, false, cmd...)
		if resp.Code != 1 || !strings.Contains(resp.Stdout, `"code": "unavailable"`) {
			t.Fatalf("non-owner %v must be unavailable: %+v", cmd, resp)
		}
	}

	// Build claims api, then owner revokes build -> claim is abandoned and build loses access immediately.
	claimResp := buildSeat.run(t, false, "board", "claim", "reserve", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--scope", "api", "--op", "c-build", "--json")
	if claimResp.Code != 0 {
		t.Fatalf("build claim failed: %+v", claimResp)
	}
	code, revOut, revErr := runBoardCLI("board", "revoke", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--member", "build", "--op", "rev-1", "--json")
	if code != 0 {
		t.Fatalf("revoke failed (%d): %s %s", code, revOut, revErr)
	}
	var revResult boardRevokeOutput
	if err := json.Unmarshal([]byte(revOut), &revResult); err != nil {
		t.Fatal(err)
	}
	if revResult.Member != "build" || len(revResult.Abandoned) != 1 {
		t.Fatalf("expected 1 abandoned claim on revoke, got %+v", revResult)
	}
	afterRevoke := buildSeat.run(t, false, "board", "current", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if afterRevoke.Code != 1 || !strings.Contains(afterRevoke.Stdout, `"code": "unavailable"`) {
		t.Fatalf("revoked member must immediately get unavailable: %+v", afterRevoke)
	}

	// Reviewer pin is always denied.
	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeShared, 1, attempt, "owner",
		[]string{"owner", "build"}, []string{"review"},
		map[string]config.BoardSeatPin{
			"review": {BootID: db.BootID(), PID: pid, Start: start},
		},
	))
	code, revDenied, _ := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if code != 1 || !strings.Contains(revDenied, `"code": "unavailable"`) {
		t.Fatalf("reviewer must be denied, got %d: %s", code, revDenied)
	}

	// Symlinked and hard-linked databases in alias homes must be denied for both read and write.
	for _, kind := range []string{"symlink", "hardlink"} {
		aliasHome := t.TempDir()
		aliasPaths := config.PathsForHome(aliasHome)
		if err := config.Initialize(aliasPaths); err != nil {
			t.Fatal(err)
		}
		writeBoardCLIConfig(t, aliasPaths, boardCLIConfig(
			db.BoardModeShared, 1, attempt, "owner",
			[]string{"owner"}, nil,
			map[string]config.BoardSeatPin{"owner": {BootID: db.BootID(), PID: pid, Start: start}},
		))
		if kind == "symlink" {
			if err := os.Symlink(paths.Database, aliasPaths.Database); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.Link(paths.Database, aliasPaths.Database); err != nil {
				t.Fatal(err)
			}
		}
		for _, cmd := range [][]string{
			{"board", "current", "--home", aliasHome, "--project", project, "--attempt", attempt, "--json"},
			{"board", "post", "--home", aliasHome, "--project", project, "--attempt", attempt, "--epoch", epoch, "--kind", "done", "--basis", "observed", "--scope", "api", "--json"},
		} {
			code, out, _ := runBoardCLI(cmd...)
			if code != 1 || !strings.Contains(out, `"code": "unavailable"`) {
				t.Fatalf("%s database %v must fail unavailable, got %d: %s", kind, cmd, code, out)
			}
		}
		if kind == "hardlink" {
			// Remove the extra link so Nlink on paths.Database returns to 1 for any later cleanup.
			if err := os.Remove(aliasPaths.Database); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestBoardCLIRestoredEventLink(t *testing.T) {
	change := db.BoardChange{BoardRef: db.BoardRef{Epoch: 12}, EventID: "b12-9", Basis: db.BoardBasisObserved,
		RestoredFrom: 3, Replaces: "b12-7"}
	line := formatBoardChangeLine(change, false)
	if !strings.Contains(line, "restored_from=b12-3") || !strings.Contains(line, "replaces=b12-7") {
		t.Fatalf("cannot follow the restoration and replacement separately: %s", line)
	}
}

func TestBoardCLISafeQuoting(t *testing.T) {
	hostile := "api\x1b[31m\nowner: evil\r\t\"\u202e"
	tok := boardSafeToken(hostile)
	if strings.ContainsAny(tok, "\x1b\n\r\t") || strings.ContainsRune(tok, '\u202e') {
		t.Fatalf("boardSafeToken leaked control/bidi chars: %q", tok)
	}
	if !strings.HasPrefix(tok, `"`) || !strings.HasSuffix(tok, `"`) {
		t.Fatalf("boardSafeToken should quote hostile token: %s", tok)
	}
	if got := boardSafeToken("example/widget"); got != "example/widget" {
		t.Fatalf("clean identifier should stay unquoted, got %q", got)
	}

	line := formatBoardChangeLine(db.BoardChange{
		BoardRef:   db.BoardRef{Project: hostile, Attempt: "r1", Epoch: 1},
		EventID:    "b1-1",
		Kind:       db.BoardKindBlocked,
		Basis:      db.BoardBasisObserved,
		Scope:      []string{hostile},
		Actor:      "build\nfake",
		Unblocker:  "owner\x1b[0m",
		SourceKind: "check",
		SourceID:   "c1\r\nforged",
		NextAction: "unblock",
		Revision:   strings.Repeat("a", 40),
	}, true)
	if strings.ContainsAny(line, "\x1b\n\r\t") || strings.ContainsRune(line, '\u202e') {
		t.Fatalf("formatBoardChangeLine leaked raw control/bidi chars: %q", line)
	}

	var stdout, stderr bytes.Buffer
	code := reportBoardError(&stdout, &stderr, false, fmt.Errorf("%w: bad\n\x1b[31mforged", db.ErrBoardInvalid))
	if code != 1 {
		t.Fatalf("expected exit 1, got %d", code)
	}
	// Strip the single trailing fmt.Fprintln newline and verify zero inner newlines or escapes.
	errText := strings.TrimSuffix(stderr.String(), "\n")
	if strings.ContainsAny(errText, "\x1b\n\r") {
		t.Fatalf("reportBoardError leaked control chars: %q", errText)
	}
}

func TestBoardCLIExpiredClaimAndFlagValidation(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	clock := setBoardClock(t, time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC))
	const (
		project = "example/widget"
		attempt = "r13"
	)
	rev := strings.Repeat("e", 40)
	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeShared, 1, attempt, "owner",
		[]string{"owner"}, nil,
		map[string]config.BoardSeatPin{
			"owner": {BootID: db.BootID(), PID: pid, Start: start},
		},
	))

	code, openOut, openErr := runBoardCLI("board", "open", "--home", home, "--project", project, "--attempt", attempt,
		"--revision", rev, "--assignment-block", "blk-13", "--scope", "api", "--member", "owner=api", "--ttl", "2h", "--op", "open-13", "--json")
	if code != 0 {
		t.Fatalf("open failed (%d): %s %s", code, openOut, openErr)
	}
	var opened db.BoardOpened
	if err := json.Unmarshal([]byte(openOut), &opened); err != nil {
		t.Fatal(err)
	}
	epoch := fmt.Sprintf("%d", opened.Ref.Epoch)

	// Reserve claim for 10m; active at t=0, visibly unowned at t=11m.
	code, claimOut, claimErr := runBoardCLI("board", "claim", "reserve", "--home", home, "--project", project, "--attempt", attempt,
		"--epoch", epoch, "--scope", "api", "--ttl", "10m", "--op", "c-exp")
	if code != 0 || !strings.Contains(claimOut, "holder=owner") {
		t.Fatalf("claim reserve failed (%d): %s %s", code, claimOut, claimErr)
	}
	*clock = clock.Add(11 * time.Minute)
	code, curOut, curErr := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt)
	if code != 0 || !strings.Contains(curOut, "holder=unowned") {
		t.Fatalf("expired claim should display holder=unowned (%d): %s %s", code, curOut, curErr)
	}

	// Flag validation checks.
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
	}{
		{"both expires and ttl", []string{"board", "open", "--home", home, "--project", project, "--attempt", attempt, "--revision", rev, "--assignment-block", "b", "--scope", "api", "--member", "owner=api", "--expires", "2026-09-02T14:00:00Z", "--ttl", "1h", "--json"}, 1},
		{"zero ttl explicitly set", []string{"board", "claim", "reserve", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--scope", "api", "--ttl", "0s", "--json"}, 1},
		{"missing deadline", []string{"board", "open", "--home", home, "--project", project, "--attempt", attempt, "--revision", rev, "--assignment-block", "b", "--scope", "api", "--member", "owner=api", "--json"}, 1},
		{"malformed member", []string{"board", "open", "--member", "owner"}, 2},
		{"malformed fallback", []string{"board", "reconcile", "--fallback", "bad"}, 2},
		{"subscribe neither", []string{"board", "subscribe", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--json"}, 1},
		{"subscribe both", []string{"board", "subscribe", "--home", home, "--project", project, "--attempt", attempt, "--epoch", epoch, "--on", "--off", "--json"}, 1},
		{"unexpected positional", []string{"board", "post", "--project", project, "extra-arg"}, 2},
	} {
		code, out, stderr := runBoardCLI(tc.args...)
		if code != tc.wantCode {
			t.Errorf("%s: got exit %d, want %d (stdout=%s stderr=%s)", tc.name, code, tc.wantCode, out, stderr)
		}
	}
}

func TestBoardCLITTLReplayWithAdvancingClock(t *testing.T) {
	home, paths, pid, start := setupBoardCLIHome(t)
	startTime := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	clock := setBoardClock(t, startTime)
	const (
		project = "example/widget"
		attempt = "r14"
	)
	rev := strings.Repeat("f", 40)
	writeBoardCLIConfig(t, paths, boardCLIConfig(
		db.BoardModeShared, 1, attempt, "owner",
		[]string{"owner", "build"}, nil,
		map[string]config.BoardSeatPin{
			"owner": {BootID: db.BootID(), PID: pid, Start: start},
		},
	))

	// 1. board open with --ttl 4h + --op replays identically after clock advances, keeping original expiry.
	openArgs := []string{
		"board", "open", "--home", home, "--project", "Example/Widget", "--attempt", attempt,
		"--revision", rev, "--assignment-block", "blk-14", "--scope", "api",
		"--member", "owner=api", "--member", "build=api",
		"--ttl", "4h", "--op", "open-ttl-1", "--json",
	}
	code, open1Out, open1Err := runBoardCLI(openArgs...)
	if code != 0 {
		t.Fatalf("open 1 failed (%d): %s %s", code, open1Out, open1Err)
	}
	var open1 db.BoardOpened
	if err := json.Unmarshal([]byte(open1Out), &open1); err != nil {
		t.Fatal(err)
	}

	*clock = startTime.Add(25 * time.Minute)
	code, open2Out, open2Err := runBoardCLI(openArgs...)
	if code != 0 {
		t.Fatalf("open retry with advancing clock failed (%d): %s %s", code, open2Out, open2Err)
	}
	var open2 db.BoardOpened
	if err := json.Unmarshal([]byte(open2Out), &open2); err != nil {
		t.Fatal(err)
	}
	if open2.Ref != open1.Ref {
		t.Fatalf("open retry diverged: first=%+v retry=%+v", open1, open2)
	}
	// Board expiry must still be startTime + 4h (NOT startTime + 25m + 4h).
	code, curOut, _ := runBoardCLI("board", "current", "--home", home, "--project", project, "--attempt", attempt, "--json")
	if code != 0 {
		t.Fatalf("current failed (%d)", code)
	}
	var page db.BoardPage
	if err := json.Unmarshal([]byte(curOut), &page); err != nil {
		t.Fatal(err)
	}
	if !page.ExpiresAt.Equal(startTime.Add(4 * time.Hour)) {
		t.Fatalf("open retry changed board expiry: got %s, want %s", page.ExpiresAt, startTime.Add(4*time.Hour))
	}
	// Changed --ttl with same --op must conflict.
	code, openConflict, _ := runBoardCLI(
		"board", "open", "--home", home, "--project", project, "--attempt", attempt,
		"--revision", rev, "--assignment-block", "blk-14", "--scope", "api",
		"--member", "owner=api", "--member", "build=api",
		"--ttl", "3h", "--op", "open-ttl-1", "--json",
	)
	if code != 1 || !strings.Contains(openConflict, `"code": "conflict"`) {
		t.Fatalf("changed open ttl with reused op must conflict, got %d: %s", code, openConflict)
	}

	epoch := fmt.Sprintf("%d", open1.Ref.Epoch)

	// 2. board claim reserve with --ttl 1h + --op replays identically after clock advances, keeping original expiry.
	claimStart := *clock
	claimArgs := []string{
		"board", "claim", "reserve", "--home", home, "--project", project, "--attempt", attempt,
		"--epoch", epoch, "--scope", "api", "--mode", "exclusive",
		"--ttl", "1h", "--op", "claim-ttl-1", "--json",
	}
	code, claim1Out, claim1Err := runBoardCLI(claimArgs...)
	if code != 0 {
		t.Fatalf("claim 1 failed (%d): %s %s", code, claim1Out, claim1Err)
	}
	var claim1 db.BoardClaimed
	if err := json.Unmarshal([]byte(claim1Out), &claim1); err != nil {
		t.Fatal(err)
	}
	*clock = claimStart.Add(15 * time.Minute)
	code, claim2Out, claim2Err := runBoardCLI(claimArgs...)
	if code != 0 {
		t.Fatalf("claim retry with advancing clock failed (%d): %s %s", code, claim2Out, claim2Err)
	}
	var claim2 db.BoardClaimed
	if err := json.Unmarshal([]byte(claim2Out), &claim2); err != nil {
		t.Fatal(err)
	}
	if claim2.Claim.ClaimID != claim1.Claim.ClaimID || !claim2.Claim.ExpiresAt.Equal(claimStart.Add(time.Hour)) {
		t.Fatalf("claim retry diverged: first=%+v retry=%+v", claim1.Claim, claim2.Claim)
	}
	// Changed --ttl with same --op must conflict.
	code, claimConflict, _ := runBoardCLI(
		"board", "claim", "reserve", "--home", home, "--project", project, "--attempt", attempt,
		"--epoch", epoch, "--scope", "api", "--mode", "exclusive",
		"--ttl", "2h", "--op", "claim-ttl-1", "--json",
	)
	if code != 1 || !strings.Contains(claimConflict, `"code": "conflict"`) {
		t.Fatalf("changed claim ttl with reused op must conflict, got %d: %s", code, claimConflict)
	}

	// 3. board post with --ttl 1h + --op replays identically after clock advances, keeping original expiry.
	postStart := *clock
	postArgs := []string{
		"board", "post", "--home", home, "--project", project, "--attempt", attempt,
		"--epoch", epoch, "--kind", "ready", "--basis", "observed", "--scope", "api",
		"--recipient", "build", "--next-action", "verify",
		"--ttl", "1h", "--op", "post-ttl-1", "--json",
	}
	code, post1Out, post1Err := runBoardCLI(postArgs...)
	if code != 0 {
		t.Fatalf("post 1 failed (%d): %s %s", code, post1Out, post1Err)
	}
	var post1 db.BoardChange
	if err := json.Unmarshal([]byte(post1Out), &post1); err != nil {
		t.Fatal(err)
	}
	*clock = postStart.Add(10 * time.Minute)
	code, post2Out, post2Err := runBoardCLI(postArgs...)
	if code != 0 {
		t.Fatalf("post retry with advancing clock failed (%d): %s %s", code, post2Out, post2Err)
	}
	var post2 db.BoardChange
	if err := json.Unmarshal([]byte(post2Out), &post2); err != nil {
		t.Fatal(err)
	}
	if post2.EventID != post1.EventID || !post2.ExpiresAt.Equal(postStart.Add(time.Hour)) {
		t.Fatalf("post retry diverged: first=%+v retry=%+v", post1, post2)
	}
	// Switching --ttl to --expires with same --op must conflict.
	code, postConflict, _ := runBoardCLI(
		"board", "post", "--home", home, "--project", project, "--attempt", attempt,
		"--epoch", epoch, "--kind", "ready", "--basis", "observed", "--scope", "api",
		"--recipient", "build", "--next-action", "verify",
		"--expires", postStart.Add(time.Hour).Format(time.RFC3339), "--op", "post-ttl-1", "--json",
	)
	if code != 1 || !strings.Contains(postConflict, `"code": "conflict"`) {
		t.Fatalf("changed post deadline mode with reused op must conflict, got %d: %s", code, postConflict)
	}

	// Verify store-normalized project and role flow through subscribe, confirm, and revoke outputs.
	code, subOut, subErr := runBoardCLI("board", "subscribe", "--home", home, "--project", "Example/Widget", "--attempt", attempt, "--epoch", epoch, "--on", "--op", "sub-norm", "--json")
	if code != 0 {
		t.Fatalf("subscribe mixed-case project failed (%d): %s %s", code, subOut, subErr)
	}
	var subResult boardSubscribeOutput
	if err := json.Unmarshal([]byte(subOut), &subResult); err != nil || subResult.Ref.Project != project {
		t.Fatalf("subscribe output not normalized by store: %+v (%v)", subResult, err)
	}
	code, revOut, revErr := runBoardCLI("board", "revoke", "--home", home, "--project", "Example/Widget", "--attempt", attempt, "--epoch", epoch, "--member", "Build", "--op", "rev-norm", "--json")
	if code != 0 {
		t.Fatalf("revoke mixed-case inputs failed (%d): %s %s", code, revOut, revErr)
	}
	var revResult boardRevokeOutput
	if err := json.Unmarshal([]byte(revOut), &revResult); err != nil || revResult.Ref.Project != project || revResult.Member != "build" {
		t.Fatalf("revoke output not normalized by store: %+v (%v)", revResult, err)
	}
}
