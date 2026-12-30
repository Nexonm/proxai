package proxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"proxai/internal/awg"
)

func TestSmartPolicy(t *testing.T) {
	c := threeRoutes()
	now := time.Unix(1000, 0)
	b := healthBook{clock: func() time.Time { return now }}
	key := func(i int) string { return healthKey(c, &c.Routes[i]) }
	order := func(want ...string) {
		t.Helper()
		rs := autoRoutes(c)
		b.rank(c, rs)
		var got []string
		for _, r := range rs {
			got = append(got, r.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("order = %v; want %v", got, want)
		}
	}
	order("a", "b", "c")
	b.ready(key(1), 100*time.Millisecond)
	b.ready(key(1), 500*time.Millisecond)
	if b.entries[key(1)].setup != 200 {
		t.Fatal("EWMA")
	}
	order("b", "a", "c")
	b.observe(key(1), "service", &APICheck{Error: "timeout"}, now)
	order("b", "a", "c") // uncorroborated
	b.observe(key(0), "service", &APICheck{Status: 401}, now)
	order("a", "c", "b")
	for _, code := range []int{403, 502, 429, 404} {
		b.observe(key(1), "service", &APICheck{Status: code}, now)
		order("b", "a", "c")
	}
	b.penalty(key(1), 1.5)
	order("a", "c", "b")
	for _, delay := range []time.Duration{60, 120, 120} {
		b.ready(key(1), time.Millisecond)
		b.penalty(key(1), 1)
		if b.entries[key(1)].until.Sub(now) != delay*time.Second {
			t.Fatal("cooldown escalation")
		}
	}
	now = now.Add(16 * time.Minute)
	order("a", "c", "b")
	now = now.Add(time.Hour)
	order("a", "b", "c")
	b.penalty(key(1), 1)
	if b.entries[key(1)].until.Sub(now) != 30*time.Second {
		t.Fatal("cooldown reset")
	}
}

func TestSmartCheckScopeAndIdentity(t *testing.T) {
	c := threeRoutes()
	b := healthBook{}
	at := time.Now()
	k := healthKey(c, &c.Routes[0])
	fail := CheckResult{Route: "a"}
	pass := CheckResult{Route: "b", OK: true, API: &APICheck{Status: 404}}
	b.checkBatch(c, []CheckResult{fail}, at)
	if b.entries[k].risk != 0 {
		t.Fatal("global failure penalized")
	}
	b.checkBatch(c, []CheckResult{fail, pass}, at.Add(time.Second))
	b.checkBatch(c, []CheckResult{fail, pass}, at)
	if b.entries[k].risk != .25 || b.entries[k].streak != 0 {
		t.Fatal("stale probe or cooldown")
	}
	c.Servers = map[string]Server{"a": {Host: "changed"}}
	if k == healthKey(c, &c.Routes[0]) {
		t.Fatal("endpoint did not change identity")
	}
	a := Route{Name: "same", AWG: "one"}
	x := healthKey(c, &a)
	a.AWG = "two"
	if x == healthKey(c, &a) {
		t.Fatal("AWG profiles share identity")
	}
}

func TestSmartConnectRecovery(t *testing.T) {
	cfg := threeRoutes()
	cfg.RouteOrder = OrderSmart
	b := healthBook{}
	tun := Tunnel{Cfg: cfg, health: &b, networkUp: func() bool { return true }}
	var calls []string
	tun.dial = func(_ *Config, hops []string) (*chain, error) {
		calls = append(calls, hops[0])
		if hops[0] == "a" {
			return nil, errors.New("refused")
		}
		ch := &chain{awg: &awg.Tunnel{}}
		ch.closeOnce.Do(func() {}) // inert successful transport
		return ch, nil
	}
	if _, err := tun.Connect(context.Background()); err != nil || !slices.Equal(calls, []string{"a", "b"}) {
		t.Fatalf("%v %v", calls, err)
	}
	ch := tun.activeChain()
	k := healthKey(cfg, &cfg.Routes[1])
	b.penalty(k, 1)
	clone := *cfg
	tun.TrySetConfig(&clone)
	if tun.activeChain() != ch {
		t.Fatal("metrics or config interrupted live chain")
	}
	tun.finishDrop(context.Background(), ch)
	tun.finishDrop(context.Background(), ch)
	if tun.pendingDrop != k || b.entries[k].streak != 1 {
		t.Fatal("unconfirmed drop charged immediately")
	}
	calls = nil
	if _, err := tun.Connect(context.Background()); err != nil || b.entries[k].streak != 2 {
		t.Fatal("drop missing or counted twice")
	}
	rs := tun.routes()
	if !slices.Equal(calls, []string{"c"}) || len(rs) != 3 {
		t.Fatal("fallback skipped or cooldown not respected")
	}
	for _, scenario := range []string{"neutral", "offline", "cancel", "intentional"} {
		live := &chain{}
		tun.chain = live
		tun.connectedAt = time.Now()
		tun.chainKey = k
		ctx, cancel := context.WithCancel(context.Background())
		switch scenario {
		case "neutral":
			tun.dropIf(live, true)
		case "offline":
			tun.networkUp = func() bool { return false }
		case "cancel":
			cancel()
		case "intentional":
			tun.Close()
		}
		tun.finishDrop(ctx, live)
		cancel()
		tun.networkUp = func() bool { return true }
		if b.entries[k].streak != 2 {
			t.Fatalf("%s penalized", scenario)
		}
	}
}

func TestSmartCommonFailureAndCancel(t *testing.T) {
	for _, scenario := range []string{"offline", "cancel", "no-local-route", "shared-upstream-outage"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := threeRoutes()
			cfg.RouteOrder = OrderSmart
			b := healthBook{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tun := Tunnel{Cfg: cfg, health: &b, networkUp: func() bool { return scenario != "no-local-route" }, dial: func(_ *Config, h []string) (*chain, error) {
				if h[0] == "b" {
					if scenario == "offline" {
						return nil, unreachable(h)
					}
					if scenario == "cancel" {
						cancel()
					}
				}
				return nil, errors.New("dial failed")
			}}
			_, _ = tun.Connect(ctx)
			if len(b.entries) != 0 {
				t.Fatalf("common failure charged: %v", b.entries)
			}
		})
	}
}
func TestSmartConcurrentRanking(t *testing.T) {
	cfg := threeRoutes()
	b := healthBook{}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rs := autoRoutes(cfg)
				k := healthKey(cfg, rs[0])
				b.ready(k, time.Second)
				b.penalty(k, .25)
				b.rank(cfg, rs)
			}
		}()
	}
	wg.Wait()
}

