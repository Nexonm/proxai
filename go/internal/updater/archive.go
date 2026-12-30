package updater

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	MaxExtractedBytes = 512 << 20
	MaxArchiveEntries = 1024
	maxEntryBytes     = 256 << 20
	maxPathBytes      = 1024
	maxCompression    = 128
	appPath           = "Proxai.app"
	contents          = appPath + "/Contents"
	macOSPath         = contents + "/MacOS"
	resourcesPath     = contents + "/Resources"
	signaturePath     = contents + "/_CodeSignature"
)

var allowedLinks = map[string]string{
	macOSPath + "/clp-gui": "Proxai-gui",
	macOSPath + "/proxai":  "Proxai-service",
}

var expectedExecutables = map[string]bool{
	macOSPath + "/Proxai-gui":     true,
	macOSPath + "/Proxai-service": true,
}

type archiveEntry struct {
	file *zip.File
	name string
	mode os.FileMode
	link string
}

func safeArchiveName(raw string) (string, bool, error) {
	dir := strings.HasSuffix(raw, "/")
	name := strings.TrimSuffix(raw, "/")
	if name == "" || len(name) > maxPathBytes || strings.HasPrefix(name, "/") || path.Clean(name) != name {
		return "", false, errors.New("noncanonical ZIP entry path")
	}
	// The actual bundle uses ASCII filenames. This also prevents Unicode
	// normalization/casefold aliases on a case-insensitive macOS filesystem.
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return "", false, errors.New("unsafe ZIP entry path component")
		}
		for _, c := range part {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-+@", c)) {
				return "", false, errors.New("unsupported character in ZIP entry path")
			}
		}
	}
	return name, dir, nil
}

// Only the specific macOS app layout is accepted. Its two legacy executable
// aliases are the only symlinks. Unknown additional real nonexecutable
// resources may be delivered and are still covered by the signed archive.
func validateLayout(name string, mode os.FileMode) error {
	switch mode.Type() {
	case os.ModeDir:
		if name == appPath || name == contents || name == macOSPath || name == resourcesPath || name == signaturePath || strings.HasPrefix(name, resourcesPath+"/") {
			return nil
		}
	case os.ModeSymlink:
		if _, ok := allowedLinks[name]; ok {
			return nil
		}
	case 0:
		if name == contents+"/Info.plist" || name == signaturePath+"/CodeResources" || expectedExecutables[name] || strings.HasPrefix(name, resourcesPath+"/") {
			if expectedExecutables[name] != (mode.Perm()&0100 != 0) || !expectedExecutables[name] && mode.Perm()&0111 != 0 {
				return errors.New("unexpected executable permissions in ZIP entry")
			}
			return nil
		}
	}
	return errors.New("unsupported ZIP entry type or bundle layout")
}

// ZIP extra fields can otherwise encode Unix links, special files, alternate
// names or ownership. This bundle only needs timestamp-only metadata; reject
// any other form instead of interpreting it with an external extractor.
func checkExtraFields(data []byte) error {
	seen := map[uint16]bool{}
	for len(data) != 0 {
		if len(data) < 4 {
			return errors.New("malformed ZIP extra field")
		}
		id, n := binary.LittleEndian.Uint16(data[:2]), int(binary.LittleEndian.Uint16(data[2:4]))
		data = data[4:]
		if n > len(data) || seen[id] {
			return errors.New("malformed or duplicate ZIP extra field")
		}
		seen[id] = true
		switch id {
		case 0x5855: // old Unix atime/mtime, optional UID/GID; ditto emits 8 bytes
			if n != 8 && n != 12 {
				return errors.New("unexpected ZIP Unix metadata")
			}
		case 0x5455: // extended timestamp; central-directory entry may store only mtime
			if n != 5 && n != 9 && n != 13 || data[0]&^7 != 0 {
				return errors.New("unexpected ZIP timestamp metadata")
			}
		default:
			return fmt.Errorf("unsupported ZIP extra field 0x%04x", id)
		}
		data = data[n:]
	}
	return nil
}

