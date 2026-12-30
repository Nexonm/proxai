//go:build darwin

package desktop

import (
	"context"
	"encoding/base64"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// State is an app with what the Apps tab and the popover show about it.
type State struct {
	App
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"` // the .app or the program
	Running   bool   `json:"running"`        // a Chromium app, browser profile or Firefox profile is open
	Proxied   bool   `json:"proxied"`        // it runs through the proxy
	InMenu    bool   `json:"inMenu"`         // shown in the menu bar popover
	Launcher  bool   `json:"launcher"`       // has a "(Proxy)" launcher in ~/Applications
	Icon      string `json:"icon,omitempty"` // PNG data URL, "" for programs and apps without an .icns
}

// List is every app with its state, in catalog order.
func List() []State {
	p := LoadPrefs()
	procs := processes()
	var out []State
	for _, a := range p.Apps() {
		s := State{App: a}
		s.Path = locate(a)
		s.Installed = s.Path != ""
		if s.Installed && a.Kind != CLI {
			s.Icon = icon(s.Path)
			// Telegram keeps its proxy in its own settings, its process tells nothing.
			if a.Kind != Telegram {
				s.Running, s.Proxied = running(a, s.Path, procs)
			}
		}
		s.Launcher = exists(LauncherPath(a))
		if p.Menu == nil {
			s.InMenu = s.Installed && (a.Group == GroupAI || a.Group == GroupTerminal || a.Custom)
		} else {
			s.InMenu = slices.Contains(p.Menu, a.ID)
		}
		out = append(out, s)
	}
	return out
}

// appPath resolves a bundle name to an installed .app, "" if there is none.
func appPath(bundle string) string {
	if filepath.IsAbs(bundle) {
		if exists(bundle) {
			return bundle
		}
		return ""
	}
	home, _ := os.UserHomeDir()
	for _, dir := range []string{"/Applications", filepath.Join(home, "Applications")} {
		if p := filepath.Join(dir, bundle); exists(p) {
			return p
		}
	}
	return ""
}

// locate is the installed .app or program of an app, "" when it is not installed.
func locate(a App) string {
	if a.Kind == CLI {
		return LookBin(a.Bin)
	}
	for _, b := range a.Bundles {
		if p := appPath(b); p != "" {
			return p
		}
	}
	return ""
}

// plistCache keeps Info.plist values: List runs every few seconds while the
// Apps tab is open. An update that renames the executable needs a GUI restart.
var plistCache sync.Map

// plistValue reads one key of the bundle's Info.plist.
func plistValue(bundle, key string) string {
	if v, ok := plistCache.Load(bundle + "\x00" + key); ok {
		return v.(string)
	}
	out, _ := exec.Command("plutil", "-extract", key, "raw", "-o", "-", filepath.Join(bundle, "Contents", "Info.plist")).Output()
	v := strings.TrimSpace(string(out))
	plistCache.Store(bundle+"\x00"+key, v)
	return v
}

// executable is the main program inside a bundle.
func executable(bundle string) (string, error) {
	name := plistValue(bundle, "CFBundleExecutable")
	if name == "" {
		return "", fmt.Errorf("%s has no CFBundleExecutable", bundle)
	}
	return filepath.Join(bundle, "Contents", "MacOS", name), nil
}

// shellPath is the user's login shell PATH. An app opened from Finder gets
// only /usr/bin:/bin, while CLI tools live in ~/.local/bin, Homebrew or nvm.
var shellPath = sync.OnceValue(func() string {
	home, _ := os.UserHomeDir()
	dirs := []string{os.Getenv("PATH"), filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"}
	sh := os.Getenv("SHELL")
	if sh == "" {
		sh = "/bin/zsh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// rc files may print to stdout, PATH is the last line.
	if out, err := exec.CommandContext(ctx, sh, "-ilc", `printf '\n%s' "$PATH"`).Output(); err == nil {
		lines := strings.Split(string(out), "\n")
		dirs = append([]string{lines[len(lines)-1]}, dirs...)
	}
	return strings.Join(dirs, ":")
})

// LookBin finds a program in the login shell's PATH, "" if it is not there.
func LookBin(name string) string {
	for _, dir := range filepath.SplitList(shellPath()) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// processes are the command lines of every process.
func processes() []string {
	out, _ := exec.Command("ps", "-axww", "-o", "args=").Output()
	return strings.Split(string(out), "\n")
}

// running tells whether the app's main process is up and whether it was
// started through the proxy. Browsers count only their proxy profile.
func running(a App, bundle string, procs []string) (up, proxied bool) {
	exe, err := executable(bundle)
	if err != nil {
		return false, false
	}
	for _, line := range procs {
		if line != exe && !strings.HasPrefix(line, exe+" ") {
			continue
		}
		switch a.Kind {
		case Chromium:
			return true, strings.Contains(line, "--proxy-server=")
		case Browser:
			if strings.Contains(line, "--user-data-dir="+profileDir(a)) {
				return true, true
			}
		case Firefox:
			if strings.Contains(line, "-profile "+profileDir(a)) {
				return true, true
			}
		}
	}
	return false, false
}

// icon is the bundle's .icns as a 64 px PNG data URL, cached by path and
// modification time in ~/Library/Caches/claude-proxy/icons.
func icon(bundle string) string {
	name := plistValue(bundle, "CFBundleIconFile")
	if name == "" {
		return ""
	}
	if filepath.Ext(name) == "" {
		name += ".icns"
	}
	src := filepath.Join(bundle, "Contents", "Resources", name)
	fi, err := os.Stat(src)
	if err != nil {
		return ""
	}
	h := fnv.New64a()
	fmt.Fprint(h, src, fi.ModTime().UnixNano())
	cache, _ := os.UserCacheDir()
	dst := filepath.Join(cache, "proxai", "icons", fmt.Sprintf("%x.png", h.Sum64()))
	if !exists(dst) {
		os.MkdirAll(filepath.Dir(dst), 0o755)
		if exec.Command("sips", "-s", "format", "png", "-Z", "64", src, "--out", dst).Run() != nil {
			return ""
		}
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
}
