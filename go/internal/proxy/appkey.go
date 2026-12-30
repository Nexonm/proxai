package proxy

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

// The app key is the SSH key the daemon logs in to app-managed servers with.
// It lives next to the shared routes.json in ssh/, a directory owned by the
// daemon's user with mode 0700: only the daemon reads the private key, the
// GUI and the CLI get the public half through GET /key. On the server the key
// is restricted to port forwarding (server-setup.sh), so a leaked key opens
// tunnels but no shell.

// KeyPath is $CLP_KEY, else ssh/id_ed25519 next to the shared routes.json.
func KeyPath() string {
	if p := os.Getenv("CLP_KEY"); p != "" {
		return p
	}
	return filepath.Join(filepath.Dir(SharedConfigPath()), "ssh", "id_ed25519")
}

var appKey struct {
	sync.Mutex
	signer ssh.Signer
}

// AppSigner loads the app key once.
func AppSigner() (ssh.Signer, error) {
	appKey.Lock()
	defer appKey.Unlock()
	if appKey.signer != nil {
		return appKey.signer, nil
	}
	data, err := os.ReadFile(KeyPath())
	if err != nil {
		return nil, fmt.Errorf("app key: %w (the daemon creates it at start; this user may not be the daemon's)", err)
	}
	s, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("app key %s: %w", KeyPath(), err)
	}
	appKey.signer = s
	return s, nil
}

// EnsureAppKey creates the app key on the daemon's first start. The comment,
// claude-proxy@<Mac name>, tells whoever reads authorized_keys on the server
// whose key it is.
func EnsureAppKey() (ssh.Signer, error) {
	path := KeyPath()
	if _, err := os.Stat(path); err == nil {
		return AppSigner()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	comment := "claude-proxy@" + strings.TrimSuffix(host, ".local")
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return nil, err
	}
	// O_EXCL: a second daemon starting at the same moment does not overwrite the key.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return AppSigner()
	}
	if err != nil {
		return nil, err
	}
	if err := pem.Encode(f, block); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	pub := HostKeyLine(signer.PublicKey()) + " " + comment + "\n"
	if err := os.WriteFile(path+".pub", []byte(pub), 0o644); err != nil {
		return nil, err
	}
	appKey.Lock()
	appKey.signer = signer
	appKey.Unlock()
	return signer, nil
}

// AppPublicKey is the authorized_keys line of the app key, with its comment.
func AppPublicKey() (string, error) {
	if data, err := os.ReadFile(KeyPath() + ".pub"); err == nil {
		return strings.TrimSpace(string(data)), nil
	}
	s, err := AppSigner()
	if err != nil {
		return "", err
	}
	return HostKeyLine(s.PublicKey()), nil
}

// KeyInfo describes the app key for the GUI.
type KeyInfo struct {
	Line        string `json:"line"` // authorized_keys line
	Fingerprint string `json:"fingerprint"`
	Comment     string `json:"comment"`
}

func ParseKeyInfo(line string) (*KeyInfo, error) {
	key, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, err
	}
	return &KeyInfo{Line: line, Fingerprint: key.Type() + " " + ssh.FingerprintSHA256(key), Comment: comment}, nil
}
