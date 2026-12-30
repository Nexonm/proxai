package awg

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A deterministic TCP DNS server over an in-memory pipe. No system DNS,
// sockets, or remote hosts are contacted by this experiment.
type dnsProbe struct {
	queries atomic.Int64
	delay   time.Duration
	slots   chan struct{}
	answer  [4]byte
}

func (p *dnsProbe) dial(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
	if addr != netip.MustParseAddrPort("10.77.0.1:53") {
		return nil, errors.New("unexpected DNS path")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		server.SetDeadline(time.Now().Add(5 * time.Second))
		var hdr [2]byte
		if _, err := io.ReadFull(server, hdr[:]); err != nil {
			return
		}
		request := make([]byte, binary.BigEndian.Uint16(hdr[:]))
		if _, err := io.ReadFull(server, request); err != nil {
			return
		}
		var req dnsmessage.Message
		if req.Unpack(request) != nil || len(req.Questions) != 1 {
			return
		}
		p.queries.Add(1)
		select {
		case p.slots <- struct{}{}:
		case <-time.After(5 * time.Second):
			return
		}
		defer func() { <-p.slots }()
		time.Sleep(p.delay)
		resp := dnsmessage.Message{Header: dnsmessage.Header{ID: req.Header.ID, Response: true, RecursionAvailable: true}, Questions: req.Questions}
		q := req.Questions[0]
		if q.Type == dnsmessage.TypeA {
			resp.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 10}, Body: &dnsmessage.AResource{A: p.answer}}}
		}
		data, err := resp.Pack()
		if err != nil {
			return
		}
		binary.BigEndian.PutUint16(hdr[:], uint16(len(data)))
		_, _ = server.Write(append(hdr[:], data...))
	}()
	return client, nil
}
func (p *dnsProbe) resolver() *net.Resolver {
	// A/B uses the production constructor; only resolver lifetime differs.
	return newTunnelResolver([]netip.Addr{netip.MustParseAddr("10.77.0.1")}, p.dial)
}

func dnsBurst(t testing.TB, shared bool) (int64, time.Duration) {
	t.Helper()
	p := &dnsProbe{delay: 60 * time.Millisecond, slots: make(chan struct{}, 8), answer: [4]byte{192, 0, 2, 1}}
	common := p.resolver()
	const clients = 32
	start := make(chan struct{})
	ready := sync.WaitGroup{}
	ready.Add(clients)
	wg := sync.WaitGroup{}
	wg.Add(clients)
	errs := make(chan error, clients)
	for i := 0; i < clients; i++ {
		go func() {
			defer wg.Done()
			r := common
			if !shared {
				r = p.resolver()
			}
			ready.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			ips, err := r.LookupIPAddr(ctx, "concurrent.example.test.")
			if err == nil && (len(ips) != 1 || !ips[0].IP.Equal(net.IPv4(192, 0, 2, 1))) {
				err = errors.New("incorrect DNS reply")
			}
			errs <- err
		}()
	}
	ready.Wait()
	begin := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(begin)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return p.queries.Load(), elapsed
}
func TestDNSResolverLifetimeCoalescingAB(t *testing.T) {
	baseline, oldTime := dnsBurst(t, false)
	shared, newTime := dnsBurst(t, true)
	t.Logf("32 concurrent lookups: per-call resolver queries=%d wall=%s; shared resolver queries=%d wall=%s", baseline, oldTime, shared, newTime)
	if baseline < 32 || shared > 4 || shared >= baseline/4 {
		t.Fatalf("no meaningful DNS coalescing: %d -> %d", baseline, shared)
	}
}
func TestDNSResolverNoCacheAndProfileIsolation(t *testing.T) {
	a := &dnsProbe{slots: make(chan struct{}, 8), answer: [4]byte{192, 0, 2, 1}}
	b := &dnsProbe{slots: make(chan struct{}, 8), answer: [4]byte{192, 0, 2, 2}}
	ra, rb := a.resolver(), b.resolver()
	for _, x := range []struct {
		r    *net.Resolver
		want net.IP
	}{{ra, net.IPv4(192, 0, 2, 1)}, {rb, net.IPv4(192, 0, 2, 2)}, {ra, net.IPv4(192, 0, 2, 1)}} {
		ips, err := x.r.LookupIPAddr(context.Background(), "isolation.example.test.")
		if err != nil || len(ips) != 1 || !ips[0].IP.Equal(x.want) {
			t.Fatalf("unexpected DNS result %v %v", ips, err)
		}
	}
	if a.queries.Load() != 4 || b.queries.Load() != 2 {
		t.Fatalf("unexpected TTL cache or shared profile: %d, %d", a.queries.Load(), b.queries.Load())
	}
}
func TestSharedDNSCancellationDoesNotAbortOtherWaiter(t *testing.T) {
	p := &dnsProbe{delay: 100 * time.Millisecond, slots: make(chan struct{}, 8), answer: [4]byte{192, 0, 2, 1}}
	r := p.resolver()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	cancelled := make(chan error, 1)
	healthy := make(chan error, 1)
	go func() { _, err := r.LookupIPAddr(ctx, "cancel.example.test."); cancelled <- err }()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := r.LookupIPAddr(ctx, "cancel.example.test.")
		healthy <- err
	}()
	if err := <-cancelled; err == nil {
		t.Fatal("cancelled DNS lookup succeeded")
	}
	if err := <-healthy; err != nil {
		t.Fatal(err)
	}
	if n := p.queries.Load(); n > 4 {
		t.Fatalf("too many queries %d", n)
	}
}

func TestDNSResolverUsesOnlyImmutableTunnelDNSAddresses(t *testing.T) {
	p := &dnsProbe{slots: make(chan struct{}, 8), answer: [4]byte{192, 0, 2, 1}}
	bad := netip.MustParseAddr("10.77.0.99")
	good := netip.MustParseAddr("10.77.0.1")
	addrs := []netip.Addr{bad, good}
	var first atomic.Int64
	r := newTunnelResolver(addrs, func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
		if addr == netip.AddrPortFrom(bad, 53) {
			first.Add(1)
			return nil, errors.New("test DNS unavailable")
		}
		return p.dial(ctx, addr)
	})
	addrs[0] = netip.MustParseAddr("192.0.2.9") // caller mutation cannot change route
	ips, err := r.LookupIPAddr(context.Background(), "immutable.example.test.")
	if err != nil || len(ips) != 1 || !ips[0].IP.Equal(net.IPv4(192, 0, 2, 1)) || first.Load() != 2 || p.queries.Load() != 2 {
		t.Fatalf("unexpected DNS route: %v %v %d %d", ips, err, first.Load(), p.queries.Load())
	}
}
