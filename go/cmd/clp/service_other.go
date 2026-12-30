//go:build !darwin

package main

import (
	"fmt"
	"os"

	"proxai/internal/proxy"
)

func cmdService(o *opts, args []string) int {
	fmt.Fprintln(os.Stderr, "✗ service is macOS only for now; run the daemon with: proxai run")
	return 1
}

func cmdApp(cfg *proxy.Config, args []string) int     { return macOnly("app") }
func cmdApps(asJSON bool) int                         { return macOnly("apps") }
func cmdOpen(cfg *proxy.Config, args []string) int    { return macOnly("open") }
func cmdInstall(cfg *proxy.Config, args []string) int { return macOnly("install") }
func cmdInstallApp(args []string) int                 { return macOnly("install-app") }
func cmdTool(args []string) int                       { return macOnly("tool") }

func macOnly(cmd string) int {
	fmt.Fprintf(os.Stderr, "✗ %s is macOS only for now\n", cmd)
	return 1
}

func serviceIPCInstalled() bool { return false }
