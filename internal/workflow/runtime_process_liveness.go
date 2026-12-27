package workflow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RuntimeProcessGroupID returns the process group recorded for pid from Linux
// /proc. It is observation-only in Slice C; group killing belongs to Slice D.
func RuntimeProcessGroupID(pid int) int {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	closeParen := strings.LastIndexByte(string(data), ')')
	if closeParen < 0 {
		return 0
	}
	fields := strings.Fields(string(data[closeParen+1:]))
	if len(fields) <= 2 {
		return 0
	}
	pgid, _ := strconv.Atoi(fields[2])
	return pgid
}

// RuntimeProcessIdentity returns the Linux /proc starttime identity for pid.
// Empty means the identity is unavailable. Starttime is stable for a process's
// lifetime and changes when the kernel recycles a PID.
func RuntimeProcessIdentity(pid int) string {
	identity, _ := runtimeProcessIdentity(pid, "/proc")
	return identity
}

// RuntimeProcessLiveness reports whether pid still names the exact process whose
// starttime identity was recorded at dispatch. known=false is deliberately
// neutral: callers must not turn missing /proc access or missing identity into a
// dead-process verdict.
func RuntimeProcessLiveness(pid int, identity string) (live bool, known bool) {
	return runtimeProcessLiveness(pid, identity, "/proc")
}

func runtimeProcessLiveness(pid int, identity, procRoot string) (live bool, known bool) {
	if pid <= 0 {
		return false, false
	}
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return false, false
	}
	// Distinguish an unavailable process table (for example macOS has no /proc)
	// from a readable process table whose specific PID entry is gone. Only the
	// latter confirms that a process with a previously recorded identity died.
	if _, err := os.Stat(procRoot); err != nil {
		return false, false
	}
	current, err := runtimeProcessIdentity(pid, procRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, true
		}
		return false, false
	}
	return current == identity, true
}

func runtimeProcessIdentity(pid int, procRoot string) (string, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", err
	}
	// /proc/<pid>/stat's second field is parenthesized comm and may contain
	// spaces or ')' characters. Split after its final ')' so fields[0] is field
	// 3 (state); starttime is field 22, therefore fields[19].
	closeParen := strings.LastIndexByte(string(data), ')')
	if closeParen < 0 {
		return "", errors.New("process stat missing command terminator")
	}
	fields := strings.Fields(string(data[closeParen+1:]))
	if len(fields) <= 19 {
		return "", errors.New("process stat missing starttime")
	}
	startTime := strings.TrimSpace(fields[19])
	if startTime == "" {
		return "", errors.New("process stat has empty starttime")
	}
	return startTime, nil
}

const runtimeGroupSettleWait = 200 * time.Millisecond

// VerifyRuntimeGroupEmpty checks whether the recorded runtime process group has
// no live members left. It requires runtimePID == runtimePGID (so the recorded
// process was a dedicated process-group leader) and never treats the current
// process's own group as a runtime group. On the common empty-group path this
// does a single kill(-pgid, 0) syscall returning ESRCH.
func VerifyRuntimeGroupEmpty(runtimePID, runtimePGID int, recordedIdentity string) (empty bool, reason string) {
	if runtimePGID <= 0 || runtimePID != runtimePGID || runtimePGID == syscall.Getpgrp() {
		return true, ""
	}
	probeErr := syscall.Kill(-runtimePGID, 0)
	if errors.Is(probeErr, syscall.ESRCH) {
		return true, ""
	}
	deadline := time.Now().Add(runtimeGroupSettleWait)
	for time.Now().Before(deadline) {
		if !hasLiveGroupMembers(runtimePGID) {
			return true, ""
		}
		time.Sleep(10 * time.Millisecond)
		probeErr = syscall.Kill(-runtimePGID, 0)
		if errors.Is(probeErr, syscall.ESRCH) {
			return true, ""
		}
	}
	if !hasLiveGroupMembers(runtimePGID) {
		return true, ""
	}
	recordedIdentity = strings.TrimSpace(recordedIdentity)
	currentIdentity := strings.TrimSpace(RuntimeProcessIdentity(runtimePGID))
	if currentIdentity != "" && recordedIdentity != "" && currentIdentity != recordedIdentity {
		// The leader PID/PGID was recycled to an unrelated process, which means
		// our original process group already emptied.
		return true, ""
	}
	return false, fmt.Sprintf("runtime process group %d still has live members after delivery (pid=%d, recorded_starttime=%q, current_leader_starttime=%q, probe=%v); retaining runtime_pgid",
		runtimePGID, runtimePID, recordedIdentity, currentIdentity, probeErr)
}

func hasLiveGroupMembers(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		// Cannot inspect /proc; fail closed on the non-ESRCH kill(-pgid, 0).
		return true
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		closeParen := strings.LastIndexByte(string(data), ')')
		if closeParen < 0 {
			continue
		}
		fields := strings.Fields(string(data[closeParen+1:]))
		if len(fields) <= 2 {
			continue
		}
		if fields[0] == "Z" || fields[0] == "X" {
			continue
		}
		memberPGID, err := strconv.Atoi(fields[2])
		if err == nil && memberPGID == pgid {
			return true
		}
	}
	return false
}
