package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

func keyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func fixtureManifest(origin string, archive []byte) Manifest {
	artifactURL := origin + "/release.zip"
	if origin == "https://proxai.nexonm.space" {
		artifactURL = origin + "/updates/releases/0.3.0/Proxai-0.3.0-macOS-arm64.zip"
	}
	sum := sha256.Sum256(archive)
	return Manifest{Schema: 1, Channel: "stable", Version: "0.3.0",
		PublishedAt: testNow.Add(-time.Hour).Format(time.RFC3339), ExpiresAt: testNow.Add(time.Hour).Format(time.RFC3339), Notes: "Security update\nDetails",
		Artifacts: []Artifact{{Arch: "arm64", MinMacOS: "13.0", URL: artifactURL, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(archive))}}}
}

func clientFor(pub ed25519.PublicKey, origin string) *Client {
	return &Client{PublicKey: pub, ManifestURL: origin + "/stable.json", CurrentVersion: "0.2.5", Arch: "arm64", MacOSVersion: "14.6.1", Now: func() time.Time { return testNow }}
}

func sign(t *testing.T, m Manifest, key ed25519.PrivateKey) []byte {
	t.Helper()
	raw, err := SignManifest(m, key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func signRaw(t *testing.T, payload []byte, key ed25519.PrivateKey) []byte {
	t.Helper()
	sig := ed25519.Sign(key, append([]byte(SignatureDomain), payload...))
	raw, err := json.Marshal(manifestEnvelope{Payload: base64.StdEncoding.EncodeToString(payload), Signature: base64.StdEncoding.EncodeToString(sig)})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSignedManifestVerification(t *testing.T) {
	pub, key := keyPair(t)
	c := clientFor(pub, "http://127.0.0.1:1234")
	m := fixtureManifest("http://127.0.0.1:1234", []byte("zip"))
	raw := sign(t, m, key)
	u, err := c.VerifyEnvelope(raw)
	if err != nil || u.Manifest.Version != m.Version || u.Artifact != m.Artifacts[0] || !bytes.Equal(raw, u.EnvelopeBytes()) {
		t.Fatalf("verification: %+v %v", u, err)
	}
	copy := u.EnvelopeBytes()
	copy[0] ^= 0xff
	if !bytes.Equal(u.EnvelopeBytes(), raw) {
		t.Fatal("envelope copy is mutable")
	}
	var e manifestEnvelope
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	payload, _ := base64.StdEncoding.DecodeString(e.Payload)
	signature, _ := base64.StdEncoding.DecodeString(e.Signature)
	wrongPub, _ := keyPair(t)
	for _, tc := range []struct {
		name   string
		modify func(manifestEnvelope) manifestEnvelope
		key    ed25519.PublicKey
	}{
		{"wrong key", func(e manifestEnvelope) manifestEnvelope { return e }, wrongPub},
		{"payload tampered", func(e manifestEnvelope) manifestEnvelope {
			b := bytes.Replace(payload, []byte("0.3.0"), []byte("9.9.9"), 1)
			e.Payload = base64.StdEncoding.EncodeToString(b)
			return e
		}, pub},
		{"signature tampered", func(e manifestEnvelope) manifestEnvelope {
			b := bytes.Clone(signature)
			b[0] ^= 1
			e.Signature = base64.StdEncoding.EncodeToString(b)
			return e
		}, pub},
		{"domain missing", func(e manifestEnvelope) manifestEnvelope {
			e.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, payload))
			return e
		}, pub},
		{"base64 line break", func(e manifestEnvelope) manifestEnvelope { e.Payload += "\n"; return e }, pub},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad, _ := json.Marshal(tc.modify(e))
			cc := *c
			cc.PublicKey = tc.key
			if _, err := cc.VerifyEnvelope(bad); err == nil {
				t.Fatal("accepted invalid signature/envelope")
			}
		})
	}
}

