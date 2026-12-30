package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"proxai/internal/proxy"
)

// The Routes tab and the custom route editor.

type HopChip struct {
	Label string `json:"label"`
	Role  string `json:"role"` // me, relay, exit
}

type RouteEntry struct {
	AWG         string    `json:"awg,omitempty"`
	AWGAuto     bool      `json:"awgAuto"`
	Name        string    `json:"name"`
	Aliases     []string  `json:"aliases"`
	Via         []string  `json:"via"`
	Kind        string    `json:"kind"` // auto, relay, custom
	Chips       []HopChip `json:"chips"`
	Active      bool      `json:"active"`
	Unavailable bool      `json:"unavailable"`
}

type Choice struct {
	Name  string `json:"name"`
	Label string `json:"label"`
}

type RoutesView struct {
	SmartOrder []string     `json:"smartOrder,omitempty"`
	Exit       string       `json:"exit"`
	Exits      []Choice     `json:"exits"`
	Relays     []Choice     `json:"relays"` // servers a custom route can go through
	Order      string       `json:"order"`  // latency or manual
	Routes     []RouteEntry `json:"routes"`
}

func (g *GUI) Routes() RoutesView {
	cfg := g.config()
	g.mu.Lock()
	st := g.status
	g.mu.Unlock()
	active := ""
	if st != nil && st.Route != nil {
		active = st.Route.Name
	}
	v := RoutesView{Exit: cfg.ExitName(), Order: cfg.RouteOrder}
	if v.Order == proxy.OrderSmart && st != nil {
		v.SmartOrder = st.SmartOrder
	}
	if v.Order == "" {
		v.Order = proxy.OrderManual
	}
	for _, n := range cfg.ServerNames() {
		s := cfg.Servers[n]
		label := s.City + ", " + s.Country
		if s.IsExit() {
			v.Exits = append(v.Exits, Choice{n, label + " · " + s.ExpectedIP})
		}
		if n != cfg.ExitName() {
			v.Relays = append(v.Relays, Choice{n, label})
		}
	}
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		e := RouteEntry{Name: r.Name, Aliases: nonNil(r.Aliases), Via: nonNil(r.Via), Active: r.Name == active, Kind: "custom", AWG: r.AWG, AWGAuto: cfg.AWGProfiles[r.AWG]}
		switch {
		case r.AWG != "":
			e.Kind = "awg"
		case r.Auto && len(r.Via) == 0:
			e.Kind = "auto"
		case r.Auto:
			e.Kind = "relay"
		}
		e.Chips = []HopChip{{"Me", "me"}}
		if r.AWG != "" {
			e.Chips = append(e.Chips, HopChip{"AmneziaWG / UDP", "relay"})
		}
		for j, h := range r.Hops {
			role := "relay"
			if j == len(r.Hops)-1 {
				role = "exit"
			}
			e.Chips = append(e.Chips, HopChip{cfg.Servers[h].City, role})
		}
		v.Routes = append(v.Routes, e)
	}
	for _, r := range cfg.InactiveRoutes() {
		e := RouteEntry{Name: r.Name, Aliases: nonNil(r.Aliases), Via: nonNil(r.Via), Kind: "custom", Unavailable: true, Chips: []HopChip{{"Me", "me"}}}
		for _, h := range r.Via {
			e.Chips = append(e.Chips, HopChip{cfg.Servers[h].City, "relay"})
		}
		v.Routes = append(v.Routes, e)
	}
	return v
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// SetExit picks the exit server in use; the tunnel reconnects.
func (g *GUI) SetExit(name string) error {
	return g.editConfig(func(d *proxy.Config) error {
		d.ActiveExit = name
		return nil
	})
}

// SetRouteOrder switches auto mode between fastest first and my order.
func (g *GUI) SetRouteOrder(mode string) error {
	if mode != proxy.OrderLatency && mode != proxy.OrderManual && mode != proxy.OrderSmart {
		return fmt.Errorf("unknown order %q", mode)
	}
	return g.editConfig(func(d *proxy.Config) error {
		d.RouteOrder = mode
		if mode == proxy.OrderManual && len(d.Order) == 0 {
			// Keep what the person saw sorted by ping as their order.
			for _, r := range g.Routes().Routes {
				d.Order = append(d.Order, r.Name)
			}
		}
		return nil
	})
}

// SetOrder is the order after a drag; it switches to my order.
func (g *GUI) SetOrder(names []string) error {
	return g.editConfig(func(d *proxy.Config) error {
		d.Order, d.RouteOrder = names, proxy.OrderManual
		return nil
	})
}

type RouteEdit struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases"`
	Via     []string `json:"via"`
}

// withRoute puts r into a draft in place of the custom route oldName.
func withRoute(d *proxy.Config, oldName string, r RouteEdit) error {
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return errors.New("name the route")
	}
	if len(r.Via) == 0 {
		return errors.New("add at least one relay; the direct route is there already")
	}
	aliases := []string{}
	for _, a := range r.Aliases {
		if a = strings.TrimSpace(a); a != "" {
			aliases = append(aliases, a)
		}
	}
	route := proxy.Route{Name: r.Name, Aliases: aliases, Via: r.Via}
	if i := slices.IndexFunc(d.Routes, func(x proxy.Route) bool { return x.Name == oldName && oldName != "" }); i >= 0 {
		d.Routes[i] = route
		if j := slices.Index(d.Order, oldName); j >= 0 {
			d.Order[j] = r.Name
		}
	} else {
		d.Routes = append(d.Routes, route)
	}
	return nil
}

// TestRoute checks a custom route before it is saved.
func (g *GUI) TestRoute(oldName string, r RouteEdit) (*proxy.CheckResult, error) {
	c, err := g.daemonClient()
	if err != nil {
		return nil, err
	}
	d := g.config().Draft()
	if err := withRoute(d, oldName, r); err != nil {
		return nil, err
	}
	draft, err := d.Revalidate()
	if err != nil {
		return nil, err
	}
	res, err := c.CheckDraft(draft, strings.TrimSpace(r.Name))
	if err != nil || len(res) == 0 {
		return nil, err
	}
	return &res[0], nil
}

func (g *GUI) SaveRoute(oldName string, r RouteEdit) error {
	return g.editConfig(func(d *proxy.Config) error { return withRoute(d, oldName, r) })
}

func (g *GUI) DeleteRoute(name string) error {
	return g.editConfig(func(d *proxy.Config) error {
		d.Routes = slices.DeleteFunc(d.Routes, func(r proxy.Route) bool { return r.Name == name })
		d.Order = slices.DeleteFunc(d.Order, func(n string) bool { return n == name })
		return nil
	})
}

// AddAWG imports a private configuration through the authenticated daemon API.
func (g *GUI) AddAWG(name, config string) error {
	c, err := g.daemonClient()
	if err != nil {
		return err
	}
	if err := c.AddAWG(strings.TrimSpace(name), config); err != nil {
		return err
	}
	if g.app != nil {
		g.refresh()
	}
	return nil
}
func (g *GUI) DeleteAWG(name string) error {
	c, err := g.daemonClient()
	if err != nil {
		return err
	}
	if err := c.RemoveAWG(name); err != nil {
		return err
	}
	if g.app != nil {
		g.refresh()
	}
	return nil
}
func (g *GUI) SetAWGAuto(name string, enabled bool) error {
	return g.editConfig(func(d *proxy.Config) error {
		if _, ok := d.AWGProfiles[name]; !ok {
			return errors.New("AWG profile not found")
		}
		d.AWGProfiles[name] = enabled
		return nil
	})
}
