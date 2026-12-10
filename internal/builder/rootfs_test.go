package builder

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"

	"github.com/klauspost/compress/zstd"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

func writeTarZst(t *testing.T, path string, entries []struct {
	hdr  tar.Header
	body string
}) {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildMSYS2RootfsFromTarZst(t *testing.T) {
	st, err := store.Open(t.TempDir(), false, `Software\Quasidock\Test\RootfsBuild`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &context.Context{Store: st, Env: map[string]string{}}

	work := t.TempDir()
	pkgA := filepath.Join(work, "runtime.pkg.tar.zst")
	pkgB := filepath.Join(work, "shell.pkg.tar.zst")

	writeTarZst(t, pkgA, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "usr/bin/msys-2.0.dll"}, body: "msys-dll"},
		{hdr: tar.Header{Name: "usr/bin/bash.exe"}, body: "bash-bin"},
		// Hardlink inside tar:
		{hdr: tar.Header{Name: "usr/bin/sh.exe", Typeflag: tar.TypeLink, Linkname: "usr/bin/bash.exe"}},
		{hdr: tar.Header{Name: "etc/fstab"}, body: "should-be-dropped"},
		{hdr: tar.Header{Name: "etc/fstab.d/custom"}, body: "should-be-dropped"},
		{hdr: tar.Header{Name: "etc/post-install/01-devices.post"}, body: "should-be-dropped"},
		{hdr: tar.Header{Name: "etc/nsswitch.conf"}, body: "passwd: files db\ndb_home: cygwin desc\n"},
		{hdr: tar.Header{Name: "etc/hosts"}, body: "127.0.0.1 localhost\n"},
		{hdr: tar.Header{Name: "var/lib/pacman/local/", Typeflag: tar.TypeDir}},
		{hdr: tar.Header{Name: "var/lib/pacman/local/marker"}, body: "ok"},
	})
	writeTarZst(t, pkgB, []struct {
		hdr  tar.Header
		body string
	}{
		// Cross-package root-relative symlink pointing into pkgA:
		{hdr: tar.Header{Name: "usr/bin/rbash.exe", Typeflag: tar.TypeSymlink, Linkname: "/usr/bin/bash.exe"}},
		{hdr: tar.Header{Name: ".PKGINFO"}, body: "pkgname = shell\n"},
	})

	recipePath := filepath.Join(work, "msys2.json")
	recipeJSON := `{
  "id": "msys2-test",
  "version": "1.0",
  "rootfs": "msys2",
  "entrypoint": ["/bin/sh"],
  "workdir": "/home/user",
  "path": ["usr/bin"],
  "cleanup": ["/.PKGINFO"],
  "stages": [
    {
      "name": "pkgs",
      "sources": [
        { "path": "runtime.pkg.tar.zst" },
        { "path": "shell.pkg.tar.zst" }
      ]
    }
  ]
}`
	if err := os.WriteFile(recipePath, []byte(recipeJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	img, err := Build(ctx, recipePath, Options{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if img.Manifest.Config.MediaType != oci.MediaTypeConfigV5 {
		t.Fatalf("config mediaType = %q, want v5", img.Manifest.Config.MediaType)
	}
	if img.Config.Rootfs != oci.RootfsMSYS2 {
		t.Fatalf("rootfs = %q, want msys2", img.Config.Rootfs)
	}
	if img.Config.DataLayer == "" {
		t.Fatal("expected non-empty DataLayer for rootfs seed")
	}
	if len(img.Manifest.Layers) != 2 {
		t.Fatalf("expected 2 layers (data + app), got %d", len(img.Manifest.Layers))
	}

	// Deploy both layers and verify layout.
	dataDesc := oci.DataDescriptor(&img.Manifest, &img.Config)
	appDesc := oci.OwnLayer(&img.Manifest)
	dataDir, err := st.Deploy(dataDesc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = st.DeleteDeployment(dataDesc.Digest) })
	appDir, err := st.Deploy(appDesc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = st.DeleteDeployment(appDesc.Digest) })

	// Hardlink & cross-package symlink must be materialized as files in app layer.
	for _, rel := range []string{"usr/bin/msys-2.0.dll", "usr/bin/bash.exe", "usr/bin/sh.exe", "usr/bin/rbash.exe"} {
		data, err := os.ReadFile(filepath.Join(appDir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("missing %s in app layer: %v", rel, err)
		}
		if rel != "usr/bin/msys-2.0.dll" && string(data) != "bash-bin" {
			t.Fatalf("%s = %q, want bash-bin", rel, string(data))
		}
	}
	// etc/ and var/ must be moved OUT of app layer and INTO DataLayer under posix/.
	for _, gone := range []string{"etc", "var", ".PKGINFO"} {
		if store.Exists(filepath.Join(appDir, gone)) {
			t.Fatalf("%s should not be in app layer", gone)
		}
	}
	// Stripped host files must not appear in DataLayer either.
	for _, stripped := range []string{"posix/etc/fstab", "posix/etc/fstab.d", "posix/etc/post-install/01-devices.post"} {
		if store.Exists(filepath.Join(dataDir, filepath.FromSlash(stripped))) {
			t.Fatalf("%s should have been stripped from seed", stripped)
		}
	}
	// nsswitch.conf must carry db_home: /home/user.
	nss, err := os.ReadFile(filepath.Join(dataDir, "posix", "etc", "nsswitch.conf"))
	if err != nil {
		t.Fatalf("reading seeded nsswitch.conf: %v", err)
	}
	if !strings.Contains(string(nss), "db_home: /home/user") {
		t.Fatalf("nsswitch.conf missing db_home: /home/user:\n%s", string(nss))
	}
	// Standard writable dirs + seeded account files + shims must exist.
	for _, want := range []string{
		"posix/etc/hosts",
		"posix/etc/passwd",
		"posix/etc/group",
		"posix/var/lib/pacman/local/marker",
		"posix/root",
		"posix/tmp",
		"posix/home/user",
		"posix/dev/shm",
		"posix/dev/mqueue",
	} {
		if !store.Exists(filepath.Join(dataDir, filepath.FromSlash(want))) {
			t.Fatalf("missing %s in data layer", want)
		}
	}
	for _, shim := range []string{"usr/bin/useradd", "usr/bin/groupadd", "usr/bin/adduser", "usr/bin/addgroup", "usr/bin/usermod", "usr/bin/userdel", "usr/bin/groupdel", "usr/sbin/nologin"} {
		if !store.Exists(filepath.Join(appDir, filepath.FromSlash(shim))) {
			t.Fatalf("missing %s shim in app layer", shim)
		}
	}
	if !strings.Contains(string(nss), "passwd: files") || !strings.Contains(string(nss), "db_enum: files") {
		t.Fatalf("nsswitch.conf missing files-only settings:\n%s", string(nss))
	}
}

func writeCygwinSystemFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	ptr, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.SetFileAttributes(ptr, win32.FILE_ATTRIBUTE_SYSTEM); err != nil {
		t.Fatal(err)
	}
}

func encodeCygwinUTF16Symlink(target string) []byte {
	var buf bytes.Buffer
	buf.WriteString("!<symlink>")
	buf.Write([]byte{0xff, 0xfe})
	for _, u := range utf16.Encode([]rune(target)) {
		_ = binary.Write(&buf, binary.LittleEndian, u)
	}
	buf.Write([]byte{0, 0})
	return buf.Bytes()
}

func TestCleanMSYS2BuildPrefixMaterializesSymlinks(t *testing.T) {
	prefix := t.TempDir()
	for rel, body := range map[string]string{
		"etc/fstab":               "temp-fstab",
		"etc/passwd":              "root:x:0:0:root,S-1-5-21-1-2-3-1002:/root:/usr/bin/bash\n",
		"etc/group":               "root:S-1-5-21-1-2-3-513:0:\n",
		"usr/bin/gawk.exe":        "gawk-binary",
		"usr/local/bin/phar.phar": "#!/usr/local/bin/php\n",
		"usr/share/real/a.txt":    "hello",
	} {
		full := filepath.Join(prefix, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Socket, virtual /proc symlink, UTF-16LE file symlink (omitting .exe),
	// ASCII relative file symlink, and directory symlink.
	writeCygwinSystemFile(t, filepath.Join(prefix, "var", "run", "gpg.sock"), []byte("!<socket >12345 s 0"))
	writeCygwinSystemFile(t, filepath.Join(prefix, "dev", "fd"), encodeCygwinUTF16Symlink("/proc/self/fd"))
	writeCygwinSystemFile(t, filepath.Join(prefix, "usr", "bin", "awk.exe"), encodeCygwinUTF16Symlink("/bin/gawk"))
	writeCygwinSystemFile(t, filepath.Join(prefix, "usr", "local", "bin", "phar"), []byte("!<symlink>phar.phar\x00"))
	writeCygwinSystemFile(t, filepath.Join(prefix, "usr", "share", "alias"), encodeCygwinUTF16Symlink("real"))

	if err := cleanMSYS2BuildPrefix(prefix); err != nil {
		t.Fatalf("cleanMSYS2BuildPrefix: %v", err)
	}

	if store.Exists(filepath.Join(prefix, "etc", "fstab")) {
		t.Fatal("etc/fstab should be removed")
	}
	if pw, err := os.ReadFile(filepath.Join(prefix, "etc", "passwd")); err != nil || strings.Contains(string(pw), "S-1-5-") {
		t.Fatalf("cleanMSYS2BuildPrefix leaked SID in etc/passwd: %q (%v)", string(pw), err)
	}
	if gr, err := os.ReadFile(filepath.Join(prefix, "etc", "group")); err != nil || strings.Contains(string(gr), "S-1-5-") || !strings.Contains(string(gr), "root:x:0:") {
		t.Fatalf("cleanMSYS2BuildPrefix leaked SID in etc/group: %q (%v)", string(gr), err)
	}
	if store.Exists(filepath.Join(prefix, "var", "run", "gpg.sock")) {
		t.Fatal("Cygwin socket should be removed")
	}
	if store.Exists(filepath.Join(prefix, "dev", "fd")) {
		t.Fatal("virtual /proc symlink should be removed")
	}
	for rel, want := range map[string]string{
		"usr/bin/awk.exe":       "gawk-binary",
		"usr/local/bin/phar":    "#!/usr/local/bin/php\n",
		"usr/share/alias/a.txt": "hello",
	} {
		full := filepath.Join(prefix, filepath.FromSlash(rel))
		got, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("reading materialized %s: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", rel, string(got), want)
		}
		attrs, err := win32.GetFileAttributes(full)
		if err != nil {
			t.Fatalf("attrs %s: %v", rel, err)
		}
		if attrs&win32.FILE_ATTRIBUTE_SYSTEM != 0 {
			t.Fatalf("%s still carries FILE_ATTRIBUTE_SYSTEM", rel)
		}
	}
}

func TestResolveDockerfileMSYS2BasePHPMappings(t *testing.T) {
	st, err := store.Open(t.TempDir(), false, `Software\Quasidock\Test\RootfsResolvePHP`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &context.Context{Store: st, Env: map[string]string{}}
	for _, from := range []string{"php:8.4-fpm", "php:8.4-cli", "composer:2"} {
		if _, err := resolveDockerfileMSYS2Base(ctx, from); err == nil || !strings.Contains(err.Error(), from) {
			t.Fatalf("missing %s: %v", from, err)
		}
	}
}

func TestResolveDockerfileMSYS2BaseMultiTagRepo(t *testing.T) {
	st, err := store.Open(t.TempDir(), false, `Software\Quasidock\Test\RootfsResolveMultiTag`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &context.Context{Store: st, Env: map[string]string{}}
	work := t.TempDir()
	pkg := filepath.Join(work, "min.pkg.tar.zst")
	writeTarZst(t, pkg, []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "usr/bin/msys-2.0.dll"}, body: "msys"},
		{hdr: tar.Header{Name: "usr/bin/bash.exe"}, body: "bash"},
	})

	// Build php 8.5 cli, php 8.5 fpm, and msys2 base/minimal with tags.json.
	for _, spec := range []struct {
		id, version string
		tags        []string
	}{
		{"php", "8.5.13", []string{"php:8.5.13", "php:8.5-cli", "php:cli", "php:8.5", "php:latest"}},
		{"php", "8.4.28-fpm", []string{"php:8.4-fpm"}},
		{"php", "8.5.13-fpm", []string{"php:8.5.13-fpm", "php:8.5-fpm", "php:fpm"}},
		{"msys2", "20261120", []string{"msys2:20261120", "msys2:base", "msys2:latest"}},
		{"msys2", "3.6.12-1-minimal", []string{"msys2:3.6.12-1-minimal", "msys2:minimal"}},
	} {
		rp := filepath.Join(work, spec.id+"-"+spec.version+".json")
		body := `{"id":"` + spec.id + `","version":"` + spec.version + `","rootfs":"msys2","entrypoint":["/usr/bin/bash"],"path":["usr/bin"],"stages":[{"name":"s","sources":[{"path":"min.pkg.tar.zst"}]}]}`
		if err := os.WriteFile(rp, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		img, err := Build(ctx, rp, Options{})
		if err != nil {
			t.Fatalf("build %s:%s: %v", spec.id, spec.version, err)
		}
		var names []string
		for _, shortTag := range spec.tags {
			full, err := store.ImageName("", shortTag)
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, full)
		}
		if err := st.RegisterImageWithTags(store.Ref{ID: spec.id, Version: spec.version, Manifest: img.ManifestDigest}, names, store.DefaultIfUnset); err != nil {
			t.Fatal(err)
		}
	}

	cases := map[string]struct{ id, version string }{
		"php:8.5-fpm":                            {"php", "8.5.13-fpm"},
		"docker.io/library/php:8.5-fpm-bookworm": {"php", "8.5.13-fpm"},
		"php:8.5-cli-alpine3.21":                 {"php", "8.5.13"},
		"php:8.4-fpm-alpine3.24":                 {"php", "8.4.28-fpm"},
		"php:8.5-bookworm-slim":                  {"php", "8.5.13"},
		"msys2:base":                             {"msys2", "20261120"},
		"msys2:minimal":                          {"msys2", "3.6.12-1-minimal"},
		"msys2-base":                             {"msys2", "20261120"},
		"msys2-minimal":                          {"msys2", "3.6.12-1-minimal"},
		"ubuntu:24.04":                           {"msys2", "20261120"},
		"alpine:3.22":                            {"msys2", "20261120"},
	}
	for from, want := range cases {
		got, err := resolveDockerfileMSYS2Base(ctx, from)
		if err != nil {
			t.Fatalf("resolve %q: %v", from, err)
		}
		if got.Config.ID != want.id || got.Config.Version != want.version {
			t.Fatalf("resolve %q -> %s:%s, want %s:%s", from, got.Config.ID, got.Config.Version, want.id, want.version)
		}
	}
	for _, missing := range []string{"php:8.3-fpm", "somewhere.test/team/php:8.5-fpm", "php:8.5-fpm@sha256:" + strings.Repeat("a", 64)} {
		if image, err := resolveDockerfileMSYS2Base(ctx, missing); err == nil {
			t.Fatalf("missing %s unexpectedly resolved to %s", missing, image.Reference)
		}
	}

	t.Run("route APK for the selected Alpine build", func(t *testing.T) {
		var notes strings.Builder
		ctx.Stderr = &notes
		file := filepath.Join(work, "Dockerfile")
		src := []byte(`FROM alpine:3.22 AS base
RUN echo apk update
FROM base AS uses-apk
RUN /sbin/apk upgrade
CMD ["/app.exe"]`)
		compiled, err := compileDockerfileForBuild(ctx, file, src, Options{ImageID: "alpine-test", Target: "base"})
		if err != nil || compiled.Rootfs != oci.RootfsMSYS2 || !strings.Contains(notes.String(), "mapping FROM alpine:3.22") {
			t.Fatalf("APK-free target should use the local MSYS2 base: %v, %s", err, &notes)
		}
		notes.Reset()
		compiled, err = compileDockerfileForBuild(ctx, file, src, Options{ImageID: "alpine-test"})
		if err == nil || compiled != nil || !strings.Contains(notes.String(), "stage uses-apk (1): apk operation \"upgrade\" is unsupported") {
			t.Fatalf("the inherited APK call should reach the native converter: %v, %s", err, &notes)
		}
	})
}
