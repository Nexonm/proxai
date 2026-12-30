package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"proxai/internal/proxy"
)

// View is everything the popover and the tray icon show. The frontend only
// renders it; every decision about wording and actions is made here.
type View struct {
	Icon     string        `json:"icon"` // connected, pinned, reconnecting, alert, off
	Tone     string        `json:"tone"` // ok, busy, bad, off
	Title    string        `json:"title"`
	Subtitle string        `json:"subtitle"`
	Chain    []string      `json:"chain"`
	Checks   []CheckRow    `json:"checks"`
	Banner   *Banner       `json:"banner"`
	Routes   []RouteRow    `json:"routes"`
	CheckAge string        `json:"checkAge"`
	Running  bool          `json:"running"` // Stop is shown, otherwise Start
	Setup    string        `json:"setup"`   // first run step left: service, server, or ""
	Pinned   string        `json:"pinned"`  // name of the route pinned by hand, "" in auto mode
	Status   *proxy.Status `json:"status"`
}

type CheckRow struct {
	Label string `json:"label"`
	Value string `json:"value"`
	State string `json:"state"` // ok, bad, info, pending
}

// Banner explains a problem in plain words with one action that fixes it.
// Action is one of start, reconnect, recheck, stop-python, next:<route>, open-config.
// The popover shows only Body and the button, under the view title; Title and
// Detail (addresses, raw errors) are for the Details window.
type Banner struct {
	Tone        string `json:"tone"` // warn, bad, off
	Title       string `json:"title"`
	Body        string `json:"body"`
	Detail      string `json:"detail"`
	Action      string `json:"action"`
	ActionLabel string `json:"actionLabel"`
}

type RouteRow struct {
	Name     string `json:"name"` // "" for auto
	Label    string `json:"label"`
	Path     string `json:"path"`
	Latency  string `json:"latency"`
	Failed   bool   `json:tr("failed")`
	Selected bool   `json:"selected"`
	Active   bool   `json:"active"`
}

// setupStep is the first run step still left. A daemon started with up
// counts as a service: the proxy works without launchd.
func setupStep(cfg *proxy.Config, st *proxy.Status, serviceInstalled bool) string {
	switch {
	case !serviceInstalled && st.Process == nil:
		return "service"
	case len(cfg.Servers) == 0:
		return "server"
	}
	return ""
}

func buildView(cfg *proxy.Config, st *proxy.Status, checks map[string]proxy.CheckResult, checkedAt, now time.Time, setup string, languages ...string) *View {
	tr := localizer(languages...)
	v := &View{Status: st, Setup: setup}
	switch setup {
	case "service":
		v.Icon, v.Tone, v.Title, v.Subtitle = "off", "off", tr("Set up Proxai"), tr("Step 1 of 3")
		return v
	case "server":
		v.Icon, v.Tone, v.Title, v.Subtitle = "off", "off", tr("Add your server"), tr("Step 2 of 3")
		return v
	}
	p := st.Process
	mode := ""
	if p != nil {
		mode = p.Mode
	}
	active := ""
	if st.Route != nil {
		active = st.Route.Name
		v.Chain = chain(st.Route, languages...)
	}

	if st.Pinned && st.Route != nil {
		v.Pinned = st.Route.Name
	}

	switch {
	case st.State == "foreign":
		v.Icon, v.Tone, v.Title = "alert", "bad", tr("Another program uses the proxy ports")
		v.Banner = &Banner{Tone: "bad", Title: tr("Proxy ports are in use"),
			Body:   tr("Another program is using the proxy ports. Stop it before starting Proxai."),
			Detail: tr("%s and %s are held by another program.", st.SOCKS.Addr, st.HTTP.Addr),
			Action: ""}
	case st.State == "stopped":
		v.Icon, v.Tone, v.Title = "off", "off", tr("Proxy is off")
		v.Banner = &Banner{Tone: "off", Title: tr("Stopped on purpose, ports are closed"),
			Body: tr("Apps cannot use the proxy until you turn it on."), Action: "start", ActionLabel: tr("Turn on")}
		if p == nil {
			v.Banner.Title = tr("The background service is not running")
		}
	case mode == "starting":
		v.Icon, v.Tone, v.Title, v.Subtitle = "reconnecting", "busy", tr("Connecting…"), tr("Trying your servers in order")
		v.Running = true
	case st.State == "partial":
		v.Icon, v.Tone, v.Title, v.Running = "reconnecting", "busy", tr("Reconnecting…"), true
		detail := tr("%d reconnects so far.", p.Reconnects)
		if p.LastError != "" {
			detail += tr(" Last error: %s", p.LastError)
		}
		v.Banner = &Banner{Tone: "warn", Title: tr("The tunnel is down"),
			Body:   tr("Apps may not answer for a moment. The app is fixing it on its own."),
			Detail: detail, Action: "reconnect", ActionLabel: tr("Reconnect now")}
		if next := nextRoute(cfg, active); next != nil {
			v.Banner.Action, v.Banner.ActionLabel = "next:"+next.Name, tr("Try another server")
		}
	default: // running
		v.Icon, v.Tone, v.Title, v.Running = "connected", "ok", tr("Proxy is connected"), true
		if st.Route != nil {
			v.Subtitle = tr("Route: %s", st.Route.Name)
		}
		if st.Pinned {
			v.Icon = "pinned"
		}
		if b, title := probeBanner(st, languages...); b != nil {
			v.Icon, v.Tone, v.Title, v.Banner = "alert", "bad", title, b
		}
	}

	if st.Route != nil {
		v.Checks = checkRows(st, now, languages...)
	}
	v.Routes = routeRows(cfg, mode, st.Pinned, active, checks, languages...)
	if !checkedAt.IsZero() {
		v.CheckAge = tr("checked %s ago", ago(now.Sub(checkedAt), languages...))
	}
	return v
}

