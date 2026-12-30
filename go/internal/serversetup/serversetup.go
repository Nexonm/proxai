// Package serversetup sets a server up for the app over SSH with the login
// and password a person typed: it shows the host key for trust on first use,
// logs in, and runs server-setup.sh as root. The GUI and `clp server add` use
// it; the password lives only in their process and never reaches the daemon,
// which gets the result and checks the server with the app key itself.
package serversetup

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

//go:embed server-setup.sh
var setupScript string

const timeout = 15 * time.Second

// Error codes, for the GUI to pick its wording and the action that helps.
const (
	CodeUnreachable  = "unreachable"   // TCP connect failed or timed out
	CodeNotSSH       = "not-ssh"       // something answered, but not an SSH server
	CodeAuth         = "auth"          // wrong login or password, or password login is off
	CodeNoRoot       = "no-root"       // the login has no sudo
	CodeSudoPassword = "sudo-password" // sudo did not take the password
	CodeStep         = "step"          // server-setup.sh failed a step, see Step
	CodeBroken       = "broken"        // the script ended without ::done
	CodeCancelled    = "cancelled"
)

type Error struct {
	Code string `json:"code"`
	Step string `json:"step,omitempty"` // CodeStep: the ::fail step id
	Text string `json:"text"`
}

func (e *Error) Error() string { return e.Text }

func fail(code, format string, args ...any) *Error {
	return &Error{Code: code, Text: fmt.Sprintf(format, args...)}
}

// Addr joins host and port, 22 when port is 0.
func Addr(host string, port int) string {
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

var errHostKeyPending = errors.New("host key pending confirmation")

// ProbeHostKey does an SSH handshake only to see the host key, without
// logging in. The caller shows ssh.FingerprintSHA256 and, once the person
// trusts it, passes the key to Connect, so the password only ever goes to a
// server with that key.
func ProbeHostKey(addr string) (ssh.PublicKey, error) {
	return ProbeHostKeyContext(context.Background(), addr)
}
func ProbeHostKeyContext(ctx context.Context, addr string) (ssh.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fail(CodeUnreachable, "can't reach %s: %v", addr, err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var got ssh.PublicKey
	_, _, _, err = ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User: "probe",
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got = key
			return errHostKeyPending
		},
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256},
	})
	if ctx.Err() != nil {
		return nil, fail(CodeCancelled, "SSH host-key probe cancelled or timed out")
	}
	if got == nil {
		return nil, fail(CodeNotSSH, "%s does not answer as an SSH server: %v", addr, err)
	}
	return got, nil
}

// Target is what the person typed.
type Target struct {
	Addr     string // host:port
	Login    string
	Password string
}

