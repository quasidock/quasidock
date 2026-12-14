package format

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLayerRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	tarPath := filepath.Join(tmpDir, "layer.tar")
	destPath := filepath.Join(tmpDir, "out")

	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatalf("Create tar failed: %v", err)
	}

	w := NewLayerWriter(f)
	if err := w.AddDir("bin"); err != nil {
		t.Fatalf("AddDir failed: %v", err)
	}

	content := []byte("MZ fake")
	if err := w.AddFile("bin/tool.exe", int64(len(content)), bytes.NewReader(content)); err != nil {
		t.Fatalf("AddFile failed: %v", err)
	}
	if err := w.Finish(); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := Extract(tarPath, destPath); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(destPath, "bin", "tool.exe"))
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("expected %q, got %q", content, got)
	}
}

func TestGzipDeterministicAndGunzip(t *testing.T) {
	// Verify gzip writer produces deterministic output
	var buf1, buf2 bytes.Buffer
	gw1, err := GzipWriter(&buf1)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("hello deterministic world\n"), 4096)
	if _, err := gw1.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gw1.Close(); err != nil {
		t.Fatal(err)
	}

	gw2, err := GzipWriter(&buf2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gw2.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gw2.Close(); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(buf1.Bytes(), buf2.Bytes()) {
		t.Fatal("gzip outputs differ")
	}

	// Published layer digests also depend on the compressor version. Repeated
	// compression with one toolchain cannot detect a change between toolchains.
	const want = "39a2c100d6c720097da4cde12e8e1081a7de9606aa280e2d2a017f8ece92a775"
	if got := hashSha256(buf1.Bytes()); got != want {
		t.Fatalf("gzip digest = %s, want %s; use the Go toolchain specified by go.mod", got, want)
	}

	// Verify header starts with 1f 8b 08 00 00 00 00 00
	b := buf1.Bytes()
	if len(b) < 10 {
		t.Fatalf("gzip too short: %d", len(b))
	}
	expectedHeader := []byte{0x1f, 0x8b, 0x08, 0, 0, 0, 0, 0}
	if !bytes.Equal(b[:8], expectedHeader) {
		t.Fatalf("unexpected gzip header: %x", b[:8])
	}
}

func TestGunzipMultiMemberAndPadding(t *testing.T) {
	first := bytes.Repeat([]byte("first member data "), 100)
	second := bytes.Repeat([]byte("second member data "), 100)

	var members bytes.Buffer
	for _, chunk := range [][]byte{first, second} {
		gw, err := GzipWriter(&members)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gw.Write(chunk); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	}

	want := append(first, second...)

	// Test with no padding, 1 zero byte, 1000 zero bytes
	for _, padding := range [][]byte{nil, {0}, bytes.Repeat([]byte{0}, 1000)} {
		input := append(members.Bytes(), padding...)
		var out bytes.Buffer
		if err := Gunzip(bytes.NewReader(input), &out); err != nil {
			t.Fatalf("Gunzip failed with padding len %d: %v", len(padding), err)
		}
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("unexpected decompressed content with padding len %d", len(padding))
		}
	}

	// Test trailing non-zero garbage
	for _, garbage := range [][]byte{[]byte("x"), {0, 0, 'x'}, {0x1f}} {
		input := append(members.Bytes(), garbage...)
		var out bytes.Buffer
		err := Gunzip(bytes.NewReader(input), &out)
		if !errors.Is(err, ErrGzipTrailingGarbage) {
			t.Fatalf("expected ErrGzipTrailingGarbage, got: %v", err)
		}
	}
}

func TestGzipLayerInflateExtract(t *testing.T) {
	tmpDir := t.TempDir()
	gzPath := filepath.Join(tmpDir, "layer.tar.gz")
	tarPath := filepath.Join(tmpDir, "layer.tar")
	destPath := filepath.Join(tmpDir, "out")

	// Write tar.gz layer
	gzFile, err := os.Create(gzPath)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := GzipWriter(gzFile)
	if err != nil {
		t.Fatal(err)
	}
	lw := NewLayerWriter(gw)
	if err := lw.AddDir("bin"); err != nil {
		t.Fatal(err)
	}
	toolContent := "MZ " + strings.Repeat("fake ", 1000)
	if err := lw.AddFile("bin/tool.exe", int64(len(toolContent)), strings.NewReader(toolContent)); err != nil {
		t.Fatal(err)
	}
	if err := lw.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzFile.Close(); err != nil {
		t.Fatal(err)
	}

	// Inflate
	if err := Inflate(gzPath, tarPath); err != nil {
		t.Fatalf("Inflate failed: %v", err)
	}

	// Extract
	if err := Extract(tarPath, destPath); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(destPath, "bin", "tool.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != toolContent {
		t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(toolContent))
	}
}

