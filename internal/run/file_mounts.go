package run

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/quasidock/quasidock/internal/acl"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/win32"
)

func validateFileMounts(cfg oci.AppConfig, opts Options) error {
	for _, spec := range opts.Mounts {
		if !spec.ReadOnly {
			continue
		}
		parent := path.Dir(spec.POSIXTarget)
		if cfg.Rootfs != oci.RootfsMSYS2 || SandboxOf(opts.Settings, cfg.Permissions) != oci.SandboxLow || spec.Type != "bind" || path.Dir(parent) != "/tmp" {
			return fmt.Errorf("read-only file mount %q requires a dedicated /tmp subdirectory in a low-integrity MSYS2 container", spec.Target)
		}
		for _, other := range opts.Mounts {
			if !other.ReadOnly && other.POSIXTarget != "" && (strings.EqualFold(other.POSIXTarget, parent) || strings.HasPrefix(strings.ToLower(other.POSIXTarget), strings.ToLower(parent)+"/")) {
				return fmt.Errorf("mount %q overlaps read-only file directory %s", other.Target, parent)
			}
		}
	}
	return nil
}

func fileMountRoot(containerDir string) string {
	return filepath.Join(containerDir, "readonly-files")
}

func fileMountDir(containerDir, target string) string {
	return filepath.Join(fileMountRoot(containerDir), path.Base(path.Dir(target)))
}

func stageFileMounts(containerDir string, entries []mounts.Mount) (func(), error) {
	cleanup := func() {}
	for _, entry := range entries {
		if entry.RW || entry.Type != "bind" {
			continue
		}
		root := fileMountRoot(containerDir)
		if err := os.RemoveAll(root); err != nil {
			return cleanup, err
		}
		if err := os.Mkdir(root, 0o700); err != nil {
			return cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(root) }
		level, err := acl.EffectiveLabel(root)
		if err != nil {
			return cleanup, err
		}
		if level != nil && *level < win32.SECURITY_MANDATORY_MEDIUM_RID {
			return cleanup, fmt.Errorf("read-only file mounts need a medium-integrity container store")
		}
		break
	}
	for _, entry := range entries {
		if entry.RW || entry.Type != "bind" {
			continue
		}
		dir := fileMountDir(containerDir, entry.POSIXTarget)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return cleanup, err
		}
		if err := copyMountedFile(entry.Source, filepath.Join(dir, path.Base(entry.POSIXTarget))); err != nil {
			return cleanup, fmt.Errorf("staging file mount %s: %w", entry.POSIXTarget, err)
		}
	}
	return cleanup, nil
}

func copyMountedFile(source, target string) error {
	handle, err := win32.CreateFile(source, win32.GENERIC_READ, win32.FILE_SHARE_READ, nil, win32.OPEN_EXISTING, win32.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	input := os.NewFile(uintptr(handle), source)
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || win32.GetFileType(handle) != win32.FILE_TYPE_DISK {
		return fmt.Errorf("source must be a regular file")
	}
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	closeErr := output.Close()
	if err != nil {
		return err
	}
	return closeErr
}
