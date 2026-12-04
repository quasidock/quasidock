package acl_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/quasidock/quasidock/internal/acl"
	"github.com/quasidock/quasidock/internal/win32"
)

func TestCurrentUserSid(t *testing.T) {
	sid, err := acl.CurrentUserSid()
	if err != nil {
		t.Fatalf("CurrentUserSid failed: %v", err)
	}
	if sid == 0 {
		t.Fatalf("CurrentUserSid returned 0")
	}

	strSid, err := win32.ConvertSidToStringSid(sid)
	if err != nil {
		t.Fatalf("ConvertSidToStringSid failed: %v", err)
	}
	if len(strSid) == 0 || strSid[:2] != "S-" {
		t.Fatalf("unexpected SID string: %s", strSid)
	}
}

func TestBelowMedium(t *testing.T) {
	bm, err := acl.BelowMedium()
	if err != nil {
		t.Fatalf("BelowMedium failed: %v", err)
	}
	// Under normal test runner, we run at medium or high integrity
	if bm {
		t.Logf("Running below medium integrity")
	}
}

func TestProtectUnprotect(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "protect_test")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatalf("Mkdir failed: %v", err)
	}

	// Protect
	if err := acl.Protect(target); err != nil {
		t.Fatalf("Protect failed: %v", err)
	}

	// Unprotect
	if err := acl.Unprotect(target); err != nil {
		t.Fatalf("Unprotect failed: %v", err)
	}
}

func TestPackageSid(t *testing.T) {
	// Package SID: S-1-15-2-123-456-789-101-102-103-104
	pkgSid, err := win32.ConvertStringSidToSid("S-1-15-2-1-2-3-4-5-6-7")
	if err != nil {
		t.Fatalf("ConvertStringSidToSid failed: %v", err)
	}
	defer win32.LocalFree(pkgSid)

	if !acl.IsPackageSid(pkgSid) {
		t.Fatalf("expected true for package SID")
	}

	// ALL APPLICATION PACKAGES: S-1-15-2-1 (subauthority count != 8)
	allApp, err := win32.ConvertStringSidToSid("S-1-15-2-1")
	if err != nil {
		t.Fatalf("ConvertStringSidToSid failed: %v", err)
	}
	defer win32.LocalFree(allApp)

	if acl.IsPackageSid(allApp) {
		t.Fatalf("expected false for ALL APPLICATION PACKAGES")
	}

	// Capability SID: S-1-15-3-1024-1-2-3-4-5-6-7
	capSid, err := win32.ConvertStringSidToSid("S-1-15-3-1024-1-2-3-4-5-6-7")
	if err != nil {
		t.Fatalf("ConvertStringSidToSid failed: %v", err)
	}
	defer win32.LocalFree(capSid)

	if acl.IsPackageSid(capSid) {
		t.Fatalf("expected false for capability SID")
	}
}

func TestPinTreeProtectsAcrossHardlinkAndRootAclChanges(t *testing.T) {
	base := t.TempDir()
	deploy := filepath.Join(base, "deploy")
	usrBin := filepath.Join(deploy, "usr", "bin")
	subDir := filepath.Join(usrBin, "core_perl")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dll := filepath.Join(usrBin, "msys-2.0.dll")
	perl := filepath.Join(subDir, "prove")
	if err := os.WriteFile(dll, []byte("dll"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(perl, []byte("perl"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := acl.Protect(deploy); err != nil {
		t.Fatalf("Protect(deploy): %v", err)
	}
	t.Cleanup(func() {
		_ = acl.Unprotect(deploy)
		_ = win32.UnlinkFile(dll)
		_ = win32.UnlinkFile(perl)
	})

	// Hardlink before pinning should fail because acl.Protect denies FILE_WRITE_ATTRIBUTES.
	rootUsrBin := filepath.Join(base, "root", "usr", "bin")
	rootSubDir := filepath.Join(rootUsrBin, "core_perl")
	if err := os.MkdirAll(rootSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := win32.CreateHardLink(filepath.Join(rootUsrBin, "msys-2.0.dll"), dll); err == nil {
		t.Fatalf("expected CreateHardLink on protected unpinned file to fail")
	}

	// Pinning deploy\usr\bin must allow hardlinks while staying write-protected.
	if err := acl.PinTree(usrBin); err != nil {
		t.Fatalf("PinTree: %v", err)
	}
	if ok, err := acl.IsPinned(dll); err != nil || !ok {
		t.Fatalf("IsPinned(dll) = %v, %v; want true, nil", ok, err)
	}
	if ok, err := acl.IsPinned(perl); err != nil || !ok {
		t.Fatalf("IsPinned(perl) = %v, %v; want true, nil", ok, err)
	}

	linkDll := filepath.Join(rootUsrBin, "msys-2.0.dll")
	linkPerl := filepath.Join(rootSubDir, "prove")
	if err := win32.CreateHardLink(linkDll, dll); err != nil {
		t.Fatalf("CreateHardLink(dll) after PinTree: %v", err)
	}
	if err := win32.CreateHardLink(linkPerl, perl); err != nil {
		t.Fatalf("CreateHardLink(perl) after PinTree: %v", err)
	}

	// Protecting and unprotecting root\usr\bin must NOT remove the pinned deny on dll.
	if err := acl.Protect(rootUsrBin); err != nil {
		t.Fatalf("Protect(rootUsrBin): %v", err)
	}
	if err := acl.Unprotect(rootUsrBin); err != nil {
		t.Fatalf("Unprotect(rootUsrBin): %v", err)
	}
	if ok, err := acl.IsPinned(dll); err != nil || !ok {
		t.Fatalf("IsPinned(dll) after root Protect/Unprotect = %v, %v; want true, nil", ok, err)
	}
	if f, err := os.OpenFile(dll, os.O_WRONLY|os.O_APPEND, 0); err == nil {
		_ = f.Close()
		t.Fatalf("expected opening pinned dll for write to fail")
	}

	// Unlinking the container links must succeed via parent directory FILE_DELETE_CHILD.
	if err := win32.UnlinkFile(linkDll); err != nil {
		t.Fatalf("UnlinkFile(linkDll): %v", err)
	}
	if err := win32.UnlinkFile(linkPerl); err != nil {
		t.Fatalf("UnlinkFile(linkPerl): %v", err)
	}
	if ok, err := acl.IsPinned(dll); err != nil || !ok {
		t.Fatalf("IsPinned(dll) after unlink = %v, %v; want true, nil", ok, err)
	}
}
