package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/publishing"
	"github.com/quasidock/quasidock/internal/recipe"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
)

func validCommit(commit string) bool {
	if len(commit) != 40 {
		return false
	}
	_, err := hex.DecodeString(commit)
	return err == nil
}

func publishingStore() (*store.Store, error) {
	root := os.Getenv("QUASIDOCK_HOME")
	if root == "" {
		return nil, fmt.Errorf("set QUASIDOCK_HOME to an isolated publishing store")
	}
	return store.Open(root, false, "")
}

func git(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...) //nolint:gosec // arguments are Git operations, commit IDs and fixed references
	var stderr strings.Builder
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return data, nil
}

func changedPaths(base, commit string) ([]string, error) {
	if !validCommit(base) || !validCommit(commit) {
		return nil, fmt.Errorf("invalid baseline or source commit")
	}
	if _, err := git("cat-file", "-e", base+"^{commit}"); err != nil {
		// A rewritten dev branch may no longer include the published commit.
		if _, err := git("fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "origin", base); err != nil {
			return nil, fmt.Errorf("cannot fetch the published source commit: %w", err)
		}
	}
	if base != commit {
		// Compare the exact snapshots after a rebase, while rejecting older tips.
		_, err := git("merge-base", "--is-ancestor", commit, base)
		if err == nil {
			return nil, fmt.Errorf("source commit is older than the published source commit")
		}
		var status *exec.ExitError
		if !errors.As(err, &status) || status.ExitCode() != 1 {
			return nil, fmt.Errorf("cannot compare with the published source commit: %w", err)
		}
	}
	data, err := git("diff", "--name-only", "--no-renames", "-z", base, commit, "--")
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"), nil
}

func catalogRegistry(namespace, actions string) (*registry.Registry, error) {
	ref, err := registry.ParseReference(namespace + "/" + catalog.Name + ":latest")
	if err != nil {
		return nil, err
	}
	return registry.New(ref, actions, false)
}

func planRun(recipes []publishing.Recipe, commit, tag, out string, full bool) error {
	const bootstrap = "dispatch Publish images on dev with scope=full to establish a publishing baseline"
	current, err := git("ls-remote", "--exit-code", "origin", "refs/heads/dev")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0755); err != nil {
		return err
	}
	tip := strings.Fields(string(current))
	if len(tip) != 2 || !validCommit(tip[0]) || tip[1] != "refs/heads/dev" {
		return fmt.Errorf("could not identify the current dev commit")
	}
	if tip[0] != commit {
		if full {
			return fmt.Errorf("this full publish is for an older dev commit; dispatch it from the current head")
		}
		return writePlanStatus(out, nil, "A newer dev commit superseded this publication run.")
	}
	st, err := publishingStore()
	if err != nil {
		return err
	}
	reg, err := catalogRegistry(publishing.Registry, "pull")
	if err != nil {
		return err
	}
	manifest, err := reg.FetchManifestIfThere("latest")
	if err != nil {
		return err
	}
	var baseDigest string
	if manifest != nil {
		baseDigest = manifest.Digest
	}
	var baseline publishing.Baseline
	var entries []catalog.Entry
	var changed []string
	if !full {
		if manifest == nil {
			return fmt.Errorf("catalog:latest is missing; %s", bootstrap)
		}
		cat, annotations, err := catalog.ReadManifest(st, reg, *manifest)
		if err != nil {
			return err
		}
		var ok bool
		baseline, ok = publishing.ParseBaselineAnnotation(annotations)
		if !ok || cat.Registry != publishing.Registry {
			return fmt.Errorf("catalog:latest has no valid publishing baseline; %s", bootstrap)
		}
		entries = cat.Apps
		changed, err = changedPaths(baseline.Commit, commit)
		if err != nil {
			return fmt.Errorf("%w; %s", err, bootstrap)
		}
	}
	p, err := publishing.Select(recipes, commit, tag, baseDigest, baseline, entries, changed, full)
	if err != nil {
		return err
	}
	if err := writePlanStatus(out, &p, ""); err != nil {
		return err
	}
	if !p.Changed() {
		return verifyRetained(p.Retained, nil)
	}
	for _, pin := range p.ExternalPins(recipes) {
		expectedVersion := pin.Version
		if pin.PreserveTag {
			expectedVersion = ""
		}
		if _, err := verifySignedImage(st, pin.ID, expectedVersion, pin.Digest); err != nil {
			return fmt.Errorf("cannot verify committed dependency %s:%s@%s: %w", pin.ID, pin.Version, pin.Digest, err)
		}
	}
	return nil
}

