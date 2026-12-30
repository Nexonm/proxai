//go:build darwin

// Package desktop opens apps through the proxy: the catalog of AI apps,
// browsers and terminal tools, their install commands, Dock launchers and the
// clp command line tool links.
package desktop

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"

	"proxai/internal/proxy"
)

// bootstrap routes Node's fetch (undici) through the proxy: Chromium flags
// only cover the renderer, the main process ignores them.
//
//go:embed bootstrap-fetch-proxy.cjs
var bootstrap []byte

// supportDir is the user's ~/Library/Application Support/proxai.
func supportDir() string {
	return proxy.UserSupportDir()
}

// bootstrapPath writes the bootstrap to the user's Application Support, where
// NODE_OPTIONS --require can load it, and returns its path.
func bootstrapPath() (string, error) {
	path := filepath.Join(supportDir(), "bootstrap-fetch-proxy.cjs")
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, bootstrap) {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, bootstrap, 0o644)
}

// ToolLinks put the CLI on every user's PATH, like VS Code's `code`.
var ToolLinks = []string{"/usr/local/bin/proxai", "/usr/local/bin/prx"}

// ToolInstalled reports whether every link points at cli.
func ToolInstalled(cli string) bool {
	for _, l := range ToolLinks {
		if target, err := filepath.EvalSymlinks(l); err != nil || target != cli {
			return false
		}
	}
	return true
}

// InstallTool links ToolLinks to cli. Needs root: /usr/local/bin is root's.
func InstallTool(cli string) error {
	if err := os.MkdirAll(filepath.Dir(ToolLinks[0]), 0o755); err != nil {
		return err
	}
	for _, l := range ToolLinks {
		if fi, err := os.Lstat(l); err == nil && fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s is a file, not a link: remove it first", l)
		}
		os.Remove(l)
		if err := os.Symlink(cli, l); err != nil {
			return err
		}
	}
	return nil
}

// UninstallTool removes the links, leaving anything that is not a link alone.
func UninstallTool() error {
	for _, l := range ToolLinks {
		if fi, err := os.Lstat(l); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(l); err != nil {
				return err
			}
		}
	}
	return nil
}
