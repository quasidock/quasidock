package rootfs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/quasidock/quasidock/internal/acl"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/win32"
)

const MaxAccountFileSize = 1 << 20 // 1 MiB cap for container-controlled account files

// Hooks allow unit tests to inject error conditions (such as ERROR_TOO_MANY_LINKS
// or failed Protect/Pin preconditions) without mocking Win32 globally.
type Hooks struct {
	Protect    func(string) error
	PinTree    func(string) error
	PinFile    func(string) error
	IsPinned   func(string) (bool, error)
	HardLink   func(linkPath, existingPath string) error
}

// PrepareOptions describes the paths for preparing a per-container MSYS2 root.
type PrepareOptions struct {
	DeployDir    string
	ContainerDir string
	DataDir      string
	Table        *MountTable
	Hooks        Hooks
}

// Prepare ensures the deployment's usr\bin files are protected and pinned,
// builds or refreshes containers\<id>\root with hardlinked usr\bin, creates
// writable runtime directories and volume parents, syncs account files from
// data\posix\etc into root\etc, and writes root\etc\fstab.
func Prepare(opts PrepareOptions) error {
	if err := EnsureRoot(opts); err != nil {
		return err
	}
	return FinalizeStart(opts)
}

// EnsureRoot validates NTFS/same-volume preconditions, enforces deploy protection
// and usr\bin DACL pinning, and builds or refreshes containers\<id>\root atomically.
func EnsureRoot(opts PrepareOptions) error {
	if opts.Table == nil {
		return errors.New("rootfs prepare requires a mount table")
	}
	protectFn := opts.Hooks.Protect
	if protectFn == nil {
		protectFn = acl.Protect
	}
	pinTreeFn := opts.Hooks.PinTree
	if pinTreeFn == nil {
		pinTreeFn = acl.PinTree
	}
	pinFileFn := opts.Hooks.PinFile
	if pinFileFn == nil {
		pinFileFn = acl.PinFile
	}
	isPinnedFn := opts.Hooks.IsPinned
	if isPinnedFn == nil {
		isPinnedFn = acl.IsPinned
	}
	hardLinkFn := opts.Hooks.HardLink
	if hardLinkFn == nil {
		hardLinkFn = win32.CreateHardLink
	}

	deployDir := filepath.Clean(opts.DeployDir)
	containerDir := filepath.Clean(opts.ContainerDir)
	rootDir := filepath.Join(containerDir, "root")
	deployUsrBin := filepath.Join(deployDir, "usr", "bin")
	deployDll := filepath.Join(deployUsrBin, "msys-2.0.dll")

	if _, err := os.Stat(deployDll); err != nil {
		return fmt.Errorf("MSYS2 runtime DLL missing from deployment: %w", err)
	}
	if err := win32.RequireLocalNTFS(deployDir); err != nil {
		return fmt.Errorf("MSYS2 rootfs deployment: %w", err)
	}
	if err := win32.RequireLocalNTFS(containerDir); err != nil {
		return fmt.Errorf("MSYS2 rootfs container: %w", err)
	}
	sameVol, err := win32.SameVolume(deployDir, containerDir)
	if err != nil {
		return err
	}
	if !sameVol {
		return fmt.Errorf("MSYS2 rootfs requires deploy (%s) and containers (%s) on the same NTFS volume", deployDir, containerDir)
	}

	// Protection precondition: deploy must be protected and every usr\bin file pinned
	// before any hardlink is created.
	pinned, err := isPinnedFn(deployDll)
	if err != nil {
		return fmt.Errorf("checking deployment pin on %s: %w", deployDll, err)
	}
	if !pinned {
		if err := protectFn(deployDir); err != nil {
			return fmt.Errorf("protecting MSYS2 deployment %s: %w", deployDir, err)
		}
		if err := pinTreeFn(deployUsrBin); err != nil {
			return fmt.Errorf("pinning MSYS2 usr\\bin files in %s: %w", deployUsrBin, err)
		}
	}

	// Build or refresh containers\<id>\root if missing or stale (redeployed image).
	rootDll := filepath.Join(rootDir, "usr", "bin", "msys-2.0.dll")
	upToDate, err := win32.SameFile(rootDll, deployDll)
	if err != nil || !upToDate {
		if err := buildRootDir(deployUsrBin, containerDir, rootDir, protectFn, pinFileFn, hardLinkFn); err != nil {
			return err
		}
	}
	return nil
}

