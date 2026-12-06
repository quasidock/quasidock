package builder_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/quasidock/quasidock/internal/builder"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/store"
)

func TestBuildAutoRegistersAliasTagsAndPreservesDefault(t *testing.T) {
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := &context.Context{Store: st, Env: map[string]string{}}
	root := t.TempDir()
	phpDir := filepath.Join(root, "recipes", "php")
	if err := os.MkdirAll(filepath.Join(phpDir, "8.5"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(phpDir, "8.5", "app.exe"), []byte("cli-bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(phpDir, "8.5", "fpm.exe"), []byte("fpm-bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	tagsPath := filepath.Join(phpDir, "tags.json")
	tagsBody := `{
  "id": "php",
  "streams": [
    {"name": "8.5-cli", "recipe": "8.5/cli.json", "tags": ["{version}-cli", "8.5-cli", "cli", "latest"], "default": true},
    {"name": "8.5-fpm", "recipe": "8.5/fpm.json", "tags": ["8.5-fpm", "fpm"]}
  ]
}`
	if err := os.WriteFile(tagsPath, []byte(tagsBody), 0o644); err != nil {
		t.Fatal(err)
	}
	cliPath := filepath.Join(phpDir, "8.5", "cli.json")
	fpmPath := filepath.Join(phpDir, "8.5", "fpm.json")
	if err := os.WriteFile(cliPath, []byte(`{"id":"php","version":"8.5.13","entrypoint":"app.exe","stages":[{"name":"s","sources":[{"path":"app.exe"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fpmPath, []byte(`{"id":"php","version":"8.5.13-fpm","entrypoint":"fpm.exe","stages":[{"name":"s","sources":[{"path":"fpm.exe"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cliImg, err := builder.Build(ctx, cliPath, builder.Options{})
	if err != nil {
		t.Fatalf("build cli: %v", err)
	}
	if err := lifecycle.Install(ctx, cliImg); err != nil {
		t.Fatalf("install cli: %v", err)
	}
	for _, ref := range []string{"php", "php:8.5.13", "php:8.5.13-cli", "php:8.5-cli", "php:cli", "php:latest"} {
		got, err := st.ResolveLocalImage("", ref)
		if err != nil || got.Manifest != cliImg.ManifestDigest {
			t.Fatalf("resolve %q = %+v %v, want cli digest %s", ref, got, err, cliImg.ManifestDigest)
		}
	}

	fpmImg, err := builder.Build(ctx, fpmPath, builder.Options{Tags: []string{"php:custom-fpm"}})
	if err != nil {
		t.Fatalf("build fpm: %v", err)
	}
	if err := lifecycle.Install(ctx, fpmImg); err != nil {
		t.Fatalf("install fpm: %v", err)
	}
	for _, ref := range []string{"php:8.5.13-fpm", "php:8.5-fpm", "php:fpm", "php:custom-fpm"} {
		got, err := st.ResolveLocalImage("", ref)
		if err != nil || got.Manifest != fpmImg.ManifestDigest {
			t.Fatalf("resolve %q = %+v %v, want fpm digest %s", ref, got, err, fpmImg.ManifestDigest)
		}
	}
	// Default must remain cli after building non-default fpm.
	def, err := st.ResolveLocalImage("", "php")
	if err != nil || def.Manifest != cliImg.ManifestDigest {
		t.Fatalf("default php = %+v %v, want cli %s", def, err, cliImg.ManifestDigest)
	}

	// Editing tags.json must keep manifest digest identical (cache hit) and register new alias.
	tagsBody2 := `{
  "id": "php",
  "streams": [
    {"name": "8.5-cli", "recipe": "8.5/cli.json", "tags": ["{version}-cli", "8.5-cli", "8-cli", "cli", "latest"], "default": true},
    {"name": "8.5-fpm", "recipe": "8.5/fpm.json", "tags": ["8.5-fpm", "fpm"]}
  ]
}`
	if err := os.WriteFile(tagsPath, []byte(tagsBody2), 0o644); err != nil {
		t.Fatal(err)
	}
	cliCached, err := builder.Build(ctx, cliPath, builder.Options{})
	if err != nil {
		t.Fatalf("cached build cli: %v", err)
	}
	if cliCached.ManifestDigest != cliImg.ManifestDigest {
		t.Fatalf("tags.json change mutated digest: %s vs %s", cliCached.ManifestDigest, cliImg.ManifestDigest)
	}
	if err := lifecycle.Install(ctx, cliCached); err != nil {
		t.Fatalf("re-install cli: %v", err)
	}
	gotAlias, err := st.ResolveLocalImage("", "php:8-cli")
	if err != nil || gotAlias.Manifest != cliImg.ManifestDigest {
		t.Fatalf("resolve new alias php:8-cli = %+v %v", gotAlias, err)
	}

	// Flat recipe with no tags.json and no -t skips alias registration (no :latest).
	flatPath := filepath.Join(root, "recipes", "solo.json")
	if err := os.WriteFile(filepath.Join(root, "recipes", "solo.exe"), []byte("solo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flatPath, []byte(`{"id":"solo","version":"1.0","entrypoint":"solo.exe","stages":[{"name":"s","sources":[{"path":"solo.exe"}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	soloImg, err := builder.Build(ctx, flatPath, builder.Options{})
	if err != nil {
		t.Fatalf("build solo: %v", err)
	}
	if len(soloImg.AliasTags) != 0 || soloImg.KeepExistingDefault {
		t.Fatalf("flat recipe should not auto-register aliases: %+v", soloImg)
	}
	if err := lifecycle.Install(ctx, soloImg); err != nil {
		t.Fatalf("install solo: %v", err)
	}
	if _, err := st.ResolveLocalImage("", "solo:1.0"); err != nil {
		t.Fatalf("expected solo:1.0: %v", err)
	}
	if _, err := st.ResolveLocalImage("", "solo:latest"); err == nil {
		t.Fatal("flat recipe without tags.json unexpectedly registered solo:latest")
	}

	// Cleanup protected deployments before TempDir removal.
	for _, digest := range []string{cliImg.ManifestDigest, fpmImg.ManifestDigest, soloImg.ManifestDigest} {
		img, err := st.ReadCompleteImage(digest)
		if err != nil || img == nil {
			continue
		}
		for _, l := range img.Manifest.Layers {
			_, _ = st.DeleteDeployment(l.Digest)
		}
	}
}
