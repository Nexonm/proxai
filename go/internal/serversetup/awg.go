package serversetup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"proxai/internal/awg"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/ssh"
)

// AWGOptions is deliberately separate from the SSH setup: password and
// private keys are never sent to the daemon as command-line arguments.
type AWGOptions struct {
	BinaryDir    string
	Port         int
	ExpectedIP   string
	ObservedIP   *string
	AppPublicKey string
	ServiceID    *string
	AssignedPort *int
	CleanupProof *AWGCleanupProof
}

// An opaque proof from this specific provisioning operation. A service ID and
// port alone are insufficient to authorize rollback after an uncertain SSH response.
type AWGCleanupProof struct{ owner, operation string }

type awgServerConfig struct {
	PrivateKey    string `json:"privateKey"`
	PeerPublicKey string `json:"peerPublicKey"`
	HeaderKey     string `json:"headerKey"`
	Port          int    `json:"port"`
	DNS           string `json:"dns"`
}

func awgKey() ([]byte, []byte, error) {
	p := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, p); err != nil {
		return nil, nil, err
	}
	q, err := curve25519.X25519(p, curve25519.Basepoint)
	return p, q, err
}

// A stalled channel open or command must not keep the GUI waiting indefinitely.
// A late channel is closed by the opener; the shared SSH connection stays alive
// for bounded cleanup if the network is still available.
func awgRemote(ctx context.Context, c *ssh.Client, command string, input io.Reader) (string, error) {
	type sessionResult struct {
		session *ssh.Session
		err     error
	}
	opened := make(chan sessionResult)
	go func() {
		session, err := c.NewSession()
		select {
		case opened <- sessionResult{session, err}:
		case <-ctx.Done():
			if session != nil {
				session.Close()
			}
		}
	}()
	var session *ssh.Session
	select {
	case result := <-opened:
		if result.err != nil {
			return "", result.err
		}
		session = result.session
	case <-ctx.Done():
		return "", ctx.Err()
	}
	type commandResult struct {
		output string
		err    error
	}
	done := make(chan commandResult, 1)
	go func() {
		defer session.Close()
		session.Stdin = input
		var out, stderr boundedBuffer
		session.Stdout, session.Stderr = &out, &stderr
		err := session.Run(command)
		output := out.String()
		if err != nil {
			output += "\n" + stderr.String()
		}
		done <- commandResult{strings.TrimSpace(output), err}
	}()
	select {
	case result := <-done:
		return result.output, result.err
	case <-ctx.Done():
		go session.Close()
		return "", ctx.Err()
	}
}

func remoteOutputContext(ctx context.Context, c *ssh.Client, command string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return awgRemote(ctx, c, command, nil)
}

func remoteOutput(c *ssh.Client, command string) (string, error) {
	return remoteOutputContext(context.Background(), c, command)
}

// The binary can exceed execve's per-argument limit. Stream the script and a
// random delimiter, filtering any preceding sudo password even if sudo did not
// need to read it. Both local waiting and the remote process have deadlines.
func runAWGScript(ctx context.Context, c *ssh.Client, target Target, script, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	prefix, password, err := rootPrefixContext(ctx, c, target)
	if err != nil {
		return "", err
	}
	marker := "CLP_AWG_SCRIPT_" + id
	input := io.Reader(strings.NewReader("\n" + marker + "\n" + script))
	if password {
		if strings.ContainsAny(target.Password, "\r\n") {
			return "", errors.New("sudo password cannot contain a newline")
		}
		input = io.MultiReader(strings.NewReader(target.Password+"\n"), input)
	}
	command := prefix + "timeout -k 5s 85s sh -c '" + awgScriptFilter(marker) + "'"
	output, err := awgRemote(ctx, c, command, input)
	if target.Password != "" {
		output = strings.ReplaceAll(output, target.Password, "[redacted]")
	}
	return output, err
}

// The delimiter is hex-only. sed discards the delimiter and all preceding
// lines, so authentication input is never executable shell text. The initial
// blank line ensures the two-address range is not matched on its first line.
func awgScriptFilter(marker string) string { return "sed \"1,/^" + marker + "$/d\" | sh -s" }

