// Package publishing describes the allowlisted recipe graph and staged results.
package publishing

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/recipe"
	"github.com/quasidock/quasidock/internal/registry"
)

const Registry = "ghcr.io/quasidock/quasidock"

var pinPattern = regexp.MustCompile(`"([A-Za-z0-9_.-]+):([^"@ ]+)@(sha256:[0-9a-f]{64})"`)
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type Pin struct {
	ID          string `json:"id"`
	Version     string `json:"version"`
	Digest      string `json:"digest"`
	TargetKey   string `json:"target_key,omitempty"`
	PreserveTag bool   `json:"preserve_tag,omitempty"`
}

type Recipe struct {
	File      string   `json:"-"`
	ID        string   `json:"id"`
	Stream    string   `json:"-"`
	Version   string   `json:"version"`
	AliasTags []string `json:"-"`
	Default   bool     `json:"-"`
	Pins      []Pin    `json:"-"`
	Bytes     []byte   `json:"-"`
}

type Report struct {
	Key        string   `json:"key,omitempty"`
	Slug       string   `json:"slug,omitempty"`
	Recipe     string   `json:"recipe"`
	ID         string   `json:"id"`
	Stream     string   `json:"stream,omitempty"`
	Version    string   `json:"version"`
	Tags       []string `json:"tags,omitempty"`
	Digest     string   `json:"digest"`
	Commit     string   `json:"commit"`
	Tag        string   `json:"tag"`
	StageTag   string   `json:"stage_tag,omitempty"`
	Registry   string   `json:"registry"`
	Pins       []Pin    `json:"pins"`
	Sources    []string `json:"sources"`
	RecipeJSON []byte   `json:"recipe_bytes"`
}

func (r Report) Ref() string { return r.Registry + "/" + r.ID + "@" + r.Digest }

func (r Report) EffectiveKey() string {
	if r.Key != "" {
		return r.Key
	}
	if r.Stream != "" {
		return r.ID + ":" + r.Stream
	}
	return r.ID
}

func (r Report) EffectiveStageTag() string {
	if r.StageTag != "" {
		return r.StageTag
	}
	return r.Tag
}

func (r Recipe) Key() string {
	if r.Stream == "" {
		return r.ID
	}
	return r.ID + ":" + r.Stream
}

func (r Recipe) Slug() string {
	if r.Stream == "" {
		return r.ID
	}
	return r.ID + "--" + r.Stream
}

func (r Recipe) CanonicalRef() string {
	return r.ID + ":" + r.Version
}

func (r Recipe) StageTag(runTag string) string {
	if r.Stream == "" {
		return runTag
	}
	return runTag + "-" + r.Stream
}

func (r Recipe) Job() string {
	base := "image_" + sanitizeJobSegment(r.ID)
	if r.Stream == "" {
		return base
	}
	return base + "__" + sanitizeJobSegment(r.Stream)
}

func (r Recipe) AllTags() []string {
	if r.Stream == "" && r.AliasTags == nil {
		return []string{r.Version, "latest"}
	}
	tags := make([]string, 0, 1+len(r.AliasTags))
	tags = append(tags, r.Version)
	tags = append(tags, r.AliasTags...)
	return tags
}

func (r Recipe) EffectiveDefault() bool {
	if r.Stream == "" {
		return true
	}
	return r.Default
}

func (r Recipe) HasAliasTag(tag string) bool {
	if r.Stream == "" && r.AliasTags == nil {
		return tag == "latest"
	}
	return slices.Contains(r.AliasTags, tag)
}

func sanitizeJobSegment(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "-", "_"), ".", "_")
}

