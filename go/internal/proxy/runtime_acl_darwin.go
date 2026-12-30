//go:build darwin && cgo

package proxy

/*
#include <sys/acl.h>
#include <fcntl.h>
#include <unistd.h>
#include <errno.h>
#include <stdlib.h>
static int has_acl_fd(int fd) {
    acl_t acl = acl_get_fd_np(fd, ACL_TYPE_EXTENDED);
    int saved = errno;
    if (!acl) return (saved == ENOENT || saved == ENOTSUP) ? 0 : -saved;
    acl_entry_t e;
    int result = acl_get_entry(acl, ACL_FIRST_ENTRY, &e);
    saved = errno;
    acl_free(acl);
    return result == 0 ? 1 : (saved == EINVAL ? 0 : -saved);
}
static int has_acl(const char *path) {
    int fd = open(path, O_RDONLY | O_NOFOLLOW | O_DIRECTORY | O_CLOEXEC);
    if (fd < 0) return -errno;
    int result = has_acl_fd(fd);
    close(fd);
    return result;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

func checkDirectoryACL(path string) error {
	c := C.CString(path)
	defer C.free(unsafe.Pointer(c))
	if result := C.has_acl(c); result != 0 {
		return fmt.Errorf("IPC directory %s has an ACL or its ACL could not be verified (%d)", path, int(result))
	}
	return nil
}

func checkFileACL(fd uintptr) error {
	if n := C.has_acl_fd(C.int(fd)); n != 0 {
		return fmt.Errorf("IPC file ACL could not be trusted (%d)", int(n))
	}
	return nil
}