func awgBinaryDir() (string, error) {
	if d := os.Getenv("CLP_AWG_SERVER_DIR"); d != "" {
		return d, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Clean(filepath.Join(filepath.Dir(exe), "..", "Resources")), nil
}
func nameserver(text string) string {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "nameserver" {
			if ip, err := netip.ParseAddr(f[1]); err == nil && ip.Is4() {
				return net.JoinHostPort(ip.String(), "53")
			}
		}
	}
	return "1.1.1.1:53"
}

// A failed tunnel check can be retried only after the new service was removed.
// This also distinguishes a port failure from install, identity and IP errors.
type retryableAWGPortError struct{ error }

func (e *retryableAWGPortError) Unwrap() error { return e.error }

// A timeout is a port-retry candidate only if the new device can also
// unequivocally report that its peer never completed a handshake.
type noAWGHandshakeError struct{ error }

func (e *noAWGHandshakeError) Unwrap() error { return e.error }

func isAWGTimeout(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout())
}

// Auto keeps the original high-port choice and tries two disjoint lower ranges
// if the first tunnel is unreachable. The explicit port is never substituted.
func ProvisionAWG(ctx context.Context, c *ssh.Client, t Target, host string, opts AWGOptions, onEvent func(Event)) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return tryAWGPorts(ctx, opts.Port, func(attempt int) (int, error) {
		ranges := [][2]int{{51820, 51919}, {1024, 4999}, {5000, 9999}}
		lo, hi := ranges[attempt][0], ranges[attempt][1]
		start := lo
		if attempt > 0 {
			start += mathrand.IntN(hi - lo + 1)
		}
		return chooseFreeAWGPort(ctx, c, lo, hi, start)
	}, func(port int) ([]byte, error) {
		current := opts
		current.Port = port
		return provisionAWG(ctx, c, t, host, current, onEvent)
	}, onEvent)
}

func chooseFreeAWGPort(ctx context.Context, c *ssh.Client, lo, hi, start int) (int, error) {
	// Inspect the server's existing sockets, not ports on external hosts.
	command := fmt.Sprintf(`set -- /proc/net/udp; if [ -r /proc/net/udp6 ]; then set -- "$@" /proc/net/udp6; fi; awk -v lo=%d -v hi=%d -v start=%d 'FNR > 1 {used[toupper(substr($2,length($2)-3))]=1} END {for(i=0;i<=hi-lo;i++){p=lo+(start-lo+i)%%(hi-lo+1); if(!used[sprintf("%%04X",p)]){print p; exit}}}' "$@"`, lo, hi, start)
	chosen, err := remoteOutputContext(ctx, c, command)
	if err != nil {
		return 0, fmt.Errorf("could not find a free AWG UDP port: %w", err)
	}
	if chosen == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(chosen)
	if err != nil || port < lo || port > hi {
		return 0, errors.New("could not select an AWG UDP port")
	}
	return port, nil
}

func tryAWGPorts(ctx context.Context, requested int, choose func(int) (int, error), provision func(int) ([]byte, error), onEvent func(Event)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if requested != 0 {
		if requested < 1024 || requested > 65535 {
			return nil, errors.New("invalid AWG UDP port")
		}
		return provision(requested)
	}
	var failures []error
	for i := 0; i < 3; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		port, err := choose(i)
		if err != nil {
			return nil, err
		}
		if port == 0 {
			continue
		}
		if onEvent != nil {
			onEvent(Event{Kind: "step", ID: "awg", Text: fmt.Sprintf("AWG attempt %d/3: UDP %d", i+1, port)})
		}
		profile, err := provision(port)
		if err == nil {
			return profile, nil
		}
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), err)
		}
		var retryable *retryableAWGPortError
		if !errors.As(err, &retryable) {
			return nil, err
		}
		failures = append(failures, err)
		if i < 2 && onEvent != nil {
			onEvent(Event{Kind: "warn", ID: "awg", Text: fmt.Sprintf("UDP %d unavailable; trying another port", port)})
		}
	}
	if len(failures) == 0 {
		return nil, errors.New("no free AWG UDP port in automatic ranges")
	}
	return nil, fmt.Errorf("AWG automatic ports failed: %w", errors.Join(failures...))
}

