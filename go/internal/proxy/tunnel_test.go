package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func unreachable(hops []string) error {
	op := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	return fmt.Errorf("%s (192.0.2.41:22): %w", hops[0], op)
}

func threeRoutes() *Config {
	return &Config{Routes: []Route{{Name: "a", Hops: []string{"a"}}, {Name: "b", Hops: []string{"b"}}, {Name: "c", Hops: []string{"c"}}}}
}

// With no network the first route's ENETUNREACH stops Connect: the other
// routes would fail the same way.
func TestConnectStopsOnNoNetwork(t *testing.T) {
	var dials int
	tun := &Tunnel{Cfg: threeRoutes(), dial: func(_ *Config, hops []string) (*chain, error) {
		dials++
		return nil, unreachable(hops)
	}}
	attempts, err := tun.Connect(context.Background())
	if !errors.Is(err, ErrNoNetwork) || !errors.Is(err, syscall.ENETUNREACH) {
		t.Fatalf("err = %v, want ErrNoNetwork wrapping ENETUNREACH", err)
	}
	if dials != 1 || len(attempts) != 1 {
		t.Fatalf("dials = %d, attempts = %d, want 1 and 1", dials, len(attempts))
	}
}

// Other errors still go through every route.
func TestConnectTriesAllOnOtherErrors(t *testing.T) {
	var dials int
	tun := &Tunnel{Cfg: threeRoutes(), dial: func(*Config, []string) (*chain, error) {
		dials++
		return nil, errors.New("connection refused")
	}}
	if _, err := tun.Connect(context.Background()); err == nil || errors.Is(err, ErrNoNetwork) {
		t.Fatalf("err = %v", err)
	}
	if dials != 3 {
		t.Fatalf("dials = %d, want 3", dials)
	}
}

// After the network comes back the last working route goes first, once.
func TestWaitNetworkPrefersLastGood(t *testing.T) {
	var polls atomic.Int32
	tun := &Tunnel{Cfg: threeRoutes(), lastGood: "c", networkUp: func() bool { return polls.Add(1) > 2 }}
	ctx, cancel := context.WithTimeout(context.Background(), 3*networkPoll)
	defer cancel()
	if !tun.waitNetwork(ctx) {
		t.Fatal("waitNetwork = false, want true")
	}
	if got := tun.routes(); got[0].Name != "c" || got[1].Name != "a" || got[2].Name != "b" {
		t.Fatalf("order after network back = %s %s %s, want c a b", got[0].Name, got[1].Name, got[2].Name)
	}
	if got := tun.routes(); got[0].Name != "a" {
		t.Fatalf("prefer not cleared: first = %s", got[0].Name)
	}
}

// Network already up: nothing to wait for, the caller backs off instead of spinning.
func TestWaitNetworkUpReturnsFalse(t *testing.T) {
	tun := &Tunnel{networkUp: func() bool { return true }}
	start := time.Now()
	if tun.waitNetwork(context.Background()) || time.Since(start) > time.Second {
		t.Fatal("want an immediate false")
	}
}

// A pinned route ignores prefer.
func TestPinnedIgnoresPrefer(t *testing.T) {
	cfg := threeRoutes()
	tun := &Tunnel{Cfg: cfg, Pinned: &cfg.Routes[0], prefer: "c"}
	if got := tun.routes(); len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("got %v", got)
	}
}

func TestAWGAutoIsOptInAndPinned(t *testing.T) {
	cfg := &Config{Routes: []Route{{Name: "ssh"}, {Name: "awg-home", AWG: "home"}}, AWGProfiles: map[string]bool{"home": false}}
	tun := &Tunnel{Cfg: cfg}
	if got := tun.routes(); len(got) != 1 || got[0].Name != "ssh" {
		t.Fatalf("disabled auto profile in routes: %v", got)
	}
	tun.Pinned = &cfg.Routes[1]
	if got := tun.routes(); len(got) != 1 || got[0].Name != "awg-home" {
		t.Fatalf("pinned AWG: %v", got)
	}
	tun.Pinned = nil
	cfg.AWGProfiles["home"] = true
	if got := tun.routes(); len(got) != 2 {
		t.Fatalf("enabled AWG: %v", got)
	}
}
