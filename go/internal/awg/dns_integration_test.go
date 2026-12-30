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
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"github.com/amnezia-vpn/amneziawg-go/v3/tun/netstack"
	"golang.org/x/net/dns/dnsmessage"
)

// Both endpoints use userspace stacks and the real UDP transport. No external
// server, privileged interface, host routes, or credentials are required.
func TestTunnelDNS(t *testing.T) {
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
	dns, err := stack.ListenTCPAddrPort(netip.MustParseAddrPort("10.77.0.1:53"))
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	go func() {
		for {
			c, err := dns.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				buf := make([]byte, int(hdr[0])<<8|int(hdr[1]))
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				var req dnsmessage.Message
				if req.Unpack(buf) != nil || len(req.Questions) == 0 {
					return
				}
				resp := dnsmessage.Message{Header: dnsmessage.Header{ID: req.Header.ID, Response: true, RecursionAvailable: true}, Questions: req.Questions}
				if req.Questions[0].Type == dnsmessage.TypeA {
					resp.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: req.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1}, Body: &dnsmessage.AResource{A: [4]byte{10, 77, 0, 1}}}}
				}
				data, err := resp.Pack()
				if err != nil {
					return
				}
				c.Write([]byte{byte(len(data) >> 8), byte(len(data))})
				c.Write(data)
			}()
		}
	}()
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
	c, err := client.DialContext(ctx, "tcp", "internal.example:8080")
	if err != nil {
		t.Fatal(err)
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
