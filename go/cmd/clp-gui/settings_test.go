package main

import (
	"os"
	"path/filepath"
	"testing"

	"proxai/internal/proxy"
)

func TestBundledCLIRenamedAndLegacyPaths(t *testing.T) {
	dir := t.TempDir()
	var err error
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	gui := filepath.Join(dir, "Proxai-gui")
	service := filepath.Join(dir, "Proxai-service")
	legacy := filepath.Join(dir, "proxai")
	for _, path := range []string{gui, legacy} {
		if err := os.WriteFile(path, nil, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if got := bundledCLI(gui); got != legacy {
		t.Fatalf("old bundle CLI = %q, want %q", got, legacy)
	}
	if err := os.WriteFile(service, nil, 0755); err != nil {
		t.Fatal(err)
	}
	if got := bundledCLI(gui); got != service {
		t.Fatalf("renamed CLI = %q, want %q", got, service)
	}
	alias := filepath.Join(dir, "clp-gui")
	if err := os.Symlink("Proxai-gui", alias); err != nil {
		t.Fatal(err)
	}
	if got := bundledCLI(alias); got != service {
		t.Fatalf("old GUI entry point CLI = %q, want %q", got, service)
	}
	if err := os.Remove(service); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if got := bundledCLI(gui); got != "" {
		t.Fatalf("missing CLI = %q", got)
	}
}

func TestServiceRepairReasonCompatibleWithOldDaemon(t *testing.T) {
	old := &proxy.Status{State: "running", Process: &proxy.ProcessInfo{User: "another-user"}}
	if needed, _ := serviceRepairReason(true, old, nil); needed {
		t.Fatal("healthy old/shared daemon must not be repaired automatically")
	}
	if needed, _ := serviceRepairReason(true, old, os.ErrPermission); !needed {
		t.Fatal("permission failure not detected")
	}
	old.Process.StorageError = "permission denied while saving routes"
	if needed, detail := serviceRepairReason(true, old, nil); !needed || detail == "" {
		t.Fatal("daemon storage failure not visible")
	}
	if needed, _ := serviceRepairReason(true, &proxy.Status{State: "stopped"}, nil); !needed {
		t.Fatal("missing installed daemon not detected")
	}
	if needed, _ := serviceRepairReason(false, nil, nil); needed {
		t.Fatal("fresh install must not prompt repair")
	}
	if needed, _ := serviceRepairReason(true, &proxy.Status{State: "foreign"}, nil); needed {
		t.Fatal("foreign process should not be repaired")
	}
}
