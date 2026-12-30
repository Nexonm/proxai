package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"proxai/internal/proxy"
	"proxai/internal/serversetup"
)

// Runs only against a disposable Debian container. A reverse SSH forward
// provides the test container with the already-running local exit proxy; the
// container's test-only NAT sends its HTTPS connections through that proxy.
func TestGUIProvisionAndCodexAWG(t *testing.T) {
	if os.Getenv("CLP_AWG_GUI_E2E") != "1" {
		t.Skip("requires disposable AWG test container and local exit proxy")
	}
	sshPort := 39222
	udpPort := 39073
	if v := os.Getenv("CLP_AWG_SSH_PORT"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil {
			t.Fatal(e)
		}
		sshPort = n
	}
	if v := os.Getenv("CLP_AWG_UDP_PORT"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil {
			t.Fatal(e)
		}
		udpPort = n
	}
	binaryDir := os.Getenv("CLP_AWG_BINARY_DIR")
	if binaryDir == "" {
		binaryDir = "/tmp/clp-awg-lab/resources"
	}
	container := os.Getenv("CLP_AWG_CONTAINER")
	if container == "" {
		container = "claude-proxy-awg-lab-20261213"
	}
	target := serversetup.Target{Addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), Login: "root", Password: "clp-test-password"}
	hostKey, err := serversetup.ProbeHostKey(target.Addr)
	if err != nil {
		t.Fatal(err)
	}
	sshClient, err := serversetup.Connect(target, hostKey)
	if err != nil {
		t.Fatal(err)
	}
	defer sshClient.Close()
	reverse, err := sshClient.Listen("tcp", "127.0.0.1:39101")
	if err != nil {
		t.Fatal(err)
	}
	defer reverse.Close()
	go func() {
		for {
			c, e := reverse.Accept()
			if e != nil {
				return
			}
			go func() {
				defer c.Close()
				up, e := net.DialTimeout("tcp", "127.0.0.1:1090", 5*time.Second)
				if e != nil {
					return
				}
				defer up.Close()
				go io.Copy(up, c)
				io.Copy(c, up)
			}()
		}
	}()
	dir := t.TempDir()
	runtimeDir, err := os.MkdirTemp("/tmp", "clp-awg-gui-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runtimeDir)
	t.Setenv("CLP_CONFIG", filepath.Join(dir, "routes.json"))
	t.Setenv("CLP_KEY", filepath.Join(dir, "ssh", "key"))
	t.Setenv("CLP_RUNTIME_DIR", runtimeDir)
	free := func() string {
		l, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		a := l.Addr().String()
		l.Close()
		return a
	}
	cfg := proxy.EmptyConfig()
	cfg.Listen.SOCKS = free()
	cfg.Listen.HTTP = free()
	if err = proxy.WriteConfig(proxy.ConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	d := &proxy.Daemon{CfgPath: proxy.ConfigPath(), Log: log.New(io.Discard, "", 0)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Serve(ctx, true) }()
	defer func() { cancel(); <-done }()
	client := proxy.NewClient()
	deadline := time.Now().Add(5 * time.Second)
	for !client.Alive() {
		if time.Now().After(deadline) {
			t.Fatal("daemon did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	g := &GUI{client: client, cfg: cfg, awgSetupOptions: serversetup.AWGOptions{BinaryDir: binaryDir}}
	probe := g.ServerProbe("127.0.0.1", sshPort, "")
	if probe.Err != nil {
		t.Fatal(probe.Err)
	}
	setup := g.ServerSetup(SetupRequest{Host: "127.0.0.1", Port: sshPort, AWGPort: udpPort, Login: "root", Password: "clp-test-password", HostKey: probe.HostKey, Role: "exit"})
	if setup.Err != nil {
		t.Fatalf("server setup: %v", setup.Err)
	}
	save := g.ServerSave(SaveRequest{Name: "lab", Host: "127.0.0.1", Port: sshPort, HostKey: probe.HostKey, Role: "exit", City: "Test", Country: "XX", ExpectedIP: setup.Facts["public_ip"]})
	if save.Error != "" || !save.AWGReady {
		t.Fatalf("save server: %s (%+v); AWG: %s", save.Error, save.Check, save.AWGWarning)
	}
	routes := g.Routes()
	found := false
	for _, r := range routes.Routes {
		if r.Name == "awg-lab" && r.Kind == "awg" && r.AWGAuto {
			found = true
		}
	}
	if !found {
		t.Fatalf("managed AWG missing from GUI routes: %+v", routes.Routes)
	}
	verify := func(route string) {
		t.Helper()
		if err := g.Up(route); err != nil {
			t.Fatalf("select %s: %v", route, err)
		}
		u, _ := url.Parse("http://" + cfg.Listen.HTTP)
		hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 20 * time.Second}
		resp, e := hc.Get("https://api.ipify.org")
		if e != nil {
			t.Fatalf("%s HTTPS: %v", route, e)
		}
		b, e := io.ReadAll(io.LimitReader(resp.Body, 128))
		resp.Body.Close()
		if e != nil || strings.TrimSpace(string(b)) != setup.Facts["public_ip"] {
			t.Fatalf("%s exit IP mismatch", route)
		}
	}
	verify("direct")
	verify("awg-lab")
	work := filepath.Join(dir, "java-work")
	if err = os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	taskCtx, taskCancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer taskCancel()
	cmd := exec.CommandContext(taskCtx, "codex", "exec", "--skip-git-repo-check", "-c", `approval_policy="never"`, "--sandbox", "workspace-write", "-C", work, "Create Apples.java: a Java program that prints 2 + 3 apples as 5. Compile and run it. Do not modify anything else.")
	addr := "http://" + cfg.Listen.HTTP
	cmd.Env = append(os.Environ(), "HTTP_PROXY="+addr, "HTTPS_PROXY="+addr, "http_proxy="+addr, "https_proxy="+addr, "ALL_PROXY=", "all_proxy=", "NO_PROXY=", "no_proxy=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if len(out) > 6000 {
			out = out[len(out)-6000:]
		}
		t.Fatalf("Codex through AWG: %v\n%s", err, out)
	}
	javac := exec.Command("javac", "Apples.java")
	javac.Dir = work
	if out, err := javac.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v %s", err, out)
	}
	out, err = exec.Command("java", "-cp", work, "Apples").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "5") {
		t.Fatalf("run: %v %s", err, out)
	}
	blockSSH := exec.Command("docker", "exec", container, "iptables", "-I", "INPUT", "1", "-p", "tcp", "--dport", "22", "-m", "conntrack", "--ctstate", "NEW", "-j", "REJECT", "--reject-with", "tcp-reset")
	if out, e := blockSSH.CombinedOutput(); e != nil {
		t.Fatalf("block test SSH: %v %s", e, out)
	}
	if err = g.Up(""); err != nil {
		t.Fatalf("auto fallback to AWG: %v", err)
	}
	statusAWG, err := client.Status(false)
	if err != nil || statusAWG.Route == nil || statusAWG.Route.Name != "awg-lab" {
		t.Fatalf("auto did not fall back to AWG: %+v %v", statusAWG, err)
	}
	unblockSSH := exec.Command("docker", "exec", container, "iptables", "-D", "INPUT", "-p", "tcp", "--dport", "22", "-m", "conntrack", "--ctstate", "NEW", "-j", "REJECT", "--reject-with", "tcp-reset")
	if out, e := unblockSSH.CombinedOutput(); e != nil {
		t.Fatalf("restore test SSH: %v %s", e, out)
	}
	if err = g.SetOrder([]string{"awg-lab", "direct"}); err != nil {
		t.Fatal(err)
	}
	stopCommand := `for f in /run/claude-proxy-awg-*.pid; do kill "$(cat "$f")"; done`
	if os.Getenv("CLP_AWG_REAL_SYSTEMD") == "1" {
		stopCommand = `for f in /etc/systemd/system/proxai-awg-*.service; do [ -e "$f" ] && systemctl stop "$(basename "$f")"; done`
	}
	stop := exec.Command("docker", "exec", container, "sh", "-c", stopCommand)
	if out, err := stop.CombinedOutput(); err != nil {
		t.Fatalf("stop AWG: %v %s", err, out)
	}
	if err = g.Up(""); err != nil {
		t.Fatalf("auto fallback: %v", err)
	}
	status, err := client.Status(false)
	if err != nil || status.Route == nil || status.Route.Name != "direct" {
		t.Fatalf("auto did not fall back to SSH: %+v %v", status, err)
	}
	if err := g.ServerRemove("lab", true, "root", "clp-test-password"); err != nil {
		t.Fatalf("remove and revoke: %v", err)
	}
	verifyClean := exec.Command("docker", "exec", container, "sh", "-c", `test -z "$(find /etc/systemd/system -maxdepth 1 -name 'proxai-awg-*.service' -print)"`)
	if out, err := verifyClean.CombinedOutput(); err != nil {
		t.Fatalf("server AWG was not removed: %v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "ssh", "awg", "lab.conf")); !os.IsNotExist(err) {
		t.Fatalf("local AWG key remains: %v", err)
	}
	makeUser := exec.Command("docker", "exec", container, "sh", "-c", `useradd -m -s /bin/sh clptest && echo 'clptest:clp-test-password' | chpasswd && usermod -aG sudo clptest`)
	if out, e := makeUser.CombinedOutput(); e != nil {
		t.Fatalf("create test sudo user: %v %s", e, out)
	}
	again := g.ServerSetup(SetupRequest{Host: "127.0.0.1", Port: sshPort, Login: "clptest", Password: "clp-test-password", HostKey: probe.HostKey, Role: "exit"})
	if again.Err != nil {
		t.Fatalf("setup for cancellation: %v", again.Err)
	}
	g.ServerCancel()
	cancelled := exec.Command("docker", "exec", container, "sh", "-c", `test -z "$(find /etc/systemd/system -maxdepth 1 -name 'proxai-awg-*.service' -print)"`)
	if out, err := cancelled.CombinedOutput(); err != nil {
		t.Fatalf("cancelled service remains: %v %s", err, out)
	}
	t.Logf("GUI provisioned SSH + AWG, Codex compiled and ran Apples.java through AWG, Auto fell back in both directions, sudo setup worked, and revoke/cancel removed AWG (exit %s)", fmt.Sprint(status.Route.Name))
}
