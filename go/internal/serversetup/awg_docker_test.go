package serversetup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"golang.org/x/crypto/ssh"
	"io"
	"net"
	"net/http"
	"os"
	"proxai/internal/awg"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDockerProvisionAWG(t *testing.T) {
	if os.Getenv("CLP_AWG_DOCKER_E2E") != "1" {
		t.Skip("requires disposable SSH container and packaged Linux server")
	}
	sshPort := os.Getenv("CLP_AWG_SSH_PORT")
	if sshPort == "" {
		sshPort = "39222"
	}
	udpPort := 39073
	if os.Getenv("CLP_AWG_UDP_PORT") != "" {
		v, e := strconv.Atoi(os.Getenv("CLP_AWG_UDP_PORT"))
		if e != nil {
			t.Fatal(e)
		}
		udpPort = v
	}
	target := Target{Addr: net.JoinHostPort("127.0.0.1", sshPort), Login: "root", Password: "clp-test-password"}
	key, err := ProbeHostKey(target.Addr)
	if err != nil {
		t.Fatal(err)
	}
	client, err := Connect(target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, err = Run(ctx, client, target, "setup", Options{PubKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk))), Role: "relay"}, func(e Event) {
		if e.Kind == "fail" {
			t.Logf("setup failed: %s", e.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	var assignedPort int
	profile, err := ProvisionAWG(ctx, client, target, "127.0.0.1", AWGOptions{AssignedPort: &assignedPort, BinaryDir: func() string {
		if d := os.Getenv("CLP_AWG_BINARY_DIR"); d != "" {
			return d
		}
		return "/tmp/clp-awg-lab/resources"
	}(), Port: udpPort, AppPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))}, func(e Event) { t.Logf("%s: %s", e.Kind, e.Text) })
	if err != nil {
		t.Fatal(err)
	}
	if udpPort == 0 && assignedPort != 51820 {
		t.Fatalf("default UDP port: got %d, want 51820", assignedPort)
	}
	tunnel, err := awg.Open(profile)
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	h := &http.Client{Transport: &http.Transport{DialContext: tunnel.DialContext, Proxy: nil}, Timeout: 20 * time.Second}
	resp, err := h.Get("https://api.ipify.org")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("exit status %d: %s %v", resp.StatusCode, data, err)
	}
	if os.Getenv("CLP_AWG_REAL_SYSTEMD") == "1" {
		unit, e := remoteOutput(client, `systemctl list-units --all --state=running --no-legend 'proxai-awg-*' | awk 'NR==1 {print $1}'`)
		if e != nil || unit == "" {
			t.Fatalf("service not found: %v", e)
		}
		if out, e := remoteOutput(client, "systemctl is-enabled "+unit+" && systemctl restart "+unit+" && systemctl is-active "+unit); e != nil {
			t.Fatalf("service persistence: %v %s", e, out)
		}
		if _, e := VerifyAWG(ctx, profile, ""); e != nil {
			t.Fatalf("AWG after service restart: %v", e)
		}
	}
	_, err = Run(ctx, client, target, "revoke", Options{PubKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))}, func(Event) {})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	t.Logf("AWG over SSH-provisioned Docker server reached external HTTPS (%d bytes)", len(data))
}
