//go:build darwin && cgo

package main

/*
#include <sys/acl.h>
#include <errno.h>
*/
import "C"

import (
	"errors"
	"syscall"
	"unsafe"
)

// Snapshot the extended ACL as well as POSIX metadata. Migration Assistant can
// preserve an entry for an old account even after chown fixes the numeric UID.
// This is limited to the exact app-owned descriptors in prepareStorage.
type storageACL struct{ value C.acl_t }

func readStorageACL(fd int) (storageACL, error) {
	acl, err := C.acl_get_fd_np(C.int(fd), C.ACL_TYPE_EXTENDED)
	if acl == nil {
		if err == nil || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTSUP) {
			return storageACL{}, nil
		}
		return storageACL{}, err
	}
	return storageACL{acl}, nil
}
func (a storageACL) present() bool { return a.value != nil }
func (a storageACL) close() {
	if a.value != nil {
		C.acl_free(unsafe.Pointer(a.value))
	}
}
func (a storageACL) clear(fd int) error {
	if !a.present() {
		return nil
	}
	empty, err := C.acl_init(0)
	if empty == nil {
		return err
	}
	defer C.acl_free(unsafe.Pointer(empty))
	if ret, err := C.acl_set_fd_np(C.int(fd), empty, C.ACL_TYPE_EXTENDED); ret != 0 {
		return err
	}
	return nil
}
func (a storageACL) restore(fd int) error {
	if !a.present() {
		return nil
	}
	if ret, err := C.acl_set_fd_np(C.int(fd), a.value, C.ACL_TYPE_EXTENDED); ret != 0 {
		return err
	}
	return nil
}
