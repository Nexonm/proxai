package proxy

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-ini/ini"
	"proxai/internal/awg"
)

func awgPath(name string) string { return filepath.Join(filepath.Dir(KeyPath()), "awg", name+".conf") }

var errAWGInUse = errors.New("AWG profile already in use; check skipped")
var awgLeases struct {
	sync.Mutex
	active map[string]chan struct{}
}

// A second tunnel with the same peer can roam the original's endpoint.
// A check never competes with a live chain; actual connects may wait for a
// short-lived check to finish, but remain bounded and cancellable.
func acquireAWG(ctx context.Context, identity string, wait bool) (func(), error) {
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		awgLeases.Lock()
		if awgLeases.active == nil {
			awgLeases.active = map[string]chan struct{}{}
		}
		done := awgLeases.active[identity]
		if done == nil {
			done = make(chan struct{})
			awgLeases.active[identity] = done
			awgLeases.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() { awgLeases.Lock(); delete(awgLeases.active, identity); close(done); awgLeases.Unlock() })
			}, nil
		}
		awgLeases.Unlock()
		if !wait {
			return nil, errAWGInUse
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

// WireGuard identifies the client by its public key, not profile name.
// Derive that identity from the same INI representation Open accepts.
// Never log the input, private key, or derived identity. Using the local
// public key alone conservatively excludes even aliases on different peers.
func awgLeaseIdentity(data []byte) (string, error) {
	if len(data) > 65536 {
		return "", errors.New("AWG profile too large")
	}
	f, err := ini.LoadSources(ini.LoadOptions{Insensitive: true, AllowShadows: true, AllowNonUniqueSections: true}, data)
	if err != nil {
		return "", errors.New("invalid AWG profile")
	}
	sections, err := f.SectionsByName("Interface")
	if err != nil || len(sections) != 1 {
		return "", errors.New("invalid AWG interface")
	}
	key, err := sections[0].GetKey("PrivateKey")
	if err != nil || len(key.ValueWithShadows()) != 1 {
		return "", errors.New("invalid AWG client identity")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key.Value()))
	if err != nil {
		return "", errors.New("invalid AWG client identity")
	}
	defer clear(raw)
	private, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return "", errors.New("invalid AWG client identity")
	}
	return string(private.PublicKey().Bytes()), nil
}

func openAWG(ctx context.Context, name string, wait bool) (*chain, error) {
	if err := ValidServerName(name); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(awgPath(name))
	if err != nil {
		return nil, fmt.Errorf("AWG profile unavailable: %w", err)
	}
	identity, err := awgLeaseIdentity(data)
	if err != nil {
		return nil, err
	}
	leaseCtx, cancel := context.WithTimeout(ctx, 4*probeTimeout)
	defer cancel()
	release, err := acquireAWG(leaseCtx, identity, wait)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, errAWGInUse
		}
		return nil, err
	}
	t, err := awg.Open(data)
	if err != nil {
		release()
		return nil, err
	}
	return &chain{awg: t, done: make(chan struct{}), awgRelease: release}, nil
}

// AWG has no connection handshake that proves reachability; require the
// expected exit IP before treating the route as available.
func dialAWG(cfg *Config, r *Route) (*chain, error) {
	return dialAWGContext(context.Background(), cfg, r)
}

func dialAWGContext(ctx context.Context, cfg *Config, r *Route) (*chain, error) {
	return dialAWGWithLease(ctx, cfg, r, true)
}

func dialAWGWithLease(ctx context.Context, cfg *Config, r *Route, wait bool) (*chain, error) {
	ch, err := openAWG(ctx, r.AWG, wait)
	if err != nil {
		return nil, err
	}
	name, exit := cfg.Exit(r)
	_, err = verifyForwarding(ctx, TransportVia(ch.DialContext), name, exit.ExpectedIP)
	if err != nil {
		ch.Close()
		return nil, fmt.Errorf("AWG: %w", err)
	}
	return ch, nil
}
func checkAWG(cfg *Config, r *Route) CheckResult {
	result := CheckResult{Route: r.Name}
	start := time.Now()
	ch, err := dialAWGWithLease(context.Background(), cfg, r, false)
	if err != nil {
		result.Error = err.Error()
		result.Skipped = errors.Is(err, errAWGInUse)
		return result
	}
	defer ch.Close()
	result.ConnectMs = time.Since(start).Milliseconds()
	name, exit := cfg.Exit(r)
	rt := TransportVia(ch.DialContext)
	result.Exit = ProbeExit(rt, name, exit.ExpectedIP)
	result.probeAPIs(cfg, rt)
	result.PingMs = result.API.LatencyMs
	result.OK = result.Exit.OK
	return result
}

func (d *Daemon) addAWG(name string, data []byte) error { return d.addAWGForServer(name, data, "", "") }

