//go:build darwin

package desktop

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Kind is how an app is put through the proxy.
type Kind string

const (
	// Chromium apps (Electron and others) are quit and started again with
	// Chromium's proxy flags, the proxy env and the Node fetch bootstrap.
	Chromium Kind = "chromium"
	// Browser is a Chromium browser started in its own profile next to the
	// usual one, which keeps going direct.
	Browser Kind = "browser"
	// Firefox runs in its own profile whose prefs point at the SOCKS port.
	Firefox Kind = "firefox"
	// CLI is a terminal program run with the proxy env, in Terminal when
	// opened from the menu bar app or the Dock.
	CLI Kind = "cli"
	// Telegram has its own proxy setting: opening adds the SOCKS port to it.
	Telegram Kind = "telegram"
)

// Groups in the order the Apps tab shows them.
const (
	GroupAI       = "AI apps"
	GroupTerminal = "Terminal"
	GroupBrowsers = "Browsers"
	GroupChat     = "Messengers"
	GroupCustom   = "Added by you"
)

// App is a program the GUI and `clp open` can start through the proxy.
type App struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Group string `json:"group"`
	Kind  Kind   `json:"kind"`
	// Bundles are .app names looked up in /Applications and ~/Applications,
	// or absolute paths for apps the user added.
	Bundles []string `json:"bundles,omitempty"`
	Bin     string   `json:"bin,omitempty"`  // the program of a CLI app
	Args    []string `json:"args,omitempty"` // used when `clp open` gets no arguments
	// Install is a shell command run in Terminal through the proxy.
	Install string `json:"install,omitempty"`
	Note    string `json:"note,omitempty"`
	Custom  bool   `json:"custom,omitempty"`
}

// Catalog is the built-in list. Install commands use Homebrew for Mac apps:
// casks download from the vendor through the proxy and update the same way.
var Catalog = []App{
	{ID: "claude", Name: "Claude", Group: GroupAI, Kind: Chromium, Bundles: []string{"Claude.app"}, Install: "brew install --cask claude"},
	{ID: "chatgpt", Name: "ChatGPT", Group: GroupAI, Kind: Chromium, Bundles: []string{"ChatGPT.app"}},
	{ID: "cursor", Name: "Cursor", Group: GroupAI, Kind: Chromium, Bundles: []string{"Cursor.app"}, Install: "brew install --cask cursor",
		Note: "If the chat hangs, turn off HTTP/2 in Cursor Settings › Network."},
	{ID: "vscode", Name: "VS Code", Group: GroupAI, Kind: Chromium, Bundles: []string{"Visual Studio Code.app"}, Install: "brew install --cask visual-studio-code"},
	{ID: "windsurf", Name: "Windsurf", Group: GroupAI, Kind: Chromium, Bundles: []string{"Windsurf.app"}, Install: "brew install --cask windsurf"},

	{ID: "claude-code", Name: "Claude Code", Group: GroupTerminal, Kind: CLI, Bin: "claude",
		Args: []string{"--permission-mode", "bypassPermissions"}, Install: "curl -fsSL https://claude.ai/install.sh | bash"},
	{ID: "codex", Name: "Codex CLI", Group: GroupTerminal, Kind: CLI, Bin: "codex", Install: "brew install --cask codex"},
	{ID: "cursor-agent", Name: "Cursor CLI", Group: GroupTerminal, Kind: CLI, Bin: "cursor-agent", Install: "curl -fsS https://cursor.com/install | bash"},
	{ID: "gemini", Name: "Gemini CLI", Group: GroupTerminal, Kind: CLI, Bin: "gemini", Install: "brew install gemini-cli"},

	{ID: "chrome", Name: "Chrome", Group: GroupBrowsers, Kind: Browser, Bundles: []string{"Google Chrome.app"}, Install: "brew install --cask google-chrome"},
	{ID: "edge", Name: "Edge", Group: GroupBrowsers, Kind: Browser, Bundles: []string{"Microsoft Edge.app"}, Install: "brew install --cask microsoft-edge"},
	{ID: "brave", Name: "Brave", Group: GroupBrowsers, Kind: Browser, Bundles: []string{"Brave Browser.app"}, Install: "brew install --cask brave-browser"},
	{ID: "firefox", Name: "Firefox", Group: GroupBrowsers, Kind: Firefox, Bundles: []string{"Firefox.app"}, Install: "brew install --cask firefox"},

	{ID: "telegram", Name: "Telegram", Group: GroupChat, Kind: Telegram, Bundles: []string{"Telegram.app", "Telegram Desktop.app"}, Install: "brew install --cask telegram"},
}

