package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"proxai/internal/proxy"
)

// View is the current state, for a window that just opened.
func (g *GUI) View() *View {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.view
}

// Up connects in auto mode, or pinned to route. Without a daemon it starts
// one through the CLI.
func (g *GUI) Up(route string) error {
	if !g.client.Alive() {
		if route == "" {
			return runCLI("up")
		}
		return runCLI("manual", "-s", route)
	}
	path := "/up"
	if route != "" {
		path += "?route=" + route
	}
	return g.client.Post(path)
}

func (g *GUI) Stop() error { return g.client.Post("/down") }

func (g *GUI) Reconnect() error { return g.client.Post("/restart") }

// Act runs a banner action.
func (g *GUI) Act(action string) error {
	switch action {
	case "start":
		return g.Up("")
	case "reconnect":
		return g.Reconnect()
	case "recheck":
		g.probe()
		return nil
	case "stop-python":
		return fmt.Errorf("Another proxy is using the ports. Stop it before starting Proxai.")
	case "open-config":
		return g.OpenConfig()
	case "repair-service":
		return g.RepairService()
	}
	if route, ok := strings.CutPrefix(action, "next:"); ok {
		return g.Up(route)
	}
	return fmt.Errorf("unknown action %q", action)
}

// Check checks every route in the daemon and refreshes the latencies.
func (g *GUI) Check() ([]proxy.CheckResult, error) {
	g.mu.Lock()
	if g.checking {
		g.mu.Unlock()
		return nil, nil
	}
	g.checking = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.checking = false
		g.mu.Unlock()
	}()

	cfg := g.config()
	var routes []*proxy.Route
	for i := range cfg.Routes {
		routes = append(routes, &cfg.Routes[i])
	}
	res, err := g.client.Check(routes)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.checks, g.checkedAt = map[string]proxy.CheckResult{}, time.Now()
	for _, r := range res {
		g.checks[r.Route] = r
	}
	st := g.status
	g.mu.Unlock()
	if st != nil {
		g.update(st)
	}
	return res, nil
}

// CheckIfStale runs Check in the background when the last one is old. The
// Routes tab calls it on open: the latencies are shown only there.
func (g *GUI) CheckIfStale() {
	g.mu.Lock()
	stale := time.Since(g.checkedAt) > recheckRoutes
	g.mu.Unlock()
	if stale && g.client.Alive() {
		go g.Check()
	}
}

// Ping is the live tunnel's round trip, for the Routes tab while it is open.
func (g *GUI) Ping() (*proxy.PingResult, error) { return g.client.Ping() }

func (g *GUI) Log(since int64) (*proxy.LogChunk, error) { return g.client.Log(since) }

func (g *GUI) CopyEnv() {
	addr := g.config().Listen.HTTP
	no := strings.Join(g.config().NoProxy, ",")
	g.app.Clipboard.SetText(fmt.Sprintf("export HTTP_PROXY=http://%s HTTPS_PROXY=http://%s NO_PROXY=%s\n", addr, addr, no))
}

// CopyDiagnostics puts status, the log tail and routes.json on the clipboard.
// routes.json holds no secrets: keys stay in ~/.ssh.
func (g *GUI) CopyDiagnostics() error {
	st, err := g.client.Status(true)
	if err != nil {
		st = proxy.BuildStatus(g.config(), nil, nil, true)
	}
	stJSON, _ := json.MarshalIndent(st, "", "  ")
	logText := "(no daemon)"
	if chunk, err := g.client.Log(-1); err == nil {
		lines := strings.Split(strings.TrimRight(chunk.Text, "\n"), "\n")
		logText = strings.Join(lines[max(0, len(lines)-200):], "\n")
	}
	routes, _ := os.ReadFile(configPath())
	g.app.Clipboard.SetText(fmt.Sprintf("## status\n%s\n\n## log\n%s\n\n## routes.json\n%s", stJSON, logText, routes))
	return nil
}

func (g *GUI) OpenConfig() error   { return run("open", "-t", configPath()) }
func (g *GUI) RevealConfig() error { return run("open", "-R", configPath()) }
func (g *GUI) ConfigPath() string  { return configPath() }

// OpenDetails shows the Details window on a tab: overview, routes, servers, log, settings.
func (g *GUI) OpenDetails(tab string) {
	g.popover.Hide()
	g.app.Event.Emit("tab", tab)
	g.details.Show()
	g.details.Focus()
}

func (g *GUI) Quit() { g.app.Quit() }

// runCLI runs claude-proxy with args and returns its last output line as the error.
func runCLI(args ...string) error { return run(clpBin, args...) }

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.Contains(lines[i], "✗") {
				return fmt.Errorf("%s", strings.TrimSpace(lines[i]))
			}
		}
		return fmt.Errorf("%s", strings.TrimSpace(lines[len(lines)-1]))
	}
	return nil
}

var errNoDaemon = errors.New("the background service is not running: start the proxy or install the service in Settings")

func (g *GUI) daemonClient() (*proxy.Client, error) {
	if !g.client.Alive() {
		return nil, errNoDaemon
	}
	return g.client, nil
}

// editConfig changes routes.json through the daemon.
func (g *GUI) editConfig(change func(d *proxy.Config) error) error {
	c, err := g.daemonClient()
	if err != nil {
		return err
	}
	d := g.config().Draft()
	if err := change(d); err != nil {
		return err
	}
	next, err := d.Revalidate()
	if err != nil {
		return err
	}
	if err := c.PutConfig(next); err != nil {
		return err
	}
	g.refresh()
	return nil
}

// refresh rereads routes.json and redraws, after the GUI changed it.
func (g *GUI) refresh() {
	g.mu.Lock()
	st := g.status
	g.mu.Unlock()
	if st != nil {
		g.update(st)
	}
	if g.app != nil {
		g.app.Event.Emit("config", nil)
	}
}

func (g *GUI) CopyText(text string) { g.app.Clipboard.SetText(text) }
