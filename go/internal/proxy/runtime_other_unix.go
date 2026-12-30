//go:build unix && !darwin

package proxy

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
)

func checkDirectoryACL(string) error { return nil }
func checkServiceRoot() error        { return errors.New("system service is macOS only") }
func defaultRuntime() (runtimeLocation, error) {
	uid := os.Geteuid()
	dir := filepath.Join(os.TempDir(), "proxai-user-"+strconv.Itoa(uid))
	return runtimeLocation{dir: dir, log: filepath.Join(dir, "daemon.log"), uid: uid}, nil
}
func ServiceIPCNeedsRepair() bool { return false }

func checkFileACL(uintptr) error { return nil }
