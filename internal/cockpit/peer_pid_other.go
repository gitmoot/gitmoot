//go:build !linux

package cockpit

import (
	"errors"
	"net"
)

// unixPeerPID fails closed where the peer process cannot be verified.
func unixPeerPID(net.Conn) (int, error) {
	return 0, errors.New("peer process check needs Linux")
}
