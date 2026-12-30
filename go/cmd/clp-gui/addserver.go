package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/ssh"

	"proxai/internal/proxy"
	"proxai/internal/serversetup"
)

// The Add server sheet: Connect, Trust, Set up, Done.

// Probe is the Trust step: the server's host key, and whether it differs
// from the one saved for the same server.
type Probe struct {
	Addr        string             `json:"addr"`
	HostKey     string             `json:"hostKey"`
	Fingerprint string             `json:"fingerprint"`
	KeyType     string             `json:"keyType"`
	Changed     bool               `json:"changed"`
	Previous    string             `json:"previous"` // fingerprint saved before
	KnownAs     string             `json:"knownAs"`  // the saved server with this address
	Err         *serversetup.Error `json:"err"`
}

// ServerProbe connects without logging in, to show the host key. name is the
// server being set up again, "" for a new one.
func (g *GUI) ServerProbe(host string, port int, name string) *Probe {
	host = strings.TrimSpace(host)
	addr := serversetup.Addr(host, port)
	p := &Probe{Addr: addr}
	ctx := g.setup.Start()
	key, err := serversetup.ProbeHostKeyContext(ctx, addr)
	if err != nil {
		var se *serversetup.Error
		if !errors.As(err, &se) {
			se = &serversetup.Error{Code: serversetup.CodeUnreachable, Text: err.Error()}
		}
		p.Err = se
		return p
	}
	p.HostKey, p.Fingerprint, p.KeyType = proxy.HostKeyLine(key), ssh.FingerprintSHA256(key), key.Type()
	cfg := g.config()
	for _, n := range cfg.ServerNames() {
		s := cfg.Servers[n]
		if n != name && (!s.AppManaged() || s.Addr() != addr) {
			continue
		}
		p.KnownAs = n
		if prev, err := proxy.ParseHostKey(s.HostKey); err == nil && string(prev.Marshal()) != string(key.Marshal()) {
			p.Changed, p.Previous = true, ssh.FingerprintSHA256(prev)
		}
		break
	}
	return p
}

type SetupRequest struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	AWGPort  int    `json:"awgPort"` // 0 selects a free port automatically
	Login    string `json:"login"`
	Password string `json:"password"`
	HostKey  string `json:"hostKey"` // the one trusted at the Trust step
	Role     string `json:"role"`    // exit or relay
	Fail2ban bool   `json:"fail2ban"`
	Upgrades bool   `json:"upgrades"`
}

type SetupResult struct {
	Facts map[string]string  `json:"facts"`
	Name  string             `json:"name"` // suggested from the city
	Err   *serversetup.Error `json:"err"`
}

// ServerSetup logs in with the password and runs the setup script, emitting
// every line as a "setup" event. The session is released on Save or Cancel.
func (g *GUI) ServerSetup(req SetupRequest) *SetupResult {
	res := &SetupResult{}
	if req.AWGPort != 0 && (req.AWGPort < 1024 || req.AWGPort > 65535) {
		res.Err = &serversetup.Error{Code: serversetup.CodeBroken, Text: "AWG UDP port must be between 1024 and 65535, or 0 for automatic"}
		return res
	}
	ctx := g.setup.Start()
	failWith := func(err error) *SetupResult {
		var se *serversetup.Error
		if !errors.As(err, &se) {
			se = &serversetup.Error{Code: serversetup.CodeBroken, Text: err.Error()}
		}
		res.Err = se
		return res
	}
	g.awgLifecycle.Lock()
	defer g.awgLifecycle.Unlock()
	if ctx.Err() != nil {
		return failWith(&serversetup.Error{Code: serversetup.CodeCancelled, Text: "setup cancelled"})
	}
	g.releasePending()

	c, err := g.daemonClient()
	if err != nil {
		return failWith(err)
	}
	pub, err := c.Key()
	if err != nil {
		return failWith(fmt.Errorf("app key: %w", err))
	}
	key, err := proxy.ParseHostKey(req.HostKey)
	if err != nil {
		return failWith(err)
	}
	login := strings.TrimSpace(req.Login)
	if login == "" {
		login = "root"
	}
	t := serversetup.Target{Addr: serversetup.Addr(strings.TrimSpace(req.Host), req.Port), Login: login, Password: req.Password}
	client, err := serversetup.ConnectContext(ctx, t, key)
	if err != nil {
		return failWith(err)
	}
	keepClient := false
	defer func() {
		if !keepClient {
			client.Close()
		}
	}()
	opts := serversetup.Options{PubKey: pub, Role: req.Role, Fail2ban: req.Fail2ban, Upgrades: req.Upgrades}
	cfg := g.config()
	if exit := cfg.ExitName(); req.Role == "relay" && exit != "" && cfg.Servers[exit].AppManaged() {
		opts.ExitAddr = cfg.Servers[exit].Addr()
	}
	emit := func(ev serversetup.Event) {
		if g.app != nil {
			g.app.Event.Emit("setup", ev)
		}
	}
	facts, err := serversetup.Run(ctx, client, t, "setup", opts, emit)
	res.Facts = facts
	if err != nil {
		return failWith(err)
	}
	// Hold the trusted SSH session until Save. Provisioning only starts after
	// the daemon has verified and persisted the SSH server with its own key.
	awgOpts := g.awgSetupOptions
	if req.AWGPort != 0 {
		awgOpts.Port = req.AWGPort
	}
	awgOpts.ExpectedIP = facts["public_ip"]
	awgOpts.AppPublicKey = pub
	g.pendingAWG = &pendingAWGSetup{
		addr: t.Addr, hostKey: req.HostKey, close: client.Close, ctx: ctx,
		run: func(c *proxy.Client, profileName, server, expectedIdentity string) error {
			return provisionAndSaveAWG(ctx, client, t, strings.TrimSpace(req.Host), awgOpts, c, profileName, server, expectedIdentity, emit)
		},
	}
	if ctx.Err() != nil {
		g.releasePending()
		keepClient = true // releasePending already closed this client
		return failWith(&serversetup.Error{Code: serversetup.CodeCancelled, Text: "setup cancelled"})
	}
	keepClient = true
	res.Name = g.SuggestName(facts["city"])
	return res
}

