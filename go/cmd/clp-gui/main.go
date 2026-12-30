// clp-gui is the claude-proxy menu bar app: a tray icon, a popover and a
// Details window over the daemon API. Quitting it leaves the proxy running.
package main

import (
	"context"
	"embed"
	"io/fs"
	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"proxai/internal/proxy"
)

//go:embed frontend
var frontend embed.FS

//go:embed icons/*.png
var icons embed.FS

func icon(name string) []byte {
	data, _ := icons.ReadFile("icons/" + name + ".png")
	return data
}

func main() {
	assets, _ := fs.Sub(frontend, "frontend")
	// Until routes.json can be read the GUI runs on the empty config and
	// shows what is wrong; it never exits over the file.
	g := &GUI{client: proxy.NewClient(), notifier: notifications.New(), settings: loadSettings(), cfg: proxy.EmptyConfig()}

	app := application.New(application.Options{
		Name:     "Proxai",
		Services: []application.Service{application.NewService(g), application.NewService(g.notifier)},
		Assets:   application.AssetOptions{Handler: application.BundledAssetFileServer(assets)},
		Mac:      application.MacOptions{ActivationPolicy: application.ActivationPolicyAccessory},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.nexonm.proxai.gui",
		},
	})
	g.app = app
	g.diagnostics = newDiagnostics()
	go g.diagnostics.run()

	g.popover = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:            "popover",
		URL:             "/index.html",
		Width:           360,
		Height:          560,
		Frameless:       true,
		AlwaysOnTop:     true,
		Hidden:          true,
		DisableResize:   true,
		HideOnEscape:    true,
		HideOnFocusLost: true,
	})
	g.popover.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		g.popover.Hide()
		e.Cancel()
	})

	g.details = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:      "details",
		Title:     "Proxai",
		URL:       "/details.html",
		Width:     920,
		Height:    640,
		MinWidth:  720,
		MinHeight: 480,
		Hidden:    true,
	})
	g.details.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		g.details.Hide()
		e.Cancel()
	})

	g.tray = app.SystemTray.New()
	g.tray.SetTemplateIcon(icon("off"))
	g.configureTrayMenu()
	g.tray.AttachWindow(g.popover).WindowOffset(4)

	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		g.notifier.RequestNotificationAuthorization()
		g.registerNotificationActions()
		go g.pump(context.Background())
		go g.updateLoop(context.Background())
	})

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

func (g *GUI) configureTrayMenu() {
	tr := localizer(g.UILanguage())
	menu := g.app.NewMenu()
	menu.Add(tr("Details…")).OnClick(func(*application.Context) { g.OpenDetails("overview") })
	menu.Add(tr("Check for updates…")).OnClick(func(*application.Context) {
		g.OpenDetails("settings")
		go g.CheckForUpdates()
	})
	menu.AddSeparator()
	menu.Add(tr("Quit menu bar app (proxy keeps running)")).OnClick(func(*application.Context) { g.app.Quit() })
	g.tray.SetMenu(menu)
}
