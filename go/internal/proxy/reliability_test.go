package proxy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"proxai/internal/awg"
)

// A nested SSH direct-tcpip channel doesn't support deadlines. Closing its
// transport on timeout must still release an incomplete handshake.
type noDeadline struct{ net.Conn }

func (noDeadline) SetDeadline(time.Time) error { return errors.ErrUnsupported }
func TestHandshakeTimeoutWithoutDeadlines(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	c, err := sshHandshake(ctx, noDeadline{a}, "fake", &ssh.ClientConfig{User: "test", HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if c != nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("%v %v", c, err)
	}
}

// Exercise the actual daemon HTTP entry points, with temporary config/key and
// a loopback TCP listener that accepts a connection but never sends SSH banner.
func TestDaemonDownCancelsStartingHandshake(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLP_RUNTIME_DIR", filepath.Join(root, "runtime"))
	t.Setenv("CLP_KEY", filepath.Join(root, "key"))
	if _, err := EnsureAppKey(); err != nil {
		t.Fatal(err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, e := ln.Accept()
		if e == nil {
			accepted <- c
		}
	}()
	cfgJSON := fmt.Sprintf(`{"version":1,"listen":{"socks":"127.0.0.1:0","http":"127.0.0.1:0"},"servers":{"fake":{"host":"127.0.0.1","port":%d,"hostKey":%s,"exitServer":true,"city":"test","country":"XX","expectedIp":"192.0.2.1"}}}`, ln.Addr().(*net.TCPAddr).Port, mustJSON(HostKeyLine(signer.PublicKey())))
	cfgPath := filepath.Join(root, "routes.json")
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0600); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{CfgPath: cfgPath, Log: log.New(io.Discard, "", 0), mode: "down"}
	h := d.handler()
	up := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/up", nil))
		up <- w.Code
	}()
	select {
	case c := <-accepted:
		defer c.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("no local SSH attempt")
	}
	down := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/down", nil))
		down <- w.Code
	}()
	select {
	case code := <-down:
		if code != 200 {
			t.Fatal(code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("down blocked on handshake")
	}
	select {
	case code := <-up:
		if code != 500 {
			t.Fatal(code)
		}
	case <-time.After(time.Second):
		t.Fatal("up did not return")
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.tunnel != nil || d.mode != "down" {
		t.Fatal("cancelled route published")
	}
}
func mustJSON(s string) string { b, _ := json.Marshal(s); return string(b) }

type ipAnswer struct {
	status int
	body   string
}

func (a ipAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: a.status, Body: io.NopCloser(strings.NewReader(a.body)), Header: make(http.Header), Request: req}, nil
}
func TestExitCheckValidatesHTTPAndIP(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		ok, invalid bool
	}{
		{"valid", 200, "192.0.2.1\n", true, false}, {"wrong", 200, "192.0.2.2", false, false}, {"HTTP failure", 503, "192.0.2.1", false, true}, {"invalid", 200, "html", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ProbeExit(ipAnswer{tc.status, tc.body}, "fake", "192.0.2.1")
			if r.OK != tc.ok || (r.Error != "") != tc.invalid {
				t.Fatalf("%+v", r)
			}
		})
	}
}
func TestReadyCheckFallsBackAfterSSHHandshake(t *testing.T) {
	cfg := threeRoutes()
	var called []string
	tun := Tunnel{Cfg: cfg, dial: func(_ *Config, hops []string) (*chain, error) {
		called = append(called, hops[0])
		ch := &chain{awg: &awg.Tunnel{}}
		ch.closeOnce.Do(func() {})
		return ch, nil
	}, verify: func(_ context.Context, _ *Config, r *Route, _ DialFunc) error {
		if r.Name == "a" {
			return errors.New("wrong exit IP")
		}
		return nil
	}}
	attempts, err := tun.Connect(context.Background())
	if err != nil || len(attempts) != 2 || attempts[0].Err == nil || attempts[1].Err != nil || strings.Join(called, ",") != "a,b" {
		t.Fatalf("%+v, %v, %v", attempts, err, called)
	}
	if r, _, _, _ := tun.Snapshot(); r == nil || r.Name != "b" {
		t.Fatal("unverified route published")
	}
}

type forwardingAnswers struct {
	ipStatus, apiStatus int
	ip                  string
}

