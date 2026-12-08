package publishing

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/recipe"
)

const (
	BaselineAnnotation   = "io.quasidock.publish.baseline.v1"
	BaselineAnnotationV2 = "io.quasidock.publish.baseline.v2"
)

// Baseline is stored on the public catalog manifest alongside the app entries
// that were promoted with it. Prepared hashes let Git catch up with those apps,
// and Tags detect tag-only retagging without rebuilding images.
type Baseline struct {
	Commit   string              `json:"commit"`
	Prepared map[string]string   `json:"prepared"`
	Tags     map[string][]string `json:"tags,omitempty"`
}

// RetainedTarget carries forward a previously published stream by digest.
type RetainedTarget struct {
	Key      string               `json:"key"`
	ID       string               `json:"id"`
	Stream   string               `json:"stream,omitempty"`
	Version  string               `json:"version"`
	Tags     []string             `json:"tags"`
	Default  bool                 `json:"default,omitempty"`
	Manifest string               `json:"manifest"`
	Entry    catalog.VersionEntry `json:"entry"`
	Homepage *string              `json:"homepage,omitempty"`
	License  *string              `json:"license,omitempty"`
}

type Plan struct {
	Commit     string            `json:"commit"`
	Tag        string            `json:"tag"`
	BaseDigest string            `json:"base_digest"`
	Selected   map[string]string `json:"selected"`
	Retag      map[string]string `json:"retag,omitempty"`
	Retained   []RetainedTarget  `json:"retained"`
	Prepared   map[string]string `json:"prepared"`
	Removed    []string          `json:"removed"`
	Full       bool              `json:"full"`
}

func RecipeDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

// ParseBaselineAnnotation reads v2 or legacy v1 publishing baseline metadata
// from catalog manifest annotations.
func ParseBaselineAnnotation(annotations map[string]string) (Baseline, bool) {
	for _, key := range []string{BaselineAnnotationV2, BaselineAnnotation} {
		raw, ok := annotations[key]
		if !ok || raw == "" {
			continue
		}
		var b Baseline
		if err := json.Unmarshal([]byte(raw), &b); err == nil && b.Commit != "" {
			if b.Prepared == nil {
				b.Prepared = map[string]string{}
			}
			return b, true
		}
	}
	return Baseline{}, false
}

