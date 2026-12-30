package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/sys/unix"
	"proxai/internal/proxy"
)

func fixtureStorage(t *testing.T) (string, map[string][]byte) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "proxai")
	if err := os.MkdirAll(filepath.Join(dir, "ssh", "awg"), 0755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(proxy.EmptyConfig())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"routes.json": data, "ssh/id_ed25519": []byte("fixture-only-private-key"), "ssh/id_ed25519.pub": []byte("fixture-public"), "ssh/awg/fixture.conf": []byte("fixture-only-awg"), "unrelated.txt": []byte("keep")}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0664); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{dir, filepath.Join(dir, "ssh"), filepath.Join(dir, "ssh", "awg")} {
		if err := os.Chmod(path, 0775); err != nil {
			t.Fatal(err)
		}
	}
	return dir, files
}

func testTarget(t *testing.T) (int, int) {
	t.Helper()
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = 501, 20
	}
	return uid, gid
}
func modeAt(t *testing.T, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}
func assertFileBytes(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("changed %s: %v", name, err)
		}
	}
}

func TestRepairStoragePreservesDataAndIsIdempotent(t *testing.T) {
	dir, files := fixtureStorage(t)
	uid, gid := testTarget(t)
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if os.Geteuid() != 0 {
		if err := proxy.CheckConfigStorage(filepath.Join(dir, "routes.json")); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("expected reproduced denied write: %v", err)
		}
	}
	for range 2 {
		cfg, r, err := prepareStorage(filepath.Join(dir, "routes.json"), uid, gid)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Version != 1 {
			t.Fatal(cfg.Version)
		}
		if err = r.finish(true); err != nil {
			t.Fatal(err)
		}
		for name, mode := range map[string]fs.FileMode{".": 0755, "routes.json": 0644, "ssh": 0700, "ssh/id_ed25519": 0600, "ssh/id_ed25519.pub": 0644, "ssh/awg": 0700, "ssh/awg/fixture.conf": 0600} {
			if got := modeAt(t, filepath.Join(dir, name)); got != mode {
				t.Fatalf("%s: %o != %o", name, got, mode)
			}
		}
		assertFileBytes(t, dir, files)
	}
	if os.Geteuid() != 0 {
		if err := proxy.CheckConfigStorage(filepath.Join(dir, "routes.json")); err != nil {
			t.Fatal(err)
		}
		if err := proxy.WriteConfig(filepath.Join(dir, "routes.json"), proxy.EmptyConfig()); err != nil {
			t.Fatal(err)
		}
		if got := modeAt(t, filepath.Join(dir, "routes.json")); got != 0644 {
			t.Fatalf("next save made config writable: %o", got)
		}
	}
}

func TestRepairStorageRollbackRestoresModesAndData(t *testing.T) {
	dir, files := fixtureStorage(t)
	uid, gid := testTarget(t)
	old := map[string]fs.FileMode{}
	for _, path := range []string{".", "routes.json", "ssh", "ssh/id_ed25519", "ssh/awg", "ssh/awg/fixture.conf"} {
		old[path] = modeAt(t, filepath.Join(dir, path))
	}
	_, r, err := prepareStorage(filepath.Join(dir, "routes.json"), uid, gid)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.finish(false); err != nil {
		t.Fatal(err)
	}
	for path, want := range old {
		if got := modeAt(t, filepath.Join(dir, path)); got != want {
			t.Fatalf("%s: %o != %o", path, got, want)
		}
	}
	assertFileBytes(t, dir, files)
}

func TestRepairStorageFreshInstallAndRollback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	uid, gid := testTarget(t)
	for _, success := range []bool{false, true} {
		cfg, r, err := prepareStorage(filepath.Join(dir, "routes.json"), uid, gid)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Version != 1 || len(cfg.Servers) != 0 {
			t.Fatal("not empty config")
		}
		if err = r.finish(success); err != nil {
			t.Fatal(err)
		}
		if !success {
			if _, err = os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("rollback left directory: %v", err)
			}
		} else {
			if _, err = proxy.LoadConfig(filepath.Join(dir, "routes.json")); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRepairStorageRejectsLinksBeforeChangingAnything(t *testing.T) {
	for _, kind := range []string{"symlink config", "symlink key", "hardlink key", "symlink root"} {
		t.Run(kind, func(t *testing.T) {
			dir, files := fixtureStorage(t)
			uid, gid := testTarget(t)
			outside := filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(outside, []byte("untouched"), 0600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dir, "ssh/id_ed25519")
			if kind == "symlink config" {
				target = filepath.Join(dir, "routes.json")
			}
			if kind == "symlink root" {
				if err := os.Rename(dir, dir+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dir+"-old", dir); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(target); err != nil {
					t.Fatal(err)
				}
				var err error
				if kind == "hardlink key" {
					err = os.Link(outside, target)
				} else {
					err = os.Symlink(outside, target)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := prepareStorage(filepath.Join(dir, "routes.json"), uid, gid); err == nil {
				t.Fatal("accepted unsafe link")
			}
			got, err := os.ReadFile(outside)
			if err != nil || string(got) != "untouched" || modeAt(t, outside) != 0600 {
				t.Fatal("outside changed")
			}
			if modeAt(t, dir) != 0775 {
				t.Fatal("partially changed directory")
			}
			_ = files
		})
	}
}

func TestRepairStorageMigratedUID(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for isolated ownership migration fixture")
	}
	dir, files := fixtureStorage(t)
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chown(path, 502, 20)
	}); err != nil {
		t.Fatal(err)
	}
	_, r, err := prepareStorage(filepath.Join(dir, "routes.json"), 501, 20)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.finish(true); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".", "routes.json", "ssh", "ssh/id_ed25519", "ssh/awg/fixture.conf"} {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(dir, name), &st); err != nil || st.Uid != 501 {
			t.Fatalf("owner of %s is %d: %v", name, st.Uid, err)
		}
	}
	assertFileBytes(t, dir, files)
}

func TestRestoreCurrentServiceJobAfterFailure(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "current.plist")
	legacy := filepath.Join(dir, "legacy.plist")
	if err := os.WriteFile(current, []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("new unwanted"), 0644); err != nil {
		t.Fatal(err)
	}
	jobs := []serviceJob{{label: "current", path: current, data: []byte("old plist"), exists: true, loaded: true}, {label: "legacy", path: legacy}}
	var started []string
	err := restoreJobs(jobs, func(string) bool { return false }, func(label, path string) error {
		started = append(started, label)
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "old plist" {
			t.Fatal("wrong plist restored")
		}
		return nil
	})
	if err != nil || !reflect.DeepEqual(started, []string{"current"}) {
		t.Fatalf("restore: %v %v", err, started)
	}
	if _, err = os.Stat(legacy); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("unwanted plist remained")
	}
}