func writePlanStatus(out string, p *publishing.Plan, note string) error {
	keys := []string{}
	var changed bool
	var summary strings.Builder
	summary.WriteString("## Image publication plan\n\n")
	if p != nil {
		for key := range p.Selected {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		retags := slices.Sorted(maps.Keys(p.Retag))
		changed = p.Changed()
		fmt.Fprintf(&summary, "Build **%d**, retag **%d**, carry forward **%d**, remove from catalog **%d**.\n\n", len(keys), len(retags), len(p.Retained)-len(retags), len(p.Removed))
		for _, key := range keys {
			fmt.Fprintf(&summary, "- `%s` — %s\n", key, p.Selected[key])
		}
		for _, key := range retags {
			fmt.Fprintf(&summary, "- Retag `%s` — %s\n", key, p.Retag[key])
		}
		for _, key := range p.Removed {
			fmt.Fprintf(&summary, "- Remove `%s` from the catalog\n", key)
		}
		if !changed {
			note = "The published catalog already covers this revision's recipe inputs."
		}
		if err := writeJSON(filepath.Join(out, "plan.json"), p); err != nil {
			return err
		}
	}
	if note != "" {
		fmt.Fprintf(&summary, "%s\n", note)
	}
	if err := os.WriteFile(filepath.Join(out, "summary.md"), []byte(summary.String()), 0644); err != nil {
		return err
	}
	selected, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	outputs := fmt.Sprintf("selected=%s\nbuild=%t\nchanged=%t\n", selected, len(keys) > 0, changed)
	return os.WriteFile(filepath.Join(out, "outputs.txt"), []byte(outputs), 0644)
}

func collect(p publishing.Plan, ordered []publishing.Recipe, reports map[string]publishing.Report, out string) error {
	if err := os.MkdirAll(filepath.Join(out, "recipes"), 0755); err != nil {
		return err
	}
	var patch, summary strings.Builder
	fmt.Fprintf(&summary, "# Publication %s\n\nSource commit `%s`.\n\n", p.Tag, p.Commit)
	allReplacements := map[string]string{}
	builtByFile := map[string][]byte{}
	copiedTags := map[string]bool{}
	for _, r := range ordered {
		rp, built := reports[r.Key()]
		if !built {
			continue
		}
		dst := filepath.Join(out, "recipes", filepath.FromSlash(r.File))
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, rp.RecipeJSON, 0644); err != nil {
			return err
		}
		builtByFile[r.File] = rp.RecipeJSON
		if !copiedTags[r.ID] {
			tagsSrc := filepath.Join("recipes", r.ID, recipe.TagManifestName)
			if tagsData, err := os.ReadFile(tagsSrc); err == nil {
				tagsDst := filepath.Join(out, "recipes", r.ID, recipe.TagManifestName)
				if err := os.MkdirAll(filepath.Dir(tagsDst), 0755); err != nil {
					return err
				}
				if err := os.WriteFile(tagsDst, tagsData, 0644); err != nil {
					return err
				}
				copiedTags[r.ID] = true
			}
		}
		fmt.Fprintf(&summary, "- Built `%s` (`%s:%s`) at `%s` (%s)\n", r.Key(), r.ID, r.Version, rp.Digest, p.Selected[r.Key()])
		if string(r.Bytes) != string(rp.RecipeJSON) {
			patch.WriteString(fullPatch("recipes/"+r.File, r.Bytes, rp.RecipeJSON))
			if _, repl, err := p.PrepareWithReplacements(r, ordered, reports); err == nil {
				maps.Copy(allReplacements, repl)
			}
		}
	}
	patchedMatrices, err := publishing.SyncMatrixPins(".", allReplacements, builtByFile)
	if err != nil {
		return err
	}
	for _, matrixRel := range slices.Sorted(maps.Keys(patchedMatrices)) {
		orig, err := os.ReadFile(filepath.FromSlash(matrixRel))
		if err != nil {
			return err
		}
		patch.WriteString(fullPatch(matrixRel, orig, patchedMatrices[matrixRel]))
	}
	for _, entry := range p.Retained {
		if reason, retag := p.Retag[entry.Key]; retag {
			fmt.Fprintf(&summary, "- Retagged `%s` (`%s:%s`) at `%s` (%s)\n", entry.Key, entry.ID, entry.Version, entry.Manifest, reason)
		} else {
			fmt.Fprintf(&summary, "- Carried forward `%s` (`%s:%s`) at `%s`\n", entry.Key, entry.ID, entry.Version, entry.Manifest)
		}
	}
	for _, key := range p.Removed {
		fmt.Fprintf(&summary, "- Removed `%s` from the candidate catalog\n", key)
	}
	summary.WriteString("\nReview and commit any changes in pins.patch to synchronize source recipes before running Reproduce.\n")
	if err := os.WriteFile(filepath.Join(out, "pins.patch"), []byte(patch.String()), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "summary.md"), []byte(summary.String()), 0644); err != nil {
		return err
	}
	return writeJSON(filepath.Join(out, "images.json"), reports)
}

