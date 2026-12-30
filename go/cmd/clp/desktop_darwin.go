package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"proxai/internal/desktop"
	"proxai/internal/proxy"
)

// cmdApp is `open claude`, kept for the old Claude (Proxy) launchers.
func cmdApp(cfg *proxy.Config, args []string) int {
	return cmdOpen(cfg, append([]string{"claude"}, args...))
}

func cmdApps(asJSON bool) int {
	list := desktop.List()
	if asJSON {
		for i := range list {
			list[i].Icon = ""
		}
		printJSON(list)
		return 0
	}
	group := ""
	for _, s := range list {
		if s.Group != group {
			group = s.Group
			fmt.Println(dim(group))
		}
		state := dim("not installed · prx install " + s.ID)
		switch {
		case s.Running && s.Proxied:
			state = green("open through the proxy")
		case s.Running:
			state = yellow("open without the proxy · prx open " + s.ID)
		case s.Installed:
			state = "installed"
		}
		fmt.Printf("  %-14s %-12s %s\n", s.ID, s.Name, state)
	}
	return 0
}

// cmdOpen starts an app through the proxy. A CLI app runs in this terminal,
// or in a new Terminal window when there is none (a Dock launcher).
func cmdOpen(cfg *proxy.Config, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: proxai open <app> [args...]    (apps: prx apps)")
		return 2
	}
	a, err := desktop.Find(args[0])
	if err != nil {
		return exitCode(err)
	}
	if a.Kind == desktop.CLI && term.IsTerminal(int(os.Stdin.Fd())) {
		cmd, err := desktop.Command(cfg, a, args[1:])
		if err != nil {
			return exitCode(err)
		}
		return runAttached(cmd, nil)
	}
	cli, err := selfPath()
	if err != nil {
		return exitCode(err)
	}
	if err := desktop.Open(cfg, a, args[1:], cli, func(s string) { fmt.Println("  " + cyan("●") + " " + s) }); err != nil {
		return exitCode(err)
	}
	fmt.Printf("  %s %s opened through the proxy\n", green("✓"), a.Name)
	return 0
}

// cmdInstall runs the app's install command in this terminal through the proxy.
func cmdInstall(cfg *proxy.Config, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Usage: proxai install <app>    (apps: prx apps)")
		return 2
	}
	a, err := desktop.Find(args[0])
	if err != nil {
		return exitCode(err)
	}
	cmd, err := desktop.InstallCommand(cfg, a)
	if err != nil {
		return exitCode(err)
	}
	fmt.Printf("  %s Installing %s through the proxy: %s\n\n", cyan("●"), a.Name, a.Install)
	code := runAttached(cmd, nil)
	if code == 0 {
		fmt.Printf("\n  %s %s installed. This window can be closed.\n", green("✓"), a.Name)
	} else {
		fmt.Printf("\n  %s install failed with code %d\n", red("✗"), code)
	}
	return code
}

// selfPath is this binary with symlinks resolved: the CLI inside Claude Proxy.app.
func selfPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// cmdInstallApp puts the app's "(Proxy)" launcher in ~/Applications, Claude by default.
func cmdInstallApp(args []string) int {
	id := "claude"
	if len(args) > 0 {
		id = args[0]
	}
	a, err := desktop.Find(id)
	if err != nil {
		return exitCode(err)
	}
	cli, err := selfPath()
	if err != nil {
		return exitCode(err)
	}
	app, err := desktop.InstallLauncher(cli, a)
	if err != nil {
		return exitCode(err)
	}
	fmt.Printf("%s installed: %s\n", green("●"), app)
	fmt.Println(cyan("\n  → open \"" + a.Name + " (Proxy)\" from ~/Applications, or: prx open " + a.ID))
	return 0
}

func cmdTool(args []string) int {
	if len(args) != 1 || (args[0] != "install" && args[0] != "uninstall") {
		fmt.Fprintln(os.Stderr, "Usage: sudo proxai tool install | uninstall")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintf(os.Stderr, "✗ needs root: sudo proxai tool %s\n", args[0])
		return 1
	}
	if args[0] == "uninstall" {
		if err := desktop.UninstallTool(); err != nil {
			return exitCode(err)
		}
		fmt.Println("● removed: " + strings.Join(desktop.ToolLinks, ", "))
		return 0
	}
	cli, err := selfPath()
	if err != nil {
		return exitCode(err)
	}
	if err := desktop.InstallTool(cli); err != nil {
		return exitCode(err)
	}
	fmt.Printf("%s linked %s → %s\n", green("●"), strings.Join(desktop.ToolLinks, ", "), cli)
	return 0
}
