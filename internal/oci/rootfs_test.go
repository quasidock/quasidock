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
	if parsed.UsesHighEntropyASLR() {
		t.Fatal("expected msys2 rootfs to disable high-entropy ASLR by default")
	}
	if desc := DescribeRelaxedConfig(*parsed); !strings.Contains(desc, "forced relocation") || !strings.Contains(desc, "high-entropy ASLR") {
		t.Fatalf("expected DescribeRelaxedConfig to mention both relaxed policies, got %q", desc)
	}
	// Explicit high_entropy_aslr: true is allowed on msys2 rootfs.
	highEntropyOn := true
	optIn := cfg
	optIn.Permissions.HighEntropyASLR = &highEntropyOn
	oiBytes, _ := json.Marshal(optIn)
	parsedOptIn, err := ParseConfig("msys2-base", MediaTypeConfigV5, oiBytes)
	if err != nil {
		t.Fatalf("expected high_entropy_aslr: true to be accepted with rootfs msys2: %v", err)
	}
	if !parsedOptIn.UsesHighEntropyASLR() {
		t.Fatal("expected explicit high_entropy_aslr: true to take effect on msys2 rootfs")
	}
	if desc := DescribeRelaxedConfig(*parsedOptIn); strings.Contains(desc, "high-entropy ASLR") || !strings.Contains(desc, "forced relocation") {
		t.Fatalf("expected DescribeRelaxedConfig for msys2 with high_entropy_aslr=true to mention only forced relocation, got %q", desc)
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

	// Valid POSIX user on v5 msys2 config.
	withUser := cfg
	withUser.User = "www-data:staff"
	wuBytes, _ := json.Marshal(withUser)
	parsedUser, err := ParseConfig("msys2-base", MediaTypeConfigV5, wuBytes)
	if err != nil {
		t.Fatalf("expected valid user on v5 msys2 config: %v", err)
	}
	if parsedUser.User != "www-data:staff" {
		t.Fatalf("parsed User = %q, want www-data:staff", parsedUser.User)
	}

	// Reject user on non-msys2 config or invalid syntax.
	nonMSYS2 := AppConfig{FormatVersion: 5, ID: "native", Version: "1.0", Entrypoint: []string{"app.exe"}, User: "www-data"}
	nmBytes, _ := json.Marshal(nonMSYS2)
	if _, err := ParseConfig("native", MediaTypeConfigV5, nmBytes); err == nil {
		t.Fatal("expected user on non-msys2 config to be rejected")
	}
	for _, bad := range []string{":1000", "a:b:c", "bad user"} {
		badU := cfg
		badU.User = bad
		buBytes, _ := json.Marshal(badU)
		if _, err := ParseConfig("msys2-base", MediaTypeConfigV5, buBytes); err == nil {
			t.Fatalf("expected invalid user %q to be rejected", bad)
		}
	}
}

func TestHighEntropyASLRPermissions(t *testing.T) {
	var def AppConfig
	if !def.UsesHighEntropyASLR() {
		t.Fatal("default native config should enable high-entropy ASLR")
	}
	if got := DescribeRelaxed(def.Permissions); got != "" {
		t.Fatalf("default DescribeRelaxed = %q, want empty", got)
	}
	off := false
	def.Permissions.HighEntropyASLR = &off
	if def.UsesHighEntropyASLR() {
		t.Fatal("expected high_entropy_aslr: false to disable high-entropy ASLR")
	}
	if got := DescribeRelaxed(def.Permissions); got != "high-entropy ASLR under soft and low" {
		t.Fatalf("DescribeRelaxed(high_entropy_aslr=false) = %q, want %q", got, "high-entropy ASLR under soft and low")
	}
	def.Permissions.ForceRelocate = &off
	if got := DescribeRelaxedConfig(def); !strings.Contains(got, "forced relocation") || !strings.Contains(got, "high-entropy ASLR") {
		t.Fatalf("DescribeRelaxedConfig(both false) = %q", got)
	}
}
