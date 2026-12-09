package compose

import (
	stdcontext "context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/context"
)

func TestNormalizeProjectName(t *testing.T) {
	got, err := NormalizeProjectName("  My.App_01-Test! ")
	if err != nil {
		t.Fatal(err)
	}
	if got != "myapp_01-test" {
		t.Fatalf("got %q, want %q", got, "myapp_01-test")
	}

	if _, err := NormalizeProjectName("___---"); err == nil {
		t.Fatal("expected error for punctuation-only project name")
	}
}

func TestLoadDiscoveryMergeAndProfiles(t *testing.T) {
	dir := t.TempDir()
	base := `
services:
  web:
    image: node:22
    environment:
      APP_ENV: ${APP_ENV:-dev}
  debug:
    image: busybox
    profiles: ["tools"]
volumes:
  data: {}
`
	override := `
services:
  web:
    environment:
      EXTRA: override
`
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.override.yaml"), []byte(override), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("APP_ENV=staging\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	qdCtx := context.New()
	proj, err := Load(stdcontext.Background(), qdCtx, LoadOptions{
		ProjectDirectory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := proj.Services["web"]; !ok {
		t.Fatal("expected service web to be loaded")
	}
	if _, ok := proj.Services["debug"]; ok {
		t.Fatal("expected profiled service debug to be excluded without --profile")
	}
	if v := proj.Services["web"].Environment["APP_ENV"]; v == nil || *v != "staging" {
		t.Fatalf("expected APP_ENV=staging from .env, got %v", v)
	}
	if v := proj.Services["web"].Environment["EXTRA"]; v == nil || *v != "override" {
		t.Fatalf("expected EXTRA=override from compose.override.yaml, got %v", v)
	}

	// Explicitly enabling the tools profile includes debug.
	projWithProfile, err := Load(stdcontext.Background(), qdCtx, LoadOptions{
		ProjectDirectory: dir,
		Profiles:         []string{"tools"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := projWithProfile.Services["debug"]; !ok {
		t.Fatal("expected service debug when profile tools is enabled")
	}

	// Custom --env-file overrides .env.
	customEnv := filepath.Join(dir, "custom.env")
	if err := os.WriteFile(customEnv, []byte("APP_ENV=prod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	projCustomEnv, err := Load(stdcontext.Background(), qdCtx, LoadOptions{
		ProjectDirectory: dir,
		EnvFiles:         []string{customEnv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if v := projCustomEnv.Services["web"].Environment["APP_ENV"]; v == nil || *v != "prod" {
		t.Fatalf("expected APP_ENV=prod from custom env-file, got %v", v)
	}
}

func TestLoadStdinWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	yamlBody := `
services:
  app:
    image: busybox
`
	qdCtx := context.New()
	proj, err := Load(stdcontext.Background(), qdCtx, LoadOptions{
		Files: []string{"-"},
		Stdin: strings.NewReader(yamlBody),
	})
	if err != nil {
		t.Fatal(err)
	}
	wantAbs, _ := filepath.Abs(dir)
	if !strings.EqualFold(filepath.Clean(proj.WorkingDir), filepath.Clean(wantAbs)) {
		t.Fatalf("WorkingDir = %q, want %q", proj.WorkingDir, wantAbs)
	}
}

func TestLoadMissingComposeFile(t *testing.T) {
	dir := t.TempDir()
	qdCtx := context.New()
	_, err := Load(stdcontext.Background(), qdCtx, LoadOptions{
		ProjectDirectory: dir,
	})
	if !errors.Is(err, ErrNoComposeFile) {
		t.Fatalf("got %v, want ErrNoComposeFile", err)
	}
}

func TestLoadNoInterpolateAllowsUnresolvedPlaceholders(t *testing.T) {
	dir := t.TempDir()
	yamlBody := `
services:
  app:
    image: ${IMG:-node}
    container_name: ${CTR_NAME}
`
	if err := os.WriteFile(filepath.Join(dir, "compose.yml"), []byte(yamlBody), 0o644); err != nil {
		t.Fatal(err)
	}
	qdCtx := context.New()
	proj, err := Load(stdcontext.Background(), qdCtx, LoadOptions{
		ProjectDirectory: dir,
		NoInterpolate:    true,
	})
	if err != nil {
		t.Fatalf("unexpected error with NoInterpolate: %v", err)
	}
	if proj.Services["app"].ContainerName != "${CTR_NAME}" {
		t.Fatalf("ContainerName = %q, want ${CTR_NAME}", proj.Services["app"].ContainerName)
	}
}
