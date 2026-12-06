package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/publishing"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/testregistry"
)

func TestPublicationPatchApplies(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "recipes"), 0755); err != nil {
		t.Fatal(err)
	}
	old, newRecipe := []byte("{\n  \"id\": \"go\",\n  \"version\": \"1\"\n}\n"), []byte("{\n  \"id\": \"go\",\n  \"version\": \"2\"\n}\n")
	path := filepath.Join(dir, "recipes", "go.json")
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	patch := filepath.Join(dir, "pins.patch")
	if err := os.WriteFile(patch, []byte(fullPatch("recipes/go.json", old, newRecipe)), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "apply", patch)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("patch does not apply: %s %v", out, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(newRecipe) {
		t.Fatal("patch changed unexpected bytes")
	}
}

func TestPrepareAndCollectRefreshPinsInOneRun(t *testing.T) {
	workspace := t.TempDir()
	t.Chdir(workspace)
	commit, tag := strings.Repeat("c", 40), "ci-123"
	t.Setenv("GITHUB_SHA", commit)
	t.Setenv("GITHUB_RUN_ID", "123")
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	old, fresh := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	depBytes := []byte(`{"id":"go","version":"2"}`)
	appBytes := []byte(`{"id":"app","version":"1","sdk":{"go":"go:1@` + old + `"},"source":"https://example.test/archive.zip","sha256":"unchanged"}`)
	write("scripts/published-recipes.txt", []byte("go.json\napp.json\n"))
	write("recipes/go.json", depBytes)
	write("recipes/app.json", appBytes)
	dep, err := publishing.Parse("go.json", depBytes)
	if err != nil {
		t.Fatal(err)
	}
	app, err := publishing.Parse("app.json", appBytes)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := publishing.Select([]publishing.Recipe{dep, app}, commit, tag, "", publishing.Baseline{}, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(plan)
	write("plan.json", encoded)
	depReport := publishing.Report{Recipe: dep.File, ID: dep.ID, Version: dep.Version, Digest: fresh, Commit: commit, Tag: tag, Registry: publishing.Registry, RecipeJSON: depBytes}
	encoded, _ = json.Marshal(depReport)
	write("reports/go.report.json", encoded)
	if err := run([]string{"prepare", "plan.json", "app.json", "reports", "prepared", "prepared.txt"}); err != nil {
		t.Fatal(err)
	}
	prepared, err := os.ReadFile("prepared/recipes/app.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prepared), "go:2@"+fresh) || !strings.Contains(string(prepared), `"sha256":"unchanged"`) {
		t.Fatalf("unexpected prepared recipe: %s", prepared)
	}
	preparedApp, err := publishing.Parse(app.File, prepared)
	if err != nil {
		t.Fatal(err)
	}
	appReport := publishing.Report{Recipe: app.File, ID: app.ID, Version: app.Version, Digest: old, Commit: commit, Tag: tag, Registry: publishing.Registry, RecipeJSON: prepared, Pins: preparedApp.Pins}
	encoded, _ = json.Marshal(appReport)
	write("reports/app.report.json", encoded)
	if err := run([]string{"collect", "plan.json", "reports", "result"}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile("result/recipes/app.json")
	if err != nil || string(snapshot) != string(prepared) {
		t.Fatalf("missing exact prepared recipe: %s %v", snapshot, err)
	}
	patch, err := os.ReadFile("result/pins.patch")
	if err != nil || !strings.Contains(string(patch), "go:2@"+fresh) {
		t.Fatalf("missing pin patch: %s %v", patch, err)
	}
	unchanged, err := os.ReadFile("recipes/app.json")
	if err != nil || string(unchanged) != string(appBytes) {
		t.Fatal("publication changed the checked-out recipe")
	}
	if err := run([]string{"collect", "missing-plan.json", "reports", "result"}); err == nil {
		t.Fatal("accepted collection without the frozen plan")
	}
	if err := os.Remove("reports/app.report.json"); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"collect", "plan.json", "reports", "incomplete"}); err == nil {
		t.Fatal("accepted incomplete publication")
	}
	if _, err := os.Stat("incomplete"); !os.IsNotExist(err) {
		t.Fatal("incomplete publication wrote release inputs")
	}
}

