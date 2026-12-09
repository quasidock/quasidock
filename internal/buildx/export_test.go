package buildx

import (
	"archive/tar"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/testregistry"
)

func newTestBuildContext(t *testing.T) *context.Context {
	t.Helper()
	storeRoot := t.TempDir()
	st, err := store.Open(storeRoot, false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanStoreDeployments(t, st) })
	ctx := context.New()
	ctx.Store = st
	ctx.Stdout = io.Discard
	ctx.Stderr = io.Discard
	return ctx
}

func cleanStoreDeployments(t *testing.T, st *store.Store) {
	t.Helper()
	entries, err := os.ReadDir(st.Path("deploy"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && oci.IsSha256Hex(entry.Name()) {
			_, _ = st.DeleteDeployment("sha256:" + entry.Name())
		}
	}
}

func TestRunBuildExportersMetadataAndCache(t *testing.T) {
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "hello.txt"), []byte("hello-buildx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "bin.exe"), []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}

	// External Dockerfile outside ctxDir + artifact-only scratch stage without ENTRYPOINT/CMD.
	extDir := t.TempDir()
	extDF := filepath.Join(extDir, "Dockerfile.artifact")
	if err := os.WriteFile(extDF, []byte("FROM scratch\nCOPY hello.txt /out/hello.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := newTestBuildContext(t)
	localOut := filepath.Join(t.TempDir(), "exported")
	tarOut := filepath.Join(t.TempDir(), "artifact.tar")

	if _, err := RunBuild(ctx, BuildRequest{
		ContextDir: ctxDir,
		File:       extDF,
		Outputs: []string{
			"type=local,dest=" + localOut,
			"type=tar,dest=" + tarOut,
		},
		Quiet: true,
	}); err != nil {
		t.Fatalf("artifact-only RunBuild failed: %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Join(localOut, "out", "hello.txt"))
	if err != nil || string(gotBytes) != "hello-buildx\n" {
		t.Fatalf("local export mismatch: %q, err=%v", string(gotBytes), err)
	}

	tf, err := os.Open(tarOut)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tf.Close() }()
	tr := tar.NewReader(tf)
	foundInTar := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "out/hello.txt" {
			foundInTar = true
		}
	}
	if !foundInTar {
		t.Fatal("expected out/hello.txt inside exported tar archive")
	}

	// Normal image build from stdin (-f -), with labels, annotations, oci archive,
	// iidfile, metadata-file, and cache-to local.
	ociOut := filepath.Join(t.TempDir(), "image.oci.tar")
	iidPath := filepath.Join(t.TempDir(), "iid.txt")
	metaPath := filepath.Join(t.TempDir(), "meta.json")
	cacheDir := filepath.Join(t.TempDir(), "cache")

	var stdoutBuf strings.Builder
	ctx.Stdout = &stdoutBuf
	outcome, err := RunBuild(ctx, BuildRequest{
		ContextDir: ctxDir,
		File:       "-",
		Stdin:      strings.NewReader("FROM scratch\nCOPY hello.txt /hello.txt\nCOPY bin.exe /bin.exe\nCMD [\"bin.exe\"]\n"),
		Tags:       []string{"demo-app:v1"},
		Labels:     []string{"org.example.role=api"},
		Annotations: []string{
			"manifest:org.opencontainers.image.title=DemoApp",
		},
		Outputs: []string{
			"type=docker",
			"type=oci,dest=" + ociOut,
		},
		CacheTo:      []string{"type=local,dest=" + cacheDir},
		IIDFile:      iidPath,
		MetadataFile: metaPath,
		Quiet:        true,
	})
	if err != nil {
		t.Fatalf("RunBuild stdin image failed: %v", err)
	}
	if outcome.Image == nil || outcome.Image.Manifest.Config.MediaType != oci.MediaTypeConfigV4 {
		t.Fatalf("expected v4 config when labels present, got %+v", outcome.Image)
	}
	if outcome.Image.Config.Labels["org.example.role"] != "api" {
		t.Fatalf("missing label on built config: %+v", outcome.Image.Config.Labels)
	}
	if outcome.Image.Manifest.Annotations["org.opencontainers.image.title"] != "DemoApp" {
		t.Fatalf("missing annotation on built manifest: %+v", outcome.Image.Manifest.Annotations)
	}
	iidBytes, err := os.ReadFile(iidPath)
	if err != nil || string(iidBytes) != outcome.Image.ManifestDigest {
		t.Fatalf("iidfile = %q (err=%v), want %s", string(iidBytes), err, outcome.Image.ManifestDigest)
	}
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var meta BuildMetadata
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Digest != outcome.Image.ManifestDigest || meta.ImageName != "demo-app:v1" {
		t.Fatalf("unexpected metadata file contents: %+v", meta)
	}
	if strings.TrimSpace(stdoutBuf.String()) != outcome.Image.ManifestDigest {
		t.Fatalf("quiet stdout = %q, want %s", stdoutBuf.String(), outcome.Image.ManifestDigest)
	}
	if _, err := os.Stat(ociOut); err != nil {
		t.Fatalf("expected OCI archive at %s: %v", ociOut, err)
	}

	// Second fresh store hits local external cache.
	ctx2 := newTestBuildContext(t)
	outcome2, err := RunBuild(ctx2, BuildRequest{
		ContextDir:  ctxDir,
		File:        "-",
		Stdin:       strings.NewReader("FROM scratch\nCOPY hello.txt /hello.txt\nCOPY bin.exe /bin.exe\nCMD [\"bin.exe\"]\n"),
		Tags:        []string{"demo-app:v1"},
		Labels:      []string{"org.example.role=api"},
		Annotations: []string{"manifest:org.opencontainers.image.title=DemoApp"},
		CacheFrom:   []string{"type=local,src=" + cacheDir},
	})
	if err != nil {
		t.Fatalf("RunBuild cache hit run failed: %v", err)
	}
	if !outcome2.CacheHit || outcome2.Image.ManifestDigest != outcome.Image.ManifestDigest {
		t.Fatalf("expected external cache hit with matching digest; hit=%v got=%s want=%s", outcome2.CacheHit, outcome2.Image.ManifestDigest, outcome.Image.ManifestDigest)
	}
}

func TestRunBuildPushToTestRegistry(t *testing.T) {
	reg := testregistry.New()
	defer reg.Close()

	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "app.exe"), []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	recipeJSON := `{
  "schema": 4,
  "id": "push-app",
  "version": "1.0.0",
  "entrypoint": ["app.exe"],
  "stages": [
    {
      "name": "copy",
      "sources": [{"context": {"root": ".", "paths": ["app.exe"]}, "dest": "app.exe"}]
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(ctxDir, "quasidock.json"), []byte(recipeJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := newTestBuildContext(t)
	ctx.Env[remote.RegistryVar] = reg.Host() + "/images"

	// Pushing without tag must fail cleanly.
	if _, err := RunBuild(ctx, BuildRequest{PositionalPath: ctxDir, Push: true}); err == nil {
		t.Fatal("expected error for --push without tags")
	}

	outcome, err := RunBuild(ctx, BuildRequest{
		PositionalPath: ctxDir,
		Tags:           []string{"push-app:v1"},
		Push:           true,
	})
	if err != nil {
		t.Fatalf("RunBuild --push failed: %v", err)
	}
	if outcome.Image == nil {
		t.Fatal("expected built image")
	}
	if reg.Count("/manifests/v1") == 0 {
		t.Fatal("expected manifest push request to test registry")
	}
}
