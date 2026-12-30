package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDeviceExit(t *testing.T) {
	signals := make(chan os.Signal, 1)
	stopped := make(chan struct{})
	close(stopped)
	if err := waitForDevice(signals, stopped); err == nil || !strings.Contains(err.Error(), "unexpectedly") {
		t.Fatalf("fatal device close: %v", err)
	}
	stopped = make(chan struct{})
	signals <- os.Interrupt
	if err := waitForDevice(signals, stopped); err != nil {
		t.Fatalf("graceful exit: %v", err)
	}
}

func TestNotifyReadiness(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := notifyReady(); err != nil {
		t.Fatal(err)
	}
	// Unix sockets have a small path limit, so use a short temp directory.
	dir, err := os.MkdirTemp("/tmp", "pawg-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "notify.sock")
	server, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	t.Setenv("NOTIFY_SOCKET", path)
	if err := notifyReady(); err != nil {
		t.Fatal(err)
	}
	server.SetReadDeadline(time.Now().Add(time.Second))
	b := make([]byte, 32)
	n, _, err := server.ReadFrom(b)
	if err != nil || string(b[:n]) != "READY=1" {
		t.Fatalf("notify %q: %v", b[:n], err)
	}
}
