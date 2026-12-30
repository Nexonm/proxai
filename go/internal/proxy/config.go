// Package proxy is the claude-proxy core: route table, SSH chain, SOCKS5 and
// HTTP listeners, status. It has no UI or service code, so the CLI, the
// daemon and the GUI can all import it.
package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Server is an SSH host from routes.json.
//
// A server added by the app has Host: the daemon logs in to it with the app
// key (see appkey.go) as User and checks the pinned HostKey. A server without
// Host is a Host alias in ~/.ssh/config, which supplies address, user and key.
//
// ExitServer is required: true for a server traffic can leave from, false for
// a relay (jump server) that only forwards SSH. Several servers can be exit
// servers; Config.Exit says which one is used.
type Server struct {
	Host       string `json:"host,omitempty"`
	Port       int    `json:"port,omitempty"`    // 22 when 0
	User       string `json:"user,omitempty"`    // TunnelUser when ""
	HostKey    string `json:"hostKey,omitempty"` // "ssh-ed25519 AAAA…", pinned at setup
	ExitServer *bool  `json:"exitServer"`
	City       string `json:"city"`
	Country    string `json:"country"`
	ExpectedIP string `json:"expectedIp,omitempty"`
}

// TunnelUser is the account server-setup.sh creates for the app key.
const TunnelUser = "proxai"

func (s Server) IsExit() bool { return s.ExitServer != nil && *s.ExitServer }

// AppManaged reports whether the app logs in to s with its own key, as
// opposed to a Host alias from ~/.ssh/config.
func (s Server) AppManaged() bool { return s.Host != "" }

// Addr is host:port of an app-managed server.
func (s Server) Addr() string {
	port := s.Port
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(s.Host, strconv.Itoa(port))
}

func (s Server) Login() string {
	if s.User == "" {
		return TunnelUser
	}
	return s.User
}

// Route lists the relays on the way to the exit server, in order from this
// machine; an empty Via means a direct connection. The exit server is never
// written in a route. Hops is the full chain (Via + exit), filled in by
// ParseConfig.
//
// Auto routes are not in the file: ParseConfig adds "direct" and one route
// through each relay (named like the relay) unless a route in the file
// already has that chain. Only routes with Auto false are written back.
type Route struct {
	AWG     string   `json:"-"` // name of an imported AWG profile
	Name    string   `json:"name"`
	Aliases []string `json:"aliases"`
	Via     []string `json:"via"`
	Hops    []string `json:"-"`
	Auto    bool     `json:"-"`

	OldHops []string `json:"hops,omitempty"` // rejected with a hint, the format before "via"
}

type Listen struct {
	SOCKS string `json:"socks"`
	HTTP  string `json:"http"`
}

// Route order in auto mode.
const (
	OrderSmart   = "smart"   // reliability first at the next connection
	OrderManual  = "manual"  // Order, then the file
	OrderLatency = "latency" // fastest by the last check first
)

// Config is routes.json. After ParseConfig, Routes holds every route, auto
// ones included, in the order auto mode tries them (Order first, then the
// file; OrderLatency is applied by the tunnel). NoProxy is the NO_PROXY list for `env`, `cli` and `app`.
type Config struct {
	AWGExitIPs  map[string]string `json:"awgExitIps,omitempty"`  // verified public IP of each managed AWG endpoint
	AWGServers  map[string]string `json:"awgServers,omitempty"`  // managed profile -> owning server
	AWGProfiles map[string]bool   `json:"awgProfiles,omitempty"` // profile name -> enabled in auto mode
	Version     int               `json:"version"`
	Listen      Listen            `json:"listen"`
	NoProxy     []string          `json:"noProxy"`
	ActiveExit  string            `json:"exit,omitempty"`       // the exit server in use; may be left out when there is only one
	RouteOrder  string            `json:"routeOrder,omitempty"` // OrderManual (default), OrderLatency or OrderSmart
	Order       []string          `json:"order,omitempty"`      // route names in the order auto mode tries them
	Servers     map[string]Server `json:"servers"`
	Routes      []Route           `json:"routes"`

	exit           string  // resolved exit server, "" when there is none
	inactiveRoutes []Route // saved routes containing the currently active exit
}

// LoadConfig reads routes.json. A missing file is the empty config: no servers
// yet, the proxy stays down until the first server is added.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return EmptyConfig(), nil
	}
	if err != nil {
		return nil, err
	}
	cfg, err := ParseConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// EmptyConfig has the default ports and no servers.
