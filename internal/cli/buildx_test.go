package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
)

func TestBuildxCLIHelpAndVersion(t *testing.T) {
	ctx := context.New()
	var out, errOut bytes.Buffer
	ctx.Stdout, ctx.Stderr = &out, &errOut

	if code, err := Dispatch(ctx, []string{"buildx", "--help"}); code != 0 || err != nil {
		t.Fatalf("buildx --help: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "bake") || !strings.Contains(out.String(), "build") {
		t.Fatalf("unexpected buildx help:\n%s", out.String())
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"buildx", "version"}); code != 0 || err != nil {
		t.Fatalf("buildx version: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "windows/amd64") {
		t.Fatalf("unexpected buildx version output: %q", out.String())
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"build", "--help"}); code != 0 || err != nil {
		t.Fatalf("build --help: code=%d err=%v", code, err)
	}
	for _, want := range []string{"--build-context", "--output", "--secret", "--cache-to", "--keep-build-dir", "--rebuild"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("build --help missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if code, err := Dispatch(ctx, []string{"buildx", "bake", "--help"}); code != 0 || err != nil {
		t.Fatalf("buildx bake --help: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "--print") || !strings.Contains(out.String(), "--set") {
		t.Fatalf("bake --help missing expected flags:\n%s", out.String())
	}
}

func TestBuildxCLIPlatformRejectionAndBakePrint(t *testing.T) {
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		entries, err := os.ReadDir(st.Path("deploy"))
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() && oci.IsSha256Hex(entry.Name()) {
				_, _ = st.DeleteDeployment("sha256:" + entry.Name())
			}
		}
	})
	ctx := context.New()
	ctx.Store = st
	var out, errOut bytes.Buffer
	ctx.Stdout, ctx.Stderr = &out, &errOut

	if code, err := Dispatch(ctx, []string{"buildx", "build", "--platform", "linux/amd64", "."}); code == 0 || err == nil || !strings.Contains(err.Error(), "windows/amd64") {
		t.Fatalf("expected non-windows platform error, got code=%d err=%v", code, err)
	}

	dir := t.TempDir()
	hclPath := filepath.Join(dir, "docker-bake.hcl")
	if err := os.WriteFile(hclPath, []byte(`
group "default" { targets = ["web"] }
target "web" {
  tags = ["example/web:cli"]
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	// bake --print works without pre-opening a store.
	printCtx := context.New()
	printCtx.Stdout, printCtx.Stderr = &out, &errOut
	if code, err := Dispatch(printCtx, []string{"buildx", "bake", "-f", hclPath, "--print"}); code != 0 || err != nil {
		t.Fatalf("buildx bake --print failed: code=%d err=%v", code, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid bake --print JSON: %v\n%s", err, out.String())
	}
}

func TestUnifiedBuildBackwardCompatRecipe(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.exe"), []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	recipePath := filepath.Join(dir, "quasidock.json")
	recipeData := `{
  "schema": 4,
  "id": "compat-app",
  "version": "1.0.0",
  "entrypoint": ["hello.exe"],
  "stages": [
    {
      "name": "copy",
      "sources": [{"context": {"root": ".", "paths": ["hello.exe"]}, "dest": "hello.exe"}]
    }
  ]
}`
	if err := os.WriteFile(recipePath, []byte(recipeData), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		entries, err := os.ReadDir(st.Path("deploy"))
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() && oci.IsSha256Hex(entry.Name()) {
				_, _ = st.DeleteDeployment("sha256:" + entry.Name())
			}
		}
	})
	ctx := context.New()
	ctx.Store = st
	var out, errOut bytes.Buffer
	ctx.Stdout, ctx.Stderr = &out, &errOut

	iidFile := filepath.Join(t.TempDir(), "iid")
	if code, err := Dispatch(ctx, []string{"build", "-t", "compat-app:test", "--iidfile", iidFile, recipePath}); code != 0 || err != nil {
		t.Fatalf("compat build failed: code=%d err=%v", code, err)
	}
	iid, err := os.ReadFile(iidFile)
	if err != nil || !strings.HasPrefix(string(iid), "sha256:") {
		t.Fatalf("unexpected iidfile %q (err=%v)", string(iid), err)
	}
	if _, err := st.ResolveLocalImage("", "compat-app:test"); err != nil {
		t.Fatalf("expected compat-app:test in local store: %v", err)
	}
}
