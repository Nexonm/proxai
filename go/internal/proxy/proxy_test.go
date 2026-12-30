package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/net/proxy"
)

func TestRouteFixture(t *testing.T) {
	cfg, err := LoadConfig("../../testdata/routes.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range cfg.Routes {
		order = append(order, r.Name)
	}
	if len(order) < 4 || strings.Join(order[:4], ",") != "alpha,beta,direct,gamma" {
		t.Fatalf("route order %v", order)
	}
	for alias, want := range map[string]string{"to-alpha": "alpha", "TO-BETA": "beta", "to-direct": "direct", "to-gamma": "gamma"} {
		if r := cfg.FindRoute(alias); r == nil || r.Name != want {
			t.Errorf("FindRoute(%q) = %v, want %s", alias, r, want)
		}
	}
	first := cfg.FindRoute("alpha")
	if d := cfg.Diagram(first); d != "Me ──SSH──► Alpha ──SSH──► Exit ──► internet" {
		t.Errorf("diagram %q", d)
	}
	if _, exit := cfg.Exit(first); exit.ExpectedIP != "192.0.2.10" {
		t.Errorf("exit ip %q", exit.ExpectedIP)
	}
}

func TestConfigRejects(t *testing.T) {
	base := `{"version":1,"listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},
	"servers":{"x":{"exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.41"},"j":{"exitServer":false,"city":"J","country":"JJ"}},
	"routes":[%s]}`
	cases := map[string]string{
		"unknown server":  `{"name":"a","aliases":[],"via":["nope"]}`,
		"no via":          `{"name":"a","aliases":[]}`,
		"old hops field":  `{"name":"a","aliases":[],"via":[],"hops":["x"]}`,
		"duplicate alias": `{"name":"a","aliases":["b"],"via":[]},{"name":"b","aliases":[],"via":[]}`,
	}
	for name, routes := range cases {
		if _, err := ParseConfig([]byte(strings.Replace(base, "%s", routes, 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	noFlag := strings.Replace(base, `"exitServer":false,`, "", 1)
	if _, err := ParseConfig([]byte(strings.Replace(noFlag, "%s", `{"name":"a","aliases":[],"via":["j"]}`, 1))); err == nil {
		t.Error("server without exitServer: accepted")
	}
	twoExits := strings.Replace(base, `"exitServer":false,`, `"exitServer":true,"expectedIp":"192.0.2.42",`, 1)
	if _, err := ParseConfig([]byte(strings.Replace(twoExits, "%s", `{"name":"a","aliases":[],"via":[]}`, 1))); err == nil {
		t.Error("two exit servers: accepted")
	}
	cfg, err := ParseConfig([]byte(strings.Replace(base, "%s", `{"name":"a","aliases":[],"via":["j"]}`, 1)))
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if h := strings.Join(cfg.Routes[0].Hops, ","); h != "j,x" {
		t.Errorf("hops %q, want j,x", h)
	}
}

// Both listeners with a plain net dialer in place of the tunnel.
func TestListeners(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello") }))
	defer backend.Close()
	dial := (&net.Dialer{}).DialContext

	socksLn, _ := net.Listen("tcp", "127.0.0.1:0")
	defer socksLn.Close()
	go ServeSOCKS(socksLn, dial)
	httpLn, _ := net.Listen("tcp", "127.0.0.1:0")
	defer httpLn.Close()
	go NewHTTPProxy(dial).Serve(httpLn)

	socksDialer, err := proxy.SOCKS5("tcp", socksLn.Addr().String(), nil, proxy.Direct)
	if err != nil {
		t.Fatal(err)
	}
	viaSOCKS := &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) { return socksDialer.Dial(n, a) }}
	viaHTTP := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: httpLn.Addr().String()})}

	tlsBackend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello") }))
	defer tlsBackend.Close()
	viaCONNECT := tlsBackend.Client().Transport.(*http.Transport).Clone()
	viaCONNECT.Proxy = viaHTTP.Proxy

	for name, c := range map[string]struct {
		rt  http.RoundTripper
		url string
	}{"socks": {viaSOCKS, backend.URL}, "http": {viaHTTP, backend.URL}, "connect": {viaCONNECT, tlsBackend.URL}} {
		resp, err := (&http.Client{Transport: c.rt}).Get(c.url)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "hello" {
			t.Errorf("%s: body %q", name, body)
		}
	}
}
