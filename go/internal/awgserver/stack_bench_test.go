package awgserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"golang.org/x/crypto/curve25519"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"proxai/internal/awg"
)

// Actual encrypted AWG traffic over private loopback. The server's injected dial
// can reach only this synthetic backend, never the network or a real profile.
func BenchmarkAWGLoopbackBulk(b *testing.B) {
	for _, tc := range []struct {
		name   string
		size   int
		upload bool
	}{{"down5MB", 5000000, false}, {"up1MB", 1000000, true}} {
		b.Run(tc.name, func(b *testing.B) { benchmarkBulk(b, tc.size, tc.upload) })
	}
}
func benchKey(b *testing.B) ([]byte, []byte) {
	b.Helper()
	priv := make([]byte, 32)
	if _, e := rand.Read(priv); e != nil {
		b.Fatal(e)
	}
	pub, e := curve25519.X25519(priv, curve25519.Basepoint)
	if e != nil {
		b.Fatal(e)
	}
	return priv, pub
}
func mustWrite(w io.Writer, p []byte) error {
	n, e := io.Copy(w, bytes.NewReader(p))
	if e == nil && n != int64(len(p)) {
		e = io.ErrShortWrite
	}
	return e
}
func awaitEOF(r io.Reader) bool {
	var one [1]byte
	n, e := r.Read(one[:])
	return n == 0 && e == io.EOF
}
func benchmarkBulk(b *testing.B, size int, upload bool) {
	b.Helper()
	backend, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		b.Fatal(e)
	}
	defer backend.Close()
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*31 + 17)
	}
	incoming := make([]byte, size)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, e := backend.Accept()
			if e != nil {
				return
			}
			func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(10 * time.Second))
				if upload {
					if _, e := io.ReadFull(c, incoming); e != nil || !awaitEOF(c) || !bytes.Equal(incoming, payload) {
						return
					}
					_ = mustWrite(c, []byte("ok"))
				} else {
					var marker [1]byte
					if _, e := io.ReadFull(c, marker[:]); e != nil || marker[0] != 1 || !awaitEOF(c) {
						return
					}
					_ = mustWrite(c, payload)
				}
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
			return nil, fmt.Errorf("unexpected synthetic address")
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
	result := make([]byte, size)
	operation := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, e := client.DialContext(ctx, "tcp", "203.0.113.1:8080")
		if e != nil {
			b.Fatal(e)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		half, ok := c.(interface{ CloseWrite() error })
		if !ok {
			b.Fatal("missing half-close")
		}
		if upload {
			if e = mustWrite(c, payload); e != nil {
				b.Fatal(e)
			}
			if e = half.CloseWrite(); e != nil {
				b.Fatal(e)
			}
			var ack [2]byte
			if _, e = io.ReadFull(c, ack[:]); e != nil || string(ack[:]) != "ok" || !awaitEOF(c) {
				b.Fatalf("upload acknowledgement failed: %v", e)
			}
		} else {
			if e = mustWrite(c, []byte{1}); e != nil {
				b.Fatal(e)
			}
			if e = half.CloseWrite(); e != nil {
				b.Fatal(e)
			}
			if _, e = io.ReadFull(c, result); e != nil || !bytes.Equal(result, payload) || !awaitEOF(c) {
				b.Fatalf("download integrity failed: %v", e)
			}
		}
	}
	operation() // warm the one peer handshake; measured connections remain fresh.
	if ok, e := client.HasHandshake(context.Background()); e != nil || !ok {
		b.Fatalf("handshake not confirmed %v", e)
	}
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		operation()
	}
	b.StopTimer()
}

// Isolates only the server's outbound packet handoff and TUN read, using the
// real gVisor Endpoint notification path and a segmented packet with reserve.
func BenchmarkOutboundPacketHandoff(b *testing.B) {
	st, e := New("127.0.0.1:53")
	if e != nil {
		b.Fatal(e)
	}
	defer st.Close()
	var payload buffer.Buffer
	payload.Append(buffer.NewViewWithData(bytes.Repeat([]byte{0x71}, 600)))
	payload.Append(buffer.NewViewWithData(bytes.Repeat([]byte{0x93}, 760)))
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{ReserveHeaderBytes: 90, Payload: payload})
	defer pkt.DecRef()
	copy(pkt.TransportHeader().Push(20), bytes.Repeat([]byte{0x25}, 20))
	copy(pkt.NetworkHeader().Push(20), bytes.Repeat([]byte{0x46}, 20))
	view := pkt.ToView()
	expected := append([]byte(nil), view.AsSlice()...)
	view.Release()
	var list stack.PacketBufferList
	list.PushBack(pkt)
	out := make([]byte, 1420+32)
	bufs := [][]byte{out}
	sizes := make([]int, 1)
	done := make(chan bool, 1)
	b.SetBytes(int64(len(expected)))
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		for i := 0; i < b.N; i++ {
			for {
				n, e := st.ep.WritePackets(list)
				if e != nil {
					st.Close()
					done <- false
					return
				}
				if n == 1 {
					break
				}
				runtime.Gosched()
			}
		}
		done <- true
	}()
	for i := 0; i < b.N; i++ {
		if n, e := st.Read(bufs, sizes, 16); n != 1 || e != nil || sizes[0] != len(expected) || !bytes.Equal(out[16:16+sizes[0]], expected) {
			b.Fatalf("packet integrity n=%d err=%v", n, e)
		}
	}
	if !<-done {
		b.Fatal("packet producer failed")
	}
	b.StopTimer()
}
