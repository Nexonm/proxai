package proxy

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

const serviceRoot = "/private/var/db/proxai-runtime"

var servicePlists = []string{"/Library/LaunchDaemons/com.nexonm.proxai.plist", "/Library/LaunchDaemons/com.proxai.plist"}

func checkServiceRoot() error {
	for _, path := range []string{"/private", "/private/var", "/private/var/db", serviceRoot} {
		if err := checkDirectory(path, 0, false); err != nil {
			return fmt.Errorf("secure service runtime: %w; run service repair", err)
		}
	}
	return nil
}

func serviceRuntime(uid int) runtimeLocation {
	return runtimeLocation{
		dir: filepath.Join(serviceRoot, "uid-"+strconv.Itoa(uid)),
		log: filepath.Join(serviceRoot, "daemon-"+strconv.Itoa(uid)+".log"),
		uid: uid, shared: true,
	}
}

// Read the configured identity from launchd's protected plist, rather than
// trusting a process-supplied JSON User field. These plists are XML written
// by this installer. Unrecognized or unsafe manifests require explicit repair.
func ReadTrustedServicePlist(path string) ([]byte, error) {
	// All supported service manifests live directly in this protected directory.
	if filepath.Dir(path) != "/Library/LaunchDaemons" {
		return nil, errors.New("unexpected service plist directory")
	}
	for _, dir := range []string{"/Library", "/Library/LaunchDaemons"} {
		if err := checkDirectory(dir, 0, false); err != nil {
			return nil, err
		}
	}
	f, err := openRegular(path, 0, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if len(data) > 1<<20 {
		return nil, errors.New("service plist too large")
	}
	return data, err
}

func installedRuntime(plists []string) (runtimeLocation, bool, error) {
	for _, path := range plists {
		_, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return runtimeLocation{}, true, err
		}
		data, err := ReadTrustedServicePlist(path)
		if err != nil {
			return runtimeLocation{}, true, err
		}
		fields, err := plistFields(bytes.NewReader(data))
		if err != nil {
			return runtimeLocation{}, true, err
		}
		u, err := user.Lookup(fields["UserName"])
		if err != nil {
			return runtimeLocation{}, true, err
		}
		uid, err := strconv.Atoi(u.Uid)
		if err != nil || uid <= 0 {
			return runtimeLocation{}, true, errors.New("invalid installed daemon account; run service repair")
		}
		r := serviceRuntime(uid)
		// Do not start a new daemon with an old plist that would reopen
		// launchd stderr in the legacy world-writable directory.
		if fields["StandardErrorPath"] != r.log || (fields["StandardOutPath"] != "" && fields["StandardOutPath"] != r.log) {
			return runtimeLocation{}, true, errors.New("installed service still uses legacy IPC/log paths; run service repair")
		}
		return r, true, nil
	}
	return runtimeLocation{}, false, nil
}

// Only top-level launchd keys matter; never mistake an environment entry or
// array member for UserName or log paths. Duplicate relevant keys fail closed.
func plistFields(r io.Reader) (map[string]string, error) {
	dec := xml.NewDecoder(r)
	depth := 0
	next := ""
	fields := map[string]string{}
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch el := token.(type) {
		case xml.StartElement:
			depth++
			if depth != 3 {
				continue
			}
			if el.Name.Local == "key" {
				var key string
				if err := dec.DecodeElement(&key, &el); err != nil {
					return nil, err
				}
				depth--
				next = ""
				if key == "UserName" || key == "StandardErrorPath" || key == "StandardOutPath" {
					next = key
				}
			} else if next != "" {
				if _, ok := fields[next]; ok || el.Name.Local != "string" {
					return nil, fmt.Errorf("invalid or duplicate %s in launchd plist", next)
				}
				var val string
				if err := dec.DecodeElement(&val, &el); err != nil {
					return nil, err
				}
				depth--
				fields[next] = val
				next = ""
			}
		case xml.EndElement:
			depth--
		}
	}
	if fields["UserName"] == "" {
		return nil, errors.New("missing UserName in launchd plist; run service repair")
	}
	return fields, nil
}