// probeBanner turns a failed exit IP or API probe into a banner and a plain
// title for the view, or nil. Every route leaves from the same exit, so
// switching routes cannot fix a 403.
func probeBanner(st *proxy.Status, languages ...string) (*Banner, string) {
	tr := localizer(languages...)
	e, a := st.Exit, st.API
	if len(st.Services) > 0 {
		for _, name := range []string{"Anthropic", "ChatGPT", "OpenAI API"} {
			check := st.Services[name]
			if check != nil && !check.OK {
				detail := fmt.Sprintf("%s: HTTP %d", check.URL, check.Status)
				if check.Error != "" {
					detail = check.URL + ": " + check.Error
				}
				return &Banner{Tone: "bad", Title: tr("%s is not reachable", name), Body: tr("%s did not respond as expected through this connection.", name), Detail: detail, Action: "recheck", ActionLabel: tr("Check again")}, tr("%s check failed", name)
			}
		}
	}
	switch {
	case e != nil && e.Error == "" && !e.OK:
		return &Banner{Tone: "bad", Title: tr("Traffic leaves from %s", e.IP),
			Body:   tr("Claude may see the wrong country. Reconnecting usually fixes it."),
			Detail: tr("Expected %s (%s). Reconnect builds the chain again.", e.ExpectedIP, e.Server),
			Action: "reconnect", ActionLabel: tr("Reconnect")}, tr("Traffic goes the wrong way")
	case a != nil && a.Error == "" && !a.OK:
		return &Banner{Tone: "bad", Title: tr("Anthropic answers HTTP %d", a.Status),
			Body:   tr("Anthropic doesn't accept this server's address. Switching servers here won't help: all of them go out through it."),
			Detail: tr("The tunnel works, but api.anthropic.com refuses the exit IP."),
			Action: "recheck", ActionLabel: tr("Check again")}, tr("Claude blocks your server")
	case a != nil && a.Error != "":
		return &Banner{Tone: "bad", Title: tr("Anthropic is not reachable"),
			Body:   tr("The connection works, but Claude doesn't answer through it. Reconnecting usually helps."),
			Detail: tr("The request through the tunnel failed: %s", a.Error),
			Action: "reconnect", ActionLabel: tr("Reconnect")}, tr("Claude can't be reached")
	}
	return nil, ""
}

