// Package updater verifies and stages signed Proxai updates. It never installs
// an app, stops a service or modifies an existing installation.
package updater

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	StableManifestURL   = "https://proxai.nexonm.space/updates/stable.json"
	SignatureDomain     = "Proxai update manifest v1\x00"
	MaxEnvelopeBytes    = 128 << 10
	MaxPayloadBytes     = 64 << 10
	MaxArchiveBytes     = 128 << 20
	MaxManifestLifetime = 30 * 24 * time.Hour
	maxClockSkew        = 5 * time.Minute
)

var (
	ErrNotNewer     = errors.New("update is not newer than the installed version")
	ErrIncompatible = errors.New("update is incompatible with this Mac")
)

// Manifest is the signed JSON payload. Dates are UTC RFC3339 timestamps
// without fractional seconds. Version is a stable numeric major.minor.patch.
type Manifest struct {
	Schema      int        `json:"schema"`
	Channel     string     `json:"channel"`
	Version     string     `json:"version"`
	PublishedAt string     `json:"published_at"`
	ExpiresAt   string     `json:"expires_at"`
	Notes       string     `json:"notes"`
	Artifacts   []Artifact `json:"artifacts"`
}

type Artifact struct {
	Arch     string `json:"arch"`
	MinMacOS string `json:"min_macos"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

type Update struct {
	Manifest Manifest
	Artifact Artifact
	envelope []byte
}

// EnvelopeBytes returns an independent copy of the exact signed envelope.
// A privileged installer must verify this envelope again itself. Never trust
// the exported Manifest/Artifact fields or an app extracted by another user.
func (u *Update) EnvelopeBytes() []byte {
	if u == nil {
		return nil
	}
	return bytes.Clone(u.envelope)
}

type manifestEnvelope struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// SignManifest serializes and signs the exact UTF-8 bytes of the payload.
// The signer is a separate operator-side tool; private keys never belong in the app.
func SignManifest(m Manifest, privateKey ed25519.PrivateKey) ([]byte, error) {
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid Ed25519 private key length")
	}
	if err := validateManifestShape(m); err != nil {
		return nil, err
	}
	for _, a := range m.Artifacts {
		u, err := parseArtifactURL(a.URL)
		if err != nil {
			return nil, err
		}
		if err := validateAllowedOrigin(u); err != nil {
			return nil, err
		}
		if err := validateArtifactPath(u, m.Version, a.Arch); err != nil {
			return nil, err
		}
	}
	payload, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(payload) > MaxPayloadBytes {
		return nil, errors.New("manifest payload too large")
	}
	signature := ed25519.Sign(privateKey, signatureMessage(payload))
	return json.Marshal(manifestEnvelope{
		Payload:   base64.StdEncoding.EncodeToString(payload),
		Signature: base64.StdEncoding.EncodeToString(signature),
	})
}

func signatureMessage(payload []byte) []byte {
	msg := make([]byte, 0, len(SignatureDomain)+len(payload))
	msg = append(msg, SignatureDomain...)
	return append(msg, payload...)
}

// strictObject reads exactly the named fields, including their case, rejects
// duplicates before any mapping, and refuses additional top-level JSON values.
// It is used at every object boundary of this deliberately flat wire schema.
func strictObject(data []byte, keys ...string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("JSON is not valid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	allowed := make(map[string]bool, len(keys))
	for _, k := range keys {
		allowed[k] = true
	}
	out := make(map[string]json.RawMessage, len(keys))
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		k, ok := t.(string)
		if !ok || !allowed[k] {
			return nil, fmt.Errorf("unknown JSON field %q", k)
		}
		if _, present := out[k]; present {
			return nil, fmt.Errorf("duplicate JSON field %q", k)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		out[k] = value
	}
	if t, err = d.Token(); err != nil || t != json.Delim('}') {
		return nil, errors.New("invalid JSON object ending")
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON content")
	}
	for _, k := range keys {
		if _, present := out[k]; !present {
			return nil, fmt.Errorf("missing JSON field %q", k)
		}
	}
	return out, nil
}

func jsonString(m map[string]json.RawMessage, key string) (string, error) {
	raw := bytes.TrimSpace(m[key])
	if len(raw) == 0 || raw[0] != '"' {
		return "", fmt.Errorf("field %q must be a string", key)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}

func canonicalBase64(s string, max int) ([]byte, error) {
	if len(s) > base64.StdEncoding.EncodedLen(max) {
		return nil, errors.New("base64 content too large")
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) > max || base64.StdEncoding.EncodeToString(b) != s {
		return nil, errors.New("invalid canonical base64")
	}
	return b, nil
}

func verifySignedManifest(raw []byte, key ed25519.PublicKey) (Manifest, error) {
	if len(key) != ed25519.PublicKeySize {
		return Manifest{}, errors.New("invalid Ed25519 public key length")
	}
	if len(raw) == 0 || len(raw) > MaxEnvelopeBytes {
		return Manifest{}, errors.New("manifest envelope size invalid")
	}
	obj, err := strictObject(raw, "payload", "signature")
	if err != nil {
		return Manifest{}, err
	}
	p, err := jsonString(obj, "payload")
	if err != nil {
		return Manifest{}, err
	}
	sig, err := jsonString(obj, "signature")
	if err != nil {
		return Manifest{}, err
	}
	payload, err := canonicalBase64(p, MaxPayloadBytes)
	if err != nil {
		return Manifest{}, err
	}
	signature, err := canonicalBase64(sig, ed25519.SignatureSize)
	if err != nil || len(signature) != ed25519.SignatureSize || !ed25519.Verify(key, signatureMessage(payload), signature) {
		return Manifest{}, errors.New("invalid manifest signature")
	}
	return parseManifest(payload)
}

func parseManifest(payload []byte) (Manifest, error) {
	obj, err := strictObject(payload, "schema", "channel", "version", "published_at", "expires_at", "notes", "artifacts")
	if err != nil {
		return Manifest{}, err
	}
	for _, k := range []string{"channel", "version", "published_at", "expires_at", "notes"} {
		if _, err := jsonString(obj, k); err != nil {
			return Manifest{}, err
		}
	}
	var artifacts []json.RawMessage
	if err := json.Unmarshal(obj["artifacts"], &artifacts); err != nil || len(artifacts) < 1 || len(artifacts) > 2 {
		return Manifest{}, errors.New("invalid artifacts array")
	}
	for _, a := range artifacts {
		fields, err := strictObject(a, "arch", "min_macos", "url", "sha256", "size")
		if err != nil {
			return Manifest{}, err
		}
		for _, k := range []string{"arch", "min_macos", "url", "sha256"} {
			if _, err := jsonString(fields, k); err != nil {
				return Manifest{}, err
			}
		}
	}
	var m Manifest
	if err := json.Unmarshal(payload, &m); err != nil {
		return Manifest{}, err
	}
	if err := validateManifestShape(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func validArch(arch string) bool { return arch == "arm64" || arch == "amd64" }

func validNotes(s string) bool {
	if !utf8.ValidString(s) || len(s) > 16<<10 {
		return false
	}
	for _, r := range s {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	return true
}

func timestamp(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.UTC().Format(time.RFC3339) != s {
		return time.Time{}, errors.New("date must be a canonical UTC RFC3339 timestamp")
	}
	return t, nil
}

func manifestDates(m Manifest) (time.Time, time.Time, error) {
	published, err := timestamp(m.PublishedAt)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("published_at: %w", err)
	}
	expires, err := timestamp(m.ExpiresAt)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("expires_at: %w", err)
	}
	if !expires.After(published) || expires.Sub(published) > MaxManifestLifetime {
		return time.Time{}, time.Time{}, errors.New("manifest validity interval invalid")
	}
	return published, expires, nil
}

func validateManifestShape(m Manifest) error {
	if m.Schema != 1 || m.Channel != "stable" {
		return errors.New("unsupported update schema/channel")
	}
	if _, err := parseVersion(m.Version, false); err != nil {
		return fmt.Errorf("manifest version: %w", err)
	}
	if _, _, err := manifestDates(m); err != nil {
		return err
	}
	if !validNotes(m.Notes) {
		return errors.New("invalid release notes")
	}
	if len(m.Artifacts) < 1 || len(m.Artifacts) > 2 {
		return errors.New("invalid artifacts count")
	}
	seen := map[string]bool{}
	for _, a := range m.Artifacts {
		if !validArch(a.Arch) || seen[a.Arch] {
			return errors.New("unsupported or duplicate artifact architecture")
		}
		seen[a.Arch] = true
		if _, err := parseVersion(a.MinMacOS, true); err != nil {
			return fmt.Errorf("artifact minimum macOS: %w", err)
		}
		if a.Size <= 0 || a.Size > MaxArchiveBytes {
			return errors.New("artifact size outside supported bounds")
		}
		if b, err := hex.DecodeString(a.SHA256); err != nil || len(b) != 32 || hex.EncodeToString(b) != a.SHA256 {
			return errors.New("artifact SHA-256 must be 64 lowercase hex characters")
		}
		if _, err := parseArtifactURL(a.URL); err != nil {
			return err
		}
	}
	return nil
}

// parseVersion rejects prefixes, suffixes, whitespace, leading zeroes, extra
// components, overflow and pre-releases. macOS additionally permits two fields.
func parseVersion(s string, macOS bool) ([3]uint64, error) {
	var out [3]uint64
	parts := strings.Split(s, ".")
	if len(parts) != 3 && !(macOS && len(parts) == 2) {
		return out, errors.New("expected numeric major.minor.patch")
	}
	for i, p := range parts {
		if p == "" || len(p) > 1 && p[0] == '0' {
			return out, errors.New("invalid version component")
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return out, errors.New("invalid version component")
			}
		}
		v, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return out, errors.New("version component overflow")
		}
		out[i] = v
	}
	return out, nil
}

func compare(a, b [3]uint64) int {
	for i := range a {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

// CompareVersions compares stable numeric versions, not lexical strings.
func CompareVersions(a, b string) (int, error) {
	av, err := parseVersion(a, false)
	if err != nil {
		return 0, err
	}
	bv, err := parseVersion(b, false)
	if err != nil {
		return 0, err
	}
	return compare(av, bv), nil
}

func canonicalURL(raw string) (*url.URL, error) {
	if len(raw) > 2048 || strings.ContainsAny(raw, "\\%\r\n\t") {
		return nil, errors.New("noncanonical update URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery || u.Host == "" ||
		!strings.HasPrefix(u.Path, "/") || path.Clean(u.Path) != u.Path || u.String() != raw || !u.IsAbs() {
		return nil, errors.New("noncanonical update URL")
	}
	for _, c := range u.Path {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._-", c)) {
			return nil, errors.New("noncanonical update URL path")
		}
	}
	return u, nil
}

func loopbackOrigin(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	// Only numeric loopback endpoints, not names resolvable by external DNS.
	return ip != nil && ip.IsLoopback() && (u.Scheme == "http" || u.Scheme == "https")
}

func productionOrigin(u *url.URL) bool {
	return u.Scheme == "https" && u.Host == "proxai.nexonm.space"
}

func validateAllowedOrigin(u *url.URL) error {
	if productionOrigin(u) || loopbackOrigin(u) {
		return nil
	}
	return errors.New("update URL must use the official HTTPS origin")
}

func parseArtifactURL(raw string) (*url.URL, error) {
	u, err := canonicalURL(raw)
	if err != nil || !strings.HasSuffix(u.Path, ".zip") {
		return nil, errors.New("invalid update artifact ZIP URL")
	}
	return u, nil
}

func validateArtifactPath(u *url.URL, version, arch string) error {
	if productionOrigin(u) {
		expected := fmt.Sprintf("/updates/releases/%s/Proxai-%s-macOS-%s.zip", version, version, arch)
		if u.Path != expected {
			return errors.New("artifact URL does not match signed version and architecture")
		}
	}
	return nil
}
