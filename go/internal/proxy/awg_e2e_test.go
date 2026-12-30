package proxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"github.com/amnezia-vpn/amneziawg-go/v3/tun/netstack"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/net/dns/dnsmessage"
)

func clientHello(c net.Conn) (string, []byte, error) {
	hdr := make([]byte, 5)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return "", nil, err
	}
	n := int(hdr[3])<<8 | int(hdr[4])
	if hdr[0] != 22 || n > 16384 {
		return "", nil, fmt.Errorf("invalid TLS record")
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(c, data); err != nil {
		return "", nil, err
	}
	packet := append(hdr, data...)
	if len(data) < 39 || data[0] != 1 {
		return "", nil, fmt.Errorf("invalid ClientHello")
	}
	i := 38
	if i >= len(data) {
		return "", nil, io.ErrUnexpectedEOF
	}
	i += 1 + int(data[i])
	if i+2 > len(data) {
		return "", nil, io.ErrUnexpectedEOF
	}
	n = int(data[i])<<8 | int(data[i+1])
	i += 2 + n
	if i >= len(data) {
		return "", nil, io.ErrUnexpectedEOF
	}
	i += 1 + int(data[i])
	if i+2 > len(data) {
		return "", nil, io.ErrUnexpectedEOF
	}
	i += 2
	for i+4 <= len(data) {
		typ := int(data[i])<<8 | int(data[i+1])
		size := int(data[i+2])<<8 | int(data[i+3])
		i += 4
		if i+size > len(data) {
			return "", nil, io.ErrUnexpectedEOF
		}
		if typ == 0 && size >= 5 {
			l := int(data[i+3])<<8 | int(data[i+4])
			if i+5+l <= len(data) {
				return string(data[i+5 : i+5+l]), packet, nil
			}
		}
		i += size
	}
	return "", nil, fmt.Errorf("missing TLS SNI")
}

