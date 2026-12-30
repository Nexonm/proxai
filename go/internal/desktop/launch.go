//go:build darwin

package desktop

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"proxai/internal/proxy"
)

// Env is the proxy environment for a program started through the proxy.
func Env(cfg *proxy.Config) []string {
	proxyURL := "http://" + cfg.Listen.HTTP
	noProxy := strings.Join(cfg.NoProxy, ",")
	var env []string
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		env = append(env, k+"="+proxyURL)
	}
	return append(env, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
}

func requireProxy(cfg *proxy.Config) error {
	if !proxy.PortUp(cfg.Listen.HTTP) {
		return fmt.Errorf("the proxy is off: HTTP proxy is not listening on %s", cfg.Listen.HTTP)
	}
	return nil
}

// Open starts a Mac app through the proxy. A CLI app has no window of its
// own: Open runs it in Terminal through `cli open <id>`, cli being the
// claude-proxy CLI. say gets progress lines.
func Open(cfg *proxy.Config, a App, args []string, cli string, say func(string)) error {
	if err := requireProxy(cfg); err != nil {
		return err
	}
	if a.Kind == CLI {
		return Terminal(cli, append([]string{"open", a.ID}, args...)...)
	}
	bundle := locate(a)
	if bundle == "" {
		return fmt.Errorf("%s is not installed", a.Name)
	}
	if a.Kind == Telegram {
		host, port, _ := net.SplitHostPort(cfg.Listen.SOCKS)
		return exec.Command("open", "tg://socks?"+url.Values{"server": {host}, "port": {port}}.Encode()).Run()
	}
	exe, err := executable(bundle)
	if err != nil {
		return err
	}
	proxyURL := "http://" + cfg.Listen.HTTP
	// Chromium does not read NO_PROXY.
	bypass := "--proxy-bypass-list=localhost;127.0.0.1;::1"
	env := append(os.Environ(), Env(cfg)...)
	var flags []string

	switch a.Kind {
	case Chromium:
		boot, err := bootstrapPath()
		if err != nil {
			return err
		}
		nodeOpts := "--require=" + boot
		if old := os.Getenv("NODE_OPTIONS"); old != "" {
			nodeOpts += " " + old
		}
		env = append(env, "APP_PROXY_URL="+proxyURL, "NODE_OPTIONS="+nodeOpts)
		if err := quit(a, bundle, exe, say); err != nil {
			return err
		}
		flags = []string{"--proxy-server=" + proxyURL, bypass}
	case Browser:
		// A second instance on its own profile; the usual one stays as it is.
		flags = []string{"--user-data-dir=" + profileDir(a), "--proxy-server=" + proxyURL, bypass, "--no-first-run", "--no-default-browser-check"}
	case Firefox:
		if up, _ := running(a, bundle, processes()); up {
			return exec.Command("osascript", "-e", fmt.Sprintf("tell application %q to activate", bundle)).Run()
		}
		if err := firefoxProfile(a, cfg); err != nil {
			return err
		}
		flags = []string{"-profile", profileDir(a), "-no-remote"}
	default:
		return fmt.Errorf("%s: unknown kind %q", a.Name, a.Kind)
	}

	say("Opening " + a.Name + " through " + proxyURL)
	cmd := exec.Command(exe, append(flags, args...)...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		// A browser hands the window to its running profile instance and exits 0.
		if err == nil && a.Kind == Browser {
			return nil
		}
		return fmt.Errorf("%s exited right after start: %v", a.Name, err)
	case <-time.After(time.Second):
		return nil
	}
}

// Command is a CLI app's program with the proxy env, for the terminal it runs in.
func Command(cfg *proxy.Config, a App, args []string) (*exec.Cmd, error) {
	if err := requireProxy(cfg); err != nil {
		return nil, err
	}
	bin := LookBin(a.Bin)
	if bin == "" {
		return nil, fmt.Errorf("%s is not installed: clp install %s", a.Bin, a.ID)
	}
	if len(args) == 0 {
		args = a.Args
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), Env(cfg)...)
	return cmd, nil
}

// InstallCommand is the app's install command with the proxy env.
func InstallCommand(cfg *proxy.Config, a App) (*exec.Cmd, error) {
	if a.Install == "" {
		return nil, fmt.Errorf("%s has no install command", a.Name)
	}
	if err := requireProxy(cfg); err != nil {
		return nil, err
	}
	cmd := exec.Command("/bin/sh", "-c", a.Install)
	cmd.Env = append(os.Environ(), Env(cfg)...)
	return cmd, nil
}

