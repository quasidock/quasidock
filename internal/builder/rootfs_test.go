package builder

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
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
	// Standard writable dirs + seeded files must exist in DataLayer.
	for _, want := range []string{
		"posix/etc/hosts",
		"posix/var/lib/pacman/local/marker",
		"posix/tmp",
		"posix/home/user",
		"posix/dev/shm",
		"posix/dev/mqueue",
	} {
		if !store.Exists(filepath.Join(dataDir, filepath.FromSlash(want))) {
			t.Fatalf("missing %s in data layer", want)
		}
	}
}
