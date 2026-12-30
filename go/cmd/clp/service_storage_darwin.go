package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"proxai/internal/proxy"
)

// Storage repair is restricted to the known Proxai directory and files. Open
// descriptors (not path-based chown) prevent a copied symlink from changing
// permissions on another file. Keep original metadata for installation rollback.
type storageEntry struct {
	file    *os.File
	old     unix.Stat_t
	mode    uint32
	changed bool
	acl     storageACL
}

type storageRepair struct {
	entries                    []storageEntry
	parent                     *os.File
	createdRoot, createdConfig bool
	rootName                   string
}

func openStorageAt(parent *os.File, name string, directory bool) (*os.File, unix.Stat_t, error) {
	var st unix.Stat_t
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	if directory {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat(int(parent.Fd()), name, flags, 0)
	if err != nil {
		return nil, st, err
	}
	f := os.NewFile(uintptr(fd), name)
	if err = unix.Fstat(fd, &st); err != nil {
		f.Close()
		return nil, st, err
	}
	if directory && st.Mode&unix.S_IFMT != unix.S_IFDIR || !directory && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1) {
		f.Close()
		return nil, st, fmt.Errorf("unsafe storage entry %s (expected an ordinary %s)", name, map[bool]string{true: "directory", false: "file"}[directory])
	}
	return f, st, nil
}

func (r *storageRepair) add(parent *os.File, name string, directory bool, mode uint32, optional bool) (*os.File, error) {
	f, st, err := openStorageAt(parent, name, directory)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Proxai storage %s: %w", name, err)
	}
	acl, err := readStorageACL(int(f.Fd()))
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("ACL of %s: %w", name, err)
	}
	r.entries = append(r.entries, storageEntry{file: f, old: st, mode: mode, acl: acl})
	return f, nil
}

// prepareStorage validates every known path and the existing config before
// changing any metadata. New installs create an empty config, never replace one.
func prepareStorage(path string, uid, gid int) (cfg *proxy.Config, repair *storageRepair, err error) {
	if uid == 0 {
		return nil, nil, errors.New("Proxai service must not run as root")
	}
	root := filepath.Dir(path)
	parent, err := os.Open(filepath.Dir(root))
	if err != nil {
		return nil, nil, err
	}
	r := &storageRepair{parent: parent, rootName: filepath.Base(root)}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.finish(false))
		}
	}()
	dir, err := r.add(parent, r.rootName, true, 0755, true)
	if err != nil {
		return nil, nil, err
	}
	if dir == nil {
		if err = unix.Mkdirat(int(parent.Fd()), r.rootName, 0700); err != nil {
			return nil, nil, err
		}
		r.createdRoot = true
		dir, err = r.add(parent, r.rootName, true, 0755, false)
		if err != nil {
			return nil, nil, err
		}
	}
	file, err := r.add(dir, "routes.json", false, 0644, true)
	if err != nil {
		return nil, nil, err
	}
	if file == nil {
		cfg = proxy.EmptyConfig()
		data, e := json.MarshalIndent(cfg, "", "  ")
		if e != nil {
			return nil, nil, e
		}
		fd, e := unix.Openat(int(dir.Fd()), "routes.json", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if e != nil {
			return nil, nil, e
		}
		r.createdConfig = true
		f := os.NewFile(uintptr(fd), "routes.json")
		_, e = f.Write(append(data, '\n'))
		e = errors.Join(e, f.Close())
		if e != nil {
			return nil, nil, e
		}
		file, err = r.add(dir, "routes.json", false, 0644, false)
		if err != nil {
			return nil, nil, err
		}
	} else {
		data, e := io.ReadAll(file)
		if e != nil {
			return nil, nil, e
		}
		cfg, e = proxy.ParseConfig(data)
		if e != nil {
			return nil, nil, fmt.Errorf("routes.json: %w", e)
		}
	}
	sshDir, err := r.add(dir, "ssh", true, 0700, true)
	if err != nil {
		return nil, nil, err
	}
	if sshDir != nil {
		for _, name := range []string{"id_ed25519", "id_ed25519.pub"} {
			mode := uint32(0600)
			if strings.HasSuffix(name, ".pub") {
				mode = 0644
			}
			if _, err = r.add(sshDir, name, false, mode, true); err != nil {
				return nil, nil, err
			}
		}
		awg, err := r.add(sshDir, "awg", true, 0700, true)
		if err != nil {
			return nil, nil, err
		}
		if awg != nil {
			names, e := awg.Readdirnames(-1)
			if e != nil {
				return nil, nil, e
			}
			for _, name := range names {
				base, ok := strings.CutSuffix(name, ".conf")
				if !ok || proxy.ValidServerName(base) != nil {
					continue
				}
				if _, err = r.add(awg, name, false, 0600, false); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	// Change only app-owned paths. Shared config stays readable by other local
	// users, but only the daemon can replace it; private state stays private.
	for i := range r.entries {
		e := &r.entries[i]
		fd := int(e.file.Fd())
		if int(e.old.Uid) == uid && int(e.old.Gid) == gid && uint32(e.old.Mode)&07777 == e.mode && !e.acl.present() {
			continue
		}
		e.changed = true
		if err = e.acl.clear(fd); err != nil {
			return nil, nil, fmt.Errorf("ACL of %s: %w", e.file.Name(), err)
		}
		if err = unix.Fchown(fd, uid, gid); err != nil {
			return nil, nil, fmt.Errorf("owner of %s: %w", e.file.Name(), err)
		}
		if err = unix.Fchmod(fd, e.mode); err != nil {
			return nil, nil, fmt.Errorf("permissions of %s: %w", e.file.Name(), err)
		}
	}
	return cfg, r, nil
}

func (r *storageRepair) finish(success bool) error {
	var result error
	if !success {
		for i := len(r.entries) - 1; i >= 0; i-- {
			e := r.entries[i]
			if !e.changed {
				continue
			}
			fd := int(e.file.Fd())
			result = errors.Join(result, unix.Fchown(fd, int(e.old.Uid), int(e.old.Gid)), unix.Fchmod(fd, uint32(e.old.Mode)&07777), e.acl.restore(fd))
		}
		if r.createdConfig && len(r.entries) > 0 {
			result = errors.Join(result, unix.Unlinkat(int(r.entries[0].file.Fd()), "routes.json", 0))
		}
	}
	for _, e := range r.entries {
		e.acl.close()
		result = errors.Join(result, e.file.Close())
	}
	if !success && r.createdRoot {
		result = errors.Join(result, unix.Unlinkat(int(r.parent.Fd()), r.rootName, unix.AT_REMOVEDIR))
	}
	return errors.Join(result, r.parent.Close())
}
