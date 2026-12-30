//go:build darwin

package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/sys/unix"
)

func testTransaction(t *testing.T) (updateTransaction, *updateJournal, *[]string, *map[string]string) {
	t.Helper()
	paths := map[string]string{"app": "0.3.0", "staged": "0.3.1"}
	calls := []string{}
	j := &updateJournal{OldVersion: "0.3.0", NewVersion: "0.3.1", StagedApp: "staged"}
	tx := updateTransaction{
		app: "app",
		inspect: func(p string) (string, error) {
			if v, ok := paths[p]; ok {
				return v, nil
			}
			return "", errors.New("missing bundle")
		},
		stop: func() error { calls = append(calls, "bootout"); return nil },
		start: func(v string) error {
			calls = append(calls, "bootstrap "+v)
			if paths["app"] != v {
				return errors.New("wrong installed version")
			}
			return nil
		},
		swap: func(a, b string) error {
			calls = append(calls, "swap")
			paths[a], paths[b] = paths[b], paths[a]
			return nil
		},
		persist: func(j updateJournal) error {
			if j.Committed {
				calls = append(calls, "commit")
			} else if j.RolledBack {
				calls = append(calls, "rollback")
			} else {
				calls = append(calls, "journal")
			}
			return nil
		},
	}
	return tx, j, &calls, &paths
}

func TestUpdateTransactionSuccess(t *testing.T) {
	tx, j, calls, paths := testTransaction(t)
	if err := tx.install(*j); err != nil {
		t.Fatal(err)
	}
	want := []string{"journal", "bootout", "swap", "bootstrap 0.3.1", "commit"}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("calls %v, want %v", *calls, want)
	}
	if (*paths)["app"] != "0.3.1" || (*paths)["staged"] != "0.3.0" {
		t.Fatal("old bundle not retained")
	}
}

func TestUpdateTransactionFailedRestartRestoresPrevious(t *testing.T) {
	tx, j, calls, paths := testTransaction(t)
	start := tx.start
	tx.start = func(v string) error {
		if v == "0.3.1" {
			*calls = append(*calls, "failed bootstrap")
			return errors.New("new service failed")
		}
		return start(v)
	}
	if err := tx.install(*j); err == nil {
		t.Fatal("failed restart accepted")
	}
	want := []string{"journal", "bootout", "swap", "failed bootstrap", "bootout", "swap", "bootstrap 0.3.0", "rollback"}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("calls %v, want %v", *calls, want)
	}
	if (*paths)["app"] != "0.3.0" || (*paths)["staged"] != "0.3.1" {
		t.Fatal("previous bundle not restored")
	}
}

func TestUpdateTransactionStopFailureAndSwapFailure(t *testing.T) {
	for _, failure := range []string{"stop", "swap"} {
		t.Run(failure, func(t *testing.T) {
			tx, j, _, paths := testTransaction(t)
			if failure == "stop" {
				tx.stop = func() error { return errors.New("cannot stop") }
			} else {
				tx.swap = func(a, b string) error { return errors.New("swap unavailable") }
			}
			if err := tx.install(*j); err == nil {
				t.Fatal("failure accepted")
			}
			if (*paths)["app"] != "0.3.0" {
				t.Fatal("working bundle changed")
			}
		})
	}
}

func TestUpdateRecoveryBeforeAndAfterSwap(t *testing.T) {
	for _, swapped := range []bool{false, true} {
		tx, j, _, paths := testTransaction(t)
		if swapped {
			(*paths)["app"], (*paths)["staged"] = (*paths)["staged"], (*paths)["app"]
		}
		if err := tx.recover(*j); err != nil {
			t.Fatal(err)
		}
		if (*paths)["app"] != "0.3.0" {
			t.Fatal("interrupted update not recovered")
		}
	}
}

func TestUpdateRecoveryRefusesUnknownVersions(t *testing.T) {
	tx, j, _, paths := testTransaction(t)
	(*paths)["app"] = "unrecognized"
	if err := tx.recover(*j); err == nil {
		t.Fatal("updated unknown application")
	}
}

