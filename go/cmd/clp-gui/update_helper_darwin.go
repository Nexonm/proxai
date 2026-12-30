package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"proxai/internal/updater"
)

func trustedUpdateHelper() bool {
	for _, p := range []string{"/Library", filepath.Dir(updater.HelperPath)} {
		i, e := os.Lstat(p)
		if e != nil || !i.IsDir() || i.Mode().Perm()&0022 != 0 || i.Sys().(*syscall.Stat_t).Uid != 0 || hasUnexpectedACL(p) {
			return false
		}
	}
	i, e := os.Lstat(updater.HelperPath)
	return e == nil && i.Mode().IsRegular() && i.Mode().Perm()&0022 == 0 && i.Mode().Perm()&0111 != 0 && i.Sys().(*syscall.Stat_t).Uid == 0 && i.Sys().(*syscall.Stat_t).Nlink == 1 && !hasUnexpectedACL(updater.HelperPath)
}

func hasUnexpectedACL(path string) bool {
	out, err := exec.Command("/bin/ls", "-lde", path).Output()
	return err != nil || len(bytes.Split(bytes.TrimSpace(out), []byte("\n"))) != 1
}