func TestRetagPromotionWithoutRebuildAndMatrixPinPatch(t *testing.T) {
	fixture := testregistry.New()
	t.Cleanup(fixture.Close)
	namespace := strings.TrimPrefix(fixture.Server.URL, "http://") + "/images"
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	previous, err := catalog.PushEntries(st, namespace, nil, "latest", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeManifest, Layers: []oci.Descriptor{}})
	if err != nil {
		t.Fatal(err)
	}
	digest := fixture.PutManifest("images/node", "24.22.2", data)
	node24 := publishing.Recipe{ID: "node", Stream: "24", Version: "24.22.2", AliasTags: []string{"24", "lts", "latest"}, Default: true}
	entry := catalog.EntryFromVersions("node", []catalog.VersionEntry{{
		Stream: "24", Version: "24.22.2", Tags: node24.AllTags(), Manifest: digest, Default: true,
	}}, nil, nil)
	staged, err := catalog.PushEntries(st, namespace, []catalog.Entry{entry}, "ci-2", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := catalogRegistry(namespace, "pull,push")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := reg.FetchManifestRef("ci-2")
	if err != nil || candidate.Digest != staged {
		t.Fatalf("staged catalog: %+v %v", candidate, err)
	}
	p := publishing.Plan{
		BaseDigest: previous,
		Selected:   map[string]string{},
		Retag:      map[string]string{node24.Key(): "tags changed"},
		Retained: []publishing.RetainedTarget{{
			Key: node24.Key(), ID: "node", Stream: "24", Version: "24.22.2", Tags: node24.AllTags(), Default: true, Manifest: digest,
		}},
	}
	if err := promote(reg, namespace, p, []publishing.Recipe{node24}, map[string]publishing.Report{}, candidate); err != nil {
		t.Fatalf("retag promote failed: %v", err)
	}
	for _, tag := range []string{"24.22.2", "24", "lts", "latest"} {
		imgReg, err := imageRegistry(namespace, "node", digest, "pull")
		if err != nil {
			t.Fatal(err)
		}
		got, err := imgReg.FetchManifestRef(tag)
		if err != nil || got.Digest != digest {
			t.Fatalf("node:%s = %+v %v, want %s", tag, got, err, digest)
		}
	}

	// Verify collect patches matrix.json alongside rendered recipes.
	workspace := t.TempDir()
	t.Chdir(workspace)
	commit, tag := strings.Repeat("c", 40), "ci-77"
	t.Setenv("GITHUB_SHA", commit)
	t.Setenv("GITHUB_RUN_ID", "77")
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldD := "sha256:" + strings.Repeat("a", 64)
	newD := "sha256:" + strings.Repeat("b", 64)
	write("scripts/published-recipes.txt", "msys2/base.json\nphp/8.5/cli.json\n")
	write("recipes/msys2/tags.json", `{"id":"msys2","streams":[{"name":"base","recipe":"base.json","tags":["base","latest"],"default":true}]}`)
	write("recipes/msys2/base.json", `{"id":"msys2","version":"20261120","entrypoint":["/usr/bin/bash"],"stages":[{"name":"s","sources":[{"path":"a"}]}]}`)
	write("recipes/php/tags.json", `{"id":"php","streams":[{"name":"8.5-cli","recipe":"8.5/cli.json","tags":["8.5-cli","latest"],"default":true}]}`)
	write("recipes/php/matrix.json", `{"template":"recipe.json.tmpl","shared":{"base":"msys2:base@`+oldD+`"},"streams":{"8.5-cli":{"version":"8.5.13"}}}`)
	write("recipes/php/recipe.json.tmpl", `{"id":{{ json .ID }},"version":{{ json .Params.version }},"rootfs":"msys2","entrypoint":["/usr/local/bin/php"],"stages":[{"name":"base","sources":[{"image":{{ json .Params.base }}}]}]}`)
	if err := run([]string{"render"}); err != nil {
		t.Fatalf("render: %v", err)
	}
	if err := run([]string{"render", "--check"}); err != nil {
		t.Fatalf("render --check: %v", err)
	}
	recipes, err := publishing.Load(".")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	plan, err := publishing.Select(recipes, commit, tag, "", publishing.Baseline{}, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	planBytes, _ := json.Marshal(plan)
	write("plan.json", string(planBytes))
	var baseR, phpR publishing.Recipe
	for _, r := range recipes {
		if r.ID == "msys2" {
			baseR = r
		} else {
			phpR = r
		}
	}
	baseRep := publishing.Report{
		Key: baseR.Key(), Slug: baseR.Slug(), Recipe: baseR.File, ID: baseR.ID, Stream: baseR.Stream,
		Version: baseR.Version, Tags: baseR.AllTags(), Digest: newD, Commit: commit, Tag: tag,
		StageTag: baseR.StageTag(tag), Registry: publishing.Registry, RecipeJSON: baseR.Bytes,
	}
	bRepBytes, _ := json.Marshal(baseRep)
	write("reports/"+baseR.Slug()+".report.json", string(bRepBytes))
	if err := run([]string{"prepare", "plan.json", phpR.File, "reports", "prepared", "prepared.txt"}); err != nil {
		t.Fatalf("prepare php: %v", err)
	}
	phpPrep, err := os.ReadFile(filepath.Join("prepared", "recipes", filepath.FromSlash(phpR.File)))
	if err != nil {
		t.Fatal(err)
	}
	parsedPhpPrep, err := publishing.Parse(phpR.File, phpPrep)
	if err != nil {
		t.Fatal(err)
	}
	phpRep := publishing.Report{
		Key: phpR.Key(), Slug: phpR.Slug(), Recipe: phpR.File, ID: phpR.ID, Stream: phpR.Stream,
		Version: phpR.Version, Tags: phpR.AllTags(), Digest: oldD, Commit: commit, Tag: tag,
		StageTag: phpR.StageTag(tag), Registry: publishing.Registry, RecipeJSON: phpPrep, Pins: parsedPhpPrep.Pins,
	}
	pRepBytes, _ := json.Marshal(phpRep)
	write("reports/"+phpR.Slug()+".report.json", string(pRepBytes))
	if err := run([]string{"collect", "plan.json", "reports", "result"}); err != nil {
		t.Fatalf("collect: %v", err)
	}
	patchBytes, err := os.ReadFile("result/pins.patch")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patchBytes), "a/recipes/php/matrix.json") || !strings.Contains(string(patchBytes), "msys2:base@"+newD) {
		t.Fatalf("pins.patch missing matrix.json sync:\n%s", patchBytes)
	}
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "apply", "result/pins.patch")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply pins.patch failed: %s %v", out, err)
	}
	if err := run([]string{"render", "--check"}); err != nil {
		t.Fatalf("render --check failed after applying pins.patch: %v", err)
	}
}

