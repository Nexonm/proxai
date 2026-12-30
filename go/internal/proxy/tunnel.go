package proxy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"time"
)

type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Attempt is one try of one route.
type Attempt struct {
	Route string
	Took  time.Duration
	Err   error
}

// Tunnel keeps one SSH chain up and dials through it. With Pinned set it uses
// only that route, otherwise it tries cfg.Routes in order, or fastest first
// by Ping when the config says routeOrder latency.
type Tunnel struct {
	health      *healthBook
	stats       *statsRecorder
	statsActive bool // under mu; only an adopted tunnel records activations
	neutralDrop *chain
	chainKey    string
	pendingDrop string
	Cfg         *Config
	Pinned      *Route
	Log         func(format string, args ...any)
	LastPing    func(route string) (ms int64, ok bool) // last measured ping, for routeOrder latency

	dial      func(cfg *Config, hops []string) (*chain, error)       // nil: dialChain; tests swap it
	verify    func(context.Context, *Config, *Route, DialFunc) error // tests replace readiness check
	networkUp func() bool                                            // nil: hasDefaultRoute; tests swap it

	mu          sync.RWMutex
	lastGood    string // route that connected last
	prefer      string // route to try first on the next Connect, then cleared
	chain       *chain
	route       *Route
	connectedAt time.Time
	reconnects  int
	lastErr     error
}

var (
	ErrTunnelDown = errors.New("ssh tunnel is down")
	ErrNoRoutes   = errors.New("no routes yet: add an exit server")
	ErrNoNetwork  = errors.New("no network")
)

// netUnreachable is the Mac having no route at all (Wi-Fi off, asleep): every
// route fails the same way, so trying the rest is pointless.
func netUnreachable(err error) bool {
	return errors.Is(err, syscall.ENETUNREACH)
}

// hasDefaultRoute asks the kernel for a route to an outside address. A UDP
// "connect" sends nothing, it only picks the route, so it is free to call often.
func hasDefaultRoute() bool {
	for _, a := range [][2]string{{"udp4", "192.0.2.1:9"}, {"udp6", "[2001:db8::1]:9"}} {
		if c, err := net.Dial(a[0], a[1]); err == nil {
			c.Close()
			return true
		}
	}
	return false
}

func (t *Tunnel) config() *Config {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.Cfg
}

func (t *Tunnel) routes() []*Route {
	rs, _, _ := t.candidates()
	return rs
}
func (t *Tunnel) candidates() ([]*Route, *Config, string) {
	t.mu.Lock()
	cfg, pinned, prefer := t.Cfg, t.Pinned, t.prefer
	pending := t.pendingDrop
	t.pendingDrop = ""
	t.prefer = ""
	t.mu.Unlock()
	if pinned != nil {
		return []*Route{pinned}, cfg, pending
	}
	rs := autoRoutes(cfg)
	if cfg.RouteOrder == OrderSmart && t.health != nil {
		t.health.rankRecovery(cfg, rs, pending)
	}
	if cfg.RouteOrder == OrderLatency && t.LastPing != nil {
		rank := func(r *Route) int64 {
			if ms, ok := t.LastPing(r.Name); ok {
				return ms
			}
			return 1 << 40 // not measured or failed: after the measured ones, in file order
		}
		slices.SortStableFunc(rs, func(a, b *Route) int { return cmp.Compare(rank(a), rank(b)) })
	}
	if i := slices.IndexFunc(rs, func(r *Route) bool { return r.Name == prefer }); i > 0 && cfg.RouteOrder != OrderSmart {
		r := rs[i]
		rs = slices.Insert(slices.Delete(rs, i, i+1), 0, r)
	}
	return rs, cfg, pending
}

// TrySetConfig installs cfg only when it describes the actual live chain.
// Connect publishes its chain under the same lock, so a concurrent edit
// either wins the dial race or validates the chain that has just won.
func (t *Tunnel) TrySetConfig(cfg *Config) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	var active, pinned *Route
	if t.chain != nil {
		if t.route == nil {
			return false
		}
		active = cfg.FindRoute(t.route.Name)
		if active == nil || healthKey(cfg, active) != t.chainKey {
			return false
		}
	}
	if t.Pinned != nil {
		pinned = cfg.FindRoute(t.Pinned.Name)
		if pinned == nil {
			return false
		}
	}
	t.Cfg, t.route, t.Pinned = cfg, active, pinned
	return true
}

