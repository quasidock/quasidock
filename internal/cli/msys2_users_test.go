package cli

import (
	"archive/tar"
	"bytes"
	stdcontext "context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/acl"
	"github.com/quasidock/quasidock/internal/mounts"
)

func TestMSYS2FakeUsersEndToEnd(t *testing.T) {
	msysUsrBin := `C:\msys64\usr\bin`
	if _, err := os.Stat(filepath.Join(msysUsrBin, "msys-2.0.dll")); err != nil {
		t.Skip("C:\\msys64 not installed; skipping live MSYS2 fake-user end-to-end test")
	}

	binary, _, _ := buildContainerTestBinaries(t)
	storeRoot := t.TempDir()
	t.Cleanup(func() {
		deployRoot := filepath.Join(storeRoot, "deploy")
		entries, _ := os.ReadDir(deployRoot)
		for _, entry := range entries {
			if entry.IsDir() {
				sub := filepath.Join(deployRoot, entry.Name())
				_ = acl.Unprotect(sub)
				_ = mounts.RemoveTree(sub)
			}
		}
	})

	call := func(args ...string) (string, string, int) {
		t.Helper()
		deadline, cancel := stdcontext.WithTimeout(stdcontext.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(deadline, binary, args...)
		cmd.Env = append(os.Environ(), "QUASIDOCK_HOME="+storeRoot)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		err := cmd.Run()
		if err == nil {
			return out.String(), stderr.String(), 0
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return out.String(), stderr.String(), exit.ExitCode()
		}
		return out.String(), stderr.String() + err.Error(), -1
	}
	must := func(args ...string) string {
		t.Helper()
		out, stderr, code := call(args...)
		if code != 0 {
			t.Fatalf("quasidock %v failed (code %d):\nstdout:\n%s\nstderr:\n%s", args, code, out, stderr)
		}
		return out
	}

	// 1. Pack a minimal real MSYS2 base tar from C:\msys64\usr\bin and build msys2:minimal.
	baseDir := t.TempDir()
	tarPath := filepath.Join(baseDir, "msys2-tiny.tar")
	tf, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(tf)
	tools := []string{
		"msys-2.0.dll", "msys-intl-8.dll", "msys-iconv-2.dll", "msys-gcc_s-seh-1.dll",
		"msys-readline8.dll", "msys-ncursesw6.dll", "msys-gmp-10.dll", "msys-mpfr-6.dll",
		"msys-argp-0.dll", "msys-pcre2-8-0.dll",
		"bash.exe", "sh.exe", "awk.exe", "gawk.exe", "id.exe", "whoami.exe",
		"getent.exe", "chown.exe", "cat.exe", "cut.exe", "mkdir.exe", "mv.exe",
		"rm.exe", "touch.exe", "dirname.exe", "grep.exe", "sleep.exe",
	}
	for _, f := range tools {
		src := filepath.Join(msysUsrBin, f)
		info, statErr := os.Stat(src)
		if statErr != nil {
			continue
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: "usr/bin/" + f,
			Mode: 0o755,
			Size: info.Size(),
		}); err != nil {
			t.Fatal(err)
		}
		in, err := os.Open(src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, in); err != nil {
			_ = in.Close()
			t.Fatal(err)
		}
		_ = in.Close()
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tf.Close(); err != nil {
		t.Fatal(err)
	}

	baseRecipe := `{
  "id": "msys2",
  "version": "minimal",
  "rootfs": "msys2",
  "entrypoint": ["/usr/bin/bash"],
  "path": ["usr/bin"],
  "permissions": { "sandbox": "low" },
  "stages": [
    { "name": "base", "sources": [{ "path": "msys2-tiny.tar" }] }
  ]
}`
	baseRecipePath := filepath.Join(baseDir, "msys2.json")
	if err := os.WriteFile(baseRecipePath, []byte(baseRecipe), 0o644); err != nil {
		t.Fatal(err)
	}
	must("build", baseRecipePath)
	must("tag", "msys2", "msys2:minimal")

	// 2. Build a Dockerfile exercising useradd, usermod, chown, USER during RUN, COPY --chown, and runtime USER.
	appDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(appDir, "data.txt"), []byte("hello-copy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dockerfileSrc := `FROM msys2:minimal
RUN useradd -m -u 1001 -s /usr/bin/bash appuser && \
    usermod -aG staff appuser && \
    chown appuser:appuser /home/appuser
USER appuser
RUN echo "build=$(whoami):$(id -u):$(id -g):$HOME" > /home/appuser/build.txt
COPY --chown=appuser:appuser data.txt /home/appuser/data.txt
CMD ["/usr/bin/bash", "-c", "echo run=$(whoami):$(id -u):$(id -g):$HOME && cat /home/appuser/build.txt && cat /home/appuser/data.txt"]
`
	if err := os.WriteFile(filepath.Join(appDir, "Dockerfile"), []byte(dockerfileSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	must("build", appDir)
	appID := strings.ToLower(filepath.Base(appDir))

	// 3. Inspect image config carries User=appuser.
	inspectOut := must("image", "inspect", appID)
	var inspected []struct {
		Config struct {
			User string
		}
		Quasidock struct {
			User string
		}
	}
	if err := json.Unmarshal([]byte(inspectOut), &inspected); err != nil || len(inspected) != 1 {
		t.Fatalf("inspect parse failed: %v\n%s", err, inspectOut)
	}
	if inspected[0].Config.User != "appuser" || inspected[0].Quasidock.User != "appuser" {
		t.Fatalf("expected inspected User=appuser, got Config=%q Quasidock=%q", inspected[0].Config.User, inspected[0].Quasidock.User)
	}

	// 4. Default run uses Dockerfile USER appuser and sees /home/appuser files seeded from build.
	runDefault := must("run", "--rm", appID)
	if !strings.Contains(runDefault, "run=appuser:1001:1001:/home/appuser") ||
		!strings.Contains(runDefault, "build=appuser:1001:1001:/home/appuser") ||
		!strings.Contains(runDefault, "hello-copy") {
		t.Fatalf("unexpected default run output:\n%s", runDefault)
	}

	// 5. Runtime -u overrides: root (with writable /root), www-data:staff, numeric 2345:6789, and unknown user failure.
	runRoot := must("run", "--rm", "-u", "root", appID, "/usr/bin/bash", "-c", "echo ok > /root/test.txt && echo $(whoami):$(id -u):$(id -g):$HOME && cat /root/test.txt")
	if !strings.Contains(runRoot, "root:0:0:/root") || !strings.Contains(runRoot, "ok") {
		t.Fatalf("unexpected -u root output:\n%s", runRoot)
	}
	runWww := must("run", "--rm", "-u", "www-data:staff", appID, "/usr/bin/bash", "-c", "echo $(whoami):$(id -u):$(id -g):$(id -gn):$HOME")
	if strings.TrimSpace(runWww) != "www-data:33:50:staff:/var/www" {
		t.Fatalf("unexpected -u www-data:staff output: %q", runWww)
	}
	runNum := must("run", "--rm", "-u", "2345:6789", appID, "/usr/bin/bash", "-c", "echo $(id -u):$(id -g):$HOME:${USER:-unset}")
	if strings.TrimSpace(runNum) != "2345:6789:/:unset" {
		t.Fatalf("unexpected -u 2345:6789 output: %q", runNum)
	}
	if _, stderr, code := call("run", "--rm", "-u", "no-such-user", appID, "/usr/bin/bash", "-c", "id"); code == 0 || !strings.Contains(stderr, "no-such-user") {
		t.Fatalf("expected unknown user to fail, code=%d stderr=%q", code, stderr)
	}

	// 6. Detached container + exec (same user, exec -u root isolated root-u, runtime useradd + immediate exec -u bob).
	must("run", "-d", "--name", "live-users", appID, "/usr/bin/sleep", "60")
	t.Cleanup(func() {
		_, _, _ = call("rm", "-f", "live-users")
	})

	execDefault := must("exec", "live-users", "/usr/bin/bash", "-c", "echo $(whoami):$(id -u):$(id -g):$HOME")
	if strings.TrimSpace(execDefault) != "appuser:1001:1001:/home/appuser" {
		t.Fatalf("unexpected default exec output: %q", execDefault)
	}
	execRoot := must("exec", "-u", "root", "live-users", "/usr/bin/bash", "-c", "echo $(whoami):$(id -u):$(id -g):$HOME")
	if strings.TrimSpace(execRoot) != "root:0:0:/root" {
		t.Fatalf("unexpected exec -u root output: %q", execRoot)
	}
	// Create bob at runtime as root, then immediately exec -u bob and verify main root also sees bob.
	must("exec", "-u", "root", "live-users", "useradd", "-m", "-u", "1002", "-s", "/usr/bin/bash", "bob")
	execBob := must("exec", "-u", "bob", "live-users", "/usr/bin/bash", "-c", "echo $(whoami):$(id -u):$(id -g):$HOME")
	if strings.TrimSpace(execBob) != "bob:1002:1002:/home/bob" {
		t.Fatalf("unexpected exec -u bob output: %q", execBob)
	}
	execMainSeesBob := must("exec", "live-users", "getent", "passwd", "bob")
	if !strings.Contains(execMainSeesBob, "bob:x:1002:1002:") {
		t.Fatalf("main root did not see runtime-added bob:\n%s", execMainSeesBob)
	}
	// Main container /etc/passwd must never contain host Windows SIDs.
	etcPasswd := must("exec", "live-users", "cat", "/etc/passwd")
	if strings.Contains(etcPasswd, "S-1-5-") {
		t.Fatalf("container /etc/passwd leaked Windows SID:\n%s", etcPasswd)
	}

	// 7. Commit with --change "USER bob" and run the committed image.
	must("commit", "--change", "USER bob", "live-users", "committed-users:1")
	runCommitted := must("run", "--rm", "committed-users:1", "/usr/bin/bash", "-c", "echo $(whoami):$(id -u):$(id -g):$HOME")
	if strings.TrimSpace(runCommitted) != "bob:1002:1002:/home/bob" {
		t.Fatalf("unexpected committed image user output: %q", runCommitted)
	}

	// 8. Removal cleanly deletes both root\ and root-u\.
	must("rm", "-f", "live-users")
}