func checkRows(st *proxy.Status, now time.Time, languages ...string) []CheckRow {
	tr := localizer(languages...)
	rows := []CheckRow{{Label: tr("Exit IP"), Value: tr("checking…"), State: "pending"}, {Label: "Anthropic", Value: tr("checking…"), State: "pending"}}
	if e := st.Exit; e != nil {
		switch {
		case e.Error != "":
			rows[0] = CheckRow{tr("Exit IP"), tr("could not check"), "bad"}
		case e.OK:
			rows[0] = CheckRow{tr("Exit IP"), e.IP, "ok"} // the exit card next to it names the city
		default:
			rows[0] = CheckRow{tr("Exit IP"), tr("%s, expected %s", e.IP, e.ExpectedIP), "bad"}
		}
	}
	if len(st.Services) > 0 {
		rows = rows[:1]
		for _, name := range []string{"Anthropic", "ChatGPT", "OpenAI API"} {
			a := st.Services[name]
			if a == nil {
				continue
			}
			row := CheckRow{Label: name}
			switch {
			case a.Error != "":
				row.Value, row.State = tr("unreachable"), "bad"
			case a.OK:
				row.Value, row.State = tr("reachable · %d ms", a.LatencyMs), "ok"
			default:
				row.Value, row.State = fmt.Sprintf("HTTP %d", a.Status), "bad"
			}
			rows = append(rows, row)
		}
	} else if a := st.API; a != nil {
		switch {
		case a.Error != "":
			rows[1] = CheckRow{"Anthropic", tr("unreachable"), "bad"}
		case a.OK:
			rows[1] = CheckRow{"Anthropic", tr("reachable · %d ms", a.LatencyMs), "ok"}
		default:
			rows[1] = CheckRow{"Anthropic", tr("HTTP %d · blocked", a.Status), "bad"}
		}
	}
	if p := st.Process; p != nil && p.ConnectedAt != nil {
		rows = append(rows, CheckRow{tr("Uptime"), tr("%s · %d reconnects", ago(now.Sub(*p.ConnectedAt), languages...), p.Reconnects), "info"})
	}
	return rows
}

func routeRows(cfg *proxy.Config, mode string, pinned bool, active string, checks map[string]proxy.CheckResult, languages ...string) []RouteRow {
	tr := localizer(languages...)
	var order []string
	for _, r := range cfg.Routes {
		if r.AWG == "" || cfg.AWGProfiles[r.AWG] {
			order = append(order, r.Name)
		}
	}
	auto := RouteRow{Label: tr("Auto"), Path: strings.Join(order, tr(", then ")), Selected: mode == "auto" || mode == "starting" && !pinned}
	if pinned {
		auto.Path = tr("Back to auto: ") + auto.Path
	}
	rows := []RouteRow{auto}
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		label := "SSH / SOCKS5 · " + r.Name
		if r.AWG != "" {
			label = "AmneziaWG / UDP · " + r.AWG
		}
		row := RouteRow{Name: r.Name, Label: label, Path: strings.TrimSuffix(cfg.Diagram(r), " ──► internet"),
			Selected: pinned && r.Name == active, Active: r.Name == active}
		row.Path = strings.ReplaceAll(row.Path, " ──SSH──► ", " → ")
		if path, ok := strings.CutPrefix(row.Path, "Me "); ok {
			row.Path = tr("Me") + " " + path
		}
		if c, ok := checks[r.Name]; ok {
			if c.Skipped {
				row.Latency = tr("Check skipped")
			} else if c.OK {
				row.Latency = tr("%d ms", c.PingMs)
			} else {
				row.Latency, row.Failed = tr("failed"), true
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// nextRoute is the route after active in the order auto mode tries them,
// wrapping around; nil when there is no other route. Trying it pins it.
func nextRoute(cfg *proxy.Config, active string) *proxy.Route {
	if len(cfg.Routes) < 2 {
		return nil
	}
	i := slices.IndexFunc(cfg.Routes, func(r proxy.Route) bool { return r.Name == active })
	return &cfg.Routes[(i+1)%len(cfg.Routes)]
}

func chain(r *proxy.RouteInfo, languages ...string) []string {
	tr := localizer(languages...)
	c := []string{tr("Me")}
	for _, h := range r.Hops {
		c = append(c, h.City)
	}
	return append(c, tr("Internet"))
}

func ago(d time.Duration, languages ...string) string {
	tr := localizer(languages...)
	switch {
	case d < time.Minute:
		return tr("%d s", int(d.Seconds()))
	case d < time.Hour:
		return tr("%d min", int(d.Minutes()))
	default:
		return tr("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	}
}
