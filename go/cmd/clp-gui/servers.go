package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"proxai/internal/proxy"
	"proxai/internal/serversetup"
)

// The Servers tab. Setting a server up runs in the GUI process with the
// password the person typed (addserver.go); the daemon only gets the result
// (POST /servers) and checks it with the app key.

type ServerRow struct {
	Name       string             `json:"name"`
	City       string             `json:"city"`
	Country    string             `json:"country"`
	Addr       string             `json:"addr"`
	Host       string             `json:"host"`
	Port       int                `json:"port"`
	Exit       bool               `json:"exit"`   // can be the exit server
	Active     bool               `json:"active"` // the exit server in use
	AppManaged bool               `json:"appManaged"`
	Check      *proxy.ServerCheck `json:"check"`
	CheckedAgo string             `json:"checkedAgo"`
}

type ServersView struct {
	Servers  []ServerRow    `json:"servers"`
	Key      *proxy.KeyInfo `json:"key"`
	KeyError string         `json:"keyError"`
}

func (g *GUI) Servers() ServersView {
	cfg := g.config()
	var v ServersView
	g.mu.Lock()
	for _, n := range cfg.ServerNames() {
		s := cfg.Servers[n]
		row := ServerRow{Name: n, City: s.City, Country: s.Country, Exit: s.IsExit(), Active: n == cfg.ExitName(),
			AppManaged: s.AppManaged(), Host: s.Host, Port: s.Port, Addr: localizer(g.settings.Language)("your SSH settings")}
		if s.AppManaged() {
			row.Addr = s.Host
			if s.Port != 0 && s.Port != 22 {
				row.Addr = s.Addr()
			}
		}
		if c, ok := g.serverChecks[n]; ok {
			row.Check, row.CheckedAgo = c.res, ago(time.Since(c.at), g.settings.Language)
		}
		v.Servers = append(v.Servers, row)
	}
	g.mu.Unlock()
	if c, err := g.daemonClient(); err != nil {
		v.KeyError = err.Error()
	} else if line, err := c.Key(); err != nil {
		v.KeyError = err.Error()
	} else if info, err := proxy.ParseKeyInfo(line); err == nil {
		v.Key = info
	}
	return v
}

type serverCheck struct {
	res *proxy.ServerCheck
	at  time.Time
}

// ServerCheck logs in to a server with the app key through the daemon.
func (g *GUI) ServerCheck(name string) (*proxy.ServerCheck, error) {
	c, err := g.daemonClient()
	if err != nil {
		return nil, err
	}
	res, err := c.CheckServer(name)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.serverChecks == nil {
		g.serverChecks = map[string]serverCheck{}
	}
	g.serverChecks[name] = serverCheck{res, time.Now()}
	g.mu.Unlock()
	return res, nil
}

// ServerMakeExit verifies internet access through the existing tunnel key and
// saves the observed exit IP. It does not change the active exit.
func (g *GUI) ServerMakeExit(name string) error {
	c, err := g.daemonClient()
	if err != nil {
		return err
	}
	s, ok := g.config().Servers[name]
	if !ok {
		return fmt.Errorf("no server %q", name)
	}
	if !s.AppManaged() {
		return fmt.Errorf("%s uses your own SSH settings; changing its role here is not supported", name)
	}
	if s.IsExit() {
		return nil
	}
	exit := true
	s.ExitServer = &exit
	s.ExpectedIP = ""
	res, err := c.AddServer(name, s, false)
	if err != nil {
		return fmt.Errorf("could not use %s as an exit: %w", name, err)
	}
	g.mu.Lock()
	if g.serverChecks == nil {
		g.serverChecks = map[string]serverCheck{}
	}
	g.serverChecks[name] = serverCheck{res, time.Now()}
	g.mu.Unlock()
	g.refresh()
	return nil
}

