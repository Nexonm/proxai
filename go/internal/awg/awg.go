// Package awg implements an AmneziaWG userspace network stack. It does not
// install a system interface or change the machine's routes.
package awg

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	wireproxy "github.com/bropines/awg-wireproxy"
	"github.com/go-ini/ini"
)

// Tunnel owns a userspace AWG device. Destinations, including DNS queries,
// are dialled through its network stack, never through the system resolver.
type Tunnel struct {
	vt       *wireproxy.VirtualTun
	resolver *net.Resolver
}

// Open accepts a WireGuard-style configuration with one peer and an explicit
// tunnel DNS. Config values must not be logged: they include private keys.
func Open(data []byte) (*Tunnel, error) {
	if len(data) > 65536 {
		return nil, errors.New("AWG configuration is too large")
	}
	f, err := ini.LoadSources(ini.LoadOptions{Insensitive: true, AllowShadows: true, AllowNonUniqueSections: true}, data)
	if err != nil {
		return nil, errors.New("invalid AWG configuration")
	}
	// Reject additional sections: the wireproxy parser also understands listener
	// and external file sections, which must not be enabled by an import.
	allowed := map[string]string{
		"interface": " address privatekey dns mtu listenport jc jmin jmax s1 s2 s3 s4 h1 h2 h3 h4 i1 i2 i3 i4 i5 headerprotectionkey contentpaddingaddition rekeyaftertime rekeytimeout rejectaftertime keepalivetimeout maxhandshakeattempts randomtrailers disablecookies ",
		"peer":      " publickey presharedkey endpoint persistentkeepalive allowedips ",
	}
	for _, s := range f.Sections() {
		section := strings.ToLower(s.Name())
		if section == "default" && len(s.Keys()) == 0 {
			continue
		}
		keys, ok := allowed[section]
		if !ok {
			return nil, errors.New("unsupported AWG section")
		}
		for _, key := range s.Keys() {
			if !strings.Contains(keys, " "+strings.ToLower(key.Name())+" ") || strings.HasPrefix(strings.TrimSpace(key.Value()), "$") || len(key.ValueWithShadows()) != 1 {
				return nil, errors.New("unsupported or repeated AWG option")
			}
		}
	}
	d := &wireproxy.DeviceConfig{MTU: 1420}
	if err = wireproxy.ParseInterface(f, d); err != nil {
		return nil, errors.New("invalid AWG interface")
	}
	if err = wireproxy.ParsePeers(f, &d.Peers); err != nil {
		return nil, errors.New("invalid AWG peer")
	}
	if len(d.Peers) != 1 || d.Peers[0].Endpoint == nil {
		return nil, errors.New("AWG requires one peer with an endpoint")
	}
	if len(d.Endpoint) == 0 || len(d.DNS) == 0 {
		return nil, errors.New("AWG requires an address and tunnel DNS")
	}
	if d.MTU < 576 || d.MTU > 9000 {
		return nil, errors.New("invalid AWG MTU")
	}
	vt, err := wireproxy.StartWireguard(&wireproxy.Configuration{Device: d, Resolve: &wireproxy.ResolveConfig{ResolveStrategy: "auto"}}, device.LogLevelSilent)
	if err != nil {
		return nil, errors.New("failed to start AWG device")
	}
	resolver := newTunnelResolver(d.DNS, func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
		return vt.Tnet.DialContextTCPAddrPort(ctx, addr)
	})
	return &Tunnel{vt: vt, resolver: resolver}, nil
}

// Keep one immutable Go resolver per tunnel. Concurrent requests for the
// same hostname share an in-flight lookup; no TTL cache is introduced and
// each resolver is permanently bound to this tunnel's TCP DNS dialer.
func newTunnelResolver(addrs []netip.Addr, dial func(context.Context, netip.AddrPort) (net.Conn, error)) *net.Resolver {
	dns := slices.Clone(addrs)
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var last error
		for _, ip := range dns {
			c, err := dial(ctx, netip.AddrPortFrom(ip, 53))
			if err == nil {
				return c, nil
			}
			last = err
		}
		if last == nil {
			last = errors.New("no tunnel DNS servers")
		}
		return nil, last
	}}
}

func (t *Tunnel) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, errors.New("AWG proxy supports TCP only")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return t.vt.Tnet.DialContext(ctx, network, addr)
	}
	ips, err := t.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var last error
	for _, ip := range ips {
		c, e := t.vt.Tnet.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if e == nil {
			return c, nil
		}
		last = e
	}
	if last == nil {
		last = errors.New("DNS returned no addresses")
	}
	return nil, last
}

func (t *Tunnel) Close() { t.vt.Dev.Close() }

// HasHandshake reports only whether the single peer has completed a handshake.
// UAPI contains secrets; no field other than the timestamp leaves this method.
func (t *Tunnel) HasHandshake(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	type result struct {
		handshook bool
		err       error
	}
	done := make(chan result, 1)
	go func() {
		response, err := t.vt.Dev.IpcGet()
		if err != nil {
			done <- result{err: errors.New("AWG handshake status unavailable")}
			return
		}
		ok, err := parseHandshake(response)
		done <- result{ok, err}
	}()
	select {
	case r := <-done:
		return r.handshook, r.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func parseHandshake(response string) (bool, error) {
	found := false
	var seconds int64
	for _, field := range strings.Split(response, "\n") {
		if value, ok := strings.CutPrefix(field, "last_handshake_time_sec="); ok {
			if found {
				return false, errors.New("ambiguous AWG handshake status")
			}
			var err error
			seconds, err = strconv.ParseInt(value, 10, 64)
			if err != nil || seconds < 0 {
				return false, errors.New("invalid AWG handshake status")
			}
			found = true
		}
	}
	if !found {
		return false, errors.New("AWG handshake status unavailable")
	}
	return seconds > 0, nil
}
