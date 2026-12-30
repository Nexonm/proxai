package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const (
	manifestTimeout = 30 * time.Second
	artifactTimeout = 10 * time.Minute
)

// Client's defaults point exclusively to the official HTTPS origin. Tests may
// inject a numeric loopback HTTP(S) URL and transport. No redirect is followed.
// The privileged installer constructs this client independently of its caller.
type Client struct {
	PublicKey      ed25519.PublicKey
	ManifestURL    string
	CurrentVersion string
	Arch           string
	MacOSVersion   string
	HTTPClient     *http.Client
	Now            func() time.Time
}

func (c *Client) manifestOrigin() (*url.URL, error) {
	raw := c.ManifestURL
	if raw == "" {
		raw = StableManifestURL
	}
	u, err := canonicalURL(raw)
	if err != nil {
		return nil, err
	}
	if err := validateAllowedOrigin(u); err != nil {
		return nil, err
	}
	if productionOrigin(u) && raw != StableManifestURL {
		return nil, errors.New("invalid production manifest URL")
	}
	return u, nil
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// VerifyEnvelope verifies the exact signed manifest without accessing the
// network, then selects the compatible artifact. Equal/downgrade and
// incompatible updates are errors here, never installable candidates.
func (c *Client) VerifyEnvelope(raw []byte) (*Update, error) {
	origin, err := c.manifestOrigin()
	if err != nil {
		return nil, err
	}
	if !validArch(c.Arch) {
		return nil, errors.New("unsupported current architecture")
	}
	currentOS, err := parseVersion(c.MacOSVersion, true)
	if err != nil {
		return nil, fmt.Errorf("current macOS version: %w", err)
	}
	m, err := verifySignedManifest(raw, c.PublicKey)
	if err != nil {
		return nil, err
	}
	published, expires, _ := manifestDates(m)
	now := c.now()
	if published.After(now.Add(maxClockSkew)) {
		return nil, errors.New("manifest publication time is in the future")
	}
	if !now.Before(expires) {
		return nil, errors.New("manifest has expired")
	}
	var matching *Artifact
	for _, a := range m.Artifacts {
		u, err := parseArtifactURL(a.URL)
		if err != nil || u.Scheme != origin.Scheme || u.Host != origin.Host {
			return nil, errors.New("artifact URL origin differs from manifest origin")
		}
		if err := validateArtifactPath(u, m.Version, a.Arch); err != nil {
			return nil, err
		}
		if a.Arch == c.Arch {
			minimum, _ := parseVersion(a.MinMacOS, true)
			if compare(currentOS, minimum) >= 0 {
				matching = &a
			}
		}
	}
	cmp, err := CompareVersions(m.Version, c.CurrentVersion)
	if err != nil {
		return nil, fmt.Errorf("installed version: %w", err)
	}
	if cmp <= 0 {
		return nil, ErrNotNewer
	}
	if matching == nil {
		return nil, ErrIncompatible
	}
	return &Update{Manifest: m, Artifact: *matching, envelope: bytes.Clone(raw)}, nil
}

func (c *Client) httpClient() *http.Client {
	var client http.Client
	if c.HTTPClient != nil {
		client = *c.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// Cookies from a caller's other application traffic must not reach the feed.
	client.Jar = nil
	return &client
}

func (c *Client) get(ctx context.Context, address string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("update server returned HTTP %d", resp.StatusCode)
	}
	if v := resp.Header.Get("Content-Encoding"); v != "" && v != "identity" {
		resp.Body.Close()
		return nil, errors.New("unexpected update response content encoding")
	}
	return resp, nil
}

// Check reads the signed release feed. No newer compatible release returns
// (nil, nil); malformed or unauthentic manifests are reported as errors.
func (c *Client) Check(ctx context.Context) (*Update, error) {
	origin, err := c.manifestOrigin()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, manifestTimeout)
	defer cancel()
	resp, err := c.get(ctx, origin.String())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > MaxEnvelopeBytes {
		return nil, errors.New("manifest envelope too large")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxEnvelopeBytes+1))
	if err != nil {
		return nil, err
	}
	u, err := c.VerifyEnvelope(raw)
	if errors.Is(err, ErrNotNewer) || errors.Is(err, ErrIncompatible) {
		return nil, nil
	}
	return u, err
}

// Downloaded holds the verified archive and original signed envelope. Both
// files are 0600 under a private 0700 directory. Keep it until the installer
// has consumed those files; Cleanup removes only the directory created here.
type Downloaded struct {
	Dir          string
	ZipPath      string
	ManifestPath string
	Manifest     Manifest
	Artifact     Artifact
	cleanupRoot  string
}

func (d *Downloaded) Cleanup() error {
	if d == nil || d.cleanupRoot == "" {
		return nil
	}
	return os.RemoveAll(d.cleanupRoot)
}