func (a forwardingAnswers) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() == ipURL {
		return ipAnswer{a.ipStatus, a.ip}.RoundTrip(req)
	}
	if a.apiStatus == 0 {
		return nil, errors.New("offline")
	}
	return ipAnswer{a.apiStatus, "response"}.RoundTrip(req)
}
func TestForwardingFallbackWithoutClaimingVerifiedIP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers forwardingAnswers
		wantErr bool
	}{
		{"isolated external failure", forwardingAnswers{503, 403, "unavailable"}, false},
		{"wrong IP despite working API", forwardingAnswers{200, 401, "192.0.2.2"}, true},
		{"no forwarding proof", forwardingAnswers{503, 0, "unavailable"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := verifyForwarding(context.Background(), tc.answers, "fake", "192.0.2.1")
			if res.OK || (err != nil) != tc.wantErr {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func TestCancelledSSHSwitchKeepsOriginalChain(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprint("mixed=", mixed), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CLP_RUNTIME_DIR", filepath.Join(root, "runtime"))
			t.Setenv("CLP_KEY", filepath.Join(root, "key"))
			if _, err := EnsureAppKey(); err != nil {
				t.Fatal(err)
			}
			_, priv, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			signer, err := ssh.NewSignerFromKey(priv)
			if err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			accepted := make(chan net.Conn, 1)
			go func() {
				c, e := ln.Accept()
				if e == nil {
					accepted <- c
				}
			}()
			cfgJSON := fmt.Sprintf(`{"version":1,"listen":{"socks":"127.0.0.1:0","http":"127.0.0.1:0"},"servers":{"fake":{"host":"127.0.0.1","port":%d,"hostKey":%s,"exitServer":true,"city":"test","country":"XX","expectedIp":"192.0.2.1"}}}`, ln.Addr().(*net.TCPAddr).Port, mustJSON(HostKeyLine(signer.PublicKey())))
			if mixed {
				cfgJSON = strings.TrimSuffix(cfgJSON, "}") + `,"awgProfiles":{"test":true}}`
			}
			cfgPath := filepath.Join(root, "routes.json")
			if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0600); err != nil {
				t.Fatal(err)
			}
			original := &Tunnel{Cfg: threeRoutes(), chain: &chain{}}
			stopped := false
			d := &Daemon{CfgPath: cfgPath, Log: log.New(io.Discard, "", 0), cfg: original.Cfg, tunnel: original, mode: "auto", stop: func() { stopped = true }}
			request, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan int, 1)
			go func() {
				w := httptest.NewRecorder()
				d.handler().ServeHTTP(w, httptest.NewRequest("POST", "/up?route=direct", nil).WithContext(request))
				done <- w.Code
			}()
			select {
			case c := <-accepted:
				defer c.Close()
			case <-time.After(2 * time.Second):
				t.Fatal("no local SSH attempt")
			}
			cancel()
			select {
			case code := <-done:
				if code != 500 {
					t.Fatal(code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("switch did not cancel")
			}
			if d.tunnel != original || stopped || d.mode != "auto" {
				t.Fatal("old healthy route was lost")
			}
		})
	}
}

func TestWatchdogIsolatedCheckerThenRepeatedForwardingFailure(t *testing.T) {
	fails := 0
	healthy := forwardingAnswers{503, 403, "unavailable"}
	dead := forwardingAnswers{503, 0, "unavailable"}
	check := func(rt http.RoundTripper) bool {
		drop, _ := watchdogCheck(context.Background(), rt, "fake", "192.0.2.1", &fails)
		return drop
	}
	if check(dead) || fails != 1 {
		t.Fatal("premature drop")
	}
	if check(healthy) || fails != 0 {
		t.Fatal("isolated IP service failure dropped healthy transport")
	}
	if check(dead) || !check(dead) || fails != 0 {
		t.Fatal("two independent failures did not trigger recovery")
	}
}

func TestAWGCheckLeaseDoesNotRoamActiveProfile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLP_KEY", filepath.Join(root, "key"))
	if err := os.MkdirAll(filepath.Join(root, "awg"), 0700); err != nil {
		t.Fatal(err)
	}
	private := make([]byte, 32)
	if _, err := rand.Read(private); err != nil {
		t.Fatal(err)
	}
	profile := []byte("[Interface]\nPrivateKey = " + base64.StdEncoding.EncodeToString(private) + "\n")
	aliasProfile := []byte("; duplicate import\n[interface]\nprivatekey = " + base64.StdEncoding.EncodeToString(private) + "\n")
	name := "test-exclusive-lease"
	identity, err := awgLeaseIdentity(profile)
	if err != nil {
		t.Fatal(err)
	}
	aliasIdentity, err := awgLeaseIdentity(aliasProfile)
	if err != nil || aliasIdentity != identity {
		t.Fatal("same WireGuard key not recognized")
	}
	for n, data := range map[string][]byte{name: profile, "alias": aliasProfile} {
		if err := os.WriteFile(awgPath(n), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	release, err := acquireAWG(context.Background(), identity, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	r := Route{Name: "a", AWG: "alias"}
	cfg := threeRoutes()
	cfg.Routes[0] = r
	res := checkAWG(cfg, &r)
	if !res.Skipped || res.OK {
		t.Fatalf("active aliased profile checked: %+v", res)
	}
	b := healthBook{}
	key := healthKey(cfg, &r)
	b.penalty(key, 1)
	before := b.entries[key].risk
	b.checkBatch(cfg, []CheckResult{res, {Route: "b", OK: true}}, time.Now())
	if b.entries[key].risk != before {
		t.Fatal("skip penalized route")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := acquireAWG(ctx, aliasIdentity, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy connect not cancellable: %v", err)
	}
	waiting := make(chan error, 1)
	go func() {
		free, e := acquireAWG(context.Background(), aliasIdentity, true)
		if e == nil {
			free()
		}
		waiting <- e
	}()
	release()
	select {
	case e := <-waiting:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("lease did not release")
	}
}

func TestChangedListenerConflictKeepsOriginalChain(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	old := threeRoutes()
	old.Listen.SOCKS = "127.0.0.1:12345"
	old.Listen.HTTP = "127.0.0.1:12346"
	next := *old
	next.Listen.SOCKS = "127.0.0.1:0"
	next.Listen.HTTP = occupied.Addr().String()
	original := &Tunnel{Cfg: old, chain: &chain{}}
	dropped := false
	d := &Daemon{Log: log.New(io.Discard, "", 0), cfg: old, tunnel: original, mode: "auto", stop: func() { dropped = true }}
	err = d.startLocked(context.Background(), &next, nil, true, func() error { t.Fatal("handoff reached despite occupied new port"); return nil })
	if err == nil || d.tunnel != original || dropped {
		t.Fatalf("old tunnel lost on prebind conflict: %v", err)
	}
}