func TestSmartExitAwareAPI(t *testing.T) {
	cfg := threeRoutes()
	cfg.Servers = map[string]Server{"a": {ExpectedIP: "192.0.2.1"}, "b": {ExpectedIP: "192.0.2.2"}}
	now := time.Now()
	for _, tc := range []struct {
		status int
		stale  bool
		want   string
	}{{403, false, "b"}, {403, true, "a"}, {503, false, "a"}, {429, false, "a"}} {
		b := healthBook{clock: func() time.Time { return now }}
		rs := autoRoutes(cfg)[:2]
		at := now
		if tc.stale {
			at = at.Add(-16 * time.Minute)
		}
		b.observe(healthKey(cfg, rs[0]), "OpenAI API", &APICheck{Status: tc.status}, now)
		b.observe(healthKey(cfg, rs[1]), "OpenAI API", &APICheck{Status: 401}, at)
		b.rank(cfg, rs)
		if rs[0].Name != tc.want {
			t.Fatal(tc, rs[0].Name)
		}
	}
}
func TestSmartAWGProfileReplacement(t *testing.T) {
	cfg := threeRoutes()
	r := Route{Name: "same", AWG: "local-test"}
	dir := t.TempDir()
	t.Setenv("CLP_KEY", filepath.Join(dir, "unused"))
	p := awgPath(r.AWG)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("synthetic-profile"), 0600); err != nil {
		t.Fatal(err)
	}
	k := healthKey(cfg, &r)
	if err := os.WriteFile(p, []byte("new-synthetic-profile"), 0600); err != nil {
		t.Fatal(err)
	}
	if healthKey(cfg, &r) == k {
		t.Fatal("replaced profile kept its history")
	}
}
func TestSmartProbeScope(t *testing.T) {
	for _, mode := range []string{OrderManual, OrderLatency, OrderSmart} {
		r := CheckResult{}
		r.probeAPIs(&Config{RouteOrder: mode}, serviceTransport{})
		wantURL := apiURL
		if mode == OrderSmart {
			wantURL = "https://api.anthropic.com/v1/models"
		}
		if r.API == nil || r.API.URL != wantURL || r.API.Status != 401 {
			t.Fatal(r)
		}
		if mode == OrderSmart {
			if len(r.Services) != 3 || r.Services["ChatGPT"].Status != 403 {
				t.Fatalf("%v", r.Services)
			}
		} else if len(r.Services) != 0 {
			t.Fatal("extra probes in legacy mode")
		}
	}
}
func TestSmartPreferAndAWGOptIn(t *testing.T) {
	cfg := threeRoutes()
	cfg.RouteOrder = OrderSmart
	cfg.Routes = append(cfg.Routes, Route{Name: "disabled", AWG: "disabled"})
	b := healthBook{}
	tun := Tunnel{health: &b, Cfg: cfg, prefer: "a"}
	b.penalty(healthKey(cfg, &cfg.Routes[0]), 1)
	rs := tun.routes()
	if rs[0].Name != "b" || len(rs) != 3 {
		t.Fatal(rs)
	}
	tun.Pinned = &cfg.Routes[3]
	rs = tun.routes()
	if len(rs) != 1 || rs[0].Name != "disabled" {
		t.Fatal(rs)
	}
}

