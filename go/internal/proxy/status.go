package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	ipURL        = "https://ifconfig.me/ip"
	apiURL       = "https://api.anthropic.com/"
	probeTimeout = 10 * time.Second
)

// Runtime files live in /tmp/proxai (ProgramData on Windows), shared by
// all users. The directory is 0777 without the sticky bit, so whichever user
// runs the daemon can replace a socket left by another user.
//
// ponytail: any local user can talk to the daemon; restrict the directory to
// a group if the Mac ever gets untrusted accounts.
func runtimeDir() string {
	if d := os.Getenv("CLP_RUNTIME_DIR"); d != "" {
		return d // a second daemon for tests, next to the real one
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("ProgramData"), "proxai")
	}
	return "/tmp/proxai"
}

func ensureRuntimeDir() error {
	dir := runtimeDir()
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	os.Chmod(dir, 0o777) // umask strips it on create; fails harmlessly if not ours
	return nil
}

// SocketPath is the daemon API. Unix sockets work on Windows 10+ too.
func SocketPath() string { return filepath.Join(runtimeDir(), "api.sock") }

// LogPath is the daemon log, written by launchd or by `up` via stderr.
func LogPath() string { return filepath.Join(runtimeDir(), "daemon.log") }

func modeFile() string { return filepath.Join(runtimeDir(), "mode") }

// Mode is what the daemon keeps up: "auto", "down" or "manual <route>".
// It survives a daemon restart; a reboot clears /tmp and brings back auto.
func ReadMode() string {
	data, _ := os.ReadFile(modeFile())
	if m := strings.TrimSpace(string(data)); m != "" {
		return m
	}
	return "auto"
}

func WriteMode(mode string) error {
	if err := ensureRuntimeDir(); err != nil {
		return err
	}
	if err := os.WriteFile(modeFile(), []byte(mode+"\n"), 0o666); err != nil {
		return err
	}
	return os.Chmod(modeFile(), 0o666) // the daemon may run as another user next time
}

// PinnedRoute is the route name of a "manual <route>" mode, or "".
func PinnedRoute(mode string) string {
	name, _ := strings.CutPrefix(mode, "manual ")
	if name == mode {
		return ""
	}
	return name
}

type ExitCheck struct {
	Server     string `json:"server"`
	ExpectedIP string `json:"expectedIp"`
	IP         string `json:"ip,omitempty"`
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
}

