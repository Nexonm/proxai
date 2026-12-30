package main

import (
	"proxai/internal/proxy"
	"testing"
)

func TestLocalChecksSkipAWGSafely(t *testing.T) {
	cfg := &proxy.Config{}
	routes := []*proxy.Route{{Name: "a", AWG: "shared"}, {Name: "b"}, {Name: "c", AWG: "other"}, {Name: "d"}}
	results := localSSHChecks(cfg, routes, func(_ *proxy.Config, rs []*proxy.Route) []proxy.CheckResult {
		if len(rs) != 2 || rs[0].Name != "b" || rs[1].Name != "d" {
			t.Fatal("non-SSH leaked to fallback")
		}
		return []proxy.CheckResult{{Route: "b", OK: true}, {Route: "d", Error: "failure"}}
	})
	if len(results) != 4 || !results[0].Skipped || results[0].OK || !results[2].Skipped || !results[1].OK || results[3].Error != "failure" {
		t.Fatalf("%+v", results)
	}
}

func TestExistingAWGAssociationPreserved(t *testing.T) {
	cfg := &proxy.Config{AWGServers: map[string]string{"old-peer": "old"}, Servers: map[string]proxy.Server{"old": {Host: "192.0.2.1"}, "other": {Host: "192.0.2.2"}}}
	if !hasExistingAWG(cfg, "old", "192.0.2.1:22") || !hasExistingAWG(cfg, "renamed", "192.0.2.1:22") || hasExistingAWG(cfg, "new", "192.0.2.2:22") {
		t.Fatal("wrong preservation decision")
	}
}
