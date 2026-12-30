package proxy

import (
	"os"

	"golang.org/x/sys/unix"
)

// Darwin access(2) supports the extended _DELETE_OK mode in sys/unistd.h.
// This checks the destination without deleting it or changing its ACL.
const deleteOK = 1 << 12

func checkReplaceAccess(path string) error {
	if err := unix.Access(path, deleteOK); err != nil {
		return &os.PathError{Op: "replace", Path: path, Err: err}
	}
	return nil
}