func EmptyConfig() *Config {
	return &Config{
		Version: 1,
		Listen:  Listen{SOCKS: "127.0.0.1:1080", HTTP: "127.0.0.1:1090"},
		NoProxy: []string{"localhost", "127.0.0.1", "::1"},
		Servers: map[string]Server{},
	}
}

func ParseConfig(data []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// MarshalJSON writes the file form: auto routes are left out.
func (c *Config) MarshalJSON() ([]byte, error) {
	type file Config
	f := file(*c)
	f.Routes = []Route{}
	for _, r := range append(slices.Clone(c.Routes), c.inactiveRoutes...) {
		if !r.Auto {
			f.Routes = append(f.Routes, Route{Name: r.Name, Aliases: nonNil(r.Aliases), Via: nonNil(r.Via)})
		}
	}
	if f.Servers == nil {
		f.Servers = map[string]Server{}
	}
	return json.Marshal(f)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Clone is a deep copy, validated again.
func (c *Config) Clone() *Config {
	data, _ := json.Marshal(c)
	out, err := ParseConfig(data)
	if err != nil {
		panic("clone of a valid config: " + err.Error())
	}
	return out
}

// Draft is a copy whose servers, exit and routes can be edited before Revalidate.
func (c *Config) Draft() *Config {
	data, _ := json.Marshal(c)
	var out Config
	json.Unmarshal(data, &out)
	return &out
}

// Revalidate checks an edited Draft and fills in hops and auto routes again.
func (c *Config) Revalidate() (*Config, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return ParseConfig(data)
}

var serverName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,47}$`)

// ValidServerName is what the app accepts as a new server's name: it doubles
// as the name of the server's auto route.
func ValidServerName(name string) error {
	if !serverName.MatchString(name) {
		return fmt.Errorf("server name %q: use lowercase letters, digits, dots and dashes", name)
	}
	if name == "direct" || name == "auto" {
		return fmt.Errorf("server name %q is reserved", name)
	}
	return nil
}

func (c *Config) validate() error {
	if c.Version != 1 {
		return fmt.Errorf("unsupported version %d, expected 1", c.Version)
	}
	for name, addr := range map[string]string{"listen.socks": c.Listen.SOCKS, "listen.http": c.Listen.HTTP} {
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return fmt.Errorf("%s %q is not host:port", name, addr)
		}
	}
	switch c.RouteOrder {
	case "", OrderManual, OrderLatency, OrderSmart:
	default:
		return fmt.Errorf("routeOrder %q: use %q, %q or %q", c.RouteOrder, OrderManual, OrderLatency, OrderSmart)
	}

	var exits []string
	for name, s := range c.Servers {
		if s.IsExit() {
			exits = append(exits, name)
		}
		switch {
		case s.ExitServer == nil:
			return fmt.Errorf("server %q: missing \"exitServer\" (true for an exit server, false for an intermediate one)", name)
		case *s.ExitServer && net.ParseIP(s.ExpectedIP) == nil:
			return fmt.Errorf("exit server %q needs a valid expectedIp", name)
		case !*s.ExitServer && s.ExpectedIP != "":
			return fmt.Errorf("server %q has exitServer false and must not have expectedIp", name)
		}
		if s.City == "" {
			return fmt.Errorf("server %q has no city", name)
		}
		if s.AppManaged() {
			if s.Port < 0 || s.Port > 65535 {
				return fmt.Errorf("server %q: port %d", name, s.Port)
			}
			if _, err := ParseHostKey(s.HostKey); err != nil {
				return fmt.Errorf("server %q: hostKey: %w", name, err)
			}
		} else if s.Port != 0 || s.User != "" || s.HostKey != "" {
			return fmt.Errorf("server %q: port, user and hostKey need host (without host the server comes from ~/.ssh/config)", name)
		}
	}
	sort.Strings(exits)

	switch {
	case c.ActiveExit != "":
		s, ok := c.Servers[c.ActiveExit]
		if !ok {
			return fmt.Errorf("exit %q: no such server", c.ActiveExit)
		}
		if !s.IsExit() {
			return fmt.Errorf("exit %q is a relay (exitServer false)", c.ActiveExit)
		}
		c.exit = c.ActiveExit
	case len(exits) == 1:
		c.exit = exits[0]
	case len(exits) > 1:
		return fmt.Errorf("several exit servers (%s): set \"exit\" to the one in use", strings.Join(exits, ", "))
	}

	var file []Route
	for _, r := range c.Routes {
		if !r.Auto {
			file = append(file, r)
		}
	}
	if len(file) > 0 && c.exit == "" {
		return fmt.Errorf("no exit server: set \"exitServer\": true on the server traffic leaves from")
	}
	c.Routes = nil
	c.inactiveRoutes = nil
	direct, viaRelay := false, map[string]bool{}
	for _, r := range file {
		if r.OldHops != nil {
			return fmt.Errorf("route %q: \"hops\" is no longer supported, list only intermediate servers in \"via\" (the exit server %q is added automatically)", r.Name, c.exit)
		}
		if r.Via == nil {
			return fmt.Errorf("route %q has no \"via\", use \"via\": [] for a direct connection", r.Name)
		}
		if r.Name == "" {
			return fmt.Errorf("route without name")
		}
		seen := map[string]bool{}
		for _, hop := range r.Via {
			if _, ok := c.Servers[hop]; !ok {
				return fmt.Errorf("route %q: unknown server %q in \"via\" (servers: %s)", r.Name, hop, strings.Join(c.serverNames(), ", "))
			}
			if seen[hop] {
				return fmt.Errorf("route %q goes through %q twice", r.Name, hop)
			}
			seen[hop] = true
		}
		// A saved route through the chosen exit cannot be used with this exit.
		// Keep its definition so it becomes available again on another exit.
		if seen[c.exit] {
			c.inactiveRoutes = append(c.inactiveRoutes, r)
			continue
		}
		switch len(r.Via) {
		case 0:
			direct = true
		case 1:
			viaRelay[r.Via[0]] = true
		}
		r.Hops = append(append([]string{}, r.Via...), c.exit)
		c.Routes = append(c.Routes, r)
	}

	if c.exit != "" {
		if !direct {
			c.Routes = append(c.Routes, Route{Name: "direct", Aliases: []string{}, Via: []string{}, Hops: []string{c.exit}, Auto: true})
		}
		for _, name := range c.serverNames() {
			if s := c.Servers[name]; !s.IsExit() && !viaRelay[name] {
				c.Routes = append(c.Routes, Route{Name: name, Aliases: []string{}, Via: []string{name}, Hops: []string{name, c.exit}, Auto: true})
			}
		}
	}

	for profile := range c.AWGServers {
		if _, ok := c.AWGProfiles[profile]; !ok {
			return fmt.Errorf("AWG server association for missing profile %q", profile)
		}
	}
	awgNames := make([]string, 0, len(c.AWGProfiles))
	for name := range c.AWGProfiles {
		awgNames = append(awgNames, name)
	}
	sort.Strings(awgNames)
	for _, name := range awgNames {
		if err := ValidServerName(name); err != nil {
			return fmt.Errorf("AWG profile: %w", err)
		}
		target := c.exit
		if server := c.AWGServers[name]; server != "" {
			if _, ok := c.Servers[server]; !ok {
				return fmt.Errorf("AWG profile %q references missing server %q", name, server)
			}
			if net.ParseIP(c.AWGExitIPs[name]) == nil {
				return fmt.Errorf("AWG profile %q needs a verified exit IP", name)
			}
			target = server
		} else if target == "" {
			return fmt.Errorf("AWG profile %q requires an exit server with an expected IP", name)
		}
		c.Routes = append(c.Routes, Route{Name: "awg-" + name, AWG: name, Auto: true, Via: []string{}, Hops: []string{target}})
	}

	names := map[string]string{}
	for _, r := range append(slices.Clone(c.Routes), c.inactiveRoutes...) {
		for _, key := range append([]string{r.Name}, r.Aliases...) {
			key = strings.ToLower(key)
			if other, dup := names[key]; dup {
				return fmt.Errorf("name %q is used by routes %q and %q", key, other, r.Name)
			}
			names[key] = r.Name
		}
	}

	// Order puts the named routes first, the rest keep the file order.
	pos := func(name string) int {
		if i := slices.Index(c.Order, name); i >= 0 {
			return i
		}
		return len(c.Order)
	}
	slices.SortStableFunc(c.Routes, func(a, b Route) int { return pos(a.Name) - pos(b.Name) })
	return nil
}

// InactiveRoutes are saved routes unavailable with the currently selected exit.
func (c *Config) InactiveRoutes() []Route { return slices.Clone(c.inactiveRoutes) }

func (c *Config) serverNames() []string {
	var names []string
	for n := range c.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ServerNames is every server, sorted.
func (c *Config) ServerNames() []string { return c.serverNames() }

// ExitName is the exit server in use, "" when there is none.
func (c *Config) ExitName() string { return c.exit }

// FindRoute matches a route by name or alias, case-insensitively.
func (c *Config) FindRoute(name string) *Route {
	key := strings.ToLower(strings.TrimSpace(name))
	for i := range c.Routes {
		r := &c.Routes[i]
		if strings.ToLower(r.Name) == key {
			return r
		}
		for _, a := range r.Aliases {
			if strings.ToLower(a) == key {
				return r
			}
		}
	}
	return nil
}

func (c *Config) Exit(r *Route) (string, Server) {
	name := r.Hops[len(r.Hops)-1]
	server := c.Servers[name]
	if r.AWG != "" && c.AWGExitIPs[r.AWG] != "" {
		server.ExpectedIP = c.AWGExitIPs[r.AWG]
	}
	return name, server
}

// Title is "Via Amsterdam → Riga, LV" or "Direct → Riga, LV".
func (c *Config) Title(r *Route) string {
	if r.AWG != "" {
		return "AmneziaWG → " + c.Servers[r.Hops[0]].City
	}
	_, exit := c.Exit(r)
	dest := exit.City + ", " + exit.Country
	if len(r.Hops) == 1 {
		return "Direct → " + dest
	}
	var via []string
	for _, h := range r.Hops[:len(r.Hops)-1] {
		via = append(via, c.Servers[h].City)
	}
	return "Via " + strings.Join(via, " → ") + " → " + dest
}

// Diagram is "Me ──SSH──► Amsterdam ──SSH──► Riga ──► internet".
func (c *Config) Diagram(r *Route) string {
	if r.AWG != "" {
		return "Me ──AWG/UDP──► " + c.Servers[r.Hops[0]].City + " ──► internet"
	}
	var b strings.Builder
	b.WriteString("Me")
	for _, h := range r.Hops {
		b.WriteString(" ──SSH──► " + c.Servers[h].City)
	}
	b.WriteString(" ──► internet")
	return b.String()
}

type HopInfo struct {
	Server     string `json:"server"`
	ExitServer bool   `json:"exitServer"`
	City       string `json:"city"`
	Country    string `json:"country"`
	ExpectedIP string `json:"expectedIp,omitempty"`
}

type RouteInfo struct {
	Name    string    `json:"name"`
	Aliases []string  `json:"aliases"`
	Auto    bool      `json:"auto"`
	Title   string    `json:"title"`
	Diagram string    `json:"diagram"`
	Hops    []HopInfo `json:"hops"`
}

func (c *Config) Info(r *Route) RouteInfo {
	info := RouteInfo{Name: r.Name, Aliases: r.Aliases, Auto: r.Auto, Title: c.Title(r), Diagram: c.Diagram(r)}
	if info.Aliases == nil {
		info.Aliases = []string{}
	}
	for _, h := range r.Hops {
		s := c.Servers[h]
		if r.AWG != "" && c.AWGExitIPs[r.AWG] != "" {
			s.ExpectedIP = c.AWGExitIPs[r.AWG]
		}
		info.Hops = append(info.Hops, HopInfo{Server: h, ExitServer: h == r.Hops[len(r.Hops)-1], City: s.City, Country: s.Country, ExpectedIP: s.ExpectedIP})
	}
	return info
}

// ParseHostKey reads a pinned host key, "ssh-ed25519 AAAA…".
func ParseHostKey(line string) (ssh.PublicKey, error) {
	if strings.TrimSpace(line) == "" {
		return nil, fmt.Errorf("empty")
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	return key, err
}

// HostKeyLine is the form a host key is pinned in: type and base64, no comment.
func HostKeyLine(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// WriteConfig validates cfg and replaces the file at path atomically. A
// symlink at path (the legacy location) is followed, so the real file is
// replaced. Preserve the existing file mode and group, so repaired shared
// configs do not become group-writable again on the next save.
func WriteConfig(path string, cfg *Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if _, err := ParseConfig(data); err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	gid := -1
	mode := os.FileMode(0644)
	if fi, err := os.Stat(path); err == nil {
		gid = fileGid(fi)
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".routes-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if gid >= 0 {
		if err := os.Chown(tmp.Name(), -1, gid); err != nil {
			return fmt.Errorf("preserve routes.json group: %w", err)
		}
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return fmt.Errorf("preserve routes.json permissions: %w", err)
	}
	return os.Rename(tmp.Name(), path)
}

// writeConfig exposes permission failures arising after startup to the GUI;
// a successful save clears only a config error, not a private key/ACL error.
func (d *Daemon) writeConfig(cfg *Config) error {
	err := WriteConfig(d.CfgPath, cfg)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		d.configStorageError = ""
	} else if errors.Is(err, os.ErrPermission) {
		d.configStorageError = err.Error()
	}
	return err
}
