// Package mounts implements data-relative directory mounts without a private
// filesystem namespace. It never follows reparse points during deletion.
package mounts

import (
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/quasidock/quasidock/internal/win32"
)

type Spec struct {
	Type        string `json:"Type"`
	Source      string `json:"Source"`
	Target      string `json:"Target"`
	POSIXTarget string `json:"POSIXTarget,omitempty"`
	Anonymous   bool   `json:"Anonymous,omitempty"`
	ReadOnly    bool   `json:"ReadOnly,omitempty"`
}

type Mount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name,omitempty"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	POSIXTarget string `json:"POSIXTarget,omitempty"`
	RW          bool   `json:"RW"`
}

func validComponent(s string) bool {
	if s == "" || s == "." || s == ".." || strings.TrimRight(s, " .") != s || strings.ContainsAny(s, `<>:"/\|?*`) {
		return false
	}
	for _, r := range s {
		if r < 32 {
			return false
		}
	}
	stem := strings.ToUpper(strings.SplitN(s, ".", 2)[0])
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	return len(stem) != 4 || (!strings.HasPrefix(stem, "COM") && !strings.HasPrefix(stem, "LPT")) || stem[3] < '1' || stem[3] > '9'
}

// ValidateComponent checks a single Windows file name, including device names
// and names which Windows would normalize to a different spelling.
func ValidateComponent(name string) error {
	if !validComponent(name) || !filepath.IsLocal(name) {
		return fmt.Errorf("invalid Windows file name %q", name)
	}
	return nil
}

func ValidateName(name string) error {
	if len(name) > 128 || !validComponent(name) {
		return fmt.Errorf("invalid volume name %q", name)
	}
	for i, ch := range []byte(name) {
		alnum := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9'
		if !alnum && (i == 0 || ch != '.' && ch != '_' && ch != '-') {
			return fmt.Errorf("invalid volume name %q", name)
		}
	}
	return nil
}

