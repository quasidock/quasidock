package dockerfile

import (
	"fmt"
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

func TestNormalizePlatform(t *testing.T) {
	for _, good := range []string{"", "local", "windows/amd64", "windows/x86_64", " WINDOWS/AMD64 "} {
		got, err := NormalizePlatform(good)
		if err != nil || got != DefaultPlatform {
			t.Fatalf("NormalizePlatform(%q) = (%q, %v), want (%q, nil)", good, got, err, DefaultPlatform)
		}
	}
	for _, bad := range []string{"linux/amd64", "windows/arm64", "darwin/arm64"} {
		if _, err := NormalizePlatform(bad); err == nil {
			t.Fatalf("NormalizePlatform(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestPlatformArgsAndFromPlatformValidation(t *testing.T) {
	reg := testregistry.New()
	defer reg.Close()
	nativeConfigImage(t, reg, "node", "24.1.0", oci.AppConfig{
		ID:         "node",
		Version:    "24.1.0",
		Entrypoint: []string{"node.exe"},
	})
	nativeConfigImage(t, reg, "busybox", "latest", oci.AppConfig{
		ID:         "busybox",
		Version:    "1.36.0",
		Entrypoint: []string{"busybox.exe"},
	})
	nativeConfigImage(t, reg, "busybox", "latest", oci.AppConfig{
		ID:         "busybox",
		Version:    "1.36.0",
		Entrypoint: []string{"busybox.exe"},
	})
	ctx := context.New()
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx.Store = st
	ctx.Env[remote.RegistryVar] = reg.Host() + "/images"

	dir := t.TempDir()
	opts := Options{
		ID:         "plat-app",
		Context:    dir,
		Dockerfile: filepath.Join(dir, "Dockerfile"),
		Output:     filepath.Join(dir, "quasidock.json"),
	}

	okDF := []byte("FROM --platform=$BUILDPLATFORM node:24.1.0\nENV PLAT=${TARGETPLATFORM} OS=${TARGETOS} ARCH=${TARGETARCH}\nCMD [\"node\"]\n")
	res, err := Convert(okDF, opts, ImageResolver{Context: ctx})
	if err != nil {
		t.Fatalf("Convert failed: %v %v", err, res.Diagnostics)
	}
	if res.Recipe.Env["PLAT"] != DefaultPlatform || res.Recipe.Env["OS"] != "windows" || res.Recipe.Env["ARCH"] != "amd64" {
		t.Fatalf("unexpected platform ENV values: %+v", res.Recipe.Env)
	}

	badDF := []byte("FROM --platform=linux/amd64 node:24.1.0\nCMD [\"node\"]\n")
	if _, err := Convert(badDF, opts, ImageResolver{Context: ctx}); err == nil {
		t.Fatal("expected error for non-windows/amd64 FROM --platform")
	}
}

func TestRunMountSecretParsingAndRejection(t *testing.T) {
	reg := testregistry.New()
	defer reg.Close()
	nativeConfigImage(t, reg, "node", "24.1.0", oci.AppConfig{
		ID:         "node",
		Version:    "24.1.0",
		Entrypoint: []string{"node.exe"},
	})
	nativeConfigImage(t, reg, "busybox", "latest", oci.AppConfig{
		ID:         "busybox",
		Version:    "1.36.0",
		Entrypoint: []string{"busybox.exe"},
	})
	nativeConfigImage(t, reg, "busybox", "latest", oci.AppConfig{
		ID:         "busybox",
		Version:    "1.36.0",
		Entrypoint: []string{"busybox.exe"},
	})
	ctx := context.New()
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx.Store = st
	ctx.Env[remote.RegistryVar] = reg.Host() + "/images"

	dir := t.TempDir()
	opts := Options{
		ID:         "sec-app",
		Context:    dir,
		Dockerfile: filepath.Join(dir, "Dockerfile"),
		Output:     filepath.Join(dir, "quasidock.json"),
	}

	df := []byte("FROM node:24.1.0\nRUN --mount=type=secret,id=api,env=API_KEY,required=true node -e \"console.log('ok')\"\nCMD [\"node\"]\n")
	res, err := Convert(df, opts, ImageResolver{Context: ctx})
	if err != nil {
		t.Fatalf("Convert with secret mount failed: %v %v", err, res.Diagnostics)
	}
	if len(res.Recipe.Stages) == 0 || len(res.Recipe.Stages[0].Secrets) != 1 {
		t.Fatalf("expected 1 stage secret mount, got %+v", res.Recipe.Stages)
	}
	if res.Recipe.Stages[0].Secrets[0].ID != "api" || res.Recipe.Stages[0].Secrets[0].Env != "API_KEY" || !res.Recipe.Stages[0].Secrets[0].Required {
		t.Fatalf("unexpected secret mount: %+v", res.Recipe.Stages[0].Secrets[0])
	}

	fileSecretDF := []byte("FROM node:24.1.0\nRUN --mount=type=secret,id=tok,target=/run/secrets/tok node -e \"console.log('ok')\"\nCMD [\"node\"]\n")
	if res, err := Convert(fileSecretDF, opts, ImageResolver{Context: ctx}); err == nil || !strings.Contains(fmt.Sprint(err, res.Diagnostics), "MSYS2") {
		t.Fatalf("expected MSYS2 requirement for file-mounted secret on native base, got %v %v", err, res.Diagnostics)
	}

	for _, bad := range [][]byte{
		[]byte("FROM node:24.1.0\nRUN --mount=type=cache,target=/tmp/cache node -e \"console.log('ok')\"\nCMD [\"node\"]\n"),
		[]byte("FROM node:24.1.0\nRUN --mount=type=bind,source=.,target=/src node -e \"console.log('ok')\"\nCMD [\"node\"]\n"),
	} {
		if res, err := Convert(bad, opts, ImageResolver{Context: ctx}); err == nil || !strings.Contains(fmt.Sprint(err, res.Diagnostics), "type=secret") {
			t.Fatalf("expected type=secret rejection error, got %v %v", err, res.Diagnostics)
		}
	}
}

func TestNamedBuildContextsAndArtifactOnlyScratch(t *testing.T) {
	reg := testregistry.New()
	defer reg.Close()
	imgPin := nativeConfigImage(t, reg, "customext", "1.0.0", oci.AppConfig{
		ID:         "customext",
		Version:    "1.0.0",
		Entrypoint: []string{"ext.exe"},
	})
	ctx := context.New()
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx.Store = st
	ctx.Env[remote.RegistryVar] = reg.Host() + "/images"

	dir := t.TempDir()
	extraDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(extraDir, "hello.txt"), []byte("world"), 0o644); err != nil {
		t.Fatal(err)
	}

	df := []byte("FROM extimg AS base\nCOPY --from=extrabits hello.txt /out/hello.txt\nFROM scratch\nCOPY --from=base /out/hello.txt /artifact.txt\n")
	baseOpts := Options{
		ID:         "artifact-app",
		Context:    dir,
		Dockerfile: filepath.Join(dir, "Dockerfile"),
		Output:     filepath.Join(dir, "quasidock.json"),
		BuildContexts: map[string]NamedContext{
			"extrabits": {Kind: ContextKindDir, Value: extraDir},
			"extimg":    {Kind: ContextKindImage, Value: "customext:1.0.0"},
		},
	}

	// Without ArtifactOnly, FROM scratch without ENTRYPOINT/CMD must fail.
	if _, err := Convert(df, baseOpts, ImageResolver{Context: ctx}); err == nil {
		t.Fatal("expected error for scratch stage without ENTRYPOINT/CMD when ArtifactOnly is false")
	}

	baseOpts.ArtifactOnly = true
	res, err := Convert(df, baseOpts, ImageResolver{Context: ctx})
	if err != nil {
		t.Fatalf("Convert ArtifactOnly failed: %v %v", err, res.Diagnostics)
	}
	if len(res.Recipe.Builds) != 1 || !strings.Contains(res.Recipe.Builds[0].From["customext"], imgPin) {
		t.Fatalf("expected named image context %s in base unit, got %+v", imgPin, res.Recipe.Builds)
	}
	if len(res.Recipe.Stages) != 1 || res.Recipe.Stages[0].Sources[0].Build == nil {
		t.Fatalf("expected final scratch copy from build unit, got %+v", res.Recipe.Stages)
	}
}
