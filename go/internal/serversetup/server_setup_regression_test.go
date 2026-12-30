package serversetup

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// Invalid inputs must fail before the script ever touches account state, including
// when someone directly runs the console command instead of going through Go.
func TestServerSetupRejectsInvalidInput(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	valid := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))
	cases := []struct {
		name string
		args []string
	}{
		{"newline", []string{"setup", "--pubkey", valid + "\nsecond", "--role", "relay"}},
		{"invalid-key", []string{"setup", "--pubkey", "ssh-ed25519 invalid", "--role", "relay"}},
		{"invalid-host", []string{"setup", "--pubkey", valid, "--role", "relay", "--exit-host", "host/invalid"}},
		{"invalid-port", []string{"setup", "--pubkey", valid, "--role", "relay", "--exit-port", "65536"}},
		{"invalid-wait", []string{"setup", "--pubkey", valid, "--role", "relay", "--wait-idle", "3601"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("sh", append([]string{"-s", "--"}, tc.args...)...)
			cmd.Stdin = strings.NewReader(setupScript)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "::fail args") {
				t.Fatalf("expected early argument failure: %v %s", err, out)
			}
		})
	}
}

// This invokes the real local OpenSSH binary with a disposable host key and only
// its config-inspection mode; no daemon is started and no system file is touched.
func TestServerSetupOpenSSHMatchPolicy(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Linux policy tested by the isolated runtime harness")
	}
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("sshd unavailable")
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen unavailable")
	}
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	hostkey := filepath.Join(dir, "host")
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", hostkey).CombinedOutput(); err != nil {
		t.Fatalf("host key: %v %s", err, out)
	}
	_, tail, ok := strings.Cut(setupScript, "BLOCK=\"$MARK_BEGIN\n")
	if !ok {
		t.Fatal("Match block not found")
	}
	block, _, ok := strings.Cut(tail, "\n$MARK_END")
	if !ok {
		t.Fatal("Match block end not found")
	}
	block = strings.ReplaceAll(block, "$TUNNEL_USER", account.Username)
	block = strings.ReplaceAll(block, "$AK", "/etc/ssh/proxai/authorized_keys")
	config := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(config, []byte("HostKey "+hostkey+"\n"+block+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(sshd, "-T", "-f", config, "-C", "user="+account.Username+",host=localhost,addr=127.0.0.1").CombinedOutput()
	if err != nil {
		t.Fatalf("sshd -T: %v %s", err, out)
	}
	effective := "\n" + strings.ToLower(string(out))
	for _, want := range []string{"maxsessions 0", "allowtcpforwarding local", "allowstreamlocalforwarding no", "permitlisten none", "passwordauthentication no", "kbdinteractiveauthentication no", "authenticationmethods publickey", "authorizedkeysfile /etc/ssh/proxai/authorized_keys", "authorizedkeyscommand none", "trustedusercakeys none", "permituserrc no"} {
		if !strings.Contains(effective, "\n"+want+"\n") {
			t.Errorf("missing effective option %q", want)
		}
	}
}

// Exercise the exact historical block comparison, including the main-file
// fallback, without reading or changing the machine's /etc/ssh.
func TestLegacyMainBlockRecognition(t *testing.T) {
	const known = "# >>> proxai >>>\nMatch User proxai\n    AllowTcpForwarding yes\n    PermitTTY no\n    X11Forwarding no\n    AllowAgentForwarding no\n    PermitTunnel no\n    ClientAliveInterval 30\n    ClientAliveCountMax 3\nMatch all\n# <<< proxai <<<\n"
	_, tail, ok := strings.Cut(setupScript, "legacy_block() {")
	if !ok {
		t.Fatal("legacy function missing")
	}
	functions, _, ok := strings.Cut(tail, "marker_uid() {")
	if !ok {
		t.Fatal("legacy function boundary missing")
	}
	config := filepath.Join(t.TempDir(), "sshd_config")
	functions = strings.ReplaceAll("legacy_block() {"+functions, "/etc/ssh/sshd_config", shellQuote(config))
	script := "TUNNEL_USER=proxai\nMARK_BEGIN='# >>> proxai >>>'\nMARK_END='# <<< proxai <<<'\n" + functions + "\nblock=$(legacy_main_block) && [ \"$block\" = \"$(legacy_block)\" ]\n"
	for _, tc := range []struct {
		name, content string
		want          bool
	}{
		{"exact", "Port 22\n" + known, true},
		{"unknown-option", strings.Replace(known, "PermitTTY no", "PermitTTY yes", 1), false},
		{"duplicate", known + known, false},
		{"unterminated", strings.TrimSuffix(known, "# <<< proxai <<<\n"), false},
		{"foreign-user", strings.Replace(known, "Match User proxai", "Match User unrelated", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(config, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("sh", "-c", script).CombinedOutput()
			if (err == nil) != tc.want {
				t.Fatalf("recognition = %v, want %v: %s", err == nil, tc.want, out)
			}
		})
	}
}

// Run the actual unprivileged snapshot reader against disposable paths. Guard
// failures must abort (set -e alone doesn't abort the first term of an AND).
func TestLegacySnapshotGuards(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("reader intentionally refuses root; Linux integration drops UID")
	}
	_, tail, ok := strings.Cut(setupScript, "reader='set -eu\n")
	if !ok {
		t.Fatal("legacy reader missing")
	}
	reader, _, ok := strings.Cut(tail, "'\n  if have runuser")
	if !ok {
		t.Fatal("legacy reader boundary missing")
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, home, sshdir, keys string)
		want   bool
	}{
		{"valid", nil, true},
		{"authorized-keys2", func(t *testing.T, _, sshdir, _ string) {
			if err := os.WriteFile(filepath.Join(sshdir, "authorized_keys2"), []byte("other\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"authorized-keys2-dangling", func(t *testing.T, _, sshdir, _ string) {
			if err := os.Symlink(filepath.Join(sshdir, "missing"), filepath.Join(sshdir, "authorized_keys2")); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"key-symlink", func(t *testing.T, _, sshdir, keys string) {
			other := filepath.Join(sshdir, "other")
			if err := os.Rename(keys, other); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, keys); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"key-hardlink", func(t *testing.T, _, sshdir, keys string) {
			if err := os.Link(keys, filepath.Join(sshdir, "other")); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"key-mode", func(t *testing.T, _, _, keys string) {
			if err := os.Chmod(keys, 0644); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"sshdir-mode", func(t *testing.T, _, sshdir, _ string) {
			if err := os.Chmod(sshdir, 0755); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"empty-key-file", func(t *testing.T, _, _, keys string) {
			if err := os.Truncate(keys, 0); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			sshdir := filepath.Join(home, ".ssh")
			keys := filepath.Join(sshdir, "authorized_keys")
			if err := os.MkdirAll(sshdir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keys, []byte("test key bytes\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.change != nil {
				tc.change(t, home, sshdir, keys)
			}
			path := os.Getenv("PATH")
			if runtime.GOOS == "darwin" {
				mock := filepath.Join(root, "stat")
				shim := `#!/bin/sh
[ "$1" = -c ] || exit 1
case "$2" in
%u) fmt=%u;; %a) fmt=%Lp;; %u:%a) fmt=%u:%Lp;; %u:%a:%h) fmt=%u:%Lp:%l;; %d:%i:%s:%Y:%Z) fmt=%d:%i:%z:%m:%c;; %s) fmt=%z;; *) exit 1;;
esac
exec /usr/bin/stat -f "$fmt" "$3"
`
				if err := os.WriteFile(mock, []byte(shim), 0700); err != nil {
					t.Fatal(err)
				}
				path = root + ":" + path
			}
			cmd := exec.Command("sh", "-c", "set -eu\n"+strings.ReplaceAll(reader, "home=/home/proxai", "home="+shellQuote(home)))
			cmd.Env = append(os.Environ(), "PATH="+path)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.want {
				t.Fatalf("reader success=%v want %v (%v): %q", err == nil, tc.want, err, out)
			}
			if tc.want && string(out) != "test key bytes\n" {
				t.Fatalf("unexpected snapshot %q", out)
			}
		})
	}
}