func preflightArchive(files []*zip.File) ([]archiveEntry, error) {
	if len(files) == 0 || len(files) > MaxArchiveEntries {
		return nil, errors.New("ZIP entry count outside supported bounds")
	}
	entries := make([]archiveEntry, 0, len(files))
	seen := make(map[string]os.FileMode, len(files))
	spellings := make(map[string]string, len(files))
	var total uint64
	for _, f := range files {
		name, dir, err := safeArchiveName(f.Name)
		if err != nil {
			return nil, err
		}
		if _, exists := seen[name]; exists {
			return nil, fmt.Errorf("duplicate ZIP entry %q", name)
		}
		// Check aliases for implicit parents too: Resources/Foo/a and
		// Resources/foo/b are a collision even without directory entries.
		for p := name; p != "."; p = path.Dir(p) {
			lower := strings.ToLower(p)
			if old, exists := spellings[lower]; exists && old != p {
				return nil, fmt.Errorf("case-insensitive ZIP path collision %q", p)
			}
			spellings[lower] = p
		}
		if f.CreatorVersion>>8 != 3 || (f.Method != zip.Store && f.Method != zip.Deflate) || f.Flags&1 != 0 {
			return nil, errors.New("unsupported ZIP creator, compression or encryption")
		}
		if err := checkExtraFields(f.Extra); err != nil {
			return nil, err
		}
		mode := f.Mode()
		// zip.FileHeader.Mode supplements its raw Unix mode with a slash-based
		// directory flag; verify the raw entry type too, so a special file
		// disguised with a trailing slash can never be accepted.
		rawType := (f.ExternalAttrs >> 16) & 0170000
		expectedType := uint32(0100000)
		if mode.Type() == os.ModeDir {
			expectedType = 0040000
		} else if mode.Type() == os.ModeSymlink {
			expectedType = 0120000
		}
		if rawType != expectedType || dir != mode.IsDir() || mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || mode.Perm()&0022 != 0 {
			return nil, errors.New("unsafe ZIP file mode")
		}
		if err := validateLayout(name, mode); err != nil {
			return nil, fmt.Errorf("%q: %w", name, err)
		}
		if f.UncompressedSize64 > maxEntryBytes || f.UncompressedSize64 > MaxExtractedBytes-total || f.CompressedSize64 > MaxArchiveBytes {
			return nil, errors.New("ZIP uncompressed size exceeds limits")
		}
		total += f.UncompressedSize64
		if f.UncompressedSize64 > 1<<20 && (f.CompressedSize64 == 0 || f.UncompressedSize64 > f.CompressedSize64*maxCompression) {
			return nil, errors.New("suspicious ZIP compression ratio")
		}
		e := archiveEntry{file: f, name: name, mode: mode}
		if dir && (f.UncompressedSize64 != 0 || f.CompressedSize64 != 0 || f.CRC32 != 0) {
			return nil, errors.New("directory ZIP entry contains data")
		}
		if mode.Type() == os.ModeSymlink {
			target := allowedLinks[name]
			if f.UncompressedSize64 != uint64(len(target)) {
				return nil, errors.New("ZIP link target length mismatch")
			}
			r, err := f.Open()
			if err != nil {
				return nil, err
			}
			b, readErr := io.ReadAll(io.LimitReader(r, int64(len(target))+1))
			if err := errors.Join(readErr, r.Close()); err != nil || string(b) != target {
				return nil, errors.New("ZIP link target is not the expected executable alias")
			}
			e.link = target
		}
		entries = append(entries, e)
		seen[name] = mode
	}
	for name := range seen {
		for p := path.Dir(name); p != "."; p = path.Dir(p) {
			if mode, ok := seen[p]; ok && !mode.IsDir() {
				return nil, errors.New("ZIP entry has a non-directory ancestor")
			}
		}
	}
	// Required code objects and bundle identity/signature resources. The
	// installer separately verifies plist contents and codesign.
	for _, required := range []string{contents + "/Info.plist", signaturePath + "/CodeResources", macOSPath + "/Proxai-gui", macOSPath + "/Proxai-service",
		resourcesPath + "/Proxai.icns", resourcesPath + "/clp-awg-server-linux-arm64.gz", resourcesPath + "/clp-awg-server-linux-amd64.gz", resourcesPath + "/LICENSE"} {
		mode, ok := seen[required]
		if !ok || !mode.IsRegular() {
			return nil, fmt.Errorf("missing required bundle file %q", required)
		}
	}
	for link := range allowedLinks {
		if mode, ok := seen[link]; !ok || mode.Type() != os.ModeSymlink {
			return nil, fmt.Errorf("missing required executable alias %q", link)
		}
	}
	return entries, nil
}

