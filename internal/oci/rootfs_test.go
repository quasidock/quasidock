package oci

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRootfsConfigV5(t *testing.T) {
	seed := "sha256:" + strings.Repeat("a", 64)
	cfg := AppConfig{
		FormatVersion: 5,
		Rootfs:        RootfsMSYS2,
		DataLayer:     seed,
		ID:            "msys2-base",
		Version:       "1.0",
		Workdir:       "/home/user",
		Entrypoint:    []string{"/usr/bin/bash.exe"},
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Must fail under v4 media type.
	if _, err := ParseConfig("msys2-base", MediaTypeConfigV4, b); err == nil {
		t.Fatal("expected rootfs in v4 config to be rejected")
	}

	parsed, err := ParseConfig("msys2-base", MediaTypeConfigV5, b)
	if err != nil {
		t.Fatalf("ParseConfig v5: %v", err)
	}
	if parsed.FormatVersion != 5 || parsed.Rootfs != RootfsMSYS2 {
		t.Fatalf("got version=%d rootfs=%q", parsed.FormatVersion, parsed.Rootfs)
	}
	if parsed.ForcesRelocation() {
		t.Fatal("expected msys2 rootfs to disable forced relocation")
	}
	if DescribeRelaxedConfig(*parsed) == "" {
		t.Fatal("expected DescribeRelaxedConfig to mention relaxed relocation")
	}
	if parsed.IsCommitted(&Manifest{}) {
		t.Fatal("expected built rootfs image not to be treated as committed")
	}
	if !parsed.IsCommitted(&Manifest{Annotations: map[string]string{"io.quasidock.commit.parent": seed}}) {
		t.Fatal("expected committed rootfs image with commit parent to be treated as committed")
	}

	// Reject force_relocate: true.
	forced := true
	badForce := cfg
	badForce.Permissions.ForceRelocate = &forced
	bfBytes, _ := json.Marshal(badForce)
	if _, err := ParseConfig("msys2-base", MediaTypeConfigV5, bfBytes); err == nil {
		t.Fatal("expected force_relocate: true to be rejected with rootfs msys2")
	}

	// Reject appcontainer sandbox.
	badSandbox := cfg
	badSandbox.Permissions.Sandbox = SandboxAppContainer
	bsBytes, _ := json.Marshal(badSandbox)
	if _, err := ParseConfig("msys2-base", MediaTypeConfigV5, bsBytes); err == nil {
		t.Fatal("expected appcontainer sandbox to be rejected with rootfs msys2")
	}

	// Reject unknown rootfs value.
	badRootfs := cfg
	badRootfs.Rootfs = "cygwin"
	brBytes, _ := json.Marshal(badRootfs)
	if _, err := ParseConfig("msys2-base", MediaTypeConfigV5, brBytes); err == nil {
		t.Fatal("expected unknown rootfs value to be rejected")
	}
}