// Explicit opt-in: exercises the real Codex account and external network. The
// AWG exit is an isolated userspace peer; it forwards TLS to the real network.
func TestAWGCodexE2E(t *testing.T) {
	if os.Getenv("CLP_AWG_CODEX_E2E") != "1" {
		t.Skip("set CLP_AWG_CODEX_E2E=1 for the external Codex test")
	}
	keypair := func() ([]byte, []byte) {
		priv := make([]byte, 32)
		if _, e := rand.Read(priv); e != nil {
			t.Fatal(e)
		}
		pub, e := curve25519.X25519(priv, curve25519.Basepoint)
		if e != nil {
			t.Fatal(e)
		}
		return priv, pub
	}
	clientPriv, clientPub := keypair()
	serverPriv, serverPub := keypair()
	header := make([]byte, 32)
	rand.Read(header)
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := socket.LocalAddr().(*net.UDPAddr).Port
	socket.Close()
	tun, stack, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.77.0.1")}, nil, 1420)
	if err != nil {
		t.Fatal(err)
	}
	server := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer server.Close()
	uapi := fmt.Sprintf("private_key=%s\nlisten_port=%d\njc=3\njmin=40\njmax=70\ns1=20\ns2=30\ns3=20\ns4=20\nheader_protection_key=%s\npublic_key=%s\nallowed_ip=10.77.0.2/32\n", hex.EncodeToString(serverPriv), port, hex.EncodeToString(header), hex.EncodeToString(clientPub))
	if err = server.IpcSet(uapi); err != nil {
		t.Fatal(err)
	}
	if err = server.Up(); err != nil {
		t.Fatal(err)
	}
	dns, err := stack.ListenTCPAddrPort(netip.MustParseAddrPort("10.77.0.1:53"))
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	go func() {
		for {
			c, e := dns.Accept()
			if e != nil {
				return
			}
			go func() {
				defer c.Close()
				var hdr [2]byte
				if _, e := io.ReadFull(c, hdr[:]); e != nil {
					return
				}
				data := make([]byte, int(hdr[0])<<8|int(hdr[1]))
				if _, e := io.ReadFull(c, data); e != nil {
					return
				}
				var req dnsmessage.Message
				if req.Unpack(data) != nil || len(req.Questions) == 0 {
					return
				}
				res := dnsmessage.Message{Header: dnsmessage.Header{ID: req.Header.ID, Response: true, RecursionAvailable: true}, Questions: req.Questions}
				if req.Questions[0].Type == dnsmessage.TypeA {
					res.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: req.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1}, Body: &dnsmessage.AResource{A: [4]byte{10, 77, 0, 1}}}}
				}
				out, e := res.Pack()
				if e == nil {
					c.Write([]byte{byte(len(out) >> 8), byte(len(out))})
					c.Write(out)
				}
			}()
		}
	}()
	tlsln, err := stack.ListenTCPAddrPort(netip.MustParseAddrPort("10.77.0.1:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer tlsln.Close()
	var forwarded atomic.Int64
	go func() {
		for {
			raw, e := tlsln.Accept()
			if e != nil {
				return
			}
			go func() {
				defer raw.Close()
				host, hello, e := clientHello(raw)
				if e != nil {
					return
				}
				upstream := os.Getenv("CLP_AWG_E2E_UPSTREAM")
				target := net.JoinHostPort(host, "443")
				dest := target
				if upstream != "" {
					dest = upstream
				}
				remote, e := net.DialTimeout("tcp", dest, 10*time.Second)
				if e != nil {
					return
				}
				defer remote.Close()
				if upstream != "" {
					fmt.Fprintf(remote, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
					res, err := http.ReadResponse(bufio.NewReader(remote), &http.Request{Method: "CONNECT"})
					if err != nil || res.StatusCode != 200 {
						return
					}
				}
				forwarded.Add(1)
				if _, e = remote.Write(hello); e != nil {
					return
				}
				go io.Copy(remote, raw)
				io.Copy(raw, remote)
			}()
		}
	}()
	var proxyFunc func(*http.Request) (*url.URL, error)
	if upstream := os.Getenv("CLP_AWG_E2E_UPSTREAM"); upstream != "" {
		u := &url.URL{Scheme: "http", Host: upstream}
		proxyFunc = http.ProxyURL(u)
	}
	tr := &http.Transport{Proxy: proxyFunc}
	client := &http.Client{Transport: tr, Timeout: 15 * time.Second}
	resp, err := client.Get(ipURL)
	if err != nil {
		t.Fatal(err)
	}
	ip, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	expected := strings.TrimSpace(string(ip))
	if net.ParseIP(expected) == nil {
		t.Fatalf("invalid public IP response")
	}
	dir := t.TempDir()
	t.Setenv("CLP_KEY", filepath.Join(dir, "ssh", "key"))
	t.Setenv("CLP_RUNTIME_DIR", filepath.Join(dir, "runtime"))
	socks, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	socksAddr := socks.Addr().String()
	socks.Close()
	httpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpAddr := httpListener.Addr().String()
	httpListener.Close()
	cfgText := fmt.Sprintf(`{"version":1,"listen":{"socks":%q,"http":%q},"servers":{"test":{"exitServer":true,"city":"Test","country":"XX","expectedIp":%q}},"routes":[]}`, socksAddr, httpAddr, expected)
	cfg, err := ParseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "routes.json")
	if err = WriteConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{CfgPath: path, Log: log.New(io.Discard, "", 0), cfg: cfg, mode: "down"}
	defer d.Down()
	config := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.77.0.2/32\nDNS=10.77.0.1\nJc=3\nJmin=40\nJmax=70\nS1=20\nS2=30\nS3=20\nS4=20\nHeaderProtectionKey=%s\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:%d\nAllowedIPs=0.0.0.0/0\n", base64.StdEncoding.EncodeToString(clientPriv), base64.StdEncoding.EncodeToString(header), base64.StdEncoding.EncodeToString(serverPub), port)
	if err = d.addAWG("test", []byte(config)); err != nil {
		t.Fatal(err)
	}
	if err = d.Up("awg-test"); err != nil {
		t.Fatal(err)
	}
	before := forwarded.Load()
	work := filepath.Join(dir, "work")
	if err = os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "exec", "--skip-git-repo-check", "-c", "approval_policy=\"never\"", "--sandbox", "workspace-write", "-C", work, "Create Apples.java: a Java program that prints 2 + 3 apples as 5. Compile and run it. Do not modify anything else.")
	cmd.Env = append(os.Environ(), "HTTP_PROXY=http://"+httpAddr, "HTTPS_PROXY=http://"+httpAddr, "ALL_PROXY=", "NO_PROXY=", "http_proxy=http://"+httpAddr, "https_proxy=http://"+httpAddr, "all_proxy=", "no_proxy=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if len(out) > 6000 {
			out = out[len(out)-6000:]
		}
		t.Fatalf("codex: %v\n%s", err, out)
	}
	if forwarded.Load() <= before {
		t.Fatal("Codex opened no TLS connections through AWG")
	}
	if _, err = os.Stat(filepath.Join(work, "Apples.java")); err != nil {
		t.Fatalf("Codex did not create Java file: %s", out)
	}
	javac := exec.Command("javac", "Apples.java")
	javac.Dir = work
	if out, err := javac.CombinedOutput(); err != nil {
		t.Fatalf("javac: %v %s", err, out)
	}
	java := exec.Command("java", "-cp", work, "Apples")
	out, err = java.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "5") {
		t.Fatalf("java: %v %s", err, out)
	}
	t.Logf("Codex created and ran Apples.java through AWG; TLS forwards: %d", forwarded.Load()-before)
}
