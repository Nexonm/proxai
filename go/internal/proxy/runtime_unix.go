//go:build unix

package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type runtimeLocation struct {
	dir, log string
	uid      int
	shared   bool
}

func (r runtimeLocation) socket() string { return filepath.Join(r.dir, "api.sock") }

// Directory names are checked before any access; the production parent is
// either root-controlled or a root-owned sticky temporary directory.
func checkDirectory(path string, uid int, sticky bool) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fileUID(fi) != uid || (!sticky && fi.Mode().Perm()&0022 != 0) || (sticky && fi.Mode()&os.ModeSticky == 0) {
		return fmt.Errorf("unsafe IPC directory %s: unexpected type, owner or permissions", path)
	}
	return checkDirectoryACL(path)
}

func fileUID(fi os.FileInfo) int {
	return int(fi.Sys().(*syscall.Stat_t).Uid)
}

func checkedRegular(f *os.File, uid int) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fileUID(fi) != uid || fi.Sys().(*syscall.Stat_t).Nlink != 1 || fi.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("unsafe IPC file %s: unexpected type, owner, links or permissions", f.Name())
	}
	return checkFileACL(f.Fd())
}

// Open by descriptor with O_NOFOLLOW; never follow a migrated symlink or
// block on a FIFO. Refuse hard links and files writable by other users.
func openRegular(path string, uid, flags int, perm uint32) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, perm)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err := checkedRegular(f, uid); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (r runtimeLocation) validate() error {
	if r.shared {
		if err := checkServiceRoot(); err != nil {
			return err
		}
	}
	return checkDirectory(r.dir, r.uid, false)
}

// Install never creates a service directory from an unprivileged process.
// Isolated foreground daemons and tests may create only their own directory.
func (r runtimeLocation) ensure() error {
	if r.uid != os.Geteuid() {
		return errors.New("IPC runtime belongs to a different account; use the installed service or repair it")
	}
	if !r.shared {
		if err := os.MkdirAll(r.dir, 0700); err != nil {
			return err
		}
	}
	return r.validate()
}

func currentRuntime() (runtimeLocation, error) {
	if d := os.Getenv("CLP_RUNTIME_DIR"); d != "" {
		if !filepath.IsAbs(d) {
			return runtimeLocation{}, errors.New("CLP_RUNTIME_DIR must be absolute")
		}
		return runtimeLocation{dir: d, log: filepath.Join(d, "daemon.log"), uid: os.Geteuid()}, nil
	}
	return defaultRuntime()
}

func SocketPath() string {
	r, _ := currentRuntime()
	if r.dir == "" {
		return ""
	}
	return r.socket()
}
func LogPath() string { r, _ := currentRuntime(); return r.log }

// CheckRuntime permits a missing private directory but never falls back from
// an installed service whose IPC namespace is missing or unsafe.
func CheckRuntime() error {
	r, err := currentRuntime()
	if err != nil {
		return err
	}
	if err := r.validate(); err != nil {
		if !r.shared && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := r.verifySocket(); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func OpenLog(write bool) (*os.File, error) {
	r, err := currentRuntime()
	if err != nil {
		return nil, err
	}
	flags := unix.O_RDONLY
	if write {
		if err := r.ensure(); err != nil {
			return nil, err
		}
		if r.shared {
			return nil, errors.New("launchd owns the installed service's log destination")
		}
		flags = unix.O_WRONLY | unix.O_APPEND | unix.O_CREAT
	} else if err := r.validate(); err != nil {
		return nil, err
	}
	return openRegular(r.log, r.uid, flags, 0600)
}

func ReadMode() string {
	r, err := currentRuntime()
	if err != nil || r.validate() != nil {
		return "down"
	}
	f, err := openRegular(filepath.Join(r.dir, "mode"), r.uid, unix.O_RDONLY, 0)
	if err != nil {
		if !r.shared && errors.Is(err, os.ErrNotExist) {
			return "auto"
		}
		return "down"
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	mode := strings.TrimSpace(string(buf[:n]))
	if mode == "auto" || mode == "down" || PinnedRoute(mode) != "" {
		return mode
	}
	return "down"
}

func WriteMode(mode string) error {
	r, err := currentRuntime()
	if err != nil {
		return err
	}
	if err = r.ensure(); err != nil {
		return err
	}
	f, err := os.CreateTemp(r.dir, ".mode-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(mode + "\n")
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(r.dir, "mode"))
}

func (r runtimeLocation) verifySocket() error {
	if err := r.validate(); err != nil {
		return err
	}
	fi, err := os.Lstat(r.socket())
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 || fileUID(fi) != r.uid {
		return errors.New("unsafe IPC socket: unexpected type or owner")
	}
	return nil
}

func (r runtimeLocation) dial(ctx context.Context, expectedPID int) (net.Conn, error) {
	if err := r.verifySocket(); err != nil {
		return nil, err
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", r.socket())
	if err != nil {
		return nil, err
	}
	uid, pid, err := peerIdentity(c)
	if err != nil || uid != r.uid || (expectedPID > 0 && pid != expectedPID) {
		c.Close()
		return nil, errors.Join(err, errors.New("IPC peer identity does not match the expected service"))
	}
	return c, nil
}

// An advisory lock held for the daemon lifetime eliminates races between
// two new daemons cleaning a stale socket. Never remove a non-socket entry.
func listenRuntime(r runtimeLocation) (net.Listener, func(), error) {
	if err := r.ensure(); err != nil {
		return nil, nil, err
	}
	lock, err := openRegular(filepath.Join(r.dir, "daemon.lock"), r.uid, unix.O_CREAT|unix.O_RDWR, 0600)
	if err != nil {
		return nil, nil, err
	}
	release := func() { lock.Close() }
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		release()
		return nil, nil, fmt.Errorf("another Proxai daemon owns the runtime: %w", err)
	}
	if err = r.verifySocket(); err == nil {
		// If a non-cooperating daemon still owns the endpoint, leave it alone.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		conn, dialErr := r.dial(ctx, 0)
		cancel()
		if dialErr == nil {
			conn.Close()
			release()
			return nil, nil, errors.New("another Proxai daemon answers on the socket")
		}
		// Only ECONNREFUSED proves that a socket is stale.
		if !errors.Is(dialErr, unix.ECONNREFUSED) {
			release()
			return nil, nil, dialErr
		}
		err = os.Remove(r.socket())
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: r.socket(), Net: "unix"})
	if err != nil {
		release()
		return nil, nil, err
	}
	perm := os.FileMode(0600)
	if r.shared {
		perm = 0666
	}
	if err = os.Chmod(r.socket(), perm); err != nil {
		ln.Close()
		release()
		return nil, nil, err
	}
	return ln, release, nil
}
