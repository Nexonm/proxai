package proxy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAWGProfileLifecycle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLP_KEY", filepath.Join(dir, "ssh", "key"))
	cfg, err := ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"servers":{"exit":{"exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.1"}},"routes":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "routes.json")
	if err := WriteConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{CfgPath: path, Log: log.New(io.Discard, "", 0), cfg: cfg, mode: "down"}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	data := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.4.0.2/32\nDNS=10.4.0.1\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:20111\nAllowedIPs=0.0.0.0/0\n", key, key)
	if err := d.addAWG("home", []byte(data)); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(awgPath("home"))
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("permissions: %v %v", st, err)
	}
	disk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(disk), key) {
		t.Fatal("private key in routes.json")
	}
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.FindRoute("awg-home")
	if r == nil || r.AWG != "home" || cfg.AWGProfiles["home"] {
		t.Fatalf("bad route: %+v", r)
	}
	if err := d.addAWG("home", []byte(data)); err == nil {
		t.Fatal("duplicate accepted")
	}
	if err := d.removeAWG("home"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(awgPath("home")); !os.IsNotExist(err) {
		t.Fatalf("profile not removed: %v", err)
	}
}

func TestAWGFailureAutoAndManual(t *testing.T) {
	t.Setenv("CLP_KEY", filepath.Join(t.TempDir(), "ssh", "key"))
	cfg := &Config{AWGProfiles: map[string]bool{"missing": true}, Routes: []Route{{Name: "awg-missing", AWG: "missing"}, {Name: "ssh", Hops: []string{"ssh"}}}}
	calls := 0
	tunnel := &Tunnel{Cfg: cfg, dial: func(_ *Config, _ []string) (*chain, error) { calls++; return nil, errors.New("ssh unavailable") }}
	attempts, err := tunnel.Connect(context.Background())
	if err == nil || len(attempts) != 2 || calls != 1 {
		t.Fatalf("auto: attempts=%d calls=%d err=%v", len(attempts), calls, err)
	}
	calls = 0
	tunnel.Pinned = &cfg.Routes[0]
	attempts, err = tunnel.Connect(context.Background())
	if err == nil || len(attempts) != 1 || calls != 0 {
		t.Fatalf("manual: attempts=%d calls=%d err=%v", len(attempts), calls, err)
	}
}

func TestManagedAWGProfileAssociatedWithItsServer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLP_KEY", filepath.Join(dir, "ssh", "key"))
	cfg, err := ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"servers":{"exit":{"exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.1"},"relay":{"exitServer":false,"city":"R","country":"RR"}},"routes":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "routes.json")
	if err = WriteConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{CfgPath: path, Log: log.New(io.Discard, "", 0), cfg: cfg, mode: "down"}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	data := []byte(fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.4.0.2/32\nDNS=10.4.0.1\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:20111\nAllowedIPs=0.0.0.0/0\n", key, key))
	if err = d.addAWGForServer("relay", data, "relay", "198.51.100.8"); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	route := cfg.FindRoute("awg-relay")
	if route == nil {
		t.Fatal("managed relay AWG route missing")
	}
	name, exit := cfg.Exit(route)
	if name != "relay" || exit.ExpectedIP != "198.51.100.8" || cfg.AWGProfiles["relay"] {
		t.Fatalf("unexpected route server or auto mode: %s %+v", name, exit)
	}
	if err = d.addAWGForServer("relay", data, "relay", "198.51.100.8"); err != nil {
		t.Fatalf("repeat setup: %v", err)
	}
	if err = d.RemoveServer("relay"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(awgPath("relay")); !os.IsNotExist(err) {
		t.Fatalf("managed key not removed: %v", err)
	}
}