// makeRelay changes the role locally; selecting a replacement for the active
// exit is part of the same config edit, so no intermediate state is saved.
func makeRelay(d *proxy.Config, name, replacement string) error {
	s, ok := d.Servers[name]
	if !ok {
		return fmt.Errorf("no server %q", name)
	}
	if !s.IsExit() {
		return nil
	}
	current, err := d.Revalidate()
	if err != nil {
		return err
	}
	if current.ExitName() == name {
		next, ok := d.Servers[replacement]
		if !ok || replacement == name || !next.IsExit() {
			return fmt.Errorf("choose another exit server before changing %s to a relay", name)
		}
		d.ActiveExit = replacement
	}
	no := false
	s.ExitServer = &no
	s.ExpectedIP = ""
	d.Servers[name] = s
	return nil
}

// ServerMakeRelay requires no server changes or password.
func (g *GUI) ServerMakeRelay(name, replacement string) error {
	if err := g.editConfig(func(d *proxy.Config) error { return makeRelay(d, name, replacement) }); err != nil {
		return err
	}
	g.mu.Lock()
	delete(g.serverChecks, name)
	g.mu.Unlock()
	return nil
}

type MigrateResult struct {
	SSHUpdated   bool   `json:"sshUpdated"`
	SSHWarning   string `json:"sshWarning"`
	SSHReady     bool   `json:"sshReady"`
	Migrated     bool   `json:"migrated"`
	AWGReady     bool   `json:"awgReady"`
	AWGPreserved bool   `json:"awgPreserved"`
	AWGWarning   string `json:"awgWarning"`
}

// ServerMigrate updates an existing trusted server, optionally adding a missing
// independent direct AWG peer; existing local routes and peer configurations are retained.
func (g *GUI) ServerMigrate(name, login, password string, addAWG bool) (MigrateResult, error) {
	var res MigrateResult
	cfg := g.config()
	srv, ok := cfg.Servers[name]
	if !ok || !srv.AppManaged() {
		return res, fmt.Errorf("no app-managed server %q", name)
	}
	c, err := g.daemonClient()
	if err != nil {
		return res, err
	}
	pub, err := c.Key()
	if err != nil {
		return res, err
	}
	key, err := proxy.ParseHostKey(srv.HostKey)
	if err != nil {
		return res, err
	}
	login = strings.TrimSpace(login)
	if login == "" {
		login = "root"
	}
	role, exitAddr := "relay", ""
	if srv.IsExit() {
		role = "exit"
	} else if exit := cfg.ExitName(); exit != "" && cfg.Servers[exit].AppManaged() {
		exitAddr = cfg.Servers[exit].Addr()
	}
	ctx := context.Background()
	target := serversetup.Target{Addr: srv.Addr(), Login: login, Password: password}
	client, facts, err := serversetup.OpenUpdatedSSH(ctx, target, key, pub, role, exitAddr, nil)
	if err != nil {
		return res, err
	}
	defer client.Close()
	res.SSHUpdated = true
	res.Migrated = facts["ssh_layout"] == "migrated"
	fresh, loadErr := proxy.LoadConfig(configPath())
	if loadErr != nil || !serversetup.UpgradeAWGTargetUnchanged(fresh, name, srv) {
		res.SSHWarning = "Server configuration changed or could not be rechecked; SSH connection unconfirmed"
		return res, nil
	}
	check, checkErr := c.CheckServer(name)
	if checkErr != nil {
		res.SSHWarning = checkErr.Error()
		return res, nil
	}
	if check == nil || !check.OK {
		res.SSHWarning = "App-key SSH verification failed"
		if check != nil && check.Error != "" {
			res.SSHWarning = check.Error
		}
		return res, nil
	}
	fresh, loadErr = proxy.LoadConfig(configPath())
	if loadErr != nil || !serversetup.UpgradeAWGTargetUnchanged(fresh, name, srv) {
		res.SSHWarning = "Server configuration changed during verification; SSH connection unconfirmed"
		return res, nil
	}
	res.SSHReady = true
	if !addAWG {
		return res, nil
	}

	if serversetup.ExistingAWG(fresh, name, srv.Addr()) {
		res.AWGPreserved = true
		return res, nil
	}
	if !serversetup.UpgradeAWGTargetUnchanged(fresh, name, srv) {
		res.AWGWarning = "Server configuration changed; optional AWG skipped"
		return res, nil
	}
	profile, err := serversetup.NewAWGProfileName(fresh, name)
	if err != nil {
		res.AWGWarning = err.Error()
		return res, nil
	}
	opts := g.awgSetupOptions
	opts.ExpectedIP = srv.ExpectedIP
	opts.AppPublicKey = pub
	if err := provisionAndSaveAWG(ctx, client, target, srv.Host, opts, c, profile, name, proxy.ManagedAWGTargetIdentity(srv), func(serversetup.Event) {}); err != nil {
		if err == proxy.ErrManagedAWGExists {
			res.AWGPreserved = true
		} else {
			res.AWGWarning = err.Error()
		}
	} else {
		res.AWGReady = true
	}
	g.refresh()
	return res, nil
}