// Connect logs in with the password, accepting only hostKey. Many servers
// take a password only through keyboard-interactive, so both are offered.
func Connect(t Target, hostKey ssh.PublicKey) (*ssh.Client, error) {
	return ConnectContext(context.Background(), t, hostKey)
}
func ConnectContext(ctx context.Context, t Target, hostKey ssh.PublicKey) (*ssh.Client, error) {
	if hostKey == nil {
		return nil, fail(CodeNotSSH, "Missing trusted host key")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	answer := func(_, _ string, questions []string, _ []bool) ([]string, error) {
		out := make([]string, len(questions))
		for i := range out {
			out[i] = t.Password
		}
		return out, nil
	}
	algos := []string{hostKey.Type()}
	if hostKey.Type() == ssh.KeyAlgoRSA {
		algos = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", t.Addr)
	if err != nil {
		return nil, fail(CodeUnreachable, "can't reach %s: %v", t.Addr, err)
	}
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	cc, ch, rq, err := ssh.NewClientConn(conn, t.Addr, &ssh.ClientConfig{
		User:              t.Login,
		Auth:              []ssh.AuthMethod{ssh.Password(t.Password), ssh.KeyboardInteractive(answer)},
		HostKeyCallback:   ssh.FixedHostKey(hostKey),
		HostKeyAlgorithms: algos,
		Timeout:           timeout,
	})
	defer func() {
		if err != nil {
			stop()
			conn.Close()
		}
	}()
	switch {
	case err == nil && stop() && ctx.Err() == nil:
		conn.SetDeadline(time.Time{})
		return ssh.NewClient(cc, ch, rq), nil
	case ctx.Err() != nil || err == nil:
		conn.Close()
		return nil, fail(CodeCancelled, "SSH connection cancelled or timed out")
	case strings.Contains(err.Error(), "unable to authenticate"):
		return nil, fail(CodeAuth, "wrong login or password, or password login is off on this server")
	case strings.Contains(err.Error(), "host key mismatch"):
		return nil, fail(CodeNotSSH, "the server's key changed since you trusted it: %v", err)
	default:
		var ne net.Error
		if errors.As(err, &ne) {
			return nil, fail(CodeUnreachable, "can't reach %s: %v", t.Addr, err)
		}
		return nil, fail(CodeNotSSH, "%s: %v", t.Addr, err)
	}
}

// Options are the script's arguments.
type Options struct {
	PubKey   string // the app key's authorized_keys line, from the daemon's GET /key
	Role     string // "exit" or "relay"
	ExitAddr string // relay: host:port of the exit server in use, to check it is reachable
	Fail2ban bool
	Upgrades bool
	WaitIdle int // seconds to wait for open tunnels to close before installing packages; 0 = script default
}

func (o Options) args(action string) []string {
	a := []string{action, "--pubkey", o.PubKey}
	if action == "revoke" {
		return a
	}
	a = append(a, "--role", o.Role)
	if host, port, err := net.SplitHostPort(o.ExitAddr); err == nil {
		a = append(a, "--exit-host", host, "--exit-port", port)
	}
	if o.Fail2ban {
		a = append(a, "--harden-fail2ban")
	}
	if o.Upgrades {
		a = append(a, "--harden-upgrades")
	}
	if o.WaitIdle > 0 {
		a = append(a, "--wait-idle", strconv.Itoa(o.WaitIdle))
	}
	return a
}

// UpdateSSH updates only the SSH setup for a previously trusted server.
// No optional packages, AWG provisioning, or local configuration changes.
func UpdateSSH(ctx context.Context, t Target, key ssh.PublicKey, pubKey, role, exitAddr string, onEvent func(Event)) (map[string]string, error) {
	c, facts, err := OpenUpdatedSSH(ctx, t, key, pubKey, role, exitAddr, onEvent)
	if c != nil {
		c.Close()
	}
	return facts, err
}

// OpenUpdatedSSH retains the authenticated connection after a successful SSH
// update so the caller may explicitly provision an independent optional peer.
func OpenUpdatedSSH(ctx context.Context, t Target, key ssh.PublicKey, pubKey, role, exitAddr string, onEvent func(Event)) (*ssh.Client, map[string]string, error) {
	c, err := ConnectContext(ctx, t, key)
	if err != nil {
		return nil, nil, err
	}
	facts, err := Run(ctx, c, t, "setup", Options{PubKey: pubKey, Role: role, ExitAddr: exitAddr}, onEvent)
	if err != nil {
		c.Close()
		return nil, facts, err
	}
	return c, facts, nil
}

// Event is one line of server-setup.sh: ::step/::ok/::warn/::fail/::fact/::done.
// Every other line comes with Kind "log".
type Event struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Text string `json:"text"`
}

// Run runs server-setup.sh as root (action "setup" or "revoke") and hands its
// events to onEvent as they come. It returns the ::fact values. Cancelling ctx
// closes the session; what the script finished stays, and running it again is
// safe.
func Run(ctx context.Context, c *ssh.Client, t Target, action string, o Options, onEvent func(Event)) (result map[string]string, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	defer func() {
		if ctx.Err() != nil {
			resultErr = fail(CodeCancelled, "setup cancelled or timed out; completed server changes may remain")
		}
	}()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	prefix, sudoPass, err := rootPrefixContext(ctx, c, t)
	if err != nil {
		return nil, err
	}
	s, err := c.NewSession()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	command, input := setupInvocation(prefix, sudoPass, t.Password, action, o)
	s.Stdin = strings.NewReader(input)
	out, err := s.StdoutPipe()
	if err != nil {
		return nil, err
	}
	// Drain both streams separately. Only stdout can produce setup protocol events.
	s.Stderr = discardWriter{}
	if err := s.Start(command); err != nil {
		return nil, err
	}

	facts := map[string]string{}
	var failed *Event
	done := false
	malformed := false
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 4096), 256*1024)
	for sc.Scan() {
		// Protocol recognition uses raw markers; a password may itself be "done".
		ev := parse(sc.Text())
		display := ev
		if t.Password != "" {
			display.Text = strings.ReplaceAll(display.Text, t.Password, "[redacted]")
			display.ID = strings.ReplaceAll(display.ID, t.Password, "[redacted]")
		}
		if done && ev.Kind != "log" {
			malformed = true
		}
		switch ev.Kind {
		case "fact":
			k, v, _ := strings.Cut(ev.Text, " ")
			if k == "" || len(facts) >= 64 || (t.Password != "" && (k == t.Password || v == t.Password)) {
				malformed = true
			} else {
				facts[k] = v
			}
		case "fail":
			failed = &display
		case "done":
			done = true
		}
		if onEvent != nil {
			onEvent(display)
		}
	}
	scanErr := sc.Err()
	if scanErr != nil {
		s.Close()
		c.Close()
	}
	waitErr := s.Wait()
	switch {
	case ctx.Err() != nil:
		return facts, fail(CodeCancelled, "cancelled; what was done so far stays on the server, setting it up again is safe")
	case failed != nil:
		return facts, &Error{Code: CodeStep, Step: failed.ID, Text: failed.Text}
	case malformed || scanErr != nil || waitErr != nil || !done:
		return facts, fail(CodeBroken, "the setup script returned an invalid result or stopped early: %v", waitErr)
	}
	return facts, nil
}

