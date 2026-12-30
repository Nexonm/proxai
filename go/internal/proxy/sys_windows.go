package proxy

import (
	"net"
	"os"
)

func fileGid(os.FileInfo) int { return -1 }

// peerIsAdmin: the API socket lives in ProgramData, writable by administrators only.
func peerIsAdmin(net.Conn) (bool, error) { return true, nil }
