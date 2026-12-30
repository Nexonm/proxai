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
		for _, path := range []string{servicePlist, legacyServicePlist} {
			if _, err := proxy.ReadTrustedServicePlist(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return exitCode(err)
			}
		}
		o.user = repairUser(o.user, installedServiceUser(), o.fallbackUser)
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

// An explicit CLI request may change the account. The GUI only supplies
// a fallback, so repairing from a different Mac user does not silently
// take ownership of someone else's healthy service.
func repairUser(explicit, existing, fallback string) string {
	if explicit != "" {
		return explicit
	}
	if existing != "" {
		return existing
	}
	return fallback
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
	// Provision the new namespace before stopping an existing daemon. Nothing
	// under /tmp/proxai is trusted, even during migrations or rollback.
	logPath, err := proxy.PrepareServiceRuntime(uid, gid)
	if err != nil {
		return err
	}
	// Snapshot both service labels: a failed replacement of the *current*
	// label must also restore its plist and running state, not just legacy.
	previous, err := snapshotServiceJobs()
	if err != nil {
		return err
	}
	previous, err = prepareRollbackJobs(previous, gid, filepath.Dir(logPath))
	if err != nil {
		return err
	}
	var storage *storageRepair
	var stopped []serviceJob
	replacementWritten, bootstrapAttempted := false, false
	defer func() {
		if result != nil {
			// Stop a new process before returning its files to the old owner.
			if err := func() error {
				if bootstrapAttempted {
					return stopServiceLabel(serviceLabel)
				}
				return nil
			}(); err != nil {
				result = errors.Join(result, fmt.Errorf("cannot roll back running service: %w", err))
				if storage != nil {
					result = errors.Join(result, storage.finish(true))
				}
				return
			}
			if storage != nil {
				result = errors.Join(result, storage.finish(false))
			}
			jobs := stopped
			if replacementWritten {
				jobs = previous
			}
			result = errors.Join(result, restoreServiceJobs(jobs))
		} else if storage != nil {
			result = errors.Join(result, storage.finish(true))
		}
	}()
	for _, job := range previous {
		if job.loaded {
			if err := stopServiceLabel(job.label); err != nil {
				return err
			}
			stopped = append(stopped, job)
		}
	}
	if o.config == proxy.SharedConfigPath() {
		cfg, storage, err = prepareStorage(o.config, uid, gid)
		if err != nil {
			return err
		}
	}
	if err := stopPrivateDaemon(uid); err != nil {
		return err
	}
	// An unmanaged daemon may still be using the old ports. Never send
	// commands to its unauthenticated legacy socket or kill a foreign process.
	if proxy.PortUp(cfg.Listen.SOCKS) || proxy.PortUp(cfg.Listen.HTTP) {
		return errors.New("proxy ports are still in use; stop the old foreground proxy or other listener, then repair again")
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

	plist := fmt.Sprintf(plistTemplate, serviceLabel, xmlText(exe), xmlText(o.config), xmlText(o.user), xmlText(u.HomeDir), xmlText(logPath))
	if err := writeServicePlist(servicePlist, []byte(plist)); err != nil {
		return err
	}
	replacementWritten = true
	bootstrapAttempted = true
	if err := bootstrap(); err != nil {
		return err
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		pid, pidErr := serviceProcessPID(serviceLabel)
		if pidErr == nil {
			// A fresh client ties this request to both the expected UID and
			// launchd's reported PID, irrespective of HTTP response fields.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			st, err := proxy.NewServiceClient(uid, pid).StatusContext(ctx, false)
			cancel()
			if err == nil && st.Process != nil {
				if st.Process.StorageError != "" {
					return fmt.Errorf("service storage: %s", st.Process.StorageError)
				}
				break
			}
		}
		if time.Now().After(end) {
			return fmt.Errorf("verified service did not answer in 10s; log: %s", logPath)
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

// A foreground daemon from the new version is safe to stop: the client
// verifies its dedicated private namespace and kernel UID first. A legacy
// foreground daemon must be stopped by the operator; never use its socket.
func stopPrivateDaemon(uid int) error {
	c := proxy.NewPrivateClient(uid)
	if !c.Alive() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.PostContext(ctx, "/quit"); err != nil {
		return fmt.Errorf("stop previous foreground daemon: %w", err)
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if !c.Alive() {
			return nil
		}
	}
	return errors.New("previous foreground daemon did not stop")
}

func serviceProcessPID(label string) (int, error) {
	out, err := exec.Command("/bin/launchctl", "print", "system/"+label).Output()
	if err != nil {
		return 0, err
	}
	return parseServicePID(string(out))
}

func parseServicePID(out string) (int, error) {
	pid := 0
	for _, line := range strings.Split(out, "\n") {
		// launchctl print emits the job's PID at first-level indentation.
		if field, ok := strings.CutPrefix(line, "\tpid = "); ok {
			value, err := strconv.Atoi(strings.TrimSpace(field))
			if err != nil || value <= 0 || pid != 0 {
				return 0, errors.New("invalid or ambiguous launchd PID")
			}
			pid = value
		}
	}
	if pid == 0 {
		return 0, errors.New("launchd job has no process PID")
	}
	return pid, nil
}

// Reopening an old stderr path from a privileged launchd context would
// reintroduce the vulnerability. Preserve the job but redirect both streams
// to one protected log during rollback. This does not edit a live plist.
func prepareRollbackJobs(jobs []serviceJob, gid int, protectedDir string) ([]serviceJob, error) {
	for i := range jobs {
		if !jobs[i].exists {
			continue
		}
		data := jobs[i].data
		f, err := os.CreateTemp(protectedDir, ".rollback-plist-*")
		if err != nil {
			return nil, err
		}
		path := f.Name()
		err = func() error {
			defer os.Remove(path)
			_, err := f.Write(data)
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
			name, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :UserName", path).Output()
			uid := 0 // launchd system jobs without UserName run as root
			if err == nil {
				u, e := user.Lookup(strings.TrimSpace(string(name)))
				if e != nil {
					jobs[i].cannotRestart = true
				} else {
					uid, e = strconv.Atoi(u.Uid)
					if e != nil {
						return e
					}
				}
			}
			logPath, err := proxy.PrepareRollbackLog(uid, gid)
			if err != nil {
				return err
			}
			if err := rewritePlistLogs(path, logPath); err != nil {
				return err
			}
			jobs[i].data, err = os.ReadFile(path)
			return err
		}()
		if err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

func rewritePlistLogs(path, logPath string) error {
	for _, key := range []string{"StandardErrorPath", "StandardOutPath"} {
		if out, err := exec.Command("/usr/bin/plutil", "-replace", key, "-string", logPath, path).CombinedOutput(); err != nil {
			return fmt.Errorf("secure rollback %s: %w: %s", key, err, out)
		}
	}
	if out, err := exec.Command("/usr/bin/plutil", "-convert", "xml1", path).CombinedOutput(); err != nil {
		return fmt.Errorf("convert rollback plist: %w: %s", err, out)
	}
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
	cannotRestart  bool
}

func snapshotServiceJobs() ([]serviceJob, error) {
	jobs := []serviceJob{{label: serviceLabel, path: servicePlist}, {label: legacyServiceLabel, path: legacyServicePlist}, {label: pythonWatchdogLabel, path: pythonWatchdogPlist}}
	for i := range jobs {
		j := &jobs[i]
		data, err := proxy.ReadTrustedServicePlist(j.path)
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
			if j.cannotRestart {
				result = errors.Join(result, fmt.Errorf("previous %s account no longer exists; could not restart", j.label))
			} else {
				result = errors.Join(result, start(j.label, j.path))
			}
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

func serviceIPCInstalled() bool {
	for _, p := range []string{servicePlist, legacyServicePlist} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}