// provisionAWG deploys one single-peer userspace server. Each attempt creates
// a new unit, so existing tunnels are never overwritten.
func provisionAWG(ctx context.Context, c *ssh.Client, t Target, host string, opts AWGOptions, onEvent func(Event)) ([]byte, error) {
	emit := func(kind, text string) {
		if onEvent != nil {
			onEvent(Event{Kind: kind, ID: "awg", Text: text})
		}
	}
	emit("step", fmt.Sprintf("Installing AmneziaWG over UDP %d", opts.Port))
	fields := strings.Fields(opts.AppPublicKey)
	if len(fields) < 2 || fields[0] != "ssh-ed25519" {
		return nil, errors.New("app public key is required for AWG ownership")
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(opts.AppPublicKey)); err != nil {
		return nil, errors.New("invalid app public key")
	}
	owner := sha256.Sum256([]byte(fields[1]))
	if host == "" || strings.ContainsAny(host, "\r\n\x00 ") {
		return nil, errors.New("invalid AWG endpoint")
	}
	arch, err := remoteOutputContext(ctx, c, "uname -s; uname -m")
	if err != nil {
		return nil, fmt.Errorf("AWG platform: %w", err)
	}
	var binaryArch string
	switch strings.TrimSpace(arch) {
	case "Linux\nx86_64":
		binaryArch = "amd64"
	case "Linux\naarch64", "Linux\narm64":
		binaryArch = "arm64"
	default:
		return nil, fmt.Errorf("AWG requires Linux amd64 or arm64, got %q", arch)
	}
	dir := opts.BinaryDir
	if dir == "" {
		dir, err = awgBinaryDir()
		if err != nil {
			return nil, err
		}
	}
	compressed, err := os.ReadFile(filepath.Join(dir, "clp-awg-server-linux-"+binaryArch+".gz"))
	if err != nil {
		return nil, fmt.Errorf("AWG server component is missing from this installation: %w", err)
	}
	if len(compressed) > 20<<20 {
		return nil, errors.New("AWG server component is too large")
	}
	dnsText, _ := remoteOutputContext(ctx, c, "cat /etc/resolv.conf 2>/dev/null || true")
	dns := nameserver(dnsText)
	clientPriv, clientPub, err := awgKey()
	if err != nil {
		return nil, err
	}
	serverPriv, serverPub, err := awgKey()
	if err != nil {
		return nil, err
	}
	header := make([]byte, 32)
	if _, err = io.ReadFull(rand.Reader, header); err != nil {
		return nil, err
	}
	port := opts.Port
	token := make([]byte, 8)
	if _, err = io.ReadFull(rand.Reader, token); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(token)
	operation := make([]byte, 16)
	if _, err = io.ReadFull(rand.Reader, operation); err != nil {
		return nil, err
	}
	proof := AWGCleanupProof{owner: hex.EncodeToString(owner[:]), operation: hex.EncodeToString(operation)}
	serverCfg, _ := json.Marshal(awgServerConfig{PrivateKey: hex.EncodeToString(serverPriv), PeerPublicKey: hex.EncodeToString(clientPub), HeaderKey: hex.EncodeToString(header), Port: port, DNS: dns})
	cfg64 := base64.StdEncoding.EncodeToString(serverCfg)
	binary64 := base64.StdEncoding.EncodeToString(compressed)
	hash := sha256.Sum256(compressed)
	script := strings.NewReplacer("@ID@", id, "@PORT@", strconv.Itoa(port), "@HASH@", hex.EncodeToString(hash[:]), "@CONFIG@", cfg64, "@OWNER@", proof.owner, "@OPERATION@", proof.operation, "@BINARY@", binary64).Replace(awgInstallScript)
	message, err := runAWGScript(ctx, c, t, script, id)
	if err != nil {
		// An interrupted SSH stream does not prove that the remote command
		// failed before writing files. Rollback uses an independent deadline
		// and the same remote lock; it must finish before another port is tried.
		if strings.Contains(message, "AWG installation identifier already exists") {
			return nil, errors.New("AWG installation identifier already exists; no files removed")
		}
		cleanupErr := removeProvisionedAWG(c, t, id, port, proof)
		if ctx.Err() != nil {
			err = fail(CodeCancelled, "AWG installation cancelled")
		} else {
			err = fmt.Errorf("AWG setup failed: %s (%w)", message, err)
		}
		if cleanupErr != nil {
			return nil, errors.Join(err, fmt.Errorf("AWG rollback unconfirmed for service %s: %w", id, cleanupErr))
		}
		if ctx.Err() == nil && strings.Contains(message, fmt.Sprintf("UDP port %d is already in use; retry to choose another", port)) {
			return nil, &retryableAWGPortError{err}
		}
		return nil, err
	}
	clientCfg := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.77.0.2/32\nDNS = 10.77.0.1\nJc = 3\nJmin = 40\nJmax = 70\nS1 = 20\nS2 = 30\nS3 = 20\nS4 = 20\nHeaderProtectionKey = %s\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = 0.0.0.0/0\nPersistentKeepalive = 25\n", base64.StdEncoding.EncodeToString(clientPriv), base64.StdEncoding.EncodeToString(header), base64.StdEncoding.EncodeToString(serverPub), net.JoinHostPort(host, strconv.Itoa(port)))
	observed, verifyErr := VerifyAWG(ctx, []byte(clientCfg), opts.ExpectedIP)
	if verifyErr != nil {
		cleanupErr := removeProvisionedAWG(c, t, id, port, proof)
		var noHandshake *noAWGHandshakeError
		portFailed := errors.As(verifyErr, &noHandshake)
		msg := fmt.Sprintf("AWG verification failed on UDP port %d: %v", port, verifyErr)
		if portFailed {
			msg += "; no handshake confirmed; check hosting firewall or UDP reachability"
		}
		if cleanupErr != nil {
			msg += "; rollback unconfirmed for service " + id + ": " + cleanupErr.Error()
		}
		emit("fail", msg)
		err := fail(CodeStep, "%s", msg)
		if cleanupErr == nil && ctx.Err() == nil && portFailed {
			return nil, &retryableAWGPortError{err}
		}
		return nil, err
	}
	if opts.ObservedIP != nil {
		*opts.ObservedIP = observed
	}
	if opts.ServiceID != nil {
		*opts.ServiceID = id
	}
	if opts.AssignedPort != nil {
		*opts.AssignedPort = port
	}
	if opts.CleanupProof != nil {
		*opts.CleanupProof = proof
	}
	emit("ok", fmt.Sprintf("AWG connected; UDP port %d", port))
	return []byte(clientCfg), nil
}

