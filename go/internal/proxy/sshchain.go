package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"proxai/internal/awg"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

const defaultConnectTimeout = 15 * time.Second

// ErrKeyRejected: an app-managed server no longer accepts the app key, e.g.
// it was reinstalled. Setting it up again with the password fixes it.
var ErrKeyRejected = errors.New("the server does not accept the app key, set it up again")

// ErrHostKeyChanged: an app-managed server shows another host key than the
// one pinned when it was added.
var ErrHostKeyChanged = errors.New("HOST KEY CHANGED")

// hostConfig is what `ssh -G <alias>` resolves for a Host block.
type hostConfig struct {
	alias          string
	addr           string
	user           string
	identityFiles  []string
	identitiesOnly bool
	knownHosts     []string
	strict         string
	aliveInterval  time.Duration
	aliveCount     int
	connectTimeout time.Duration

	// An app-managed server: the app key and the host key pinned at setup,
	// in place of IdentityFile and known_hosts.
	signer ssh.Signer
	pinned ssh.PublicKey
}

// appAliveInterval matches ClientAliveInterval 30 that server-setup.sh sets
// on the server: a dead link is noticed in under a minute from either side.
const appAliveInterval = 15 * time.Second

// resolveServer is the connection config of a server from routes.json: the
// app key for an app-managed one, ~/.ssh/config (ssh -G) otherwise.
func resolveServer(name string, s Server) (*hostConfig, error) {
	return resolveServerContext(context.Background(), name, s)
}

func resolveServerContext(ctx context.Context, name string, s Server) (*hostConfig, error) {
	if !s.AppManaged() {
		return resolveHostContext(ctx, name)
	}
	pinned, err := ParseHostKey(s.HostKey)
	if err != nil {
		return nil, fmt.Errorf("%s: hostKey: %w", name, err)
	}
	signer, err := AppSigner()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &hostConfig{
		alias: name, addr: s.Addr(), user: s.Login(),
		signer: signer, pinned: pinned,
		aliveInterval: appAliveInterval, aliveCount: 3, connectTimeout: defaultConnectTimeout,
	}, nil
}

// resolveHost asks the system ssh to evaluate ~/.ssh/config (Include, Match,
// defaults) so the Go client sees exactly what `ssh <alias>` would use.
// ProxyJump from ssh config is ignored: hops come from routes.json.
func resolveHost(alias string) (*hostConfig, error) {
	return resolveHostContext(context.Background(), alias)
}

func resolveHostContext(ctx context.Context, alias string) (*hostConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, defaultConnectTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ssh", "-G", "--", alias).Output()
	if err != nil {
		return nil, fmt.Errorf("ssh -G %s: %w", alias, err)
	}
	home, _ := os.UserHomeDir()
	expand := func(p string) string {
		if strings.HasPrefix(p, "~/") {
			return filepath.Join(home, p[2:])
		}
		return p
	}
	h := &hostConfig{alias: alias, connectTimeout: defaultConnectTimeout, aliveCount: 3}
	var hostname, port string
	for _, line := range strings.Split(string(out), "\n") {
		key, val, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch key {
		case "hostname":
			hostname = val
		case "port":
			port = val
		case "user":
			h.user = val
		case "identityfile":
			h.identityFiles = append(h.identityFiles, expand(val))
		case "identitiesonly":
			h.identitiesOnly = val == "yes"
		case "userknownhostsfile":
			for _, f := range strings.Fields(val) {
				h.knownHosts = append(h.knownHosts, expand(f))
			}
		case "stricthostkeychecking":
			h.strict = val
		case "serveraliveinterval":
			if n, err := strconv.Atoi(val); err == nil {
				h.aliveInterval = time.Duration(n) * time.Second
			}
		case "serveralivecountmax":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				h.aliveCount = n
			}
		case "connecttimeout":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				h.connectTimeout = time.Duration(n) * time.Second
			}
		}
	}
	// Without a Host block ssh echoes the alias back as hostname.
	if hostname == alias && net.ParseIP(alias) == nil && !strings.Contains(alias, ".") {
		return nil, fmt.Errorf("%s: no \"Host %s\" block in ~/.ssh/config", alias, alias)
	}
	h.addr = net.JoinHostPort(hostname, port)
	return h, nil
}

