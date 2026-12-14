package buildkitrpc_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	stdcontext "context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/buildkit/session/upload/uploadprovider"
	"github.com/moby/buildkit/solver/pb"
	"github.com/quasidock/quasidock/internal/buildkitrpc"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerapi"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/testregistry"
	"github.com/quasidock/quasidock/internal/win32"
	"github.com/tonistiigi/fsutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testEnv struct {
	t      *testing.T
	store  *store.Store
	reg    *testregistry.Registry
	pipe   string
	cancel stdcontext.CancelFunc
	done   chan error
}

func startTestEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	reg := testregistry.New()
	t.Cleanup(reg.Close)

	ctx := context.New()
	ctx.Store = st
	ctx.Env["QUASIDOCK_REGISTRY"] = reg.Host() + "/quasidock"
	ctx.Stdout = io.Discard
	ctx.Stderr = io.Discard

	pipeName := fmt.Sprintf(`\\.\pipe\quasidock-buildkitrpc-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	ln, err := win32.ListenPipeWithConfig(pipeName, win32.PipeConfig{
		AllowLowIntegrity: true,
		MessageMode:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	srvCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
	srv := dockerapi.NewServer(ctx, nil)
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(srvCtx, ln.NetListener())
	}()

	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
		entries, _ := os.ReadDir(st.Path("deploy"))
		for _, entry := range entries {
			if entry.IsDir() {
				_, _ = st.DeleteDeployment("sha256:" + entry.Name())
			}
		}
	})

	return &testEnv{
		t:      t,
		store:  st,
		reg:    reg,
		pipe:   pipeName,
		cancel: cancel,
		done:   done,
	}
}

type bufferedDialConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedDialConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func dialHijackPipe(ctx stdcontext.Context, pipeName, path, proto string, meta map[string][]string) (net.Conn, error) {
	conn, err := win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker"+path, http.NoBody)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", proto)
	for k, vals := range meta {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("upgrade %s failed with status %d", path, resp.StatusCode)
	}
	if n := br.Buffered(); n > 0 {
		return &bufferedDialConn{
			Conn: conn,
			r:    io.MultiReader(io.LimitReader(br, int64(n)), conn),
		}, nil
	}
	return conn, nil
}

func (e *testEnv) newClient(t *testing.T, withHTTPSession bool) *client.Client {
	t.Helper()
	opts := []client.ClientOpt{
		client.WithContextDialer(func(ctx stdcontext.Context, _ string) (net.Conn, error) {
			return dialHijackPipe(ctx, e.pipe, "/v1.47/grpc", "h2c", nil)
		}),
	}
	if withHTTPSession {
		opts = append(opts, client.WithSessionDialer(func(ctx stdcontext.Context, proto string, meta map[string][]string) (net.Conn, error) {
			return dialHijackPipe(ctx, e.pipe, "/v1.47/session", proto, meta)
		}))
	}
	c, err := client.New(stdcontext.Background(), "", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func publishNativeBaseImage(t *testing.T, reg *testregistry.Registry, repo, tag, appID, ver string) string {
	t.Helper()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	content := []byte("@echo off\r\nif not \"%API_KEY%\"==\"\" echo %API_KEY%>%PREFIX%\\secret.txt\r\n")
	if err := tw.WriteHeader(&tar.Header{Name: "app.cmd", Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	layer := oci.Descriptor{
		MediaType: oci.MediaTypeLayerTar,
		Digest:    reg.PutBlob(archive.Bytes()),
		Size:      int64(archive.Len()),
	}
	cfg := oci.AppConfig{
		ID:         appID,
		Version:    ver,
		Entrypoint: []string{"app.cmd"},
		Path:       []string{"."},
	}
	cfgBytes, err := oci.ToJSON(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc := oci.Descriptor{
		MediaType: oci.MediaTypeConfigV4,
		Digest:    reg.PutBlob(cfgBytes),
		Size:      int64(len(cfgBytes)),
	}
	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        []oci.Descriptor{layer},
	}
	manifestBytes, err := oci.ToJSON(manifest)
	if err != nil {
		t.Fatal(err)
	}
	reg.PutManifest(repo, tag, manifestBytes)
	return reg.Host() + "/" + repo + ":" + tag
}

func writeTestContext(t *testing.T, dockerfile string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestBuildKitHTTPUpgradeValidation(t *testing.T) {
	env := startTestEnv(t)
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ stdcontext.Context, _, _ string) (net.Conn, error) {
				return win32.DialPipeMessage(env.pipe, time.Now().Add(5*time.Second))
			},
		},
		Timeout: 5 * time.Second,
	}

	cases := []struct {
		path    string
		headers map[string]string
		want    int
	}{
		{"/grpc", nil, http.StatusBadRequest},
		{"/v1.47/grpc", map[string]string{"Upgrade": "websocket"}, http.StatusBadRequest},
		{"/session", map[string]string{"Upgrade": "h2c"}, http.StatusBadRequest},
		{"/v1.47/session", map[string]string{"Upgrade": "h2c"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		req, err := http.NewRequest(http.MethodPost, "http://docker"+tc.path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("POST %s status = %d, want %d", tc.path, resp.StatusCode, tc.want)
		}
	}

	// Verify unversioned /grpc upgrade also succeeds.
	conn, err := dialHijackPipe(stdcontext.Background(), env.pipe, "/grpc", "h2c", nil)
	if err != nil {
		t.Fatalf("unversioned /grpc upgrade failed: %v", err)
	}
	_ = conn.Close()
}

func TestBuildKitHTTPSessionEndsOnDisconnect(t *testing.T) {
	srv, err := buildkitrpc.New(context.New())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	sessionDone := make(chan struct{})
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(sessionDone)
		srv.HandleSession(w, r)
	}))
	defer httpSrv.Close()
	conn, err := net.DialTimeout("tcp", httpSrv.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, httpSrv.URL+"/session", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("X-Docker-Expose-Session-Uuid", "disconnect-test")
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("session upgrade returned %s", resp.Status)
	}
	if _, err := reader.ReadByte(); err != nil {
		t.Fatalf("waiting for the HTTP/2 preface: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sessionDone:
	case <-time.After(3 * time.Second):
		t.Fatal("session handler stayed active after the peer disconnected")
	}
}

func TestBuildKitInfoAndListWorkers(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)
	ctx := stdcontext.Background()

	info, err := c.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.BuildkitVersion.Package != "github.com/quasidock/quasidock" {
		t.Fatalf("unexpected package: %+v", info.BuildkitVersion)
	}

	workers, err := c.ListWorkers(ctx)
	if err != nil {
		t.Fatalf("ListWorkers: %v", err)
	}
	if len(workers) != 1 || len(workers[0].Platforms) != 1 {
		t.Fatalf("unexpected workers: %+v", workers)
	}
	p := workers[0].Platforms[0]
	if p.OS != "windows" || p.Architecture != "amd64" {
		t.Fatalf("unexpected worker platform: %+v", p)
	}
	if workers[0].Labels["org.mobyproject.buildkit.worker.snapshotter"] == "" {
		t.Fatalf("missing snapshotter label in %+v", workers[0].Labels)
	}
}

func TestBuildKitDirectSolveAndStatus(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)

	ctxDir := writeTestContext(t, `FROM scratch
ARG GREETING=hi
LABEL org.example.greeting=$GREETING
COPY hello.txt /hello.txt
CMD ["hello.txt"]
`, map[string]string{
		"hello.txt":     "world",
		"ignored.txt":   "skip-me",
		".dockerignore": "ignored.txt\n",
	})

	localFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		t.Fatal(err)
	}
	statusCh := make(chan *client.SolveStatus, 32)
	var statuses []*client.SolveStatus
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		for st := range statusCh {
			statuses = append(statuses, st)
		}
	}()

	res, err := c.Solve(stdcontext.Background(), nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		FrontendAttrs: map[string]string{
			"build-arg:GREETING": "hello-rpc",
			"label:com.test.rpc": "true",
		},
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		Exports: []client.ExportEntry{
			{
				Type:  "moby",
				Attrs: map[string]string{"name": "rpc-direct:latest"},
			},
		},
	}, statusCh)
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	<-statusDone

	if res.ExporterResponse["containerimage.digest"] == "" || res.ExporterResponse["containerimage.config.digest"] == "" {
		t.Fatalf("missing digest fields in ExporterResponse: %+v", res.ExporterResponse)
	}
	if len(statuses) == 0 {
		t.Fatal("expected SolveStatus updates")
	}

	idx, err := env.store.ImageCatalog()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := idx.Resolve(env.reg.Host()+"/quasidock", "rpc-direct:latest")
	if err != nil {
		t.Fatalf("expected rpc-direct:latest in store: %v", err)
	}
	img, err := env.store.ReadImage(ref.ID, ref.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if img.Config.Labels["org.example.greeting"] != "hello-rpc" || img.Config.Labels["com.test.rpc"] != "true" {
		t.Fatalf("unexpected image labels: %+v", img.Config.Labels)
	}
}

func TestBuildKitGatewayBuildFlow(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)
	ctx := stdcontext.Background()

	// 1. Simulate buildx's Internal BuildOpts() capability probe.
	var probeOpts gateway.BuildOpts
	if _, err := c.Build(ctx, client.SolveOpt{Internal: true}, "buildx", func(_ stdcontext.Context, gc gateway.Client) (*gateway.Result, error) {
		probeOpts = gc.BuildOpts()
		return nil, nil
	}, nil); err != nil {
		t.Fatalf("BuildOpts probe failed: %v", err)
	}
	if len(probeOpts.Workers) != 1 {
		t.Fatalf("expected 1 worker in probe BuildOpts, got %+v", probeOpts.Workers)
	}

	// 2. Full LLBBridge gateway build (Solve -> Evaluate -> Return).
	ctxDir := writeTestContext(t, "FROM scratch\nCOPY data.txt /data.txt\nCMD [\"data.txt\"]\n", map[string]string{
		"data.txt": "gateway-ok",
	})
	localFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		t.Fatal(err)
	}

	res, err := c.Build(ctx, client.SolveOpt{
		FrontendAttrs: map[string]string{},
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		Exports: []client.ExportEntry{
			{
				Type:  "moby",
				Attrs: map[string]string{"name": "rpc-gw:v1"},
			},
		},
	}, "buildx", func(ctx stdcontext.Context, gc gateway.Client) (*gateway.Result, error) {
		sr, err := gc.Solve(ctx, gateway.SolveRequest{
			Frontend:    "dockerfile.v0",
			FrontendOpt: gc.BuildOpts().Opts,
		})
		if err != nil {
			return nil, err
		}
		ref, err := sr.SingleRef()
		if err != nil {
			return nil, err
		}
		if err := ref.Evaluate(ctx); err != nil {
			return nil, err
		}
		return sr, nil
	}, nil)
	if err != nil {
		t.Fatalf("gateway Build failed: %v", err)
	}
	if res.ExporterResponse["containerimage.digest"] == "" {
		t.Fatalf("missing containerimage.digest: %+v", res.ExporterResponse)
	}

	idx, err := env.store.ImageCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Resolve(env.reg.Host()+"/quasidock", "rpc-gw:v1"); err != nil {
		t.Fatalf("expected rpc-gw:v1 in store: %v", err)
	}
}

func TestBuildKitSessionExporters(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)
	ctx := stdcontext.Background()

	ctxDir := writeTestContext(t, "FROM scratch\nCOPY artifact.txt /out/artifact.txt\nCMD [\"out/artifact.txt\"]\n", map[string]string{
		"artifact.txt": "payload-42",
	})
	localFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		t.Fatal(err)
	}

	// type=local
	localOutDir := filepath.Join(t.TempDir(), "out-local")
	if _, err := c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		Exports: []client.ExportEntry{
			{Type: client.ExporterLocal, OutputDir: localOutDir},
		},
	}, nil); err != nil {
		t.Fatalf("local export: %v", err)
	}
	gotLocal, err := os.ReadFile(filepath.Join(localOutDir, "out", "artifact.txt"))
	if err != nil || string(gotLocal) != "payload-42" {
		t.Fatalf("local export content = %q, err=%v", gotLocal, err)
	}

	// type=tar, type=oci, type=docker (archive)
	for _, expType := range []string{client.ExporterTar, client.ExporterOCI, client.ExporterDocker} {
		var buf bytes.Buffer
		attrs := map[string]string{}
		if expType != client.ExporterTar {
			attrs["name"] = "exp-" + expType + ":v1"
		}
		if _, err := c.Solve(ctx, nil, client.SolveOpt{
			Frontend: "dockerfile.v0",
			LocalMounts: map[string]fsutil.FS{
				"context":    localFS,
				"dockerfile": localFS,
			},
			Exports: []client.ExportEntry{
				{
					Type:  expType,
					Attrs: attrs,
					Output: func(_ map[string]string) (io.WriteCloser, error) {
						return &nopWriteCloser{Writer: &buf}, nil
					},
				},
			},
		}, nil); err != nil {
			t.Fatalf("%s export: %v", expType, err)
		}
		tr := tar.NewReader(&buf)
		if _, err := tr.Next(); err != nil {
			t.Fatalf("%s export did not produce a valid tar stream: %v", expType, err)
		}
	}

	// type=image with push=true -> testregistry
	pushTag := env.reg.Host() + "/team/pushed:v1"
	if _, err := c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		Exports: []client.ExportEntry{
			{
				Type:  client.ExporterImage,
				Attrs: map[string]string{"name": pushTag, "push": "true"},
			},
		},
	}, nil); err != nil {
		t.Fatalf("image push export: %v", err)
	}

	// cacheonly
	if _, err := c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		Exports: []client.ExportEntry{
			{Type: "cacheonly"},
		},
	}, nil); err != nil {
		t.Fatalf("cacheonly export: %v", err)
	}
}

func publishDummyBusybox(t *testing.T, reg *testregistry.Registry) {
	t.Helper()
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "main.go")
	exeFile := filepath.Join(srcDir, "busybox.exe")
	src := `package main
import (
	"os"
	"path/filepath"
)
func main() {
	if v := os.Getenv("API_KEY"); v != "" {
		_ = os.WriteFile(filepath.Join(os.Getenv("PREFIX"), "secret.txt"), []byte(v), 0o644)
	}
}
`
	if err := os.WriteFile(srcFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", exeFile, srcFile).CombinedOutput(); err != nil {
		t.Fatalf("compiling dummy busybox: %v\n%s", err, out)
	}
	exeBytes, err := os.ReadFile(exeFile)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(&tar.Header{Name: "busybox.exe", Mode: 0o755, Size: int64(len(exeBytes)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(exeBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	layer := oci.Descriptor{
		MediaType: oci.MediaTypeLayerTar,
		Digest:    reg.PutBlob(archive.Bytes()),
		Size:      int64(archive.Len()),
	}
	cfg := oci.AppConfig{
		ID:         "busybox",
		Version:    "1.37.0",
		Entrypoint: []string{"busybox.exe"},
		Path:       []string{"."},
	}
	cfgBytes, err := oci.ToJSON(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc := oci.Descriptor{
		MediaType: oci.MediaTypeConfigV4,
		Digest:    reg.PutBlob(cfgBytes),
		Size:      int64(len(cfgBytes)),
	}
	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        []oci.Descriptor{layer},
	}
	manifestBytes, err := oci.ToJSON(manifest)
	if err != nil {
		t.Fatal(err)
	}
	reg.PutManifest("quasidock/busybox", "1.37.0", manifestBytes)
	reg.PutManifest("quasidock/busybox", "latest", manifestBytes)
}

func TestBuildKitSecretsAndNamedContexts(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)
	ctx := stdcontext.Background()

	publishDummyBusybox(t, env.reg)
	baseRef := publishNativeBaseImage(t, env.reg, "quasidock/basetool", "1.0", "basetool", "1.0")

	ctxDir := writeTestContext(t, `FROM toolbase
COPY --from=extra snippet.txt /snippet.txt
RUN --mount=type=secret,id=api,env=API_KEY,required=true app.cmd
CMD ["app.cmd"]
`, map[string]string{})

	extraDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(extraDir, "snippet.txt"), []byte("named-ctx-ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctxFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		t.Fatal(err)
	}
	extraFS, err := fsutil.NewFS(extraDir)
	if err != nil {
		t.Fatal(err)
	}

	secretFile := filepath.Join(t.TempDir(), "api.secret")
	if err := os.WriteFile(secretFile, []byte("super-secret-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	secStore, err := secretsprovider.NewStore([]secretsprovider.Source{{ID: "api", FilePath: secretFile}})
	if err != nil {
		t.Fatal(err)
	}

	localOut := filepath.Join(t.TempDir(), "sec-out")
	statusCh := make(chan *client.SolveStatus, 32)
	var logBuf strings.Builder
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		for st := range statusCh {
			for _, l := range st.Logs {
				logBuf.Write(l.Data)
			}
		}
	}()
	if _, err := c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		FrontendAttrs: map[string]string{
			"context:extra":      "local:extra",
			"context:toolbase":   "docker-image://" + baseRef,
			"image-resolve-mode": "force-pull",
		},
		LocalMounts: map[string]fsutil.FS{
			"context":    ctxFS,
			"dockerfile": ctxFS,
			"extra":      extraFS,
		},
		Session: []session.Attachable{
			secretsprovider.NewSecretProvider(secStore),
		},
		Exports: []client.ExportEntry{
			{Type: client.ExporterLocal, OutputDir: localOut},
		},
	}, statusCh); err != nil {
		<-statusDone
		t.Fatalf("Solve with secrets & named context failed: %v\nlogs:\n%s", err, logBuf.String())
	}
	<-statusDone

	gotSecret, err := os.ReadFile(filepath.Join(localOut, "secret.txt"))
	if err != nil || !strings.Contains(string(gotSecret), "super-secret-value") {
		t.Fatalf("secret output = %q, err=%v", gotSecret, err)
	}
	gotExtra, err := os.ReadFile(filepath.Join(localOut, "snippet.txt"))
	if err != nil || string(gotExtra) != "named-ctx-ok" {
		t.Fatalf("named context output = %q, err=%v", gotExtra, err)
	}

	// Missing required secret must fail cleanly.
	_, err = c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		FrontendAttrs: map[string]string{
			"context:extra":      "local:extra",
			"context:toolbase":   "docker-image://" + baseRef,
			"image-resolve-mode": "force-pull",
			"no-cache":           "",
		},
		LocalMounts: map[string]fsutil.FS{
			"context":    ctxFS,
			"dockerfile": ctxFS,
			"extra":      extraFS,
		},
		Exports: []client.ExportEntry{
			{Type: "cacheonly"},
		},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "required secret") {
		t.Fatalf("expected missing required secret error, got: %v", err)
	}
}

func TestBuildKitUploadContext(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)
	ctx := stdcontext.Background()

	var tarBuf bytes.Buffer
	gzw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gzw)
	files := map[string]string{
		"Dockerfile": "FROM scratch\nCOPY hello.txt /hello.txt\n",
		"hello.txt":  "from-upload",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}

	up := uploadprovider.New()
	uploadURL := up.Add(io.NopCloser(bytes.NewReader(tarBuf.Bytes())))
	outDir := filepath.Join(t.TempDir(), "upload-out")

	if _, err := c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		FrontendAttrs: map[string]string{
			"context": uploadURL,
		},
		Session: []session.Attachable{up},
		Exports: []client.ExportEntry{
			{Type: client.ExporterLocal, OutputDir: outDir},
		},
	}, nil); err != nil {
		t.Fatalf("Solve with upload context failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "hello.txt"))
	if err != nil || string(got) != "from-upload" {
		t.Fatalf("uploaded output = %q, err=%v", got, err)
	}
}

func TestBuildKitCacheImportExportAndGRPCSessionTunnel(t *testing.T) {
	env := startTestEnv(t)
	// Use Control.Session (grpchijack) without HTTP /session dialer!
	c := env.newClient(t, false)
	ctx := stdcontext.Background()

	ctxDir := writeTestContext(t, "FROM scratch\nCOPY item.txt /item.txt\nCMD [\"item.txt\"]\n", map[string]string{
		"item.txt": "cached-data",
	})
	localFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		t.Fatal(err)
	}

	localCacheDir := filepath.Join(t.TempDir(), "local-cache")
	regCacheRef := env.reg.Host() + "/cache/demo:buildcache"

	// Export to both local cache (session/content) and registry cache.
	if _, err := c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		CacheExports: []client.CacheOptionsEntry{
			{Type: "local", Attrs: map[string]string{"dest": localCacheDir}},
			{Type: "registry", Attrs: map[string]string{"ref": regCacheRef}},
		},
		Exports: []client.ExportEntry{
			{Type: "cacheonly"},
		},
	}, nil); err != nil {
		t.Fatalf("cache export Solve failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localCacheDir, "index.json")); err != nil {
		t.Fatalf("expected index.json in local cache dir: %v", err)
	}

	// Import from local cache on a fresh store/server to verify portable external cache hit.
	env2 := startTestEnv(t)
	c2 := env2.newClient(t, true)
	res2, err := c2.Solve(ctx, nil, client.SolveOpt{
		Frontend:      "dockerfile.v0",
		FrontendAttrs: map[string]string{},
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		CacheImports: []client.CacheOptionsEntry{
			{Type: "local", Attrs: map[string]string{"src": localCacheDir}},
		},
		Exports: []client.ExportEntry{
			{Type: "moby", Attrs: map[string]string{"name": "from-local-cache:v1"}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("local cache import Solve failed: %v", err)
	}
	if res2.ExporterResponse["containerimage.digest"] == "" {
		t.Fatalf("expected digest on cache import: %+v", res2.ExporterResponse)
	}

	// Import from registry cache on a third fresh store/server.
	env3 := startTestEnv(t)
	c3 := env3.newClient(t, true)
	res3, err := c3.Solve(ctx, nil, client.SolveOpt{
		Frontend:      "dockerfile.v0",
		FrontendAttrs: map[string]string{},
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		CacheImports: []client.CacheOptionsEntry{
			{Type: "registry", Attrs: map[string]string{"ref": regCacheRef}},
		},
		Exports: []client.ExportEntry{
			{Type: "moby", Attrs: map[string]string{"name": "from-reg-cache:v1"}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("registry cache import Solve failed: %v", err)
	}
	if res3.ExporterResponse["containerimage.digest"] == "" {
		t.Fatalf("expected digest on registry cache import: %+v", res3.ExporterResponse)
	}
}

func TestBuildKitDiskUsageAndPrune(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)
	ctx := stdcontext.Background()

	// Seed a catalogued image AND an unreferenced build cache entry.
	ctxDir := writeTestContext(t, "FROM scratch\nCOPY a.txt /a.txt\nCMD [\"a.txt\"]\n", map[string]string{
		"a.txt": "keep-me",
	})
	localFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Solve(ctx, nil, client.SolveOpt{
		Frontend: "dockerfile.v0",
		LocalMounts: map[string]fsutil.FS{
			"context":    localFS,
			"dockerfile": localFS,
		},
		Exports: []client.ExportEntry{
			{Type: "moby", Attrs: map[string]string{"name": "du-keep:latest"}},
		},
	}, nil); err != nil {
		t.Fatalf("Solve failed: %v", err)
	}

	du, err := c.DiskUsage(ctx)
	if err != nil {
		t.Fatalf("DiskUsage failed: %v", err)
	}
	if len(du) == 0 {
		t.Fatal("expected DiskUsage records after build")
	}

	pruneCh := make(chan client.UsageInfo, 32)
	var pruned []client.UsageInfo
	pruneDone := make(chan struct{})
	go func() {
		defer close(pruneDone)
		for info := range pruneCh {
			pruned = append(pruned, info)
		}
	}()
	if err := c.Prune(ctx, pruneCh, client.PruneAll); err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	close(pruneCh)
	<-pruneDone
	if len(pruned) == 0 {
		t.Fatal("expected Prune to report reclaimed build cache entries")
	}

	// Catalogued image must still exist.
	idx, err := env.store.ImageCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Resolve(env.reg.Host()+"/quasidock", "du-keep:latest"); err != nil {
		t.Fatalf("expected catalogued image du-keep:latest to survive BuildKit Prune: %v", err)
	}
}

func TestBuildKitUnsupportedRejections(t *testing.T) {
	env := startTestEnv(t)
	c := env.newClient(t, true)
	ctx := stdcontext.Background()

	// 1. Raw LLB Definition != nil via ControlClient.Solve.
	_, err := c.ControlClient().Solve(ctx, &controlapi.SolveRequest{
		Ref:        "raw-llb",
		Definition: &pb.Definition{Def: [][]byte{{1}}},
	})
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unimplemented {
		t.Fatalf("expected Unimplemented for raw LLB Definition, got: %v", err)
	}

	ctxDir := writeTestContext(t, "FROM scratch\nCOPY a.txt /a.txt\nCMD [\"a.txt\"]\n", map[string]string{"a.txt": "x"})
	localFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Unsupported platform (linux/amd64).
	_, err = c.Solve(ctx, nil, client.SolveOpt{
		Frontend:      "dockerfile.v0",
		FrontendAttrs: map[string]string{"platform": "linux/amd64"},
		LocalMounts:   map[string]fsutil.FS{"context": localFS, "dockerfile": localFS},
		Exports:       []client.ExportEntry{{Type: "cacheonly"}},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "windows/amd64") {
		t.Fatalf("expected windows/amd64 platform error, got: %v", err)
	}

	// 3. Unsupported custom syntax frontend via gateway.v0.
	_, err = c.Solve(ctx, nil, client.SolveOpt{
		Frontend:      "gateway.v0",
		FrontendAttrs: map[string]string{"source": "example.com/custom/frontend:v1"},
		LocalMounts:   map[string]fsutil.FS{"context": localFS, "dockerfile": localFS},
		Exports:       []client.ExportEntry{{Type: "cacheonly"}},
	}, nil)
	if err == nil {
		t.Fatal("expected custom gateway frontend rejection")
	}

	// 4. ListenBuildHistory returns Unimplemented.
	stream, err := c.ControlClient().ListenBuildHistory(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true})
	if err == nil {
		_, err = stream.Recv()
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Unimplemented {
		t.Fatalf("expected Unimplemented from ListenBuildHistory, got: %v", err)
	}
}

type nopWriteCloser struct {
	io.Writer
}

func (n *nopWriteCloser) Close() error { return nil }