// FinalizeStart creates writable runtime directories and missing volume parents,
// syncs account files into root\etc, and writes root\etc\fstab atomically.
func FinalizeStart(opts PrepareOptions) error {
	if opts.Table == nil {
		return errors.New("rootfs finalize requires a mount table")
	}
	containerDir := filepath.Clean(opts.ContainerDir)
	dataDir := filepath.Clean(opts.DataDir)
	rootDir := filepath.Join(containerDir, "root")

	if err := EnsureDataDirs(dataDir, opts.Table.MissingParentDirs); err != nil {
		return err
	}
	if err := SyncAccountFiles(filepath.Join(dataDir, "posix", "etc"), filepath.Join(rootDir, "etc")); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(rootDir, "etc", "fstab"), []byte(opts.Table.RenderFstab())); err != nil {
		return fmt.Errorf("writing MSYS2 fstab: %w", err)
	}
	return nil
}

func buildRootDir(
	deployUsrBin, containerDir, rootDir string,
	protectFn func(string) error,
	pinFileFn func(string) error,
	hardLinkFn func(string, string) error,
) error {
	tmpRoot := filepath.Join(containerDir, "root.tmp-"+randHex())
	tmpUsrBin := filepath.Join(tmpRoot, "usr", "bin")
	tmpEtc := filepath.Join(tmpRoot, "etc")
	cleanup := true
	defer func() {
		if cleanup {
			_ = acl.Unprotect(tmpUsrBin)
			_ = mounts.RemoveTree(tmpRoot)
		}
	}()

	if err := os.MkdirAll(tmpUsrBin, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(tmpEtc, 0o755); err != nil {
		return err
	}
	if err := linkTree(deployUsrBin, tmpUsrBin, pinFileFn, hardLinkFn); err != nil {
		return err
	}
	if err := protectFn(tmpUsrBin); err != nil {
		return fmt.Errorf("protecting container root usr\\bin: %w", err)
	}

	var staleRoot string
	if _, err := os.Stat(rootDir); err == nil {
		staleRoot = filepath.Join(containerDir, "root.old-"+randHex())
		if err := os.Rename(rootDir, staleRoot); err != nil {
			return fmt.Errorf("replacing stale root directory: %w", err)
		}
	}
	if err := os.Rename(tmpRoot, rootDir); err != nil {
		if staleRoot != "" {
			_ = os.Rename(staleRoot, rootDir)
		}
		return fmt.Errorf("activating container root directory: %w", err)
	}
	cleanup = false

	if staleRoot != "" {
		_ = acl.Unprotect(filepath.Join(staleRoot, "usr", "bin"))
		_ = mounts.RemoveTree(staleRoot)
	}
	return nil
}

func linkTree(srcDir, dstDir string, pinFileFn func(string) error, hardLinkFn func(string, string) error) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		src := filepath.Join(srcDir, entry.Name())
		dst := filepath.Join(dstDir, entry.Name())
		attrs, err := win32.GetFileAttributes(src)
		if err != nil {
			return fmt.Errorf("reading attributes of %s: %w", src, err)
		}
		if attrs&win32.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return fmt.Errorf("refusing to link reparse point %s", src)
		}
		if attrs&win32.FILE_ATTRIBUTE_DIRECTORY != 0 {
			if err := os.Mkdir(dst, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if err := linkTree(src, dst, pinFileFn, hardLinkFn); err != nil {
				return err
			}
			continue
		}
		if err := hardLinkFn(dst, src); err != nil {
			if errors.Is(err, syscall.Errno(win32.ERROR_TOO_MANY_LINKS)) {
				if err := copyFile(src, dst); err != nil {
					return fmt.Errorf("copy fallback for %s: %w", src, err)
				}
				if err := pinFileFn(dst); err != nil {
					return fmt.Errorf("pinning copied file %s: %w", dst, err)
				}
				continue
			}
			return fmt.Errorf("hardlinking %s -> %s: %w", src, dst, err)
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return closeErr
	}
	return nil
}

