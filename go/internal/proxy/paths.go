package proxy

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// SharedConfigPath is routes.json for every user of the Mac. It sits outside
// the .app so rebuilding the app keeps it.
func SharedConfigPath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("ProgramData"), "proxai", "routes.json")
	}
	return "/Library/Application Support/proxai/routes.json"
}

// ConfigPath uses CLP_CONFIG when set, otherwise the shared Proxai config.
func ConfigPath() string {
	if p := os.Getenv("CLP_CONFIG"); p != "" {
		return p
	}
	return SharedConfigPath()
}

// CheckConfigStorage checks the same temp-file operation used by WriteConfig
// without changing the existing configuration. The daemon reports this at
// startup, rather than discovering it while saving a newly added server.
func CheckConfigStorage(path string) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	fi, statErr := os.Stat(path)
	if statErr == nil {
		// Creating a temporary file does not prove that the current target
		// can be replaced. On macOS its own ACL or flags may deny deletion.
		if err := checkReplaceAccess(path); err != nil {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".routes-check-*.json")
	if err != nil {
		return err
	}
	name := f.Name()
	// Verify the same group/mode preservation as a real config save.
	if fi != nil {
		if gid := fileGid(fi); gid >= 0 {
			err = os.Chown(name, -1, gid)
		}
		if err == nil {
			err = os.Chmod(name, fi.Mode().Perm())
		}
	}
	return errors.Join(err, f.Close(), os.Remove(name))
}

// checkPrivateStorage verifies existing private directories without
// creating a key or profile. A missing AWG directory is normal.
func checkPrivateStorage(dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".access-check-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

// UserSupportDir is the independent per-user Proxai data directory.
func UserSupportDir() string {
	base, _ := os.UserConfigDir()
	return filepath.Join(base, "proxai")
}
