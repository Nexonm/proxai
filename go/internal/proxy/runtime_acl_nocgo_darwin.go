//go:build darwin && !cgo

package proxy

import "errors"

func checkDirectoryACL(string) error {
	return errors.New("secure macOS IPC requires a cgo build to verify directory ACLs")
}

func checkFileACL(uintptr) error { return checkDirectoryACL("") }