func TestPromotionRetryAndCatalogBaseline(t *testing.T) {
	fixture := testregistry.New()
	t.Cleanup(fixture.Close)
	var interrupt atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if interrupt.Load() && r.Method == http.MethodPut && r.URL.Path == "/v2/images/app/manifests/latest" {
			http.Error(w, "interrupted promotion", http.StatusForbidden)
			return
		}
		fixture.Server.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	namespace := strings.TrimPrefix(server.URL, "http://") + "/images"
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	previous, err := catalog.PushEntries(st, namespace, nil, "latest", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	app := publishing.Recipe{ID: "app", Version: "1"}
	data, err := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeManifest, Layers: []oci.Descriptor{}})
	if err != nil {
		t.Fatal(err)
	}
	digest := fixture.PutManifest("images/app", "ci-1", data)
	entries := []catalog.Entry{{ID: app.ID, Version: app.Version, Manifest: digest}, {ID: "retained", Version: "1", Manifest: digest}}
	annotations := map[string]string{publishing.BaselineAnnotation: `{"commit":"example"}`}
	staged, err := catalog.PushEntries(st, namespace, entries, "ci-1", annotations, false)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := catalogRegistry(namespace, "pull,push")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := reg.FetchManifestRef("ci-1")
	if err != nil || candidate.Digest != staged {
		t.Fatalf("wrong staged catalog digest: %+v %v", candidate, err)
	}
	p := publishing.Plan{BaseDigest: previous}
	reports := map[string]publishing.Report{app.ID: {Digest: digest}}
	ordered := []publishing.Recipe{app, {ID: "retained", Version: "1"}}
	interrupt.Store(true)
	if err := promote(reg, namespace, p, ordered, reports, candidate); err == nil {
		t.Fatal("promotion succeeded despite a failed image tag")
	}
	old, err := reg.FetchManifestRef("latest")
	if err != nil || old.Digest != previous {
		t.Fatalf("an interrupted promotion advanced the catalog: %+v %v", old, err)
	}
	interrupt.Store(false)
	if err := promote(reg, namespace, p, ordered, reports, candidate); err != nil {
		t.Fatal(err)
	}
	latest, err := reg.FetchManifestRef("latest")
	if err != nil || latest.Digest != staged {
		t.Fatalf("promotion did not write the exact stage bytes: %+v %v", latest, err)
	}
	cat, metadata, err := catalog.ReadManifest(st, reg, latest)
	if err != nil || len(cat.Apps) != 2 || metadata[publishing.BaselineAnnotation] != annotations[publishing.BaselineAnnotation] {
		t.Fatalf("catalog lost images or metadata: %+v %+v %v", cat, metadata, err)
	}
	if loaded, err := catalog.Load(st, namespace, false); err != nil || len(loaded.Catalog.Apps) != 2 {
		t.Fatalf("the existing catalog reader failed: %+v %v", loaded, err)
	}
	imageWrites := fixture.Count("PUT /v2/images/app/manifests/")
	if err := promote(reg, namespace, p, ordered, reports, candidate); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.PushEntries(st, namespace, entries, "latest", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := promote(reg, namespace, p, ordered, reports, candidate); err == nil {
		t.Fatal("a stale retry accepted a newer catalog")
	}
	if fixture.Count("PUT /v2/images/app/manifests/") != imageWrites || fixture.Count("PUT /v2/images/retained/manifests/") != 0 {
		t.Fatal("retry overwrote live or carried-forward image tags")
	}
}

