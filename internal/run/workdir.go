package run

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/rootfs"
)

func defaultWorkdir(p oci.Placeholders, imageDir, hostCwd string, cwdGranted bool) string {
	return defaultWorkdirWithRootfs(p, nil, imageDir, hostCwd, cwdGranted)
}

func defaultWorkdirWithRootfs(p oci.Placeholders, table *rootfs.MountTable, imageDir, hostCwd string, cwdGranted bool) string {
	if imageDir != "" {
		return imageWorkdirWithRootfs(p, table, imageDir)
	}
	if cwdGranted {
		return hostCwd
	}
	return environment.NewProfile(p.Data).Home
}

func resolveWorkdir(p oci.Placeholders, base, override string) (string, error) {
	return resolveWorkdirWithRootfs(p, nil, base, override)
}

func resolveWorkdirWithRootfs(p oci.Placeholders, table *rootfs.MountTable, base, override string) (string, error) {
	dir := p.Expand(override)
	if strings.ContainsRune(dir, 0) {
		return "", errors.New("directory contains NUL")
	}
	if table != nil && strings.HasPrefix(dir, "/") {
		if translated, ok := table.TranslatePOSIX(dir); ok {
			return translated, nil
		}
		return "", fmt.Errorf("cannot resolve POSIX workdir %q", override)
	}
	if filepath.IsAbs(dir) {
		return dir, nil
	}
	if filepath.VolumeName(dir) != "" || strings.HasPrefix(dir, `\`) || strings.HasPrefix(dir, "/") {
		return "", errors.New("expected an absolute or unambiguous relative path")
	}
	return filepath.Join(base, dir), nil
}

func checkWorkdir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", dir)
	}
	return nil
}
