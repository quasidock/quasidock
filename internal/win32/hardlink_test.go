package win32_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/quasidock/quasidock/internal/win32"
)

func TestHardlinkSameFileAndUnlinkPreservesReadonly(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	other := filepath.Join(dir, "other.bin")

	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := win32.CreateHardLink(dst, src); err != nil {
		t.Fatalf("CreateHardLink: %v", err)
	}
	same, err := win32.SameFile(src, dst)
	if err != nil || !same {
		t.Fatalf("SameFile(src, dst) = %v, %v; want true, nil", same, err)
	}
	sameOther, err := win32.SameFile(src, other)
	if err != nil || sameOther {
		t.Fatalf("SameFile(src, other) = %v, %v; want false, nil", sameOther, err)
	}
	sameVol, err := win32.SameVolume(dir, filepath.Dir(src))
	if err != nil || !sameVol {
		t.Fatalf("SameVolume = %v, %v; want true, nil", sameVol, err)
	}

	// Mark read-only (simulating chmod -w under soft sandbox) and unlink dst.
	srcPtr := win32.UTF16Ptr(src)
	if err := syscall.SetFileAttributes(srcPtr, syscall.FILE_ATTRIBUTE_READONLY); err != nil {
		t.Fatalf("SetFileAttributes: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.SetFileAttributes(srcPtr, syscall.FILE_ATTRIBUTE_NORMAL)
	})

	if err := win32.UnlinkFile(dst); err != nil {
		t.Fatalf("UnlinkFile(dst): %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("dst still exists after UnlinkFile: %v", err)
	}
	attrs, err := win32.GetFileAttributes(src)
	if err != nil {
		t.Fatalf("GetFileAttributes(src): %v", err)
	}
	if attrs&win32.FILE_ATTRIBUTE_READONLY == 0 {
		t.Fatalf("UnlinkFile cleared FILE_ATTRIBUTE_READONLY on shared file")
	}
}
