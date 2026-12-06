package publishing

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderRepoAndCheckAndSyncMatrixPins(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	oldDigest := "sha256:" + strings.Repeat("a", 64)
	newDigest := "sha256:" + strings.Repeat("b", 64)
	write("recipes/php/tags.json", `{
  "id": "php",
  "streams": [
    {"name": "8.5-cli", "recipe": "8.5/cli.json", "tags": ["{version}-cli", "8.5-cli", "cli", "latest"], "default": true},
    {"name": "8.5-fpm", "recipe": "8.5/fpm.json", "tags": ["8.5-fpm", "fpm"]}
  ]
}
`)
	write("recipes/php/matrix.json", `{
  "template": "recipe.json.tmpl",
  "shared": {
    "base_image": "msys2:devel@`+oldDigest+`",
    "common_env": {"PHP_INI_DIR": "/usr/local/etc/php"}
  },
  "streams": {
    "8.5-cli": {"version": "8.5.13", "sapi": "cli", "patch": "8.5/php-8.5.patch"},
    "8.5-fpm": {"version": "8.5.13-fpm", "sapi": "fpm", "patch": "8.5/php-8.5.patch"}
  }
}
`)
	write("recipes/php/recipe.json.tmpl", `{
  "id": {{ json .ID }},
  "version": {{ json .Params.version }},
  "rootfs": "msys2",
  "entrypoint": ["/usr/local/bin/docker-php-entrypoint"],
  "cmd": [{{ if eq .Params.sapi "fpm" }}"php-fpm"{{ else }}"php", "-a"{{ end }}],
  "path": ["usr/local/bin", "usr/bin"],
  "env": {{ json .Params.common_env }},
  "stages": [
    {
      "name": "base",
      "sources": [
        {"image": {{ json .Params.base_image }}}
      ]
    },
    {
      "name": "scripts",
      "sources": [
        {"path": {{ json (rel "shared/build-php.sh") }}, "dest": "usr/src/build-php.sh"},
        {"path": {{ json (rel .Params.patch) }}, "dest": "usr/src/php.patch"},
        {"path": {{ json (rel "_shared/sdk-tools/launcher.c") }}, "dest": "usr/src/launcher.c"}
      ]
    }
  ]
}
`)

	// Render should generate both files cleanly.
	rendered, err := RenderAll(root, nil, false)
	if err != nil {
		t.Fatalf("RenderAll: %v", err)
	}
	if len(rendered) != 2 || !rendered[0].Changed || !rendered[1].Changed {
		t.Fatalf("unexpected rendered results: %+v", rendered)
	}
	cliBytes, err := os.ReadFile(filepath.Join(root, "recipes/php/8.5/cli.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"id": "php"`,
		`"version": "8.5.13"`,
		`"path": "../shared/build-php.sh"`,
		`"path": "php-8.5.patch"`,
		`"path": "../../_shared/sdk-tools/launcher.c"`,
	} {
		if !strings.Contains(string(cliBytes), want) {
			t.Fatalf("cli.json missing %s:\n%s", want, cliBytes)
		}
	}

	// --check should pass when files match.
	if _, err := RenderAll(root, nil, true); err != nil {
		t.Fatalf("RenderAll --check after render: %v", err)
	}

	// Editing a generated file causes --check to fail.
	if err := os.WriteFile(filepath.Join(root, "recipes/php/8.5/cli.json"), append(cliBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RenderAll(root, nil, true); err == nil || !strings.Contains(err.Error(), "recipes/php/8.5/cli.json") {
		t.Fatalf("expected stale error for cli.json, got %v", err)
	}
	// Restore clean render.
	if _, err := RenderAll(root, nil, false); err != nil {
		t.Fatal(err)
	}

	// SyncMatrixPins updates matrix.json to match prepared pin updates.
	oldRef := `"msys2:devel@` + oldDigest + `"`
	newRef := `"msys2:devel@` + newDigest + `"`
	cliPrepared := []byte(strings.ReplaceAll(string(cliBytes), oldRef, newRef))
	fpmBytes, _ := os.ReadFile(filepath.Join(root, "recipes/php/8.5/fpm.json"))
	fpmPrepared := []byte(strings.ReplaceAll(string(fpmBytes), oldRef, newRef))

	patched, err := SyncMatrixPins(root, map[string]string{oldRef: newRef}, map[string][]byte{
		"php/8.5/cli.json": cliPrepared,
		"php/8.5/fpm.json": fpmPrepared,
	})
	if err != nil {
		t.Fatalf("SyncMatrixPins: %v", err)
	}
	updatedMatrix, ok := patched["recipes/php/matrix.json"]
	if !ok || !strings.Contains(string(updatedMatrix), newDigest) {
		t.Fatalf("expected patched matrix.json, got %+v", patched)
	}
	// Applying both matrix.json and prepared recipes must pass render --check!
	write("recipes/php/matrix.json", string(updatedMatrix))
	write("recipes/php/8.5/cli.json", string(cliPrepared))
	write("recipes/php/8.5/fpm.json", string(fpmPrepared))
	if _, err := RenderAll(root, nil, true); err != nil {
		t.Fatalf("RenderAll --check after pin sync: %v", err)
	}
}

func TestRenderRejectsMissingKeyAndInvalidRecipe(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "recipes/bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "recipes/bad/tags.json"), []byte(`{"id":"bad","streams":[{"name":"1","recipe":"1.json","tags":["1"]}]}`), 0o644)
	_ = os.WriteFile(filepath.Join(root, "recipes/bad/matrix.json"), []byte(`{"streams":{"1":{"version":"1.0"}}}`), 0o644)
	_ = os.WriteFile(filepath.Join(root, "recipes/bad/recipe.json.tmpl"), []byte(`{"id":"bad","version":{{ json .Params.missing }}}`), 0o644)
	if _, err := RenderAll(root, nil, false); err == nil {
		t.Fatal("expected error for missing template key")
	}
}