func TestUpdateFixtureAtomicSwapAndLock(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	for p, v := range map[string]string{a: "old", b: "new"} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "version"), []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkSwapVolume(a, b); err != nil {
		t.Fatal(err)
	}
	if err := unix.RenamexNp(a, b, unix.RENAME_SWAP); err != nil {
		t.Fatal(err)
	}
	if err := syncUpdateDir(root); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(a, "version"))
	if err != nil || string(raw) != "new" {
		t.Fatal("atomic swap failed")
	}
	release, err := lockUpdate(root)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if unlock, err := lockUpdate(root); err == nil {
		unlock()
		t.Fatal("second update lock accepted")
	}
}

func TestUpdateInputPathSafety(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("valid production inputs must be ordinary-user owned")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(root, "valid")
	if err := os.WriteFile(valid, []byte("signed bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	f, uid, err := openUpdateInput(valid, 64)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if uid != uint32(os.Geteuid()) {
		t.Fatal("owner not preserved")
	}
	symlink := filepath.Join(root, "alias")
	if err := os.Symlink(valid, symlink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openUpdateInput(symlink, 64); err == nil {
		t.Fatal("symlink accepted")
	}
	other := filepath.Join(root, "linked")
	if err := os.Link(valid, other); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openUpdateInput(valid, 64); err == nil {
		t.Fatal("hardlink accepted")
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openUpdateInput(valid, 1); err == nil {
		t.Fatal("oversized input accepted")
	}
	if err := os.Chmod(valid, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openUpdateInput(valid, 64); err == nil {
		t.Fatal("nonprivate input accepted")
	}
}

func TestUpdateHighwater(t *testing.T) {
	root := t.TempDir()
	if err := writeUpdateState(root, "highest-version", []byte("0.3.5\n")); err != nil {
		t.Fatal(err)
	}
	high, err := updateHighwater(root, "0.3.0", updateJournal{NewVersion: "0.3.4", Committed: true}, true)
	if err != nil || high != "0.3.5" {
		t.Fatalf("highwater %s, %v", high, err)
	}
	high, err = updateHighwater(root, "0.3.0", updateJournal{NewVersion: "0.3.6", Committed: true}, true)
	if err != nil || high != "0.3.6" {
		t.Fatalf("journal highwater %s, %v", high, err)
	}
}

func TestUpdateMinimumOSMetadata(t *testing.T) {
	for _, pair := range [][2]string{{"13.0", "13.0.0"}, {"15.1.1", "15.1.1"}} {
		if !matchesMinimumOS(pair[0], pair[1]) {
			t.Fatal("equivalent minimum OS values rejected")
		}
	}
	for _, pair := range [][2]string{{"13.0", "14.0"}, {"13.0", "13.0.1"}, {"", "13.0"}, {"garbage", "garbage"}} {
		if matchesMinimumOS(pair[0], pair[1]) {
			t.Fatal("inconsistent minimum OS values accepted")
		}
	}
}

func TestUpdateCommitWriteFailureRecordsRollback(t *testing.T) {
	tx, j, _, paths := testTransaction(t)
	var onDisk updateJournal
	tx.persist = func(record updateJournal) error {
		onDisk = record
		if record.Committed {
			return errors.New("rename succeeded but directory fsync failed")
		}
		return nil
	}
	if err := tx.install(*j); err == nil {
		t.Fatal("commit error accepted")
	}
	if (*paths)["app"] != "0.3.0" || (*paths)["staged"] != "0.3.1" {
		t.Fatal("bundle not restored")
	}
	if onDisk.Committed || !onDisk.RolledBack {
		t.Fatal("stale committed marker after rollback")
	}
	high, err := updateHighwater(t.TempDir(), "0.3.0", onDisk, true)
	if err != nil || high != "0.3.0" {
		t.Fatal("failed version advanced highwater")
	}
}