// boundedZIP checks the fixed non-ZIP64 central directory before archive/zip
// allocates File objects. A small archive can otherwise contain millions of
// tiny directory records or a false entry count. Our package has no comments,
// spanning, archive prefix or ZIP64 metadata and fits these explicit limits.
func boundedZIP(f *os.File, size int64) (*zip.Reader, error) {
	if size < 22 || size > MaxArchiveBytes {
		return nil, errors.New("ZIP size outside supported bounds")
	}
	var end [22]byte
	if _, err := f.ReadAt(end[:], size-int64(len(end))); err != nil {
		return nil, err
	}
	if binary.LittleEndian.Uint32(end[:4]) != 0x06054b50 || binary.LittleEndian.Uint16(end[4:6]) != 0 || binary.LittleEndian.Uint16(end[6:8]) != 0 || binary.LittleEndian.Uint16(end[20:22]) != 0 {
		return nil, errors.New("unsupported ZIP end record (spanned archive, ZIP64 or comment)")
	}
	count := int(binary.LittleEndian.Uint16(end[10:12]))
	if count < 1 || count > MaxArchiveEntries || int(binary.LittleEndian.Uint16(end[8:10])) != count {
		return nil, errors.New("ZIP entry count outside supported bounds")
	}
	length, offset := int64(binary.LittleEndian.Uint32(end[12:16])), int64(binary.LittleEndian.Uint32(end[16:20]))
	if length < 46 || length > int64(count)*(46+maxPathBytes+64) || offset+length != size-22 {
		return nil, errors.New("ZIP central directory bounds invalid")
	}
	pos := offset
	for i := 0; i < count; i++ {
		var header [46]byte
		if pos+int64(len(header)) > offset+length {
			return nil, errors.New("truncated ZIP central directory")
		}
		if _, err := f.ReadAt(header[:], pos); err != nil {
			return nil, err
		}
		if binary.LittleEndian.Uint32(header[:4]) != 0x02014b50 {
			return nil, errors.New("invalid ZIP central directory entry")
		}
		nameLen, extraLen, commentLen := int64(binary.LittleEndian.Uint16(header[28:30])), int64(binary.LittleEndian.Uint16(header[30:32])), binary.LittleEndian.Uint16(header[32:34])
		if nameLen < 1 || nameLen > maxPathBytes || extraLen > 64 || commentLen != 0 || binary.LittleEndian.Uint16(header[34:36]) != 0 {
			return nil, errors.New("unsupported ZIP central directory entry metadata")
		}
		pos += int64(len(header)) + nameLen + extraLen
	}
	if pos != offset+length {
		return nil, errors.New("ZIP central directory count or length mismatch")
	}
	return zip.NewReader(f, size)
}

// extractArchive is only called on a size/hash-verified local copy in a
// private, newly created staging directory. Preflight every entry before
// writing anything. All ordinary files are written O_EXCL, then the two
// strictly validated internal symlinks are created last.
func extractArchive(zipPath, parent string) (string, error) {
	archive, err := os.Open(zipPath)
	if err != nil {
		return "", err
	}
	defer archive.Close()
	fi, err := archive.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", errors.New("update archive is not a regular file")
	}
	zr, err := boundedZIP(archive, fi.Size())
	if err != nil {
		return "", fmt.Errorf("open update ZIP: %w", err)
	}
	entries, err := preflightArchive(zr.File)
	if err != nil {
		return "", err
	}
	root := filepath.Join(parent, appPath)
	if err := os.Mkdir(root, 0755); err != nil {
		return "", err
	}
	if err := os.Chmod(root, 0755); err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.link != "" {
			continue
		}
		dst := filepath.Join(parent, filepath.FromSlash(e.name))
		if e.mode.IsDir() {
			if err := os.MkdirAll(dst, 0755); err != nil {
				return "", err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return "", err
		}
		if err := extractFile(e, dst); err != nil {
			return "", err
		}
	}
	for _, e := range entries {
		if e.link == "" {
			continue
		}
		dst := filepath.Join(parent, filepath.FromSlash(e.name))
		if err := os.Symlink(e.link, dst); err != nil {
			return "", err
		}
	}
	// The installed app may be moved by a root helper with umask 077. Keep
	// the private staging parent 0700, but set bundle directory modes exactly
	// so the eventual app remains traversable for ordinary users.
	if err := filepath.WalkDir(root, func(name string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(name, 0755)
		}
		return nil
	}); err != nil {
		return "", err
	}
	return root, nil
}

func extractFile(e archiveEntry, dst string) error {
	in, err := e.file.Open()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		in.Close()
		return err
	}
	size := int64(e.file.UncompressedSize64)
	n, copyErr := io.Copy(out, io.LimitReader(in, size+1))
	if err := errors.Join(copyErr, in.Close(), out.Close()); err != nil {
		return err
	}
	if n != size {
		return errors.New("ZIP entry uncompressed size mismatch")
	}
	perm := os.FileMode(0644)
	if expectedExecutables[e.name] {
		perm = 0755
	}
	return os.Chmod(dst, perm)
}