func TestStrictSchemaEvenIfSigned(t *testing.T) {
	pub, key := keyPair(t)
	c := clientFor(pub, "http://127.0.0.1:1234")
	m := fixtureManifest("http://127.0.0.1:1234", []byte("zip"))
	base, _ := json.Marshal(m)
	for _, tc := range []struct{ name, payload string }{
		{"duplicate field", strings.Replace(string(base), `"version":"0.3.0"`, `"version":"0.1.0","version":"0.3.0"`, 1)},
		{"duplicate artifact field", strings.Replace(string(base), `"arch":"arm64"`, `"arch":"amd64","arch":"arm64"`, 1)},
		{"case variant", strings.Replace(string(base), `"version"`, `"VERSION"`, 1)},
		{"unknown field", strings.Replace(string(base), `"schema":1`, `"schema":1,"other":0`, 1)},
		{"unknown artifact field", strings.Replace(string(base), `"arch":"arm64"`, `"arch":"arm64","other":0`, 1)},
		{"null notes", strings.Replace(string(base), `"notes":"Security update\nDetails"`, `"notes":null`, 1)},
		{"extra value", string(base) + ` {}`},
		{"missing field", strings.Replace(string(base), `"notes":"Security update\nDetails",`, "", 1)},
		{"null artifacts", strings.Replace(string(base), `"artifacts":[`, `"artifacts":null,"x":[`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.payload == string(base) {
				t.Fatal("fixture did not change")
			}
			if _, err := c.VerifyEnvelope(signRaw(t, []byte(tc.payload), key)); err == nil {
				t.Fatal("accepted invalid signed schema")
			}
		})
	}
	valid := sign(t, m, key)
	for _, raw := range []string{string(valid) + ` {}`, strings.Replace(string(valid), `"payload":`, `"PAYLOAD":`, 1), `{"payload":"x",` + string(valid[1:]), strings.Replace(string(valid), `"signature":`, `"unknown":`, 1)} {
		if _, err := c.VerifyEnvelope([]byte(raw)); err == nil {
			t.Fatal("accepted invalid envelope")
		}
	}
}

func TestManifestCompatibilityAndReplay(t *testing.T) {
	pub, key := keyPair(t)
	origin := "http://127.0.0.1:1234"
	for _, tc := range []struct {
		name     string
		alter    func(*Client, *Manifest)
		expected error
	}{
		{"same version", func(c *Client, m *Manifest) { c.CurrentVersion = m.Version }, ErrNotNewer},
		{"downgrade", func(c *Client, m *Manifest) { c.CurrentVersion = "1.0.0" }, ErrNotNewer},
		{"architecture mismatch", func(c *Client, m *Manifest) { c.Arch = "amd64" }, ErrIncompatible},
		{"OS too old", func(c *Client, m *Manifest) { c.MacOSVersion = "12.9.9" }, ErrIncompatible},
		{"numeric OS check", func(c *Client, m *Manifest) { c.MacOSVersion = "13.9.0"; m.Artifacts[0].MinMacOS = "13.10" }, ErrIncompatible},
		{"expired", func(c *Client, m *Manifest) { c.Now = func() time.Time { return testNow.Add(2 * time.Hour) } }, nil},
		{"not published yet", func(c *Client, m *Manifest) { c.Now = func() time.Time { return testNow.Add(-2 * time.Hour) } }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := clientFor(pub, origin)
			m := fixtureManifest(origin, []byte("zip"))
			tc.alter(c, &m)
			_, err := c.VerifyEnvelope(sign(t, m, key))
			if err == nil || tc.expected != nil && !errors.Is(err, tc.expected) {
				t.Fatalf("unexpected result %v", err)
			}
		})
	}
	for _, pair := range [][2]string{{"0.9.9", "0.10.0"}, {"0.2.9", "0.3.0"}, {"0.2.9", "1.0.0"}} {
		cmp, err := CompareVersions(pair[0], pair[1])
		if err != nil || cmp >= 0 {
			t.Fatalf("numeric compare %v %v", cmp, err)
		}
	}
	for _, version := range []string{"v0.3.0", "0.03.0", "0.3", "0.3.0-beta", "0.3.0+build", " 0.3.0", "0.3.0.1", "18446744073709551616.0.0", "0.-3.0", ""} {
		if _, err := CompareVersions(version, "0.3.0"); err == nil {
			t.Errorf("accepted %q", version)
		}
	}
	m := fixtureManifest(origin, []byte("zip"))
	m.ExpiresAt = testNow.Add(MaxManifestLifetime + time.Hour).Format(time.RFC3339)
	if _, err := SignManifest(m, key); err == nil {
		t.Fatal("accepted too-long lifetime")
	}
	m = fixtureManifest(origin, []byte("zip"))
	m.Artifacts = append(m.Artifacts, m.Artifacts[0])
	if _, err := SignManifest(m, key); err == nil {
		t.Fatal("accepted duplicate architectures")
	}
}

