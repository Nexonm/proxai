package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func statsTestDir(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(p, 0700); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestStatisticsRoundTripAndPrivacy(t *testing.T) {
	dir := statsTestDir(t)
	s := newStatsRecorder(dir)
	r := statRoute{"test-route", "ssh"}
	s.event(r, "attempt", "ok", 42, 0)
	s.event(r, "activate", "ok", 0, 0)
	c := s.counter(r)
	c.read.Add(1234)
	c.written.Add(4321)
	now := time.Now().UTC()
	if err := s.flush(now); err != nil {
		t.Fatal(err)
	}
	records, err := readStatistics(dir, now.Add(time.Second), 7)
	if err != nil || len(records) != 3 {
		t.Fatalf("%v %v", records, err)
	}
	var traffic StatRecord
	for _, r := range records {
		if r.Kind == "traffic" {
			traffic = r
		}
	}
	if traffic.ReadBytes != 1234 || traffic.WrittenBytes != 4321 {
		t.Fatalf("traffic: %+v", traffic)
	}
	if s.counter(r).read.Load() != 0 || s.counter(r).written.Load() != 0 {
		t.Fatal("counters not reset")
	}
	path := filepath.Join(dir, now.Format("2006-01-02")+".jsonl")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("permissions: %v %v", info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(bytes.Split(data, []byte("\n"))[0], &fields); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"url", "ip", "host", "error", "password", "token", "payload", "destination"} {
		if _, ok := fields[k]; ok {
			t.Fatalf("private field %s", k)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{\"incomplete")
	f.Close()
	records, err = readStatistics(dir, now.Add(time.Second), 7)
	if err != nil || len(records) != 3 {
		t.Fatalf("partial line: %d %v", len(records), err)
	}
	s.event(r, "check", "ok", 1, 2)
	if err := s.flush(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	records, err = readStatistics(dir, now.Add(2*time.Second), 7)
	if err != nil || len(records) != 4 {
		t.Fatalf("recovered tail: %d %v", len(records), err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readStatistics(dir, now.Add(time.Second), 7); err == nil {
		t.Fatal("read public file")
	}
}
func TestStatisticsMeasureConnAndConcurrentCounters(t *testing.T) {
	s := newStatsRecorder(statsTestDir(t))
	r := statRoute{"r", "awg"}
	left, right := net.Pipe()
	defer right.Close()
	c := &measuredConn{Conn: left, stats: s.counter(r)}
	defer c.Close()
	go func() { right.Write([]byte("down")); io.Copy(io.Discard, right) }()
	p := make([]byte, 4)
	if _, err := io.ReadFull(c, p); err != nil || string(p) != "down" {
		t.Fatalf("read %q %v", p, err)
	}
	if _, err := c.Write([]byte("upload")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				s.counter(r).read.Add(1)
			}
		}()
	}
	wg.Wait()
	rs := s.snapshot(time.Now())
	if len(rs) != 1 || rs[0].ReadBytes != 1604 || rs[0].WrittenBytes != 6 || rs[0].Transport != "awg" {
		t.Fatalf("%+v", rs)
	}
}
func TestStatisticsRetentionAndLimits(t *testing.T) {
	dir := statsTestDir(t)
	s := newStatsRecorder(dir)
	now := time.Now().UTC()
	old := filepath.Join(dir, now.AddDate(0, 0, -31).Format("2006-01-02")+".jsonl")
	other := filepath.Join(dir, "other.txt")
	if err := os.WriteFile(old, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4098; i++ {
		s.event(statRoute{"r", "ssh"}, "check", "ok", 0, 0)
	}
	rs := s.snapshot(now)
	if len(rs) != 4097 || rs[len(rs)-1].Lost != 2 {
		t.Fatalf("overflow: %d %+v", len(rs), rs[len(rs)-1])
	}
	if err := s.flush(now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old retained: %v", err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "keep" {
		t.Fatal("unrelated file modified")
	}
	p := filepath.Join(dir, now.Format("2006-01-02")+".jsonl")
	if err := os.WriteFile(p, []byte(strings.Repeat("x", statsFileLimit-1)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s.event(statRoute{"r", "ssh"}, "attempt", "ok", 0, 0)
	if err := s.flush(now); err == nil {
		t.Fatal("file cap not enforced")
	}
	info, err := os.Stat(p)
	if err != nil || info.Size() != statsFileLimit {
		t.Fatal("file grew beyond cap")
	}
}
func TestStatisticsDisabledAndSymlink(t *testing.T) {
	var disabled *statsRecorder
	disabled.event(statRoute{"r", "ssh"}, "attempt", "ok", 0, 0)
	if disabled.counter(statRoute{"r", "ssh"}) != nil {
		t.Fatal("disabled traffic")
	}
	dir := statsTestDir(t)
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	if privateStatDir(link) == nil {
		t.Fatal("symlink accepted")
	}
}
