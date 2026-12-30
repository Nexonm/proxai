//go:build darwin

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"proxai/internal/proxy"
	"proxai/internal/updater"
	"proxai/internal/version"
)

const (
	installedApp          = "/Applications/Proxai.app"
	installedUpdateCLI    = installedApp + "/Contents/MacOS/Proxai-service"
	updateRoot            = "/private/var/db/proxai-update"
	maxEnvelopeBytes      = updater.MaxEnvelopeBytes
	maxUpdateArchiveBytes = updater.MaxArchiveBytes
	maxUpdateHelperBytes  = 128 << 20
)

// The helper is an ordinary root-owned executable; it has no setuid bit,
// listener or launchd job. The OS administrator prompt authorizes each run.
func cmdUpdate(args []string) int {
	if len(args) == 0 || (args[0] != "setup" && args[0] != "apply") ||
		(args[0] == "setup" && len(args) != 1) || (args[0] == "apply" && len(args) != 3) {
		fmt.Fprintln(os.Stderr, "Usage: sudo proxai update setup | update apply <envelope> <archive>")
		return 2
	}
	if os.Geteuid() != 0 {
		return exitCode(errors.New("administrator authorization is required"))
	}
	// Never inherit a caller-configured CLP_RUNTIME_DIR, CLP_CONFIG, PATH, or
	// DYLD environment for service discovery or privileged subprocesses.
	os.Clearenv()
	os.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	exe, err := os.Executable()
	if err != nil {
		return exitCode(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return exitCode(err)
	}
	if args[0] == "setup" && exe != installedUpdateCLI {
		return exitCode(errors.New("set up updates from the installed Proxai application"))
	}
	if args[0] == "apply" && exe != updater.HelperPath {
		return exitCode(errors.New("use the installed privileged update helper"))
	}
	if err := ensureUpdateDirectory(updateRoot, 0); err != nil {
		return exitCode(err)
	}
	release, err := lockUpdate(updateRoot)
	if err != nil {
		return exitCode(err)
	}
	defer release()
	if err := checkApplicationsDirectory(); err != nil {
		return exitCode(err)
	}
	if args[0] == "setup" {
		return exitCode(setupUpdateHelper())
	}
	if err := checkUpdateHelper(); err != nil {
		return exitCode(err)
	}
	return exitCode(applyUpdate(args[1], args[2]))
}

// Service commands from this version share the same lock as the updater.
// An administrator using an older binary or invoking launchctl directly is
// outside this lock; the updater still rechecks the trusted job hash.
func cmdServiceWithUpdateLock(o *opts, args []string) int {
	if os.Geteuid() != 0 || len(args) != 1 || (args[0] != "install" && args[0] != "repair" && args[0] != "uninstall") {
		return cmdService(o, args)
	}
	if err := ensureUpdateDirectory(updateRoot, 0); err != nil {
		return exitCode(err)
	}
	release, err := lockUpdate(updateRoot)
	if err != nil {
		return exitCode(err)
	}
	defer release()
	return cmdService(o, args)
}

// /Applications normally permits writes to the admin group, so ordinary
// non-admin accounts must not also have write access. An already authorized
// administrator can always manipulate local software outside this updater.
func checkApplicationsDirectory() error {
	path := filepath.Dir(installedApp)
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != 0 || st.Mode&0002 != 0 {
		return errors.New("unsafe Applications directory")
	}
	if st.Mode&0020 != 0 {
		group, err := user.LookupGroup("admin")
		if err != nil {
			return err
		}
		gid, err := strconv.Atoi(group.Gid)
		if err != nil || uint32(gid) != st.Gid {
			return errors.New("unexpected writable Applications directory group")
		}
	}
	out, err := exec.Command("/bin/ls", "-lde", path).Output()
	if err != nil || len(bytes.Split(bytes.TrimSpace(out), []byte("\n"))) != 1 {
		return errors.New("unexpected ACL on Applications directory")
	}
	return nil
}

func ensureUpdateDirectory(path string, uid uint32) error {
	// All ancestors of the fixed root must be protected. No automatic repair
	// of an unsafe existing directory, ACL or symlink.
	for p := filepath.Dir(path); p != "/"; p = filepath.Dir(p) {
		if err := checkProtectedDir(p, uid, false); err != nil {
			return err
		}
	}
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return checkProtectedDir(path, uid, true)
}

func checkProtectedDir(path string, uid uint32, private bool) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uid || st.Mode&0022 != 0 ||
		(private && st.Mode&0077 != 0) {
		return fmt.Errorf("unsafe update directory: %s", path)
	}
	// ACLs may permit writes independently of POSIX mode bits.
	out, err := exec.Command("/bin/ls", "-lde", path).Output()
	if err != nil {
		return err
	}
	if len(bytes.Split(bytes.TrimSpace(out), []byte("\n"))) != 1 {
		return fmt.Errorf("unexpected ACL on update directory: %s", path)
	}
	return nil
}

