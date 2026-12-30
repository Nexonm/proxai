package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	statsRetention = 30
	statsFileLimit = 4 << 20
	statsEvery     = 30 * time.Second
)

// StatRecord stores only local route metrics. Never store destinations,
// payloads, addresses, API URLs, credentials or arbitrary error text.
type StatRecord struct {
	At           time.Time `json:"at"`
	Route        string    `json:"route,omitempty"`
	Transport    string    `json:"transport,omitempty"`
	Kind         string    `json:"kind"`
	Result       string    `json:"result,omitempty"`
	DurationMs   int64     `json:"durationMs,omitempty"`
	PingMs       int64     `json:"pingMs,omitempty"`
	ReadBytes    uint64    `json:"readBytes,omitempty"`
	WrittenBytes uint64    `json:"writtenBytes,omitempty"`
	IntervalMs   int64     `json:"intervalMs,omitempty"`
	Lost         uint64    `json:"lost,omitempty"`
}

type statRoute struct{ name, transport string }

func routeStat(r *Route) statRoute {
	if r == nil {
		return statRoute{}
	}
	if r.AWG != "" {
		return statRoute{r.Name, "awg"}
	}
	return statRoute{r.Name, "ssh"}
}

type trafficStats struct{ read, written atomic.Uint64 }
type statsRecorder struct {
	dir     string
	mu      sync.Mutex
	events  []StatRecord
	traffic map[statRoute]*trafficStats
	lost    uint64
	start   time.Time
}

func statisticsDir() string { return filepath.Join(UserSupportDir(), "statistics") }
func privateStatDir(dir string) error {
	f, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !f.IsDir() || f.Mode().Perm()&0077 != 0 {
		return errors.New("statistics requires a private directory (0700)")
	}
	return nil
}
func privateStatFile(path string) (os.FileInfo, error) {
	f, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !f.Mode().IsRegular() || f.Mode().Perm()&0077 != 0 {
		return nil, errors.New("statistics requires private regular files (0600)")
	}
	return f, nil
}

