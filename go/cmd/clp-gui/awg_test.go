package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"proxai/internal/proxy"
)

func TestGUIAWGImportAndRoutes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLP_CONFIG", filepath.Join(dir, "routes.json"))
	t.Setenv("CLP_KEY", filepath.Join(dir, "ssh", "key"))
	runtimeDir, err := os.MkdirTemp("/tmp", "clp-gui-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runtimeDir)
	t.Setenv("CLP_RUNTIME_DIR", runtimeDir)
	cfg, err := proxy.ParseConfig([]byte(`{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"servers":{"exit":{"exitServer":true,"city":"Test","country":"XX","expectedIp":"192.0.2.1"}},"routes":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = proxy.WriteConfig(proxy.ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	d := &proxy.Daemon{CfgPath: proxy.ConfigPath(), Log: log.New(io.Discard, "", 0)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Serve(ctx, true) }()
	defer func() { cancel(); <-done }()
	client := proxy.NewClient()
	deadline := time.Now().Add(5 * time.Second)
	for !client.Alive() {
		if time.Now().After(deadline) {
			t.Fatal("daemon did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	g := &GUI{client: client, cfg: cfg}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	conf := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.4.0.2/32\nDNS=10.4.0.1\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:20111\nAllowedIPs=0.0.0.0/0\n", key, key)
	if err = g.AddAWG("home", conf); err != nil {
		t.Fatal(err)
	}
	v := g.Routes()
	found := false
	for _, r := range v.Routes {
		if r.Name == "awg-home" && r.Kind == "awg" && r.AWG == "home" && !r.AWGAuto {
			found = true
		}
	}
	if !found {
		t.Fatalf("AWG missing from GUI routes: %+v", v.Routes)
	}
	if err = g.DeleteAWG("home"); err != nil {
		t.Fatal(err)
	}
	for _, r := range g.Routes().Routes {
		if r.Name == "awg-home" {
			t.Fatal("deleted route still visible")
		}
	}
}

func TestGUISelectsAWGRoute(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "clp-gui-select-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("CLP_RUNTIME_DIR", dir)
	ln, err := net.Listen("unix", proxy.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	selected := make(chan string, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{}`)
			return
		}
		if r.URL.Path == "/up" {
			selected <- r.URL.Query().Get("route")
			return
		}
		http.NotFound(w, r)
	})}
	defer srv.Close()
	go srv.Serve(ln)
	g := &GUI{client: proxy.NewClient()}
	if err := g.Up("awg-home"); err != nil {
		t.Fatal(err)
	}
	if got := <-selected; got != "awg-home" {
		t.Fatalf("selected %q", got)
	}
}
