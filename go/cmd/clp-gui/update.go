package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"proxai/internal/proxy"
	"proxai/internal/updater"
	"proxai/internal/version"
)

const updateEvery = 48 * time.Hour

// UpdateInfo is read by the settings page. Release notes are plain text.
type UpdateInfo struct {
	State       string `json:"state"`
	Version     string `json:"version,omitempty"`
	Notes       string `json:"notes,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Error       string `json:"error,omitempty"`
	HelperReady bool   `json:"helperReady"`
}

type updateState struct {
	mu        sync.Mutex
	busy      bool
	info      UpdateInfo
	candidate *updater.Update
}

func (g *GUI) UpdateInfo() UpdateInfo {
	g.updates.mu.Lock()
	defer g.updates.mu.Unlock()
	info := g.updates.info
	if info.State == "" {
		info.State = "idle"
	}
	info.HelperReady = trustedUpdateHelper()
	return info
}

func (g *GUI) emitUpdate() {
	if g.app != nil {
		g.app.Event.Emit("update-info", g.UpdateInfo())
	}
}

func (g *GUI) beginUpdate(state string) bool {
	g.updates.mu.Lock()
	if g.updates.busy {
		g.updates.mu.Unlock()
		return false
	}
	g.updates.busy = true
	g.updates.info.State = state
	g.updates.info.Error = ""
	g.updates.mu.Unlock()
	g.emitUpdate()
	return true
}

func (g *GUI) finishUpdate(info UpdateInfo, u *updater.Update) {
	g.updates.mu.Lock()
	g.updates.busy = false
	g.updates.info = info
	g.updates.candidate = u
	g.updates.mu.Unlock()
	g.emitUpdate()
}

func productionUpdateClient() (*updater.Client, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("updates are supported on macOS only")
	}
	out, err := exec.Command("/usr/bin/sw_vers", "-productVersion").Output()
	if err != nil {
		return nil, fmt.Errorf("read macOS version: %w", err)
	}
	return updater.ProductionClient(version.Release(), runtime.GOARCH, strings.TrimSpace(string(out))), nil
}

// CheckForUpdates is also callable from the UI; a check cannot launch or
// replace anything. A failed or incompatible check never leaves an old offer.
func (g *GUI) CheckForUpdates() UpdateInfo {
	return g.checkForUpdates(false, checkUpdateFeed, g.notifyUpdate)
}

func checkUpdateFeed() (*updater.Update, error) {
	c, err := productionUpdateClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return c.Check(ctx)
}

func (g *GUI) checkForUpdates(automatic bool, check func() (*updater.Update, error), notify func(string)) UpdateInfo {
	if automatic {
		g.mu.Lock()
		enabled := g.settings.AutoCheckUpdates
		g.mu.Unlock()
		if !enabled {
			return g.UpdateInfo()
		}
	}
	if !g.beginUpdate("checking") {
		return g.UpdateInfo()
	}
	u, err := check()
	info := UpdateInfo{State: "current"}
	switch {
	case errors.Is(err, updater.ErrIncompatible):
		info.State = "incompatible"
	case err != nil:
		info.State, info.Error = "unavailable", err.Error()
	case u != nil:
		info = updateInfoFor(u, "available")
	}
	if err != nil {
		u = nil
	}
	if automatic && u != nil {
		g.mu.Lock()
		enabled := g.settings.AutoCheckUpdates
		g.mu.Unlock()
		if enabled {
			notify(u.Manifest.Version)
		}
	}
	g.finishUpdate(info, u)
	return g.UpdateInfo()
}

func updateInfoFor(u *updater.Update, state string) UpdateInfo {
	return UpdateInfo{State: state, Version: u.Manifest.Version, Notes: u.Manifest.Notes, Size: u.Artifact.Size}
}

func (g *GUI) updateLoop(ctx context.Context) {
	check := func() {
		g.checkForUpdates(true, checkUpdateFeed, g.notifyUpdate)
	}
	check()
	ticker := time.NewTicker(updateEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

func canonicalRunningApp() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	actual, err := filepath.EvalSymlinks(exe)
	return err == nil && actual == filepath.Join(updater.InstalledAppPath, "Contents/MacOS/Proxai-gui")
}

// A foreground/custom or outdated background service must first be migrated
// through the existing explicit repair flow. Do not download just to fail.
func (g *GUI) checkUpdateService() error {
	if g.client == nil || !serviceInstalled() || proxy.ServiceIPCNeedsRepair() {
		return errors.New("install or repair the background service in Advanced settings before updating; otherwise update manually")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := g.client.StatusContext(ctx, false)
	if err != nil || st == nil || st.Process == nil || st.Process.Version != version.Release() || st.Process.StorageError != "" {
		return errors.New("update the background service in Advanced settings first")
	}
	return nil
}

// Setup is a one-time separate administrator-authorized bootstrap from the
// manually installed release, not from downloaded update code.
func (g *GUI) SetupUpdateInstaller() error {
	if !canonicalRunningApp() {
		return errors.New("install Proxai in /Applications before enabling update installation")
	}
	if err := g.checkUpdateService(); err != nil {
		return err
	}
	if trustedUpdateHelper() {
		return nil
	}
	if !g.beginUpdate("setting-up") {
		return errors.New("an update operation is already in progress")
	}
	g.updates.mu.Lock()
	u := g.updates.candidate
	g.updates.mu.Unlock()
	info := UpdateInfo{State: "idle"}
	if u != nil {
		info = updateInfoFor(u, "available")
	}
	err := asAdmin(clpBin, "update", "setup")
	if err == nil && !trustedUpdateHelper() {
		err = errors.New("update installer was not installed securely")
	}
	g.finishUpdate(info, u)
	return err
}

// InstallUpdate can only use the signed candidate previously checked by this
// process. The privileged helper independently re-verifies all downloaded bytes.
func (g *GUI) InstallUpdate() error {
	if !canonicalRunningApp() {
		return errors.New("install Proxai in /Applications before updating")
	}
	if err := g.checkUpdateService(); err != nil {
		return err
	}
	if !trustedUpdateHelper() {
		return errors.New("enable update installation first")
	}
	if !g.beginUpdate("downloading") {
		return errors.New("an update operation is already in progress")
	}
	g.updates.mu.Lock()
	u := g.updates.candidate
	g.updates.mu.Unlock()
	if u == nil {
		g.finishUpdate(UpdateInfo{State: "idle"}, nil)
		return errors.New("check for an update first")
	}
	info := updateInfoFor(u, "available")
	defer func() { g.finishUpdate(info, u) }()
	c, err := productionUpdateClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	// Use a private temporary directory; paths are inputs, not authority. The
	// root helper copies and validates them again in its own protected stage.
	d, err := c.Download(ctx, u, "")
	if err != nil {
		return err
	}
	defer d.Cleanup()
	g.updates.mu.Lock()
	g.updates.info = updateInfoFor(u, "installing")
	g.updates.mu.Unlock()
	g.emitUpdate()
	if !trustedUpdateHelper() {
		return errors.New("update installer changed; enable it again")
	}
	parent, err := filepath.EvalSymlinks(d.Dir)
	if err != nil {
		return err
	}
	if err = asAdmin(updater.HelperPath, "update", "apply", filepath.Join(parent, filepath.Base(d.ManifestPath)), filepath.Join(parent, filepath.Base(d.ZipPath))); err != nil {
		return err
	}
	info = updateInfoFor(u, "installed")
	_ = d.Cleanup()
	// Relaunch as the GUI user, never root. The current single-instance GUI
	// must exit before the new copy is started. Gatekeeper remains enabled.
	if err = exec.Command("/bin/sh", "-c", "sleep 2; exec /usr/bin/open -n /Applications/Proxai.app").Start(); err != nil {
		return fmt.Errorf("update installed; quit and reopen Proxai: %w", err)
	}
	if g.app != nil {
		g.app.Quit()
	}
	return nil
}