// authMethods loads IdentityFile keys and, when an agent is running, its keys
// (only those matching the identity files if IdentitiesOnly is set).
// The returned func closes the agent connection once the handshake is done.
func authMethods(h *hostConfig) ([]ssh.AuthMethod, func(), error) {
	return authMethodsContext(context.Background(), h)
}

func authMethodsContext(ctx context.Context, h *hostConfig) ([]ssh.AuthMethod, func(), error) {
	if h.signer != nil {
		return []ssh.AuthMethod{ssh.PublicKeys(h.signer)}, func() {}, nil
	}
	var signers []ssh.Signer
	var encrypted []string
	allowed := map[string]bool{}
	for _, f := range h.identityFiles {
		if pub, err := os.ReadFile(f + ".pub"); err == nil {
			if k, _, _, _, err := ssh.ParseAuthorizedKey(pub); err == nil {
				allowed[string(k.Marshal())] = true
			}
		}
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		s, err := ssh.ParsePrivateKey(data)
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			encrypted = append(encrypted, f)
			continue
		}
		if err != nil {
			continue
		}
		allowed[string(s.PublicKey().Marshal())] = true
		signers = append(signers, s)
	}

	done := func() {}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := (&net.Dialer{Timeout: defaultConnectTimeout}).DialContext(ctx, "unix", sock); err == nil {
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			conn.SetDeadline(time.Now().Add(defaultConnectTimeout))
			done = func() { stop(); conn.Close() }
			agentSigners, _ := agent.NewClient(conn).Signers()
			for _, s := range agentSigners {
				if !h.identitiesOnly || allowed[string(s.PublicKey().Marshal())] {
					signers = append(signers, s)
				}
			}
		}
	}
	if len(signers) == 0 {
		done()
		if len(encrypted) > 0 {
			return nil, nil, fmt.Errorf("%s: key %s is passphrase-protected, add it to ssh-agent (ssh-add)", h.alias, strings.Join(encrypted, ", "))
		}
		return nil, nil, fmt.Errorf("%s: no usable SSH key (IdentityFile %s)", h.alias, strings.Join(h.identityFiles, ", "))
	}
	return []ssh.AuthMethod{ssh.PublicKeys(signers...)}, done, nil
}

// hostKeyCheck verifies against known_hosts. With StrictHostKeyChecking
// accept-new (or no) an unknown host is appended, like OpenSSH does.
func hostKeyCheck(h *hostConfig) (ssh.HostKeyCallback, []string, error) {
	if h.pinned != nil {
		want := h.pinned.Marshal()
		cb := func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if !bytes.Equal(key.Marshal(), want) {
				return fmt.Errorf("%s: %w: the server now shows %s, the app saved %s when it was added. "+
					"After a reinstall set the server up again; otherwise someone may be between you and the server",
					h.alias, ErrHostKeyChanged, ssh.FingerprintSHA256(key), ssh.FingerprintSHA256(h.pinned))
			}
			return nil
		}
		return cb, keyAlgorithms(h.pinned), nil
	}
	var existing []string
	for _, f := range h.knownHosts {
		if _, err := os.Stat(f); err == nil {
			existing = append(existing, f)
		}
	}
	base := func(string, net.Addr, ssh.PublicKey) error { return &knownhosts.KeyError{} }
	if len(existing) > 0 {
		var err error
		if base, err = knownhosts.New(existing...); err != nil {
			return nil, nil, fmt.Errorf("%s: known_hosts: %w", h.alias, err)
		}
	}
	acceptNew := h.strict == "accept-new" || h.strict == "no" || h.strict == "false"

	cb := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := base(hostname, remote, key)
		var ke *knownhosts.KeyError
		if !errors.As(err, &ke) {
			return err
		}
		if len(ke.Want) > 0 {
			return fmt.Errorf("%s: HOST KEY MISMATCH for %s, check known_hosts", h.alias, hostname)
		}
		if !acceptNew || len(h.knownHosts) == 0 {
			return fmt.Errorf("%s: unknown host key for %s, run `ssh %s` once to accept it", h.alias, hostname, h.alias)
		}
		f, ferr := os.OpenFile(h.knownHosts[0], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if ferr != nil {
			return ferr
		}
		defer f.Close()
		_, ferr = fmt.Fprintln(f, knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key))
		return ferr
	}

	// Offer the key types already in known_hosts first, otherwise Go may pick
	// another algorithm and report a mismatch for a host that is known.
	var algos []string
	var ke *knownhosts.KeyError
	if err := base(h.addr, tcpAddr(h.addr), probeKey{}); errors.As(err, &ke) {
		for _, w := range ke.Want {
			algos = append(algos, keyAlgorithms(w.Key)...)
		}
	}
	return cb, algos, nil
}

