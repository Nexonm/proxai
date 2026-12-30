package proxy

import (
	"cmp"
	"encoding/json"
	"math"
	"os"
	"slices"
	"sync"
	"time"
)

// Identities never leave the daemon. Reusing a name with a different endpoint
// must not inherit the previous endpoint's history.
func healthKey(c *Config, r *Route) string {
	type hop struct{ Name, Addr, User, Key, IP string }
	names := slices.Clone(r.Hops)
	names = append(names, c.ExitName(), c.AWGServers[r.AWG])
	hops := make([]hop, 0, len(names))
	for _, n := range names {
		s := c.Servers[n]
		hops = append(hops, hop{n, s.Addr(), s.Login(), s.HostKey, s.ExpectedIP})
	}
	var stamp struct {
		Modified int64
		Size     int64
	}
	if r.AWG != "" && ValidServerName(r.AWG) == nil {
		if f, err := os.Stat(awgPath(r.AWG)); err == nil {
			stamp.Modified = f.ModTime().UnixNano()
			stamp.Size = f.Size()
		}
	}
	b, _ := json.Marshal([]any{r.Name, r.AWG, c.AWGExitIPs[r.AWG], hops, stamp})
	return string(b)
}

type apiObservation struct {
	state int
	at    time.Time
}
type routeHistory struct {
	checkedAt, touchedAt           time.Time
	risk, setup                    float64
	riskAt, failAt, setupAt, until time.Time
	streak                         int
	api                            map[string]apiObservation
}
type healthBook struct {
	mu      sync.Mutex
	entries map[string]*routeHistory
	clock   func() time.Time
}

