package publishing

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/catalog"
)

func sampleRecipe(t *testing.T, id string, pins ...string) Recipe {
	t.Helper()
	sdk := map[string]string{}
	for _, pin := range pins {
		sdk[strings.Split(pin, ":")[0]] = pin
	}
	data, _ := json.Marshal(map[string]any{"id": id, "version": "1", "sdk": sdk})
	r, err := Parse(id+".json", data)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSelectAffectedRecipes(t *testing.T) {
	old := "sha256:" + strings.Repeat("a", 64)
	tools, err := Parse("tools.json", []byte(`{"id":"tools","version":"1","rootfs":"msys2","stages":[{"sources":[{"path":"shared/build scripts"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	app, err := Parse("app.json", []byte(`{"id":"app","version":"1","sdk":{"tools":"tools:1@`+old+`"},"builds":[{"stages":[{"sources":[{"context":{"root":"shared","paths":["code.c"]}}]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	child := sampleRecipe(t, "child", "app:1@"+old)
	leaf := sampleRecipe(t, "leaf")
	removed := sampleRecipe(t, "removed")
	recipes := []Recipe{child, tools, leaf, app}
	baseline := Baseline{Prepared: map[string]string{app.ID: RecipeDigest(app.Bytes)}}
	var entries []catalog.Entry
	for _, r := range append(slices.Clone(recipes), removed) {
		entries = append(entries, catalog.Entry{ID: r.ID, Version: r.Version, Manifest: old})
		if r.ID != app.ID {
			baseline.Prepared[r.ID] = old
		}
	}
	for _, tc := range []struct {
		name    string
		changed []string
		want    []string
	}{
		{"leaf", []string{"recipes/leaf.json"}, []string{"leaf"}},
		{"shared directory", []string{"recipes/shared/build scripts/deleted.sh"}, []string{"app", "child", "tools"}},
		{"nested build context", []string{"recipes/shared/code.c"}, []string{"app", "child"}},
		{"path boundary", []string{"recipes/shared-other/code.c"}, nil},
		{"reviewed pin patch", []string{"recipes/app.json"}, nil},
		{"pin patch and input", []string{"recipes/app.json", "recipes/shared/code.c"}, []string{"app", "child"}},
		{"MSYS2 account support", []string{"internal/builder/rootfs.go", "internal/rootfs/shims.go"}, []string{"app", "child", "tools"}},
		{"MSYS2 runtime only", []string{"internal/rootfs/watch.go"}, nil},
		{"docs and toolchain", []string{"README.md", "go.mod", "internal/builder/builder.go"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Select(recipes, strings.Repeat("c", 40), "ci-1", old, baseline, entries, tc.changed, false)
			if err != nil {
				t.Fatal(err)
			}
			if ids := slices.Sorted(maps.Keys(p.Selected)); !slices.Equal(ids, tc.want) {
				t.Fatalf("planned builds %v, want %v", ids, tc.want)
			}
			if !p.Changed() || !slices.Equal(p.Removed, []string{"removed"}) || len(p.Retained) != len(recipes)-len(tc.want) {
				t.Fatalf("unexpected catalog plan: %+v", p)
			}
		})
	}
	noOp, err := Select(recipes, strings.Repeat("c", 40), "ci-1", old, baseline, entries[:len(recipes)], []string{"README.md"}, false)
	if err != nil || noOp.Changed() {
		t.Fatalf("documentation push should skip publication: %+v, %v", noOp, err)
	}
	newRecipe := sampleRecipe(t, "new-recipe")
	newApp, err := Select(append(recipes, newRecipe), strings.Repeat("c", 40), "ci-1", old, baseline, entries, nil, false)
	if err != nil || len(newApp.Selected) != 1 || newApp.Selected[newRecipe.ID] != "new recipe" {
		t.Fatalf("new allowlist entry was not selected: %+v, %v", newApp, err)
	}
}

func TestTargetedReportsKeepUnselectedPins(t *testing.T) {
	old, current := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	dep := sampleRecipe(t, "go")
	app := sampleRecipe(t, "app", "go:1@"+old)
	recipes := []Recipe{dep, app}
	baseline := Baseline{Prepared: map[string]string{dep.ID: RecipeDigest(dep.Bytes), app.ID: old}}
	entries := []catalog.Entry{{ID: dep.ID, Version: dep.Version, Manifest: current}, {ID: app.ID, Version: app.Version, Manifest: old}}
	p, err := Select(recipes, strings.Repeat("c", 40), "ci-1", old, baseline, entries, []string{"recipes/app.json"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Dependencies(app)) != 0 || !slices.Equal(p.ExternalPins(recipes), app.Pins) {
		t.Fatalf("planned dependencies do not match committed pins: %+v", p)
	}
	data, err := p.Prepare(app, recipes, nil)
	if err != nil || string(data) != string(app.Bytes) {
		t.Fatalf("prepare changed a committed pin: %s %v", data, err)
	}
	reports := map[string]Report{app.ID: sampleReport(app, current)}
	if err := p.ValidateReports(recipes, reports); err != nil {
		t.Fatal(err)
	}
	reports[dep.ID] = sampleReport(dep, current)
	if err := p.ValidateReports(recipes, reports); err == nil {
		t.Fatal("accepted a report for an unselected recipe")
	}
}
func sampleReport(r Recipe, digest string) Report {
	return Report{Recipe: r.File, ID: r.ID, Version: r.Version, Digest: digest, Commit: strings.Repeat("c", 40), Tag: "ci-1", Registry: Registry, RecipeJSON: r.Bytes, Pins: r.Pins}
}

func fullPlan(t *testing.T, recipes ...Recipe) Plan {
	t.Helper()
	p, err := Select(recipes, strings.Repeat("c", 40), "ci-1", "", Baseline{}, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPublishRefreshesPinsFromSameRun(t *testing.T) {
	old, newDigest := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	dep := sampleRecipe(t, "go")
	app := sampleRecipe(t, "fzf", "go:1@"+old)
	recipes := []Recipe{dep, app}
	plan := fullPlan(t, recipes...)
	reports := map[string]Report{"go": sampleReport(dep, newDigest)}
	before := string(app.Bytes)
	prepared, err := plan.Prepare(app, recipes, reports)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prepared), newDigest) || string(app.Bytes) != before {
		t.Fatal("publication did not update a copy of the pin")
	}
	preparedApp, err := Parse(app.File, prepared)
	if err != nil {
		t.Fatal(err)
	}
	complete := map[string]Report{"go": reports["go"], "fzf": sampleReport(preparedApp, old)}
	if err := plan.ValidateReports(recipes, complete); err != nil {
		t.Fatalf("freshly prepared pins cannot be promoted in the same run: %v", err)
	}
	app, err = Parse(app.File, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := plan.Prepare(app, recipes, reports); err != nil || string(got) != string(prepared) {
		t.Fatalf("publish changed prepared recipe: %v", err)
	}
	for _, change := range []func(*Report){func(r *Report) { r.ID = "other" }, func(r *Report) { r.Commit = "other" }, func(r *Report) { r.Tag = "ci-2" }, func(r *Report) { r.Registry = "ghcr.io/other" }, func(r *Report) { r.Digest = "invalid" }} {
		rp := reports["go"]
		change(&rp)
		if _, err := plan.Prepare(app, recipes, map[string]Report{"go": rp}); err == nil {
			t.Fatal("accepted foreign or malformed dependency result")
		}
	}
	if _, err := plan.Prepare(app, recipes, nil); err == nil {
		t.Fatal("accepted missing dependency")
	}
}
func TestOrderAndCycle(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	root := sampleRecipe(t, "go")
	app := sampleRecipe(t, "fzf", "go:1@"+digest)
	ordered, err := Order([]Recipe{app, root})
	if err != nil || ordered[0].ID != "go" {
		t.Fatalf("dependency order: %v %v", ordered, err)
	}
	root = sampleRecipe(t, "go", "fzf:1@"+digest)
	if _, err := Order([]Recipe{root, app}); err == nil {
		t.Fatal("accepted cyclic dependencies")
	}
}
func TestReportRoundTripAndCompleteness(t *testing.T) {
	r := sampleRecipe(t, "go")
	r.Bytes = append(r.Bytes, '\n')
	rp := sampleReport(r, "sha256:"+strings.Repeat("a", 64))
	dir := t.TempDir()
	data, _ := json.MarshalIndent(rp, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "go.report.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	reports, err := ReadReports(dir)
	if err != nil {
		t.Fatal(err)
	}
	plan := fullPlan(t, r)
	if err := plan.ValidateReports([]Recipe{r}, reports); err != nil {
		t.Fatal(err)
	}
	if string(reports["go"].RecipeJSON) != string(r.Bytes) {
		t.Fatal("report serialization changed recipe bytes")
	}
	if err := plan.ValidateReports([]Recipe{r}, nil); err == nil {
		t.Fatal("accepted incomplete reports")
	}
	if err := os.WriteFile(filepath.Join(dir, "duplicate.report.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadReports(dir); err == nil {
		t.Fatal("accepted duplicate reports")
	}
}

func TestWorkflowAlwaysVerifiesAndPromotes(t *testing.T) {
	dep := sampleRecipe(t, "go")
	app := sampleRecipe(t, "fzf", "go:1@sha256:"+strings.Repeat("a", 64))
	workflow := Workflow([]Recipe{dep, app})
	for _, expected := range []string{"branches: [dev]", "options: [auto, full]", "needs: [plan, prepare, image_go]", "contains(fromJSON(needs.plan.outputs.selected), 'fzf')", "needs.image_go.result == 'skipped' && !contains(fromJSON(needs.plan.outputs.selected), 'go')", "needs.plan.outputs.changed == 'true'"} {
		if !strings.Contains(workflow, expected) {
			t.Fatalf("missing workflow condition: %s", expected)
		}
	}
	previous := -1
	for _, step := range []string{"Collect verified results and pin patch", "Publish candidate catalog", "Verify anonymous access before promotion", "Promote exact verified digests with the catalog last", "Verify final tags, pins, and searchable catalog anonymously"} {
		at := strings.Index(workflow, "      - name: "+step+"\n        shell: bash\n")
		if at <= previous {
			t.Fatalf("step %q is missing, conditional, or out of order", step)
		}
		previous = at
	}
	if !strings.Contains(workflow, "find out/publishing/recipes") {
		t.Fatal("release checks do not use prepared recipes")
	}
	if !strings.Contains(workflow, "quasidock-publish render --check") {
		t.Fatal("plan job does not verify rendered matrix recipes")
	}
	reusable, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "publish-image.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(reusable), "dependencies out/plan/plan.json") || !strings.Contains(string(reusable), "prepare out/plan/plan.json") {
		t.Fatal("image workers must use the frozen plan to select dependency reports")
	}
}

func TestValidationRejectsStalePreparedRecipesAndPins(t *testing.T) {
	old, updated := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	dep := sampleRecipe(t, "go")
	app := sampleRecipe(t, "app", "go:1@"+old)
	recipes := []Recipe{dep, app}
	plan := fullPlan(t, recipes...)
	depReport := sampleReport(dep, updated)
	prepared, err := plan.Prepare(app, recipes, map[string]Report{"go": depReport})
	if err != nil {
		t.Fatal(err)
	}
	preparedApp, err := Parse(app.File, prepared)
	if err != nil {
		t.Fatal(err)
	}
	valid := sampleReport(preparedApp, old)
	for _, change := range []func(*Report){
		func(r *Report) { r.RecipeJSON = app.Bytes },
		func(r *Report) { r.Pins = app.Pins },
		func(r *Report) { r.ID = "wrong" },
		func(r *Report) {
			r.RecipeJSON = append([]byte(nil), r.RecipeJSON...)
			r.RecipeJSON = append(r.RecipeJSON, ' ')
		},
	} {
		altered := valid
		change(&altered)
		if err := plan.ValidateReports(recipes, map[string]Report{"go": depReport, "app": altered}); err == nil {
			t.Fatal("accepted a stale or inconsistent publication report")
		}
	}
}

func TestMultiVersionAndIntraRepoPublishingGraph(t *testing.T) {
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

	oldA := "sha256:" + strings.Repeat("a", 64)
	oldB := "sha256:" + strings.Repeat("b", 64)
	newA := "sha256:" + strings.Repeat("c", 64)

	write("scripts/published-recipes.txt", strings.Join([]string{
		"msys2/base.json",
		"msys2/devel.json",
		"php/8.5/cli.json",
		"php/8.5/fpm.json",
		"composer.json",
	}, "\n")+"\n")
	write("recipes/msys2/tags.json", `{
  "id": "msys2",
  "streams": [
    {"name": "base", "recipe": "base.json", "tags": ["{version}-base", "base", "latest"], "default": true},
    {"name": "devel", "recipe": "devel.json", "tags": ["devel"]}
  ]
}`)
	write("recipes/msys2/base.json", `{"id":"msys2","version":"20261120","entrypoint":["/usr/bin/bash"],"stages":[{"name":"s","sources":[{"path":"base.txt"}]}]}`)
	write("recipes/msys2/devel.json", `{"id":"msys2","version":"20261120-devel","entrypoint":["/usr/bin/bash"],"stages":[{"name":"s","sources":[{"image":"msys2:base@`+oldA+`"}]}]}`)
	write("recipes/php/tags.json", `{
  "id": "php",
  "streams": [
    {"name": "8.5-cli", "recipe": "8.5/cli.json", "tags": ["{version}-cli", "8.5-cli", "cli", "latest"], "default": true},
    {"name": "8.5-fpm", "recipe": "8.5/fpm.json", "tags": ["8.5-fpm", "fpm"]}
  ]
}`)
	write("recipes/php/8.5/cli.json", `{"id":"php","version":"8.5.13","entrypoint":["/usr/local/bin/php"],"stages":[{"name":"s","sources":[{"image":"msys2:devel@`+oldB+`"},{"path":"../shared/build.sh"}]}]}`)
	write("recipes/php/8.5/fpm.json", `{"id":"php","version":"8.5.13-fpm","entrypoint":["/usr/local/bin/php-fpm"],"stages":[{"name":"s","sources":[{"image":"msys2:devel@`+oldB+`"},{"path":"../shared/build.sh"}]}]}`)
	write("recipes/composer.json", `{"id":"composer","version":"2.11.3","entrypoint":["/usr/local/bin/composer"],"stages":[{"name":"s","sources":[{"image":"php:8.5-cli@`+oldA+`"}]}]}`)

	recipes, err := Load(root)
	if err != nil {
		t.Fatalf("Load multi-version repo: %v", err)
	}
	ordered, err := Order(recipes)
	if err != nil {
		t.Fatalf("Order: %v", err)
	}
	var orderKeys []string
	for _, r := range ordered {
		orderKeys = append(orderKeys, r.Key())
	}
	if slices.Index(orderKeys, "msys2:base") > slices.Index(orderKeys, "msys2:devel") {
		t.Fatalf("msys2:base must precede msys2:devel: %v", orderKeys)
	}
	if slices.Index(orderKeys, "php:8.5-cli") > slices.Index(orderKeys, "composer") {
		t.Fatalf("php:8.5-cli must precede composer: %v", orderKeys)
	}

	// Verify unique staging tags & workflow job IDs for concurrent streams.
	wf := Workflow(ordered)
	for _, want := range []string{
		"image_msys2__base:",
		"image_msys2__devel:",
		"image_php__8_5_cli:",
		"image_php__8_5_fpm:",
		"slug: php--8.5-cli",
		"slug: php--8.5-fpm",
	} {
		if !strings.Contains(wf, want) {
			t.Fatalf("workflow missing %q", want)
		}
	}

	// Verify nested relative changedInput (../shared/build.sh) selects php streams + composer, not msys2.
	baseline := Baseline{
		Commit:   strings.Repeat("d", 40),
		Prepared: map[string]string{},
		Tags:     map[string][]string{},
	}
	var catEntries []catalog.Entry
	byRepo := map[string][]catalog.VersionEntry{}
	for _, r := range ordered {
		baseline.Prepared[r.Key()] = RecipeDigest(r.Bytes)
		baseline.Tags[r.Key()] = r.AllTags()
		byRepo[r.ID] = append(byRepo[r.ID], catalog.VersionEntry{
			Stream:   r.Stream,
			Version:  r.Version,
			Tags:     r.AllTags(),
			Manifest: oldA,
			Default:  r.Default,
		})
	}
	for id, vs := range byRepo {
		catEntries = append(catEntries, catalog.EntryFromVersions(id, vs, nil, nil))
	}

	p, err := Select(ordered, strings.Repeat("e", 40), "ci-5", oldA, baseline, catEntries, []string{"recipes/php/shared/build.sh"}, false)
	if err != nil {
		t.Fatalf("Select nested shared input: %v", err)
	}
	gotSelected := slices.Sorted(maps.Keys(p.Selected))
	wantSelected := []string{"composer", "php:8.5-cli", "php:8.5-fpm"}
	if !slices.Equal(gotSelected, wantSelected) {
		t.Fatalf("selected = %v, want %v", gotSelected, wantSelected)
	}

	// Verify Prepare preserves alias tag "php:8.5-cli" while updating digest.
	var phpCLI, comp Recipe
	for _, r := range ordered {
		switch r.Key() {
		case "php:8.5-cli":
			phpCLI = r
		case "composer":
			comp = r
		}
	}
	cliReport := Report{
		Key: phpCLI.Key(), Slug: phpCLI.Slug(), Recipe: phpCLI.File, ID: phpCLI.ID, Stream: phpCLI.Stream,
		Version: phpCLI.Version, Tags: phpCLI.AllTags(), Digest: newA, Commit: p.Commit, Tag: p.Tag,
		StageTag: phpCLI.StageTag(p.Tag), Registry: Registry, RecipeJSON: phpCLI.Bytes, Pins: phpCLI.Pins,
	}
	preparedComp, err := p.Prepare(comp, ordered, map[string]Report{phpCLI.Key(): cliReport})
	if err != nil {
		t.Fatalf("Prepare composer: %v", err)
	}
	if !strings.Contains(string(preparedComp), `"php:8.5-cli@`+newA+`"`) {
		t.Fatalf("Prepare did not preserve alias tag php:8.5-cli: %s", preparedComp)
	}

	// Verify tag-only Retag selects 0 builds and marks only the retagged stream.
	retagged := slices.Clone(ordered)
	for i := range retagged {
		if retagged[i].Key() == "php:8.5-fpm" {
			retagged[i].AliasTags = append(slices.Clone(retagged[i].AliasTags), "8-fpm")
		}
	}
	pRetag, err := Select(retagged, strings.Repeat("e", 40), "ci-6", oldA, baseline, catEntries, []string{"recipes/php/tags.json"}, false)
	if err != nil {
		t.Fatalf("Select tag-only retag: %v", err)
	}
	if len(pRetag.Selected) != 0 {
		t.Fatalf("tag-only change unexpectedly selected builds: %v", pRetag.Selected)
	}
	if _, ok := pRetag.Retag["php:8.5-fpm"]; !ok || len(pRetag.Retag) != 1 {
		t.Fatalf("expected php:8.5-fpm in Retag, got %+v", pRetag.Retag)
	}
	if !pRetag.Changed() {
		t.Fatal("retag-only plan should report Changed() == true")
	}
}

func TestRepoRenderedRecipesUpToDate(t *testing.T) {
	if _, err := RenderAll(filepath.Join("..", ".."), nil, true); err != nil {
		t.Fatal(err)
	}
}