// Lock is machine-wide, and the inode lives in a root-only directory. A stale
// file after a crash is fine: the kernel releases flock with the process.
func lockUpdate(root string) (func(), error) {
	fd, err := unix.Open(filepath.Join(root, "lock"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 ||
		st.Uid != uint32(os.Geteuid()) || st.Mode&0077 != 0 {
		unix.Close(fd)
		return nil, errors.New("unsafe update lock")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		return nil, errors.New("another Proxai update is in progress")
	}
	return func() { unix.Close(fd) }, nil
}

// Open user-provided files without traversing symlinks, including all parent
// components. Never read arbitrary root-owned files on behalf of the caller.
// The private parent and both inputs must have the same ordinary-user owner.
func openUpdateInput(path string, max int64) (*os.File, uint32, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, 0, errors.New("invalid update input path")
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	dir, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, err
	}
	defer func() { unix.Close(dir) }()
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dir, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, 0, errors.New("unsafe update input directory")
		}
		unix.Close(dir)
		dir = next
	}
	var parent unix.Stat_t
	if err := unix.Fstat(dir, &parent); err != nil {
		return nil, 0, err
	}
	fd, err := unix.Openat(dir, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, errors.New("cannot open update input")
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG ||
		st.Nlink != 1 || st.Uid == 0 || st.Uid != parent.Uid ||
		st.Mode&0077 != 0 || parent.Mode&0077 != 0 || st.Size <= 0 || st.Size > max {
		unix.Close(fd)
		return nil, 0, errors.New("unsafe or oversized update input")
	}
	return os.NewFile(uintptr(fd), "update input"), st.Uid, nil
}