func stageCatalog(st *store.Store, p publishing.Plan, ordered []publishing.Recipe, reports map[string]publishing.Report) (string, error) {
	retainedByKey := make(map[string]publishing.RetainedTarget, len(p.Retained))
	for _, rt := range p.Retained {
		retainedByKey[rt.Key] = rt
	}
	baseline := publishing.Baseline{
		Commit:   p.Commit,
		Prepared: make(map[string]string, len(ordered)),
		Tags:     make(map[string][]string, len(ordered)),
	}
	for key, digest := range p.Prepared {
		baseline.Prepared[key] = digest
	}

	type repoAccum struct {
		id       string
		versions []catalog.VersionEntry
		homepage *string
		license  *string
	}
	repoOrder := []string{}
	repos := map[string]*repoAccum{}
	getRepo := func(id string) *repoAccum {
		acc, ok := repos[id]
		if !ok {
			acc = &repoAccum{id: id}
			repos[id] = acc
			repoOrder = append(repoOrder, id)
		}
		return acc
	}

	for _, r := range ordered {
		key := r.Key()
		allTags := r.AllTags()
		baseline.Tags[key] = allTags
		acc := getRepo(r.ID)

		if rp, built := reports[key]; built {
			info, err := remote.FetchInfo(st, publishing.Registry, rp.Ref(), false)
			if err != nil {
				return "", err
			}
			if info.Config.ID != r.ID || info.Config.Version != r.Version || info.ManifestDigest != rp.Digest {
				return "", fmt.Errorf("staged image %s does not match its build report", key)
			}
			ve := catalog.VersionEntryOf(r.Stream, allTags, r.Default, info)
			acc.versions = append(acc.versions, ve)
			if r.Default || acc.homepage == nil {
				acc.homepage = info.Config.Homepage
			}
			if r.Default || acc.license == nil {
				acc.license = info.Config.License
			}
			baseline.Prepared[key] = publishing.RecipeDigest(rp.RecipeJSON)
			continue
		}
		rt, ok := retainedByKey[key]
		if !ok {
			return "", fmt.Errorf("missing retained target %s", key)
		}
		ve := rt.Entry
		ve.Stream = r.Stream
		ve.Tags = allTags
		ve.Default = r.Default
		acc.versions = append(acc.versions, ve)
		if r.Default || acc.homepage == nil {
			acc.homepage = rt.Homepage
		}
		if r.Default || acc.license == nil {
			acc.license = rt.License
		}
	}

	entries := make([]catalog.Entry, 0, len(repoOrder))
	for _, id := range repoOrder {
		acc := repos[id]
		entries = append(entries, catalog.EntryFromVersions(id, acc.versions, acc.homepage, acc.license))
	}
	metadata, err := json.Marshal(baseline)
	if err != nil {
		return "", err
	}
	return catalog.PushEntries(st, publishing.Registry, entries, p.Tag, map[string]string{publishing.BaselineAnnotationV2: string(metadata)}, false)
}