// keyAlgorithms are the host key algorithms that produce this key; RSA keys
// sign with SHA-2 on any server from the last ten years.
func keyAlgorithms(key ssh.PublicKey) []string {
	if t := key.Type(); t != ssh.KeyAlgoRSA {
		return []string{t}
	}
	return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
}

func tcpAddr(hostport string) net.Addr {
	host, port, _ := net.SplitHostPort(hostport)
	p, _ := strconv.Atoi(port)
	return &net.TCPAddr{IP: net.ParseIP(host), Port: p}
}

// probeKey never matches, so knownhosts reports which keys it expects.
type probeKey struct{}

func (probeKey) Type() string                        { return "probe" }
func (probeKey) Marshal() []byte                     { return []byte("probe") }
func (probeKey) Verify([]byte, *ssh.Signature) error { return errors.New("probe key") }

// chain is an established SSH connection through all hops of a route.
type chain struct {
	awg         *awg.Tunnel
	awgRelease  func()
	done        chan struct{}
	closeOnce   sync.Once
	clients     []*ssh.Client
	exit        *hostConfig
	pingMu      sync.Mutex
	pingPending *pingFlight
}

func (c *chain) client() *ssh.Client { return c.clients[len(c.clients)-1] }

func (c *chain) Close() {
	if c.awg != nil {
		c.closeOnce.Do(func() {
			c.awg.Close()
			if c.awgRelease != nil {
				c.awgRelease()
			}
			close(c.done)
		})
		return
	}
	for i := len(c.clients) - 1; i >= 0; i-- {
		c.clients[i].Close()
	}
}

func (c *chain) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if c.awg != nil {
		return c.awg.DialContext(ctx, network, addr)
	}
	return c.client().DialContext(ctx, network, addr)
}
func (c *chain) Wait() {
	if c.awg != nil {
		<-c.done
		return
	}
	c.client().Wait()
}

// dialChain connects hop by hop: each next hop is reached through a
// direct-tcpip channel of the previous one, the same as ProxyJump.
func dialChain(cfg *Config, hops []string) (*chain, error) {
	return dialChainContext(context.Background(), cfg, hops)
}

func dialChainContext(ctx context.Context, cfg *Config, hops []string) (*chain, error) {
	hosts, err := resolveHopsContext(ctx, cfg, hops)
	if err != nil {
		return nil, err
	}
	return dialHostsContext(ctx, hosts)
}

// resolveHops reads every hop's connection config (ssh -G for the servers
// from ~/.ssh/config) before any network.
func resolveHops(cfg *Config, hops []string) ([]*hostConfig, error) {
	return resolveHopsContext(context.Background(), cfg, hops)
}

func resolveHopsContext(ctx context.Context, cfg *Config, hops []string) ([]*hostConfig, error) {
	var hosts []*hostConfig
	for _, alias := range hops {
		s, ok := cfg.Servers[alias]
		if !ok {
			return nil, fmt.Errorf("unknown server %q", alias)
		}
		h, err := resolveServerContext(ctx, alias, s)
		if err != nil {
			return nil, err
		}
		hosts = append(hosts, h)
	}
	return hosts, nil
}

func dialHosts(hosts []*hostConfig) (*chain, error) {
	return dialHostsContext(context.Background(), hosts)
}