func Select(recipes []Recipe, commit, tag, baseDigest string, baseline Baseline, entries []catalog.Entry, changed []string, full bool) (Plan, error) {
	p := Plan{
		Commit:     commit,
		Tag:        tag,
		BaseDigest: baseDigest,
		Full:       full,
		Selected:   map[string]string{},
		Retag:      map[string]string{},
		Prepared:   map[string]string{},
	}
	ordered, err := Order(recipes)
	if err != nil {
		return p, err
	}

	previous := map[string]RetainedTarget{}
	for _, entry := range entries {
		if len(entry.Versions) > 0 {
			for _, v := range entry.Versions {
				k := entry.ID
				if v.Stream != "" {
					k = entry.ID + ":" + v.Stream
				}
				if _, dup := previous[k]; dup {
					return p, fmt.Errorf("duplicate catalog entry for %s", k)
				}
				tags := v.Tags
				if len(tags) == 0 {
					tags = baseline.Tags[k]
				}
				if len(tags) == 0 {
					tags = []string{v.Version, "latest"}
				}
				previous[k] = RetainedTarget{
					Key:      k,
					ID:       entry.ID,
					Stream:   v.Stream,
					Version:  v.Version,
					Tags:     append([]string(nil), tags...),
					Default:  v.Default,
					Manifest: v.Manifest,
					Entry:    v,
					Homepage: entry.Homepage,
					License:  entry.License,
				}
			}
			continue
		}
		if _, dup := previous[entry.ID]; dup {
			return p, fmt.Errorf("duplicate catalog entry for %s", entry.ID)
		}
		tags := entry.Tags
		if len(tags) == 0 {
			tags = baseline.Tags[entry.ID]
		}
		if len(tags) == 0 {
			tags = []string{entry.Version, "latest"}
		}
		ve := catalog.VersionEntry{
			Version:     entry.Version,
			Tags:        append([]string(nil), tags...),
			Manifest:    entry.Manifest,
			Download:    entry.Download,
			Default:     true,
			Name:        entry.Name,
			Summary:     entry.Summary,
			Entrypoint:  entry.Entrypoint,
			Cmd:         entry.Cmd,
			Permissions: entry.Permissions,
			Registry:    entry.Registry,
			From:        entry.From,
		}
		previous[entry.ID] = RetainedTarget{
			Key:      entry.ID,
			ID:       entry.ID,
			Version:  entry.Version,
			Tags:     append([]string(nil), tags...),
			Default:  true,
			Manifest: entry.Manifest,
			Entry:    ve,
			Homepage: entry.Homepage,
			License:  entry.License,
		}
	}

	remaining := make(map[string]bool, len(ordered))
	for _, r := range ordered {
		key := r.Key()
		remaining[key] = true
		prev, published := previous[key]
		var reason string
		switch {
		case full:
			reason = "full publish"
		case !published:
			reason = "new recipe"
		case prev.Version != r.Version:
			reason = "recipe version changed"
		default:
			reason, err = r.changedInput(changed, baseline.Prepared[key])
			if err != nil {
				return p, err
			}
		}
		if reason == "" {
			for _, pin := range r.Pins {
				depKey := pinTargetKey(pin)
				if _, selected := p.Selected[depKey]; selected {
					reason = "depends on " + depKey
					break
				}
			}
		}
		if reason != "" {
			p.Selected[key] = reason
			continue
		}
		wantTags := r.AllTags()
		wantDefault := r.EffectiveDefault()
		if !slices.Equal(prev.Tags, wantTags) || prev.Default != wantDefault {
			p.Retag[key] = "tags changed"
		}
		carried := prev
		carried.Key = key
		carried.Stream = r.Stream
		carried.Tags = wantTags
		carried.Default = wantDefault
		carried.Entry.Stream = r.Stream
		carried.Entry.Tags = wantTags
		carried.Entry.Default = wantDefault
		p.Retained = append(p.Retained, carried)
		p.Prepared[key] = baseline.Prepared[key]
	}
	for key := range previous {
		if !remaining[key] {
			p.Removed = append(p.Removed, key)
		}
	}
	slices.Sort(p.Removed)
	return p, p.Check(ordered, commit, tag)
}