// A privileged connection is kept only until the wizard is saved or cancelled.
type pendingAWGSetup struct {
	addr, hostKey string
	ctx           context.Context
	close         func() error
	run           func(c *proxy.Client, profileName, server, expectedIdentity string) error
}

func provisionAndSaveAWG(ctx context.Context, client *ssh.Client, target serversetup.Target, host string, opts serversetup.AWGOptions, c *proxy.Client, profileName, server, expectedIdentity string, emit func(serversetup.Event)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var ip, id string
	var port int
	var proof serversetup.AWGCleanupProof
	opts.ObservedIP, opts.ServiceID, opts.AssignedPort, opts.CleanupProof = &ip, &id, &port, &proof
	profile, err := serversetup.ProvisionAWG(ctx, client, target, host, opts, emit)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, serversetup.RemoveProvisionedAWG(client, target, id, port, proof))
	}
	if err := c.AddManagedAWGIfAbsent(profileName, server, ip, string(profile), expectedIdentity); err != nil {
		if errors.Is(err, proxy.ErrManagedAWGExists) || errors.Is(err, proxy.ErrManagedAWGTargetChanged) {
			cleanupErr := serversetup.RemoveProvisionedAWG(client, target, id, port, proof)
			if cleanupErr != nil {
				return errors.Join(err, cleanupErr)
			}
			return err
		}
		// A response can fail after the daemon persisted the profile: do not
		// tear down a possibly active tunnel on an uncertain outcome.
		return fmt.Errorf("could not confirm AWG profile save; remote service proxai-awg-%s retained; check local profile before retrying: %w", id, err)
	}
	return nil
}

// ServerCancel stops setup and releases the pending SSH connection. A server
// already saved by ServerSave is intentionally not removed.
func (g *GUI) ServerCancel() {
	g.setup.Cancel()
	if g.awgLifecycle.TryLock() {
		defer g.awgLifecycle.Unlock()
		g.releasePending()
		return
	}
	// An in-flight operation owns the connection. Cancellation must return to
	// the UI immediately. Release only the cancelled generation when it ends.
	go func() {
		g.awgLifecycle.Lock()
		defer g.awgLifecycle.Unlock()
		if p := g.pendingAWG; p != nil && p.ctx != nil && p.ctx.Err() != nil {
			g.releasePending()
		}
	}()
}
func (g *GUI) releasePending() {
	if pending := g.pendingAWG; pending != nil {
		g.pendingAWG = nil
		pending.close()
	}
}

// PasteCommand is the console command for a server set up without a password.
func (g *GUI) PasteCommand(role string) (string, error) {
	c, err := g.daemonClient()
	if err != nil {
		return "", err
	}
	pub, err := c.Key()
	if err != nil {
		return "", err
	}
	opts := serversetup.Options{PubKey: pub, Role: role}
	cfg := g.config()
	if exit := cfg.ExitName(); role == "relay" && exit != "" && cfg.Servers[exit].AppManaged() {
		opts.ExitAddr = cfg.Servers[exit].Addr()
	}
	return serversetup.PasteCommand(opts), nil
}

