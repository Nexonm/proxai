// proxai-release-sign creates signed update metadata from local, final ZIPs.
// This tool is for release maintainers; it is not included in Proxai.app.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"debug/macho"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"proxai/internal/updater"
)

func readKey(path string) (ed25519.PrivateKey, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 {
		return nil, errors.New("signing key must be a private regular file (0600)")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected a PKCS#8 Ed25519 PEM key")
	}
	defer clear(block.Bytes)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok || !bytes.Equal(key.Public().(ed25519.PublicKey), updater.ReleasePublicKey()) {
		return nil, errors.New("private key does not match the pinned release public key")
	}
	return key, nil
}

func artifact(path, version, arch, minimum string) (updater.Artifact, error) {
	var a updater.Artifact
	name := fmt.Sprintf("Proxai-%s-macOS-%s.zip", version, arch)
	if filepath.Base(path) != name {
		return a, fmt.Errorf("expected artifact filename %s", name)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return a, err
	}
	if !fi.Mode().IsRegular() || fi.Size() <= 0 {
		return a, errors.New("artifact must be a non-empty regular ZIP")
	}
	f, err := os.Open(path)
	if err != nil {
		return a, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return a, err
	}
	if n != fi.Size() {
		return a, errors.New("artifact changed while hashing")
	}
	return updater.Artifact{Arch: arch, MinMacOS: minimum, Size: n, SHA256: hex.EncodeToString(h.Sum(nil)),
		URL: "https://proxai.nexonm.space/updates/releases/" + version + "/" + name}, nil
}

// validateArtifact checks the exact ZIP that was signed before writing any feed.
func validateArtifact(c *updater.Client, data []byte, path string) error {
	u, err := c.VerifyEnvelope(data)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	stage, err := c.PrepareLocal(u, f, "")
	if err != nil {
		return err
	}
	defer stage.Cleanup()
	for _, field := range []struct{ key, want string }{
		{"CFBundleIdentifier", "com.nexonm.proxai.gui"}, {"CFBundleShortVersionString", u.Manifest.Version}, {"CFBundleVersion", u.Manifest.Version}, {"CFBundleExecutable", "Proxai-gui"},
	} {
		out, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :"+field.key, filepath.Join(stage.AppPath, "Contents/Info.plist")).Output()
		if err != nil || strings.TrimSpace(string(out)) != field.want {
			return fmt.Errorf("bundle %s does not match signed manifest", field.key)
		}
	}
	min, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :LSMinimumSystemVersion", filepath.Join(stage.AppPath, "Contents/Info.plist")).Output()
	if err != nil {
		return errors.New("bundle minimum macOS version is missing")
	}
	normalize := func(s string) string {
		if strings.Count(s, ".") == 1 {
			return s + ".0"
		}
		return s
	}
	cmp, err := updater.CompareVersions(normalize(strings.TrimSpace(string(min))), normalize(u.Artifact.MinMacOS))
	if err != nil || cmp != 0 {
		return errors.New("bundle minimum macOS does not match signed manifest")
	}
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", stage.AppPath).CombinedOutput(); err != nil {
		return fmt.Errorf("invalid app code signature: %w: %s", err, out)
	}
	for _, name := range []string{"Proxai-gui", "Proxai-service"} {
		if err := validateArchitecture(filepath.Join(stage.AppPath, "Contents/MacOS", name), u.Artifact.Arch); err != nil {
			return fmt.Errorf("%s architecture mismatch: %w", name, err)
		}
	}
	return nil
}

func validateArchitecture(path, arch string) error {
	var want macho.Cpu
	switch arch {
	case "arm64":
		want = macho.CpuArm64
	case "amd64":
		want = macho.CpuAmd64
	default:
		return errors.New("unsupported architecture")
	}
	file, err := macho.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if file.Cpu != want {
		return fmt.Errorf("expected %s, got %s", want, file.Cpu)
	}
	return nil
}

func run() error {
	var keyPath, version, arm, intel, notesPath, output, minimum string
	var validDays int
	flag.StringVar(&keyPath, "key", "", "local signing key (PKCS#8 PEM)")
	flag.StringVar(&version, "version", "", "release version (X.Y.Z)")
	flag.StringVar(&arm, "arm64", "", "Apple silicon final ZIP")
	flag.StringVar(&intel, "amd64", "", "Intel final ZIP")
	flag.StringVar(&minimum, "min-macos", "13.0", "minimum macOS version")
	flag.StringVar(&notesPath, "notes", "", "plain text release notes")
	flag.StringVar(&output, "out", "stable.json", "signed output file")
	flag.IntVar(&validDays, "valid-days", 30, "metadata validity in days")
	flag.Parse()
	if keyPath == "" || version == "" || notesPath == "" || (arm == "" && intel == "") || validDays < 1 || validDays > 30 || flag.NArg() != 0 {
		return errors.New("use -key, -version, -notes, and at least one of -arm64/-amd64; -valid-days 1..30")
	}
	key, err := readKey(keyPath)
	if err != nil {
		return err
	}
	defer clear(key)
	notes, err := os.ReadFile(notesPath)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Second)
	m := updater.Manifest{Schema: 1, Channel: "stable", Version: version, Notes: string(notes),
		PublishedAt: now.Format(time.RFC3339), ExpiresAt: now.AddDate(0, 0, validDays).Format(time.RFC3339)}
	for _, v := range []struct{ arch, path string }{{"arm64", arm}, {"amd64", intel}} {
		if v.path == "" {
			continue
		}
		a, err := artifact(v.path, version, v.arch, minimum)
		if err != nil {
			return err
		}
		m.Artifacts = append(m.Artifacts, a)
	}
	data, err := updater.SignManifest(m, key)
	if err != nil {
		return err
	}
	// Verify the exact bytes with the same validator used by app and helper.
	for _, a := range m.Artifacts {
		c := updater.ProductionClient("0.0.0", a.Arch, minimum)
		path := arm
		if a.Arch == "amd64" {
			path = intel
		}
		if err := validateArtifact(c, data, path); err != nil {
			return fmt.Errorf("signed manifest or ZIP failed verification: %w", err)
		}
	}
	f, err := os.CreateTemp(filepath.Dir(output), ".proxai-manifest-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0644)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), output); err != nil {
		return err
	}
	fmt.Printf("Signed %s for %d architecture(s): %s\n", version, len(m.Artifacts), output)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