func checkUpdateHelper() error {
	dir := filepath.Dir(updater.HelperPath)
	if err := checkProtectedDir(filepath.Dir(dir), 0, false); err != nil {
		return err
	}
	if err := checkProtectedDir(dir, 0, false); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Lstat(updater.HelperPath, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != 0 || st.Nlink != 1 || st.Mode&0022 != 0 || st.Mode&0111 == 0 ||
		st.Mode&(unix.S_ISUID|unix.S_ISGID) != 0 {
		return errors.New("unsafe privileged update helper")
	}
	out, err := exec.Command("/bin/ls", "-lde", updater.HelperPath).Output()
	if err != nil || len(bytes.Split(bytes.TrimSpace(out), []byte("\n"))) != 1 {
		return errors.New("unexpected ACL on privileged update helper")
	}
	return nil
}

func setupUpdateHelper() error {
	// Bootstrap is an explicitly authorized operation from a manually
	// installed app; ad-hoc signing checks bundle integrity, not publisher ID.
	if _, err := validateUpdateBundle(installedApp, version.Release()); err != nil {
		return err
	}
	dir := filepath.Dir(updater.HelperPath)
	if err := checkProtectedDir(filepath.Dir(dir), 0, false); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := checkProtectedDir(dir, 0, false); err != nil {
		return err
	}
	if _, err := os.Lstat(updater.HelperPath); err == nil {
		if err := checkUpdateHelper(); err != nil {
			return err
		}
		return nil // do not overwrite a working helper with a manual downgrade
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return installHelperFrom(installedUpdateCLI)
}

func installHelperFrom(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "update helper")
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG ||
		st.Nlink != 1 || st.Size <= 0 || st.Size > maxUpdateHelperBytes {
		return errors.New("invalid update helper binary")
	}
	tmp, err := os.CreateTemp(filepath.Dir(updater.HelperPath), ".proxai-helper-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(f, maxUpdateHelperBytes+1))
	if err != nil || n != st.Size {
		tmp.Close()
		return errors.New("update helper changed during copy")
	}
	if err := errors.Join(tmp.Chmod(0755), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--strict", tmp.Name()).CombinedOutput(); err != nil {
		return fmt.Errorf("update helper signature is invalid: %w: %s", err, out)
	}
	if _, err := os.Lstat(updater.HelperPath); err == nil {
		if err := checkUpdateHelper(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp.Name(), updater.HelperPath); err != nil {
		return err
	}
	return syncUpdateDir(filepath.Dir(updater.HelperPath))
}

type updateBundleInfo struct {
	ID         string `json:"CFBundleIdentifier"`
	Version    string `json:"CFBundleShortVersionString"`
	Build      string `json:"CFBundleVersion"`
	Executable string `json:"CFBundleExecutable"`
	MinimumOS  string `json:"LSMinimumSystemVersion"`
}

func readUpdateBounded(path string, limit int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "update metadata")
	defer f.Close()
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > limit || st.Size <= 0 {
		return nil, errors.New("invalid update metadata file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(raw)) > limit {
		return nil, errors.New("update metadata exceeds limit")
	}
	return raw, err
}

func plistJSON(raw []byte, target any) error {
	if len(raw) == 0 || len(raw) > 1<<20 {
		return errors.New("invalid plist size")
	}
	cmd := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", "-")
	cmd.Stdin = bytes.NewReader(raw)
	out, err := cmd.Output()
	if err != nil {
		return errors.New("cannot parse Proxai plist")
	}
	return json.Unmarshal(out, target)
}

func readBundleInfo(path string) (updateBundleInfo, error) {
	var info updateBundleInfo
	for _, p := range []string{path, filepath.Join(path, "Contents"), filepath.Join(path, "Contents", "MacOS")} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return info, errors.New("unsafe Proxai bundle directory")
		}
	}
	raw, err := readUpdateBounded(filepath.Join(path, "Contents", "Info.plist"), 1<<20)
	if err != nil {
		return info, err
	}
	if err = plistJSON(raw, &info); err != nil {
		return info, err
	}
	if info.ID != "com.nexonm.proxai.gui" || info.Executable != "Proxai-gui" || info.Version == "" || info.Build != info.Version {
		return info, errors.New("unexpected Proxai bundle metadata")
	}
	return info, nil
}

func validateUpdateBundle(path, wantVersion string) (updateBundleInfo, error) {
	info, err := readBundleInfo(path)
	if err != nil {
		return info, err
	}
	if info.Version != wantVersion {
		return info, errors.New("Proxai bundle version does not match the signed release")
	}
	for _, name := range []string{"Proxai-gui", "Proxai-service"} {
		bin := filepath.Join(path, "Contents", "MacOS", name)
		fi, err := os.Lstat(bin)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0111 == 0 {
			return info, errors.New("missing Proxai executable")
		}
		file, err := macho.Open(bin)
		if err != nil {
			return info, errors.New("invalid Proxai executable architecture")
		}
		want := macho.CpuArm64
		if runtime.GOARCH == "amd64" {
			want = macho.CpuAmd64
		}
		if file.Cpu != want {
			file.Close()
			return info, errors.New("Proxai binary does not match this Mac architecture")
		}
		if err := file.Close(); err != nil {
			return info, err
		}
	}
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", path).CombinedOutput(); err != nil {
		return info, fmt.Errorf("bundle code signature invalid: %w: %s", err, out)
	}
	return info, nil
}

type updateService struct {
	UID       int    `json:"uid"`
	User      string `json:"user"`
	PlistHash string `json:"plistHash"`
}

