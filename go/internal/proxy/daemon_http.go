package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (d *Daemon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(d.Status(r.URL.Query().Get("probe") != "0"))
	})
	reply := func(w http.ResponseWriter, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		// ponytail: each subscriber polls the daemon state once a second; push from
		// the tunnel if many clients ever subscribe
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		last := ""
		for {
			st := d.Status(false)
			if key := statusKey(st); key != last {
				last = key
				data, _ := json.Marshal(st)
				fmt.Fprintf(w, "data: %s\n\n", data)
				if flusher != nil {
					flusher.Flush()
				}
			}
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
		}
	})
	mux.HandleFunc("GET /log", func(w http.ResponseWriter, r *http.Request) {
		since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		if err != nil {
			since = -1
		}
		chunk, err := readLog(since)
		if err != nil {
			reply(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(chunk)
	})
	mux.HandleFunc("POST /check", func(w http.ResponseWriter, r *http.Request) {
		d.mu.RLock()
		cfg := d.cfg
		d.mu.RUnlock()
		// With a body: a draft config, e.g. a custom route before Save.
		draft := false
		if data, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20)); len(bytes.TrimSpace(data)) > 0 {
			c, err := ParseConfig(data)
			if err != nil {
				http.Error(w, "draft config: "+err.Error(), http.StatusBadRequest)
				return
			}
			cfg, draft = c, true
		}
		var routes []*Route
		for _, name := range r.URL.Query()["route"] {
			rt := cfg.FindRoute(name)
			if rt == nil {
				http.Error(w, fmt.Sprintf("unknown route %q", name), http.StatusBadRequest)
				return
			}
			routes = append(routes, rt)
		}
		if len(routes) == 0 {
			for i := range cfg.Routes {
				routes = append(routes, &cfg.Routes[i])
			}
		}
		keys := map[string]string{}
		if !draft {
			for _, rt := range routes {
				keys[rt.Name] = healthKey(cfg, rt)
			}
		}
		begin := time.Now()
		res := CheckRoutes(cfg, routes)
		if !draft {
			d.recordPings(res)
			d.mu.RLock()
			if d.cfg == cfg && r.Context().Err() == nil && !sleptSince(begin, time.Now()) && time.Since(begin) < 15*time.Minute {
				valid := make([]CheckResult, 0, len(res))
				for _, v := range res {
					if rt := cfg.FindRoute(v.Route); rt != nil && keys[v.Route] == healthKey(cfg, rt) {
						valid = append(valid, v)
					}
				}
				d.health.checkBatch(cfg, valid, begin)
				for _, v := range valid {
					result := "failed"
					if v.Skipped {
						result = "skipped"
					} else if v.OK {
						result = "ok"
					}
					d.stats.event(routeStat(cfg.FindRoute(v.Route)), "check", result, v.ConnectMs, v.PingMs)
				}
			}
			d.mu.RUnlock()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(res)
	})
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, r *http.Request) {
		d.mu.RLock()
		t := d.tunnel
		d.mu.RUnlock()
		if t == nil {
			reply(w, ErrTunnelDown)
			return
		}
		route, rtt, err := t.Ping()
		if err != nil {
			reply(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		d.stats.event(routeStat(route), "ping", "ok", 0, max(1, rtt.Milliseconds()))
		json.NewEncoder(w).Encode(PingResult{Route: route.Name, PingMs: max(1, rtt.Milliseconds())})
	})
	mux.HandleFunc("POST /up", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.upContext(r.Context(), r.URL.Query().Get("route")))
	})
	mux.HandleFunc("POST /restart", func(w http.ResponseWriter, r *http.Request) {
		d.mu.RLock()
		mode := d.mode
		d.mu.RUnlock()
		reply(w, d.upContext(r.Context(), PinnedRoute(mode)))
	})
	mux.HandleFunc("POST /down", func(w http.ResponseWriter, r *http.Request) { d.Down() })
	mux.HandleFunc("POST /quit", func(w http.ResponseWriter, r *http.Request) { d.quit() })
	d.serverHandlers(mux)
	d.awgHandlers(mux)
	return mux
}

func (d *Daemon) recordPings(res []CheckResult) {
	d.pingMu.Lock()
	defer d.pingMu.Unlock()
	if d.pings == nil {
		d.pings = map[string]int64{}
	}
	for _, r := range res {
		if r.Skipped {
			continue
		}
		if r.OK && r.PingMs > 0 {
			d.pings[r.Route] = r.PingMs
		} else {
			delete(d.pings, r.Route)
		}
	}
}

func (d *Daemon) lastPing(route string) (int64, bool) {
	d.pingMu.Lock()
	defer d.pingMu.Unlock()
	ms, ok := d.pings[route]
	return ms, ok
}

// statusKey holds what /events reports a change of.
func statusKey(st *Status) string {
	route, mode, reconnects, lastErr, storageError := "", "", 0, "", ""
	if st.Route != nil {
		route = st.Route.Name
	}
	if p := st.Process; p != nil {
		mode, reconnects, lastErr, storageError = p.Mode, p.Reconnects, p.LastError, p.StorageError
	}
	return fmt.Sprint(st.State, "|", route, "|", mode, "|", reconnects, "|", lastErr, "|", st.SOCKS.Up, st.HTTP.Up, "|", storageError, "|", strings.Join(st.SmartOrder, "\x00"))
}
