package buildx

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/testregistry"
)

func TestBakeHCLFunctionsInheritanceMatrixAndSet(t *testing.T) {
	dir := t.TempDir()
	hclPath := filepath.Join(dir, "docker-bake.hcl")
	hcl := `
variable "TAG" {
  default = "dev"
}

function "tag_for" {
  params = [name]
  result = "ghcr.io/example/${sanitize(name)}:${lower(TAG)}"
}

group "default" {
  targets = ["app", "worker"]
}

target "common" {
  dockerfile = "Dockerfile"
  labels = {
    "org.example.env" = TAG
  }
}

target "app" {
  inherits = ["common"]
  tags = [tag_for("My App!")]
  args = {
    BASE_VER = "1.2.3"
  }
}

target "worker" {
  inherits = ["common"]
  matrix = {
    arch = ["x64"]
    mode = ["fast", "safe"]
  }
  name = "worker-${mode}-${arch}"
  tags = ["worker:${mode}-${TAG}"]
}
`
	if err := os.WriteFile(hclPath, []byte(hcl), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	ctx := context.New()
	ctx.Stdout = &out
	ctx.Stderr = &bytes.Buffer{}
	ctx.Env["TAG"] = "V2"

	if _, err := RunBake(ctx, BakeOptions{
		Files:     []string{hclPath},
		Overrides: []string{"app.args.EXTRA=hello", "worker-*.no-cache=true"},
		Print:     true,
	}); err != nil {
		t.Fatalf("RunBake --print failed: %v", err)
	}

	var printed struct {
		Group  map[string]*BakeGroup  `json:"group"`
		Target map[string]*BakeTarget `json:"target"`
	}
	if err := json.Unmarshal(out.Bytes(), &printed); err != nil {
		t.Fatalf("unmarshal print output: %v\n%s", err, out.String())
	}
	if printed.Target["app"] == nil {
		t.Fatalf("missing app target in print output: %+v", printed.Target)
	}
	if len(printed.Target["app"].Tags) != 1 || printed.Target["app"].Tags[0] != "ghcr.io/example/My_App_:v2" {
		t.Fatalf("unexpected app tags: %+v", printed.Target["app"].Tags)
	}
	if printed.Target["app"].Args["EXTRA"] == nil || *printed.Target["app"].Args["EXTRA"] != "hello" {
		t.Fatalf("missing --set args override on app: %+v", printed.Target["app"].Args)
	}
	if printed.Target["app"].Labels["org.example.env"] == nil || *printed.Target["app"].Labels["org.example.env"] != "V2" {
		t.Fatalf("missing inherited label on app: %+v", printed.Target["app"].Labels)
	}
	for _, w := range []string{"worker-fast-x64", "worker-safe-x64"} {
		wt := printed.Target[w]
		if wt == nil {
			t.Fatalf("missing matrix target %q", w)
		}
		if wt.NoCache == nil || !*wt.NoCache {
			t.Fatalf("expected --set glob no-cache=true on %s", w)
		}
	}
}

func TestBakeJSONComposeAndErrorCycles(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "docker-bake.json")
	jsonData := `{
  "group": { "default": { "targets": ["svc"] } },
  "target": {
    "svc": {
      "context": ".",
      "dockerfile": "Dockerfile",
      "tags": ["svc:json"]
    }
  }
}`
	if err := os.WriteFile(jsonPath, []byte(jsonData), 0o644); err != nil {
		t.Fatal(err)
	}
	overrideHCL := filepath.Join(dir, "docker-bake.override.hcl")
	if err := os.WriteFile(overrideHCL, []byte(`target "svc" { tags = ["svc:override"] }`), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	ctx := context.New()
	ctx.Stdout = &out
	if _, err := RunBake(ctx, BakeOptions{Files: []string{jsonPath, overrideHCL}, Print: true}); err != nil {
		t.Fatalf("JSON+HCL override bake failed: %v", err)
	}
	if !strings.Contains(out.String(), `"svc:override"`) {
		t.Fatalf("expected override tag in print output:\n%s", out.String())
	}

	// Compose bake file.
	composePath := filepath.Join(dir, "compose.yaml")
	composeYAML := `
services:
  web:
    build:
      context: .
      dockerfile: Dockerfile
    image: myweb:1.0
`
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if _, err := RunBake(ctx, BakeOptions{Files: []string{composePath}, Print: true}); err != nil {
		t.Fatalf("compose bake print failed: %v", err)
	}
	if !strings.Contains(out.String(), `"myweb:1.0"`) {
		t.Fatalf("expected compose service image in print output:\n%s", out.String())
	}

	// Inheritance cycle must error cleanly.
	cycleInh := filepath.Join(dir, "cycle-inherit.hcl")
	if err := os.WriteFile(cycleInh, []byte(`
target "a" { inherits = ["b"] }
target "b" { inherits = ["a"] }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RunBake(ctx, BakeOptions{Files: []string{cycleInh}, Targets: []string{"a"}, Print: true}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected inheritance cycle error, got %v", err)
	}

	// Cross-target context cycle must error cleanly.
	cycleCtx := filepath.Join(dir, "cycle-ctx.hcl")
	if err := os.WriteFile(cycleCtx, []byte(`
target "a" { contexts = { other = "target:b" } }
target "b" { contexts = { other = "target:a" } }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RunBake(ctx, BakeOptions{Files: []string{cycleCtx}, Targets: []string{"a"}, Print: true}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected context dependency cycle error, got %v", err)
	}
}

func TestRunBakeSequentialTargetContextExecution(t *testing.T) {
	reg := testregistry.New()
	defer reg.Close()

	dir := t.TempDir()
	baseDir := filepath.Join(dir, "base")
	appDir := filepath.Join(dir, "app")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "payload.txt"), []byte("from-base-target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "base.exe"), []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "Dockerfile"), []byte("FROM scratch\nCOPY payload.txt /payload.txt\nCOPY base.exe /base.exe\nCMD [\"base.exe\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(appDir, "app.exe"), []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "Dockerfile"), []byte("FROM scratch\nCOPY --from=shared /payload.txt /copied.txt\nCOPY app.exe /app.exe\nCMD [\"app.exe\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "native.json"), []byte(`{
		"id": "recipe-app", "version": "1", "entrypoint": ["base.exe"],
		"stages": [{"name": "base", "sources": [{
			"image": "base-img@sha256:`+strings.Repeat("0", 64)+`", "image_context": "shared"
		}]}]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	exportDir := filepath.Join(t.TempDir(), "app-local")
	metaPath := filepath.Join(t.TempDir(), "bake-meta.json")
	bakeHCL := filepath.Join(dir, "docker-bake.hcl")
	if err := os.WriteFile(bakeHCL, []byte(`
target "base" {
  context = "./base"
  tags = ["base-img:v1"]
}

target "app" {
  context = "./app"
  contexts = {
    shared = "target:base"
  }
  tags = ["final-img:v1"]
  output = ["type=docker", "type=local,dest=`+filepath.ToSlash(exportDir)+`"]
}

target "recipe-app" {
  x-quasidock-recipe = "./app/native.json"
  contexts = { shared = "target:base" }
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	storeRoot := t.TempDir()
	st, err := store.Open(storeRoot, false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanStoreDeployments(t, st) })
	ctx := context.New()
	ctx.Store = st
	ctx.Env[remote.RegistryVar] = reg.Host() + "/images"
	ctx.Stdout = &bytes.Buffer{}
	ctx.Stderr = &bytes.Buffer{}

	outcomes, err := RunBake(ctx, BakeOptions{
		Files:        []string{bakeHCL},
		Targets:      []string{"app", "recipe-app"},
		MetadataFile: metaPath,
	})
	if err != nil {
		t.Fatalf("RunBake execution failed: %v", err)
	}
	if outcomes["base"] == nil || outcomes["app"] == nil || outcomes["recipe-app"] == nil {
		t.Fatalf("expected base, Dockerfile app and recipe app outcomes, got %+v", outcomes)
	}
	copied, err := os.ReadFile(filepath.Join(exportDir, "copied.txt"))
	if err != nil || string(copied) != "from-base-target\n" {
		t.Fatalf("expected copied.txt from target:base dependency, got %q (err=%v)", string(copied), err)
	}
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var allMeta map[string]BuildMetadata
	if err := json.Unmarshal(metaBytes, &allMeta); err != nil {
		t.Fatal(err)
	}
	if allMeta["base"].Digest == "" || allMeta["app"].Digest == "" {
		t.Fatalf("expected aggregated metadata for base and app, got %+v", allMeta)
	}

	if err := os.WriteFile(filepath.Join(baseDir, "payload.txt"), []byte("updated base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	updated, err := RunBake(ctx, BakeOptions{Files: []string{bakeHCL}, Targets: []string{"recipe-app"}})
	if err != nil {
		t.Fatal(err)
	}
	if updated["recipe-app"].Image.ManifestDigest == outcomes["recipe-app"].Image.ManifestDigest {
		t.Fatal("native recipe reused its cached image after the source target changed")
	}
}

func TestRunBakeConcurrentDAGAndErrorPropagation(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"left", "right", "top"} {
		sub := filepath.Join(dir, name)
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		exe := name + ".exe"
		if err := os.WriteFile(filepath.Join(sub, exe), []byte("MZ-"+name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, name+".txt"), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var df string
		if name == "top" {
			df = "FROM scratch\nCOPY --from=left /left.txt /left.txt\nCOPY --from=right /right.txt /right.txt\nCOPY top.exe /top.exe\nCMD [\"top.exe\"]\n"
		} else {
			df = "FROM scratch\nCOPY " + name + ".txt /" + name + ".txt\nCOPY " + exe + " /" + exe + "\nCMD [\"" + exe + "\"]\n"
		}
		if err := os.WriteFile(filepath.Join(sub, "Dockerfile"), []byte(df), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	exportDir := filepath.Join(t.TempDir(), "top-local")
	bakeHCL := filepath.Join(dir, "docker-bake.hcl")
	if err := os.WriteFile(bakeHCL, []byte(`
group "default" {
  targets = ["top"]
}

target "left" {
  context = "./left"
}

target "right" {
  context = "./right"
}

target "top" {
  context = "./top"
  contexts = {
    left = "target:left"
    right = "target:right"
  }
  output = ["type=docker", "type=local,dest=`+filepath.ToSlash(exportDir)+`"]
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanStoreDeployments(t, st) })

	ctx := context.New()
	ctx.Store = st
	ctx.Stdout = &bytes.Buffer{}
	ctx.Stderr = &bytes.Buffer{}

	outcomes, err := RunBake(ctx, BakeOptions{Files: []string{bakeHCL}})
	if err != nil {
		t.Fatalf("concurrent diamond RunBake failed: %v", err)
	}
	if outcomes["left"] == nil || outcomes["right"] == nil || outcomes["top"] == nil {
		t.Fatalf("expected all diamond outcomes, got %+v", outcomes)
	}
	for _, f := range []string{"left.txt", "right.txt"} {
		if _, err := os.Stat(filepath.Join(exportDir, f)); err != nil {
			t.Fatalf("missing merged file %s: %v", f, err)
		}
	}

	// Verify failing target stops bake cleanly without racing on shared buffers.
	failHCL := filepath.Join(dir, "fail-bake.hcl")
	if err := os.WriteFile(failHCL, []byte(`
group "default" {
  targets = ["good", "bad"]
}
target "good" { context = "./left" }
target "bad" { context = "./missing-dir" }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RunBake(ctx, BakeOptions{Files: []string{failHCL}}); err == nil || !strings.Contains(err.Error(), `target "bad"`) {
		t.Fatalf("expected error from target bad, got %v", err)
	}
}
