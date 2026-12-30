//go:build unix && !darwin

package proxy

import "net"

// peerIsAdmin: claude-proxy only ships for macOS; elsewhere every local user may edit.
func peerIsAdmin(net.Conn) (bool, error) { return true, nil }