// ErrManagedAWGExists means create-only was definitively refused, before
// any profile/config update. Other failures may be ambiguous to the caller.
var ErrManagedAWGExists = errors.New("managed AWG profile already exists")
var ErrManagedAWGTargetChanged = errors.New("managed AWG target changed")

func (d *Daemon) addAWGForServer(name string, data []byte, server, expectedIP string) error {
	return d.addAWGForServerMode(name, data, server, expectedIP, false, "")
}

func normalizedAWGAddr(addr string) string {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(h); ip != nil {
		h = ip.String()
	} else {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
	}
	return net.JoinHostPort(h, p)
}

// ManagedAWGTargetIdentity binds a remote provisioning result to its saved
// server, without logging or sending its raw host key. Role changes and
// expected exit IP changes invalidate the result as well as address/key changes.
func ManagedAWGTargetIdentity(s Server) string {
	if !s.AppManaged() {
		return ""
	}
	key, err := ParseHostKey(s.HostKey)
	if err != nil {
		return ""
	}
	addr := normalizedAWGAddr(s.Addr())
	if addr == "" {
		return ""
	}
	expected := s.ExpectedIP
	if ip := net.ParseIP(expected); ip != nil {
		expected = ip.String()
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%t\x00%s", addr, key.Marshal(), s.IsExit(), expected)
	return hex.EncodeToString(h.Sum(nil))
}

// HasAWGForTarget recognizes disabled profiles, address aliases, and manual
// profiles inferred by the config to belong to its currently selected exit.
// This is intentionally conservative: the remote peer of a manual import is
// otherwise not known. No profile contents are read or disclosed.
func HasAWGForTarget(cfg *Config, name, addr string) bool {
	if _, ok := cfg.AWGProfiles[name]; ok {
		return true
	}
	sameAddr := func(owner string) bool {
		if owner == name {
			return true
		}
		s, ok := cfg.Servers[owner]
		a := normalizedAWGAddr(addr)
		return ok && s.AppManaged() && a != "" && normalizedAWGAddr(s.Addr()) == a
	}
	for profile := range cfg.AWGProfiles {
		owner := cfg.AWGServers[profile]
		if owner == "" {
			owner = cfg.ExitName()
		}
		if owner != "" && sameAddr(owner) {
			return true
		}
	}
	// Draft fixtures or legacy snapshots may omit AWGProfiles; preserve an
	// explicit association even then.
	for _, owner := range cfg.AWGServers {
		if sameAddr(owner) {
			return true
		}
	}
	return false
}

func (d *Daemon) addAWGForServerMode(name string, data []byte, server, expectedIP string, createOnly bool, expectedIdentity string) error {
	if err := ValidServerName(name); err != nil {
		return err
	}
	d.edit.Lock()
	defer d.edit.Unlock()
	cfg, err := LoadConfig(d.CfgPath)
	if err != nil {
		return err
	}
	if createOnly {
		current, ok := cfg.Servers[server]
		if !ok || expectedIdentity == "" || ManagedAWGTargetIdentity(current) != expectedIdentity {
			return ErrManagedAWGTargetChanged
		}
	}
	if server != "" {
		if _, ok := cfg.Servers[server]; !ok {
			return errors.New("AWG server not found")
		}
	} else if cfg.ExitName() == "" {
		return errors.New("add an exit server with its expected IP first")
	}
	if createOnly {
		if _, ok := cfg.AWGProfiles[name]; ok {
			return ErrManagedAWGExists
		}
		if HasAWGForTarget(cfg, server, cfg.Servers[server].Addr()) {
			return ErrManagedAWGExists
		}
		if _, err := os.Lstat(awgPath(name)); err == nil {
			return ErrManagedAWGExists
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if len(data) == 0 || len(data) > 65536 {
		return errors.New("AWG configuration must be at most 64 KiB")
	}
	// Validation opens a userspace device; no secrets are logged. In create-only
	// mode conflicts are rejected before even creating the candidate device.
	tun, err := awg.Open(data)
	if err != nil {
		return err
	}
	tun.Close()
	oldEnabled, replacing := cfg.AWGProfiles[name]
	if replacing && (server == "" || cfg.AWGServers[name] != server) {
		return errors.New("AWG profile already exists")
	}
	draft := cfg.Draft()
	if draft.AWGProfiles == nil {
		draft.AWGProfiles = map[string]bool{}
	}
	draft.AWGProfiles[name] = server != "" && server == cfg.ExitName()
	if replacing {
		draft.AWGProfiles[name] = oldEnabled
	}
	if server != "" {
		if draft.AWGServers == nil {
			draft.AWGServers = map[string]string{}
		}
		draft.AWGServers[name] = server
		if net.ParseIP(expectedIP) == nil {
			return errors.New("managed AWG requires its verified exit IP")
		}
		if draft.AWGExitIPs == nil {
			draft.AWGExitIPs = map[string]string{}
		}
		draft.AWGExitIPs[name] = expectedIP
	}
	next, err := draft.Revalidate()
	if err != nil {
		return err
	}
	path := awgPath(name)
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	var old []byte
	if replacing {
		old, err = os.ReadFile(path)
		if err != nil {
			return err
		}
	} else if _, err = os.Lstat(path); err == nil {
		if createOnly {
			return ErrManagedAWGExists
		}
		return errors.New("AWG profile file already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".awg-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if createOnly {
		// Link installs the staged file only if the name is still absent. Rename
		// on Unix would overwrite a racing file, violating create-only semantics.
		if err = os.Link(tmpName, path); err != nil {
			if os.IsExist(err) {
				return ErrManagedAWGExists
			}
			return err
		}
	} else if err = os.Rename(tmpName, path); err != nil {
		return err
	}
	if err = d.writeConfig(next); err != nil {
		if replacing {
			_ = os.WriteFile(path, old, 0600)
		} else if createOnly {
			// Only undo the exact inode we installed. Never remove a replacement
			// made by another actor outside the daemon lock.
			staged, stageErr := os.Stat(tmpName)
			current, currentErr := os.Lstat(path)
			if stageErr == nil && currentErr == nil && os.SameFile(staged, current) {
				_ = os.Remove(path)
			}
		} else {
			_ = os.Remove(path)
		}
		return err
	}
	return d.applyConfig(next)
}
func (d *Daemon) removeAWG(name string) error {
	if err := ValidServerName(name); err != nil {
		return err
	}
	d.edit.Lock()
	defer d.edit.Unlock()
	cfg, err := LoadConfig(d.CfgPath)
	if err != nil {
		return err
	}
	if _, ok := cfg.AWGProfiles[name]; !ok {
		return errors.New("AWG profile not found")
	}
	draft := cfg.Draft()
	delete(draft.AWGProfiles, name)
	delete(draft.AWGServers, name)
	delete(draft.AWGExitIPs, name)
	next, err := draft.Revalidate()
	if err != nil {
		return err
	}
	if err = d.writeConfig(next); err != nil {
		return err
	}
	if err = d.applyConfig(next); err != nil {
		return err
	}
	return os.Remove(awgPath(name))
}
func (d *Daemon) awgHandlers(mux *http.ServeMux) {
	mux.HandleFunc("POST /awg/{name}", admin(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, 65537))
		if err == nil {
			err = d.addAWGForServer(r.PathValue("name"), data, r.URL.Query().Get("server"), r.URL.Query().Get("exitIp"))
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	}))
	mux.HandleFunc("POST /awg/{name}/create", admin(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, 65537))
		if err == nil {
			err = d.addAWGForServerMode(r.PathValue("name"), data, r.URL.Query().Get("server"), r.URL.Query().Get("exitIp"), true, r.URL.Query().Get("target"))
		}
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, ErrManagedAWGExists) || errors.Is(err, ErrManagedAWGTargetChanged) {
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
		}
	}))
	mux.HandleFunc("DELETE /awg/{name}", admin(func(w http.ResponseWriter, r *http.Request) {
		if err := d.removeAWG(r.PathValue("name")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	}))
}
func (c *Client) AddAWG(name, config string) error {
	body, status, err := c.send(context.Background(), http.MethodPost, "/awg/"+url.PathEscape(name), []byte(config))
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return errors.New(string(body))
	}
	return nil
}
func (c *Client) RemoveAWG(name string) error {
	body, status, err := c.send(context.Background(), http.MethodDelete, "/awg/"+url.PathEscape(name), nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return errors.New(string(body))
	}
	return nil
}