// StatisticsEnabled is per daemon user, disabled by default.
func StatisticsEnabled() bool {
	dir := statisticsDir()
	if privateStatDir(dir) != nil {
		return false
	}
	_, err := privateStatFile(filepath.Join(dir, "enabled"))
	return err == nil
}
func SetStatisticsEnabled(enabled bool) error {
	dir := statisticsDir()
	if enabled {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		if err := privateStatDir(dir); err != nil {
			return err
		}
		p := filepath.Join(dir, "enabled")
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			_, err = privateStatFile(p)
			return err
		}
		if err != nil {
			return err
		}
		return f.Close()
	}
	if err := privateStatDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	err := os.Remove(filepath.Join(dir, "enabled"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func newStatsRecorder(dir string) *statsRecorder {
	return &statsRecorder{dir: dir, traffic: map[statRoute]*trafficStats{}, start: time.Now()}
}
func (s *statsRecorder) event(route statRoute, kind, result string, duration, ping int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) >= 4096 {
		s.lost++
		return
	}
	s.events = append(s.events, StatRecord{At: time.Now().UTC(), Route: route.name, Transport: route.transport, Kind: kind, Result: result, DurationMs: duration, PingMs: ping})
}
func (s *statsRecorder) counter(route statRoute) *trafficStats {
	if s == nil || route.name == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.traffic[route]; c != nil {
		return c
	}
	if len(s.traffic) >= 256 {
		s.lost++
		return nil
	}
	c := new(trafficStats)
	s.traffic[route] = c
	return c
}

type measuredConn struct {
	net.Conn
	stats *trafficStats
}

func (c *measuredConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.stats.read.Add(uint64(n))
	return n, err
}
func (c *measuredConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.stats.written.Add(uint64(n))
	return n, err
}
func (s *statsRecorder) snapshot(now time.Time) []StatRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := s.events
	s.events = nil
	interval := max(1, now.Sub(s.start).Milliseconds())
	s.start = now
	for r, c := range s.traffic {
		rx, tx := c.read.Swap(0), c.written.Swap(0)
		if rx != 0 || tx != 0 {
			records = append(records, StatRecord{At: now.UTC(), Route: r.name, Transport: r.transport, Kind: "traffic", ReadBytes: rx, WrittenBytes: tx, IntervalMs: interval})
		}
	}
	if s.lost > 0 {
		records = append(records, StatRecord{At: now.UTC(), Kind: "overflow", Lost: s.lost})
		s.lost = 0
	}
	return records
}
func (s *statsRecorder) flush(now time.Time) error {
	if s == nil {
		return nil
	}
	records := s.snapshot(now)
	if err := privateStatDir(s.dir); err != nil {
		return err
	}
	if err := s.prune(now); err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	path := filepath.Join(s.dir, now.UTC().Format("2006-01-02")+".jsonl")
	size := int64(0)
	if f, err := privateStatFile(path); err == nil {
		size = f.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if size > statsFileLimit {
		return errors.New("statistics file exceeds size limit")
	}
	// Recover only an incomplete trailing record left by a crashed process;
	// preserve every complete line. A malformed large tail is not rewritten.
	if size > 0 {
		tail := make([]byte, min(size, 64<<10))
		if _, err := f.ReadAt(tail, size-int64(len(tail))); err != nil {
			return err
		}
		if tail[len(tail)-1] != '\n' {
			last := bytes.LastIndexByte(tail, '\n')
			if last < 0 && int64(len(tail)) != size {
				return errors.New("statistics trailing record too large")
			}
			size = size - int64(len(tail)) + int64(last+1)
			if err := f.Truncate(size); err != nil {
				return err
			}
		}
	}
	for _, record := range records {
		b, err := json.Marshal(record)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		if size+int64(len(b)) > statsFileLimit {
			return errors.New("daily statistics file limit reached; remaining records discarded")
		}
		if _, err = f.Write(b); err != nil {
			return err
		}
		size += int64(len(b))
	}
	return nil
}
func statDate(name string) (time.Time, error) {
	if !strings.HasSuffix(name, ".jsonl") {
		return time.Time{}, errors.New("not a daily statistics file")
	}
	return time.Parse("2006-01-02", strings.TrimSuffix(name, ".jsonl"))
}
func (s *statsRecorder) prune(now time.Time) error {
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	cutoff := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -statsRetention+1)
	for _, f := range files {
		date, err := statDate(f.Name())
		if err == nil && date.Before(cutoff) {
			p := filepath.Join(s.dir, f.Name())
			if _, err := privateStatFile(p); err == nil {
				if err := os.Remove(p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (s *statsRecorder) run(stop <-chan struct{}, logger *log.Logger) {
	tick := time.NewTicker(statsEvery)
	defer tick.Stop()
	var lastError string
	flush := func() {
		if err := s.flush(time.Now()); err != nil {
			if lastError != err.Error() {
				logger.Printf("statistics: %v", err)
				lastError = err.Error()
			}
		} else {
			lastError = ""
		}
	}
	for {
		select {
		case <-tick.C:
			flush()
		case <-stop:
			flush()
			return
		}
	}
}

// ReadStatistics returns the retained local records for the latest UTC days.
// An incomplete final line (crash or concurrent append) is not a record.
func ReadStatistics(days int) ([]StatRecord, error) {
	return readStatistics(statisticsDir(), time.Now(), days)
}
func readStatistics(dir string, now time.Time, days int) ([]StatRecord, error) {
	if days < 1 || days > statsRetention {
		return nil, fmt.Errorf("days must be 1–%d", statsRetention)
	}
	if err := privateStatDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	cutoff := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -days+1)
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var records []StatRecord
	for _, entry := range files {
		date, err := statDate(entry.Name())
		if err != nil || date.Before(cutoff) || date.After(now.UTC().Truncate(24*time.Hour)) {
			continue
		}
		p := filepath.Join(dir, entry.Name())
		info, err := privateStatFile(p)
		if err != nil {
			return nil, err
		}
		if info.Size() > statsFileLimit {
			return nil, errors.New("statistics file exceeds size limit")
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		reader := bufio.NewReader(f)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				f.Close()
				if !errors.Is(err, io.EOF) {
					return nil, err
				}
				break
			}
			var r StatRecord
			if err := json.Unmarshal(line, &r); err != nil {
				f.Close()
				return nil, err
			}
			if !r.At.Before(cutoff) && !r.At.After(now) {
				records = append(records, r)
			}
		}
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].At.Before(records[j].At) })
	return records, nil
}
