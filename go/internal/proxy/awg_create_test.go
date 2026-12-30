package proxy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

func createOnlyFixture(t *testing.T, existing bool) (*Daemon, []byte) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLP_KEY", filepath.Join(dir, "ssh", "key"))
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	key := mustJSON(HostKeyLine(signer.PublicKey()))
	cfgJSON := fmt.Sprintf(`{"version":1,"exit":"primary","listen":{"socks":"127.0.0.1:1080","http":"127.0.0.1:1090"},"servers":{"primary":{"exitServer":true,"city":"X","country":"XX","expectedIp":"192.0.2.1","host":"server.example","hostKey":%s},"alias":{"exitServer":false,"city":"Y","country":"YY","host":"SERVER.EXAMPLE.","port":22,"hostKey":%s},"other":{"exitServer":false,"city":"Z","country":"ZZ","host":"other.example","hostKey":%s}},"routes":[]}`, key, key, key)
	if existing {
		cfgJSON = strings.TrimSuffix(cfgJSON, "}") + `,"awgProfiles":{"owned":true},"awgServers":{"owned":"primary"},"awgExitIps":{"owned":"192.0.2.1"}}`
	}
	cfg, err := ParseConfig([]byte(cfgJSON))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "routes.json")
	if err = WriteConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(awgPath("owned")), 0700); err != nil {
		t.Fatal(err)
	}
	if existing {
		if err = os.WriteFile(awgPath("owned"), []byte("existing bytes must remain immutable"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return &Daemon{CfgPath: path, Log: log.New(io.Discard, "", 0), cfg: cfg, mode: "down"}, []byte(cfgJSON)
}

func TestCreateManagedAWGConflictsNeverOverwrite(t *testing.T) {
	d, _ := createOnlyFixture(t, true)
	before, err := os.ReadFile(d.CfgPath)
	if err != nil {
		t.Fatal(err)
	}
	original := &Tunnel{Cfg: d.cfg, chain: &chain{}}
	d.tunnel = original
	d.mode = "auto"
	d.stop = func() { t.Fatal("working route stopped") }
	for _, tc := range []struct{ name, server string }{
		{"owned", "primary"},    // same profile name/server
		{"owned", "other"},      // same profile name/different server
		{"new-name", "primary"}, // different profile name/same server
		{"new-alias", "alias"},  // equivalent configured SSH address
	} {
		t.Run(tc.name+"/"+tc.server, func(t *testing.T) {
			// Deliberately invalid candidate must not even be opened on conflict.
			if err := d.addAWGForServerMode(tc.name, []byte("different secret bytes"), tc.server, "192.0.2.2", true, ManagedAWGTargetIdentity(d.cfg.Servers[tc.server])); !errors.Is(err, ErrManagedAWGExists) {
				t.Fatal(err)
			}
			disk, err := os.ReadFile(d.CfgPath)
			if err != nil || !bytes.Equal(before, disk) {
				t.Fatal("configuration altered")
			}
			profile, err := os.ReadFile(awgPath("owned"))
			if err != nil || string(profile) != "existing bytes must remain immutable" {
				t.Fatal("profile altered")
			}
			if d.tunnel != original {
				t.Fatal("active route altered")
			}
		})
	}
	orphan := awgPath("orphan")
	if err = os.WriteFile(orphan, []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.addAWGForServerMode("orphan", []byte("candidate"), "other", "192.0.2.2", true, ManagedAWGTargetIdentity(d.cfg.Servers["other"])); !errors.Is(err, ErrManagedAWGExists) {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(orphan)
	if string(got) != "orphan" {
		t.Fatal("untracked profile overwritten")
	}
}

func TestCreateManagedAWGConcurrentSameServer(t *testing.T) {
	d, _ := createOnlyFixture(t, false)
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	valid := []byte(fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.4.0.2/32\nDNS=10.4.0.1\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:20111\nAllowedIPs=0.0.0.0/0\n", key, key))
	identities := map[string]string{"primary": ManagedAWGTargetIdentity(d.cfg.Servers["primary"]), "alias": ManagedAWGTargetIdentity(d.cfg.Servers["alias"])}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for name, server := range map[string]string{"primary-profile": "primary", "alias-profile": "alias"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- d.addAWGForServerMode(name, valid, server, "192.0.2.1", true, identities[server])
		}()
	}
	wg.Wait()
	close(results)
	wins, conflicts := 0, 0
	for err := range results {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrManagedAWGExists):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("wins=%d conflicts=%d", wins, conflicts)
	}
	cfg, err := LoadConfig(d.CfgPath)
	if err != nil || len(cfg.AWGProfiles) != 1 {
		t.Fatal("multiple persisted profiles")
	}
	for name := range cfg.AWGProfiles {
		got, err := os.ReadFile(awgPath(name))
		if err != nil || !bytes.Equal(got, valid) {
			t.Fatal("saved profile changed")
		}
	}
}

type createReply struct {
	status int
	body   string
}

func (r createReply) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != "POST" || req.URL.Path != "/awg/test/create" || req.URL.Query().Get("server") != "primary" || req.URL.Query().Get("target") != "fingerprint" {
		return nil, errors.New("incorrect create-only endpoint")
	}
	return &http.Response{StatusCode: r.status, Body: io.NopCloser(strings.NewReader(r.body)), Header: make(http.Header), Request: req}, nil
}
func TestManagedAWGCreateConflictStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{{200, "", nil}, {409, ErrManagedAWGExists.Error(), ErrManagedAWGExists}, {409, ErrManagedAWGTargetChanged.Error(), ErrManagedAWGTargetChanged}, {409, "unknown conflict", nil}, {404, "", nil}, {500, "", nil}, {400, "", nil}} {
		c := &Client{hc: &http.Client{Transport: createReply{tc.status, tc.body}}}
		err := c.AddManagedAWGIfAbsent("test", "primary", "192.0.2.1", "not sent externally", "fingerprint")
		if (err == nil) != (tc.status == 200) || errors.Is(err, ErrManagedAWGExists) != (tc.want == ErrManagedAWGExists) || errors.Is(err, ErrManagedAWGTargetChanged) != (tc.want == ErrManagedAWGTargetChanged) {
			t.Fatalf("HTTP %d: %v", tc.status, err)
		}
	}
}

func TestCreateManagedAWGRejectsReplacedTarget(t *testing.T) {
	d, _ := createOnlyFixture(t, false)
	expected := ManagedAWGTargetIdentity(d.cfg.Servers["primary"])
	draft := d.cfg.Draft()
	s := draft.Servers["primary"]
	s.Host = "replacement.example"
	draft.Servers["primary"] = s
	replacement, err := draft.Revalidate()
	if err != nil {
		t.Fatal(err)
	}
	if err = WriteConfig(d.CfgPath, replacement); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(d.CfgPath)
	if err = d.addAWGForServerMode("new-profile", []byte("invalid must not open"), "primary", "192.0.2.1", true, expected); !errors.Is(err, ErrManagedAWGTargetChanged) {
		t.Fatal(err)
	}
	if err = d.addAWGForServerMode("new-profile", []byte("invalid must not open"), "primary", "192.0.2.1", true, ""); !errors.Is(err, ErrManagedAWGTargetChanged) {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(d.CfgPath)
	if !bytes.Equal(before, after) {
		t.Fatal("configuration altered")
	}
	if _, err = os.Stat(awgPath("new-profile")); !os.IsNotExist(err) {
		t.Fatal("unexpected profile creation")
	}
}

func TestCurrentExitManualProfilePreserved(t *testing.T) {
	d, _ := createOnlyFixture(t, false)
	draft := d.cfg.Draft()
	draft.AWGProfiles = map[string]bool{"manual-different-name": false}
	next, err := draft.Revalidate()
	if err != nil {
		t.Fatal(err)
	}
	if err = WriteConfig(d.CfgPath, next); err != nil {
		t.Fatal(err)
	}
	if !HasAWGForTarget(next, "primary", next.Servers["primary"].Addr()) || HasAWGForTarget(next, "other", next.Servers["other"].Addr()) {
		t.Fatal("manual association not inferred")
	}
	if err = d.addAWGForServerMode("new-profile", []byte("invalid"), "primary", "192.0.2.1", true, ManagedAWGTargetIdentity(next.Servers["primary"])); !errors.Is(err, ErrManagedAWGExists) {
		t.Fatal(err)
	}
}
