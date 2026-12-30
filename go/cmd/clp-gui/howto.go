package main

import (
	"net"
	"os"

	"proxai/internal/desktop"
)

// HowTo is what the manual setup part of the Apps tab shows: the addresses come from
// routes.json, not from the text.
type HowTo struct {
	SOCKS             string `json:"socks"`
	HTTP              string `json:"http"`
	SOCKSHost         string `json:"socksHost"`
	SOCKSPort         string `json:"socksPort"`
	LauncherInstalled bool   `json:"launcherInstalled"`
	ToolInstalled     bool   `json:"toolInstalled"`
}

func (g *GUI) HowTo() HowTo {
	l := g.config().Listen
	host, port, _ := net.SplitHostPort(l.SOCKS)
	claude, _ := desktop.Find("claude")
	_, err := os.Stat(desktop.LauncherPath(claude))
	return HowTo{SOCKS: l.SOCKS, HTTP: l.HTTP, SOCKSHost: host, SOCKSPort: port,
		LauncherInstalled: err == nil, ToolInstalled: desktop.ToolInstalled(clpBin)}
}

// InstallLauncher puts Claude (Proxy).app in ~/Applications, to keep in the Dock.
func (g *GUI) InstallLauncher() error { return g.AddLauncher("claude") }