// AddManagedAWG saves an automatically provisioned profile for its server and enables it in Auto.
func (c *Client) AddManagedAWG(name, server, exitIP, config string) error {
	body, status, err := c.send(context.Background(), http.MethodPost, "/awg/"+url.PathEscape(name)+"?server="+url.QueryEscape(server)+"&exitIp="+url.QueryEscape(exitIP), []byte(config))
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return errors.New(string(body))
	}
	return nil
}

// AddManagedAWGIfAbsent is a create-only operation. A separate endpoint keeps
// older daemons from silently treating an unsupported request as replacement.
func (c *Client) AddManagedAWGIfAbsent(name, server, exitIP, config, expectedIdentity string) error {
	body, status, err := c.send(context.Background(), http.MethodPost, "/awg/"+url.PathEscape(name)+"/create?server="+url.QueryEscape(server)+"&exitIp="+url.QueryEscape(exitIP)+"&target="+url.QueryEscape(expectedIdentity), []byte(config))
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		switch strings.TrimSpace(string(body)) {
		case ErrManagedAWGExists.Error():
			return ErrManagedAWGExists
		case ErrManagedAWGTargetChanged.Error():
			return ErrManagedAWGTargetChanged
		}
	}
	if status != http.StatusOK {
		return fmt.Errorf("create-only AWG save not confirmed (HTTP %d): %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}
