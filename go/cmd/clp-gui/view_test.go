package main

import (
	"strings"
	"testing"
	"time"

	"proxai/internal/proxy"
)

func TestRouteRowsUseNamesAndFullPaths(t *testing.T) {
	cfg := &proxy.Config{
		Servers: map[string]proxy.Server{"msk": {City: "Moscow"}, "par": {City: "Paris"}, "riga": {City: "Riga"}},
		Routes: []proxy.Route{
			{Name: "msk", Via: []string{"msk"}, Hops: []string{"msk", "riga"}},
			{Name: "via msk to paris", Via: []string{"msk", "par"}, Hops: []string{"msk", "par", "riga"}},
			{Name: "direct", Hops: []string{"riga"}},
		},
	}
	rows := routeRows(cfg, "auto", false, "msk", nil)
	if rows[1].Name != "msk" || rows[2].Name != "via msk to paris" || rows[1].Label != "SSH / SOCKS5 · msk" || rows[2].Path != "Me → Moscow → Paris → Riga" || rows[3].Path != "Me → Riga" {
		t.Fatalf("route names or paths lost: %+v", rows)
	}
	if !rows[0].Selected || !rows[1].Active || rows[1].Selected {
		t.Fatalf("auto selection or active route lost: %+v", rows)
	}
}

func TestBuildView(t *testing.T) {
	cfg, err := proxy.LoadConfig("../../testdata/routes.example.json")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	nl := cfg.Info(cfg.FindRoute("alpha"))
	okExit := &proxy.ExitCheck{Server: "exit-a", ExpectedIP: "192.0.2.10", IP: "192.0.2.10", OK: true}
	okAPI := &proxy.APICheck{Status: 404, LatencyMs: 400, OK: true}
	proc := func(mode string) *proxy.ProcessInfo { return &proxy.ProcessInfo{Mode: mode, ConnectedAt: &now} }

	cases := []struct {
		name                string
		st                  proxy.Status
		icon, title, action string
	}{
		{"running", proxy.Status{State: "running", Route: &nl, Process: proc("auto"), Exit: okExit, API: okAPI}, "connected", "Proxy is connected", ""},
		{"pinned", proxy.Status{State: "running", Route: &nl, Pinned: true, Process: proc("manual"), Exit: okExit, API: okAPI}, "pinned", "Proxy is connected", ""},
		{"no probe yet", proxy.Status{State: "running", Route: &nl, Process: proc("auto")}, "connected", "Proxy is connected", ""},
		{"403", proxy.Status{State: "running", Route: &nl, Process: proc("auto"), Exit: okExit, API: &proxy.APICheck{Status: 403}}, "alert", "Claude blocks your server", "recheck"},
		{"wrong ip", proxy.Status{State: "running", Route: &nl, Process: proc("auto"), Exit: &proxy.ExitCheck{IP: "192.0.2.41", ExpectedIP: "192.0.2.10"}, API: okAPI}, "alert", "Traffic goes the wrong way", "reconnect"},
		{"starting", proxy.Status{State: "partial", Process: proc("starting")}, "reconnecting", "Connecting…", ""},
		{"reconnecting", proxy.Status{State: "partial", Process: proc("auto")}, "reconnecting", "Reconnecting…", "next:" + cfg.Routes[0].Name},
		{"stopped", proxy.Status{State: "stopped", Process: proc("down")}, "off", "Proxy is off", "start"},
		{"no daemon", proxy.Status{State: "stopped"}, "off", "Proxy is off", "start"},
		{"foreign", proxy.Status{State: "foreign"}, "alert", "Another program uses the proxy ports", ""},
	}
	for _, c := range cases {
		v := buildView(cfg, &c.st, nil, time.Time{}, now, "")
		action := ""
		if v.Banner != nil {
			action = v.Banner.Action
			// The popover shows the body to everyone: no addresses or raw errors there.
			if strings.ContainsAny(v.Banner.Body, "0123456789") || strings.Contains(v.Banner.Body, "error") {
				t.Errorf("%s: technical banner body %q, it belongs in Detail", c.name, v.Banner.Body)
			}
		}
		if v.Icon != c.icon || v.Title != c.title || action != c.action {
			t.Errorf("%s: got icon %q title %q action %q, want %q %q %q", c.name, v.Icon, v.Title, action, c.icon, c.title, c.action)
		}
		if wantPin := c.st.Pinned; (v.Pinned != "") != wantPin {
			t.Errorf("%s: pinned %q, want pinned=%v", c.name, v.Pinned, wantPin)
		}
	}
	if v := buildView(cfg, &cases[0].st, nil, time.Time{}, now, ""); v.Subtitle != "Route: "+nl.Name {
		t.Errorf("subtitle: %q", v.Subtitle)
	}
	if v := buildView(cfg, &proxy.Status{State: "partial", Route: &nl, Process: &proxy.ProcessInfo{Mode: "auto", LastError: "ssh: i/o timeout"}}, nil, time.Time{}, now, ""); !strings.Contains(v.Banner.Detail, "ssh: i/o timeout") {
		t.Errorf("reconnecting: last error should be in Detail, got %+v", v.Banner)
	}

	v := buildView(cfg, &cases[1].st, map[string]proxy.CheckResult{"alpha": {OK: true, ConnectMs: 1400, PingMs: 118}, "gamma": {}}, now.Add(-2*time.Minute), now, "")
	if r := v.Routes; r[0].Selected || !r[1].Selected || !r[1].Active || r[1].Latency != "118 ms" || r[4].Latency != "failed" {
		t.Errorf("routes: %+v", r)
	}
	if n := nextRoute(cfg, cfg.Routes[len(cfg.Routes)-1].Name); n.Name != cfg.Routes[0].Name {
		t.Errorf("next after the last route: %s, want the first", n.Name)
	}
	empty := proxy.EmptyConfig()
	if s := setupStep(empty, &proxy.Status{}, false); s != "service" {
		t.Errorf("no service: %q", s)
	}
	if s := setupStep(empty, &proxy.Status{Process: proc("down")}, false); s != "server" {
		t.Errorf("daemon without servers: %q", s)
	}
	if s := setupStep(cfg, &proxy.Status{}, true); s != "" {
		t.Errorf("set up: %q", s)
	}
	if v := buildView(empty, &proxy.Status{State: "stopped"}, nil, time.Time{}, now, "server"); v.Banner != nil || v.Routes != nil || v.Title != "Add your server" {
		t.Errorf("no servers view: %+v", v)
	}

	if v.CheckAge != "checked 2 min ago" {
		t.Errorf("check age: %q", v.CheckAge)
	}
}

