// Package awgserver implements the userspace network endpoint on a VPN exit.
// Its TUN adapter is adapted from amneziawg-go/tun/netstack (MIT license).
package awgserver

import (
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// Stack forwards TCP from authenticated AWG clients to the exit's network.
// The only local destination exposed is DNS over TCP on 10.77.0.1:53.
const maxActiveConnections = 256

type Stack struct {
	ep       *channel.Endpoint
	network  *stack.Stack
	events   chan tun.Event
	notify   *channel.NotificationHandle
	incoming chan *stack.PacketBuffer
	done     chan struct{}
	once     sync.Once
	dns      string
	dial     func(string, string, time.Duration) (net.Conn, error)
	mu       sync.Mutex
	closed   bool
	active   map[net.Conn]struct{}
	slots    chan struct{}
}

func New(dns string) (*Stack, error) {
	if _, _, err := net.SplitHostPort(dns); err != nil {
		return nil, fmt.Errorf("invalid DNS server: %w", err)
	}
	s := &Stack{ep: channel.New(1024, 1420, ""), network: stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol}, HandleLocal: false}), events: make(chan tun.Event, 1), incoming: make(chan *stack.PacketBuffer), done: make(chan struct{}), dns: dns, dial: net.DialTimeout, active: make(map[net.Conn]struct{}), slots: make(chan struct{}, maxActiveConnections)}
	if e := s.network.CreateNIC(1, s.ep); e != nil {
		return nil, fmt.Errorf("create NIC: %s", e)
	}
	addr := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddrFrom4([4]byte{10, 77, 0, 1}).WithPrefix()}
	if e := s.network.AddProtocolAddress(1, addr, stack.AddressProperties{}); e != nil {
		return nil, fmt.Errorf("address: %s", e)
	}
	if e := s.network.SetPromiscuousMode(1, true); e != nil {
		return nil, fmt.Errorf("promiscuous mode: %s", e)
	}
	if e := s.network.SetSpoofing(1, true); e != nil {
		return nil, fmt.Errorf("spoofing: %s", e)
	}
	s.network.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: 1})
	f := tcp.NewForwarder(s.network, 0, 512, s.forward)
	s.network.SetTransportProtocolHandler(tcp.ProtocolNumber, f.HandlePacket)
	s.notify = s.ep.AddNotify(s)
	s.events <- tun.EventUp
	return s, nil
}

func (s *Stack) forward(r *tcp.ForwarderRequest) {
	id := r.ID()
	dst, ok := netip.AddrFromSlice(id.LocalAddress.AsSlice())
	if !ok {
		r.Complete(true)
		return
	}
	target := net.JoinHostPort(dst.String(), strconv.Itoa(int(id.LocalPort)))
	if dst == netip.MustParseAddr("10.77.0.1") && id.LocalPort == 53 {
		target = s.dns
	} else if !dst.IsGlobalUnicast() || dst.IsPrivate() || dst.IsLoopback() || dst.IsLinkLocalUnicast() {
		r.Complete(true)
		return
	}
	// Bound both pending dials and established sessions; the TCP forwarder's
	// maxInFlight only applies until Complete is called.
	select {
	case <-s.done:
		r.Complete(true)
		return
	case s.slots <- struct{}{}:
	default:
		r.Complete(true)
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			<-s.slots
		}
	}()
	upstream, err := s.dial("tcp", target, 10*time.Second)
	if err != nil {
		r.Complete(true)
		return
	}
	var q waiter.Queue
	endpoint, e := r.CreateEndpoint(&q)
	if e != nil {
		upstream.Close()
		r.Complete(true)
		return
	}
	r.Complete(false)
	downstream := gonet.NewTCPConn(&q, endpoint)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		upstream.Close()
		downstream.Close()
		return
	}
	s.active[upstream] = struct{}{}
	s.active[downstream] = struct{}{}
	s.mu.Unlock()
	handedOff = true
	go func() {
		defer func() {
			upstream.Close()
			downstream.Close()
			s.mu.Lock()
			delete(s.active, upstream)
			delete(s.active, downstream)
			s.mu.Unlock()
			<-s.slots
		}()
		relay(upstream, downstream)
	}()
}

// A FIN is directional: allow the other endpoint to finish sending its data.
// A real I/O error closes both sides so the other copy cannot leak a goroutine.
func relay(a, b net.Conn) {
	done := make(chan struct{})
	copyHalf := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err == nil {
			if x, ok := dst.(interface{ CloseWrite() error }); ok && x.CloseWrite() == nil {
				return
			}
		}
		a.Close()
		b.Close()
	}
	go func() {
		defer close(done)
		copyHalf(a, b)
	}()
	copyHalf(b, a)
	<-done
}
func (s *Stack) Name() (string, error)    { return "clp-awg", nil }
func (s *Stack) File() *os.File           { return nil }
func (s *Stack) Events() <-chan tun.Event { return s.events }
func (s *Stack) Read(b [][]byte, sizes []int, offset int) (int, error) {
	select {
	case pkt, ok := <-s.incoming:
		if !ok {
			return 0, os.ErrClosed
		}
		defer pkt.DecRef()
		dst := b[0][offset:]
		if len(dst) > 0 && pkt.Size() == 0 {
			sizes[0] = 0
			return 1, io.EOF
		}
		sizes[0] = copyOutboundPacket(dst, pkt)
		return 1, nil
	case <-s.done:
		return 0, os.ErrClosed
	}
}

// Copy the borrowed packet views directly into the TUN buffer while owning
// the packet's reference; preserve the synchronous single-packet handoff.
func copyOutboundPacket(dst []byte, pkt *stack.PacketBuffer) int {
	views, skip := pkt.AsViewList()
	n := 0
	for view := views.Front(); view != nil && n < len(dst); view = view.Next() {
		data := view.AsSlice()
		if skip >= len(data) {
			skip -= len(data)
			continue
		}
		n += copy(dst[n:], data[skip:])
		skip = 0
	}
	return n
}

func (s *Stack) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		p := b[offset:]
		if len(p) == 0 {
			continue
		}
		if p[0]>>4 != 4 {
			return 0, syscall.EAFNOSUPPORT
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(p)})
		s.ep.InjectInbound(header.IPv4ProtocolNumber, pkt)
		pkt.DecRef()
	}
	return len(bufs), nil
}
func (s *Stack) WriteNotify() {
	pkt := s.ep.Read()
	if pkt == nil {
		return
	}
	// Endpoint.Read transfers one reference. Either the TUN reader receives
	// ownership or shutdown releases it here; no intermediate copy is needed.
	select {
	case s.incoming <- pkt:
	case <-s.done:
		pkt.DecRef()
	}
}
func (s *Stack) Close() error {
	s.once.Do(func() {
		close(s.done)
		s.mu.Lock()
		s.closed = true
		conns := make([]net.Conn, 0, len(s.active))
		for c := range s.active {
			conns = append(conns, c)
		}
		s.mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
		s.ep.RemoveNotify(s.notify)
		s.network.RemoveNIC(1)
		s.network.Close()
		s.ep.Close()
		close(s.events)
	})
	return nil
}
func (s *Stack) MTU() (int, error) { return 1420, nil }
func (s *Stack) BatchSize() int    { return 1 }