func TestChangedPathsUseThePublishedCommit(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, err := git("init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	commit := func(message string) string {
		t.Helper()
		if _, err := git("add", "--all"); err != nil {
			t.Fatal(err)
		}
		if _, err := git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--no-gpg-sign", "-m", message); err != nil {
			t.Fatal(err)
		}
		sha, err := git("rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(sha))
	}
	if err := os.Mkdir("recipes", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("recipes/old name.patch", []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	base := commit("published")
	if err := os.Rename("recipes/old name.patch", "recipes/new name.patch"); err != nil {
		t.Fatal(err)
	}
	commit("recipe input rename from a superseded push")
	if err := os.WriteFile("README.md", []byte("documentation\n"), 0600); err != nil {
		t.Fatal(err)
	}
	head := commit("documentation")
	want := []string{"README.md", "recipes/new name.patch", "recipes/old name.patch"}
	paths, err := changedPaths(base, head)
	if err != nil || !slices.Equal(paths, want) {
		t.Fatalf("diff lost unpublished or renamed inputs: %v %v", paths, err)
	}
	if _, err := changedPaths(head, base); err == nil {
		t.Fatal("accepted a publication from before the published commit")
	}

	if _, err := git("checkout", "--orphan", "rewritten", head); err != nil {
		t.Fatal(err)
	}
	rewritten := commit("rewritten history")
	checkout := t.TempDir()
	if _, err := git("clone", "--no-local", "--single-branch", "--branch", "rewritten", ".", checkout); err != nil {
		t.Fatal(err)
	}
	t.Chdir(checkout)
	if _, err := git("cat-file", "-e", base+"^{commit}"); err == nil {
		t.Fatal("the rewritten checkout already has the published commit")
	}
	paths, err = changedPaths(base, rewritten)
	if err != nil || !slices.Equal(paths, want) {
		t.Fatalf("diff from a fetched baseline: %v %v", paths, err)
	}
}
