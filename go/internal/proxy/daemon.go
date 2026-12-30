package proxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"proxai/internal/version"
)

// Daemon owns the tunnel and both listeners. The CLI and the GUI drive it
// through the API on SocketPath:
//
//	GET  /status[?probe=0]   Status; probe=0 skips the exit IP and API checks
//	GET  /events             server-sent events: Status (no probes) on every change
//	GET  /log[?since=N]      LogChunk from byte N, or the last 64 KB
//	POST /check[?route=R…]   []CheckResult, every route when none is given
//	POST /up[?route=R]       (re)start, auto or pinned to R
//	POST /restart            up again in the current mode (down → auto)
//	POST /down               close the tunnel and the ports, stay running
//	POST /quit               exit the daemon
//
// plus the server and config calls in servers.go.
// A POST answers 200 with an empty body or 500 with the error text.
type Daemon struct {
	health  healthBook
	stats   *statsRecorder
	CfgPath string
	Log     *log.Logger

	startedAt    time.Time
	storageError string // private storage error, set before the API starts
	user         string
	quit         context.CancelFunc

	op   sync.Mutex // serializes up/down; held for the whole connect
	edit sync.Mutex // serializes read-change-write of routes.json

	pingMu sync.Mutex
	pings  map[string]int64 // route → ping of the last successful check, for routeOrder latency

	mu                 sync.RWMutex
	configStorageError string // guarded by mu after API starts
	cfg                *Config
	tunnel             *Tunnel
	stop               func()
	mode               string
	startingCancel     context.CancelFunc
	stopGeneration     uint64 // guarded by mu
}

const watchdogEvery = 30 * time.Second

// Serve runs the API until ctx is done or /quit. Unless idle, it first brings
// the proxy up in the saved mode.
func (d *Daemon) Serve(ctx context.Context, idle bool) error {
	cfg, err := LoadConfig(d.CfgPath)
	if err != nil {
		return err
	}
	d.cfg, d.mode, d.startedAt = cfg, "down", time.Now()
	if u, err := user.Current(); err == nil {
		d.user = u.Username
	}
	if err := ensureRuntimeDir(); err != nil {
		return err
	}
	if d.CfgPath == SharedConfigPath() {
		if err := CheckConfigStorage(d.CfgPath); err != nil {
			d.configStorageError = err.Error()
		}
		for _, dir := range []string{filepath.Dir(KeyPath()), filepath.Join(filepath.Dir(KeyPath()), "awg")} {
			if err := checkPrivateStorage(dir); err != nil && d.storageError == "" {
				d.storageError = err.Error()
			}
		}
	}
	if _, err := EnsureAppKey(); err != nil {
		d.Log.Printf("app key %s: %v (servers added by the app will not connect)", KeyPath(), err)
		if d.CfgPath == SharedConfigPath() && d.storageError == "" {
			d.storageError = err.Error()
		}
	}
	if d.configStorageError != "" {
		d.Log.Printf("service config storage needs repair: %s", d.configStorageError)
	}
	if d.storageError != "" {
		d.Log.Printf("service private storage needs repair: %s", d.storageError)
	}
	if NewClient().Alive() {
		return errors.New("another claude-proxy daemon is already running on " + SocketPath())
	}
	os.Remove(SocketPath())
	ln, err := net.Listen("unix", SocketPath())
	if err != nil {
		return err
	}
	os.Chmod(SocketPath(), 0o666)
	ctx, d.quit = context.WithCancel(ctx)
	srv := &http.Server{Handler: d.handler(), ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, connKey{}, c)
	}}
	// The statistics store is private to the daemon's user; never exposed on
	// the shared local API. Test daemons and custom configs do not collect.
	if d.CfgPath == SharedConfigPath() && StatisticsEnabled() {
		d.stats = newStatsRecorder(statisticsDir())
		stopStats, statsDone := make(chan struct{}), make(chan struct{})
		go func() { defer close(statsDone); d.stats.run(stopStats, d.Log) }()
		defer func() { close(stopStats); <-statsDone }()
		d.stats.event(statRoute{}, "daemon", "start", 0, 0)
	}
	go srv.Serve(ln)
	d.Log.Printf("daemon pid %d as %s, API %s", os.Getpid(), d.user, SocketPath())

	if !idle {
		go d.startup(ctx)
	}
	<-ctx.Done()
	srv.Close()
	d.cancelStarting()
	d.op.Lock()
	d.downLocked()
	d.op.Unlock()
	os.Remove(SocketPath())
	d.stats.event(statRoute{}, "daemon", "stop", 0, 0)
	d.Log.Printf("daemon stopped")
	return nil
}

