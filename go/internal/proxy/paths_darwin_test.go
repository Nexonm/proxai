package proxy

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func runStorageFixtureCommand(t *testing.T, path string, args ...string) {
	t.Helper()
	if out, err := exec.Command(path, args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture operation: %v: %s", err, out)
	}
}

func TestConfigStorageDetectsTargetACLAndImmutableFlag(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("ACL fixture checks behavior as a regular daemon user")
	}
	for _, tc := range []struct {
		name, command string
		apply, undo   []string
	}{
		{"deny-delete", "/bin/chmod", []string{"+a", "everyone deny delete"}, []string{"-N"}},
		{"immutable", "/usr/bin/chflags", []string{"uchg"}, []string{"nouchg"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "routes.json")
			cfg := EmptyConfig()
			if err := WriteConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
			runStorageFixtureCommand(t, tc.command, append(tc.apply, path)...)
			// Cleanup runs even when a test assertion fails, and only touches this fixture.
			t.Cleanup(func() { runStorageFixtureCommand(t, tc.command, append(tc.undo, path)...) })
			if err := CheckConfigStorage(path); !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("startup check did not detect denied replacement: %v", err)
			}
			if err := WriteConfig(path, cfg); !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("expected actual write denial: %v", err)
			}
			if _, err := LoadConfig(path); err != nil {
				t.Fatal(err)
			}
			runStorageFixtureCommand(t, tc.command, append(tc.undo, path)...)
			if err := CheckConfigStorage(path); err != nil {
				t.Fatal(err)
			}
			if err := WriteConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDaemonConfigStorageErrorOnActualWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("ACL fixture checks behavior as a regular daemon user")
	}
	path := filepath.Join(t.TempDir(), "routes.json")
	cfg := EmptyConfig()
	cfg.Listen.SOCKS = "127.0.0.1:39181"
	cfg.Listen.HTTP = "127.0.0.1:39182"
	if err := WriteConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{CfgPath: path, cfg: cfg, mode: "down", storageError: "private storage failure"}
	runStorageFixtureCommand(t, "/bin/chmod", "+a", "everyone deny delete", path)
	t.Cleanup(func() { runStorageFixtureCommand(t, "/bin/chmod", "-N", path) })
	if err := d.writeConfig(cfg); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("expected permission failure: %v", err)
	}
	if got := d.Status(false).Process.StorageError; got == "" || got == "private storage failure" {
		t.Fatalf("expected new config failure, got %q", got)
	}
	runStorageFixtureCommand(t, "/bin/chmod", "-N", path)
	if err := d.writeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := d.Status(false).Process.StorageError; got != "private storage failure" {
		t.Fatalf("successful config save lost private storage failure: %q", got)
	}
}
