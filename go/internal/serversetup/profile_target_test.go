package serversetup

import (
	"proxai/internal/proxy"
	"testing"
)

func TestMissingAWGProfileEligibilityAndUniqueName(t *testing.T) {
	c := &proxy.Config{Servers: map[string]proxy.Server{"old": {Host: "192.0.2.1"}, "new": {Host: "192.0.2.2"}}, AWGServers: map[string]string{"old-peer": "old"}, AWGProfiles: map[string]bool{"old-peer": false, "manual": true}}
	if !ExistingAWG(c, "old", "192.0.2.1:22") || !ExistingAWG(c, "alias", "192.0.2.1:22") || !ExistingAWG(c, "manual", "192.0.2.3:22") {
		t.Fatal("existing disabled/imported/aliased profile not protected")
	}
	if ExistingAWG(c, "new", "192.0.2.2:22") {
		t.Fatal("missing profile incorrectly blocked")
	}
	p, err := NewAWGProfileName(c, "new")
	if err != nil {
		t.Fatal(err)
	}
	c.AWGProfiles[p] = false
	q, err := NewAWGProfileName(c, "new")
	if err != nil || q == p || proxy.ValidServerName(q) != nil {
		t.Fatal("name reused", err)
	}
}

func TestRelayEligibleForIndependentAWGUpgrade(t *testing.T) {
	relay := false
	exit := true
	srv := proxy.Server{Host: "192.0.2.9", HostKey: "fake-key", ExitServer: &relay}
	c := &proxy.Config{Servers: map[string]proxy.Server{"relay": srv}}
	if !UpgradeAWGTargetUnchanged(c, "relay", srv) || ExistingAWG(c, "relay", srv.Addr()) {
		t.Fatal("relay wrongly excluded")
	}
	changed := srv
	changed.ExitServer = &exit
	c.Servers["relay"] = changed
	if UpgradeAWGTargetUnchanged(c, "relay", srv) {
		t.Fatal("configuration change not detected")
	}
}

func TestManualAWGImportPreservedForSelectedExit(t *testing.T) {
	exit := true
	draft := proxy.EmptyConfig().Draft()
	draft.Servers = map[string]proxy.Server{"active": {Host: "192.0.2.1", ExpectedIP: "192.0.2.1", ExitServer: &exit, City: "Test", Country: "XX", HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}}
	draft.ActiveExit = "active"
	draft.AWGProfiles = map[string]bool{"manual": false}
	cfg, err := draft.Revalidate()
	if err != nil {
		t.Fatal(err)
	}
	if !ExistingAWG(cfg, "active", "192.0.2.1:22") || !ExistingAWG(cfg, "alias", "192.0.2.1:22") {
		t.Fatal("unassociated imported profile not preserved for active exit")
	}
}