func TestTarBadPathsAndSymlinks(t *testing.T) {
	tmpDir := t.TempDir()

	// Symlink test
	tarPath := filepath.Join(tmpDir, "symlink.tar")
	f, _ := os.Create(tarPath)
	tw := NewLayerWriter(f)
	hdr := &tar.Header{
		Name:     "link",
		Typeflag: tar.TypeSymlink,
		Linkname: "target",
	}
	if err := tw.tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if err := tw.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	err := Extract(tarPath, filepath.Join(tmpDir, "out1"))
	if !errors.Is(err, ErrTarSymlinkUnsupported) {
		t.Fatalf("expected ErrTarSymlinkUnsupported, got %v", err)
	}

	// Bad path test: traversal
	tarPath2 := filepath.Join(tmpDir, "traversal.tar")
	f2, _ := os.Create(tarPath2)
	tw2 := NewLayerWriter(f2)
	hdr2 := &tar.Header{
		Name:     "../escape.txt",
		Typeflag: tar.TypeReg,
		Size:     4,
	}
	if err := tw2.tw.WriteHeader(hdr2); err != nil {
		t.Fatal(err)
	}
	if _, err := tw2.tw.Write([]byte("test")); err != nil {
		t.Fatal(err)
	}
	if err := tw2.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := f2.Close(); err != nil {
		t.Fatal(err)
	}

	err2 := Extract(tarPath2, filepath.Join(tmpDir, "out2"))
	if !errors.Is(err2, ErrTarBadPath) {
		t.Fatalf("expected ErrTarBadPath, got %v", err2)
	}
}

func hashSha256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestExtractGzipEdgeCases(t *testing.T) {
	tmpDir := t.TempDir()

	// Build a single valid tar stream with empty, small, duplicate overwrite, and >256 KiB large files,
	// then split it across two concatenated gzip members + trailing zero padding.
	var tarBuf bytes.Buffer
	lw := NewLayerWriter(&tarBuf)
	if err := lw.AddDir("bin"); err != nil {
		t.Fatal(err)
	}
	if err := lw.AddFile("bin/empty.txt", 0, bytes.NewReader(nil)); err != nil {
		t.Fatal(err)
	}
	if err := lw.AddFile("bin/dup.txt", 3, strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte("LARGE_BLOCK_DATA_"), 20000) // ~340 KiB
	if err := lw.AddFile("bin/large.bin", int64(len(large)), bytes.NewReader(large)); err != nil {
		t.Fatal(err)
	}
	if err := lw.AddFile("bin/dup.txt", 3, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	if err := lw.AddFile("bin/small.txt", 5, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if err := lw.Finish(); err != nil {
		t.Fatal(err)
	}

	tarBytes := tarBuf.Bytes()
	split := len(tarBytes) / 2
	var gzBuf bytes.Buffer
	for _, chunk := range [][]byte{tarBytes[:split], tarBytes[split:]} {
		gw, err := GzipWriter(&gzBuf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gw.Write(chunk); err != nil {
			t.Fatal(err)
		}
		if err := gw.Close(); err != nil {
			t.Fatal(err)
		}
	}

	validGz := filepath.Join(tmpDir, "valid.tar.gz")
	if err := os.WriteFile(validGz, append(gzBuf.Bytes(), make([]byte, 32)...), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(tmpDir, "dest")
	if err := ExtractGzip(validGz, dest); err != nil {
		t.Fatalf("ExtractGzip valid failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "bin", "empty.txt")); err != nil || len(got) != 0 {
		t.Fatalf("empty.txt = %q, err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "bin", "dup.txt")); err != nil || string(got) != "new" {
		t.Fatalf("dup.txt = %q, err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "bin", "small.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("small.txt = %q, err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "bin", "large.bin")); err != nil || !bytes.Equal(got, large) {
		t.Fatalf("large.bin mismatch (len=%d, want=%d, err=%v)", len(got), len(large), err)
	}

	// Trailing non-zero garbage must return ErrGzipTrailingGarbage.
	garbageGz := filepath.Join(tmpDir, "garbage.tar.gz")
	if err := os.WriteFile(garbageGz, append(gzBuf.Bytes(), 0, 'x'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ExtractGzip(garbageGz, filepath.Join(tmpDir, "dest-garbage")); !errors.Is(err, ErrGzipTrailingGarbage) {
		t.Fatalf("expected ErrGzipTrailingGarbage, got %v", err)
	}

	// Bad path traversal must return ErrTarBadPath.
	var badBuf bytes.Buffer
	bgw, _ := GzipWriter(&badBuf)
	blw := NewLayerWriter(bgw)
	_ = blw.tw.WriteHeader(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Size: 1})
	_, _ = blw.tw.Write([]byte("a"))
	_ = blw.Finish()
	_ = bgw.Close()
	badGz := filepath.Join(tmpDir, "badpath.tar.gz")
	_ = os.WriteFile(badGz, badBuf.Bytes(), 0o644)
	if err := ExtractGzip(badGz, filepath.Join(tmpDir, "dest-badpath")); !errors.Is(err, ErrTarBadPath) {
		t.Fatalf("expected ErrTarBadPath, got %v", err)
	}

	// Symlink must return ErrTarSymlinkUnsupported.
	var symBuf bytes.Buffer
	sgw, _ := GzipWriter(&symBuf)
	slw := NewLayerWriter(sgw)
	_ = slw.tw.WriteHeader(&tar.Header{Name: "bin/link", Typeflag: tar.TypeSymlink, Linkname: "target"})
	_ = slw.Finish()
	_ = sgw.Close()
	symGz := filepath.Join(tmpDir, "symlink.tar.gz")
	_ = os.WriteFile(symGz, symBuf.Bytes(), 0o644)
	if err := ExtractGzip(symGz, filepath.Join(tmpDir, "dest-symlink")); !errors.Is(err, ErrTarSymlinkUnsupported) {
		t.Fatalf("expected ErrTarSymlinkUnsupported, got %v", err)
	}
}
