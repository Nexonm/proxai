package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"proxai/internal/updater"
)

const updateNotificationPrefix = "proxai-update:"

func notificationDetailsTab(id string) string {
	if strings.HasPrefix(id, updateNotificationPrefix) {
		return "settings"
	}
	return "overview"
}

// claimUpdateNotification records the newest notified version, not a history.
// Atomic replacement keeps the marker bounded and avoids following symlinks
// when writing. An unreadable/invalid marker suppresses notifications rather
// than risking repeated reminders.
func claimUpdateNotification(path, version string) (bool, error) {
	if _, err := updater.CompareVersions(version, version); err != nil {
		return false, err
	}
	fi, err := os.Lstat(path)
	switch {
	case err == nil:
		if !fi.Mode().IsRegular() || fi.Size() > 64 {
			return false, errors.New("invalid update notification marker")
		}
		f, err := os.Open(path)
		if err != nil {
			return false, err
		}
		data, err := io.ReadAll(io.LimitReader(f, 65))
		f.Close()
		if err != nil {
			return false, err
		}
		cmp, err := updater.CompareVersions(version, strings.TrimSpace(string(data)))
		if err != nil || cmp <= 0 {
			return false, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return false, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, ".update-notification-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, err = fmt.Fprintln(tmp, version)
	err = errors.Join(err, tmp.Close())
	if err != nil {
		return false, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, err
	}
	return true, nil
}

func (g *GUI) notifyUpdate(version string) {
	if g.notifier == nil {
		return
	}
	allowed, err := g.notifier.CheckNotificationAuthorization()
	if err != nil || !allowed {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	// Respect disabling automatic checks even if the request was in flight.
	if !g.settings.AutoCheckUpdates {
		return
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return
	}
	path := filepath.Join(base, "proxai", "last-update-notification")
	claimed, err := claimUpdateNotification(path, version)
	if err != nil {
		fmt.Fprintf(os.Stderr, "update notification marker: %v\n", err)
		return
	}
	if !claimed {
		return
	}
	// Record before handing off to macOS: even an ambiguous delivery error
	// must not cause another notification on the next launch.
	tr := localizer(g.settings.Language)
	if err := g.notifier.SendNotification(notifications.NotificationOptions{
		ID:    updateNotificationPrefix + version,
		Title: tr("Proxai update available"),
		Body:  tr("Version %s is ready. Open Settings to review and install.", version),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "update notification: %v\n", err)
	}
}