func NormalizeTarget(target string) (string, error) {
	t := strings.ReplaceAll(target, `\`, "/")
	if t == "${data}" {
		return t, nil
	}
	if !strings.HasPrefix(t, "${data}/") {
		return "", fmt.Errorf("mount target must be ${data} or a subpath: %q", target)
	}
	for _, part := range strings.Split(strings.TrimPrefix(t, "${data}/"), "/") {
		if !validComponent(part) || strings.ContainsAny(part, "${}") {
			return "", fmt.Errorf("invalid mount target %q", target)
		}
	}
	return t, nil
}

// IsPipePath reports whether s looks like a local Windows named pipe path
// (\\.\pipe\<name> or //./pipe/<name>).
func IsPipePath(s string) bool {
	norm := strings.ToLower(strings.ReplaceAll(s, "/", `\`))
	return strings.HasPrefix(norm, `\\.\pipe\`)
}

// NormalizePipePath validates and canonicalizes a local named pipe path to \\.\pipe\<name>.
func NormalizePipePath(s string) (string, error) {
	if !IsPipePath(s) {
		return "", fmt.Errorf("named pipe path must start with \\\\.\\pipe\\ or //./pipe/: %q", s)
	}
	p, _, err := win32.NormalizePipeEndpoint(s)
	return p, err
}

// HasFilesystem reports whether mounts includes any non-npipe filesystem mount.
func HasFilesystem(ms []Mount) bool {
	for _, m := range ms {
		if m.Type != "npipe" {
			return true
		}
	}
	return false
}

// PipeSources returns deduplicated canonical pipe paths from npipe mount specs.
func PipeSources(specs []Spec) []string {
	var out []string
	seen := make(map[string]bool)
	for _, s := range specs {
		if s.Type != "npipe" {
			continue
		}
		p, err := NormalizePipePath(s.Source)
		if err != nil {
			continue
		}
		key := strings.ToLower(p)
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	return out
}

func parseShortPipeMount(value string) (Spec, bool, error) {
	if !IsPipePath(value) {
		return Spec{}, false, nil
	}
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return Spec{}, true, errors.New("named pipe volume syntax is \\\\.\\pipe\\NAME:\\\\.\\pipe\\NAME[:rw]")
	}
	if len(parts) == 3 {
		switch parts[2] {
		case "rw":
		case "ro":
			return Spec{}, true, errors.New("read-only mounts are not supported yet")
		default:
			return Spec{}, true, fmt.Errorf("unsupported mount mode %q", parts[2])
		}
	}
	src, err := NormalizePipePath(parts[0])
	if err != nil {
		return Spec{}, true, err
	}
	dst, err := NormalizePipePath(parts[1])
	if err != nil {
		return Spec{}, true, err
	}
	if !strings.EqualFold(src, dst) {
		return Spec{}, true, fmt.Errorf("named pipe mount source %q and target %q must match on Quasidock", src, dst)
	}
	return Spec{Type: "npipe", Source: src, Target: src}, true, nil
}

func isDrivePrefix(s string) bool {
	if len(s) < 2 || s[1] != ':' {
		return false
	}
	return (s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')
}

func parseShortPOSIXMount(value string) (Spec, bool, error) {
	raw := value
	if strings.HasSuffix(raw, ":ro") {
		if strings.HasPrefix(raw, "/") || strings.Contains(raw, ":/") {
			return Spec{}, true, errors.New("read-only mounts are not supported yet")
		}
		return Spec{}, false, nil
	}
	raw = strings.TrimSuffix(raw, ":rw")
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return Spec{Type: "volume", Target: raw, POSIXTarget: raw, Anonymous: true}, true, nil
	}
	start := 0
	if isDrivePrefix(raw) {
		start = 2
	}
	idx := strings.Index(raw[start:], ":/")
	if idx < 0 {
		return Spec{}, false, nil
	}
	splitAt := start + idx
	if splitAt == 0 {
		return Spec{}, true, errors.New("mount source is required before ':/'")
	}
	src := raw[:splitAt]
	dst := raw[splitAt+1:]
	if strings.HasPrefix(dst, "//") {
		return Spec{}, false, nil
	}
	s := Spec{Type: "volume", Source: src, Target: dst, POSIXTarget: dst}
	if filepath.IsAbs(src) || strings.HasPrefix(src, ".") || strings.ContainsAny(src, `\/:`) {
		s.Type = "bind"
	}
	return s, true, nil
}

func Parse(value string, short bool) (Spec, error) {
	var s Spec
	if short {
		if spec, isPipe, err := parseShortPipeMount(value); isPipe {
			return spec, err
		}
		i := strings.Index(value, ":${data}")
		if strings.HasPrefix(value, "${data}") {
			s.Target = value
		} else if i > 0 {
			s.Source, s.Target = value[:i], value[i+1:]
		} else if spec, isPOSIX, err := parseShortPOSIXMount(value); isPOSIX {
			if err != nil {
				return s, err
			}
			s = spec
		} else {
			return s, errors.New("volume syntax is [SOURCE:]${data}[/PATH][:rw], [SOURCE:]/POSIX/PATH[:rw], or \\\\.\\pipe\\NAME:\\\\.\\pipe\\NAME[:rw]")
		}
		if s.POSIXTarget == "" {
			s.Target = strings.TrimSuffix(s.Target, ":rw")
			if strings.HasSuffix(s.Target, ":ro") {
				return s, errors.New("read-only mounts are not supported yet")
			}
			s.Type = "volume"
			if filepath.IsAbs(s.Source) || strings.HasPrefix(s.Source, ".") || strings.ContainsAny(s.Source, `\/:`) {
				s.Type = "bind"
			}
		}
	} else {
		fields, err := csv.NewReader(strings.NewReader(value)).Read()
		if err != nil {
			return s, fmt.Errorf("invalid --mount: %w", err)
		}
		seen := map[string]bool{}
		for _, field := range fields {
			key, val, ok := strings.Cut(field, "=")
			if seen[key] {
				return s, fmt.Errorf("duplicate mount field %q", key)
			}
			seen[key] = true
			if !ok || val == "" {
				return s, fmt.Errorf("mount field %q needs a value (read-only mounts are not supported)", key)
			}
			switch key {
			case "type":
				s.Type = val
			case "source":
				s.Source = val
			case "target":
				s.Target = val
			default:
				return s, fmt.Errorf("unsupported mount field %q", key)
			}
		}
	}
	if s.Type != "volume" && s.Type != "bind" && s.Type != "npipe" {
		return s, errors.New("mount type must be volume, bind, or npipe")
	}
	if s.Type == "npipe" {
		src, err := NormalizePipePath(s.Source)
		if err != nil {
			return s, err
		}
		dst, err := NormalizePipePath(s.Target)
		if err != nil {
			return s, err
		}
		if !strings.EqualFold(src, dst) {
			return s, fmt.Errorf("named pipe mount source %q and target %q must match on Quasidock", src, dst)
		}
		s.Source, s.Target = src, src
		return s, nil
	}
	if s.Type == "volume" && s.Source == "" {
		s.Anonymous = true
	} else if s.Source == "" || strings.ContainsRune(s.Source, 0) {
		return s, errors.New("mount source is required")
	} else if s.Type == "volume" {
		if err := ValidateName(s.Source); err != nil {
			return s, err
		}
	}
	if strings.HasPrefix(s.Target, "/") && !strings.HasPrefix(s.Target, "//") {
		if strings.ContainsAny(s.Target, "\\\x00") {
			return s, fmt.Errorf("invalid POSIX mount target %q", s.Target)
		}
		s.POSIXTarget = s.Target
		return s, nil
	}
	var err error
	s.Target, err = NormalizeTarget(s.Target)
	return s, err
}

func Within(path, dir string) bool {
	p, d := strings.ToLower(filepath.Clean(path)), strings.ToLower(filepath.Clean(dir))
	return p == d || strings.HasPrefix(p, strings.TrimRight(d, `\`)+`\`)
}

// ValidateParsedTargets checks mount syntax and overlaps at CLI parse time
// before the image config is loaded, permitting absolute POSIX targets so
// createContainer can accept them on rootfs images and reject them on others.
func ValidateParsedTargets(specs []Spec) error {
	var nonPOSIX []Spec
	seenPOSIX := make(map[string]bool)
	for _, s := range specs {
		if s.Type != "npipe" && strings.HasPrefix(s.Target, "/") {
			key := strings.ToLower(strings.TrimRight(s.Target, "/"))
			if seenPOSIX[key] {
				return fmt.Errorf("duplicate mount target %q", s.Target)
			}
			seenPOSIX[key] = true
			continue
		}
		nonPOSIX = append(nonPOSIX, s)
	}
	return ValidateTargets(nonPOSIX)
}

func ValidateTargets(specs []Spec) error {
	var fsTargets []string
	seenPipes := make(map[string]bool)
	for _, s := range specs {
		if s.Type == "npipe" {
			src, err := NormalizePipePath(s.Source)
			if err != nil {
				return err
			}
			dst, err := NormalizePipePath(s.Target)
			if err != nil {
				return err
			}
			if !strings.EqualFold(src, dst) {
				return fmt.Errorf("named pipe mount source %q and target %q must match on Quasidock", src, dst)
			}
			key := strings.ToLower(src)
			if seenPipes[key] {
				return fmt.Errorf("duplicate named pipe mount %q", src)
			}
			seenPipes[key] = true
			continue
		}
		norm, err := NormalizeTarget(s.Target)
		if err != nil {
			return err
		}
		a := strings.ToLower(norm)
		for _, other := range fsTargets {
			b := strings.ToLower(other)
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return fmt.Errorf("overlapping mount targets %q and %q", other, norm)
			}
		}
		fsTargets = append(fsTargets, norm)
	}
	return nil
}

func Destination(data, target string) string {
	return filepath.Join(data, strings.TrimPrefix(strings.TrimPrefix(target, "${data}"), "/"))
}

// CanonicalDir resolves source aliases once, before a supervisor changes cwd.
func CanonicalDir(path string) (string, error) {
	p, err := CanonicalPath(path)
	if err != nil {
		return "", fmt.Errorf("mount source %q: %w", path, err)
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("mount source %q must be an existing directory", path)
	}
	if err := win32.RequireLocalNTFS(p); err != nil {
		return "", err
	}
	return filepath.Clean(p), nil
}

func CanonicalFile(path string) (string, error) {
	p, err := CanonicalPath(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("mount source %q must be a regular file", path)
	}
	return p, nil
}

// CanonicalPath resolves the opened object, including junctions in ancestors.
// Walking ancestor paths also requires permissions the caller need not have.
func CanonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	h, err := win32.CreateFile(abs, 0, win32.FILE_SHARE_READ|win32.FILE_SHARE_WRITE|win32.FILE_SHARE_DELETE, nil, win32.OPEN_EXISTING, win32.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", fmt.Errorf("opening %s: %w", abs, err)
	}
	defer win32.CloseHandle(h)
	p, err := win32.GetFinalPathNameByHandle(h, 0)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", abs, err)
	}
	if strings.HasPrefix(p, `\\?\UNC\`) {
		p = `\\` + strings.TrimPrefix(p, `\\?\UNC\`)
	} else {
		p = strings.TrimPrefix(p, `\\?\`)
	}
	return filepath.Clean(p), nil
}

func IsReparse(path string) (bool, error) {
	attrs, err := win32.GetFileAttributes(path)
	return attrs&win32.FILE_ATTRIBUTE_REPARSE_POINT != 0, err
}

// Detach removes a retained mount link before permissions are applied to the
// private data tree again. It never follows the link or a reparse ancestor.
func Detach(data string, m Mount) error {
	if !Within(m.Destination, data) {
		return errors.New("mount destination escapes container data")
	}
	parts, err := filepath.Rel(filepath.Dir(data), m.Destination)
	if err != nil {
		return err
	}
	p := filepath.Dir(data)
	for _, part := range strings.Split(parts, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		reparse, err := IsReparse(p)
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			return nil
		}
		if err != nil {
			return err
		}
		if reparse {
			if !strings.EqualFold(p, filepath.Clean(m.Destination)) {
				return fmt.Errorf("mount destination traverses reparse point %s", p)
			}
			return win32.RemoveDirectory(p)
		}
	}
	return nil
}

// Attach creates an NTFS directory junction, refusing aliases in its ancestry.
func Attach(data string, m Mount) error {
	if !Within(m.Destination, data) {
		return errors.New("mount destination escapes container data")
	}
	if err := win32.RequireLocalNTFS(filepath.Dir(data)); err != nil {
		return err
	}
	parts, err := filepath.Rel(filepath.Dir(data), m.Destination)
	if err != nil {
		return err
	}
	p := filepath.Dir(data)
	for _, part := range strings.Split(parts, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		reparse, err := IsReparse(p)
		if err != nil {
			return err
		}
		if reparse {
			return fmt.Errorf("mount destination traverses reparse point %s", p)
		}
	}
	entries, err := os.ReadDir(m.Destination)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("mount destination is not empty: %s", m.Destination)
	}
	h, err := win32.CreateFile(m.Destination, win32.GENERIC_WRITE, win32.FILE_SHARE_READ|win32.FILE_SHARE_WRITE|win32.FILE_SHARE_DELETE, nil, win32.OPEN_EXISTING, win32.FILE_FLAG_BACKUP_SEMANTICS|win32.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer win32.CloseHandle(h)
	sub, err := syscall.UTF16FromString(`\??\` + m.Source)
	if err != nil {
		return err
	}
	print, err := syscall.UTF16FromString(m.Source)
	if err != nil {
		return err
	}
	size := 16 + 2*(len(sub)+len(print))
	if size > 0xFFFF {
		return fmt.Errorf("mount source path too long: %s", m.Source)
	}
	buf := make([]byte, size)
	binary.LittleEndian.PutUint32(buf[0:4], win32.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(buf[4:6], uint16(size-8))
	binary.LittleEndian.PutUint16(buf[10:12], uint16((len(sub)-1)*2))
	binary.LittleEndian.PutUint16(buf[12:14], uint16(len(sub)*2))
	binary.LittleEndian.PutUint16(buf[14:16], uint16((len(print)-1)*2))
	off := 16
	for _, v := range sub {
		binary.LittleEndian.PutUint16(buf[off:], v)
		off += 2
	}
	for _, v := range print {
		binary.LittleEndian.PutUint16(buf[off:], v)
		off += 2
	}
	var n win32.DWORD
	if err := win32.DeviceIoControl(h, win32.FSCTL_SET_REPARSE_POINT, buf, nil, &n, nil); err != nil {
		return fmt.Errorf("creating directory junction: %w", err)
	}
	return nil
}

// RemoveTree deletes links themselves, including unknown or replaced junctions.
// It must only be called on an already validated container/volume directory.
func RemoveTree(path string) error {
	attrs, err := win32.GetFileAttributes(path)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	if attrs&win32.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return win32.UnlinkFile(path)
	}
	if attrs&win32.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return win32.RemoveDirectory(path)
	}
	return removeDirContents(path)
}

func removeDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	var files []string
	var subdirs []string
	var reparseDirs []string
	var fallbacks []string

	for _, entry := range entries {
		child := filepath.Join(dir, entry.Name())
		info, infoErr := entry.Info()
		if infoErr != nil {
			fallbacks = append(fallbacks, child)
			continue
		}
		fad, ok := info.Sys().(*syscall.Win32FileAttributeData)
		if !ok {
			fallbacks = append(fallbacks, child)
			continue
		}
		attrs := win32.DWORD(fad.FileAttributes)
		switch {
		case attrs&win32.FILE_ATTRIBUTE_DIRECTORY == 0:
			files = append(files, child)
		case attrs&win32.FILE_ATTRIBUTE_REPARSE_POINT != 0:
			reparseDirs = append(reparseDirs, child)
		default:
			subdirs = append(subdirs, child)
		}
	}

	for _, p := range reparseDirs {
		if err := win32.RemoveDirectory(p); err != nil {
			return err
		}
	}
	if err := unlinkFiles(files); err != nil {
		return err
	}
	for _, sub := range subdirs {
		if err := removeDirContents(sub); err != nil {
			return err
		}
	}
	for _, fb := range fallbacks {
		if err := RemoveTree(fb); err != nil {
			return err
		}
	}
	return win32.RemoveDirectory(dir)
}

func unlinkFiles(files []string) error {
	if len(files) < 32 {
		for _, p := range files {
			if err := win32.UnlinkFile(p); err != nil {
				return err
			}
		}
		return nil
	}

	numWorkers := min(runtime.NumCPU(), 8, len(files))
	if numWorkers < 1 {
		numWorkers = 1
	}
	var next atomic.Int64
	var firstErr error
	var errOnce sync.Once

	var wg sync.WaitGroup
	wg.Add(numWorkers)
	for w := 0; w < numWorkers; w++ {
		go func() {
			defer wg.Done()
			for {
				idx := next.Add(1) - 1
				if idx >= int64(len(files)) {
					return
				}
				if err := win32.UnlinkFile(files[idx]); err != nil {
					errOnce.Do(func() {
						firstErr = err
						next.Store(int64(len(files)))
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func TreeSize(path string) uint64 {
	attrs, err := win32.GetFileAttributes(path)
	if err != nil || attrs&win32.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return 0
	}
	if attrs&win32.FILE_ATTRIBUTE_DIRECTORY == 0 {
		if fi, e := os.Stat(path); e == nil {
			return uint64(fi.Size())
		}
		return 0
	}
	entries, _ := os.ReadDir(path)
	var size uint64
	for _, entry := range entries {
		size += TreeSize(filepath.Join(path, entry.Name()))
	}
	return size
}
