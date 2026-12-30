package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"proxai/internal/desktop"
	"proxai/internal/proxy"
	"proxai/internal/version"
)

// clpBin is the CLI/service next to Proxai-gui in Contents/MacOS.
// Older bundles retain the legacy sibling name. A development GUI can use the installed service binary.
var clpBin = func() string {
	if exe, err := os.Executable(); err == nil {
		if p := bundledCLI(exe); p != "" {
			return p
		}
	}
	return "/Applications/Proxai.app/Contents/MacOS/Proxai-service"
}()

func bundledCLI(exe string) string {
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	for _, name := range []string{"Proxai-service", "proxai"} {
		p := filepath.Join(filepath.Dir(exe), name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			if resolved, err := filepath.EvalSymlinks(p); err == nil {
				return resolved
			}
		}
	}
	return ""
}

func configPath() string { return proxy.ConfigPath() }

const servicePlist = "/Library/LaunchDaemons/com.nexonm.proxai.plist"
const legacyServicePlist = "/Library/LaunchDaemons/com.proxai.plist"

// Settings are per user, in ~/Library/Application Support/proxai/gui.json.
// OpenAtLogin is not stored there: it is the login item's real state.
type Settings struct {
	Language         string `json:"language"`
	NotifyDown       bool   `json:"notifyDown"`
	NotifyDelaySec   int    `json:"notifyDelaySec"`
	NotifyBack       bool   `json:"notifyBack"`
	ShowLabel        bool   `json:"showLabel"`
	OpenAtLogin      bool   `json:"openAtLogin"`
	AutoCheckUpdates bool   `json:"autoCheckUpdates"`
}

func settingsPath() string {
	return filepath.Join(proxy.UserSupportDir(), "gui.json")
}

func loadSettings() Settings {
	s := Settings{Language: languageEN, NotifyDown: true, NotifyDelaySec: 30, NotifyBack: true, AutoCheckUpdates: true}
	if data, err := os.ReadFile(settingsPath()); err == nil {
		json.Unmarshal(data, &s)
	}
	s.Language = normalizeLanguage(s.Language)
	return s
}

func (g *GUI) UILanguage() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return normalizeLanguage(g.settings.Language)
}

func (g *GUI) Settings() Settings {
	g.mu.Lock()
	s := g.settings
	g.mu.Unlock()
	s.OpenAtLogin, _ = g.app.Autostart.IsEnabled()
	return s
}

func (g *GUI) SaveSettings(s Settings) error {
	if s.Language != languageEN && s.Language != languageRU {
		return fmt.Errorf("unsupported language: %q", s.Language)
	}
	if on, _ := g.app.Autostart.IsEnabled(); on != s.OpenAtLogin {
		var err error
		if s.OpenAtLogin {
			err = g.app.Autostart.Enable()
		} else {
			err = g.app.Autostart.Disable()
		}
		if err != nil {
			return fmt.Errorf("open at login: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(settingsPath()), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(settingsPath(), data, 0o644); err != nil {
		return err
	}
	g.mu.Lock()
	changed := g.settings.Language != s.Language
	g.settings = s
	st := g.status
	g.mu.Unlock()
	if st != nil {
		g.update(st)
	}
	if changed {
		g.configureTrayMenu()
		g.registerNotificationCategories()
		g.app.Event.Emit("language", s.Language)
	}
	return nil
}

// AppVersion is the release shown in Settings.
func (g *GUI) AppVersion() string { return version.Release() }

type ServiceInfo struct {
	Installed   bool   `json:"installed"`
	NeedsUpdate bool   `json:"needsUpdate"`
	NeedsRepair bool   `json:"needsRepair"`
	User        string `json:"user"` // who the running daemon runs as, "" without one
}

func serviceInstalled() bool {
	for _, path := range []string{servicePlist, legacyServicePlist} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

// A healthy existing service is shared by all users. Do not treat an
// account different from the GUI user as a migration failure.
func serviceRepairReason(installed bool, st *proxy.Status, cfgErr error) (bool, string) {
	if !installed {
		return false, ""
	}
	if errors.Is(cfgErr, os.ErrPermission) {
		return true, cfgErr.Error()
	}
	// A malformed config needs an edit, not a permission repair.
	if cfgErr != nil {
		return false, ""
	}
	if st == nil || st.Process == nil {
		return st == nil || st.State != "foreign", ""
	}
	if st.Process.StorageError != "" {
		return true, st.Process.StorageError
	}
	return false, ""
}

func (g *GUI) ServiceInfo() ServiceInfo {
	_, legacyErr := os.Stat(legacyServicePlist)
	info := ServiceInfo{Installed: serviceInstalled(), NeedsUpdate: legacyErr == nil}
	st, err := g.client.Status(false)
	if err == nil && st.Process != nil {
		info.User = st.Process.User
		// Old 0.2.3 daemons have no version field. Leave them running until the
		// user updates the service or launchd next starts the new binary.
		info.NeedsUpdate = info.NeedsUpdate || info.Installed && st.Process.Version != version.Release()
	}
	_, cfgErr := proxy.LoadConfig(configPath())
	info.NeedsRepair, _ = serviceRepairReason(info.Installed, st, cfgErr)
	if info.Installed && proxy.ServiceIPCNeedsRepair() {
		info.NeedsRepair = true
		info.NeedsUpdate = true
	}
	return info
}

// Repair explicitly requests administrator approval, preserves a valid
// existing daemon account, and passes the GUI account as the fallback.
func (g *GUI) RepairService() error {
	u, err := user.Current()
	if err != nil {
		return err
	}
	if err = asAdmin(clpBin, "service", "-fallback-user", u.Username, "repair"); err != nil {
		return err
	}
	g.probe()
	return nil
}

// InstallService and UninstallService ask for an admin password in the
// standard macOS dialog and run `claude-proxy service ...` as root. The service
// runs as the user who installs it: osascript runs the command as root without
// SUDO_USER, so the GUI names its own user.
func (g *GUI) InstallService() error {
	u, err := user.Current()
	if err != nil {
		return err
	}
	return asAdmin(clpBin, "service", "-user", u.Username, "install")
}

func (g *GUI) UninstallService() error { return asAdmin(clpBin, "service", "uninstall") }

// ToolInstalled reports whether clp is linked in /usr/local/bin to this app's CLI.
func (g *GUI) ToolInstalled() bool { return desktop.ToolInstalled(clpBin) }

func (g *GUI) InstallTool() error   { return asAdmin(clpBin, "tool", "install") }
func (g *GUI) UninstallTool() error { return asAdmin(clpBin, "tool", "uninstall") }

func asAdmin(args ...string) error {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	script := fmt.Sprintf("do shell script %q with administrator privileges", strings.Join(quoted, " "))
	out, err := exec.Command("osascript", "-e", script).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return nil
}
