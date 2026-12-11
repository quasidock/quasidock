package run

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/rootfs"
)

func TestFileMountProjection(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "key")
	if err := os.WriteFile(source, []byte("input"), 0o600); err != nil {
		t.Fatal(err)
	}
	specs, err := rootfs.NormalizeCreateMounts([]mounts.Spec{{Type: "bind", ReadOnly: true, Source: source, Target: "/tmp/sshtmp/test key"}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := oci.AppConfig{Rootfs: oci.RootfsMSYS2, Permissions: oci.Permissions{Sandbox: oci.SandboxLow}}
	if err := validateFileMounts(cfg, Options{Mounts: specs}); err != nil {
		t.Fatal(err)
	}
	cfg.Permissions.Sandbox = oci.SandboxSoft
	if err := validateFileMounts(cfg, Options{Mounts: specs}); err == nil {
		t.Fatal("accepted a read-only file mount in the soft sandbox")
	}
	entry := mounts.Mount{Type: "bind", Source: source, POSIXTarget: specs[0].POSIXTarget}
	cleanup, err := stageFileMounts(dir, []mounts.Mount{entry})
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(fileMountDir(dir, entry.POSIXTarget), "test key"))
	if err != nil || string(got) != "input" {
		t.Fatalf("snapshot = %q, %v", got, err)
	}
	cleanup()
	if _, err := os.Stat(fileMountRoot(dir)); !os.IsNotExist(err) {
		t.Fatalf("snapshot directory still exists: %v", err)
	}
}
