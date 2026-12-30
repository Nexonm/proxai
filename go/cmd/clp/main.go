// proxai (clp) is the proxai CLI. The proxy itself runs in a
// daemon (`run`), started by launchd (`service install`) or by `up`; the
// other commands talk to it over its local API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"proxai/internal/proxy"
)

const usage = `Usage: proxai <command> [options]    (short: prx)

Commands:
  up                        Bring the proxy up, auto route (starts the daemon if needed)
  manual, m -list | -s <route> | -h
                            List routes / connect via one route and pin it / route help
  down, d                   Stop the proxy (the daemon stays, up brings it back)
  restart, r                Reconnect with the pinned route (if any), rereads routes.json
  status, s [-json]         Route, ports, exit IP, API check
  routes [-json]            Routes from routes.json
  check [-json] [route...]  Connect each route on its own (no ports), check exit IP and API
  server add|list|check|remove|exit|key
                            Add a server by address and password, it is set up over SSH (server -h)
  env                       Print proxy env exports for the current shell
  apps [-json]              AI apps, terminal tools and browsers that can be opened through the proxy
  open <app> [args...]      Open an app through the proxy; a terminal tool runs in this terminal
  install <app>             Install an app with its install command, through the proxy
  cli [args...]             Run Claude CLI through the proxy (default: --permission-mode bypassPermissions)
  app [args...]             Same as open claude: restart Claude.app through the HTTP proxy
  install-app [app]         Install the "<App> (Proxy)" Dock launcher to ~/Applications (default: claude)
  tool install | uninstall  Link proxai and prx in /usr/local/bin to this CLI, needs sudo
  logs [-n N]               Last N lines of the daemon log (default 50)
  service [-user U] install|repair|uninstall
                            Run the daemon at boot via launchd as U (default: who ran sudo), needs sudo
  update setup | apply <envelope> <archive>
                            Set up or apply a signed macOS update (administrator authorization)
  run [-idle]               Run the daemon in the foreground (what launchd and up start)
  help                      Show this help

Flags go before route names: check -json nl msk.
Every command takes -config PATH (default $CLP_CONFIG, else /Library/Application Support/proxai/routes.json,
).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(1)
	}
	cmd, args := os.Args[1], os.Args[2:]

	var code int
	switch cmd {
	case "up":
		o, _ := parseArgs(cmd, args, "", "")
		code = exitCode(call(o.config, "starting (auto)", "/up"))
	case "manual", "m":
		code = cmdManual(args)
	case "down", "d":
		o, _ := parseArgs(cmd, args, "", "")
		code = exitCode(down(o.load()))
	case "restart", "r":
		o, _ := parseArgs(cmd, args, "", "")
		code = exitCode(call(o.config, "restarting", "/restart"))
	case "status", "s":
		o, _ := parseArgs(cmd, args, "json", "")
		code = cmdStatus(o.load(), o.json)
	case "routes":
		o, _ := parseArgs(cmd, args, "json", "")
		code = cmdRoutes(o.load(), o.json)
	case "check":
		o, names := parseArgs(cmd, args, "json", "[route...]")
		code = cmdCheck(o.load(), names, o.json)
	case "server":
		code = cmdServer(args)
	case "env":
		o, _ := parseArgs(cmd, args, "", "")
		code = cmdEnv(o.load())
	case "cli": // everything after `cli` goes to claude
		code = cmdCLI(load(defaultConfig()), args)
	case "app": // everything goes to Claude.app
		code = cmdApp(load(defaultConfig()), args)
	case "apps":
		o, _ := parseArgs(cmd, args, "json", "")
		code = cmdApps(o.json)
	case "open": // everything after the app id goes to the app
		code = cmdOpen(load(defaultConfig()), args)
	case "install":
		_, rest := parseArgs(cmd, args, "", "<app>")
		code = cmdInstall(load(defaultConfig()), rest)
	case "install-app":
		_, rest := parseArgs(cmd, args, "", "[app]")
		code = cmdInstallApp(rest)
	case "tool":
		_, rest := parseArgs(cmd, args, "", "install|uninstall")
		code = cmdTool(rest)
	case "stats":
		code = cmdStatistics(args)
	case "logs":
		o, _ := parseArgs(cmd, args, "n", "")
		code = cmdLogs(o.n)
	case "service":
		o, rest := parseArgs(cmd, args, "user fallback-user", "install|repair|uninstall")
		code = cmdServiceWithUpdateLock(o, rest)
	case "update":
		code = cmdUpdate(args)
	case "run":
		o, _ := parseArgs(cmd, args, "idle", "")
		code = cmdRun(o.config, o.idle)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n%s", cmd, usage)
		code = 1
	}
	os.Exit(code)
}

// opts holds the flags a command accepted; every command also takes -config.
type opts struct {
	fallbackUser string
	config, user string
	json, idle   bool
	n            int
}

func (o *opts) load() *proxy.Config { return load(o.config) }

// parseArgs accepts only the flags named in `flags` (json, idle, user, n). Unknown flags and, when argsUsage is empty, any positional
// argument end the program with exit code 2 and the command's usage.
func parseArgs(cmd string, args []string, flags, argsUsage string) (*opts, []string) {
	o := &opts{}
	fs := flag.NewFlagSet("proxai "+cmd, flag.ContinueOnError)
	fs.StringVar(&o.config, "config", defaultConfig(), "routes.json path")
	for _, f := range strings.Fields(flags) {
		switch f {
		case "json":
			fs.BoolVar(&o.json, "json", false, "JSON output")
		case "idle":
			fs.BoolVar(&o.idle, "idle", false, "start without bringing the proxy up (up does that over the API)")
		case "user":
			fs.StringVar(&o.user, "user", "", "explicit user the daemon runs as; repair otherwise keeps the existing account")
		case "fallback-user":
			fs.StringVar(&o.fallbackUser, "fallback-user", "", "repair fallback when the existing service account is unavailable")
		case "n":
			fs.IntVar(&o.n, "n", 50, "number of lines")
		}
	}
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "\nUsage: %s\n\nFlags:\n", strings.TrimSpace("proxai "+cmd+" [flags] "+argsUsage))
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}
	if argsUsage == "" && fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument: %s\n", fs.Arg(0))
		fs.Usage()
		os.Exit(2)
	}
	if abs, err := filepath.Abs(o.config); err == nil {
		o.config = abs
	}
	return o, fs.Args()
}

func exitCode(err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, "  ✗", err)
		return 1
	}
	return 0
}

func defaultConfig() string { return proxy.ConfigPath() }

func load(path string) *proxy.Config {
	cfg, err := proxy.LoadConfig(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "✗", err)
		os.Exit(1)
	}
	return cfg
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func cmdRoutes(cfg *proxy.Config, asJSON bool) int {
	var infos []proxy.RouteInfo
	for i := range cfg.Routes {
		infos = append(infos, cfg.Info(&cfg.Routes[i]))
	}
	if asJSON {
		printJSON(infos)
		return 0
	}
	for _, r := range infos {
		fmt.Printf("%s %s  %s\n         %s\n", bold(cyan(fmt.Sprintf("%-8s", r.Name))), r.Title, dim(strings.Join(r.Aliases, ", ")), dim(r.Diagram))
	}
	return 0
}

func cmdCheck(cfg *proxy.Config, names []string, asJSON bool) int {
	var routes []*proxy.Route
	for _, n := range names {
		if strings.HasPrefix(n, "-") {
			fmt.Fprintf(os.Stderr, "✗ flag %s after a route name: flags go before routes, e.g. check -json nl msk\n", n)
			return 2
		}
		r := cfg.FindRoute(n)
		if r == nil {
			fmt.Fprintf(os.Stderr, "✗ unknown route %q\n", n)
			return 1
		}
		routes = append(routes, r)
	}
	if len(routes) == 0 {
		for i := range cfg.Routes {
			routes = append(routes, &cfg.Routes[i])
		}
	}

	// The daemon checks with its own user's ssh config and key, the ones the proxy uses.
	c := proxy.NewClient()
	results, err := c.Check(routes)
	if err != nil {
		if c.Alive() {
			fmt.Fprintln(os.Stderr, "✗", err)
			return 1
		}
		results = localSSHChecks(cfg, routes, proxy.CheckRoutes)
	} else if !asJSON {
		fmt.Println(dim("checked by the daemon, with its ssh config and key"))
	}
	if asJSON {
		printJSON(results)
	}
	code := 0
	for i, res := range results {
		if res.Skipped {
			if code == 0 {
				code = 2
			}
		} else if !res.OK {
			code = 1
		}
		if !asJSON {
			printCheck(cfg, routes[i], res)
		}
	}
	return code
}

// A second process can steal an AWG peer's live session even when the daemon
// API is unreachable. Use daemon-only AWG checks; local fallback is SSH-only.
func localSSHChecks(cfg *proxy.Config, routes []*proxy.Route, check func(*proxy.Config, []*proxy.Route) []proxy.CheckResult) []proxy.CheckResult {
	results := make([]proxy.CheckResult, len(routes))
	var sshRoutes []*proxy.Route
	var indexes []int
	for i, r := range routes {
		if r.AWG != "" {
			results[i] = proxy.CheckResult{Route: r.Name, Skipped: true, Error: "AWG check requires the daemon; skipped to protect any live connection"}
		} else {
			sshRoutes = append(sshRoutes, r)
			indexes = append(indexes, i)
		}
	}
	if len(sshRoutes) > 0 {
		for i, r := range check(cfg, sshRoutes) {
			results[indexes[i]] = r
		}
	}
	return results
}

func printCheck(cfg *proxy.Config, r *proxy.Route, res proxy.CheckResult) {
	if res.Skipped {
		fmt.Printf("%s %s %s\n    %s\n", dim("—"), bold(cyan(fmt.Sprintf("%-7s", r.Name))), cfg.Title(r), dim(res.Error))
		return
	}
	fmt.Printf("%s %s %s\n", mark(res.OK), bold(cyan(fmt.Sprintf("%-7s", r.Name))), cfg.Title(r))
	if res.Error != "" {
		fmt.Printf("    ssh     %s\n", red(res.Error))
		return
	}
	fmt.Printf("    ping    %dms  %s\n", res.PingMs, dim(fmt.Sprintf("(connected in %dms)", res.ConnectMs)))
	fmt.Printf("    exit    %s\n", exitLine(res.Exit))
	fmt.Printf("    api     %s\n", apiLine(res.API))
}

func exitLine(e *proxy.ExitCheck) string {
	switch {
	case e.Error != "":
		return red("could not verify: " + e.Error)
	case e.OK:
		return e.IP + dim("  "+e.Server)
	default:
		return red(fmt.Sprintf("%s, expected %s", e.IP, e.ExpectedIP)) + dim("  "+e.Server)
	}
}

func apiLine(a *proxy.APICheck) string {
	if a.Error != "" {
		return red("unreachable: " + a.Error)
	}
	if !a.OK {
		return red(fmt.Sprintf("HTTP %d, blocked", a.Status)) + dim(fmt.Sprintf("  %dms", a.LatencyMs))
	}
	return fmt.Sprintf("HTTP %d", a.Status) + dim(fmt.Sprintf("  %dms", a.LatencyMs))
}

func cmdRun(cfgPath string, idle bool) int {
	logger := log.New(os.Stderr, "", log.LstdFlags)
	// ponytail: the log is cut to zero past 5 MB at daemon start, no .prev copy
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode().IsRegular() && fi.Size() > logMaxBytes {
		os.Stderr.Truncate(0)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := &proxy.Daemon{CfgPath: cfgPath, Log: logger}
	if err := d.Serve(ctx, idle); err != nil {
		logger.Printf("✗ %v", err)
		return 1
	}
	return 0
}

func cmdStatus(cfg *proxy.Config, asJSON bool) int {
	st, err := proxy.NewClient().Status(true)
	if err != nil {
		st = proxy.BuildStatus(cfg, nil, nil, true)
	}
	if asJSON {
		printJSON(st)
	} else {
		printStatus(st)
	}
	if st.OK {
		return 0
	}
	return 1
}

func printStatus(st *proxy.Status) {
	paintState := stateColor(st.State)
	fmt.Printf("%s proxai — %s\n", paintState("●"), bold(paintState(st.State)))
	if st.Route != nil {
		pin := ""
		if st.Pinned {
			pin = yellow("  ★ pinned") + dim(" (back to auto: up)")
		}
		fmt.Printf("    Route    %s  %s%s\n             %s\n", bold(cyan(st.Route.Name)), st.Route.Title, pin, dim(st.Route.Diagram))
	}
	fmt.Printf("  %s SOCKS    %s\n", mark(st.SOCKS.Up), portLine(st.SOCKS))
	fmt.Printf("  %s HTTP     %s\n", mark(st.HTTP.Up), portLine(st.HTTP))
	if st.Exit != nil {
		fmt.Printf("  %s Exit IP  %s\n", mark(st.Exit.OK), exitLine(st.Exit))
	}
	if len(st.Services) > 0 {
		for _, name := range []string{"Anthropic", "ChatGPT", "OpenAI API"} {
			if a := st.Services[name]; a != nil {
				fmt.Printf("  %s %-10s %s\n", mark(a.OK), name, apiLine(a))
			}
		}
	} else if st.API != nil {
		fmt.Printf("  %s API      %s\n", mark(st.API.OK), apiLine(st.API))
	}
	if p := st.Process; p != nil {
		fmt.Println(dim(fmt.Sprintf("    Daemon   pid %d · %s · up %s · reconnects %d", p.PID, p.User, time.Since(p.StartedAt).Round(time.Second), p.Reconnects)))
		if p.LastError != "" {
			fmt.Printf("    Error    %s\n", red(p.LastError))
		}
	}
	switch st.State {
	case "foreign":
		fmt.Println(yellow("  Ports are held by another program (python proxai?)"))
	case "stopped":
		fmt.Println(cyan("\n  → up"))
	default:
		fmt.Println(cyan("\n  → cli · app · manual -list · down"))
	}
}

func portLine(p proxy.PortInfo) string {
	if p.Up {
		return p.Addr
	}
	return p.Addr + "  " + red("down")
}