type boundedBuffer struct{ bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remain := 64*1024 - b.Len(); remain > 0 {
		b.Buffer.Write(p[:min(len(p), remain)])
	}
	return n, nil
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
func setupInvocation(prefix string, passwordAuth bool, password, action string, o Options) (string, string) {
	// Script is an argument, not stdin: sudo may consume zero or one password
	// line depending on policy/cache; the root shell never reads the password.
	args := append([]string{"sh", "-c", "exec </dev/null\n" + setupScript, "proxai-setup"}, o.args(action)...)
	input := ""
	if passwordAuth {
		input = password + "\n"
	}
	return prefix + shellQuote(args...), input
}

// rootPrefix is how to run as root: nothing for root, sudo otherwise. With a
// password sudo gets it on the first line of stdin; it is checked first with
// `true`, so a wrong one is not fed to the shell as the script's first line.
func rootPrefix(c *ssh.Client, t Target) (prefix string, sudoPass bool, err error) {
	return rootPrefixContext(context.Background(), c, t)
}
func rootPrefixContext(ctx context.Context, c *ssh.Client, t Target) (prefix string, sudoPass bool, err error) {
	if t.Login == "root" {
		return "", false, nil
	}
	if e := runContext(ctx, c, "sudo -k -n true", ""); e == nil {
		return "sudo -k -n ", false, nil
	} else if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
		return "", false, fail(CodeCancelled, "sudo check cancelled or timed out")
	}
	if e := runContext(ctx, c, "command -v sudo", ""); e != nil {
		if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
			return "", false, fail(CodeCancelled, "sudo check cancelled or timed out")
		}
		return "", false, fail(CodeNoRoot, "%s has no sudo, log in as root", t.Login)
	}
	if err := runContext(ctx, c, "sudo -k -S -p '' true", t.Password+"\n"); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", false, fail(CodeCancelled, "sudo authentication cancelled or timed out")
		}
		if strings.Contains(err.Error(), "sudoers") || strings.Contains(err.Error(), "not allowed") {
			return "", false, fail(CodeNoRoot, "%s can't become root (not in sudoers), log in as root", t.Login)
		}
		return "", false, fail(CodeSudoPassword, "sudo did not take the password of %s", t.Login)
	}
	return "sudo -k -S -p '' ", true, nil
}

func run(c *ssh.Client, cmd, stdin string) error {
	return runContext(context.Background(), c, cmd, stdin)
}
func runContext(ctx context.Context, c *ssh.Client, cmd, stdin string) (result error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer func() {
		if ctx.Err() != nil {
			result = ctx.Err()
		}
	}()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	s, err := c.NewSession()
	if err != nil {
		return err
	}
	defer s.Close()
	s.Stdin = strings.NewReader(stdin)
	var stderr boundedBuffer
	s.Stderr = &stderr
	if err := s.Run(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if stdin != "" {
			msg = strings.ReplaceAll(msg, strings.TrimSuffix(stdin, "\n"), "[redacted]")
		}
		return fmt.Errorf("%v: %s", err, msg)
	}
	return nil
}

func parse(line string) Event {
	if !strings.HasPrefix(line, "::") {
		return Event{Kind: "log", Text: line}
	}
	kind, rest, _ := strings.Cut(line[2:], " ")
	switch kind {
	case "step", "ok", "warn", "fail":
		id, text, _ := strings.Cut(rest, " ")
		return Event{Kind: kind, ID: id, Text: text}
	case "fact", "done":
		return Event{Kind: kind, Text: rest}
	}
	return Event{Kind: "log", Text: line}
}

func shellQuote(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}

// PasteCommand is the way without a password: one line the person pastes in
// the server's console (hosting panel, or their own key) as root or a sudoer.
// The script travels inside it as base64, nothing is downloaded.
func PasteCommand(o Options) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(setupScript))
	return "echo " + b64 + " | base64 -d | sudo sh -s -- " + shellQuote(o.args("setup")...)
}

// Session holds one setup in progress for a GUI: the probed host key between
// Connect and Trust, and a cancel for the running script.
type Session struct {
	mu     sync.Mutex
	cancel context.CancelFunc
}

// Start returns a context for one Run; Cancel stops it.
func (s *Session) Start() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	return ctx
}

func (s *Session) Cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}