func release(operation string, st *store.Store, p publishing.Plan, ordered []publishing.Recipe, reports map[string]publishing.Report, out string) error {
	digestPath := filepath.Join(out, "catalog.digest")
	if operation == "catalog" {
		digest, err := stageCatalog(st, p, ordered, reports)
		if err != nil {
			return err
		}
		return os.WriteFile(digestPath, []byte(digest), 0644)
	}
	expected, err := os.ReadFile(digestPath)
	if err != nil {
		return err
	}
	actions := "pull"
	if operation == "promote" {
		actions = "pull,push"
	}
	reg, err := catalogRegistry(publishing.Registry, actions)
	if err != nil {
		return err
	}
	catalogTag := p.Tag
	if operation == "verify-release" {
		catalogTag = "latest"
	}
	candidate, err := reg.FetchManifestRef(catalogTag)
	if err != nil {
		return err
	}
	if candidate.Digest != string(expected) {
		return fmt.Errorf("catalog:%s does not match the assembled publication", catalogTag)
	}
	if operation == "promote" {
		return promote(reg, publishing.Registry, p, ordered, reports, candidate)
	}
	cat, _, err := catalog.ReadManifest(st, reg, candidate)
	if err != nil {
		return err
	}
	if err := verifyCatalog(cat, p, ordered, reports); err != nil {
		return err
	}
	retainedByKey := make(map[string]publishing.RetainedTarget, len(p.Retained))
	for _, rt := range p.Retained {
		retainedByKey[rt.Key] = rt
	}
	if operation == "verify" {
		if _, err := promotionState(reg, p.BaseDigest, candidate.Digest); err != nil {
			return err
		}
		moving := movingTagSet(p, ordered)
		if err := verifyRetained(p.Retained, moving); err != nil {
			return err
		}
	}
	for _, r := range ordered {
		key := r.Key()
		if rp, built := reports[key]; built {
			if operation == "verify" {
				if err := verify(st, rp); err != nil {
					return err
				}
			} else {
				imgReg, err := imageRegistry(publishing.Registry, r.ID, rp.Digest, "pull")
				if err != nil {
					return err
				}
				if err := verifyTags(imgReg, r.AllTags(), rp.Digest); err != nil {
					return err
				}
			}
			continue
		}
		if _, retag := p.Retag[key]; retag && operation == "verify-release" {
			rt := retainedByKey[key]
			imgReg, err := imageRegistry(publishing.Registry, r.ID, rt.Manifest, "pull")
			if err != nil {
				return err
			}
			if err := verifyTags(imgReg, r.AllTags(), rt.Manifest); err != nil {
				return err
			}
		}
	}
	return nil
}

func movingTagSet(p publishing.Plan, ordered []publishing.Recipe) map[string]map[string]bool {
	moving := map[string]map[string]bool{}
	for _, r := range ordered {
		key := r.Key()
		_, selected := p.Selected[key]
		_, retag := p.Retag[key]
		if !selected && !retag {
			continue
		}
		if moving[r.ID] == nil {
			moving[r.ID] = map[string]bool{}
		}
		for _, t := range r.AllTags() {
			moving[r.ID][t] = true
		}
	}
	return moving
}

func verifyCatalog(cat catalog.Catalog, p publishing.Plan, ordered []publishing.Recipe, reports map[string]publishing.Report) error {
	if cat.Registry != publishing.Registry {
		return fmt.Errorf("catalog registry %q does not match %q", cat.Registry, publishing.Registry)
	}
	type wantTarget struct {
		version  string
		manifest string
		tags     []string
	}
	expected := make(map[string]wantTarget, len(ordered))
	retainedByKey := make(map[string]publishing.RetainedTarget, len(p.Retained))
	for _, rt := range p.Retained {
		retainedByKey[rt.Key] = rt
	}
	for _, r := range ordered {
		key := r.Key()
		if rp, ok := reports[key]; ok {
			expected[key] = wantTarget{version: rp.Version, manifest: rp.Digest, tags: r.AllTags()}
		} else if rt, ok := retainedByKey[key]; ok {
			expected[key] = wantTarget{version: rt.Version, manifest: rt.Manifest, tags: r.AllTags()}
		} else {
			return fmt.Errorf("missing expected catalog target %s", key)
		}
	}

	for _, entry := range cat.Apps {
		if len(entry.Versions) > 0 {
			for _, v := range entry.Versions {
				key := entry.ID
				if v.Stream != "" {
					key = entry.ID + ":" + v.Stream
				}
				want, ok := expected[key]
				if !ok || v.Manifest != want.manifest || v.Version != want.version || !slices.Equal(v.Tags, want.tags) {
					return fmt.Errorf("catalog entry %s does not match the publication", key)
				}
				delete(expected, key)
			}
			continue
		}
		want, ok := expected[entry.ID]
		if !ok || entry.Manifest != want.manifest || entry.Version != want.version {
			return fmt.Errorf("catalog entry %s does not match the publication", entry.ID)
		}
		delete(expected, entry.ID)
	}
	if len(expected) != 0 {
		return fmt.Errorf("catalog does not cover the complete publish allowlist")
	}
	return nil
}

