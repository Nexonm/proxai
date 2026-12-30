package serversetup

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const testAWGID = "abcdef0123456789"

type lifecycleLab struct {
	t                                      *testing.T
	root, mock, state, binary, unit, locks string
}

// Model commands and paths, not the host. No real systemctl, ufw, root or
// server is contacted. stat normalizes the test user's uid to root but checks
// real permission bits. Real systemd readiness/credentials require Linux E2E.
func newLifecycleLab(t *testing.T) *lifecycleLab {
	t.Helper()
	r := t.TempDir()
	l := &lifecycleLab{t: t, root: r, mock: filepath.Join(r, "mock"), state: filepath.Join(r, "state"), binary: filepath.Join(r, "binary"), unit: filepath.Join(r, "units"), locks: filepath.Join(r, "locks")}
	for _, d := range []string{l.mock, l.unit} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	l.write(filepath.Join(r, "udp"), "  sl  local_address\n", 0600)
	l.stub("flock", "exit 0\n")
	l.stub("stat", `
[ "$1" = -c ] || exit 2
case "$2" in
  %u) printf '0\n';;
  %a|%u:%a|%u:%a:%h)
    if [ "$(uname -s)" = Darwin ]; then mode=$(/usr/bin/stat -f %Lp "$3") || exit 1; else mode=$(/usr/bin/stat -c %a "$3") || exit 1; fi
    case "$2" in %u:%a) printf '0:%s\n' "$mode";; %u:%a:%h) if [ "$(uname -s)" = Darwin ]; then links=$(/usr/bin/stat -f %l "$3"); else links=$(/usr/bin/stat -c %h "$3"); fi; printf '0:%s:%s\n' "$mode" "$links";; *) printf '%s\n' "$mode";; esac;;
  *) exit 2;;
esac
`)
	l.stub("mv", `[ "$1" = -T ] && shift; /bin/mv "$@"`)
	l.stub("base64", `if [ "$(uname -s)" = Darwin ]; then exec /usr/bin/base64 -D; else exec /usr/bin/base64 -d; fi`)
	l.stub("sha256sum", `if [ "$(uname -s)" = Darwin ]; then exec /usr/bin/shasum -a 256 "$@"; else exec /usr/bin/sha256sum "$@"; fi`)
	l.stub("systemctl", `
case "$1" in
  --version) echo 'systemd 255 (test)' ;;
  daemon-reload) [ "${FAIL_RELOAD:-}" != 1 ] ;;
  enable) touch "$LAB/active" "$LAB/enabled"; [ "${FAIL_ENABLE:-}" != 1 ] || { echo "enable failed" >&2; exit 1; }; ;;
  is-active) [ -f "$LAB/active" ]; ;;
  stop) [ "${FAIL_STOP:-}" != 1 ] || exit 1; rm -f "$LAB/active"; ;;
  disable) [ "${FAIL_DISABLE:-}" != 1 ] || exit 1; rm -f "$LAB/enabled"; ;;
  is-enabled) if [ -f "$LAB/enabled" ]; then echo enabled; else echo disabled; exit 1; fi ;;
  show) if [ -f "$LAB/active" ]; then echo active; else echo inactive; fi ;;
  *) exit 2;;
esac
`)
	l.stub("ufw", `
case "$1" in
  status) echo 'Status: active'; if [ -f "$LAB/rule" ]; then echo '51820/udp ALLOW Anywhere'; fi ;;
  show) if [ -f "$LAB/rule" ]; then echo 'ufw allow 51820/udp'; fi ;;
  allow) touch "$LAB/rule"; [ "${FAIL_ALLOW:-}" != 1 ]; ;;
  --force) [ "${FAIL_UFW_DELETE:-}" != 1 ] || exit 1; rm -f "$LAB/rule"; ;;
  *) exit 2;;
esac
`)
	return l
}
func (l *lifecycleLab) write(path, data string, mode os.FileMode) {
	l.t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		l.t.Fatal(err)
	}
}
func (l *lifecycleLab) stub(name, script string) {
	l.write(filepath.Join(l.mock, name), "#!/bin/sh\n"+script+"\n", 0700)
}
func (l *lifecycleLab) substitute(script string) string {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	fmt.Fprint(z, "test component")
	if err := z.Close(); err != nil {
		l.t.Fatal(err)
	}
	hash := sha256.Sum256(b.Bytes())
	return strings.NewReplacer(
		"/usr/local/lib/claude-proxy-awg", l.binary, "/var/lib/claude-proxy-awg", l.state, "/etc/systemd/system", l.unit, "/run/proxai-awg-locks", l.locks,
		"/proc/net/udp6", filepath.Join(l.root, "udp6"), "/proc/net/udp", filepath.Join(l.root, "udp"),
		"@ID@", testAWGID, "@PORT@", "51820", "@OWNER@", strings.Repeat("a", 64), "@OPERATION@", strings.Repeat("b", 32), "@HASH@", hex.EncodeToString(hash[:]), "@BINARY@", base64.StdEncoding.EncodeToString(b.Bytes()), "@CONFIG@", base64.StdEncoding.EncodeToString([]byte(`{"test":true}`)),
	).Replace(script)
}
func (l *lifecycleLab) run(script string, extra ...string) (string, error) {
	cmd := exec.Command("sh", "-s")
	cmd.Env = append(os.Environ(), "PATH="+l.mock+":"+os.Getenv("PATH"), "LAB="+l.root)
	cmd.Env = append(cmd.Env, extra...)
	payload := l.substitute(script)
	if strings.Contains(payload, "/etc/systemd/system") || strings.Contains(payload, "/var/lib/claude-proxy-awg") || strings.Contains(payload, "/usr/local/lib/claude-proxy-awg") {
		l.t.Fatal("test attempted host path")
	}
	cmd.Stdin = strings.NewReader(payload)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
func (l *lifecycleLab) present(path string, want bool) {
	l.t.Helper()
	_, err := os.Stat(path)
	if (err == nil) != want || (err != nil && !os.IsNotExist(err)) {
		l.t.Fatalf("%s present=%v want=%v err=%v", path, err == nil, want, err)
	}
}
func (l *lifecycleLab) artifacts(want bool) {
	l.t.Helper()
	for _, p := range []string{filepath.Join(l.state, testAWGID), filepath.Join(l.binary, testAWGID), filepath.Join(l.unit, "proxai-awg-"+testAWGID+".service"), filepath.Join(l.root, "active"), filepath.Join(l.root, "enabled"), filepath.Join(l.root, "rule")} {
		l.present(p, want)
	}
}
func (l *lifecycleLab) install() {
	l.t.Helper()
	if out, err := l.run(awgInstallScript); err != nil {
		l.t.Fatalf("install: %v %s", err, out)
	}
	l.artifacts(true)
}

func TestAWGLifecycleIsolated(t *testing.T) {
	l := newLifecycleLab(t)
	l.install()
	unit, err := os.ReadFile(filepath.Join(l.unit, "proxai-awg-"+testAWGID+".service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Type=notify", "NotifyAccess=main", "DynamicUser=yes", "User=proxai-awg-" + testAWGID, "LoadCredential=config.json:" + filepath.Join(l.state, testAWGID, "config.json"), "ExecStart=" + filepath.Join(l.binary, testAWGID, "server") + " %d/config.json", "Restart=on-failure"} {
		if !strings.Contains(string(unit), line+"\n") {
			t.Errorf("missing unit line %s", line)
		}
	}
	for _, name := range []string{"config.json", "owner", "port", "operation", "lifecycle-v2", "ufw-added"} {
		info, e := os.Stat(filepath.Join(l.state, testAWGID, name))
		if e != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("bad permissions for %s: %v", name, e)
		}
	}
	other := filepath.Join(l.state, "other-service")
	if err = os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := l.run(awgRemoveScript); err != nil {
		t.Fatalf("remove: %v %s", err, out)
	}
	l.artifacts(false)
	l.present(other, true)
	// A delayed install with the same identifier must not undo the rollback.
	if out, err := l.run(awgInstallScript); err == nil || !strings.Contains(out, "cancelled") {
		t.Fatalf("delayed install: %v %s", err, out)
	}
	l.artifacts(false)
}

func TestAWGFailedInstallRollsBack(t *testing.T) {
	for _, fail := range []string{"FAIL_ENABLE=1", "FAIL_ALLOW=1"} {
		t.Run(fail, func(t *testing.T) {
			l := newLifecycleLab(t)
			if out, err := l.run(awgInstallScript, fail); err == nil || (!strings.Contains(out, "enable failed") && !strings.Contains(out, "could not open AWG")) {
				t.Fatalf("did not hit injected failure: %v %s", err, out)
			}
			l.artifacts(false)
			if out, err := l.run(awgRemoveScript); err != nil {
				t.Fatalf("rollback not idempotent: %v %s", err, out)
			}
		})
	}
}

func TestAWGRollbackFailuresPreserveState(t *testing.T) {
	for _, fail := range []string{"FAIL_STOP=1", "FAIL_DISABLE=1", "FAIL_UFW_DELETE=1"} {
		t.Run(fail, func(t *testing.T) {
			l := newLifecycleLab(t)
			l.install()
			if out, err := l.run(awgRemoveScript, fail); err == nil {
				t.Fatalf("false rollback success: %s", out)
			}
			l.present(filepath.Join(l.state, testAWGID, "config.json"), true)
			l.present(filepath.Join(l.binary, testAWGID, "server"), true)
			if out, err := l.run(awgRemoveScript); err != nil {
				t.Fatalf("rollback retry: %v %s", err, out)
			}
			l.artifacts(false)
		})
	}
}

func TestAWGRollbackRefusesUnknownOwnership(t *testing.T) {
	for _, field := range []string{"port", "owner", "operation"} {
		t.Run(field, func(t *testing.T) {
			l := newLifecycleLab(t)
			l.install()
			l.write(filepath.Join(l.state, testAWGID, field), "mismatch", 0600)
			if out, err := l.run(awgRemoveScript); err == nil || !strings.Contains(out, "ownership") {
				t.Fatalf("invalid rollback: %v %s", err, out)
			}
			l.artifacts(true)
			l.present(filepath.Join(l.locks, testAWGID+"-"+strings.Repeat("b", 32)+".cancelled"), false)
		})
	}
}

func TestAWGRefusesUnsafeLock(t *testing.T) {
	for _, hardlink := range []bool{false, true} {
		t.Run(fmt.Sprint(hardlink), func(t *testing.T) {
			l := newLifecycleLab(t)
			if err := os.Mkdir(l.locks, 0700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(l.root, "not-a-lock")
			l.write(sentinel, "preserve", 0600)
			lock := filepath.Join(l.locks, "install.lock")
			var err error
			if hardlink {
				err = os.Link(sentinel, lock)
			} else {
				err = os.Symlink(sentinel, lock)
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := l.run(awgInstallScript)
			if err == nil || !strings.Contains(out, "Unsafe AWG lock file") {
				t.Fatalf("accepted unsafe lock: %v %s", err, out)
			}
			data, err := os.ReadFile(sentinel)
			if err != nil || string(data) != "preserve" {
				t.Fatalf("lock truncated unrelated file: %q %v", data, err)
			}
		})
	}
}

func TestAWGExistingUFWRuleIsNotRemoved(t *testing.T) {
	l := newLifecycleLab(t)
	l.write(filepath.Join(l.root, "rule"), "pre-existing", 0600)
	l.install()
	l.present(filepath.Join(l.state, testAWGID, "ufw-added"), false)
	if out, err := l.run(awgRemoveScript); err != nil {
		t.Fatalf("remove: %v %s", err, out)
	}
	l.present(filepath.Join(l.root, "rule"), true)
}

func TestAWGReservedPortOfStoppedService(t *testing.T) {
	l := newLifecycleLab(t)
	l.install()
	// Simulate a stopped first service and a second operation with a fresh ID.
	if err := os.Remove(filepath.Join(l.root, "active")); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(awgInstallScript, "@ID@", "1234567890abcdef")
	if out, err := l.run(script); err == nil || !strings.Contains(out, "already in use") {
		t.Fatalf("borrowed registered port: %v %s", err, out)
	}
	l.present(filepath.Join(l.state, "1234567890abcdef"), false)
	l.present(filepath.Join(l.state, testAWGID, "config.json"), true)
}

func TestAWGScriptDiscardsPassword(t *testing.T) {
	for _, leading := range []string{"", "echo DO_NOT_EXECUTE\n"} {
		cmd := exec.Command("sh", "-c", awgScriptFilter("CLP_AWG_SCRIPT_"+testAWGID))
		cmd.Stdin = strings.NewReader(leading + "\nCLP_AWG_SCRIPT_" + testAWGID + "\nprintf success\n")
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "success" {
			t.Fatalf("filter: %v %q", err, out)
		}
	}
}