func TestSmartStaleDialRetriedWithoutEvidence(t *testing.T) {
	cfg := threeRoutes()
	cfg.RouteOrder = OrderSmart
	b := healthBook{}
	tun := Tunnel{health: &b, Cfg: cfg}
	replacement := *cfg
	replacement.Routes = []Route{{Name: "replacement", Hops: []string{"new-exit"}}}
	n := 0
	tun.dial = func(_ *Config, h []string) (*chain, error) {
		n++
		if n == 1 {
			tun.TrySetConfig(&replacement)
			return nil, errors.New("obsolete")
		}
		if h[0] != "new-exit" {
			t.Fatal("did not refresh routes")
		}
		return nil, errors.New("expected local failure")
	}
	attempts, _ := tun.Connect(context.Background())
	if len(attempts) != 1 || attempts[0].Route != "replacement" || n != 2 || len(b.entries) != 0 {
		t.Fatal(attempts, n, b.entries)
	}
}

func TestSmartConfigCannotRelabelNewlyConnectedChain(t *testing.T) {
	cfg := threeRoutes()
	replacement := *cfg
	replacement.Servers = map[string]Server{"a": {Host: "changed.example"}}
	tun := Tunnel{Cfg: cfg, health: &healthBook{}}
	tun.dial = func(_ *Config, _ []string) (*chain, error) {
		ch := &chain{awg: &awg.Tunnel{}}
		ch.closeOnce.Do(func() {})
		return ch, nil
	}
	if r, _, _, _ := tun.Snapshot(); r != nil {
		t.Fatal("expected disconnected initial snapshot")
	}
	if _, err := tun.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tun.TrySetConfig(&replacement) || tun.config() != cfg || tun.route != &cfg.Routes[0] {
		t.Fatal("newly connected old endpoint relabelled")
	}
	same := *cfg
	same.RouteOrder = OrderSmart
	original := tun.activeChain()
	if !tun.TrySetConfig(&same) || tun.activeChain() != original {
		t.Fatal("opt-in interrupted live transport")
	}
}

func TestSmartLegacyRootDoesNotReplaceModelsProbe(t *testing.T) {
	cfg := threeRoutes()
	b := healthBook{}
	at := time.Now()
	key := healthKey(cfg, &cfg.Routes[0])
	b.observe(key, "Anthropic", &APICheck{URL: "https://api.anthropic.com/v1/models", Status: 403}, at)
	b.checkBatch(cfg, []CheckResult{{Route: "a", OK: true, API: &APICheck{URL: apiURL, Status: 200}}}, at.Add(time.Second))
	if got := b.entries[key].api["Anthropic"]; got.state != -2 || !got.at.Equal(at) {
		t.Fatal("mixed endpoints:", got)
	}
}