// SuggestName turns a city into a free server name: "Den Haag" → "den-haag".
func (g *GUI) SuggestName(city string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(city) {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteRune('-')
			}
		}
	}
	base := strings.Trim(b.String(), "-")
	if proxy.ValidServerName(base) != nil {
		base = "server"
	}
	cfg := g.config()
	name := base
	for i := 2; ; i++ {
		if _, taken := cfg.Servers[name]; !taken && cfg.FindRoute(name) == nil {
			return name
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
}

type SaveRequest struct {
	Name       string `json:"name"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	HostKey    string `json:"hostKey"`
	Role       string `json:"role"`
	City       string `json:"city"`
	Country    string `json:"country"`
	ExpectedIP string `json:"expectedIp"`
	MakeExit   bool   `json:"makeExit"`
}

type SaveResult struct {
	Check        *proxy.ServerCheck `json:"check"`
	Error        string             `json:"error"`
	First        bool               `json:"first"` // the first route: Connect now turns the proxy on
	AWGPreserved bool               `json:"awgPreserved"`
	AWGReady     bool               `json:"awgReady"`
	AWGWarning   string             `json:"awgWarning"`
}

// ServerSave hands the server to the daemon, which logs in with the app key,
// checks it and saves it.
func (g *GUI) ServerSave(req SaveRequest) *SaveResult {
	g.awgLifecycle.Lock()
	defer g.awgLifecycle.Unlock()
	res := &SaveResult{}
	c, err := g.daemonClient()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	existingCfg := g.config()
	before := len(existingCfg.Routes)
	profileName := strings.TrimSpace(req.Name)
	preserveAWG := serversetup.ExistingAWG(existingCfg, profileName, serversetup.Addr(strings.TrimSpace(req.Host), req.Port))
	res.AWGPreserved = preserveAWG
	isExit := req.Role == "exit"
	srv := proxy.Server{Host: strings.TrimSpace(req.Host), HostKey: req.HostKey, ExitServer: &isExit,
		City: strings.TrimSpace(req.City), Country: strings.ToUpper(strings.TrimSpace(req.Country))}
	if req.Port != 0 && req.Port != 22 {
		srv.Port = req.Port
	}
	if isExit {
		srv.ExpectedIP = req.ExpectedIP
	}
	check, err := c.AddServer(strings.TrimSpace(req.Name), srv, req.MakeExit && isExit)
	res.Check = check
	if err != nil {
		res.Error = err.Error()
		return res
	}
	persisted, loadErr := proxy.LoadConfig(configPath())
	var expectedIdentity string
	if loadErr == nil {
		if current, ok := persisted.Servers[strings.TrimSpace(req.Name)]; ok && current.AppManaged() && current.Addr() == srv.Addr() && current.HostKey == srv.HostKey && current.IsExit() == srv.IsExit() && (srv.ExpectedIP == "" || current.ExpectedIP == srv.ExpectedIP) {
			expectedIdentity = proxy.ManagedAWGTargetIdentity(current)
			preserveAWG = preserveAWG || serversetup.ExistingAWG(persisted, profileName, srv.Addr())
			res.AWGPreserved = preserveAWG
		}
	}

	// SSH is already persisted. AWG is an optional additional route, never
	// a reason to report the server save as failed.
	if pending := g.pendingAWG; pending != nil {
		g.pendingAWG = nil
		defer pending.close()
		if preserveAWG {
			// Reconfiguring SSH must not rotate a saved AWG peer or replace its profile.
		} else if expectedIdentity == "" {
			res.AWGWarning = "Server configuration changed; optional AWG skipped"
		} else if pending.ctx != nil && pending.ctx.Err() != nil {
			res.AWGWarning = "AWG setup cancelled"
		} else if pending.addr != serversetup.Addr(strings.TrimSpace(req.Host), req.Port) || pending.hostKey != req.HostKey {
			res.AWGWarning = "AWG setup belongs to a different server; set it up again"
		} else if err := pending.run(c, profileName, strings.TrimSpace(req.Name), expectedIdentity); err != nil {
			if err == proxy.ErrManagedAWGExists {
				res.AWGPreserved = true
			} else {
				res.AWGWarning = err.Error()
			}
		} else {
			res.AWGReady = true
		}
	}
	g.mu.Lock()
	if g.serverChecks == nil {
		g.serverChecks = map[string]serverCheck{}
	}
	g.serverChecks[req.Name] = serverCheck{check, time.Now()}
	g.mu.Unlock()
	res.First = before == 0 && len(g.config().Routes) > 0
	if g.app != nil {
		g.refresh()
	}
	return res
}