// Connect tries the routes until one comes up. Once ctx is done it stops
// before the next route and drops a chain that came up meanwhile, silently:
// the dial in flight is not interrupted, so a cancel can take up to one dial timeout.
func (t *Tunnel) Connect(ctx context.Context) ([]Attempt, error) {
	for {
		attempts, err := t.connectOnce(ctx)
		if err != errRouteChanged {
			return attempts, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}

var errRouteChanged = errors.New("route changed while connecting")

func (t *Tunnel) connectOnce(ctx context.Context) ([]Attempt, error) {
	var attempts []Attempt
	routes, cfg, pending := t.candidates()
	if cfg.RouteOrder == OrderSmart && t.Log != nil && len(routes) > 1 {
		names := make([]string, 0, len(routes))
		for _, r := range routes {
			names = append(names, r.Name)
		}
		t.logf("smart: connection attempt order %q", names)
	}
	batchStart := time.Now()
	var failed []string
	flush := func() {
		if t.health != nil && !sleptSince(batchStart, time.Now()) {
			for _, k := range failed {
				t.health.penalty(k, 1)
			}
		}
	}
	if len(routes) == 0 {
		t.mu.Lock()
		t.lastErr = ErrNoRoutes
		t.mu.Unlock()
		return nil, ErrNoRoutes
	}
	for _, r := range routes {
		if ctx.Err() != nil {
			return attempts, ctx.Err()
		}
		start := time.Now()
		routeKey := healthKey(cfg, r)
		dial := t.dial
		var ch *chain
		var err error
		if r.AWG != "" {
			ch, err = dialAWGContext(ctx, cfg, r)
		} else if dial != nil {
			ch, err = dial(cfg, r.Hops)
			if err == nil && t.verify != nil {
				err = t.verify(ctx, cfg, r, ch.DialContext)
				if err != nil {
					ch.Close()
					ch = nil
				}
			}
		} else {
			ch, err = dialChainContext(ctx, cfg, r.Hops)
			if err == nil {
				name, exit := cfg.Exit(r)
				var proof *ExitCheck
				proof, err = verifyForwarding(ctx, TransportVia(ch.DialContext), name, exit.ExpectedIP)
				if err == nil && !proof.OK {
					t.logf("route %s: forwarding confirmed, exit IP unverified: %s", r.Name, proof.Error)
				}
				if err != nil {
					ch.Close()
					ch = nil
				}
			}
		}
		if ctx.Err() != nil {
			if ch != nil {
				ch.Close()
			}
			return attempts, ctx.Err()
		}
		// Do not publish a tunnel dialled against an obsolete snapshot. SetConfig
		// and installing a new live chain share this lock.
		t.mu.Lock()
		if t.Cfg != cfg || healthKey(cfg, r) != routeKey {
			t.mu.Unlock()
			if ch != nil {
				ch.Close()
			}
			return nil, errRouteChanged
		}
		if err == nil {
			t.neutralDrop = nil
			t.chainKey = routeKey
			t.chain, t.route, t.connectedAt, t.lastErr, t.lastGood = ch, r, time.Now(), nil, r.Name
			if t.statsActive {
				t.stats.event(routeStat(r), "activate", "ok", 0, 0)
			}
		}
		t.mu.Unlock()
		attempts = append(attempts, Attempt{Route: r.Name, Took: time.Since(start), Err: err})
		result := "ok"
		if err != nil {
			result = "failed"
		}
		if errors.Is(err, errAWGInUse) {
			result = "skipped"
		}
		t.stats.event(routeStat(r), "attempt", result, attempts[len(attempts)-1].Took.Milliseconds(), 0)
		if err != nil {
			t.logf("route %s failed: %v", r.Name, err)
			if netUnreachable(err) {
				t.mu.Lock()
				t.lastErr = err
				t.mu.Unlock()
				return attempts, fmt.Errorf("%w: %w", ErrNoNetwork, err)
			}
			if !errors.Is(err, context.Canceled) && !errors.Is(err, errAWGInUse) {
				failed = append(failed, routeKey)
			}

			continue
		}
		flush()
		if t.health != nil && !sleptSince(start, time.Now()) {
			t.health.ready(routeKey, attempts[len(attempts)-1].Took)
			if pending != "" && !sleptSince(batchStart, time.Now()) {
				t.health.penalty(pending, 1.5)
			}
		}
		if ch.awg == nil {
			go keepalive(ch.client(), ch.exit.aliveInterval, ch.exit.aliveCount)
		}
		t.logf("connected: %s (%s)", r.Name, cfg.Diagram(r))
		return attempts, nil
	}
	// No usable alternative confirmed local connectivity. Avoid blaming individual routes.
	last := attempts[len(attempts)-1]
	t.mu.Lock()
	t.lastErr = last.Err
	t.mu.Unlock()
	if len(attempts) == 1 {
		return attempts, last.Err
	}
	return attempts, fmt.Errorf("all routes failed, last %s: %w", last.Route, last.Err)
}

// Run keeps the chain up until ctx is done: it waits for a drop and
// reconnects with backoff. It also connects when the first Connect failed.
func (t *Tunnel) Run(ctx context.Context) {
	for {
		t.mu.RLock()
		ch := t.chain
		t.mu.RUnlock()
		if ch != nil {
			dropped := make(chan struct{})
			go func() { ch.Wait(); close(dropped) }()
			select {
			case <-ctx.Done():
				t.Close()
				return
			case <-dropped:
			}
			t.finishDrop(ctx, ch)
			t.logf("tunnel dropped, reconnecting")
		}
		for delay := 2 * time.Second; ; delay = min(delay*2, 30*time.Second) {
			_, err := t.Connect(ctx)
			if err == nil {
				if ch != nil {
					t.mu.Lock()
					t.reconnects++
					t.mu.Unlock()
				}
				break
			}
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, ErrNoNetwork) && t.waitNetwork(ctx) {
				delay = time.Second // network just came back: retry now, backoff starts over
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}
}

const networkPoll = 2 * time.Second

// waitNetwork blocks until the Mac has a route out again, logging once at
// each end, and makes the last working route go first on the next Connect.
// It returns false when there was nothing to wait for (the network is up
// but the dial still said unreachable) or ctx is done: the caller then backs
// off as usual instead of spinning.
func (t *Tunnel) waitNetwork(ctx context.Context) bool {
	up := t.networkUp
	if up == nil {
		up = hasDefaultRoute
	}
	if up() {
		return false
	}
	t.logf("no network, waiting for it to come back")
	for !up() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(networkPoll):
		}
	}
	t.mu.Lock()
	t.prefer = t.lastGood
	t.mu.Unlock()
	t.logf("network is back, reconnecting")
	return true
}

// Drop closes the current chain; Run notices and reconnects.
func (t *Tunnel) activeChain() *chain { t.mu.RLock(); defer t.mu.RUnlock(); return t.chain }
func (t *Tunnel) online() bool {
	if t.networkUp != nil {
		return t.networkUp()
	}
	return hasDefaultRoute()
}
func (t *Tunnel) Drop() { t.dropIf(t.activeChain(), false) }
func (t *Tunnel) dropIf(ch *chain, neutral bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ch != nil && ch == t.chain {
		if neutral {
			t.neutralDrop = ch
		}
		ch.Close()
	}
}
func (t *Tunnel) finishDrop(ctx context.Context, ch *chain) {
	t.mu.Lock()
	if t.chain != ch || ch == nil {
		t.mu.Unlock()
		return
	}
	key := t.chainKey
	now := time.Now()
	slept := sleptSince(t.connectedAt, now)
	count := t.neutralDrop != ch && !slept
	ch.Close()
	if t.statsActive {
		result := "dropped"
		if !count {
			result = "neutral"
		}
		t.stats.event(routeStat(t.route), "drop", result, now.Sub(t.connectedAt).Milliseconds(), 0)
	}
	t.chain, t.route, t.neutralDrop = nil, nil, nil
	t.mu.Unlock()
	if count && t.health != nil && ctx.Err() == nil && t.online() {
		t.mu.Lock()
		t.pendingDrop = key
		t.mu.Unlock()
	}
}

func (t *Tunnel) activateStats() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.statsActive = true
	if t.route != nil {
		t.stats.event(routeStat(t.route), "activate", "ok", 0, 0)
	}
}

