package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/publishing"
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
		metadata := annotations[publishing.BaselineAnnotation]
		if err := json.Unmarshal([]byte(metadata), &baseline); err != nil || cat.Registry != publishing.Registry {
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
		return verifyRetained(p.Retained)
	}
	for _, pin := range p.ExternalPins(recipes) {
		if _, err := verifySignedImage(st, pin.ID, pin.Version, pin.Digest); err != nil {
			return fmt.Errorf("cannot verify committed dependency %s:%s@%s: %w", pin.ID, pin.Version, pin.Digest, err)
		}
	}
	return nil
}

func writePlanStatus(out string, p *publishing.Plan, note string) error {
	ids := []string{}
	var changed bool
	var summary strings.Builder
	summary.WriteString("## Image publication plan\n\n")
	if p != nil {
		for id := range p.Selected {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		changed = p.Changed()
		fmt.Fprintf(&summary, "Build **%d**, carry forward **%d**, remove from catalog **%d**.\n\n", len(ids), len(p.Retained), len(p.Removed))
		for _, id := range ids {
			fmt.Fprintf(&summary, "- `%s` — %s\n", id, p.Selected[id])
		}
		for _, id := range p.Removed {
			fmt.Fprintf(&summary, "- Remove `%s` from the catalog\n", id)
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
	selected, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	outputs := fmt.Sprintf("selected=%s\nbuild=%t\nchanged=%t\n", selected, len(ids) > 0, changed)
	return os.WriteFile(filepath.Join(out, "outputs.txt"), []byte(outputs), 0644)
}

func collect(p publishing.Plan, ordered []publishing.Recipe, reports map[string]publishing.Report, out string) error {
	if err := os.MkdirAll(filepath.Join(out, "recipes"), 0755); err != nil {
		return err
	}
	var patch, summary strings.Builder
	fmt.Fprintf(&summary, "# Publication %s\n\nSource commit `%s`.\n\n", p.Tag, p.Commit)
	for _, r := range ordered {
		rp, built := reports[r.ID]
		if !built {
			continue
		}
		if err := os.WriteFile(filepath.Join(out, "recipes", r.File), rp.RecipeJSON, 0644); err != nil {
			return err
		}
		fmt.Fprintf(&summary, "- Built `%s:%s` at `%s` (%s)\n", r.ID, r.Version, rp.Digest, p.Selected[r.ID])
		if string(r.Bytes) != string(rp.RecipeJSON) {
			patch.WriteString(fullPatch("recipes/"+r.File, r.Bytes, rp.RecipeJSON))
		}
	}
	for _, entry := range p.Retained {
		fmt.Fprintf(&summary, "- Carried forward `%s:%s` at `%s`\n", entry.ID, entry.Version, entry.Manifest)
	}
	for _, id := range p.Removed {
		fmt.Fprintf(&summary, "- Removed `%s` from the candidate catalog\n", id)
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
	entries := slices.Clone(p.Retained)
	baseline := publishing.Baseline{Commit: p.Commit, Prepared: make(map[string]string, len(ordered))}
	for id, digest := range p.Prepared {
		baseline.Prepared[id] = digest
	}
	for _, r := range ordered {
		rp, built := reports[r.ID]
		if !built {
			continue
		}
		info, err := remote.FetchInfo(st, publishing.Registry, rp.Ref(), false)
		if err != nil {
			return "", err
		}
		if info.Config.ID != r.ID || info.Config.Version != r.Version || info.ManifestDigest != rp.Digest {
			return "", fmt.Errorf("staged image %s does not match its build report", r.ID)
		}
		entries = append(entries, catalog.EntryOf(info))
		baseline.Prepared[r.ID] = publishing.RecipeDigest(rp.RecipeJSON)
	}
	metadata, err := json.Marshal(baseline)
	if err != nil {
		return "", err
	}
	return catalog.PushEntries(st, publishing.Registry, entries, p.Tag, map[string]string{publishing.BaselineAnnotation: string(metadata)}, false)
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
	if err := verifyCatalog(cat, p, reports, len(ordered)); err != nil {
		return err
	}
	if operation == "verify" {
		if _, err := promotionState(reg, p.BaseDigest, candidate.Digest); err != nil {
			return err
		}
		if err := verifyRetained(p.Retained); err != nil {
			return err
		}
	}
	for _, r := range ordered {
		rp, built := reports[r.ID]
		if !built {
			continue
		}
		if operation == "verify" {
			if err := verify(st, rp); err != nil {
				return err
			}
		} else {
			reg, err := imageRegistry(publishing.Registry, r.ID, rp.Digest, "pull")
			if err != nil {
				return err
			}
			if err := verifyTags(reg, r.Version, rp.Digest); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyCatalog(cat catalog.Catalog, p publishing.Plan, reports map[string]publishing.Report, count int) error {
	if cat.Registry != publishing.Registry || len(cat.Apps) != count {
		return fmt.Errorf("catalog does not cover the complete publish allowlist")
	}
	expected := make(map[string]catalog.Entry, count)
	for _, rp := range reports {
		expected[rp.ID] = catalog.Entry{ID: rp.ID, Version: rp.Version, Manifest: rp.Digest}
	}
	for _, entry := range p.Retained {
		expected[entry.ID] = entry
	}
	for _, entry := range cat.Apps {
		want, ok := expected[entry.ID]
		if !ok || entry.Manifest != want.Manifest || entry.Version != want.Version {
			return fmt.Errorf("catalog entry %s does not match the publication", entry.ID)
		}
		delete(expected, entry.ID)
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

func verifyTags(reg *registry.Registry, version, digest string) error {
	for _, tag := range []string{version, "latest"} {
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

func verifyRetained(entries []catalog.Entry) error {
	for batch := range slices.Chunk(entries, 8) {
		var wg sync.WaitGroup
		checks := make([]error, len(batch))
		for i, entry := range batch {
			wg.Go(func() {
				reg, err := imageRegistry(publishing.Registry, entry.ID, entry.Manifest, "pull")
				if err == nil {
					err = verifyTags(reg, entry.Version, entry.Manifest)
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
	for _, r := range ordered {
		rp, built := reports[r.ID]
		if !built {
			continue
		}
		image, err := imageRegistry(namespace, r.ID, rp.Digest, "pull,push")
		if err != nil {
			return err
		}
		manifest, err := image.FetchManifest()
		if err != nil {
			return err
		}
		if manifest.Digest != rp.Digest {
			return fmt.Errorf("registry returned the wrong manifest for %s", rp.Ref())
		}
		for _, tag := range []string{r.Version, "latest"} {
			if err := image.PushManifest(tag, manifest.Bytes); err != nil {
				return fmt.Errorf("promotion stopped at %s:%s; retry this run to complete it: %w", r.ID, tag, err)
			}
			fmt.Printf("promoted %s:%s %s\n", r.ID, tag, rp.Digest)
		}
		if err := verifyTags(image, r.Version, rp.Digest); err != nil {
			return fmt.Errorf("promotion could not confirm %s; retry this run: %w", r.ID, err)
		}
	}
	return reg.PushManifest("latest", candidate.Bytes)
}
