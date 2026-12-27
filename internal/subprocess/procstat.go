package subprocess

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ProcStatFields reads <procRoot>/<pid>/stat and returns the fields after the
// command name: index 0 is the state (field 3 of proc(5)), index 2 the process
// group. The command name sits in parentheses and may itself contain spaces and
// ')', so the split is after the last one.
func ProcStatFields(procRoot string, pid int) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return nil, err
	}
	stat := string(data)
	closeParen := strings.LastIndexByte(stat, ')')
	if closeParen < 0 {
		return nil, errors.New("process stat missing command terminator")
	}
	return strings.Fields(stat[closeParen+1:]), nil
}

// GroupHasLiveMembers reports whether process group pgid has a member that is
// not a zombie. Without a readable /proc it answers true: unknown is not empty.
func GroupHasLiveMembers(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	want := strconv.Itoa(pgid)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		fields, err := ProcStatFields("/proc", pid)
		if err != nil || len(fields) <= 2 {
			continue
		}
		if fields[2] == want && fields[0] != "Z" && fields[0] != "X" {
			return true
		}
	}
	return false
}