type APICheck struct {
	URL       string `json:"url"`
	Status    int    `json:"status,omitempty"`
	LatencyMs int64  `json:"latencyMs,omitempty"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

// ProbeExit fetches the public IP seen through rt and compares it to the exit server.
func ProbeExit(rt http.RoundTripper, server string, expected string) *ExitCheck {
	return probeExitContext(context.Background(), rt, server, expected)
}

func probeExitContext(ctx context.Context, rt http.RoundTripper, server, expected string) *ExitCheck {
	res := &ExitCheck{Server: server, ExpectedIP: expected}
	body, status, err := getContext(ctx, rt, ipURL)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if status != http.StatusOK {
		res.Error = fmt.Sprintf("exit IP check returned HTTP %d", status)
		return res
	}
	actual := net.ParseIP(strings.TrimSpace(body))
	if actual == nil {
		res.Error = "exit IP check returned an invalid IP"
		return res
	}
	res.IP = actual.String()
	wanted := net.ParseIP(expected)
	if wanted == nil {
		res.Error = "expected exit IP missing or invalid"
		return res
	}
	res.OK = actual.Equal(wanted)
	return res
}

// A single IP-check service may be unavailable even though forwarding works.
// A separate HTTPS response proves forwarding, but not the expected exit IP.
// A valid, different exit IP is definitive evidence and is never ignored.
func verifyForwarding(ctx context.Context, rt http.RoundTripper, name, expected string) (*ExitCheck, error) {
	res := probeExitContext(ctx, rt, name, expected)
	if res.OK {
		return res, nil
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if res.Error == "" {
		return res, fmt.Errorf("exit IP %s differs from expected %s", res.IP, expected)
	}
	_, status, err := getContext(ctx, rt, apiURL)
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if err == nil && status > 0 {
		return res, nil
	}
	return res, fmt.Errorf("exit IP unverified and forwarding not confirmed: %s", res.Error)
}

// ProbeAPI checks that api.anthropic.com answers through rt. Any HTTP answer
// except 403 (region block) or 5xx means the route works.
func ProbeAPI(rt http.RoundTripper) *APICheck { return ProbeEndpoint(rt, apiURL) }

// ProbeEndpoint tests network reachability, without sending credentials.
func ProbeEndpoint(rt http.RoundTripper, endpoint string) *APICheck {
	res := &APICheck{URL: endpoint}
	start := time.Now()
	_, code, err := get(rt, endpoint)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Status, res.LatencyMs = code, time.Since(start).Milliseconds()
	res.OK = code != http.StatusForbidden && code < 500
	return res
}

// ProbeServices checks independent service endpoints concurrently. A response
// without credentials proves reachability, not that an account can use it.
func ProbeServices(rt http.RoundTripper) map[string]*APICheck {
	targets := map[string]string{"Anthropic": "https://api.anthropic.com/v1/models", "ChatGPT": "https://chatgpt.com/backend-api/", "OpenAI API": "https://api.openai.com/v1/models"}
	result := make(map[string]*APICheck, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, endpoint := range targets {
		wg.Add(1)
		go func(name, endpoint string) {
			defer wg.Done()
			check := ProbeEndpoint(rt, endpoint)
			mu.Lock()
			result[name] = check
			mu.Unlock()
		}(name, endpoint)
	}
	wg.Wait()
	return result
}

func get(rt http.RoundTripper, u string) (string, int, error) {
	return getContext(context.Background(), rt, u)
}

func getContext(parent context.Context, rt http.RoundTripper, u string) (string, int, error) {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "curl/8 claude-proxy")
	resp, err := (&http.Client{Transport: rt}).Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return string(body), resp.StatusCode, err
}

// TransportVia returns a fresh transport that dials through dial.
func TransportVia(dial DialFunc) *http.Transport {
	return &http.Transport{DialContext: dial, DisableKeepAlives: true}
}

type PortInfo struct {
	Addr string `json:"addr"`
	Up   bool   `json:"up"`
}

// ProcessInfo describes the daemon. Mode is "auto", "manual", "down", or
// "starting" while up or restart connects.
type ProcessInfo struct {
	PID          int        `json:"pid"`
	User         string     `json:"user"`
	Mode         string     `json:"mode"`
	StartedAt    time.Time  `json:"startedAt"`
	ConnectedAt  *time.Time `json:"connectedAt,omitempty"`
	Reconnects   int        `json:"reconnects"`
	LastError    string     `json:"lastError,omitempty"`
	StorageError string     `json:"storageError,omitempty"`
	Version      string     `json:"version,omitempty"`
}

// Status is the output of `status`.
//
// State: running (tunnel and both ports up), partial (daemon keeps the proxy
// up but something is down, e.g. reconnecting), foreign (ports taken by
// another program, e.g. the python claude-proxy), stopped (no daemon, or the
// daemon is in mode down). OK is running plus a correct exit IP and a
// reachable API.
type Status struct {
	SmartOrder []string             `json:"smartOrder,omitempty"`
	State      string               `json:"state"`
	OK         bool                 `json:"ok"`
	Route      *RouteInfo           `json:"route"`
	Pinned     bool                 `json:"pinned"`
	Process    *ProcessInfo         `json:"process"`
	SOCKS      PortInfo             `json:"socks"`
	HTTP       PortInfo             `json:"http"`
	Exit       *ExitCheck           `json:"exit"`
	API        *APICheck            `json:"api"`
	Services   map[string]*APICheck `json:"services,omitempty"`
	CheckedAt  time.Time            `json:"checkedAt"`
}

// BuildStatus checks the ports and, with probe, the exit IP and API through
// the HTTP port. proc is nil when no daemon answers.
func BuildStatus(cfg *Config, proc *ProcessInfo, route *Route, probe bool) *Status {
	listen := cfg.Listen
	st := &Status{CheckedAt: time.Now(), Process: proc}
	if route != nil {
		info := cfg.Info(route)
		st.Route = &info
	}
	st.Pinned = proc != nil && proc.Mode == "manual"
	st.SOCKS = PortInfo{Addr: listen.SOCKS, Up: PortUp(listen.SOCKS)}
	st.HTTP = PortInfo{Addr: listen.HTTP, Up: PortUp(listen.HTTP)}

	idle := proc == nil || proc.Mode == "down"
	switch {
	case idle && (st.SOCKS.Up || st.HTTP.Up):
		st.State = "foreign"
	case idle:
		st.State = "stopped"
	case st.Route != nil && st.SOCKS.Up && st.HTTP.Up:
		st.State = "running"
	default:
		st.State = "partial"
	}

	if probe && st.HTTP.Up {
		rt := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: listen.HTTP}), DisableKeepAlives: true}
		r := route
		if r == nil && len(cfg.Routes) > 0 {
			r = &cfg.Routes[0] // foreign proxy or reconnecting: every route has the same exit
		}
		if r != nil {
			server, s := cfg.Exit(r)
			st.Exit = ProbeExit(rt, server, s.ExpectedIP)
		}
		st.Services = ProbeServices(rt)
		st.API = st.Services["Anthropic"]
	}
	st.OK = st.State == "running" && st.Exit != nil && st.Exit.OK
	return st
}

func PortUp(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