// ServerRemove removes a server from this Mac; with revoke it first removes
// the app key from the server, which needs the login and password again.
func (g *GUI) ServerRemove(name string, revoke bool, login, password string) error {
	c, err := g.daemonClient()
	if err != nil {
		return err
	}
	if revoke {
		s, ok := g.config().Servers[name]
		if !ok || !s.AppManaged() {
			return fmt.Errorf("%s uses your own SSH key, there is no app key on it to remove", name)
		}
		pub, err := c.Key()
		if err != nil {
			return err
		}
		key, err := proxy.ParseHostKey(s.HostKey)
		if err != nil {
			return err
		}
		t := serversetup.Target{Addr: s.Addr(), Login: login, Password: password}
		client, err := serversetup.Connect(t, key)
		if err != nil {
			return err
		}
		_, err = serversetup.Run(context.Background(), client, t, "revoke", serversetup.Options{PubKey: pub}, func(serversetup.Event) {})
		client.Close()
		if err != nil {
			return fmt.Errorf("could not revoke all access; some server changes may already have occurred, and the server stays on this Mac: %w", err)
		}
	}
	if err := c.RemoveServer(name); err != nil {
		return err
	}
	g.mu.Lock()
	delete(g.serverChecks, name)
	g.mu.Unlock()
	g.refresh()
	return nil
}

// ServerRename renames a server on this Mac. Routes, the exit choice and the
// order follow it; the auto route through a relay takes the new name too, and
// a route pinned to it stays pinned.
func (g *GUI) ServerRename(oldName, newName string) error {
	newName = strings.TrimSpace(newName)
	if newName == oldName {
		return nil
	}
	if err := proxy.ValidServerName(newName); err != nil {
		return err
	}
	cfg := g.config()
	if _, taken := cfg.Servers[newName]; taken || cfg.FindRoute(newName) != nil {
		return fmt.Errorf("the name %q is taken", newName)
	}
	err := g.editConfig(func(d *proxy.Config) error { return renameServer(d, oldName, newName) })
	if err != nil {
		return err
	}
	g.mu.Lock()
	if c, ok := g.serverChecks[oldName]; ok {
		g.serverChecks[newName] = c
		delete(g.serverChecks, oldName)
	}
	st := g.status
	g.mu.Unlock()
	if st != nil && st.Pinned && st.Route != nil && st.Route.Name == oldName {
		return g.Up(newName)
	}
	return nil
}

// renameServer renames a server in a draft, with every route, the exit and
// the order that name it.
func renameServer(d *proxy.Config, oldName, newName string) error {
	s, ok := d.Servers[oldName]
	if !ok {
		return fmt.Errorf("no server %q", oldName)
	}
	delete(d.Servers, oldName)
	d.Servers[newName] = s
	for profile, server := range d.AWGServers {
		if server == oldName {
			d.AWGServers[profile] = newName
		}
	}
	for i := range d.Routes {
		for j, h := range d.Routes[i].Via {
			if h == oldName {
				d.Routes[i].Via[j] = newName
			}
		}
	}
	if d.ActiveExit == oldName {
		d.ActiveExit = newName
	}
	for i, n := range d.Order {
		if n == oldName {
			d.Order[i] = newName
		}
	}
	return nil
}
