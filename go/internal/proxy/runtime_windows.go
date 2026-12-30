package proxy

import (
	"context"
	"errors"
	"net"
	"os"
)

// The distributed application and authenticated shared IPC currently target
// macOS. Do not silently use the previous unchecked Windows socket protocol.
var errUnsupportedIPC = errors.New("authenticated local IPC is not implemented on Windows")

type runtimeLocation struct{}

func currentRuntime() (runtimeLocation, error)                      { return runtimeLocation{}, errUnsupportedIPC }
func (runtimeLocation) dial(context.Context, int) (net.Conn, error) { return nil, errUnsupportedIPC }
func listenRuntime(runtimeLocation) (net.Listener, func(), error)   { return nil, nil, errUnsupportedIPC }
func SocketPath() string                                            { return "" }
func LogPath() string                                               { return "" }
func CheckRuntime() error                                           { return errUnsupportedIPC }
func ServiceIPCNeedsRepair() bool                                   { return false }
func OpenLog(bool) (*os.File, error)                                { return nil, errUnsupportedIPC }
func ReadMode() string                                              { return "down" }
func WriteMode(string) error                                        { return errUnsupportedIPC }