// startup brings the proxy up in the saved mode. A port can still be held at
// boot or right after the previous daemon, so it retries until the ports open
// or a client changes the mode.
func (d *Daemon) startup(ctx context.Context) {
	for delay := 5 * time.Second; ; delay = min(delay*2, time.Minute) {
		mode := ReadMode()
		if mode == "down" {
			return
		}
		err := d.Up(PinnedRoute(mode))
		if err != nil {
			d.Log.Printf("✗ %v", err)
		}
		d.mu.RLock()
		started := d.tunnel != nil
		d.mu.RUnlock()
		if started {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// Up (re)starts the proxy, pinned to routeName or auto when it is "". It
// rereads routes.json. A pinned route that fails is not kept: the daemon goes
// back to auto and returns the error. In auto mode a failed first connect
// keeps retrying in the background and is still reported.
func (d *Daemon) Up(routeName string) error { return d.upContext(context.Background(), routeName) }

func (d *Daemon) upContext(request context.Context, routeName string) error {
	d.mu.RLock()
	generation := d.stopGeneration
	d.mu.RUnlock()
	d.op.Lock()
	defer d.op.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	detach := context.AfterFunc(request, cancel)
	defer detach()
	handedOff := false
	handoff := func() error {
		if !handedOff {
			if request.Err() != nil || !detach() {
				cancel()
				return context.Canceled
			}
			handedOff = true
		}
		return ctx.Err()
	}
	d.mu.Lock()
	if generation != d.stopGeneration {
		d.mu.Unlock()
		cancel()
		return context.Canceled
	}
	d.startingCancel = cancel
	original := d.tunnel
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.startingCancel = nil
		running := d.tunnel != nil && d.tunnel != original
		d.mu.Unlock()
		if !running {
			cancel()
		}
	}()
	cfg, err := LoadConfig(d.CfgPath)
	if err != nil {
		return err
	}
	var route *Route
	if routeName != "" {
		if route = cfg.FindRoute(routeName); route == nil {
			return fmt.Errorf("unknown route %q", routeName)
		}
	}
	// A pinned SSH candidate cannot roam an AWG peer. Auto preflight
	// would be unsafe with any AWG candidate, so preserve only SSH-only
	// auto sets and explicit SSH switches.
	autoAWG := false
	for _, candidate := range autoRoutes(cfg) {
		if candidate.AWG != "" {
			autoAWG = true
			break
		}
	}
	preserve := original != nil && original.activeChain() != nil && ((route != nil && route.AWG == "") || (route == nil && !autoAWG))
	if !preserve {
		d.downLocked()
		d.mu.Lock()
		d.cfg, d.mode = cfg, "starting"
		d.mu.Unlock()
	}
	err = d.startLocked(ctx, cfg, route, preserve, handoff)
	if err != nil && ctx.Err() == nil && route != nil && route.AWG == "" && preserve && autoAWG && d.tunnel == original {
		// Auto could start a duplicate AWG peer. Retain the original and let
		// its recovery loop continue instead of attempting an unsafe fallback.
		err = fmt.Errorf("%s: %w (previous route kept)", route.Name, err)
	} else if err != nil && ctx.Err() == nil && route != nil && route.AWG == "" {
		d.Log.Printf("route %s failed, back to auto", route.Name)
		if err2 := d.startLocked(ctx, cfg, nil, preserve, handoff); err2 != nil {
			d.Log.Printf("✗ %v", err2)
		}
		if preserve && original.activeChain() != nil && d.tunnel == original {
			err = fmt.Errorf("%s: %w (previous route kept)", route.Name, err)
		} else {
			err = fmt.Errorf("%s: %w (back to auto)", route.Name, err)
		}
	}
	d.mu.Lock()
	if d.tunnel == nil {
		d.mode = "down" // the ports did not open
	}
	d.mu.Unlock()
	if err != nil && route != nil && route.AWG != "" && !preserve {
		_ = WriteMode("down")
	}
	return err
}

func (d *Daemon) startLocked(ctx context.Context, cfg *Config, route *Route, preserve bool, handoff func() error) error {
	t := &Tunnel{health: &d.health, stats: d.stats, Cfg: cfg, Pinned: route, Log: d.Log.Printf, LastPing: d.lastPing}
	tctx, cancel := context.WithCancel(ctx)
	adopted := false
	var socksLn, httpLn net.Listener
	defer func() {
		if !adopted {
			cancel()
			t.Close()
			if socksLn != nil {
				socksLn.Close()
			}
			if httpLn != nil {
				httpLn.Close()
			}
		}
	}()
	var connErr, err error
	if preserve {
		d.mu.RLock()
		old := d.cfg
		d.mu.RUnlock()
		// Reserve changed, distinct listeners before dialing or dropping the old
		// tunnel. Reusing an old endpoint necessarily requires a short rebind
		// window; a concurrent bind in that window cannot be prevented here.
		distinct := func(addr string) bool { return old != nil && addr != old.Listen.SOCKS && addr != old.Listen.HTTP }
		if distinct(cfg.Listen.SOCKS) {
			socksLn, err = listenTCP(cfg.Listen.SOCKS)
			if err != nil {
				return err
			}
		}
		if distinct(cfg.Listen.HTTP) {
			httpLn, err = listenTCP(cfg.Listen.HTTP)
			if err != nil {
				return err
			}
		}
		_, connErr = t.Connect(tctx)
		if connErr != nil {
			return connErr
		}
		if err := handoff(); err != nil {
			return err
		}
		d.downLocked()
	}
	if socksLn == nil {
		socksLn, err = listenTCP(cfg.Listen.SOCKS)
		if err != nil {
			return err
		}
	}
	if httpLn == nil {
		httpLn, err = listenTCP(cfg.Listen.HTTP)
		if err != nil {
			return err
		}
	}
	if !preserve {
		_, connErr = t.Connect(tctx)
	}
	if ctx.Err() != nil || connErr != nil && route != nil {
		cancel()
		t.Close()
		socksLn.Close()
		httpLn.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return connErr
	}
	if err := handoff(); err != nil {
		socksLn.Close()
		httpLn.Close()
		return err
	}
	t.activateStats()
	httpSrv := NewHTTPProxy(t.Dial)
	go ServeSOCKS(socksLn, t.Dial)
	go httpSrv.Serve(httpLn)
	go t.Run(tctx)
	go d.watchdog(tctx, t)
	d.Log.Printf("SOCKS5 %s · HTTP %s", cfg.Listen.SOCKS, cfg.Listen.HTTP)

	mode := "auto"
	if route != nil {
		mode = "manual " + route.Name
	}
	d.mu.Lock()
	d.cfg, d.tunnel, d.mode = cfg, t, mode
	adopted = true
	d.stop = func() { cancel(); socksLn.Close(); httpSrv.Close(); t.Close() }
	d.mu.Unlock()
	if err := WriteMode(mode); err != nil {
		d.Log.Printf("mode file: %v", err)
	}
	if connErr != nil {
		return fmt.Errorf("%w; retrying in the background", connErr)
	}
	return nil
}

func listenTCP(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil && PortUp(addr) {
		return nil, fmt.Errorf("%s is taken by another program (python claude-proxy? stop it: claude-proxy-python down)", addr)
	}
	return ln, err
}

func (d *Daemon) cancelStarting() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopGeneration++
	if d.startingCancel != nil {
		d.startingCancel()
	}
}

func (d *Daemon) Down() {
	d.cancelStarting()
	d.op.Lock()
	defer d.op.Unlock()
	d.downLocked()
	if err := WriteMode("down"); err != nil {
		d.Log.Printf("mode file: %v", err)
	}
	d.Log.Printf("down")
}

func (d *Daemon) downLocked() {
	d.mu.Lock()
	stop := d.stop
	d.tunnel, d.stop, d.mode = nil, nil, "down"
	d.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// watchdog forces a reconnect when nothing gets through a connected tunnel
// twice in a row, or when the wall clock jumped because the Mac slept.
func (d *Daemon) watchdog(ctx context.Context, t *Tunnel) {
	tick := time.NewTicker(watchdogEvery)
	defer tick.Stop()
	var lastChain *chain
	last, fails := time.Now().Round(0), 0 // Round(0): wall clock, the monotonic one stops in sleep
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now().Round(0)
		slept := now.Sub(last) > 3*watchdogEvery
		last = now
		ch := t.activeChain()
		if ch != lastChain {
			fails = 0
			lastChain = ch
		}
		if ch == nil {
			fails = 0 // Run is reconnecting already
			continue
		}
		if slept {
			d.Log.Printf("watchdog: clock jumped, the Mac slept; reconnecting")
			t.dropIf(ch, true)
			continue
		}
		route, _, _, _ := t.Snapshot()
		cfg := t.config()
		if route == nil || cfg.FindRoute(route.Name) != route {
			fails = 0
			continue
		}
		name, exit := cfg.Exit(route)
		begin := time.Now()
		drop, err := watchdogCheck(ctx, TransportVia(ch.DialContext), name, exit.ExpectedIP, &fails)
		if ctx.Err() != nil {
			return
		}
		if t.activeChain() == ch && !sleptSince(begin, time.Now()) {
			result := "ok"
			if err != nil {
				result = "failed"
			}
			d.stats.event(routeStat(route), "watchdog", result, time.Since(begin).Milliseconds(), 0)
		}
		if err != nil {
			d.Log.Printf("watchdog: %s", err)
		}
		if drop {
			d.Log.Printf("watchdog: repeated forwarding or exit IP failure, reconnecting without route penalty")
			t.dropIf(ch, true)
		}
	}
}

// Two consecutive, independently corroborated forwarding failures or valid
// wrong IP observations require recovery. An isolated IP service failure
// does not. This works for AWG too, whose Wait needs an explicit close.
func watchdogCheck(ctx context.Context, rt http.RoundTripper, name, expected string, fails *int) (bool, error) {
	_, err := verifyForwarding(ctx, rt, name, expected)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err == nil {
		*fails = 0
		return false, nil
	}
	*fails++
	if *fails < 2 {
		return false, err
	}
	*fails = 0
	return true, err
}

func (d *Daemon) Status(probe bool) *Status {
	d.mu.RLock()
	cfg, t, mode := d.cfg, d.tunnel, d.mode
	storageError := d.configStorageError
	if storageError == "" {
		storageError = d.storageError
	}
	d.mu.RUnlock()
	proc := &ProcessInfo{PID: os.Getpid(), User: d.user, Mode: strings.Fields(mode)[0], StartedAt: d.startedAt, StorageError: storageError, Version: version.Release()}
	var route *Route
	if t != nil {
		r, at, n, err := t.Snapshot()
		route, proc.Reconnects = r, n
		if r != nil {
			proc.ConnectedAt = &at
		}
		if err != nil {
			proc.LastError = err.Error()
		}
	}
	st := BuildStatus(cfg, proc, route, probe)
	if probe && route != nil && st.Exit != nil && st.Exit.OK && !sleptSince(st.CheckedAt, time.Now()) {
		d.mu.RLock()
		if d.cfg == cfg && d.tunnel == t {
			r, at, _, _ := t.Snapshot()
			if r == route && proc.ConnectedAt != nil && at.Equal(*proc.ConnectedAt) && t.matchesHealthKey(healthKey(cfg, r)) {
				for name, a := range st.Services {
					d.health.observe(healthKey(cfg, route), name, a, st.CheckedAt)
				}
			}
		}
		d.mu.RUnlock()
	}
	if cfg.RouteOrder == OrderSmart {
		rs := autoRoutes(cfg)
		d.health.rank(cfg, rs)
		for _, r := range rs {
			st.SmartOrder = append(st.SmartOrder, r.Name)
		}
	}
	return st
}