func imageRegistry(namespace, id, digest, actions string) (*registry.Registry, error) {
	ref, err := registry.ParseReference(namespace + "/" + id + "@" + digest)
	if err != nil {
		return nil, err
	}
	return registry.New(ref, actions, false)
}

func verifyTags(reg *registry.Registry, tags []string, digest string) error {
	for _, tag := range tags {
		manifest, err := reg.FetchManifestRef(tag)
		if err != nil {
			return err
		}
		if manifest.Digest != digest {
			return fmt.Errorf("%s:%s does not match %s", reg.Ref.Repository, tag, digest)
		}
	}
	return nil
}

func verifyRetained(entries []publishing.RetainedTarget, skipMoving map[string]map[string]bool) error {
	for batch := range slices.Chunk(entries, 8) {
		var wg sync.WaitGroup
		checks := make([]error, len(batch))
		for i, entry := range batch {
			wg.Go(func() {
				var tagsToCheck []string
				for _, tag := range entry.Tags {
					if skipMoving != nil && skipMoving[entry.ID][tag] {
						continue
					}
					tagsToCheck = append(tagsToCheck, tag)
				}
				if len(tagsToCheck) == 0 {
					return
				}
				reg, err := imageRegistry(publishing.Registry, entry.ID, entry.Manifest, "pull")
				if err == nil {
					err = verifyTags(reg, tagsToCheck, entry.Manifest)
				}
				checks[i] = err
			})
		}
		wg.Wait()
		if err := errors.Join(checks...); err != nil {
			return fmt.Errorf("checking carried-forward tags: %w\nRetry any interrupted publication or dispatch scope=full to repair the release", err)
		}
	}
	return nil
}

func promotionState(reg *registry.Registry, base, candidate string) (alreadyLive bool, err error) {
	live, err := reg.FetchManifestIfThere("latest")
	if err != nil {
		return false, err
	}
	var current string
	if live != nil {
		current = live.Digest
	}
	if current == candidate {
		return true, nil
	}
	if current != base {
		return false, fmt.Errorf("catalog:latest changed after planning; dispatch scope=auto from the current dev head")
	}
	return false, nil
}

func promote(reg *registry.Registry, namespace string, p publishing.Plan, ordered []publishing.Recipe, reports map[string]publishing.Report, candidate registry.Manifest) error {
	alreadyLive, err := promotionState(reg, p.BaseDigest, candidate.Digest)
	if err != nil {
		return err
	}
	if alreadyLive {
		fmt.Println("The candidate catalog is already live; verifying the release tags next.")
		return nil
	}
	retainedByKey := make(map[string]publishing.RetainedTarget, len(p.Retained))
	for _, rt := range p.Retained {
		retainedByKey[rt.Key] = rt
	}
	for _, r := range ordered {
		key := r.Key()
		var digest string
		var label string
		if rp, built := reports[key]; built {
			digest = rp.Digest
			label = rp.Ref()
		} else if _, retag := p.Retag[key]; retag {
			rt, ok := retainedByKey[key]
			if !ok {
				return fmt.Errorf("missing retained target %s for retag promotion", key)
			}
			digest = rt.Manifest
			label = namespace + "/" + r.ID + "@" + digest
		} else {
			continue
		}
		image, err := imageRegistry(namespace, r.ID, digest, "pull,push")
		if err != nil {
			return err
		}
		manifest, err := image.FetchManifest()
		if err != nil {
			return err
		}
		if manifest.Digest != digest {
			return fmt.Errorf("registry returned the wrong manifest for %s", label)
		}
		tags := r.AllTags()
		for _, tag := range tags {
			if err := image.PushManifest(tag, manifest.Bytes); err != nil {
				return fmt.Errorf("promotion stopped at %s:%s; retry this run to complete it: %w", r.ID, tag, err)
			}
			fmt.Printf("promoted %s:%s %s\n", r.ID, tag, digest)
		}
		if err := verifyTags(image, tags, digest); err != nil {
			return fmt.Errorf("promotion could not confirm %s; retry this run: %w", key, err)
		}
	}
	return reg.PushManifest("latest", candidate.Bytes)
}