func TestProductionOriginAndArtifactPath(t *testing.T) {
	pub, key := keyPair(t)
	c := clientFor(pub, "https://proxai.nexonm.space")
	c.ManifestURL = StableManifestURL
	m := fixtureManifest("https://proxai.nexonm.space", []byte("zip"))
	if _, err := c.VerifyEnvelope(sign(t, m, key)); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{
		"http://proxai.nexonm.space/updates/releases/0.3.0/Proxai-0.3.0-macOS-arm64.zip",
		"https://evil.example/updates/releases/0.3.0/Proxai-0.3.0-macOS-arm64.zip",
		"https://proxai.nexonm.space:443/updates/releases/0.3.0/Proxai-0.3.0-macOS-arm64.zip",
		"https://proxai.nexonm.space/updates/releases/0.3.0/Proxai-0.3.0-macOS-amd64.zip",
		"https://proxai.nexonm.space/updates/releases/0.2.5/Proxai-0.2.5-macOS-arm64.zip",
		"https://proxai.nexonm.space/updates/releases/../bad.zip",
		"https://proxai.nexonm.space/updates/%2e%2e/bad.zip",
		"https://proxai.nexonm.space/updates/file.zip?token=bad",
		"https://user@proxai.nexonm.space/file.zip",
		"http://127.0.0.1:5432/file.zip",
	} {
		m.Artifacts[0].URL = u
		b, _ := json.Marshal(m)
		if _, err := c.VerifyEnvelope(signRaw(t, b, key)); err == nil {
			t.Errorf("accepted %q", u)
		}
	}
}

type zipItem struct {
	name  string
	mode  os.FileMode
	data  string
	extra []byte
}

