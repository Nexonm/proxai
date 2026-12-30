//go:build darwin && cgo

package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"proxai/internal/proxy"
)

func TestRepairStorageMigratedACLAndRollback(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("test needs regular user for deny ACL")
	}
	dir, files := fixtureStorage(t)
	if out, err := exec.Command("/bin/chmod", "+a", "everyone deny add_file", dir).CombinedOutput(); err != nil {
		t.Fatalf("fixture ACL: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", dir).Run() })
	path := filepath.Join(dir, "routes.json")
	if err := proxy.CheckConfigStorage(path); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("expected ACL denial: %v", err)
	}
	uid, gid := testTarget(t)
	for _, success := range []bool{false, true} {
		_, r, err := prepareStorage(path, uid, gid)
		if err != nil {
			t.Fatal(err)
		}
		if err := proxy.CheckConfigStorage(path); err != nil {
			t.Fatalf("repair didn't remove stale ACL: %v", err)
		}
		if err := r.finish(success); err != nil {
			t.Fatal(err)
		}
		if !success {
			if err := proxy.CheckConfigStorage(path); !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("rollback did not restore ACL: %v", err)
			}
		}
	}
	assertFileBytes(t, dir, files)
	if err := proxy.CheckConfigStorage(path); err != nil {
		t.Fatal(err)
	}
}

func TestRepairStorageTargetDeleteACLAndRollback(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("test needs regular user for deny ACL")
	}
	dir, files := fixtureStorage(t)
	path := filepath.Join(dir, "routes.json")
	if out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture ACL: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", path).Run() })
	uid, gid := testTarget(t)
	for _, success := range []bool{false, true} {
		if err := proxy.CheckConfigStorage(path); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("expected replacement denial: %v", err)
		}
		_, r, err := prepareStorage(path, uid, gid)
		if err != nil {
			t.Fatal(err)
		}
		if err := proxy.CheckConfigStorage(path); err != nil {
			_ = r.finish(false)
			t.Fatalf("repair didn't remove stale destination ACL: %v", err)
		}
		if err := r.finish(success); err != nil {
			t.Fatal(err)
		}
	}
	assertFileBytes(t, dir, files)
	if err := proxy.WriteConfig(path, proxy.EmptyConfig()); err != nil {
		t.Fatal(err)
	}
}
