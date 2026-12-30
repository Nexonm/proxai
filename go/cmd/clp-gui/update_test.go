package main

import (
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