// Terminal runs `cli args...` in a new window of the user's terminal app: a
// .command file opens there without an Apple Events permission.
func Terminal(cli string, args ...string) error {
	dir := filepath.Join(supportDir(), "run")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	words := []string{shellQuote(cli)}
	for _, a := range args {
		words = append(words, shellQuote(a))
	}
	// One file per command and app: args[0] is open or install, args[1] the app id.
	path := filepath.Join(dir, strings.Join(args[:min(2, len(args))], "-")+".command")
	script := "#!/bin/sh\nclear\n" + strings.Join(words, " ") + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		return err
	}
	return exec.Command("open", path).Run()
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// profileDir is the browser profile that goes through the proxy.
func profileDir(a App) string { return filepath.Join(supportDir(), "profiles", a.ID) }

// firefoxProfile points the profile at the SOCKS port, DNS included.
func firefoxProfile(a App, cfg *proxy.Config) error {
	host, port, err := net.SplitHostPort(cfg.Listen.SOCKS)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(profileDir(a), 0o755); err != nil {
		return err
	}
	prefs := fmt.Sprintf(`user_pref("network.proxy.type", 1);
user_pref("network.proxy.socks", %q);
user_pref("network.proxy.socks_port", %s);
user_pref("network.proxy.socks_version", 5);
user_pref("network.proxy.socks_remote_dns", true);
user_pref("network.proxy.no_proxies_on", "localhost, 127.0.0.1, ::1");
user_pref("browser.shell.checkDefaultBrowser", false);
`, host, port)
	return os.WriteFile(filepath.Join(profileDir(a), "user.js"), []byte(prefs), 0o644)
}

// quit closes a running Chromium app: proxy flags only apply at start. It asks
// first, then sends SIGTERM, since Apple Events may be denied.
func quit(a App, bundle, exe string, say func(string)) error {
	pids := func() []int {
		out, _ := exec.Command("ps", "-axww", "-o", "pid=,args=").Output()
		var ids []int
		for _, line := range strings.Split(string(out), "\n") {
			var pid int
			if _, err := fmt.Sscan(line, &pid); err != nil {
				continue
			}
			args := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "0123456789"))
			if args == exe || strings.HasPrefix(args, exe+" ") {
				ids = append(ids, pid)
			}
		}
		return ids
	}
	gone := func(d time.Duration) bool {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
			if len(pids()) == 0 {
				return true
			}
		}
		return len(pids()) == 0
	}
	if len(pids()) == 0 {
		return nil
	}
	say("Quitting the running " + a.Name)
	exec.Command("osascript", "-e", fmt.Sprintf("tell application %q to quit", bundle)).Run()
	if gone(5 * time.Second) {
		return nil
	}
	for _, pid := range pids() {
		syscall.Kill(pid, syscall.SIGTERM)
	}
	if gone(5 * time.Second) {
		return nil
	}
	return errors.New("the running " + a.Name + " did not quit, close it and try again")
}

// LauncherPath is the app's Dock launcher in the user's ~/Applications.
func LauncherPath(a App) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Applications", a.Name+" (Proxy).app")
}

const launcherPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleExecutable</key><string>launch</string>
  <key>CFBundleIdentifier</key><string>local.claude-proxy.launcher.%s</string>
  <key>CFBundleName</key><string>%s (Proxy)</string>
  <key>CFBundleDisplayName</key><string>%s (Proxy)</string>
  <key>CFBundleIconFile</key><string>AppIcon</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleVersion</key><string>1.0</string>
  <key>CFBundleShortVersionString</key><string>1.0</string>
</dict>
</plist>
`

// InstallLauncher writes ~/Applications/<Name> (Proxy).app: a shim that runs
// `cli open <id>`, with the app's icon. A CLI app's launcher opens Terminal.
func InstallLauncher(cli string, a App) (string, error) {
	app := LauncherPath(a)
	macos := filepath.Join(app, "Contents", "MacOS")
	res := filepath.Join(app, "Contents", "Resources")
	for _, d := range []string{macos, res} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	plist := fmt.Sprintf(launcherPlist, a.ID, xmlEscape(a.Name), xmlEscape(a.Name))
	if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		return "", err
	}
	if bundle := locate(a); bundle != "" && a.Kind != CLI {
		if name := plistValue(bundle, "CFBundleIconFile"); name != "" {
			if filepath.Ext(name) == "" {
				name += ".icns"
			}
			if data, err := os.ReadFile(filepath.Join(bundle, "Contents", "Resources", name)); err == nil {
				os.WriteFile(filepath.Join(res, "AppIcon.icns"), data, 0o644)
			}
		}
	}
	shim := fmt.Sprintf("#!/bin/sh\nexec %s open %s \"$@\"\n", shellQuote(cli), shellQuote(a.ID))
	return app, os.WriteFile(filepath.Join(macos, "launch"), []byte(shim), 0o755)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