// EnsureDataDirs recreates standard writable POSIX directories and missing volume parents.
func EnsureDataDirs(dataDir string, missingParents []string) error {
	posix := filepath.Join(dataDir, "posix")
	dirs := []string{
		filepath.Join(dataDir, "home"),
		filepath.Join(posix, "etc"),
		filepath.Join(posix, "var"),
		filepath.Join(posix, "tmp"),
		filepath.Join(posix, "home", "user"),
		filepath.Join(posix, "dev", "shm"),
		filepath.Join(posix, "dev", "mqueue"),
	}
	dirs = append(dirs, missingParents...)
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("creating POSIX runtime directory %s: %w", d, err)
		}
	}
	return nil
}

// SyncAccountFiles copies passwd, group, and nsswitch.conf from container-writable
// data\posix\etc into root\etc without following reparse points and enforcing a
// size limit. nsswitch.conf always carries db_home: /home/user.
func SyncAccountFiles(srcEtcDir, dstEtcDir string) error {
	if err := os.MkdirAll(dstEtcDir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"passwd", "group"} {
		src := filepath.Join(srcEtcDir, name)
		dst := filepath.Join(dstEtcDir, name)
		data, exists, err := readAccountFileSafe(src)
		if err != nil {
			return err
		}
		if !exists {
			_ = win32.UnlinkFile(dst)
			continue
		}
		if err := writeAtomic(dst, data); err != nil {
			return fmt.Errorf("syncing %s: %w", name, err)
		}
	}

	nssSrc := filepath.Join(srcEtcDir, "nsswitch.conf")
	nssDst := filepath.Join(dstEtcDir, "nsswitch.conf")
	nssData, _, err := readAccountFileSafe(nssSrc)
	if err != nil {
		return err
	}
	normalized := normalizeNsswitch(nssData)
	if err := writeAtomic(nssDst, normalized); err != nil {
		return fmt.Errorf("syncing nsswitch.conf: %w", err)
	}
	return nil
}

func readAccountFileSafe(path string) ([]byte, bool, error) {
	h, err := win32.CreateFile(
		path,
		win32.GENERIC_READ,
		win32.FILE_SHARE_READ|win32.FILE_SHARE_WRITE,
		nil,
		win32.OPEN_EXISTING,
		win32.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("opening account file %s: %w", path, err)
	}
	f := os.NewFile(uintptr(h), path)
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if attrs, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && attrs.FileAttributes&win32.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, false, fmt.Errorf("account file %s is a reparse point", path)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("account file %s is not a regular file", path)
	}
	if info.Size() > MaxAccountFileSize {
		return nil, false, fmt.Errorf("account file %s exceeds %d byte limit", path, MaxAccountFileSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxAccountFileSize+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > MaxAccountFileSize {
		return nil, false, fmt.Errorf("account file %s exceeds %d byte limit", path, MaxAccountFileSize)
	}
	return data, true, nil
}

func normalizeNsswitch(content []byte) []byte {
	if len(content) == 0 {
		return []byte("passwd: files db\ngroup: files db\ndb_enum: cache builtin\ndb_home: /home/user\n")
	}
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	replaced := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "db_home:") {
			lines[i] = "db_home: /home/user"
			replaced = true
		}
	}
	if !replaced {
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = append(lines[:len(lines)-1], "db_home: /home/user", "")
		} else {
			lines = append(lines, "db_home: /home/user")
		}
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out)
}

func writeAtomic(dest string, data []byte) error {
	tmp := dest + ".tmp-" + randHex()
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func randHex() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
