//go:build !windows

package main

import "syscall"

// detachAttr puts the background proxy in its own session, so closing the
// terminal or its process group does not kill it.
func detachAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
