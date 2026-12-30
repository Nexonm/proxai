package proxy

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testRuntime(t *testing.T) runtimeLocation {
	t.Helper()
	p, err := os.MkdirTemp("/tmp", "proxai-ipc-unit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(p) })
	t.Setenv("CLP_RUNTIME_DIR", p)
	r, err := currentRuntime()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRuntimeRejectsUnprotectedDirectory(t *testing.T) {
	r := testRuntime(t)
	if err := os.Chmod(r.dir, 0777); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenRuntime(r); err == nil {
		t.Fatal("world-writable directory accepted")
	}
	if _, err := r.dial(t.Context(), 0); err == nil {
		t.Fatal("client accepted unsafe directory")
	}
	if err := os.Chmod(r.dir, 0700); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("/bin/chmod", "+a", "everyone allow add_file", r.dir).CombinedOutput(); err != nil {
		t.Fatalf("fixture ACL: %v %s", err, output)
	}
	if _, _, err := listenRuntime(r); err == nil {
		t.Fatal("ACL-granted writes accepted")
	}
}

func TestRuntimeRejectsSymlink(t *testing.T) {
	r := testRuntime(t)
	real := r.dir
	r.dir = filepath.Join(real, "linked")
	if err := os.Symlink(real, r.dir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenRuntime(r); err == nil {
		t.Fatal("symlink directory accepted")
	}
}

func TestRuntimeNeverRemovesNonSocket(t *testing.T) {
	r := testRuntime(t)
	sentinel := filepath.Join(r.dir, "sentinel")
	if err := os.WriteFile(sentinel, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, r.socket()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenRuntime(r); err == nil {
		t.Fatal("symlink socket accepted")
	}
	if link, err := os.Readlink(r.socket()); err != nil || link != sentinel {
		t.Fatal("unsafe link removed")
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "safe" {
		t.Fatal("target modified")
	}
	if err := os.Remove(r.socket()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.socket(), []byte("not socket"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenRuntime(r); err == nil {
		t.Fatal("regular file accepted as stale socket")
	}
	if data, _ := os.ReadFile(r.socket()); string(data) != "not socket" {
		t.Fatal("regular file removed")
	}
}

func TestRuntimePeerAndLock(t *testing.T) {
	r := testRuntime(t)
	ln, release, err := listenRuntime(r)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer ln.Close()
	if _, _, err := listenRuntime(r); err == nil {
		t.Fatal("second daemon acquired lock")
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := r.dial(ctx, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	uid, pid, err := peerIdentity(c)
	c.Close()
	if err != nil || uid != os.Geteuid() || pid != os.Getpid() {
		t.Fatalf("kernel peer mismatch: %d %d %v", uid, pid, err)
	}
	if c, err = r.dial(ctx, os.Getpid()+1); err == nil {
		c.Close()
		t.Fatal("wrong PID accepted")
	}
	if fi, err := os.Stat(r.socket()); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("private socket permissions", err)
	}
}

func TestRuntimeSafelyRecoversStaleSocket(t *testing.T) {
	r := testRuntime(t)
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: r.socket(), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	old.Close()
	ln, release, err := listenRuntime(r)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	release()
	if _, err := os.Lstat(r.socket()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("listener left socket", err)
	}
}

func TestRuntimeLogAndModeDoNotFollowLinks(t *testing.T) {
	r := testRuntime(t)
	target := filepath.Join(r.dir, "target")
	if err := os.WriteFile(target, []byte("sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, r.log); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenLog(true); err == nil {
		f.Close()
		t.Fatal("opened symlink log")
	}
	if err := os.Remove(r.log); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, r.log); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenLog(true); err == nil {
		f.Close()
		t.Fatal("opened hard-linked log")
	}
	if err := os.Symlink(target, filepath.Join(r.dir, "mode")); err != nil {
		t.Fatal(err)
	}
	if err := WriteMode("down"); err != nil {
		t.Fatal(err)
	}
	if ReadMode() != "down" {
		t.Fatal("mode not saved")
	}
	if data, _ := os.ReadFile(target); string(data) != "sentinel" {
		t.Fatal("target modified")
	}
}

func TestPlistFieldsUseOnlyTopLevelIdentity(t *testing.T) {
	data := `<plist><dict><key>EnvironmentVariables</key><dict><key>UserName</key><string>fake</string></dict><key>UserName</key><string>daemon</string><key>StandardErrorPath</key><string>secure.log</string></dict></plist>`
	fields, err := plistFields(strings.NewReader(data))
	if err != nil || fields["UserName"] != "daemon" || fields["StandardErrorPath"] != "secure.log" {
		t.Fatal(fields, err)
	}
	duplicate := strings.Replace(data, "</dict></plist>", "<key>UserName</key><string>duplicate</string></dict></plist>", 1)
	if _, err := plistFields(strings.NewReader(duplicate)); err == nil {
		t.Fatal("duplicate account accepted")
	}
}

func TestRuntimeRejectsForeignOwnerAndUnsafeMode(t *testing.T) {
	r := testRuntime(t)
	wrong := r
	wrong.uid++
	if err := wrong.validate(); err == nil {
		t.Fatal("foreign-owned directory accepted")
	}
	if err := os.Symlink(filepath.Join(r.dir, "missing"), filepath.Join(r.dir, "mode")); err != nil {
		t.Fatal(err)
	}
	if got := ReadMode(); got != "down" {
		t.Fatal("unsafe mode should fail closed", got)
	}
}

func TestProvisionDoesNotRepairExistingUnsafeEntry(t *testing.T) {
	r := testRuntime(t)
	target := filepath.Join(r.dir, "target")
	if err := os.WriteFile(target, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(r.dir, "log")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := createServiceEntry(link, os.Geteuid(), os.Getegid(), false); err == nil {
		t.Fatal("unsafe existing log accepted")
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatal("unsafe entry removed or modified")
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("target permissions modified")
	}
}