func Parse(file string, data []byte) (Recipe, error) {
	file = strings.ReplaceAll(file, `\`, "/")
	r := Recipe{File: file, Bytes: data}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	if r.ID == "" || r.Version == "" {
		return r, fmt.Errorf("%s: missing id or version", file)
	}
	if !oci.IsValidID(r.ID) {
		return r, fmt.Errorf("%s: invalid recipe id %q", file, r.ID)
	}
	type pinKey struct{ id, version string }
	seen := map[pinKey]Pin{}
	for _, match := range pinPattern.FindAllSubmatch(data, -1) {
		p := Pin{ID: string(match[1]), Version: string(match[2]), Digest: string(match[3])}
		k := pinKey{p.ID, p.Version}
		if prior, ok := seen[k]; ok && prior.Digest != p.Digest {
			return r, fmt.Errorf("%s pins conflicting digests of %s:%s", file, p.ID, p.Version)
		}
		seen[k] = p
	}
	for _, p := range seen {
		r.Pins = append(r.Pins, p)
	}
	sort.Slice(r.Pins, func(i, j int) bool {
		if r.Pins[i].ID != r.Pins[j].ID {
			return r.Pins[i].ID < r.Pins[j].ID
		}
		return r.Pins[i].Version < r.Pins[j].Version
	})
	return r, nil
}

func cleanAllowlistRecipePath(file string) (string, error) {
	if file == "" || strings.ContainsAny(file, "\\:") || strings.HasPrefix(file, "/") {
		return "", fmt.Errorf("recipe is outside publish allowlist directory: %s", file)
	}
	clean := path.Clean(file)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || !oci.IsSafeRelPath(clean) || !strings.HasSuffix(clean, ".json") {
		return "", fmt.Errorf("recipe is outside publish allowlist directory: %s", file)
	}
	if strings.HasPrefix(clean, "_") || strings.HasPrefix(clean, "no-publish/") {
		return "", fmt.Errorf("recipe is outside publish allowlist directory: %s", file)
	}
	base := strings.ToLower(path.Base(clean))
	if base == recipe.TagManifestName || base == recipe.MatrixFileName {
		return "", fmt.Errorf("metadata file cannot be in publish allowlist: %s", file)
	}
	return clean, nil
}

func Load(root string) ([]Recipe, error) {
	list, err := os.ReadFile(filepath.Join(root, "scripts", "published-recipes.txt"))
	if err != nil {
		return nil, err
	}
	var recipes []Recipe
	seenFiles := map[string]bool{}
	byID := map[string][]int{}
	for _, line := range strings.Split(string(list), "\n") {
		raw := strings.TrimSpace(line)
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		file, err := cleanAllowlistRecipePath(raw)
		if err != nil {
			return nil, err
		}
		if seenFiles[strings.ToLower(file)] {
			return nil, fmt.Errorf("duplicate allowlist recipe: %s", file)
		}
		seenFiles[strings.ToLower(file)] = true
		data, err := os.ReadFile(filepath.Join(root, "recipes", filepath.FromSlash(file)))
		if err != nil {
			return nil, err
		}
		r, err := Parse(file, data)
		if err != nil {
			return nil, err
		}
		if !recipe.IsValidPublishedVersion(r.Version) {
			return nil, fmt.Errorf("%s: version %q is not a valid publishable OCI tag", file, r.Version)
		}
		byID[r.ID] = append(byID[r.ID], len(recipes))
		recipes = append(recipes, r)
	}

	// Bind repository tags.json metadata where present, or synthesize single-stream defaults.
	for id, idxs := range byID {
		tagsRel := path.Join("recipes", id, recipe.TagManifestName)
		tagsPath := filepath.Join(root, filepath.FromSlash(tagsRel))
		tagsData, err := os.ReadFile(tagsPath)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, err
			}
			if len(idxs) > 1 {
				return nil, fmt.Errorf("multiple published recipes share id %q; add %s", id, tagsRel)
			}
			recipes[idxs[0]].Default = true
			continue
		}

		manifest, err := recipe.ParseTagManifest(tagsRel, id, tagsData)
		if err != nil {
			return nil, err
		}
		streamIdxByFile := map[string]int{}
		for si, s := range manifest.Streams {
			streamIdxByFile[strings.ToLower(path.Join(id, s.Recipe))] = si
		}
		versionsByStream := map[string]string{}
		boundStreams := map[int]int{}
		for _, ri := range idxs {
			r := &recipes[ri]
			si, ok := streamIdxByFile[strings.ToLower(r.File)]
			if !ok {
				return nil, fmt.Errorf("%s: recipe with id %q must be declared in %s", r.File, id, tagsRel)
			}
			s := manifest.Streams[si]
			if !s.ShouldPublish() {
				return nil, fmt.Errorf("%s: stream %q is marked publish=false in %s", r.File, s.Name, tagsRel)
			}
			r.Stream = s.Name
			versionsByStream[s.Name] = r.Version
			boundStreams[si] = ri
		}
		for si, s := range manifest.Streams {
			if s.ShouldPublish() {
				if _, ok := boundStreams[si]; !ok {
					return nil, fmt.Errorf("%s: stream %q (%s) is missing from scripts/published-recipes.txt", tagsRel, s.Name, path.Join(id, s.Recipe))
				}
			} else {
				// Load unpublished stream's version so tag collision checks still cover it.
				data, err := os.ReadFile(filepath.Join(root, "recipes", id, filepath.FromSlash(s.Recipe)))
				if err != nil {
					return nil, fmt.Errorf("%s: stream %q: %w", tagsRel, s.Name, err)
				}
				unpub, err := Parse(path.Join(id, s.Recipe), data)
				if err != nil {
					return nil, err
				}
				versionsByStream[s.Name] = unpub.Version
			}
		}
		expanded, err := recipe.ValidateRepoTags(tagsRel, manifest, versionsByStream)
		if err != nil {
			return nil, err
		}
		defaultIdx := manifest.DefaultStreamIndex()
		for si, ri := range boundStreams {
			s := manifest.Streams[si]
			aliases := expanded[s.Name]
			if aliases == nil {
				aliases = []string{}
			}
			recipes[ri].AliasTags = aliases
			recipes[ri].Default = si == defaultIdx
		}
	}

	keys, slugs, jobs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, r := range recipes {
		key, slug, job := r.Key(), r.Slug(), r.Job()
		if keys[strings.ToLower(key)] || slugs[strings.ToLower(slug)] || jobs[strings.ToLower(job)] {
			return nil, fmt.Errorf("duplicate recipe target, slug, or workflow job: %s", key)
		}
		if sampleStage := r.StageTag("ci-999999999999"); !registry.IsValidTag(sampleStage) {
			return nil, fmt.Errorf("%s: staging tag %q exceeds OCI tag constraints", r.File, sampleStage)
		}
		keys[strings.ToLower(key)] = true
		slugs[strings.ToLower(slug)] = true
		jobs[strings.ToLower(job)] = true
	}

	if err := ResolvePins(recipes); err != nil {
		return nil, err
	}
	if _, err := Order(recipes); err != nil {
		return nil, err
	}
	return recipes, nil
}

// ResolvePins resolves every pin in recipes to its producer target key and
// determines whether pin rewriting preserves alias tags or updates versions.
func ResolvePins(recipes []Recipe) error {
	byID := map[string][]int{}
	for i, r := range recipes {
		byID[r.ID] = append(byID[r.ID], i)
	}
	for i := range recipes {
		r := &recipes[i]
		seenTarget := map[string]Pin{}
		for j := range r.Pins {
			p := &r.Pins[j]
			candidates := byID[p.ID]
			if len(candidates) == 0 {
				return fmt.Errorf("%s depends on %s outside the publish allowlist", r.File, p.ID)
			}
			if len(candidates) == 1 {
				target := recipes[candidates[0]]
				p.TargetKey = target.Key()
				p.PreserveTag = target.HasAliasTag(p.Version)
			} else {
				matched := -1
				var streamHints []string
				for _, ci := range candidates {
					cand := recipes[ci]
					streamHints = append(streamHints, cand.Key())
					if slices.Contains(cand.AllTags(), p.Version) {
						matched = ci
						break
					}
				}
				if matched == -1 {
					sort.Strings(streamHints)
					return fmt.Errorf("%s pins %s:%s@%s, which matches no current stream of %s (available: %s)", r.File, p.ID, p.Version, p.Digest, p.ID, strings.Join(streamHints, ", "))
				}
				target := recipes[matched]
				if !target.HasAliasTag(p.Version) && p.Version != target.Stream {
					return fmt.Errorf("%s pins multi-stream dependency %s by canonical version %q; pin by a stable stream tag such as %s:%s@%s", r.File, p.ID, p.Version, p.ID, target.Stream, p.Digest)
				}
				p.TargetKey = target.Key()
				p.PreserveTag = true
			}
			if p.TargetKey == r.Key() {
				return fmt.Errorf("%s pins itself; publication requires an explicit seed", r.File)
			}
			if prior, ok := seenTarget[p.TargetKey]; ok && (prior.Version != p.Version || prior.Digest != p.Digest) {
				return fmt.Errorf("%s pins conflicting versions of %s", r.File, p.TargetKey)
			}
			seenTarget[p.TargetKey] = *p
		}
	}
	return nil
}

func pinTargetKey(p Pin) string {
	if p.TargetKey != "" {
		return p.TargetKey
	}
	return p.ID
}

func Order(recipes []Recipe) ([]Recipe, error) {
	resolved := slices.Clone(recipes)
	for i := range resolved {
		resolved[i].Pins = slices.Clone(resolved[i].Pins)
	}
	if needsPinResolution(resolved) {
		if err := ResolvePins(resolved); err != nil {
			// Fall back to direct key matching if recipes slice is partial (e.g. unit tests with external pins).
			for i := range resolved {
				for j := range resolved[i].Pins {
					if resolved[i].Pins[j].TargetKey == "" {
						resolved[i].Pins[j].TargetKey = resolved[i].Pins[j].ID
					}
				}
			}
		}
	}
	var ordered []Recipe
	done := map[string]bool{}
	present := map[string]bool{}
	for _, r := range resolved {
		present[r.Key()] = true
	}
	for len(ordered) < len(resolved) {
		progress := false
		for _, r := range resolved {
			if done[r.Key()] {
				continue
			}
			ready := true
			for _, p := range r.Pins {
				tk := pinTargetKey(p)
				if present[tk] && !done[tk] {
					ready = false
				}
			}
			if ready {
				done[r.Key()] = true
				ordered = append(ordered, r)
				progress = true
			}
		}
		if !progress {
			return nil, fmt.Errorf("cycle in published recipe dependencies")
		}
	}
	return ordered, nil
}

func needsPinResolution(recipes []Recipe) bool {
	for _, r := range recipes {
		for _, p := range r.Pins {
			if p.TargetKey == "" {
				return true
			}
		}
	}
	return false
}

// Prepare updates only dependency references; source URLs and hashes stay exact.
func (p Plan) Prepare(r Recipe, recipes []Recipe, reports map[string]Report) ([]byte, error) {
	data, _, err := p.PrepareWithReplacements(r, recipes, reports)
	return data, err
}

// PrepareWithReplacements behaves like Prepare and also returns the exact quoted
// pin string replacements applied, allowing matrix.json synchronization in collect.
func (p Plan) PrepareWithReplacements(r Recipe, recipes []Recipe, reports map[string]Report) ([]byte, map[string]string, error) {
	if _, selected := p.Selected[r.Key()]; !selected {
		return nil, nil, fmt.Errorf("%s is not selected for this run", r.File)
	}
	data := string(r.Bytes)
	replacements := map[string]string{}
	for _, pin := range r.Pins {
		depKey := pinTargetKey(pin)
		if _, selected := p.Selected[depKey]; !selected {
			continue
		}
		dep, ok := reports[depKey]
		if !ok {
			return nil, nil, fmt.Errorf("%s: missing result for dependency %s", r.File, depKey)
		}
		index := slices.IndexFunc(recipes, func(candidate Recipe) bool { return candidate.Key() == depKey })
		if index == -1 {
			return nil, nil, fmt.Errorf("%s: unknown dependency %s", r.File, depKey)
		}
		if err := p.checkReport(recipes[index], dep); err != nil {
			return nil, nil, err
		}
		newTag := dep.Version
		if pin.PreserveTag {
			newTag = pin.Version
		}
		oldRef := fmt.Sprintf("\"%s:%s@%s\"", pin.ID, pin.Version, pin.Digest)
		updatedRef := fmt.Sprintf("\"%s:%s@%s\"", pin.ID, newTag, dep.Digest)
		if oldRef != updatedRef {
			replacements[oldRef] = updatedRef
			data = strings.ReplaceAll(data, oldRef, updatedRef)
		}
	}
	return []byte(data), replacements, nil
}

func ReadReports(dir string) (map[string]Report, error) {
	reports := map[string]Report{}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return reports, err
	}
	defer func() { _ = root.Close() }()
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".report.json") {
			return nil
		}
		data, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		var r Report
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		key := r.EffectiveKey()
		if _, exists := reports[key]; exists {
			return fmt.Errorf("duplicate result for %s", key)
		}
		reports[key] = r
		return nil
	})
	return reports, err
}

func (p Plan) ValidateReports(recipes []Recipe, reports map[string]Report) error {
	if len(p.Selected) != len(reports) {
		return fmt.Errorf("expected %d recipe reports, got %d", len(p.Selected), len(reports))
	}
	for _, r := range recipes {
		if _, selected := p.Selected[r.Key()]; !selected {
			continue
		}
		report, ok := reports[r.Key()]
		if !ok {
			return fmt.Errorf("missing report for %s in this publishing run", r.File)
		}
		if err := p.checkReport(r, report); err != nil {
			return err
		}
		prepared, err := p.Prepare(r, recipes, reports)
		if err != nil {
			return err
		}
		if string(prepared) != string(report.RecipeJSON) {
			return fmt.Errorf("%s report does not match prepared recipe", r.File)
		}
		preparedRecipe, err := Parse(r.File, prepared)
		if err != nil {
			return err
		}
		if !pinsEqualRaw(report.Pins, preparedRecipe.Pins) {
			return fmt.Errorf("%s report pins do not match prepared recipe", r.File)
		}
	}
	return nil
}

func pinsEqualRaw(a, b []Pin) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Version != b[i].Version || a[i].Digest != b[i].Digest {
			return false
		}
	}
	return true
}

func (p Plan) checkReport(r Recipe, report Report) error {
	wantStageTag := r.StageTag(p.Tag)
	if report.EffectiveKey() != r.Key() ||
		report.ID != r.ID ||
		report.Stream != r.Stream ||
		report.Recipe != r.File ||
		report.Version != r.Version ||
		report.Commit != p.Commit ||
		report.Tag != p.Tag ||
		report.EffectiveStageTag() != wantStageTag ||
		report.Registry != Registry ||
		!digestPattern.MatchString(report.Digest) {
		return fmt.Errorf("invalid or missing report for %s in this publishing run", r.File)
	}
	return nil
}
