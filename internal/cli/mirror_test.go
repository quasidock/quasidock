package cli

import (
	"archive/tar"
	"bytes"
	stdcontext "context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/mirrors"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/testregistry"
	"github.com/quasidock/quasidock/internal/win32"
)

func mirrorFixtureImage(t *testing.T, reg *testregistry.Registry, repo, version, id string) string {
	t.Helper()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	payload := []byte("stub")
	if err := tw.WriteHeader(&tar.Header{Name: "app.exe", Mode: 0o755, Size: int64(len(payload)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	layer := oci.Descriptor{MediaType: oci.MediaTypeLayerTar, Digest: reg.PutBlob(archive.Bytes()), Size: int64(archive.Len())}
	cfg := oci.AppConfig{
		ID:          id,
		Version:     version,
		Entrypoint:  []string{"app.exe"},
		Permissions: oci.Permissions{Sandbox: oci.SandboxSoft},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc := oci.Descriptor{MediaType: oci.MediaTypeConfig, Digest: reg.PutBlob(cfgBytes), Size: int64(len(cfgBytes))}
	mBytes, err := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeManifest, Config: cfgDesc, Layers: []oci.Descriptor{layer}})
	if err != nil {
		t.Fatal(err)
	}
	return reg.PutManifest(repo, version, mBytes)
}

func TestMirrorCLI(t *testing.T) {
	ctx, out := fixtureCLI(t)
	var stderr bytes.Buffer
	ctx.Stderr = &stderr
	ctx.Store.Diagnostics = &stderr
	t.Setenv("QUASIDOCK_HOME", ctx.Store.Root)

	run := func(args ...string) (string, string, error) {
		out.Reset()
		stderr.Reset()
		code, err := Dispatch(ctx, args)
		if err != nil && code == 0 {
			t.Fatalf("%v: err=%v with code 0", args, err)
		}
		return out.String(), stderr.String(), err
	}

	stdout, _, err := run("mirror")
	if err != nil || !strings.Contains(stdout, "docker.io redirect: enabled -> "+mirrors.DefaultRegistry) {
		t.Fatalf("mirror default: out=%q err=%v", stdout, err)
	}

	if _, errOut, err := run("mirror", "add", "axllent/mailpit", "mailpit"); err != nil || !strings.Contains(errOut, "added mirror docker.io/axllent/mailpit -> mailpit") {
		t.Fatalf("mirror add 1: stderr=%q err=%v", errOut, err)
	}
	if _, errOut, err := run("mirror", "add", "ddev/*", "ghcr.io/myorg/ddev"); err != nil || !strings.Contains(errOut, "added mirror docker.io/ddev -> ghcr.io/myorg/ddev") {
		t.Fatalf("mirror add 2: stderr=%q err=%v", errOut, err)
	}

	stdout, _, err = run("mirror", "ls")
	if err != nil || !strings.Contains(stdout, "docker.io/axllent/mailpit -> mailpit") || !strings.Contains(stdout, "docker.io/ddev -> ghcr.io/myorg/ddev") {
		t.Fatalf("mirror ls: out=%q err=%v", stdout, err)
	}

	stdout, _, err = run("mirror", "resolve", "axllent/mailpit:v1")
	if err != nil || !strings.Contains(stdout, "docker.io/axllent/mailpit:v1 -> "+mirrors.DefaultRegistry+"/mailpit:v1") {
		t.Fatalf("mirror resolve custom: out=%q err=%v", stdout, err)
	}
	stdout, _, err = run("mirror", "resolve", "ddev/web:1")
	if err != nil || !strings.Contains(stdout, "docker.io/ddev/web:1 -> ghcr.io/myorg/ddev/web:1") {
		t.Fatalf("mirror resolve prefix: out=%q err=%v", stdout, err)
	}
	stdout, _, err = run("mirror", "resolve", "docker.io/library/node:24")
	if err != nil || !strings.Contains(stdout, "docker.io/library/node:24 -> "+mirrors.DefaultRegistry+"/node:24") {
		t.Fatalf("mirror resolve hub: out=%q err=%v", stdout, err)
	}

	if _, errOut, err := run("mirror", "dockerhub", "off"); err != nil || !strings.Contains(errOut, "docker.io redirect: disabled") {
		t.Fatalf("mirror dockerhub off: stderr=%q err=%v", errOut, err)
	}
	stdout, _, err = run("mirror", "resolve", "docker.io/library/node:24")
	if err != nil || strings.TrimSpace(stdout) != "docker.io/library/node:24 (direct)" {
		t.Fatalf("mirror resolve disabled: out=%q err=%v", stdout, err)
	}
	if _, errOut, err := run("mirror", "dockerhub", "on"); err != nil || !strings.Contains(errOut, "docker.io redirect: enabled") {
		t.Fatalf("mirror dockerhub on: stderr=%q err=%v", errOut, err)
	}

	if _, errOut, err := run("mirror", "rm", "ddev/*"); err != nil || !strings.Contains(errOut, "removed mirror docker.io/ddev -> ghcr.io/myorg/ddev") {
		t.Fatalf("mirror rm: stderr=%q err=%v", errOut, err)
	}

	for _, bad := range [][]string{
		{"mirror", "add", "ddev/*", "bad/target"},
		{"mirror", "rm", "ddev/*"},
		{"mirror", "dockerhub", "maybe"},
	} {
		if _, _, err := run(bad...); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}
}

func TestDockerHubPullInspectCreateImagesRemove(t *testing.T) {
	ctx, out := fixtureCLI(t)
	var stderr bytes.Buffer
	ctx.Stderr = &stderr
	ctx.Store.Diagnostics = &stderr
	t.Setenv("QUASIDOCK_HOME", ctx.Store.Root)

	reg := testregistry.New()
	t.Cleanup(reg.Close)
	ctx.Env["QUASIDOCK_REGISTRY"] = reg.Host() + "/quasidock"
	mirrorFixtureImage(t, reg, "quasidock/app", "1", "app")
	mirrorFixtureImage(t, reg, "quasidock/ddev/app", "1", "ddev-app")

	for _, ref := range []string{
		"docker.io/library/app:1",
		"library/app:1",
		"docker.io/app:1",
		"index.docker.io/library/app:1",
		"ddev/app:1",
	} {
		stderr.Reset()
		if code, err := Dispatch(ctx, []string{"pull", ref}); err != nil || code != 0 {
			t.Fatalf("pull %s: code=%d err=%v stderr=%s", ref, code, err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "redirecting ") {
			t.Fatalf("pull %s did not log redirect: %q", ref, stderr.String())
		}
	}

	for _, ref := range []string{"docker.io/library/app:1", "library/app:1", "ddev/app:1"} {
		out.Reset()
		if code, err := Dispatch(ctx, []string{"inspect", "-f", "{{.Id}}", ref}); err != nil || code != 0 || !strings.HasPrefix(out.String(), "sha256:") {
			t.Fatalf("inspect %s: code=%d out=%q err=%v", ref, code, out.String(), err)
		}
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"images", "-f", "reference=ddev/app:*", "--format", "{{.Repository}}:{{.Tag}}"}); err != nil || code != 0 {
		t.Fatalf("images filter ddev/app: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "docker.io/ddev/app:1") {
		t.Fatalf("images filter ddev/app output = %q", out.String())
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"images", "-f", "reference=app:*", "--format", "{{.Repository}}:{{.Tag}}"}); err != nil || code != 0 {
		t.Fatalf("images filter app: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "docker.io/library/app:1") {
		t.Fatalf("images filter app output = %q", out.String())
	}

	// create --pull=never resolves redirected local images by original Docker Hub names.
	for i, ref := range []string{"docker.io/library/app:1", "ddev/app:1"} {
		name := fmt.Sprintf("ctr-hub-%d", i)
		out.Reset()
		if code, err := Dispatch(ctx, []string{"create", "--pull=never", "--name", name, ref}); err != nil || code != 0 {
			t.Fatalf("create %s: code=%d err=%v", ref, code, err)
		}
		if code, err := Dispatch(ctx, []string{"rm", name}); err != nil || code != 0 {
			t.Fatalf("rm %s: code=%d err=%v", name, code, err)
		}
	}

	// Untagging original Docker Hub alias and then redirected name works cleanly.
	for _, ref := range []string{"ddev/app:1", reg.Host() + "/quasidock/ddev/app:1", "docker.io/library/app:1", reg.Host() + "/quasidock/app:1"} {
		if code, err := Dispatch(ctx, []string{"rmi", ref}); err != nil || code != 0 {
			t.Fatalf("rmi %s: code=%d err=%v", ref, code, err)
		}
	}
}

func TestCustomMirrorFlagsAndOptOut(t *testing.T) {
	ctx, out := fixtureCLI(t)
	var stderr bytes.Buffer
	ctx.Stderr = &stderr
	ctx.Store.Diagnostics = &stderr
	t.Setenv("QUASIDOCK_HOME", ctx.Store.Root)

	reg := testregistry.New()
	t.Cleanup(reg.Close)
	ctx.Env["QUASIDOCK_REGISTRY"] = reg.Host() + "/quasidock"
	mirrorFixtureImage(t, reg, "quasidock/app", "1", "app")

	// --mirror persistent flag applies without leaking to subsequent Dispatch calls.
	stderr.Reset()
	if code, err := Dispatch(ctx, []string{"pull", "--mirror", "axllent/mailpit=app", "axllent/mailpit:1"}); err != nil || code != 0 {
		t.Fatalf("pull with --mirror: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "redirecting docker.io/axllent/mailpit:1 -> "+reg.Host()+"/quasidock/app:1") {
		t.Fatalf("--mirror pull stderr = %q", stderr.String())
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"mirror", "resolve", "axllent/mailpit:1"}); err != nil || code != 0 {
		t.Fatalf("mirror resolve after --mirror: code=%d err=%v", code, err)
	}
	if strings.Contains(out.String(), "/app:1") {
		t.Fatalf("--mirror leaked across Dispatch calls: %q", out.String())
	}

	// QUASIDOCK_REGISTRY_MIRRORS env var works across Dispatch.
	ctx.Env[mirrors.RegistryMirrorsVar] = "ghcr.io/upstream/tool=app"
	stderr.Reset()
	if code, err := Dispatch(ctx, []string{"pull", "ghcr.io/upstream/tool:1"}); err != nil || code != 0 {
		t.Fatalf("pull with env mirror: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "redirecting ghcr.io/upstream/tool:1 -> "+reg.Host()+"/quasidock/app:1") {
		t.Fatalf("env mirror pull stderr = %q", stderr.String())
	}

	// Identity pass-through suppresses built-in Docker Hub redirect without disabling the flag.
	if _, _, err := mirrors.AddRule(ctx.Store.Root, "docker.io/myorg", "docker.io/myorg"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code, err := Dispatch(ctx, []string{"mirror", "resolve", "myorg/tool:1"}); err != nil || code != 0 {
		t.Fatalf("mirror resolve identity: code=%d err=%v", code, err)
	}
	if strings.TrimSpace(out.String()) != "docker.io/myorg/tool:1 (direct)" {
		t.Fatalf("identity rule output = %q", out.String())
	}

	// --dockerhub-redirect=false disables automatic redirection without leaking.
	out.Reset()
	if code, err := Dispatch(ctx, []string{"--dockerhub-redirect=false", "mirror", "resolve", "docker.io/library/app:1"}); err != nil || code != 0 {
		t.Fatalf("mirror resolve with --dockerhub-redirect=false: code=%d err=%v", code, err)
	}
	if strings.TrimSpace(out.String()) != "docker.io/library/app:1 (direct)" {
		t.Fatalf("--dockerhub-redirect=false output = %q", out.String())
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"mirror", "resolve", "docker.io/library/app:1"}); err != nil || code != 0 {
		t.Fatalf("mirror resolve after flag: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "-> "+reg.Host()+"/quasidock/app:1") {
		t.Fatalf("--dockerhub-redirect=false leaked across Dispatch calls: %q", out.String())
	}
}

func TestComposePullDockerHubRedirect(t *testing.T) {
	ctx, _ := fixtureCLI(t)
	var stderr bytes.Buffer
	ctx.Stderr = &stderr
	t.Setenv("QUASIDOCK_HOME", ctx.Store.Root)

	reg := testregistry.New()
	t.Cleanup(reg.Close)
	ctx.Env["QUASIDOCK_REGISTRY"] = reg.Host() + "/quasidock"
	mirrorFixtureImage(t, reg, "quasidock/app", "1", "app")
	mirrorFixtureImage(t, reg, "quasidock/ddev/app", "1", "ddev-app")

	dir := t.TempDir()
	composeFile := filepath.Join(dir, "compose.yaml")
	body := "services:\n  web:\n    image: docker.io/library/app:1\n  sidecar:\n    image: ddev/app:1\n"
	if err := os.WriteFile(composeFile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	if code, err := Dispatch(ctx, []string{"compose", "-f", composeFile, "pull"}); err != nil || code != 0 {
		t.Fatalf("compose pull: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	for _, ref := range []string{"docker.io/library/app:1", "ddev/app:1"} {
		if _, err := ctx.Store.ResolveLocalImage(ctx.Env["QUASIDOCK_REGISTRY"], ref); err != nil {
			t.Fatalf("ResolveLocalImage(%q) after compose pull: %v", ref, err)
		}
	}
}

func TestServeMirrorAndRedirectFlags(t *testing.T) {
	reg := testregistry.New()
	t.Cleanup(reg.Close)
	mirrorFixtureImage(t, reg, "quasidock/app", "1", "app")

	startServe := func(t *testing.T, extraArgs ...string) *http.Client {
		t.Helper()
		ctx, _ := fixtureCLI(t)
		ctx.Stderr = io.Discard
		ctx.Env["QUASIDOCK_REGISTRY"] = reg.Host() + "/quasidock"
		pipeName := fmt.Sprintf(`\\.\pipe\quasidock-mirror-serve-%d-%d`, os.Getpid(), time.Now().UnixNano())
		args := append([]string{"serve", "--pipe", pipeName, "--log-file", filepath.Join(t.TempDir(), "serve.log")}, extraArgs...)
		root := newRootCmd(ctx)
		root.SetArgs(args)
		serveCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
		done := make(chan struct{})
		var serveErr error
		go func() {
			defer close(done)
			serveErr = root.ExecuteContext(serveCtx)
		}()
		t.Cleanup(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out stopping serve")
			}
			if serveErr != nil {
				t.Errorf("serve: %v", serveErr)
			}
		})
		transport := &http.Transport{
			DialContext: func(_ stdcontext.Context, _, _ string) (net.Conn, error) {
				return win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
			},
		}
		t.Cleanup(transport.CloseIdleConnections)
		client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
		// Wait for listener readiness via /_ping.
		deadline := time.Now().Add(5 * time.Second)
		for {
			resp, err := client.Get("http://docker/_ping")
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("serve did not become ready: %v", err)
			}
			time.Sleep(25 * time.Millisecond)
		}
		return client
	}

	// serve --mirror remaps axllent/mailpit -> app.
	client := startServe(t, "--mirror", "axllent/mailpit=app")
	q := url.Values{"fromImage": {"axllent/mailpit"}, "tag": {"1"}}
	resp, err := client.Post("http://docker/images/create?"+q.Encode(), "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Redirecting to "+reg.Host()+"/quasidock/app:1") || !strings.Contains(string(body), "Downloaded newer image") {
		t.Fatalf("serve --mirror pull = %d %s", resp.StatusCode, body)
	}

	// serve --dockerhub-redirect=false disables Docker Hub auto-redirect.
	clientOff := startServe(t, "--dockerhub-redirect=false")
	qOff := url.Values{"fromImage": {"docker.io/library/quasidock-nonexistent"}, "tag": {"1"}}
	respOff, err := clientOff.Post("http://docker/images/create?"+qOff.Encode(), "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	bodyOff, _ := io.ReadAll(respOff.Body)
	_ = respOff.Body.Close()
	if respOff.StatusCode != http.StatusOK || strings.Contains(string(bodyOff), "Redirecting to ") || !strings.Contains(string(bodyOff), `"error"`) {
		t.Fatalf("serve --dockerhub-redirect=false pull = %d %s", respOff.StatusCode, bodyOff)
	}
}
