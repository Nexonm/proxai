package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaimUpdateNotification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxai", "marker")
	for _, tc := range []struct {
		version string
		claim   bool
	}{
		{"0.3.1", true}, {"0.3.1", false}, {"0.3.0", false},
		{"0.3.10", true}, {"0.3.2", false}, {"0.3.10", false},
		{"0.4.0", true},
	} {
		got, err := claimUpdateNotification(path, tc.version)
		if got != tc.claim || err != nil {
			t.Fatalf("%s: claim=%v error=%v", tc.version, got, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "0.4.0\n" {
		t.Fatalf("marker %q, err=%v", data, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("marker mode %v, err=%v", st, err)
	}
	if ok, err := claimUpdateNotification(filepath.Join(t.TempDir(), "marker"), "0.4.0"); !ok || err != nil {
		t.Fatal("separate user's marker should not suppress notification")
	}
}

func TestUnsafeUpdateNotificationMarkers(t *testing.T) {
	for _, data := range []string{"not-a-version", strings.Repeat("x", 65)} {
		path := filepath.Join(t.TempDir(), "marker")
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if ok, err := claimUpdateNotification(path, "0.3.1"); ok || err == nil {
			t.Fatal("invalid marker was accepted")
		}
	}
	dir := t.TempDir()
	path, target := filepath.Join(dir, "marker"), filepath.Join(dir, "other")
	if err := os.WriteFile(target, []byte("0.3.0"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if ok, err := claimUpdateNotification(path, "0.3.1"); ok || err == nil {
		t.Fatal("symlink marker was accepted")
	}
	data, _ := os.ReadFile(target)
	if string(data) != "0.3.0" {
		t.Fatal("symlink target changed")
	}
}

func TestUpdateNotificationLocalizationAndClick(t *testing.T) {
	if notificationDetailsTab(updateNotificationPrefix+"0.3.1") != "settings" ||
		notificationDetailsTab("1234567890") != "overview" {
		t.Fatal("notification leads to the wrong tab")
	}
	tr := localizer("ru")
	if tr("Proxai update available") != "Доступно обновление Proxai" ||
		!strings.Contains(tr("Version %s is ready. Open Settings to review and install.", "0.3.1"), "Доступна версия 0.3.1.") {
		t.Fatal("Russian notification missing or malformed")
	}
}
