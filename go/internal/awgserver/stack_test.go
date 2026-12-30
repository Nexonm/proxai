package awgserver

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"golang.org/x/crypto/curve25519"
	"io"
	"net"
	"proxai/internal/awg"
	"testing"
	"time"
)

func TestForwardThroughRealAWG(t *testing.T) {
	pair := func() ([]byte, []byte) {
		p := make([]byte, 32)
		rand.Read(p)
		q, e := curve25519.X25519(p, curve25519.Basepoint)
		if e != nil {
			t.Fatal(e)
		}
		return p, q
	}
	cp, cPub := pair()
	sp, sPub := pair()
	header := make([]byte, 32)
	rand.Read(header)
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := socket.LocalAddr().(*net.UDPAddr).Port
	socket.Close()
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		c, e := backend.Accept()
		if e == nil {
			defer c.Close()
			// The client ends its request with a directional FIN; it must still
			// receive the upstream response through the proxy.
			if data, err := io.ReadAll(c); err != nil || string(data) != "request" {
				return
			}
			io.WriteString(c, "through AWG")
		}
	}()
	st, err := New("127.0.0.1:53")
	if err != nil {
		t.Fatal(err)
	}
	st.dial = func(_ string, addr string, timeout time.Duration) (net.Conn, error) {
		if addr != "203.0.113.1:8080" {
			return nil, fmt.Errorf("unexpected %s", addr)
		}
		return net.DialTimeout("tcp", backend.Addr().String(), timeout)
	}
	server := device.NewDevice(st, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer server.Close()
	cfg := fmt.Sprintf("private_key=%s\nlisten_port=%d\njc=3\njmin=40\njmax=70\ns1=20\ns2=30\ns3=20\ns4=20\nheader_protection_key=%s\npublic_key=%s\nallowed_ip=10.77.0.2/32\n", hex.EncodeToString(sp), port, hex.EncodeToString(header), hex.EncodeToString(cPub))
	if err = server.IpcSet(cfg); err != nil {
		t.Fatal(err)
	}
	if err = server.Up(); err != nil {
		t.Fatal(err)
	}
	clientCfg := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.77.0.2/32\nDNS=10.77.0.1\nJc=3\nJmin=40\nJmax=70\nS1=20\nS2=30\nS3=20\nS4=20\nHeaderProtectionKey=%s\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:%d\nAllowedIPs=0.0.0.0/0\n", base64.StdEncoding.EncodeToString(cp), base64.StdEncoding.EncodeToString(header), base64.StdEncoding.EncodeToString(sPub), port)
	client, err := awg.Open([]byte(clientCfg))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	c, err := client.DialContext(ctx, "tcp", "203.0.113.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := io.WriteString(c, "request"); err != nil {
		t.Fatal(err)
	}
	half, ok := c.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("AWG TCP connection has no half-close")
	}
	if err := half.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(c)
	if err != nil || string(b) != "through AWG" {
		t.Fatalf("response %q: %v", b, err)
	}
}

func TestCloseReleasesRegisteredConnections(t *testing.T) {
	st, err := New("127.0.0.1:53")
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	defer b.Close()
	st.mu.Lock()
	st.active[a] = struct{}{}
	st.mu.Unlock()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	b.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := b.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("connection still open: %v", err)
	}
}
