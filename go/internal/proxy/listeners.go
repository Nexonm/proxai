package proxy

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"time"
)

const handshakeTimeout = 30 * time.Second

// ServeSOCKS is a SOCKS5 server (no auth, CONNECT only), the same subset
// `ssh -D` provides. Names are resolved on the exit server.
func ServeSOCKS(ln net.Listener, dial DialFunc) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go handleSOCKS(c, dial)
	}
}

func handleSOCKS(c net.Conn, dial DialFunc) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(handshakeTimeout))
	r := bufio.NewReader(c)

	hdr := make([]byte, 2)
	if _, err := io.ReadFull(r, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(r, methods); err != nil {
		return
	}
	noAuth := false
	for _, m := range methods {
		noAuth = noAuth || m == 0
	}
	if !noAuth {
		c.Write([]byte{5, 0xff})
		return
	}
	c.Write([]byte{5, 0})

	req := make([]byte, 4) // ver, cmd, rsv, atyp
	if _, err := io.ReadFull(r, req); err != nil || req[0] != 5 {
		return
	}
	var host string
	switch req[3] {
	case 1, 4:
		ip := make([]byte, map[byte]int{1: 4, 4: 16}[req[3]])
		if _, err := io.ReadFull(r, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 3:
		n, err := r.ReadByte()
		if err != nil {
			return
		}
		name := make([]byte, n)
		if _, err := io.ReadFull(r, name); err != nil {
			return
		}
		host = string(name)
	default:
		socksReply(c, 8) // address type not supported
		return
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(r, port); err != nil {
		return
	}
	if req[1] != 1 {
		socksReply(c, 7) // command not supported
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	up, err := dial(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port)))))
	if err != nil {
		socksReply(c, 1)
		return
	}
	socksReply(c, 0)
	c.SetDeadline(time.Time{})
	pipe(c, r, up)
}

func socksReply(c net.Conn, code byte) {
	c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
}

// NewHTTPProxy is an HTTP proxy (CONNECT and absolute-URI requests) that dials
// through the tunnel directly, without going through the SOCKS listener.
func NewHTTPProxy(dial DialFunc) *http.Server {
	rp := &httputil.ReverseProxy{
		Rewrite:   func(*httputil.ProxyRequest) {}, // proxy requests already carry the full URL
		Transport: &http.Transport{DialContext: dial, MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second},
		ErrorLog:  log.New(io.Discard, "", 0),
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			handleConnect(w, r, dial)
			return
		}
		if !r.URL.IsAbs() {
			http.Error(w, "claude-proxy: this is an HTTP proxy", http.StatusBadRequest)
			return
		}
		rp.ServeHTTP(w, r)
	})
	return &http.Server{Handler: h, ReadHeaderTimeout: handshakeTimeout, ErrorLog: log.New(io.Discard, "", 0)}
}

func handleConnect(w http.ResponseWriter, r *http.Request, dial DialFunc) {
	ctx, cancel := context.WithTimeout(r.Context(), handshakeTimeout)
	defer cancel()
	up, err := dial(ctx, "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	c, brw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		up.Close()
		return
	}
	c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	pipe(c, brw.Reader, up)
}

// pipe copies both ways and closes both ends when either side finishes.
// ponytail: no half-close, fine for HTTP/TLS; add CloseWrite if some protocol needs it.
func pipe(client net.Conn, clientR io.Reader, up net.Conn) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, clientR); done <- struct{}{} }()
	go func() { io.Copy(client, up); done <- struct{}{} }()
	<-done
	client.Close()
	up.Close()
}
