package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"proxai/internal/proxy"
)

const (
	serviceLabel = "com.nexonm.proxai"
	servicePlist = "/Library/LaunchDaemons/com.nexonm.proxai.plist"
	// The python watchdog restarts the python proxy and would fight the daemon for the ports.
	pythonWatchdogLabel = "com.proxai.watchdog-py"
	pythonWatchdogPlist = "/Library/LaunchDaemons/com.proxai.watchdog-py.plist"
)

// The daemon runs as a regular user, not root: the ports are above 1024 and
// the SSH key and ~/.ssh/config are that user's.
const plistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>run</string>
        <string>-config</string>
        <string>%s</string>
    </array>
    <key>UserName</key>
    <string>%s</string>
    <key>GroupName</key>
    <string>staff</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>HOME</key>
        <string>%s</string>
        <key>PATH</key>
        <string>/usr/bin:/bin:/usr/sbin:/sbin</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>ThrottleInterval</key>
    <integer>10</integer>
    <key>StandardErrorPath</key>
    <string>%s</string>
</dict>
</plist>
`

func cmdService(o *opts, args []string) int {
	if len(args) != 1 || (args[0] != "install" && args[0] != "repair" && args[0] != "uninstall") {
		fmt.Fprintln(os.Stderr, "Usage: sudo proxai service [-user U] install|repair|uninstall")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintf(os.Stderr, "✗ needs root: sudo proxai service %s\n", args[0])
		return 1
	}
	if args[0] == "uninstall" {
		if err := uninstallServiceNamespace(); err != nil {
			return exitCode(err)
		}
		fmt.Println("● service removed, the proxy is stopped (up starts it without the service)")
		return 0
	}
	if args[0] == "repair" {
		if existing := installedServiceUser(); existing != "" {
			o.user = existing
		}
		// Never silently change a deliberately custom config to the global one.
		for _, path := range []string{servicePlist, legacyServicePlist} {
			if _, err := os.Stat(path); err != nil {
				continue
			}
			out, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :ProgramArguments:3", path).Output()
			if err != nil {
				return exitCode(fmt.Errorf("cannot determine existing service config: %w", err))
			}
			existing := strings.TrimSpace(string(out))
			if existing != o.config {
				return exitCode(fmt.Errorf("existing service uses a different config: %s; specify it explicitly with -config", existing))
			}
			break
		}
	}
	return exitCode(serviceInstall(o))
}

// A repair keeps the previously configured daemon account when it still
// exists; a migrated/missing account falls back to the invoking user.
func installedServiceUser() string {
	for _, path := range []string{servicePlist, legacyServicePlist} {
		out, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :UserName", path).Output()
		name := strings.TrimSpace(string(out))
		if err == nil && name != "" && name != "root" {
			if u, err := user.Lookup(name); err == nil && u.Uid != "0" {
				return name
			}
		}
	}
	return ""
}

func serviceInstall(o *opts) (result error) {
	if o.user == "" {
		o.user = os.Getenv("SUDO_USER")
	}
	if o.user == "" || o.user == "root" {
		return fmt.Errorf("can't tell which user the daemon should run as: run `sudo proxai service install` from your account or pass -user")
	}
	u, err := user.Lookup(o.user)
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil || uid == 0 {
		return fmt.Errorf("invalid daemon user %q", o.user)
	}
	staff, err := user.LookupGroup("staff")
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(staff.Gid)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}

	var cfg *proxy.Config
	if o.config != proxy.SharedConfigPath() {
		cfg, err = proxy.LoadConfig(o.config)
		if err != nil {
			return err
		}
	}
	// Snapshot both service labels: a failed replacement of the *current*
	// label must also restore its plist and running state, not just legacy.
	previous, err := snapshotServiceJobs()
	if err != nil {
		return err
	}
	var storage *storageRepair
	defer func() {
		if result != nil {
			// Stop a new process before returning its files to the old owner.
			if err := stopServiceLabel(serviceLabel); err != nil {
				result = errors.Join(result, fmt.Errorf("cannot roll back running service: %w", err))
				if storage != nil {
					result = errors.Join(result, storage.finish(true))
				}
				return
			}
			if storage != nil {
				result = errors.Join(result, storage.finish(false))
			}
			result = errors.Join(result, restoreServiceJobs(previous))
		} else if storage != nil {
			result = errors.Join(result, storage.finish(true))
		}
	}()
	for _, job := range previous {
		if job.loaded {
			if err := stopServiceLabel(job.label); err != nil {
				return err
			}
		}
	}
	c := proxy.NewClient()
	if c.Alive() {
		if err := c.Post("/quit"); err != nil {
			return err
		}
		for end := time.Now().Add(10 * time.Second); c.Alive() && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		}
		if c.Alive() {
			return fmt.Errorf("previous daemon did not stop")
		}
	}
	if o.config == proxy.SharedConfigPath() {
		cfg, storage, err = prepareStorage(o.config, uid, gid)
		if err != nil {
			return err
		}
	}
	// ssh -G prints the alias itself as hostname when there is no Host block.
	var missing []string
	for _, name := range serverNames(cfg) {
		out, _ := exec.Command("/usr/bin/sudo", "-u", o.user, "-H", "ssh", "-G", name).Output()
		if strings.Contains(string(out), "\nhostname "+name+"\n") {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		fmt.Printf("  %s no Host block in ~%s/.ssh/config for: %s, these routes will fail\n", yellow("!"), o.user, strings.Join(missing, ", "))
	}

	plist := fmt.Sprintf(plistTemplate, serviceLabel, xmlText(exe), xmlText(o.config), xmlText(o.user), xmlText(u.HomeDir), xmlText(proxy.LogPath()))
	if err := writeServicePlist(servicePlist, []byte(plist)); err != nil {
		return err
	}
	if err := bootstrap(); err != nil {
		return err
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		st, err := c.StatusContext(ctx, false)
		cancel()
		if err == nil && st.Process != nil && st.Process.User == o.user {
			if st.Process.StorageError != "" {
				return fmt.Errorf("service storage: %s", st.Process.StorageError)
			}
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("service did not answer in 10s as %s, log: %s", o.user, proxy.LogPath())
		}
	}
	for _, job := range previous {
		if job.label != serviceLabel && job.exists {
			if err := os.Remove(job.path); err != nil {
				return err
			}
		}
	}
	fmt.Printf("%s service installed: starts at boot as %s, restarted if it exits\n", green("●"), o.user)
	fmt.Println(cyan("\n  → status: proxai s · log: proxai logs"))
	return nil
}

func xmlText(value string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}

type serviceJob struct {
	label, path    string
	data           []byte
	exists, loaded bool
}

func snapshotServiceJobs() ([]serviceJob, error) {
	jobs := []serviceJob{{label: serviceLabel, path: servicePlist}, {label: legacyServiceLabel, path: legacyServicePlist}, {label: pythonWatchdogLabel, path: pythonWatchdogPlist}}
	for i := range jobs {
		j := &jobs[i]
		data, err := os.ReadFile(j.path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		j.data, j.exists = data, err == nil
		j.loaded = exec.Command("/bin/launchctl", "print", "system/"+j.label).Run() == nil
		if j.loaded && !j.exists {
			return nil, fmt.Errorf("loaded service %s has no plist to restore", j.label)
		}
	}
	return jobs, nil
}

func writeServicePlist(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".proxai-plist-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0644)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func restoreServiceJobs(jobs []serviceJob) error {
	return restoreJobs(jobs, func(label string) bool { return exec.Command("/bin/launchctl", "print", "system/"+label).Run() == nil }, func(label, path string) error {
		if out, err := exec.Command("/bin/launchctl", "bootstrap", "system", path).CombinedOutput(); err != nil {
			return fmt.Errorf("restore %s: %w: %s", label, err, out)
		}
		return nil
	})
}

func restoreJobs(jobs []serviceJob, loaded func(string) bool, start func(string, string) error) error {
	var result error
	for _, j := range jobs {
		if j.exists {
			if err := writeServicePlist(j.path, j.data); err != nil {
				result = errors.Join(result, err)
				continue
			}
		} else if err := os.Remove(j.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
		if j.loaded && !loaded(j.label) {
			result = errors.Join(result, start(j.label, j.path))
		}
	}
	return result
}

func serverNames(cfg *proxy.Config) []string {
	var names []string
	for n := range cfg.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func serviceLoaded() bool {
	return exec.Command("launchctl", "print", "system/"+serviceLabel).Run() == nil
}

// bootstrap retries error 5 a few times: launchd may still be finishing the bootout.
func bootstrap() error {
	var err error
	var out []byte
	for i := 0; i < 5; i++ {
		if out, err = exec.Command("launchctl", "bootstrap", "system", servicePlist).CombinedOutput(); err == nil || serviceLoaded() {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
}