func (b *healthBook) now() time.Time {
	if b.clock != nil {
		return b.clock()
	}
	return time.Now().Round(0) // expire wall-time observations across system sleep
}
func (b *healthBook) entry(k string) *routeHistory {
	if b.entries == nil {
		b.entries = map[string]*routeHistory{}
	}
	if b.entries[k] == nil {
		if len(b.entries) >= 1024 {
			old := ""
			for id, h := range b.entries {
				if old == "" || h.touchedAt.Before(b.entries[old].touchedAt) {
					old = id
				}
			}
			delete(b.entries, old)
		}
		b.entries[k] = &routeHistory{}
	}
	b.entries[k].touchedAt = b.now()
	return b.entries[k]
}
func (h *routeHistory) riskNow(now time.Time) float64 {
	return h.risk * math.Exp2(-max(0., now.Sub(h.riskAt).Seconds())/300)
}
func (b *healthBook) penalty(k string, weight float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.penaltyAt(k, weight, b.now())
}
func (b *healthBook) penaltyAt(k string, weight float64, n time.Time) {
	h := b.entry(k)
	h.risk = h.riskNow(n) + weight
	h.riskAt = n
	if weight >= 1 {
		if n.Sub(h.failAt) >= 5*time.Minute {
			h.streak = 0
		}
		h.streak = min(h.streak+1, 3)
		h.failAt = n
		h.until = n.Add(time.Duration(30<<(h.streak-1)) * time.Second)
	}
}
func (b *healthBook) ready(k string, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := b.now()
	h := b.entry(k)
	ms := float64(d) / float64(time.Millisecond)
	if !h.setupAt.IsZero() && n.Sub(h.setupAt) < 15*time.Minute {
		ms = .75*h.setup + .25*ms
	}
	h.setup, h.setupAt = ms, n
}
func (b *healthBook) observe(k, service string, a *APICheck, at time.Time) {
	if a == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.observeAt(k, service, a, at)
}
func (b *healthBook) observeAt(k, service string, a *APICheck, at time.Time) {
	if a == nil {
		return
	}
	h := b.entry(k)
	if h.api == nil {
		h.api = map[string]apiObservation{}
	}
	if at.Before(h.api[service].at) {
		return
	}
	state := 0
	switch {
	case a.Status > 0 && a.Status < 500 && a.Status != 403:
		state = 1
	case a.Status == 403:
		state = -2
	case a.Status == 0 && a.Error != "":
		state = -1
	}
	h.api[service] = apiObservation{state, at}
}
func autoRoutes(cfg *Config) []*Route {
	var rs []*Route
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		if r.AWG == "" || cfg.AWGProfiles[r.AWG] {
			rs = append(rs, r)
		}
	}
	return rs
}
func (b *healthBook) rank(cfg *Config, rs []*Route) {
	b.rankRecovery(cfg, rs, "")
}
func (b *healthBook) rankRecovery(cfg *Config, rs []*Route, pendingDrop string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := b.now()
	good := map[string]map[string]bool{}
	exits := map[*Route]string{}
	hist := map[*Route]*routeHistory{}
	for _, r := range rs {
		key := healthKey(cfg, r)
		if len(r.Hops) > 0 {
			_, srv := cfg.Exit(r)
			exits[r] = srv.ExpectedIP
		}
		h := b.entries[key]
		// Tentatively demote a dropped chain for this recovery only. Commit its
		// penalty only if a connection succeeds; a common outage is inconclusive.
		if key == pendingDrop {
			var tmp routeHistory
			if h != nil {
				tmp = *h
			}
			tmp.risk = tmp.riskNow(n) + 1.5
			tmp.riskAt = n
			tmp.until = n.Add(30 * time.Second)
			h = &tmp
		}
		hist[r] = h
		if h != nil {
			for s, a := range h.api {
				if a.state > 0 && n.Sub(a.at) < 15*time.Minute {
					if good[s] == nil {
						good[s] = map[string]bool{}
					}
					good[s][exits[r]] = true
				}
			}
		}
	}
	type score struct {
		cool, risk, api int
		ms              float64
	}
	scores := map[*Route]score{}
	for _, r := range rs {
		s := score{ms: 1000}
		if h := hist[r]; h != nil {
			if n.Before(h.until) {
				s.cool = 1
			}
			v := h.riskNow(n)
			for _, threshold := range []float64{.25, 1, 2} {
				if v >= threshold {
					s.risk++
				}
			}
			if !h.setupAt.IsZero() && n.Sub(h.setupAt) < 15*time.Minute {
				s.ms = h.setup
			}
			for service, a := range h.api {
				if n.Sub(a.at) >= 15*time.Minute {
					continue
				}
				switch a.state {
				case -1:
					if len(good[service]) > 0 {
						s.api++
					}
				case -2:
					if exits[r] != "" {
						for exit := range good[service] {
							if exit != "" && exit != exits[r] {
								s.api++
								break
							}
						}
					}
				}
			}
		}
		scores[r] = s
	}
	slices.SortStableFunc(rs, func(a, b *Route) int {
		x, y := scores[a], scores[b]
		return cmp.Or(cmp.Compare(x.cool, y.cool), cmp.Compare(x.risk, y.risk), cmp.Compare(x.api, y.api), cmp.Compare(x.ms, y.ms))
	})
}

// checkBatch records only comparable checks from a saved topology. Failure of
// the whole batch is not evidence against any one route. Concurrent older
// batches cannot overwrite a more recent check of the same route.
func (b *healthBook) checkBatch(cfg *Config, res []CheckResult, start time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := b.now()
	positive := map[string]bool{}
	for _, v := range res {
		if v.OK {
			positive[v.Route] = true
		}
	}
	for _, v := range res {
		if v.Skipped {
			continue
		}
		r := cfg.FindRoute(v.Route)
		if r == nil {
			continue
		}
		k := healthKey(cfg, r)
		h := b.entry(k)
		if !start.After(h.checkedAt) {
			continue
		}
		h.checkedAt = start
		if v.OK {
			// Legacy checks probe the Anthropic root, not /v1/models.
			// Keep their transport evidence, but do not merge incomparable API data.
			for name, a := range v.Services {
				b.observeAt(k, name, a, start)
			}
		} else if !positive[v.Route] && len(positive) > 0 {
			b.penaltyAt(k, .25, n)
		}
	}
}
func sleptSince(start, end time.Time) bool {
	return end.Round(0).Sub(start.Round(0))-end.Sub(start) > 3*watchdogEvery
}