func (r Recipe) changedInput(changed []string, prepared string) (string, error) {
	file := path.Join("recipes", r.File)
	if slices.Contains(changed, file) && RecipeDigest(r.Bytes) != prepared {
		return file + " changed", nil
	}
	var spec recipe.Recipe
	if err := json.Unmarshal(r.Bytes, &spec); err != nil {
		return "", fmt.Errorf("read local sources in %s: %w", file, err)
	}
	stages := slices.Clone(spec.Stages)
	usesMSYS2 := spec.Rootfs == oci.RootfsMSYS2
	for _, unit := range spec.Builds {
		stages = append(stages, unit.Stages...)
		usesMSYS2 = usesMSYS2 || unit.Rootfs == oci.RootfsMSYS2
	}
	if usesMSYS2 || slices.ContainsFunc(stages, func(stage recipe.Stage) bool { return stage.Shell == recipe.ShellMSYS2 }) {
		for _, name := range changed {
			// The builder uses these files to run MSYS2 stages and assemble image layers.
			switch name {
			case "internal/builder/rootfs.go", "internal/rootfs/fstab.go", "internal/rootfs/shims.go", "internal/rootfs/users.go":
				return name + " changed", nil
			}
		}
	}
	baseDir := path.Dir(file)
	for _, stage := range stages {
		for _, source := range stage.Sources {
			var local string
			switch {
			case source.Path != nil:
				local = *source.Path
			case source.Context != nil:
				local = source.Context.Root
			default:
				continue
			}
			input := path.Clean(path.Join(baseDir, strings.ReplaceAll(local, `\`, "/")))
			if input != "recipes" && !strings.HasPrefix(input, "recipes/") {
				return "", fmt.Errorf("%s local source %q escapes recipes/", file, local)
			}
			for _, name := range changed {
				if name == file {
					continue // The checked-in recipe is tested against its prepared bytes above.
				}
				dir, nameInDir := path.Split(name)
				isAttributes := nameInDir == ".gitattributes"
				if name == input || strings.HasPrefix(name, input+"/") || (isAttributes && strings.HasPrefix(input, dir)) {
					return name + " changed", nil
				}
			}
		}
	}
	return "", nil
}

func (p Plan) Check(recipes []Recipe, commit, tag string) error {
	if p.Commit != commit || p.Tag != tag || (p.BaseDigest != "" && !digestPattern.MatchString(p.BaseDigest)) || (!p.Full && p.BaseDigest == "") {
		return fmt.Errorf("publishing plan belongs to another run or has an invalid baseline")
	}
	retained := make(map[string]RetainedTarget, len(p.Retained))
	for _, entry := range p.Retained {
		if _, duplicate := retained[entry.Key]; duplicate {
			return fmt.Errorf("duplicate retained image %s", entry.Key)
		}
		retained[entry.Key] = entry
	}
	for key := range p.Retag {
		if _, keep := retained[key]; !keep {
			return fmt.Errorf("publishing plan retags %s which is not retained", key)
		}
	}
	if len(recipes) != len(p.Selected)+len(retained) || len(retained) != len(p.Prepared) || (p.Full && len(retained) != 0) {
		return fmt.Errorf("publishing plan does not cover the allowlist")
	}
	for _, r := range recipes {
		key := r.Key()
		entry, keep := retained[key]
		_, build := p.Selected[key]
		if build == keep {
			return fmt.Errorf("publishing plan must build or retain %s", key)
		}
		if keep {
			if entry.ID != r.ID || entry.Version != r.Version || !digestPattern.MatchString(entry.Manifest) || !digestPattern.MatchString(p.Prepared[key]) {
				return fmt.Errorf("invalid published baseline for %s; dispatch scope=full to repair it", key)
			}
			for _, pin := range r.Pins {
				depKey := pinTargetKey(pin)
				if _, selected := p.Selected[depKey]; selected {
					return fmt.Errorf("publishing plan retains %s while rebuilding its dependency %s", key, depKey)
				}
			}
		}
	}
	return nil
}

func (p Plan) Changed() bool {
	return p.Full || len(p.Selected) > 0 || len(p.Retag) > 0 || len(p.Removed) > 0
}

func (p Plan) Dependencies(r Recipe) []string {
	var keys []string
	for _, pin := range r.Pins {
		depKey := pinTargetKey(pin)
		if _, selected := p.Selected[depKey]; selected {
			keys = append(keys, depKey)
		}
	}
	return keys
}

func (p Plan) DependencySlugs(r Recipe, recipes []Recipe) []string {
	byKey := make(map[string]Recipe, len(recipes))
	for _, cand := range recipes {
		byKey[cand.Key()] = cand
	}
	var slugs []string
	for _, depKey := range p.Dependencies(r) {
		if dep, ok := byKey[depKey]; ok {
			slugs = append(slugs, dep.Slug())
		} else {
			slugs = append(slugs, depKey)
		}
	}
	return slugs
}

func (p Plan) ExternalPins(recipes []Recipe) []Pin {
	var pins []Pin
	seen := map[Pin]bool{}
	for _, r := range recipes {
		if _, selected := p.Selected[r.Key()]; !selected {
			continue
		}
		for _, pin := range r.Pins {
			depKey := pinTargetKey(pin)
			if _, selected := p.Selected[depKey]; !selected && !seen[pin] {
				seen[pin] = true
				pins = append(pins, pin)
			}
		}
	}
	return pins
}
