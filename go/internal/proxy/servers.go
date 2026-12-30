package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// Servers and config edits through the daemon. The daemon is the only writer
// of routes.json and the only reader of the app key; the GUI and the CLI set a
// server up over SSH with the password (internal/serversetup) and then hand
// the result here:
//
//	GET    /key                   app key, authorized_keys line
//	POST   /servers/{name}[?exit=1]  body Server: log in with the app key, check, save, apply
//	POST   /servers/{name}/check  ServerCheck of a saved server
//	DELETE /servers/{name}        remove the server and the custom routes through it
//	PUT    /config                body routes.json: validate, save, apply
//	POST   /check[?route=R…]      with a body: check the routes of that draft config, save nothing
//
// The calls that change something answer 403 unless the caller is root or an
// admin of the Mac (peerIsAdmin).

// ServerCheck is one server checked on its own: logged in with its key, an
// exit server also checked for its exit IP and the API, a relay for reaching
// the exit server in use.
type ServerCheck struct {
	Server         string     `json:"server"`
	OK             bool       `json:"ok"`
	PingMs         int64      `json:"pingMs,omitempty"`
	Error          string     `json:"error,omitempty"`
	KeyRejected    bool       `json:"keyRejected,omitempty"`
	HostKeyChanged bool       `json:"hostKeyChanged,omitempty"`
	Exit           *ExitCheck `json:"exit,omitempty"`
	API            *APICheck  `json:"api,omitempty"`
	Reaches        string     `json:"reaches,omitempty"` // relay: the exit server it reached
}

func (sc *ServerCheck) fail(err error) {
	sc.OK, sc.Error = false, err.Error()
	sc.KeyRejected = errors.Is(err, ErrKeyRejected)
	sc.HostKeyChanged = errors.Is(err, ErrHostKeyChanged) || strings.Contains(err.Error(), ErrHostKeyChanged.Error())
}

// checkServer checks servers[name]. exit is the exit server in use, which a
// relay must reach; "" skips that.
func checkServer(servers map[string]Server, exit, name string) ServerCheck {
	res := ServerCheck{Server: name}
	cfg := &Config{Servers: servers}
	hosts, err := resolveHops(cfg, []string{name})
	if err != nil {
		res.fail(err)
		return res
	}
	ch, err := dialHosts(hosts)
	if err != nil {
		res.fail(err)
		return res
	}
	defer ch.Close()
	if rtt, err := ch.ping(pingTries); err == nil {
		res.PingMs = max(1, rtt.Milliseconds())
	}
	s := servers[name]
	if s.IsExit() {
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			return ch.client().DialContext(ctx, network, addr)
		}
		res.Exit = ProbeExit(TransportVia(dial), name, s.ExpectedIP)
		res.API = ProbeAPI(TransportVia(dial))
		res.OK = res.Exit.OK
		switch {
		case res.Exit.Error != "":
			res.Error = "exit IP check failed: " + res.Exit.Error
		case !res.Exit.OK:
			res.Error = fmt.Sprintf("traffic leaves from %s, expected %s", res.Exit.IP, s.ExpectedIP)
		}
		return res
	}
	res.OK = true
	if exit == "" || exit == name {
		return res
	}
	exitHost, err := resolveHops(cfg, []string{exit})
	if err != nil {
		res.fail(err)
		return res
	}
	through, err := dialHop(ch, exitHost[0])
	if err != nil {
		res.fail(fmt.Errorf("%s can't reach the exit server: %w", name, err))
		return res
	}
	through.Close()
	res.Reaches = exit
	return res
}