func inspectUpdateService() (updateService, error) {
	for _, path := range []string{legacyServicePlist, pythonWatchdogPlist} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return updateService{}, errors.New("legacy service must be repaired manually before updating")
		}
	}
	raw, err := proxy.ReadTrustedServicePlist(servicePlist)
	if err != nil {
		return updateService{}, errors.New("update requires a healthy installed Proxai service; use manual installation otherwise")
	}
	var p struct {
		Label                                  string
		ProgramArguments                       []string
		UserName, GroupName, StandardErrorPath string
		RunAtLoad, KeepAlive                   bool
		EnvironmentVariables                   map[string]string
	}
	if err = plistJSON(raw, &p); err != nil {
		return updateService{}, err
	}
	a := p.ProgramArguments
	if p.Label != serviceLabel || len(a) != 4 || a[0] != installedUpdateCLI || a[1] != "run" || a[2] != "-config" ||
		a[3] != proxy.SharedConfigPath() || p.GroupName != "staff" || !p.RunAtLoad || !p.KeepAlive {
		return updateService{}, errors.New("custom or legacy service requires manual update")
	}
	u, err := user.Lookup(p.UserName)
	if err != nil {
		return updateService{}, errors.New("installed service account unavailable")
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil || uid <= 0 || p.StandardErrorPath != fmt.Sprintf("/private/var/db/proxai-runtime/daemon-%d.log", uid) ||
		p.EnvironmentVariables["HOME"] != u.HomeDir || p.EnvironmentVariables["PATH"] != "/usr/bin:/bin:/usr/sbin:/sbin" ||
		len(p.EnvironmentVariables) != 2 {
		return updateService{}, errors.New("unexpected installed service identity or configuration")
	}
	sum := sha256.Sum256(raw)
	return updateService{UID: uid, User: p.UserName, PlistHash: hex.EncodeToString(sum[:])}, nil
}

func (s updateService) revalidate() error {
	current, err := inspectUpdateService()
	if err != nil {
		return err
	}
	if current != s {
		return errors.New("service configuration changed during update")
	}
	return nil
}