func TestRenameServer(t *testing.T) {
	cfg, err := proxy.LoadConfig("../../testdata/routes.example.json")
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Draft()
	d.Order = []string{"relay-b", "alpha"}
	if err := renameServer(d, "relay-a", "new-relay"); err != nil {
		t.Fatal(err)
	}
	if err := renameServer(d, "exit-a", "new-exit"); err != nil {
		t.Fatal(err)
	}
	next, err := d.Revalidate()
	if err != nil {
		t.Fatal(err)
	}
	if next.ExitName() != "new-exit" {
		t.Errorf("exit: %q", next.ExitName())
	}
	nl := next.FindRoute("alpha")
	if nl == nil || nl.Via[0] != "new-relay" || nl.Hops[1] != "new-exit" {
		t.Errorf("route nl after rename: %+v", nl)
	}
	if _, ok := next.Servers["relay-a"]; ok {
		t.Error("old name is still there")
	}
	if err := renameServer(d, "nope", "x"); err == nil {
		t.Error("renaming a missing server should fail")
	}
}

func TestMakeRelayKeepsRoutesAndRequiresReplacement(t *testing.T) {
	cfg, err := proxy.ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"servers":{"riga":{"exitServer":true,"city":"Riga","expectedIp":"192.0.2.1"},"paris":{"exitServer":false,"city":"Paris"},"ams":{"exitServer":true,"city":"Amsterdam","expectedIp":"192.0.2.2"}},"exit":"riga","routes":[{"name":"france","via":["paris"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Draft()
	if err := makeRelay(d, "riga", ""); err == nil {
		t.Fatal("active exit must require a replacement")
	}
	if err := makeRelay(d, "riga", "ams"); err != nil {
		t.Fatal(err)
	}
	next, err := d.Revalidate()
	if err != nil {
		t.Fatal(err)
	}
	if next.ExitName() != "ams" || next.Servers["riga"].IsExit() || strings.Join(next.FindRoute("france").Hops, ",") != "paris,ams" {
		t.Fatalf("exit or route changed incorrectly: %+v", next)
	}
	if next.FindRoute("riga") == nil {
		t.Fatal("new relay should get an automatic route")
	}
}

func TestRenamePreservesManagedAWG(t *testing.T) {
	cfg, err := proxy.ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"servers":{"old":{"exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.1"}},"awgProfiles":{"old":true},"awgServers":{"old":"old"},"awgExitIps":{"old":"192.0.2.1"},"routes":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	draft := cfg.Draft()
	if err = renameServer(draft, "old", "new"); err != nil {
		t.Fatal(err)
	}
	next, err := draft.Revalidate()
	if err != nil {
		t.Fatal(err)
	}
	r := next.FindRoute("awg-old")
	if r == nil || next.AWGServers["old"] != "new" || r.Hops[0] != "new" {
		t.Fatalf("managed AWG lost after rename: %+v", r)
	}
}

func TestRoutePickerLabelsSSHAndAWG(t *testing.T) {
	cfg := &proxy.Config{Servers: map[string]proxy.Server{"exit": {City: "Riga"}}, Routes: []proxy.Route{{Name: "direct", Hops: []string{"exit"}}, {Name: "awg-riga", AWG: "riga", Hops: []string{"exit"}}}, AWGProfiles: map[string]bool{"riga": true}}
	rows := routeRows(cfg, "manual", true, "awg-riga", nil)
	if len(rows) != 3 || rows[0].Label != "Auto" || rows[1].Label != "SSH / SOCKS5 · direct" || rows[2].Label != "AmneziaWG / UDP · riga" || !rows[2].Selected {
		t.Fatalf("unexpected transport choices: %+v", rows)
	}
}

func TestSkippedAWGIsNeutralInPicker(t *testing.T) {
	cfg := &proxy.Config{Servers: map[string]proxy.Server{"exit": {City: "Riga"}}, Routes: []proxy.Route{{Name: "awg-riga", AWG: "riga", Hops: []string{"exit"}}}}
	rows := routeRows(cfg, "auto", false, "", map[string]proxy.CheckResult{"awg-riga": {Skipped: true, Error: "busy"}})
	if rows[1].Failed || rows[1].Latency != "Check skipped" {
		t.Fatalf("skip treated as failure: %+v", rows[1])
	}
}