// The common root-only lock serializes new Proxai installs and rollbacks.
// A cancellation tombstone prevents a delayed SSH command from creating a
// service after its rollback has already completed. Both disappear at reboot.
const awgLifecycleHeader = `#!/bin/sh
set -eu
export LC_ALL=C
umask 077
ID='@ID@'
PORT='@PORT@'
OWNER='@OWNER@'
OPERATION='@OPERATION@'
UNIT="proxai-awg-$ID"
BIN_ROOT="/usr/local/lib/claude-proxy-awg"
STATE_ROOT="/var/lib/claude-proxy-awg"
BIN_DIR="$BIN_ROOT/$ID"
STATE_DIR="$STATE_ROOT/$ID"
PENDING_DIR="$STATE_ROOT/.pending-$ID-$OPERATION"
UNIT_FILE="/etc/systemd/system/$UNIT.service"
LOCK_ROOT="/run/proxai-awg-locks"
LOCK_FILE="$LOCK_ROOT/install.lock"
CANCELLED="$LOCK_ROOT/$ID-$OPERATION.cancelled"

safe_dir() {
  [ ! -L "$1" ] || return 1
  if [ ! -e "$1" ]; then mkdir -m "$2" "$1" || return 1; fi
  [ -d "$1" ] && [ "$(stat -c '%u' "$1")" = 0 ] || return 1
  case $(stat -c '%a' "$1") in 700|755) ;; *) return 1 ;; esac
}
lock_lifecycle() {
  command -v flock >/dev/null || { echo 'AWG requires flock'; return 1; }
  safe_dir "$LOCK_ROOT" 700 && [ "$(stat -c '%a' "$LOCK_ROOT")" = 700 ] || { echo 'Unsafe AWG lock directory'; return 1; }
  # Never follow symlinks or truncate a different file while obtaining a root lock.
  if ! exists "$LOCK_FILE"; then : >> "$LOCK_FILE" || return 1; fi
  [ -f "$LOCK_FILE" ] && [ ! -L "$LOCK_FILE" ] && [ "$(stat -c '%u:%a:%h' "$LOCK_FILE")" = '0:600:1' ] || { echo 'Unsafe AWG lock file'; return 1; }
  exec 9>>"$LOCK_FILE"
  flock -w 20 9 || { echo 'AWG lifecycle is busy'; return 1; }
}
exists() { [ -e "$1" ] || [ -L "$1" ]; }
owned_file() { [ -f "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%a:%h' "$1")" = '0:600:1' ]; }

cleanup() {
  # Called while the lifecycle lock is held, only for this newly generated ID.
  if exists "$STATE_ROOT"; then safe_dir "$STATE_ROOT" 700 || return 1; fi
  if exists "$BIN_ROOT"; then safe_dir "$BIN_ROOT" 755 || return 1; fi
  if exists "$STATE_DIR" || exists "$BIN_DIR" || exists "$UNIT_FILE"; then
    [ ! -L "$STATE_DIR" ] && [ "$(stat -c '%u:%a' "$STATE_DIR" 2>/dev/null)" = '0:700' ] &&
      owned_file "$STATE_DIR/lifecycle-v2" && owned_file "$STATE_DIR/owner" && owned_file "$STATE_DIR/operation" && owned_file "$STATE_DIR/port" &&
      [ "$(cat "$STATE_DIR/port")" = "$PORT" ] && [ "$(cat "$STATE_DIR/owner")" = "$OWNER" ] && [ "$(cat "$STATE_DIR/operation")" = "$OPERATION" ] || { echo 'AWG rollback refused: ownership could not be established'; return 1; }
  fi
  # Only this operation is cancelled; a colliding ID belonging to a different
  # operation is never modified, not even by creating a cancellation marker.
  touch "$CANCELLED" || return 1
  if exists "$PENDING_DIR"; then
    [ ! -L "$PENDING_DIR" ] && [ -d "$PENDING_DIR" ] && [ "$(stat -c '%u:%a' "$PENDING_DIR")" = '0:700' ] || { echo 'Unsafe AWG staging directory'; return 1; }
    rm -rf "$PENDING_DIR" || return 1
  fi
  if ! exists "$STATE_DIR" && ! exists "$BIN_DIR" && ! exists "$UNIT_FILE"; then return 0; fi
  if exists "$BIN_DIR"; then [ -d "$BIN_DIR" ] && safe_dir "$BIN_DIR" 755 || return 1; fi
  if exists "$UNIT_FILE"; then
    [ -f "$UNIT_FILE" ] && [ ! -L "$UNIT_FILE" ] || { echo 'AWG rollback refused: unsafe unit file'; return 1; }
    case $(stat -c '%u:%a:%h' "$UNIT_FILE") in 0:600:1|0:644:1) ;; *) echo 'AWG rollback refused: unsafe unit owner'; return 1 ;; esac
    systemctl stop "$UNIT" || return 1
    systemctl disable "$UNIT" || return 1
    enabled=$(systemctl is-enabled "$UNIT" 2>/dev/null || true)
    [ "$enabled" = disabled ] || { echo "AWG is not disabled: $enabled"; return 1; }
  fi
  active=$(systemctl show -p ActiveState --value "$UNIT") || return 1
  case "$active" in inactive|failed) ;; *) echo "AWG is not stopped: $active"; return 1 ;; esac
  # Preserve metadata and all remaining files when any cleanup step fails.
  if exists "$STATE_DIR/ufw-added"; then
    owned_file "$STATE_DIR/ufw-added" || return 1
    command -v ufw >/dev/null || return 1
    rules=$(ufw show added) || return 1
    if printf '%s\n' "$rules" | grep -Fxq "ufw allow $PORT/udp"; then
      ufw --force delete allow "$PORT/udp" >/dev/null || return 1
      rules=$(ufw show added) || return 1
      if printf '%s\n' "$rules" | grep -Fxq "ufw allow $PORT/udp"; then echo 'UFW rule remains'; return 1; fi
    fi
    rm -f "$STATE_DIR/ufw-added" || return 1
  fi
  rm -f "$UNIT_FILE" || return 1
  systemctl daemon-reload || return 1
  rm -rf "$BIN_DIR" || return 1
  rm -rf "$STATE_DIR" || return 1
}
`

