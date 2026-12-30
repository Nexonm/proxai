package awg

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"github.com/amnezia-vpn/amneziawg-go/v3/tun/netstack"
	"golang.org/x/crypto/curve25519"
)

func keypair(t *testing.T) ([]byte, []byte) {
	t.Helper()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	pub, err := curve25519.X25519(secret, curve25519.Basepoint)
	if err != nil {
		t.Fatal(err)
	}
	return secret, pub
}

// Both endpoints use userspace stacks and the real UDP transport. No external
// server, privileged interface, host routes, or credentials are required.
func TestUserspaceRoundTrip(t *testing.T) {
	clientPriv, clientPub := keypair(t)
	headerKey := make([]byte, 32)
	if _, err := rand.Read(headerKey); err != nil {
		t.Fatal(err)
	}
	serverPriv, serverPub := keypair(t)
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
	cfg := fmt.Sprintf("private_key=%s\nlisten_port=%d\njc=3\njmin=40\njmax=70\ns1=20\ns2=30\ns3=20\ns4=20\nheader_protection_key=%s\npublic_key=%s\nallowed_ip=10.77.0.2/32\n", hex.EncodeToString(serverPriv), port, hex.EncodeToString(headerKey), hex.EncodeToString(clientPub))
	if err := server.IpcSet(cfg); err != nil {
		t.Fatal(err)
	}
	if err := server.Up(); err != nil {
		t.Fatal(err)
	}
	listener, err := stack.ListenTCPAddrPort(netip.MustParseAddrPort("10.77.0.1:8080"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		c, e := listener.Accept()
		if e != nil {
			done <- e
			return
		}
		defer c.Close()
		_, e = io.WriteString(c, "hello through awg")
		done <- e
	}()
	config := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.77.0.2/32\nDNS = 10.77.0.1\nJc = 3\nJmin = 40\nJmax = 70\nS1 = 20\nS2 = 30\nS3 = 20\nS4 = 20\nHeaderProtectionKey = %s\n[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:%d\nAllowedIPs = 10.77.0.0/24\n", base64.StdEncoding.EncodeToString(clientPriv), base64.StdEncoding.EncodeToString(headerKey), base64.StdEncoding.EncodeToString(serverPub), port)
	client, err := Open([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := client.DialContext(ctx, "tcp", "10.77.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := client.HasHandshake(ctx); err != nil || !ok {
		t.Fatalf("handshake after successful dial: %v %v", ok, err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello through awg" {
		t.Fatalf("unexpected response %q", data)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRejectInvalidConfig(t *testing.T) {
	for _, s := range []string{"", "[http]\nBindAddress=127.0.0.1:1234", strings.Repeat("x", 65537)} {
		if c, err := Open([]byte(s)); err == nil {
			c.Close()
			t.Fatal("accepted invalid config")
		}
	}
}

func TestHandshakeStatus(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		ok, bad bool
	}{
		{"last_handshake_time_sec=0\n", false, false},
		{"last_handshake_time_sec=123\n", true, false},
		{"last_handshake_time_sec=not-a-number\n", false, true},
		{"", false, true},
		{"last_handshake_time_sec=0\nlast_handshake_time_sec=1\n", false, true},
	} {
		ok, err := parseHandshake(tc.raw)
		if ok != tc.ok || (err != nil) != tc.bad {
			t.Fatalf("status %q: got %v, %v", tc.raw, ok, err)
		}
	}
}
