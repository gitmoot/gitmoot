package sandbox

import (
	"fmt"
	"io"
)

// NoNetworkExecCommand is the hidden gitmoot subcommand that runs a program
// under ExecNoNetwork: `gitmoot no-network-exec -- /abs/program args...`.
// It is an internal re-exec boundary, not an operator workflow.
const NoNetworkExecCommand = "no-network-exec"

// RunNoNetworkExec is the body of NoNetworkExecCommand, given the arguments
// after the subcommand name. It returns only when the program could not be
// started under the filter, with a non-zero status, so a caller that reads
// the exit status refuses rather than proceeding unconfined.
func RunNoNetworkExec(args []string, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "--" {
		fmt.Fprintf(stderr, "%s requires -- /absolute/program [args...]\n", NoNetworkExecCommand)
		return 2
	}
	if err := ExecNoNetwork(args[1:]); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", NoNetworkExecCommand, err)
	}
	return 1
}
