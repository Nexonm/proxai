//go:build unix && !darwin && !linux

package proxy

import (
	"errors"
	"net"
)

func peerIdentity(net.Conn) (int, int, error) {
	return 0, 0, errors.New("peer identity unavailable on this platform")
}