// Staged represents an extracted, structurally validated app. The caller must
// separately validate Info.plist identity/version, executable architecture and
// codesign before installing. It inherits Cleanup from Downloaded.
type Staged struct {
	*Downloaded
	AppPath string
}

func makePrivateDir(parent string) (string, error) {
	if parent == "" {
		parent = os.TempDir()
	}
	fi, err := os.Stat(parent)
	if err != nil || !fi.IsDir() {
		return "", errors.New("update staging parent is not a directory")
	}
	// A non-sticky shared parent would permit another local user to rename the
	// private stage. The privileged helper must choose a root-controlled parent.
	if fi.Mode().Perm()&0022 != 0 && fi.Mode()&os.ModeSticky == 0 {
		return "", errors.New("update staging parent is writable by other users")
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "proxai-update-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return dir, nil
}

func (c *Client) reverify(u *Update) (*Update, error) {
	if u == nil {
		return nil, errors.New("missing verified update")
	}
	// Exported fields are for display. Only the original signed bytes authorize
	// an artifact; re-check expiry and compatibility at every staging operation.
	return c.VerifyEnvelope(u.EnvelopeBytes())
}

func (c *Client) stageArchive(u *Update, src io.Reader, parent string) (*Downloaded, error) {
	if src == nil {
		return nil, errors.New("missing update ZIP reader")
	}
	dir, err := makePrivateDir(parent)
	if err != nil {
		return nil, err
	}
	d := &Downloaded{
		Dir: dir, ZipPath: filepath.Join(dir, "update.zip"), ManifestPath: filepath.Join(dir, "stable.json"),
		Manifest: u.Manifest, Artifact: u.Artifact, cleanupRoot: dir,
	}
	success := false
	defer func() {
		if !success {
			_ = d.Cleanup()
		}
	}()
	f, err := os.OpenFile(d.ZipPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hash), io.LimitReader(src, u.Artifact.Size+1))
	if err := errors.Join(copyErr, f.Chmod(0600), f.Close()); err != nil {
		return nil, fmt.Errorf("write update archive: %w", err)
	}
	if n != u.Artifact.Size {
		return nil, fmt.Errorf("archive size mismatch: received %d bytes, expected %d", n, u.Artifact.Size)
	}
	if hex.EncodeToString(hash.Sum(nil)) != u.Artifact.SHA256 {
		return nil, errors.New("archive SHA-256 mismatch")
	}
	if err := os.WriteFile(d.ManifestPath, u.EnvelopeBytes(), 0600); err != nil {
		return nil, err
	}
	if err := os.Chmod(d.ManifestPath, 0600); err != nil {
		return nil, err
	}
	success = true
	return d, nil
}

// Download downloads exactly the artifact authorized by the envelope, with a
// size limit and SHA-256 check before returning. It performs no extraction.
func (c *Client) Download(ctx context.Context, u *Update, parent string) (*Downloaded, error) {
	verified, err := c.reverify(u)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, artifactTimeout)
	defer cancel()
	resp, err := c.get(ctx, verified.Artifact.URL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.ContentLength >= 0 && resp.ContentLength != verified.Artifact.Size {
		return nil, errors.New("archive Content-Length differs from signed size")
	}
	d, err := c.stageArchive(verified, resp.Body, parent)
	if err != nil {
		return nil, err
	}
	if _, err := c.reverify(verified); err != nil {
		_ = d.Cleanup()
		return nil, err
	}
	return d, nil
}

func (c *Client) extractDownloaded(d *Downloaded, u *Update) (*Staged, error) {
	app, err := extractArchive(d.ZipPath, d.Dir)
	if err != nil {
		_ = d.Cleanup()
		return nil, err
	}
	if _, err := c.reverify(u); err != nil {
		_ = d.Cleanup()
		return nil, err
	}
	return &Staged{Downloaded: d, AppPath: app}, nil
}

// Prepare downloads and extracts a signed release in a private stage. Use it
// only as an unprivileged convenience. The installer verifies its own copy.
func (c *Client) Prepare(ctx context.Context, u *Update, parent string) (*Staged, error) {
	d, err := c.Download(ctx, u, parent)
	if err != nil {
		return nil, err
	}
	return c.extractDownloaded(d, u)
}

// PrepareLocal is the offline verifier/reader for the privileged installer. It
// never extracts from an untrusted caller's path: bytes are copied into a new
// private stage, bounded and hashed first, then extracted with strict rules.
func (c *Client) PrepareLocal(u *Update, zipReader io.Reader, parent string) (*Staged, error) {
	verified, err := c.reverify(u)
	if err != nil {
		return nil, err
	}
	d, err := c.stageArchive(verified, zipReader, parent)
	if err != nil {
		return nil, err
	}
	if _, err := c.reverify(verified); err != nil {
		_ = d.Cleanup()
		return nil, err
	}
	return c.extractDownloaded(d, verified)
}
