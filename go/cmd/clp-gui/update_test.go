package main

import (
	"errors"
	"sync"
	"testing"

	"proxai/internal/updater"
)

func TestUpdateOperationIsExclusive(t *testing.T) {
	g := &GUI{}
	var wg sync.WaitGroup
	results := make(chan bool, 32)
	for range 32 {
		wg.Go(func() { results <- g.beginUpdate("checking") })
	}
	wg.Wait()
	close(results)
	n := 0
	for started := range results {
		if started {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("got %d concurrent update operations", n)
	}
	if got := g.UpdateInfo().State; got != "checking" {
		t.Fatalf("state %q", got)
	}
	g.finishUpdate(UpdateInfo{State: "current"}, nil)
	if !g.beginUpdate("downloading") {
		t.Fatal("finished check did not release update operation")
	}
}

func TestUpdateInfoPreservesPlainTextAndArtifactSize(t *testing.T) {
	u := &updater.Update{Manifest: updater.Manifest{Version: "0.3.1", Notes: "<script>not HTML</script>"}, Artifact: updater.Artifact{Size: 20123456}}
	g := &GUI{}
	g.finishUpdate(updateInfoFor(u, "available"), u)
	got := g.UpdateInfo()
	if got.State != "available" || got.Version != "0.3.1" || got.Notes != u.Manifest.Notes || got.Size != u.Artifact.Size {
		t.Fatalf("wrong update info: %+v", got)
	}
	g.finishUpdate(UpdateInfo{State: "unavailable", Error: "network unavailable"}, nil)
	got = g.UpdateInfo()
	if got.Version != "" || g.updates.candidate != nil {
		t.Fatal("failed check retained an old candidate")
	}
}

func TestUpdateCheckNotifications(t *testing.T) {
	candidate := &updater.Update{Manifest: updater.Manifest{Version: "0.3.1"}}
	for _, tc := range []struct {
		name                                   string
		automatic, enabled, disableDuringCheck bool
		candidate                              *updater.Update
		err                                    error
		wantState                              string
		wantChecks, wantNotifications          int
	}{
		{"automatic enabled", true, true, false, candidate, nil, "available", 1, 1},
		{"manual enabled", false, true, false, candidate, nil, "available", 1, 0},
		{"manual disabled", false, false, false, candidate, nil, "available", 1, 0},
		{"automatic disabled", true, false, false, candidate, nil, "idle", 0, 0},
		{"disabled during check", true, true, true, candidate, nil, "available", 1, 0},
		{"current", true, true, false, nil, nil, "current", 1, 0},
		{"incompatible", true, true, false, nil, updater.ErrIncompatible, "incompatible", 1, 0},
		{"failed", true, true, false, candidate, errors.New("signature rejected"), "unavailable", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &GUI{settings: Settings{AutoCheckUpdates: tc.enabled}}
			checks, notifications := 0, 0
			info := g.checkForUpdates(tc.automatic, func() (*updater.Update, error) {
				checks++
				if tc.disableDuringCheck {
					g.mu.Lock()
					g.settings.AutoCheckUpdates = false
					g.mu.Unlock()
				}
				return tc.candidate, tc.err
			}, func(version string) {
				notifications++
				if version != "0.3.1" {
					t.Fatalf("notification version %s", version)
				}
			})
			if info.State != tc.wantState || checks != tc.wantChecks || notifications != tc.wantNotifications {
				t.Fatalf("state=%s checks=%d notifications=%d", info.State, checks, notifications)
			}
			if tc.err != nil && (info.Version != "" || g.updates.candidate != nil) {
				t.Fatal("failed check retained an offer")
			}
		})
	}
}
