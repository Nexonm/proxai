package main

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"proxai/internal/proxy"
	"proxai/internal/serversetup"
)

const (
	probeEvery    = time.Minute     // full status with exit IP and API checks
	recheckRoutes = 5 * time.Minute // route latencies refresh when the Routes tab opens
)

// GUI is bound to the frontend: its exported methods are what the popover
// and the Details window call. Everything goes through the daemon API or the
// claude-proxy CLI, the GUI keeps no proxy state of its own.
type GUI struct {
	app         *application.App
	tray        *application.SystemTray
	popover     *application.WebviewWindow
	details     *application.WebviewWindow
	notifier    *notifications.NotificationService
	client      *proxy.Client
	diagnostics *diagnostics
	updates     updateState

	mu        sync.Mutex
	cfg       *proxy.Config
	cfgErr    error // routes.json could not be read; cfg is the last good one
	status    *proxy.Status
	view      *View
	checks    map[string]proxy.CheckResult
	checkedAt time.Time
	checking  bool
	settings  Settings
	badSince  time.Time
	downSent  bool
	icon      string
	setupSeen bool // Details opened once for the first run steps

	serverChecks    map[string]serverCheck
	setup           serversetup.Session
	pendingAWG      *pendingAWGSetup
	awgSetupOptions serversetup.AWGOptions
	awgLifecycle    sync.Mutex
}

// pump follows the daemon's /events and runs a full probe on every change and
// once a minute. Without a daemon it polls the ports every 2 s.
func (g *GUI) pump(ctx context.Context) {
	go func() {
		for range time.Tick(probeEvery) {
			g.probe()
		}
	}()
	for ctx.Err() == nil {
		events, err := g.client.Events(ctx)
		if err != nil {
			g.update(proxy.BuildStatus(g.config(), nil, nil, false))
			time.Sleep(2 * time.Second)
			continue
		}
		for st := range events {
			g.update(st)
			go g.probe()
		}
	}
}

// selectedServices identifies running Claude and Codex/ChatGPT processes. If
// none are detected, show every supported check rather than guessing.
func selectedServices(lines []string) map[string]bool {
	selected := map[string]bool{}
	for _, line := range lines {
		fields := strings.Fields(strings.ToLower(line))
		if len(fields) == 0 {
			continue
		}
		exe := fields[0]
		switch {
		case strings.Contains(exe, "/claude.app/contents/macos/claude"), strings.HasSuffix(exe, "/claude"), exe == "claude":
			selected["Anthropic"] = true
		case strings.Contains(exe, "/codex.app/contents/macos/codex"), strings.Contains(exe, "/chatgpt.app/contents/macos/chatgpt"), strings.Contains(exe, "/chatgpt.app/contents/macos/codex"), strings.HasSuffix(exe, "/codex"), exe == "codex":
			selected["ChatGPT"], selected["OpenAI API"] = true, true
		}
	}
	return selected
}

func selectStatusServices(st *proxy.Status) {
	if len(st.Services) == 0 {
		return
	}
	out, _ := exec.Command("ps", "-xww", "-o", "args=").Output()
	selected := selectedServices(strings.Split(string(out), "\n"))
	if len(selected) != 0 {
		for name := range st.Services {
			if !selected[name] {
				delete(st.Services, name)
			}
		}
	}
	st.API = nil
}

func (g *GUI) probe() {
	st, err := g.client.Status(true)
	if err != nil {
		st = proxy.BuildStatus(g.config(), nil, nil, true)
	}
	selectStatusServices(st)
	g.update(st)
}

// config rereads routes.json, so edits show up without restarting the GUI.
// A broken file keeps the last good config and shows a banner.
func (g *GUI) config() *proxy.Config {
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg, err := proxy.LoadConfig(configPath())
	g.cfgErr = err
	if err == nil {
		g.cfg = cfg
	}
	return g.cfg
}

func (g *GUI) update(st *proxy.Status) {
	g.diagnostics.state(st)
	cfg := g.config()
	g.mu.Lock()
	// An event carries no probes; keep the last ones while the route is the same.
	if st.Exit == nil && g.status != nil && sameRoute(st, g.status) {
		st.Exit, st.API, st.Services = g.status.Exit, g.status.API, g.status.Services
	}
	g.status = st
	tr := localizer(g.settings.Language)
	v := buildView(cfg, st, g.checks, g.checkedAt, time.Now(), setupStep(cfg, st, serviceInstalled()), g.settings.Language)
	if repair, detail := serviceRepairReason(serviceInstalled(), st, g.cfgErr); repair || proxy.ServiceIPCNeedsRepair() {
		v.Setup = ""
		v.Icon, v.Tone, v.Title = "alert", "bad", tr("Background service needs repair")
		v.Banner = &Banner{Tone: "warn", Title: v.Title, Body: tr("Proxai could not access its settings or start its service. Restore access without deleting your routes or keys."), Detail: detail, Action: "repair-service", ActionLabel: tr("Repair service…")}
	} else if g.cfgErr != nil {
		v.Icon, v.Tone, v.Title = "alert", "bad", tr("routes.json has an error")
		v.Banner = &Banner{Tone: "bad", Title: g.cfgErr.Error(),
			Body:   tr("The proxy keeps the last good settings until the file is fixed."),
			Action: "open-config", ActionLabel: tr("Open routes.json")}
	}
	g.view = v
	showLabel := g.settings.ShowLabel
	firstRun := v.Setup != "" && !g.setupSeen
	g.setupSeen = g.setupSeen || firstRun
	g.mu.Unlock()
	if firstRun {
		g.OpenDetails("overview")
	}

	g.app.Event.Emit("view", v)
	g.setIcon(v.Icon)
	label := ""
	if showLabel && st.Route != nil {
		label = st.Route.Hops[0].City
	}
	g.tray.SetLabel(label)
	g.tray.SetTooltip("Proxai: " + v.Title)
	g.notify(v)
}

func sameRoute(a, b *proxy.Status) bool {
	return a.Route != nil && b.Route != nil && a.Route.Name == b.Route.Name && a.State == b.State
}

// setIcon switches the tray icon; reconnecting blinks between two frames.
func (g *GUI) setIcon(name string) {
	g.mu.Lock()
	prev := g.icon
	g.icon = name
	g.mu.Unlock()
	if name == prev {
		return
	}
	g.tray.SetTemplateIcon(icon(name))
	if name == "reconnecting" {
		go func() {
			for i := 1; ; i++ {
				time.Sleep(600 * time.Millisecond)
				g.mu.Lock()
				still := g.icon == "reconnecting"
				g.mu.Unlock()
				if !still {
					return
				}
				g.tray.SetTemplateIcon(icon([]string{"reconnecting", "reconnecting2"}[i%2]))
			}
		}()
	}
}