const awgInstallScript = awgLifecycleHeader + `
command -v systemctl >/dev/null || { echo 'systemd is required'; exit 1; }
version=$(systemctl --version | awk 'NR==1 {print $2}')
case "$version" in ''|*[!0-9]*) echo 'Could not determine systemd version'; exit 1 ;; esac
[ "$version" -ge 247 ] || { echo 'AWG requires systemd 247 or newer for isolated credentials'; exit 1; }
command -v base64 >/dev/null && command -v gzip >/dev/null && command -v sha256sum >/dev/null || { echo 'base64, gzip and sha256sum are required'; exit 1; }
lock_lifecycle
[ ! -e "$CANCELLED" ] || { echo 'AWG installation has been cancelled'; exit 1; }
# Never chmod, chown, replace or remove state belonging to existing services.
safe_dir "$BIN_ROOT" 755 && [ "$(stat -c '%a' "$BIN_ROOT")" = 755 ] && safe_dir "$STATE_ROOT" 700 || { echo 'Unsafe AWG state root'; exit 1; }
if exists "$BIN_DIR" || exists "$STATE_DIR" || exists "$UNIT_FILE" || exists "$PENDING_DIR"; then echo 'AWG installation identifier already exists'; exit 1; fi
PORT_HEX=$(printf '%04X' "$PORT")
set -- /proc/net/udp
if [ -r /proc/net/udp6 ]; then set -- "$@" /proc/net/udp6; fi
occupied=$(awk -v port="$PORT_HEX" 'FNR > 1 && toupper(substr($2,length($2)-3)) == port { found=1 } END { if(found) print 1 }' "$@") || { echo 'Could not inspect UDP ports'; exit 1; }
if [ "$occupied" = 1 ]; then echo "UDP port $PORT is already in use; retry to choose another"; exit 1; fi
# Even a stopped or restarting v2 service owns its port and firewall metadata.
# A second service must not borrow a port that a later rollback would close.
for known in "$STATE_ROOT"/*; do
  [ -d "$known" ] && [ ! -L "$known" ] && [ "$(stat -c '%u:%a' "$known")" = '0:700' ] && owned_file "$known/lifecycle-v2" && owned_file "$known/port" || continue
  if [ "$(cat "$known/port")" = "$PORT" ]; then echo "UDP port $PORT is already in use; retry to choose another"; exit 1; fi
done
on_exit() {
  rc=$?
  trap - EXIT HUP INT TERM
  if [ "$rc" -ne 0 ]; then
    cleanup || { echo 'AWG rollback could not complete'; exit 1; }
  fi
  exit "$rc"
}
trap on_exit EXIT
trap 'exit 1' HUP INT TERM
umask 077
mkdir "$PENDING_DIR"
printf '%s' "$PORT" > "$PENDING_DIR/port"
printf '%s' "$OWNER" > "$PENDING_DIR/owner"
printf '%s' "$OPERATION" > "$PENDING_DIR/operation"
touch "$PENDING_DIR/lifecycle-v2"
mv -T "$PENDING_DIR" "$STATE_DIR"
mkdir "$BIN_DIR"
base64 -d > "$BIN_DIR/server.gz" <<'CLP_BINARY_END'
@BINARY@
CLP_BINARY_END
printf '%s  %s\n' '@HASH@' "$BIN_DIR/server.gz" | sha256sum -c >/dev/null || { echo 'AWG component checksum mismatch'; exit 1; }
gzip -dc "$BIN_DIR/server.gz" > "$BIN_DIR/server"
rm "$BIN_DIR/server.gz"
# Only the new root-owned binary directory is traversable by the runtime user.
# The private state tree is never made accessible to any runtime UID.
chmod 755 "$BIN_DIR" "$BIN_DIR/server"
printf '%s' '@CONFIG@' | base64 -d > "$STATE_DIR/config.json"
cat > "$UNIT_FILE" <<CLP_UNIT_END
[Unit]
Description=Proxai AmneziaWG $ID
After=network-online.target
Wants=network-online.target
[Service]
Type=notify
NotifyAccess=main
DynamicUser=yes
User=$UNIT
LoadCredential=config.json:$STATE_DIR/config.json
ExecStart=$BIN_DIR/server %d/config.json
TimeoutStartSec=20s
TimeoutStopSec=15s
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
[Install]
WantedBy=multi-user.target
CLP_UNIT_END
chmod 644 "$UNIT_FILE"
systemctl daemon-reload
systemctl enable --now "$UNIT" >/dev/null
systemctl is-active --quiet "$UNIT" || { echo 'AWG service did not start'; exit 1; }
if command -v ufw >/dev/null 2>&1; then
  status=$(ufw status) || { echo 'could not inspect UFW'; exit 1; }
  if printf '%s\n' "$status" | grep -q '^Status: active'; then
    rules=$(ufw show added) || { echo 'could not inspect UFW rules'; exit 1; }
    if ! printf '%s\n' "$rules" | grep -Fxq "ufw allow $PORT/udp"; then
      # Record the intent before changing UFW so a signal cannot lose it.
      touch "$STATE_DIR/ufw-added"
      ufw allow "$PORT/udp" >/dev/null || { echo 'could not open AWG UDP port in UFW'; exit 1; }
    fi
  fi
fi
trap - EXIT HUP INT TERM
`