func transient(msg string) bool {
	for _, s := range []string{"connection reset", "connection refused", "EOF"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// CheckServer checks a saved server.
func CheckServer(cfg *Config, name string) (ServerCheck, error) {
	if _, ok := cfg.Servers[name]; !ok {
		return ServerCheck{}, fmt.Errorf("no server %q", name)
	}
	return checkServer(cfg.Servers, cfg.ExitName(), name), nil
}

// fixExit keeps a draft valid after a server was removed or turned into a
// relay: a gone exit falls back to another exit server.
func fixExit(d *Config) {
	if s, ok := d.Servers[d.ActiveExit]; ok && s.IsExit() {
		return
	}
	d.ActiveExit = ""
	for _, n := range d.ServerNames() {
		if d.Servers[n].IsExit() {
			d.ActiveExit = n
			return
		}
	}
}

// AddServer logs in to srv with the app key, checks it the way CheckServer
// does and saves it. An exit server without expectedIp gets the IP its
// traffic was seen leaving from. makeExit makes it the exit server in use; the
// first exit server becomes it anyway.
func (d *Daemon) AddServer(name string, srv Server, makeExit bool) (ServerCheck, error) {
	if err := ValidServerName(name); err != nil {
		return ServerCheck{}, err
	}
	if !srv.AppManaged() {
		return ServerCheck{}, errors.New("host and hostKey are required")
	}
	if makeExit && !srv.IsExit() {
		return ServerCheck{}, errors.New("a relay can't be the exit server")
	}
	d.edit.Lock()
	defer d.edit.Unlock()
	cfg, err := LoadConfig(d.CfgPath)
	if err != nil {
		return ServerCheck{}, err
	}
	draft := cfg.Draft()
	if draft.Servers == nil {
		draft.Servers = map[string]Server{}
	}

	exit := cfg.ExitName()
	if exit == name {
		exit = "" // replacing the exit server itself
	}
	if srv.IsExit() && (makeExit || exit == "") {
		exit = name
	}
	probe := srv
	if probe.IsExit() && probe.ExpectedIP == "" {
		probe.ExpectedIP = "0.0.0.0" // filled in below from what the check sees
	}
	servers := map[string]Server{name: probe}
	for n, s := range cfg.Servers {
		if n != name {
			servers[n] = s
		}
	}
	// Right after setup sshd may still be restarting after its reload: a reset
	// or refused connection is tried again for a few seconds.
	res := checkServer(servers, exit, name)
	for try := 1; try < 4 && transient(res.Error); try++ {
		time.Sleep(time.Duration(try) * time.Second)
		res = checkServer(servers, exit, name)
	}
	if srv.IsExit() && srv.ExpectedIP == "" && res.Exit != nil && res.Exit.IP != "" {
		srv.ExpectedIP = res.Exit.IP
		res.Exit.ExpectedIP, res.Exit.OK = srv.ExpectedIP, true
		res.OK = res.Exit.OK
		switch {
		case res.OK:
			res.Error = ""
		case res.API == nil:
		case res.API.Error != "":
			res.Error = "api.anthropic.com unreachable: " + res.API.Error
		default:
			res.Error = fmt.Sprintf("api.anthropic.com answers HTTP %d from %s", res.API.Status, res.Exit.IP)
		}
	}
	if !res.OK {
		return res, fmt.Errorf("%s: %s", name, res.Error)
	}

	draft.Servers[name] = srv
	switch {
	case makeExit:
		draft.ActiveExit = name
	case srv.IsExit() && draft.ActiveExit == "":
		draft.ActiveExit = exit
	}
	fixExit(draft)
	next, err := draft.Revalidate()
	if err != nil {
		return res, err
	}
	if err := d.writeConfig(next); err != nil {
		return res, err
	}
	d.Log.Printf("server %s saved (%s, %s)", name, srv.Addr(), map[bool]string{true: "exit", false: "relay"}[srv.IsExit()])
	return res, d.applyConfig(next)
}

// RemoveServer drops a server, the custom routes through it and its place in
// the order. The server itself is not touched.
func (d *Daemon) RemoveServer(name string) error {
	d.edit.Lock()
	defer d.edit.Unlock()
	cfg, err := LoadConfig(d.CfgPath)
	if err != nil {
		return err
	}
	if _, ok := cfg.Servers[name]; !ok {
		return fmt.Errorf("no server %q", name)
	}
	draft := cfg.Draft()
	var removedAWG []string
	for profile, server := range draft.AWGServers {
		if server == name {
			delete(draft.AWGServers, profile)
			delete(draft.AWGExitIPs, profile)
			delete(draft.AWGProfiles, profile)
			removedAWG = append(removedAWG, profile)
		}
	}
	delete(draft.Servers, name)
	draft.Routes = slices.DeleteFunc(draft.Routes, func(r Route) bool { return slices.Contains(r.Via, name) })
	if draft.ActiveExit == name {
		draft.ActiveExit = ""
	}
	fixExit(draft)
	next, err := draft.Revalidate()
	if err != nil {
		return err
	}
	if err := d.writeConfig(next); err != nil {
		return err
	}
	d.Log.Printf("server %s removed", name)
	if err := d.applyConfig(next); err != nil {
		return err
	}
	for _, profile := range removedAWG {
		if err := os.Remove(awgPath(profile)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// SaveConfig replaces routes.json with cfg and applies it.
func (d *Daemon) SaveConfig(cfg *Config) error {
	d.edit.Lock()
	defer d.edit.Unlock()
	if err := d.writeConfig(cfg); err != nil {
		return err
	}
	d.Log.Printf("routes.json saved")
	return d.applyConfig(cfg)
}

// applyConfig makes a new config live. When the tunnel is up on a route that
// still exists with the same chain, the config is swapped in place and open
// connections keep going: adding a server or reordering routes drops nothing.
// Otherwise (the route or the exit changed, ports moved) it reconnects in the
// current mode, as restart does.
func (d *Daemon) applyConfig(cfg *Config) error {
	d.op.Lock()
	d.mu.RLock()
	t, mode, old := d.tunnel, d.mode, d.cfg
	d.mu.RUnlock()
	pinned := PinnedRoute(mode)
	if mode == "down" || t == nil {
		d.mu.Lock()
		d.cfg = cfg
		d.mu.Unlock()
		d.op.Unlock()
		return nil
	}
	keep := old != nil && old.Listen == cfg.Listen && (pinned == "" || cfg.FindRoute(pinned) != nil)
	if keep && t.TrySetConfig(cfg) {
		d.mu.Lock()
		d.cfg = cfg
		d.mu.Unlock()
		d.op.Unlock()
		d.Log.Printf("config updated, the tunnel stays up")
		return nil
	}
	d.op.Unlock()
	if len(cfg.Routes) == 0 {
		d.Down()
		d.mu.Lock()
		d.cfg = cfg
		d.mu.Unlock()
		d.Log.Printf("config updated, no routes remain")
		return nil
	}
	d.Log.Printf("config updated, reconnecting")
	if pinned != "" && cfg.FindRoute(pinned) == nil {
		d.Log.Printf("route %s is unavailable with this exit, switching to auto", pinned)
		pinned = ""
	}
	return d.Up(pinned)
}

type connKey struct{}

// admin lets a request through only from root or an admin of the Mac.
func admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Context().Value(connKey{}).(net.Conn)
		ok, err := false, errors.New("no connection")
		if c != nil {
			ok, err = peerIsAdmin(c)
		}
		if !ok {
			msg := "only an administrator of this Mac can change servers and routes"
			if err != nil {
				msg += " (" + err.Error() + ")"
			}
			http.Error(w, msg, http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func (d *Daemon) serverHandlers(mux *http.ServeMux) {
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /key", func(w http.ResponseWriter, r *http.Request) {
		line, err := AppPublicKey()
		if err != nil {
			if _, err = EnsureAppKey(); err == nil {
				line, err = AppPublicKey()
			}
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		io.WriteString(w, line+"\n")
	})
	mux.HandleFunc("POST /servers/{name}", admin(func(w http.ResponseWriter, r *http.Request) {
		var srv Server
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&srv); err != nil {
			http.Error(w, "server: "+err.Error(), http.StatusBadRequest)
			return
		}
		res, err := d.AddServer(r.PathValue("name"), srv, r.URL.Query().Get("exit") == "1")
		if err != nil {
			// The check result goes along so the GUI can tell a rejected key from a 403.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(struct {
				Error string      `json:"error"`
				Check ServerCheck `json:"check"`
			}{err.Error(), res})
			return
		}
		writeJSON(w, res)
	}))
	mux.HandleFunc("POST /servers/{name}/check", func(w http.ResponseWriter, r *http.Request) {
		d.mu.RLock()
		cfg := d.cfg
		d.mu.RUnlock()
		if fresh, err := LoadConfig(d.CfgPath); err == nil {
			cfg = fresh
		}
		res, err := CheckServer(cfg, r.PathValue("name"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, res)
	})
	mux.HandleFunc("DELETE /servers/{name}", admin(func(w http.ResponseWriter, r *http.Request) {
		if err := d.RemoveServer(r.PathValue("name")); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	mux.HandleFunc("PUT /config", admin(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cfg, err := ParseConfig(data)
		if err != nil {
			http.Error(w, "routes.json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := d.SaveConfig(cfg); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
}

// ---- client side

// Key is the app key's authorized_keys line.
func (c *Client) Key() (string, error) {
	body, err := c.do(context.Background(), http.MethodGet, "/key")
	return strings.TrimSpace(string(body)), err
}

// AddServer hands a server that was set up to the daemon. On a failed check
// the ServerCheck says why, next to the error.
func (c *Client) AddServer(name string, srv Server, makeExit bool) (*ServerCheck, error) {
	path := "/servers/" + url.PathEscape(name)
	if makeExit {
		path += "?exit=1"
	}
	body, _ := json.Marshal(srv)
	resp, status, err := c.send(context.Background(), http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnprocessableEntity {
		var failed struct {
			Error string      `json:"error"`
			Check ServerCheck `json:"check"`
		}
		if json.Unmarshal(resp, &failed) == nil {
			return &failed.Check, errors.New(failed.Error)
		}
	}
	if status != http.StatusOK {
		return nil, errors.New(strings.TrimSpace(string(resp)))
	}
	var res ServerCheck
	return &res, json.Unmarshal(resp, &res)
}

func (c *Client) CheckServer(name string) (*ServerCheck, error) {
	body, err := c.do(context.Background(), http.MethodPost, "/servers/"+url.PathEscape(name)+"/check")
	if err != nil {
		return nil, err
	}
	var res ServerCheck
	return &res, json.Unmarshal(body, &res)
}

func (c *Client) RemoveServer(name string) error {
	_, err := c.do(context.Background(), http.MethodDelete, "/servers/"+url.PathEscape(name))
	return err
}

// PutConfig saves a whole routes.json through the daemon.
func (c *Client) PutConfig(cfg *Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	resp, status, err := c.send(context.Background(), http.MethodPut, "/config", data)
	if err == nil && status != http.StatusOK {
		err = errors.New(strings.TrimSpace(string(resp)))
	}
	return err
}

// CheckDraft checks routes of a config that is not saved, e.g. a custom route
// before Save.
func (c *Client) CheckDraft(cfg *Config, routes ...string) ([]CheckResult, error) {
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	for _, r := range routes {
		q.Add("route", r)
	}
	resp, status, err := c.send(context.Background(), http.MethodPost, "/check?"+q.Encode(), data)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, errors.New(strings.TrimSpace(string(resp)))
	}
	var res []CheckResult
	return res, json.Unmarshal(resp, &res)
}

func (c *Client) send(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	req, _ := http.NewRequestWithContext(ctx, method, "http://claude-proxy"+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return data, resp.StatusCode, nil
}