// Prefs are per user, in ~/Library/Application Support/proxai/apps.json.
// Menu nil means the default: installed apps of the AI and Terminal groups.
type Prefs struct {
	Menu   []string `json:"menu"`
	Custom []App    `json:"custom,omitempty"`
}

func prefsPath() string { return filepath.Join(supportDir(), "apps.json") }

func LoadPrefs() Prefs {
	var p Prefs
	if data, err := os.ReadFile(prefsPath()); err == nil {
		json.Unmarshal(data, &p)
	}
	return p
}

func (p Prefs) save() error {
	if err := os.MkdirAll(supportDir(), 0o755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(p, "", "  ")
	return os.WriteFile(prefsPath(), data, 0o644)
}

// Apps is the catalog followed by the apps the user added.
func (p Prefs) Apps() []App { return append(slices.Clone(Catalog), p.Custom...) }

// Find looks an app up by id.
func Find(id string) (App, error) {
	for _, a := range LoadPrefs().Apps() {
		if a.ID == id {
			return a, nil
		}
	}
	return App{}, fmt.Errorf("unknown app %q, see: clp apps", id)
}

// SetInMenu shows or hides an app in the menu bar popover. The first change
// turns the default into an explicit list.
func SetInMenu(id string, on bool) error {
	p := LoadPrefs()
	if p.Menu == nil {
		for _, s := range List() {
			if s.InMenu {
				p.Menu = append(p.Menu, s.ID)
			}
		}
	}
	p.Menu = slices.DeleteFunc(p.Menu, func(m string) bool { return m == id })
	if on {
		p.Menu = append(p.Menu, id)
	}
	if p.Menu == nil {
		p.Menu = []string{}
	}
	return p.save()
}

// AddCustom adds a Mac app picked by the user and shows it in the menu.
func AddCustom(bundle string) (App, error) {
	a, err := Detect(bundle)
	if err != nil {
		return App{}, err
	}
	p := LoadPrefs()
	for _, have := range p.Apps() {
		if have.ID == a.ID || slices.ContainsFunc(have.Bundles, func(b string) bool { return appPath(b) == bundle }) {
			return App{}, fmt.Errorf("%s is already in the list", have.Name)
		}
	}
	p.Custom = append(p.Custom, a)
	if err := p.save(); err != nil {
		return App{}, err
	}
	return a, SetInMenu(a.ID, true)
}

func RemoveCustom(id string) error {
	p := LoadPrefs()
	p.Custom = slices.DeleteFunc(p.Custom, func(a App) bool { return a.ID == id })
	p.Menu = slices.DeleteFunc(p.Menu, func(m string) bool { return m == id })
	return p.save()
}

// Detect tells how a Mac app can go through the proxy. Native Cocoa apps use
// only the system proxy, so they cannot be opened through this one.
func Detect(bundle string) (App, error) {
	name := strings.TrimSuffix(filepath.Base(bundle), ".app")
	a := App{ID: "custom-" + slug(name), Name: name, Group: GroupCustom, Bundles: []string{bundle}, Custom: true}
	paks, _ := filepath.Glob(filepath.Join(bundle, "Contents", "Frameworks", "*", "Versions", "*", "Resources", "*.pak"))
	switch {
	case exists(filepath.Join(bundle, "Contents", "MacOS", "firefox")):
		a.Kind = Firefox
	case len(paks) > 0 || exists(filepath.Join(bundle, "Contents", "Frameworks", "Electron Framework.framework")):
		a.Kind = Chromium
	default:
		return App{}, fmt.Errorf("%s is a native Mac app: it uses only the system proxy, so it can't be opened through this one", name)
	}
	return a, nil
}

func slug(s string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, s), "-")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
