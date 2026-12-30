package awgserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"proxai/internal/awg"
	"sync"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
)

// Four simultaneous real AWG/TCP flows, 5 MB each, one authenticated peer and
// one private backend. Every flow verifies bytes and the directional EOF.
func BenchmarkAWGParallelDownload(b *testing.B) {
	const size = 5000000
	const flows = 4
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*31 + 17)
	}
	buffers := make([][]byte, flows)
	for i := range buffers {
		buffers[i] = make([]byte, size)
	}
	backend, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		b.Fatal(e)
	}
	defer backend.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		defer wg.Wait()
		for {
			c, e := backend.Accept()
			if e != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				c.SetDeadline(time.Now().Add(10 * time.Second))
				var marker [1]byte
				if _, e := io.ReadFull(c, marker[:]); e != nil || marker[0] != 1 || !awaitEOF(c) {
					return
				}
				_ = mustWrite(c, payload)
			}()
		}
	}()
	defer func() { backend.Close(); <-done }()
	cp, cPub := benchKey(b)
	sp, sPub := benchKey(b)
	h := make([]byte, 32)
	if _, e = rand.Read(h); e != nil {
		b.Fatal(e)
	}
	sock, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		b.Fatal(e)
	}
	port := sock.LocalAddr().(*net.UDPAddr).Port
	sock.Close()
	st, e := New("127.0.0.1:53")
	if e != nil {
		b.Fatal(e)
	}
	st.dial = func(_ string, address string, timeout time.Duration) (net.Conn, error) {
		if address != "203.0.113.1:8080" {
			return nil, errors.New("unexpected synthetic address")
		}
		return net.DialTimeout("tcp4", backend.Addr().String(), timeout)
	}
	server := device.NewDevice(st, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer server.Close()
	cfg := fmt.Sprintf("private_key=%s\nlisten_port=%d\njc=3\njmin=40\njmax=70\ns1=20\ns2=30\ns3=20\ns4=20\nheader_protection_key=%s\npublic_key=%s\nallowed_ip=10.77.0.2/32\n", hex.EncodeToString(sp), port, hex.EncodeToString(h), hex.EncodeToString(cPub))
	if e = server.IpcSet(cfg); e != nil {
		b.Fatal(e)
	}
	if e = server.Up(); e != nil {
		b.Fatal(e)
	}
	clientConfig := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.77.0.2/32\nDNS=10.77.0.1\nJc=3\nJmin=40\nJmax=70\nS1=20\nS2=30\nS3=20\nS4=20\nHeaderProtectionKey=%s\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:%d\nAllowedIPs=0.0.0.0/0\n", base64.StdEncoding.EncodeToString(cp), base64.StdEncoding.EncodeToString(h), base64.StdEncoding.EncodeToString(sPub), port)
	client, e := awg.Open([]byte(clientConfig))
	if e != nil {
		b.Fatal(e)
	}
	defer client.Close()
	download := func(dst []byte) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, e := client.DialContext(ctx, "tcp", "203.0.113.1:8080")
		if e != nil {
			return e
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		half, ok := c.(interface{ CloseWrite() error })
		if !ok {
			return errors.New("missing half-close")
		}
		if e = mustWrite(c, []byte{1}); e != nil {
			return e
		}
		if e = half.CloseWrite(); e != nil {
			return e
		}
		if _, e = io.ReadFull(c, dst); e != nil {
			return e
		}
		if !bytes.Equal(dst, payload) || !awaitEOF(c) {
			return errors.New("payload or EOF mismatch")
		}
		return nil
	}
	if e = download(buffers[0]); e != nil {
		b.Fatal(e)
	}
	if ok, e := client.HasHandshake(context.Background()); e != nil || !ok {
		b.Fatalf("handshake not confirmed %v", e)
	}
	b.SetBytes(size * flows)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		errs := make(chan error, flows)
		for i := 0; i < flows; i++ {
			go func(dst []byte) { errs <- download(dst) }(buffers[i])
		}
		for i := 0; i < flows; i++ {
			if e := <-errs; e != nil {
				b.Fatal(e)
			}
		}
	}
	b.StopTimer()
}
