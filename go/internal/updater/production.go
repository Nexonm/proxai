package updater

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"time"
)

const (
	ManifestURL      = "https://proxai.nexonm.space/updates/stable.json"
	HelperPath       = "/Library/PrivilegedHelperTools/com.nexonm.proxai.updater"
	InstalledAppPath = "/Applications/Proxai.app"
)

// ReleasePublicKey returns a fresh copy. The private key is held by the release
// maintainer, not the web server or Git repository.
func ReleasePublicKey() ed25519.PublicKey {
	key, err := base64.StdEncoding.DecodeString("Mkgc1oH0tzfEd+9ugo0aUfbTssUtJkYcFG7FAKu+07s=")
	if err != nil || len(key) != ed25519.PublicKeySize {
		panic("invalid Proxai release public key")
	}
	return ed25519.PublicKey(key)
}

func ProductionClient(currentVersion, arch, macOSVersion string) *Client {
	transport := &http.Transport{
		Proxy: nil, DisableCompression: true, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second,
	}
	return &Client{HTTPClient: &http.Client{Transport: transport}, PublicKey: ReleasePublicKey(), ManifestURL: ManifestURL,
		CurrentVersion: currentVersion, Arch: arch, MacOSVersion: macOSVersion}
}
