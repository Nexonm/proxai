package proxy

import (
	"fmt"
	"golang.org/x/sys/unix"
	"net"
)

func peerIdentity(c net.Conn) (int, int, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, 0, fmt.Errorf("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var cred *unix.Ucred
	var e error
	if err = raw.Control(func(fd uintptr) { cred, e = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, 0, err
	}
	if e != nil {
		return 0, 0, e
	}
	return int(cred.Uid), int(cred.Pid), nil
}
