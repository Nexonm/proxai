package proxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const hk = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"

func routeNames(c *Config) string {
	var n []string
	for _, r := range c.Routes {
		n = append(n, r.Name)
	}
	return strings.Join(n, ",")
}

// A config made by the app: no routes in the file, auto routes appear.
func TestAutoRoutes(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"noProxy":[],
	"servers":{
	  "riga":{"host":"192.0.2.10","hostKey":"` + hk + `","exitServer":true,"city":"Riga","country":"LV","expectedIp":"192.0.2.10"},
	  "ams":{"host":"203.0.113.7","hostKey":"` + hk + `","exitServer":false,"city":"Amsterdam","country":"NL"},
	  "par":{"host":"198.51.100.4","port":2222,"hostKey":"` + hk + `","exitServer":false,"city":"Paris","country":"FR"}},
	"routes":[{"name":"ams-fr","aliases":[],"via":["ams","par"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := routeNames(cfg); got != "ams-fr,direct,ams,par" {
		t.Fatalf("routes %s", got)
	}
	if h := strings.Join(cfg.FindRoute("par").Hops, ","); h != "par,riga" {
		t.Errorf("hops %s", h)
	}
	if a := cfg.Servers["par"].Addr(); a != "198.51.100.4:2222" {
		t.Errorf("addr %s", a)
	}
	if u := cfg.Servers["par"].Login(); u != "proxai" {
		t.Errorf("login %s", u)
	}

	// Written back without the auto routes, read back the same.
	data, _ := json.Marshal(cfg)
	if strings.Contains(string(data), `"name":"direct"`) {
		t.Errorf("auto route written: %s", data)
	}
	again, err := ParseConfig(data)
	if err != nil || routeNames(again) != routeNames(cfg) {
		t.Fatalf("round trip: %v %s", err, routeNames(again))
	}

	// Order moves routes to the front, the rest keep their place.
	d := cfg.Draft()
	d.Order = []string{"par", "direct"}
	ordered, err := d.Revalidate()
	if err != nil || routeNames(ordered) != "par,direct,ams-fr,ams" {
		t.Fatalf("order: %v %s", err, routeNames(ordered))
	}
}

func TestSeveralExits(t *testing.T) {
	base := `{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"noProxy":[],%s
	"servers":{
	  "riga":{"exitServer":true,"city":"Riga","country":"LV","expectedIp":"192.0.2.10"},
	  "hel":{"exitServer":true,"city":"Helsinki","country":"FI","expectedIp":"192.0.2.12"},
	  "ams":{"exitServer":false,"city":"Amsterdam","country":"NL"}},
	"routes":[]}`
	if _, err := ParseConfig([]byte(strings.Replace(base, "%s", "", 1))); err == nil {
		t.Error("two exits without \"exit\": accepted")
	}
	if _, err := ParseConfig([]byte(strings.Replace(base, "%s", `"exit":"ams",`, 1))); err == nil {
		t.Error("relay as exit: accepted")
	}
	cfg, err := ParseConfig([]byte(strings.Replace(base, "%s", `"exit":"hel",`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	// The spare exit can be a relay in a custom route, but gets no auto route.
	if got := routeNames(cfg); got != "direct,ams" {
		t.Errorf("routes %s", got)
	}
	d := cfg.Draft()
	d.Routes = []Route{{Name: "via-riga", Aliases: []string{}, Via: []string{"riga"}}}
	if _, err := d.Revalidate(); err != nil {
		t.Errorf("spare exit as relay: %v", err)
	}
	d.Routes = []Route{{Name: "x", Aliases: []string{}, Via: []string{"hel"}}}
	suspended, err := d.Revalidate()
	if err != nil || suspended.FindRoute("x") != nil || len(suspended.InactiveRoutes()) != 1 {
		t.Fatalf("route through active exit should be saved but unavailable: %v", err)
	}
	d = suspended.Draft()
	d.ActiveExit = "riga"
	restored, err := d.Revalidate()
	if err != nil || restored.FindRoute("x") == nil || len(restored.InactiveRoutes()) != 0 {
		t.Fatalf("route should return after switching exit: %v", err)
	}
}

func TestEmptyConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"noProxy":[],"servers":{},"routes":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Routes) != 0 || cfg.ExitName() != "" {
		t.Errorf("routes %s exit %q", routeNames(cfg), cfg.ExitName())
	}
	if _, err := (&Tunnel{Cfg: cfg}).Connect(t.Context()); err != ErrNoRoutes {
		t.Errorf("connect: %v", err)
	}
}

func TestServerFieldsRejected(t *testing.T) {
	base := `{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"noProxy":[],"servers":{"x":%s},"routes":[]}`
	for name, srv := range map[string]string{
		"bad host key":      `{"host":"192.0.2.41","hostKey":"nope","exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.41"}`,
		"no host key":       `{"host":"192.0.2.41","exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.41"}`,
		"key without host":  `{"hostKey":"` + hk + `","exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.41"}`,
		"order not a value": `{"exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.41"},"routeOrder":"random"`,
	} {
		if _, err := ParseConfig([]byte(strings.Replace(base, "%s", srv, 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWriteConfigFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	link := filepath.Join(dir, "link.json")
	os.WriteFile(real, []byte("{}"), 0o664)
	os.Symlink(real, link)
	cfg, _ := ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"noProxy":[],"servers":{},"routes":[]}`))
	if err := WriteConfig(link, cfg); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink replaced by a file")
	}
	if _, err := LoadConfig(real); err != nil {
		t.Error(err)
	}
}

func TestValidServerName(t *testing.T) {
	for _, ok := range []string{"riga", "relay-a", "relay.2"} {
		if ValidServerName(ok) != nil {
			t.Errorf("%s rejected", ok)
		}
	}
	for _, bad := range []string{"", "Riga", "direct", "a b", "-x", "../x"} {
		if ValidServerName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestLoadConfigMissingIsEmpty(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "routes.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers) != 0 || len(cfg.Routes) != 0 || cfg.Listen.SOCKS != "127.0.0.1:1080" {
		t.Errorf("empty config: %+v", cfg)
	}
	if _, err := cfg.Revalidate(); err != nil {
		t.Errorf("the empty config must round-trip: %v", err)
	}
}