const awgRemoveScript = awgLifecycleHeader + `
lock_lifecycle
cleanup
`

// VerifyAWG proves an actual HTTPS request and checks the expected exit IP.
func VerifyAWG(ctx context.Context, config []byte, expected string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	t, err := openAWGForVerify(probeCtx, config)
	if err != nil {
		return "", err
	}
	defer t.Close()
	classify := func(err error) error {
		if ctx.Err() != nil || !isAWGTimeout(err) {
			return err
		}
		statusCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		handshake, queryErr := t.HasHandshake(statusCtx)
		return classifyAWGTimeout(err, handshake, queryErr)
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "https://api.ipify.org", nil)
	if err != nil {
		return "", err
	}
	rt := &http.Transport{DialContext: t.DialContext, Proxy: nil, DisableKeepAlives: true}
	defer rt.CloseIdleConnections()
	resp, err := (&http.Client{Transport: rt}).Do(req)
	if err != nil {
		return "", classify(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return "", classify(err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("exit IP check returned HTTP %d", resp.StatusCode)
	}
	ip := strings.TrimSpace(string(data))
	observed, err := netip.ParseAddr(ip)
	if err != nil {
		return "", errors.New("exit IP check returned an invalid address")
	}
	if expected != "" {
		wanted, err := netip.ParseAddr(expected)
		if err != nil || wanted.Unmap() != observed.Unmap() {
			return "", fmt.Errorf("AWG exit IP differs from the SSH exit (%s versus %s)", ip, expected)
		}
	}
	return ip, nil
}

func classifyAWGTimeout(err error, handshake bool, queryErr error) error {
	if !isAWGTimeout(err) {
		return err
	}
	if queryErr != nil {
		return fmt.Errorf("AWG verification timed out; handshake status unknown: %w", err)
	}
	if handshake {
		return fmt.Errorf("AWG handshake completed, but exit IP verification timed out: %w", err)
	}
	return &noAWGHandshakeError{err}
}

func openAWGForVerify(ctx context.Context, config []byte) (*awg.Tunnel, error) {
	type result struct {
		tunnel *awg.Tunnel
		err    error
	}
	done := make(chan result)
	go func() {
		tunnel, err := awg.Open(config)
		select {
		case done <- result{tunnel, err}:
		case <-ctx.Done():
			if tunnel != nil {
				tunnel.Close()
			}
		}
	}()
	select {
	case r := <-done:
		return r.tunnel, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func removeProvisionedAWG(c *ssh.Client, t Target, id string, port int, proof AWGCleanupProof) error {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	script := strings.NewReplacer("@ID@", id, "@PORT@", strconv.Itoa(port), "@OWNER@", proof.owner, "@OPERATION@", proof.operation).Replace(awgRemoveScript)
	out, err := runAWGScript(ctx, c, t, script, id)
	if err != nil {
		return fmt.Errorf("rollback %s: %s (%w)", id, out, err)
	}
	return nil
}

// RemoveProvisionedAWG removes only a service created by this setup session.
func RemoveProvisionedAWG(c *ssh.Client, t Target, id string, port int, proof AWGCleanupProof) error {
	if len(id) != 16 {
		return errors.New("invalid AWG service identifier")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return errors.New("invalid AWG service identifier")
	}
	if port < 1024 || port > 65535 {
		return errors.New("invalid AWG port")
	}
	if len(proof.owner) != 64 || len(proof.operation) != 32 {
		return errors.New("missing AWG cleanup ownership proof")
	}
	if _, err := hex.DecodeString(proof.owner); err != nil {
		return errors.New("invalid AWG cleanup ownership proof")
	}
	if _, err := hex.DecodeString(proof.operation); err != nil {
		return errors.New("invalid AWG cleanup ownership proof")
	}
	return removeProvisionedAWG(c, t, id, port, proof)
}
