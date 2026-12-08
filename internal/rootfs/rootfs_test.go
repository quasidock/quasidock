package rootfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/quasidock/quasidock/internal/acl"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/win32"
)

func TestCygdrivePath(t *testing.T) {
	for input, want := range map[string]string{
		`D:\store with spaces\certs\roots.pem`: "/d/store with spaces/certs/roots.pem",
		`\\?\C:\store\certs\roots.pem`:         "/c/store/certs/roots.pem",
		`\\?\UNC\server\share\file`:            "//server/share/file",
	} {
		if got := CygdrivePath(input); got != want {
			t.Errorf("CygdrivePath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestNormalizePOSIXTarget(t *testing.T) {
	cases := []struct {
		in        string
		wantPosix string
		wantData  string
		wantErr   bool
	}{
		{"/var/lib/postgresql/data", "/var/lib/postgresql/data", "${data}/posix/var/lib/postgresql/data", false},
		{"/etc", "/etc", "${data}/posix/etc", false},
		{"/tmp", "/tmp", "${data}/posix/tmp", false},
		{"/home/user", "/home/user", "${data}/home", false},
		{"/home/user/work", "/home/user/work", "${data}/home/work", false},
		{"/srv/app/data", "/srv/app/data", "${data}/posix/srv/app/data", false},
		{"/", "", "", true},
		{"/usr/bin", "", "", true},
		{"/usr/bin/sub", "", "", true},
		{"/bin", "", "", true},
		{"/bin/sh", "", "", true},
		{"/proc", "", "", true},
		{"/proc/1", "", "", true},
		{"/dev", "", "", true},
		{"/dev/shm", "", "", true},
		{"/home", "", "", true},
		{"/var/with space", "", "", true},
		{"/var/../etc", "", "", true},
		{"relative/path", "", "", true},
	}
	for _, tc := range cases {
		p, d, err := NormalizePOSIXTarget(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizePOSIXTarget(%q): expected error, got %q / %q", tc.in, p, d)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizePOSIXTarget(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if p != tc.wantPosix || d != tc.wantData {
			t.Errorf("NormalizePOSIXTarget(%q) = (%q, %q), want (%q, %q)", tc.in, p, d, tc.wantPosix, tc.wantData)
		}
	}
}

func TestCreateMountBudget53Pass54Fail(t *testing.T) {
	makeSpecs := func(n int) []mounts.Spec {
		specs := make([]mounts.Spec, n)
		for i := range n {
			specs[i] = mounts.Spec{
				Type:   "volume",
				Source: fmt.Sprintf("vol%d", i),
				Target: fmt.Sprintf("/var/vol%d", i),
			}
		}
		return specs
	}

	maxExtra := MaxMounts - FixedMountCount
	if _, err := NormalizeCreateMounts(makeSpecs(maxExtra)); err != nil {
		t.Fatalf("%d volumes should fit in 64-entry budget: %v", maxExtra, err)
	}
	if _, err := NormalizeCreateMounts(makeSpecs(maxExtra + 1)); err == nil {
		t.Fatalf("%d volumes should exceed 64-entry budget", maxExtra+1)
	}

	// Replacing a fixed mount (/etc, /root) consumes 0 extra slots, so /etc + /root + maxExtra under /var fits.
	specs := append(makeSpecs(maxExtra),
		mounts.Spec{Type: "volume", Source: "etcvol", Target: "/etc"},
		mounts.Spec{Type: "volume", Source: "rootvol", Target: "/root"},
	)
	if _, err := NormalizeCreateMounts(specs); err != nil {
		t.Fatalf("/etc + /root + %d volumes should fit: %v", maxExtra, err)
	}
}

func TestBuildMountTableMissingParentsAndTranslate(t *testing.T) {
	base := t.TempDir()
	deploy := filepath.Join(base, "deploy", "abc")
	root := filepath.Join(base, "containers", "c1", "root")
	data := filepath.Join(base, "containers", "c1", "data")
	vol1 := filepath.Join(base, "vol1")
	vol2 := filepath.Join(base, "vol2")
	volSpace := filepath.Join(base, "vol with spaces")

	// Image has /opt but NOT /srv.
	if err := os.MkdirAll(filepath.Join(deploy, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}

	tbl, err := BuildMountTable(deploy, root, data, []VolumeMount{
		{Source: vol1, POSIXTarget: "/srv/app/data"},
		{Source: vol2, POSIXTarget: "/opt/app/data"},
		{Source: volSpace, POSIXTarget: "/var/lib/db"},
	})
	if err != nil {
		t.Fatalf("BuildMountTable: %v", err)
	}

	fstab := tbl.RenderFstab()
	if !strings.Contains(fstab, "override,binary,posix=0,noacl") {
		t.Fatalf("missing override on /:\n%s", fstab)
	}
	if !strings.Contains(fstab, `vol\040with\040spaces /var/lib/db`) {
		t.Fatalf("missing escaped space in fstab:\n%s", fstab)
	}
	if !strings.Contains(fstab, " /srv ntfs ") {
		t.Fatalf("expected missing top-level /srv parent mount:\n%s", fstab)
	}
	if !strings.Contains(fstab, " /opt/app ntfs ") {
		t.Fatalf("expected missing deeper /opt/app parent mount:\n%s", fstab)
	}

	// Longest-prefix translation checks:
	if got, ok := tbl.TranslatePOSIX("/bin/sh.exe"); !ok || !strings.EqualFold(got, filepath.Join(root, "usr", "bin", "sh.exe")) {
		t.Fatalf("TranslatePOSIX(/bin/sh.exe) = %q (%v)", got, ok)
	}
	if got, ok := tbl.TranslatePOSIX("/var/lib/db/pg.conf"); !ok || !strings.EqualFold(got, filepath.Join(volSpace, "pg.conf")) {
		t.Fatalf("TranslatePOSIX(/var/lib/db/pg.conf) = %q (%v)", got, ok)
	}
	if got, ok := tbl.TranslatePOSIX("/home/user/.bashrc"); !ok || !strings.EqualFold(got, filepath.Join(data, "home", ".bashrc")) {
		t.Fatalf("TranslatePOSIX(/home/user/.bashrc) = %q (%v)", got, ok)
	}
	if got, ok := tbl.TranslatePOSIX("/usr/lib/foo"); !ok || !strings.EqualFold(got, filepath.Join(deploy, "usr", "lib", "foo")) {
		t.Fatalf("TranslatePOSIX(/usr/lib/foo) = %q (%v)", got, ok)
	}
}

func TestPrepareRootPreconditionAndCopyFallback(t *testing.T) {
	base := t.TempDir()
	deploy := filepath.Join(base, "deploy", "deadbeef")
	usrBin := filepath.Join(deploy, "usr", "bin")
	if err := os.MkdirAll(filepath.Join(usrBin, "core_perl"), 0o755); err != nil {
		t.Fatal(err)
	}
	dll := filepath.Join(usrBin, "msys-2.0.dll")
	perl := filepath.Join(usrBin, "core_perl", "prove")
	if err := os.WriteFile(dll, []byte("dll-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(perl, []byte("perl-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = acl.Unprotect(deploy)
		_ = mounts.RemoveTree(deploy)
	})

	containerDir := filepath.Join(base, "containers", "c1")
	dataDir := filepath.Join(containerDir, "data")
	rootDir := filepath.Join(containerDir, "root")
	if err := os.MkdirAll(filepath.Join(dataDir, "posix", "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "posix", "etc", "passwd"), []byte("user:*:1000:1000::/home/user:/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tbl, err := BuildMountTable(deploy, rootDir, dataDir, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Failed acl.Protect must fail Prepare and leave NO root\ directory.
	err = Prepare(PrepareOptions{
		DeployDir:    deploy,
		ContainerDir: containerDir,
		DataDir:      dataDir,
		Table:        tbl,
		Hooks: Hooks{
			Protect: func(string) error { return errors.New("injected protect failure") },
		},
	})
	if err == nil {
		t.Fatal("expected Prepare to fail on Protect failure")
	}
	if _, statErr := os.Stat(rootDir); !os.IsNotExist(statErr) {
		t.Fatalf("root\\ should not exist after failed Prepare")
	}

	// 2. Normal Prepare pins deploy\usr\bin, hardlinks root\usr\bin, syncs passwd + nsswitch, writes fstab.
	if err := Prepare(PrepareOptions{
		DeployDir:    deploy,
		ContainerDir: containerDir,
		DataDir:      dataDir,
		Table:        tbl,
	}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	t.Cleanup(func() {
		_ = acl.Unprotect(filepath.Join(rootDir, "usr", "bin"))
		_ = mounts.RemoveTree(rootDir)
	})

	if same, err := win32.SameFile(dll, filepath.Join(rootDir, "usr", "bin", "msys-2.0.dll")); err != nil || !same {
		t.Fatalf("root msys-2.0.dll not hardlinked to deploy: %v, %v", same, err)
	}
	if same, err := win32.SameFile(perl, filepath.Join(rootDir, "usr", "bin", "core_perl", "prove")); err != nil || !same {
		t.Fatalf("root core_perl/prove not hardlinked to deploy: %v, %v", same, err)
	}
	if nss, err := os.ReadFile(filepath.Join(rootDir, "etc", "nsswitch.conf")); err != nil || !strings.Contains(string(nss), "db_home: /home/user") {
		t.Fatalf("root nsswitch.conf missing db_home: %q (%v)", string(nss), err)
	}
	if pw, err := os.ReadFile(filepath.Join(rootDir, "etc", "passwd")); err != nil || !strings.Contains(string(pw), "user:*:1000") {
		t.Fatalf("root passwd not synced: %q (%v)", string(pw), err)
	}

	// 3. ERROR_TOO_MANY_LINKS fallback copies + pins file in a second container.
	c2Dir := filepath.Join(base, "containers", "c2")
	c2Data := filepath.Join(c2Dir, "data")
	c2Root := filepath.Join(c2Dir, "root")
	if err := os.MkdirAll(c2Data, 0o755); err != nil {
		t.Fatal(err)
	}
	tbl2, err := BuildMountTable(deploy, c2Root, c2Data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Prepare(PrepareOptions{
		DeployDir:    deploy,
		ContainerDir: c2Dir,
		DataDir:      c2Data,
		Table:        tbl2,
		Hooks: Hooks{
			HardLink: func(linkPath, existingPath string) error {
				return syscall.Errno(win32.ERROR_TOO_MANY_LINKS)
			},
		},
	}); err != nil {
		t.Fatalf("Prepare with ERROR_TOO_MANY_LINKS fallback failed: %v", err)
	}
	t.Cleanup(func() {
		_ = acl.Unprotect(filepath.Join(c2Root, "usr", "bin"))
		_ = mounts.RemoveTree(c2Root)
	})
	copiedDll := filepath.Join(c2Root, "usr", "bin", "msys-2.0.dll")
	if same, err := win32.SameFile(dll, copiedDll); err != nil || same {
		t.Fatalf("expected copied fallback file to have distinct identity, same=%v err=%v", same, err)
	}
	if ok, err := acl.IsPinned(copiedDll); err != nil || !ok {
		t.Fatalf("expected copied fallback file to be pinned, ok=%v err=%v", ok, err)
	}
}