func dialHostsContext(ctx context.Context, hosts []*hostConfig) (*chain, error) {
	ch := &chain{}
	for _, h := range hosts {
		client, err := dialHopContext(ctx, ch, h)
		if err != nil {
			ch.Close()
			return nil, err
		}
		ch.clients = append(ch.clients, client)
		ch.exit = h
	}
	return ch, nil
}

// ping is the round trip from this Mac to the exit server through every hop:
// a keepalive request on the last hop, whose connection runs inside the
// previous hops. The median of n tries.
func (c *chain) ping(n int) (time.Duration, error) {
	if c.awg != nil {
		return 0, errors.New("AWG latency unavailable")
	}
	rtts := make([]time.Duration, 0, n)
	for range n {
		start := time.Now()
		if err := c.pingOnce(); err != nil {
			return 0, err
		}
		rtts = append(rtts, time.Since(start))
	}
	slices.Sort(rtts)
	return rtts[len(rtts)/2], nil
}

type pingFlight struct {
	done chan struct{}
	err  error // published by closing done
}

// A timed-out SSH request may remain in flight until the transport closes;
// refuse overlapping samples instead of accumulating waiters or measuring
// the remainder of an older request as if it were a new RTT.
func (c *chain) pingOnce() error {
	c.pingMu.Lock()
	if flight := c.pingPending; flight != nil {
		select {
		case <-flight.done:
		default:
			c.pingMu.Unlock()
			return context.DeadlineExceeded
		}
	}
	flight := &pingFlight{done: make(chan struct{})}
	c.pingPending = flight
	c.pingMu.Unlock()
	go func() {
		_, _, flight.err = c.client().SendRequest("keepalive@openssh.com", true, nil)
		close(flight.done)
	}()
	timer := time.NewTimer(probeTimeout)
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.err
	case <-timer.C:
		return context.DeadlineExceeded
	}
}

func dialHop(ch *chain, h *hostConfig) (*ssh.Client, error) {
	return dialHopContext(context.Background(), ch, h)
}

func dialHopContext(ctx context.Context, ch *chain, h *hostConfig) (*ssh.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, h.connectTimeout)
	defer cancel()
	auth, authDone, err := authMethodsContext(ctx, h)
	if err != nil {
		return nil, err
	}
	defer authDone()
	hostKey, algos, err := hostKeyCheck(h)
	if err != nil {
		return nil, err
	}

	var conn net.Conn
	if len(ch.clients) == 0 {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", h.addr)
	} else {
		conn, err = ch.client().DialContext(ctx, "tcp", h.addr)
	}
	if err != nil {
		return nil, fmt.Errorf("%s (%s): %w", h.alias, h.addr, err)
	}
	client, err := sshHandshake(ctx, conn, h.addr, &ssh.ClientConfig{
		User:              h.user,
		Auth:              auth,
		HostKeyCallback:   hostKey,
		HostKeyAlgorithms: algos,
		Timeout:           h.connectTimeout,
	})
	if err != nil {
		conn.Close()
		if h.signer != nil && strings.Contains(err.Error(), "unable to authenticate") {
			return nil, fmt.Errorf("%s (%s): %w", h.alias, h.addr, ErrKeyRejected)
		}
		return nil, fmt.Errorf("%s (%s): %w", h.alias, h.addr, err)
	}
	return client, nil
}

// A forwarded SSH channel does not implement SetDeadline. Closing whichever
// transport is being negotiated bounds both the initial and nested handshake.
func sshHandshake(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if !stop() || ctx.Err() != nil {
		conn.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// keepalive mirrors ServerAliveInterval/CountMax: it closes the client after
// `count` unanswered keepalives, which makes client.Wait() return.
func keepalive(client *ssh.Client, every time.Duration, count int) {
	if every <= 0 {
		every = 30 * time.Second
	}
	misses := 0
	t := time.NewTicker(every)
	defer t.Stop()
	for range t.C {
		reply := make(chan error, 1)
		go func() {
			_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
			reply <- err
		}()
		select {
		case err := <-reply:
			if err != nil {
				return // connection already closed
			}
			misses = 0
		case <-time.After(every):
			misses++
			if misses >= count {
				client.Close()
				return
			}
		}
	}
}
