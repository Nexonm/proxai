//go:build unix

package proxy

import (
	"os"
	"syscall"
)

func fileGid(fi os.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Gid)
	}
	return -1
}
