package main

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"proxai/internal/proxy"
)

func TestThreadGrowthRetainsProfilesOncePerThreshold(t *testing.T) {
	dir := t.TempDir()
	d := &diagnostics{path: filepath.Join(dir, "diagnostics.jsonl")}
	d.captureThreadGrowth(63)
	if _, err := os.Stat(d.path); !os.IsNotExist(err) {
		t.Fatalf("ordinary thread count wrote a profile event: %v", err)
	}
	d.captureThreadGrowth(64)
	for _, name := range []string{"threadcreate", "goroutine"} {
		f, err := os.Open(filepath.Join(dir, "diagnostics-"+name+".pprof"))
		if err != nil {
			t.Fatal(err)
		}
		z, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(z)
		z.Close()
		f.Close()
		if err != nil || len(data) == 0 {
			t.Fatalf("empty or invalid %s profile: %v", name, err)
		}
	}
	d.captureThreadGrowth(100)
	data, err := os.ReadFile(d.path)
	if err != nil || strings.Count(string(data), "thread_growth_profile") != 2 {
		t.Fatalf("stable count repeated profiles: %s %v", data, err)
	}
	d.captureThreadGrowth(128)
	data, err = os.ReadFile(d.path)
	if err != nil || strings.Count(string(data), "thread_growth_profile") != 4 {
		t.Fatalf("further growth did not retain new profiles: %s %v", data, err)
	}
}

func TestDiagnosticsRecordsChangesAndRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "diagnostics.jsonl")
	d := &diagnostics{path: path}
	st := &proxy.Status{State: "running", Process: &proxy.ProcessInfo{PID: 123, Mode: "auto", Reconnects: 2, LastError: "secret"}}
	d.state(st)
	d.state(st)
	st.Process.Reconnects++
	d.state(st)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 changes, got %d", len(lines))
	}
	for _, line := range lines {
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(string(data), "secret") {
		t.Fatal("status error leaked to diagnostics")
	}
	if err := os.WriteFile(path, make([]byte, diagnosticsLimit), 0600); err != nil {
		t.Fatal(err)
	}
	d.write(map[string]any{"event": "test"})
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), `"event":"test"`) {
		t.Fatalf("rotation lost new event: %s %v", data, err)
	}
}