func (s updateService) verify(wantVersion string, timeout time.Duration) error {
	until := time.Now().Add(timeout)
	for {
		if err := s.revalidate(); err != nil {
			return err
		}
		pid, err := serviceProcessPID(serviceLabel)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			st, err := proxy.NewServiceClient(s.UID, pid).StatusContext(ctx, false)
			cancel()
			if err == nil && st.Process != nil && st.Process.PID == pid && st.Process.Version == wantVersion {
				if st.Process.StorageError != "" {
					return errors.New("updated service cannot access its storage")
				}
				if st.State == "foreign" {
					return errors.New("another process controls the proxy ports")
				}
				return nil
			}
		}
		if time.Now().After(until) {
			return errors.New("verified launchd service did not start with expected version")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (s updateService) stop() error {
	if err := s.revalidate(); err != nil {
		return err
	}
	pid, err := serviceProcessPID(serviceLabel)
	if err != nil && serviceLoaded() {
		return err
	}
	if err := stopServiceLabel(serviceLabel); err != nil {
		return err
	}
	if pid <= 0 {
		return nil
	}
	// Job unload alone is insufficient: wait for the old PID to release its
	// sockets. Never signal or kill a process that may belong to another user.
	until := time.Now().Add(10 * time.Second)
	for {
		err := unix.Kill(pid, 0)
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		if err != nil && !errors.Is(err, unix.EPERM) {
			return err
		}
		if time.Now().After(until) {
			return errors.New("previous service process did not exit")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s updateService) start(wantVersion string) error {
	if err := s.revalidate(); err != nil {
		return err
	}
	if !serviceLoaded() {
		if err := bootstrap(); err != nil {
			return err
		}
	}
	return s.verify(wantVersion, 20*time.Second)
}

// The journal is stored in the root-only update directory. An incomplete
// journal is recovered by the next authorized helper invocation before any
// new archive is accepted. A committed journal retains exactly one old
// bundle until the next successful update attempt.
type updateJournal struct {
	OldVersion string        `json:"oldVersion"`
	NewVersion string        `json:"newVersion"`
	StagedApp  string        `json:"stagedApp"`
	StageDir   string        `json:"stageDir"`
	Service    updateService `json:"service"`
	Committed  bool          `json:"committed"`
	RolledBack bool          `json:"rolledBack"`
}

type updateTransaction struct {
	app     string
	inspect func(string) (string, error)
	stop    func() error
	start   func(string) error
	swap    func(string, string) error
	persist func(updateJournal) error
}

func (t updateTransaction) install(j updateJournal) (result error) {
	if err := t.persist(j); err != nil {
		return err
	}
	// bootout, not the daemon's Down API: it preserves saved Auto/pinned/down.
	if err := t.stop(); err != nil {
		return errors.Join(err, t.recover(j))
	}
	if err := t.swap(t.app, j.StagedApp); err != nil {
		return errors.Join(err, t.recover(j))
	}
	if err := t.start(j.NewVersion); err != nil {
		return errors.Join(err, t.recover(j))
	}
	j.Committed = true
	if err := t.persist(j); err != nil {
		j.Committed = false
		return errors.Join(err, t.recover(j))
	}
	return nil
}

func (t updateTransaction) recover(j updateJournal) error {
	if j.Committed || j.RolledBack {
		return nil
	}
	current, err := t.inspect(t.app)
	if err != nil {
		return err
	}
	staged, err := t.inspect(j.StagedApp)
	if err != nil {
		return err
	}
	switch {
	case current == j.NewVersion && staged == j.OldVersion:
		if err = t.stop(); err != nil {
			return err
		}
		if err = t.swap(t.app, j.StagedApp); err != nil {
			return err
		}
	case current == j.OldVersion && staged == j.NewVersion:
		// Crash before swap, or swap already reversed. No bundle change.
	default:
		return errors.New("ambiguous app versions during update recovery; manual repair required")
	}
	if err = t.start(j.OldVersion); err != nil {
		return fmt.Errorf("restore previous service: %w", err)
	}
	// A previous commit write may have renamed the file but failed its
	// directory fsync. Record the successful recovery explicitly; otherwise
	// that stale committed marker could imply the failed version is trusted.
	j.Committed = false
	j.RolledBack = true
	return t.persist(j)
}

func syncUpdateDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func writeUpdateJournal(root string, j updateJournal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return writeUpdateState(root, "journal.json", data)
}

func writeUpdateState(root, name string, data []byte) error {
	f, err := os.CreateTemp(root, ".journal-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(root, name)); err != nil {
		return err
	}
	return syncUpdateDir(root)
}

func validateJournal(root string, j updateJournal) error {
	// No arbitrary paths, even from a corrupted journal. Direct stage child,
	// app nested beneath it and every directory still root-private.
	if filepath.Dir(j.StageDir) != root || j.StagedApp == j.StageDir ||
		!strings.HasPrefix(j.StagedApp, j.StageDir+"/") || filepath.Base(j.StagedApp) != "Proxai.app" ||
		filepath.Clean(j.StagedApp) != j.StagedApp || j.OldVersion == "" || j.NewVersion == "" || j.OldVersion == j.NewVersion ||
		j.Service.UID <= 0 || j.Service.PlistHash == "" || (j.Committed && j.RolledBack) {
		return errors.New("unsafe update recovery journal")
	}
	for p := filepath.Dir(j.StagedApp); p != root; p = filepath.Dir(p) {
		if err := checkProtectedDir(p, uint32(os.Geteuid()), false); err != nil {
			return err
		}
	}
	return nil
}

func updateOps(j updateJournal) updateTransaction {
	return updateTransaction{
		app:     installedApp,
		inspect: func(path string) (string, error) { v, err := readBundleInfo(path); return v.Version, err },
		stop:    j.Service.stop, start: func(want string) error {
			if _, err := validateUpdateBundle(installedApp, want); err != nil {
				return err
			}
			return j.Service.start(want)
		},
		swap: func(a, b string) error {
			if err := unix.RenamexNp(a, b, unix.RENAME_SWAP); err != nil {
				return fmt.Errorf("atomic application replacement unavailable: %w", err)
			}
			return errors.Join(syncUpdateDir(filepath.Dir(a)), syncUpdateDir(filepath.Dir(b)))
		},
		persist: func(j updateJournal) error { return writeUpdateJournal(updateRoot, j) },
	}
}

func readUpdateJournal(root string) (updateJournal, bool, error) {
	var j updateJournal
	path := filepath.Join(root, "journal.json")
	raw, err := readUpdateBounded(path, maxEnvelopeBytes)
	if errors.Is(err, os.ErrNotExist) {
		return j, false, nil
	}
	if err != nil {
		return j, false, err
	}
	if len(raw) > maxEnvelopeBytes {
		return j, false, errors.New("invalid update recovery journal")
	}
	if err = json.Unmarshal(raw, &j); err != nil {
		return j, false, err
	}
	if err = validateJournal(root, j); err != nil {
		return j, false, err
	}
	return j, true, nil
}

func clearUpdateJournal(root string, j updateJournal) error {
	if err := validateJournal(root, j); err != nil {
		return err
	}
	// Commit the removal of the journal before removing its staging tree.
	// A crash between these operations leaves an inert private orphan,
	// never a recovery journal whose old bundle has disappeared.
	if err := os.Remove(filepath.Join(root, "journal.json")); err != nil {
		return err
	}
	if err := syncUpdateDir(root); err != nil {
		return err
	}
	return os.RemoveAll(j.StageDir)
}

func updateHighwater(root, current string, previous updateJournal, exists bool) (string, error) {
	high := current
	raw, err := readUpdateBounded(filepath.Join(root, "highest-version"), 128)
	if err == nil {
		candidate := strings.TrimSpace(string(raw))
		cmp, err := updater.CompareVersions(candidate, high)
		if err != nil {
			return "", errors.New("invalid installed update version record")
		}
		if cmp > 0 {
			high = candidate
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if exists && previous.Committed {
		cmp, err := updater.CompareVersions(previous.NewVersion, high)
		if err != nil {
			return "", err
		}
		if cmp > 0 {
			high = previous.NewVersion
		}
	}
	return high, nil
}

func matchesMinimumOS(bundle, signed string) bool {
	normalize := func(v string) string {
		if strings.Count(v, ".") == 1 {
			return v + ".0"
		}
		return v
	}
	cmp, err := updater.CompareVersions(normalize(bundle), normalize(signed))
	return err == nil && cmp == 0
}

func checkSwapVolume(a, b string) error {
	var x, y unix.Stat_t
	if err := unix.Lstat(a, &x); err != nil {
		return err
	}
	if err := unix.Lstat(b, &y); err != nil {
		return err
	}
	if x.Dev != y.Dev {
		return errors.New("application and update stage are on different filesystems; use manual installation")
	}
	return nil
}

func stageHelperCandidate(stageDir, app string) (string, error) {
	source := filepath.Join(app, "Contents", "MacOS", "Proxai-service")
	f, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxUpdateHelperBytes {
		return "", errors.New("invalid staged helper executable")
	}
	candidate := filepath.Join(stageDir, "helper-candidate")
	out, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	n, cerr := io.Copy(out, io.LimitReader(f, maxUpdateHelperBytes+1))
	if err := errors.Join(cerr, out.Sync(), out.Close()); err != nil {
		return "", err
	}
	if n != fi.Size() {
		return "", errors.New("staged helper executable changed during copy")
	}
	return candidate, nil
}

func syncStagedBundle(path string) error {
	return filepath.WalkDir(path, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return syncUpdateDir(p)
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected entry in staged bundle")
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	})
}

func applyUpdate(envelopePath, archivePath string) error {
	// Recover only known root-owned stages, never trust caller paths.
	previous, exists, err := readUpdateJournal(updateRoot)
	if err != nil {
		return err
	}
	if exists && previous.Committed {
		// If a commit-marker write was only partly durable and the subsequent
		// recovery succeeded, an old app plus new staged app proves that the
		// atomic exchange was reversed. Reconcile before advancing highwater.
		app, ae := readBundleInfo(installedApp)
		staged, se := readBundleInfo(previous.StagedApp)
		if ae == nil && se == nil && app.Version == previous.OldVersion && staged.Version == previous.NewVersion {
			previous.Committed = false
			previous.RolledBack = true
			if err := writeUpdateJournal(updateRoot, previous); err != nil {
				return err
			}
		}
	}
	if exists && !previous.Committed {
		if !previous.RolledBack {
			if err := updateOps(previous).recover(previous); err != nil {
				return fmt.Errorf("recover interrupted update: %w", err)
			}
		}
		if err := clearUpdateJournal(updateRoot, previous); err != nil {
			return err
		}
		exists = false
	}
	installed, err := readBundleInfo(installedApp)
	if err != nil {
		return err
	}
	if _, err := validateUpdateBundle(installedApp, installed.Version); err != nil {
		return err
	}
	svc, err := inspectUpdateService()
	if err != nil {
		return err
	}
	if err = svc.verify(installed.Version, 3*time.Second); err != nil {
		return err
	}

	envelope, owner, err := openUpdateInput(envelopePath, maxEnvelopeBytes)
	if err != nil {
		return err
	}
	defer envelope.Close()
	raw, err := io.ReadAll(io.LimitReader(envelope, maxEnvelopeBytes+1))
	if err != nil || int64(len(raw)) > maxEnvelopeBytes {
		return errors.New("invalid update manifest")
	}
	archive, archiveOwner, err := openUpdateInput(archivePath, maxUpdateArchiveBytes)
	if err != nil {
		return err
	}
	defer archive.Close()
	if owner != archiveOwner {
		return errors.New("update inputs belong to different users")
	}
	osVersion, err := exec.Command("/usr/bin/sw_vers", "-productVersion").Output()
	if err != nil {
		return err
	}
	high, err := updateHighwater(updateRoot, installed.Version, previous, exists)
	if err != nil {
		return err
	}
	// Preserve the maximum trusted successfully installed version across
	// manually installed older builds and journal cleanup.
	if err := writeUpdateState(updateRoot, "highest-version", []byte(high+"\n")); err != nil {
		return err
	}
	client := updater.ProductionClient(high, runtime.GOARCH, strings.TrimSpace(string(osVersion)))
	u, err := client.VerifyEnvelope(raw)
	if err != nil {
		return err
	}
	stage, err := client.PrepareLocal(u, archive, updateRoot)
	if err != nil {
		return err
	}
	preserve := false
	defer func() {
		if !preserve {
			stage.Cleanup()
		}
	}()
	bundle, err := validateUpdateBundle(stage.AppPath, u.Manifest.Version)
	if err != nil {
		return err
	}
	if !matchesMinimumOS(bundle.MinimumOS, u.Artifact.MinMacOS) {
		return errors.New("bundle minimum macOS does not match signed release metadata")
	}
	j := updateJournal{OldVersion: installed.Version, NewVersion: u.Manifest.Version, StagedApp: stage.AppPath, StageDir: stage.Dir, Service: svc}
	if err := validateJournal(updateRoot, j); err != nil {
		return err
	}
	if err := checkSwapVolume(installedApp, stage.AppPath); err != nil {
		return err
	}
	if err := syncStagedBundle(stage.AppPath); err != nil {
		return err
	}
	candidate, err := stageHelperCandidate(stage.Dir, stage.AppPath)
	if err != nil {
		return err
	}
	if err := syncUpdateDir(stage.Dir); err != nil {
		return err
	}
	if exists {
		if err := clearUpdateJournal(updateRoot, previous); err != nil {
			return err
		}
	}
	// Recheck identity immediately before the transaction.
	if err := svc.verify(installed.Version, 3*time.Second); err != nil {
		return err
	}
	preserve = true // journal recovery needs the stage even when installation fails
	if err := updateOps(j).install(j); err != nil {
		return fmt.Errorf("update failed; previous version retained or recovery required: %w", err)
	}
	if err := writeUpdateState(updateRoot, "highest-version", []byte(u.Manifest.Version+"\n")); err != nil {
		fmt.Fprintln(os.Stderr, "Warning: update completed; the committed recovery journal retains the new version.")
	}
	fmt.Printf("Proxai updated to %s; background service ready.\n", u.Manifest.Version)
	// Only refresh the helper from a private copy of the already verified
	// release, never from /Applications or the untrusted user download.
	// A failed helper refresh leaves the previous helper available. The
	// application/service update has already been committed.
	if err := installHelperFrom(candidate); err != nil {
		fmt.Fprintln(os.Stderr, "Warning: update completed; the previous privileged helper remains installed.")
	}
	return nil
}