func (t *Tunnel) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	t.mu.RLock()
	ch, r := t.chain, routeStat(t.route)
	t.mu.RUnlock()
	if ch == nil {
		return nil, ErrTunnelDown
	}
	conn, err := ch.DialContext(ctx, network, addr)
	if err == nil {
		if c := t.stats.counter(r); c != nil {
			return &measuredConn{Conn: conn, stats: c}, nil
		}
	}
	return conn, err
}

func (t *Tunnel) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.chain != nil {
		if t.statsActive {
			t.stats.event(routeStat(t.route), "disconnect", "closed", time.Since(t.connectedAt).Milliseconds(), 0)
		}
		t.chain.Close()
		t.chain, t.route = nil, nil
	}
}

const pingTries = 3

// Ping measures the live tunnel: the round trip to the exit server.
func (t *Tunnel) Ping() (*Route, time.Duration, error) {
	t.mu.RLock()
	ch, r := t.chain, t.route
	t.mu.RUnlock()
	if ch == nil {
		return nil, 0, ErrTunnelDown
	}
	rtt, err := ch.ping(pingTries)
	return r, rtt, err
}

// Snapshot is the tunnel's state for status.
func (t *Tunnel) Snapshot() (route *Route, connectedAt time.Time, reconnects int, lastErr error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.route, t.connectedAt, t.reconnects, t.lastErr
}

