package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sync"
	"time"

	"proxai/internal/proxy"
)

const diagnosticsLimit = 1024 * 1024

type diagnostics struct {
	mu        sync.Mutex
	path      string
	last      diagnosticState
	haveState bool
	profileAt int // next thread count at which to retain creation/goroutine stacks
}

type diagnosticState struct {
	State      string `json:"state"`
	Mode       string `json:"mode,omitempty"`
	Reconnects int    `json:"reconnects"`
	DaemonPID  int    `json:"daemon_pid,omitempty"`
}

func newDiagnostics() *diagnostics {
	dir := proxy.UserSupportDir()
	if os.MkdirAll(dir, 0700) != nil {
		return nil
	}
	return &diagnostics{path: filepath.Join(dir, "diagnostics.jsonl")}
}

func (d *diagnostics) write(event map[string]any) {
	if d == nil {
		return
	}
	event["time"] = time.Now().UTC().Format(time.RFC3339Nano)
	event["pid"] = os.Getpid()
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	data = append(data, '\n')
	d.mu.Lock()
	defer d.mu.Unlock()
	if fi, err := os.Stat(d.path); err == nil && fi.Size()+int64(len(data)) > diagnosticsLimit {
		os.Remove(d.path + ".1")
		if os.Rename(d.path, d.path+".1") != nil {
			return
		}
	}
	f, err := os.OpenFile(d.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(data)
}

func (d *diagnostics) state(st *proxy.Status) {
	if d == nil || st == nil {
		return
	}
	s := diagnosticState{State: st.State}
	if st.Process != nil {
		s.Mode, s.Reconnects, s.DaemonPID = st.Process.Mode, st.Process.Reconnects, st.Process.PID
	}
	d.mu.Lock()
	changed := !d.haveState || d.last != s
	if changed {
		d.last, d.haveState = s, true
	}
	d.mu.Unlock()
	if changed {
		d.write(map[string]any{"event": "connection", "connection": s})
	}
}

func (d *diagnostics) sample() {
	if d == nil {
		return
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	event := map[string]any{"event": "resources", "goroutines": runtime.NumGoroutine(), "go_heap_bytes": m.HeapAlloc}
	if threads, rss, ok := processResources(); ok {
		event["threads"], event["rss_bytes"] = threads, rss
		d.captureThreadGrowth(threads)
	}
	d.write(event)
}

// Counts alone cannot explain a short burst after the threads have gone idle.
// Retain the runtime's creation stacks as well, without opening a debug port.
// Fixed filenames bound disk usage; doubling the threshold avoids repeated work.
func (d *diagnostics) captureThreadGrowth(threads int) {
	d.mu.Lock()
	threshold := max(64, d.profileAt)
	if threads < threshold {
		d.mu.Unlock()
		return
	}
	d.profileAt = threads * 2
	d.mu.Unlock()

	for _, name := range []string{"threadcreate", "goroutine"} {
		path := filepath.Join(filepath.Dir(d.path), "diagnostics-"+name+".pprof")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			continue
		}
		err = pprof.Lookup(name).WriteTo(f, 0)
		closeErr := f.Close()
		if err == nil && closeErr == nil {
			d.write(map[string]any{"event": "thread_growth_profile", "threads": threads, "profile": name})
		}
	}
}

func (d *diagnostics) run() {
	if d == nil {
		return
	}
	d.write(map[string]any{"event": "started"})
	d.sample()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		d.sample()
	}
}
