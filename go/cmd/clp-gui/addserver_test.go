package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"proxai/internal/proxy"
)

func TestServerSaveSSHBeforeOptionalAWG(t *testing.T) {
	for _, tc := range []struct {
		name               string
		sshFails, awgFails bool
	}{{name: "both succeed"}, {name: "UDP unavailable", awgFails: true}, {name: "SSH failed", sshFails: true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "proxai-save-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			t.Setenv("CLP_RUNTIME_DIR", dir)
			t.Setenv("CLP_CONFIG", filepath.Join(dir, "routes.json"))
			cfg := proxy.EmptyConfig()
			if err := proxy.WriteConfig(proxy.ConfigPath(), cfg); err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("unix", proxy.SocketPath())
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/status":
					_, _ = w.Write([]byte(`{}`))
				case "/servers/lab":
					if tc.sshFails {
						http.Error(w, "SSH check failed", http.StatusBadRequest)
						return
					}
					var srv proxy.Server
					if err := json.NewDecoder(r.Body).Decode(&srv); err != nil {
						t.Error(err)
						http.Error(w, "bad request", 400)
						return
					}
					draft := cfg.Draft()
					draft.Servers = map[string]proxy.Server{"lab": srv}
					draft.ActiveExit = "lab"
					next, err := draft.Revalidate()
					if err == nil {
						err = proxy.WriteConfig(proxy.ConfigPath(), next)
					}
					if err != nil {
						t.Error(err)
						http.Error(w, "save failed", 500)
						return
					}
					_, _ = w.Write([]byte(`{"ok":true}`))
				default:
					http.NotFound(w, r)
				}
			})}
			defer server.Close()
			go server.Serve(ln)
			attempts, closes := 0, 0
			// Use an ordinary host key generated independently of the test user's keys.
			hostKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
			g := &GUI{client: proxy.NewClient(), cfg: cfg, pendingAWG: &pendingAWGSetup{
				addr: "192.0.2.1:22", hostKey: hostKey,
				close: func() error { closes++; return nil },
				run: func(_ *proxy.Client, profileName, server, expectedIdentity string) error {
					attempts++
					saved, err := proxy.LoadConfig(proxy.ConfigPath())
					if err != nil {
						t.Fatal(err)
					}
					if _, ok := saved.Servers["lab"]; !ok {
						t.Fatal("AWG attempted before SSH was saved")
					}
					if expectedIdentity != proxy.ManagedAWGTargetIdentity(saved.Servers["lab"]) {
						t.Fatal("missing saved identity")
					}
					if profileName != "lab" || server != "lab" {
						t.Fatalf("wrong association: %s %s", profileName, server)
					}
					if tc.awgFails {
						return errors.New("UDP timeout")
					}
					return nil
				},
			}}
			result := g.ServerSave(SaveRequest{Name: "lab", Host: "192.0.2.1", Port: 22, HostKey: hostKey, Role: "exit", City: "Lab", Country: "XX", ExpectedIP: "192.0.2.1"})
			if tc.sshFails {
				if result.Error == "" || attempts != 0 {
					t.Fatalf("failed SSH must stop AWG: %+v, attempts=%d", result, attempts)
				}
				g.ServerCancel()
			} else {
				if result.Error != "" || attempts != 1 || result.AWGReady == tc.awgFails {
					t.Fatalf("wrong result: %+v, attempts=%d", result, attempts)
				}
				if tc.awgFails && !strings.Contains(result.AWGWarning, "UDP timeout") {
					t.Fatalf("missing warning: %+v", result)
				}
				saved, err := proxy.LoadConfig(proxy.ConfigPath())
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := saved.Servers["lab"]; !ok {
					t.Fatal("SSH was lost after AWG")
				}
				if saved.FindRoute("direct") == nil {
					t.Fatal("SSH route missing")
				}
				g.ServerCancel() // cancellation after successful save must not close again or delete SSH
			}
			if closes != 1 || g.pendingAWG != nil {
				t.Fatalf("pending session not released: %d", closes)
			}
		})
	}
}

func TestSetupRejectsInvalidAWGPortBeforeConnecting(t *testing.T) {
	for _, port := range []int{-1, 443, 65536} {
		result := (&GUI{}).ServerSetup(SetupRequest{AWGPort: port})
		if result.Err == nil || !strings.Contains(result.Err.Text, "UDP port") {
			t.Fatalf("port %d: %+v", port, result)
		}
	}
}

func TestCancelDoesNotWaitForProvisioningLock(t *testing.T) {
	g := &GUI{}
	ctx := g.setup.Start()
	g.awgLifecycle.Lock()
	done := make(chan struct{})
	go func() { g.ServerCancel(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		g.awgLifecycle.Unlock()
		t.Fatal("UI cancellation blocked on setup")
	}
	if ctx.Err() == nil {
		t.Fatal("setup not cancelled")
	}
	g.awgLifecycle.Unlock()
}