func (t *Tunnel) logf(format string, args ...any) {
	if t.Log != nil {
		t.Log(format, args...)
	}
}

// CheckResult is one route opened on its own, without ports, for `check`.
type CheckResult struct {
	Skipped   bool                 `json:"skipped,omitempty"`
	Services  map[string]*APICheck `json:"services,omitempty"`
	Route     string               `json:"route"`
	OK        bool                 `json:"ok"`
	ConnectMs int64                `json:"connectMs,omitempty"` // building the SSH chain from scratch
	PingMs    int64                `json:"pingMs,omitempty"`    // round trip to the exit server once connected
	Error     string               `json:"error,omitempty"`
	Exit      *ExitCheck           `json:"exit,omitempty"`
	API       *APICheck            `json:"api,omitempty"`
}

// CheckRoutes checks the routes in parallel; results keep the order of routes.
func CheckRoutes(cfg *Config, routes []*Route) []CheckResult {
	results := make([]CheckResult, len(routes))
	var wg sync.WaitGroup
	for i, r := range routes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = checkRoute(cfg, r)
		}()
	}
	wg.Wait()
	return results
}

func checkRoute(cfg *Config, r *Route) CheckResult {
	res := CheckResult{Route: r.Name}
	if r.AWG != "" {
		return checkAWG(cfg, r)
	}
	hosts, err := resolveHops(cfg, r.Hops)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	start := time.Now()
	ch, err := dialHosts(hosts)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer ch.Close()
	res.ConnectMs = time.Since(start).Milliseconds()
	if rtt, err := ch.ping(pingTries); err == nil {
		res.PingMs = max(1, rtt.Milliseconds())
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return ch.client().DialContext(ctx, network, addr)
	}
	name, exit := cfg.Exit(r)
	res.Exit = ProbeExit(TransportVia(dial), name, exit.ExpectedIP)
	res.probeAPIs(cfg, TransportVia(dial))
	res.OK = res.Exit.OK
	return res
}

// Compare the same endpoints as active status. Legacy modes still use the
// original Anthropic root probe, including its latency for AWG.
func (res *CheckResult) probeAPIs(cfg *Config, rt http.RoundTripper) {
	if cfg.RouteOrder != OrderSmart {
		res.API = ProbeAPI(rt)
		return
	}
	res.Services = ProbeServices(rt)
	res.API = res.Services["Anthropic"]
}

func (t *Tunnel) matchesHealthKey(key string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.chain != nil && t.chainKey == key
}