func defaultRuntime() (runtimeLocation, error) {
	for _, path := range []string{"/Library", "/Library/LaunchDaemons"} {
		if err := checkDirectory(path, 0, false); err != nil {
			return runtimeLocation{}, err
		}
	}
	r, installed, err := installedRuntime(servicePlists)
	if installed || err != nil {
		return r, err
	}
	return privateRuntime(os.Geteuid())
}

func privateRuntime(uid int) (runtimeLocation, error) {
	// A foreign-owned precreated directory is refused, not repaired.
	if err := checkDirectory("/private/tmp", 0, true); err != nil {
		return runtimeLocation{}, err
	}
	dir := "/private/tmp/proxai-user-" + strconv.Itoa(uid)
	return runtimeLocation{dir: dir, log: filepath.Join(dir, "daemon.log"), uid: uid}, nil
}

func NewPrivateClient(uid int) *Client {
	return newClient(func() (runtimeLocation, error) { return privateRuntime(uid) }, 0)
}

// ServiceIPCNeedsRepair is deliberately independent of the legacy socket.
// A missing new namespace is a prompt for an explicit administrator repair.
func ServiceIPCNeedsRepair() bool {
	if os.Getenv("CLP_RUNTIME_DIR") != "" {
		return false
	}
	r, installed, err := installedRuntime(servicePlists)
	return installed && (err != nil || r.verifySocket() != nil)
}

// The installer provisions only root-protected directory entries. It never
// follows an old runtime path, changes an existing entry's owner, or removes
// an unsafe directory; those conditions must be resolved by an administrator.
func PrepareServiceRuntime(uid, gid int) (string, error) {
	if os.Geteuid() != 0 || uid <= 0 {
		return "", errors.New("service runtime preparation requires root and a non-root daemon user")
	}
	for _, path := range []string{"/private", "/private/var", "/private/var/db"} {
		if err := checkDirectory(path, 0, false); err != nil {
			return "", err
		}
	}
	if err := os.Mkdir(serviceRoot, 0755); err == nil {
		if err = os.Chmod(serviceRoot, 0755); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if err := checkServiceRoot(); err != nil {
		return "", err
	}
	r := serviceRuntime(uid)
	if err := createServiceEntry(r.dir, uid, gid, true); err != nil {
		return "", err
	}
	if err := createServiceEntry(r.log, uid, gid, false); err != nil {
		return "", err
	}
	return r.log, nil
}

// Only just-created inodes are chowned. The root-owned parent prevents other
// users from substituting entries. Existing paths are checked, never fixed.
func createServiceEntry(path string, uid, gid int, directory bool) error {
	created := false
	if directory {
		err := os.Mkdir(path, 0700)
		if err == nil {
			created = true
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
	} else {
		fd, err := unix.Open(path, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err == nil {
			created = true
			unix.Close(fd)
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if created {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
		if directory {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Open(path, flags, 0)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		perm := uint32(0644)
		if directory {
			perm = 0755
		}
		if err := unix.Fchmod(fd, perm); err != nil {
			return err
		}
		if err := unix.Fchown(fd, uid, gid); err != nil {
			return err
		}
	}
	if directory {
		return checkDirectory(path, uid, false)
	}
	f, err := openRegular(path, uid, unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// A dedicated root-protected log also for a previous launchd job on rollback.
func PrepareRollbackLog(uid, gid int) (string, error) {
	if os.Geteuid() != 0 {
		return "", errors.New("rollback log requires root")
	}
	if err := checkServiceRoot(); err != nil {
		return "", err
	}
	path := filepath.Join(serviceRoot, "rollback-"+strconv.Itoa(uid)+".log")
	if uid > 0 {
		return PrepareServiceRuntime(uid, gid)
	}
	return path, createServiceEntry(path, uid, gid, false)
}

// The readiness request pins the peer to launchd's actual PID and configured
// UID. It cannot be redirected by CLP_RUNTIME_DIR or a JSON status claim.
func NewServiceClient(uid, pid int) *Client {
	r := serviceRuntime(uid)
	return newClient(func() (runtimeLocation, error) { return r, nil }, pid)
}