func fixtureItems() []zipItem {
	return []zipItem{
		{"Proxai.app/", os.ModeDir | 0755, "", nil},
		{contents + "/Info.plist", 0644, "plist fixture", nil},
		{signaturePath + "/CodeResources", 0644, "signature fixture", nil},
		{macOSPath + "/Proxai-gui", 0755, "GUI fixture", nil},
		{macOSPath + "/Proxai-service", 0755, "service fixture", nil},
		{macOSPath + "/clp-gui", os.ModeSymlink | 0755, "Proxai-gui", nil},
		{macOSPath + "/proxai", os.ModeSymlink | 0755, "Proxai-service", nil},
		{resourcesPath + "/LICENSE", 0644, "MIT", nil},
		{resourcesPath + "/Proxai.icns", 0644, "icon", nil},
		{resourcesPath + "/clp-awg-server-linux-arm64.gz", 0644, "awg arm", nil},
		{resourcesPath + "/clp-awg-server-linux-amd64.gz", 0644, "awg intel", nil},
	}
}
func makeZIP(t *testing.T, items []zipItem) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, it := range items {
		h := &zip.FileHeader{Name: it.name, Method: zip.Deflate, Extra: it.extra}
		h.SetMode(it.mode)
		if it.mode.IsDir() || it.mode&os.ModeSymlink != 0 {
			h.Method = zip.Store
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(it.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDownloadAndOfflinePrepare(t *testing.T) {
	pub, key := keyPair(t)
	archive := makeZIP(t, fixtureItems())
	var manifest []byte
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		switch r.URL.Path {
		case "/stable.json":
			w.Write(manifest)
		case "/release.zip":
			w.Write(archive)
		default:
			t.Errorf("unexpected HTTP request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	m := fixtureManifest(srv.URL, archive)
	manifest = sign(t, m, key)
	c := clientFor(pub, srv.URL)
	u, err := c.Check(context.Background())
	if err != nil || u == nil {
		t.Fatalf("check: %v", err)
	}
	// Try to redirect staging with tampered display fields. Signed fields win.
	u.Artifact.URL = "https://evil.example/tampered.zip"
	u.Manifest.Version = "99.99.99"
	parent := t.TempDir()
	d, err := c.Download(context.Background(), u, parent)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Cleanup()
	if d.Manifest.Version != m.Version || d.Artifact != m.Artifacts[0] {
		t.Fatal("trusted mutable update metadata")
	}
	for _, p := range []string{d.ZipPath, d.ManifestPath} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("private file %v %v", fi, err)
		}
	}
	if fi, err := os.Stat(d.Dir); err != nil || fi.Mode().Perm() != 0700 {
		t.Fatal("stage not private")
	}
	if raw, err := os.ReadFile(d.ManifestPath); err != nil || !bytes.Equal(raw, manifest) {
		t.Fatal("envelope not preserved")
	}
	if _, err := os.Stat(filepath.Join(d.Dir, appPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Download unexpectedly extracted")
	}
	// Offline verification uses a separate fresh stage, exactly as privileged CLI does.
	f, err := os.Open(d.ZipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	offline, err := c.VerifyEnvelope(manifest)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := c.PrepareLocal(offline, f, parent)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Cleanup()
	if staged.Dir == d.Dir || staged.Manifest.Version != m.Version {
		t.Fatal("reused untrusted download stage")
	}
	for _, d := range []string{staged.AppPath, filepath.Join(staged.AppPath, "Contents"), filepath.Join(staged.AppPath, "Contents/MacOS")} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("bundle directory mode %v %v", info, err)
		}
	}
	if info, err := os.Stat(filepath.Join(staged.AppPath, "Contents/MacOS/Proxai-gui")); err != nil || info.Mode().Perm() != 0755 {
		t.Fatal("wrong executable mode")
	}
	if target, err := os.Readlink(filepath.Join(staged.AppPath, "Contents/MacOS/clp-gui")); err != nil || target != "Proxai-gui" {
		t.Fatal("wrong executable alias")
	}
	if len(requests) != 2 || requests[0] != "/stable.json" || requests[1] != "/release.zip" {
		t.Fatalf("network requests %v", requests)
	}
	// Cleanup ignores a caller-mutated public Dir.
	staged.Dir = parent
	if err := staged.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(parent); err != nil {
		t.Fatal("Cleanup removed parent")
	}
}

func TestDownloadFailuresCleanUp(t *testing.T) {
	pub, key := keyPair(t)
	archive := makeZIP(t, fixtureItems())
	parent := t.TempDir()
	for _, tc := range []struct {
		name    string
		body    []byte
		chunked bool
		length  string
	}{
		{"corrupted same length", append([]byte("X"), archive[1:]...), false, ""},
		{"truncated", archive[:len(archive)-1], false, ""},
		{"oversized", append(bytes.Clone(archive), 1), true, ""},
		{"wrong content length", archive, false, fmt.Sprint(len(archive) + 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.length != "" {
					w.Header().Set("Content-Length", tc.length)
				}
				if tc.chunked {
					w.(http.Flusher).Flush()
				}
				w.Write(tc.body)
			}))
			defer srv.Close()
			c := clientFor(pub, srv.URL)
			u, err := c.VerifyEnvelope(sign(t, fixtureManifest(srv.URL, archive), key))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = c.Download(context.Background(), u, parent); err == nil {
				t.Fatal("accepted invalid download")
			}
			dirs, err := os.ReadDir(parent)
			if err != nil || len(dirs) != 0 {
				t.Fatal("partial staging retained")
			}
		})
	}
	c := clientFor(pub, "http://127.0.0.1:1234")
	u, err := c.VerifyEnvelope(sign(t, fixtureManifest("http://127.0.0.1:1234", archive), key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.PrepareLocal(u, bytes.NewReader(append(bytes.Clone(archive), 1)), parent); err == nil {
		t.Fatal("offline accepted oversized file")
	}
	if _, err := c.PrepareLocal(u, bytes.NewReader(append([]byte("X"), archive[1:]...)), parent); err == nil {
		t.Fatal("offline accepted SHA mismatch")
	}
	c.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
	if _, err := c.PrepareLocal(u, bytes.NewReader(archive), parent); err == nil {
		t.Fatal("offline accepted expired prior check")
	}
	if dirs, _ := os.ReadDir(parent); len(dirs) != 0 {
		t.Fatal("partial offline stage retained")
	}
}

func TestNoRedirectManifestOrArtifact(t *testing.T) {
	pub, key := keyPair(t)
	var redirected int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected++; w.Write([]byte("unexpected")) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer srv.Close()
	c := clientFor(pub, srv.URL)
	// Even an injected client's permissive callback is replaced.
	c.HTTPClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	if _, err := c.Check(context.Background()); err == nil {
		t.Fatal("followed manifest redirect")
	}
	u, err := c.VerifyEnvelope(sign(t, fixtureManifest(srv.URL, []byte("archive")), key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Download(context.Background(), u, t.TempDir()); err == nil {
		t.Fatal("followed artifact redirect")
	}
	if redirected != 0 {
		t.Fatal("leaked request to redirect destination")
	}
}

func TestMaliciousArchiveRejectedBeforeInstall(t *testing.T) {
	pub, key := keyPair(t)
	origin := "http://127.0.0.1:1234"
	c := clientFor(pub, origin)
	for _, tc := range []struct {
		name  string
		alter func([]zipItem) []zipItem
	}{
		{"traversal", func(a []zipItem) []zipItem {
			return append(a, zipItem{"Proxai.app/Contents/Resources/../../outside", 0644, "bad", nil})
		}},
		{"absolute", func(a []zipItem) []zipItem { return append(a, zipItem{"/outside", 0644, "bad", nil}) }},
		{"other root", func(a []zipItem) []zipItem { return append(a, zipItem{"other.txt", 0644, "bad", nil}) }},
		{"backslash", func(a []zipItem) []zipItem { return append(a, zipItem{resourcesPath + "/foo\\bar", 0644, "bad", nil}) }},
		{"unicode alias", func(a []zipItem) []zipItem { return append(a, zipItem{resourcesPath + "/résumé", 0644, "bad", nil}) }},
		{"duplicate", func(a []zipItem) []zipItem { return append(a, a[1]) }},
		{"case collision", func(a []zipItem) []zipItem { return append(a, zipItem{resourcesPath + "/license", 0644, "bad", nil}) }},
		{"implicit ancestor collision", func(a []zipItem) []zipItem {
			return append(a, zipItem{resourcesPath + "/Foo/a", 0644, "bad", nil}, zipItem{resourcesPath + "/foo/b", 0644, "bad", nil})
		}},
		{"wrong alias target", func(a []zipItem) []zipItem { a[5].data = "../../../evil"; return a }},
		{"link as ancestor", func(a []zipItem) []zipItem { return append(a, zipItem{macOSPath + "/clp-gui/evil", 0644, "bad", nil}) }},
		{"extra symlink", func(a []zipItem) []zipItem {
			return append(a, zipItem{resourcesPath + "/escape", os.ModeSymlink | 0755, "/etc/passwd", nil})
		}},
		{"file parent collision", func(a []zipItem) []zipItem {
			return append(a, zipItem{resourcesPath + "/LICENSE/foo", 0644, "bad", nil})
		}},
		{"FIFO", func(a []zipItem) []zipItem {
			return append(a, zipItem{resourcesPath + "/pipe", os.ModeNamedPipe | 0600, "", nil})
		}},
		{"hardlink metadata", func(a []zipItem) []zipItem {
			return append(a, zipItem{resourcesPath + "/link", 0644, "bad", []byte{0x6e, 0x75, 0, 0}})
		}},
		{"extra executable", func(a []zipItem) []zipItem { return append(a, zipItem{resourcesPath + "/bad", 0755, "bad", nil}) }},
		{"setuid", func(a []zipItem) []zipItem { a[3].mode |= os.ModeSetuid; return a }},
		{"ZIP bomb", func(a []zipItem) []zipItem {
			return append(a, zipItem{resourcesPath + "/zero", 0644, strings.Repeat("0", 2<<20), nil})
		}},
		{"missing executable", func(a []zipItem) []zipItem { return append(a[:3], a[4:]...) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := makeZIP(t, tc.alter(fixtureItems()))
			u, err := c.VerifyEnvelope(sign(t, fixtureManifest(origin, archive), key))
			if err != nil {
				t.Fatal(err)
			}
			parent := t.TempDir()
			if _, err := c.PrepareLocal(u, bytes.NewReader(archive), parent); err == nil {
				t.Fatal("accepted malicious ZIP")
			}
			if dirs, _ := os.ReadDir(parent); len(dirs) != 0 {
				t.Fatal("partial extraction retained")
			}
		})
	}
}

func TestActualArchive(t *testing.T) {
	name := os.Getenv("PROXAI_TEST_ARCHIVE")
	if name == "" {
		t.Skip("opt-in local package compatibility fixture")
	}
	archive, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	pub, key := keyPair(t)
	origin := "http://127.0.0.1:1234"
	c := clientFor(pub, origin)
	u, err := c.VerifyEnvelope(sign(t, fixtureManifest(origin, archive), key))
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.PrepareLocal(u, bytes.NewReader(archive), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cleanup()
	if runtime.GOOS == "darwin" {
		if output, err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", s.AppPath).CombinedOutput(); err != nil {
			t.Fatalf("extracted signed bundle: %v: %s", err, output)
		}
	}
	for _, expected := range []string{"Proxai.icns", "clp-awg-server-linux-arm64.gz", "clp-awg-server-linux-amd64.gz", "LICENSE"} {
		f, err := os.Open(filepath.Join(s.AppPath, "Contents/Resources", expected))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, f); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
}

func TestCentralDirectoryLimits(t *testing.T) {
	base := makeZIP(t, fixtureItems())
	pub, key := keyPair(t)
	origin := "http://127.0.0.1:1234"
	c := clientFor(pub, origin)
	for _, tc := range []struct {
		name   string
		tamper func([]byte) []byte
	}{
		{"too many declared entries", func(b []byte) []byte {
			binary.LittleEndian.PutUint16(b[len(b)-14:], MaxArchiveEntries+1)
			binary.LittleEndian.PutUint16(b[len(b)-12:], MaxArchiveEntries+1)
			return b
		}},
		{"forged count", func(b []byte) []byte {
			binary.LittleEndian.PutUint16(b[len(b)-14:], 1)
			binary.LittleEndian.PutUint16(b[len(b)-12:], 1)
			return b
		}},
		{"trailing content", func(b []byte) []byte { return append(b, 1) }},
		{"spanned archive", func(b []byte) []byte { binary.LittleEndian.PutUint16(b[len(b)-18:], 1); return b }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.tamper(bytes.Clone(base))
			u, err := c.VerifyEnvelope(sign(t, fixtureManifest(origin, b), key))
			if err != nil {
				t.Fatal(err)
			}
			parent := t.TempDir()
			if _, err = c.PrepareLocal(u, bytes.NewReader(b), parent); err == nil {
				t.Fatal("accepted invalid central directory")
			}
			if dirs, _ := os.ReadDir(parent); len(dirs) != 0 {
				t.Fatal("partial extraction retained")
			}
		})
	}
}

func TestCheckDistinguishesVerifiedIncompatibleRelease(t *testing.T) {
	pub, key := keyPair(t)
	var envelope []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(envelope)
	}))
	defer srv.Close()
	m := fixtureManifest(srv.URL, []byte("archive"))
	envelope = sign(t, m, key)
	c := clientFor(pub, srv.URL)
	c.Arch = "amd64"
	u, err := c.Check(context.Background())
	if u != nil || !errors.Is(err, ErrIncompatible) {
		t.Fatalf("incompatible check: candidate=%v err=%v", u, err)
	}
	c.CurrentVersion = m.Version
	u, err = c.Check(context.Background())
	if u != nil || err != nil {
		t.Fatalf("current version: candidate=%v err=%v", u, err)
	}
}
