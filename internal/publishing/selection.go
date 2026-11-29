package publishing

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/recipe"
)

const BaselineAnnotation = "io.quasidock.publish.baseline.v1"

// Baseline is stored on the public catalog manifest alongside the app entries
// that were promoted with it. Prepared hashes let Git catch up with those apps.
type Baseline struct {
	Commit   string            `json:"commit"`
	Prepared map[string]string `json:"prepared"`
}

type Plan struct {
	Commit     string            `json:"commit"`
	Tag        string            `json:"tag"`
	BaseDigest string            `json:"base_digest"`
	Selected   map[string]string `json:"selected"`
	Retained   []catalog.Entry   `json:"retained"`
	Prepared   map[string]string `json:"prepared"`
	Removed    []string          `json:"removed"`
	Full       bool              `json:"full"`
}

func RecipeDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

func Select(recipes []Recipe, commit, tag, baseDigest string, baseline Baseline, entries []catalog.Entry, changed []string, full bool) (Plan, error) {
	p := Plan{Commit: commit, Tag: tag, BaseDigest: baseDigest, Full: full, Selected: map[string]string{}, Prepared: map[string]string{}}
	ordered, err := Order(recipes)
	if err != nil {
		return p, err
	}
	previous := make(map[string]catalog.Entry, len(entries))
	for _, entry := range entries {
		if _, duplicate := previous[entry.ID]; duplicate {
			return p, fmt.Errorf("duplicate catalog entry for %s", entry.ID)
		}
		previous[entry.ID] = entry
	}
	remaining := make(map[string]bool, len(recipes))
	for _, r := range ordered {
		remaining[r.ID] = true
		entry, published := previous[r.ID]
		var reason string
		switch {
		case full:
			reason = "full publish"
		case !published:
			reason = "new recipe"
		case entry.Version != r.Version:
			reason = "recipe version changed"
		default:
			reason, err = r.changedInput(changed, baseline.Prepared[r.ID])
			if err != nil {
				return p, err
			}
		}
		if reason == "" {
			for _, pin := range r.Pins {
				if _, selected := p.Selected[pin.ID]; selected {
					reason = "depends on " + pin.ID
					break
				}
			}
		}
		if reason != "" {
			p.Selected[r.ID] = reason
			continue
		}
		p.Retained = append(p.Retained, entry)
		p.Prepared[r.ID] = baseline.Prepared[r.ID]
	}
	for _, entry := range entries {
		if !remaining[entry.ID] {
			p.Removed = append(p.Removed, entry.ID)
		}
	}
	slices.Sort(p.Removed)
	return p, p.Check(recipes, commit, tag)
}

func (r Recipe) changedInput(changed []string, prepared string) (string, error) {
	file := "recipes/" + r.File
	if slices.Contains(changed, file) && RecipeDigest(r.Bytes) != prepared {
		return file + " changed", nil
	}
	var spec recipe.Recipe
	if err := json.Unmarshal(r.Bytes, &spec); err != nil {
		return "", fmt.Errorf("read local sources in %s: %w", file, err)
	}
	stages := slices.Clone(spec.Stages)
	for _, unit := range spec.Builds {
		stages = append(stages, unit.Stages...)
	}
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
			input := path.Join("recipes", strings.ReplaceAll(local, `\`, "/"))
			for _, name := range changed {
				if name == file {
					continue // The checked-in recipe is tested against its prepared bytes above.
				}
				dir, nameInDir := path.Split(name)
				isAttributes := nameInDir == ".gitattributes"
				if name == input || strings.HasPrefix(name, input+"/") || isAttributes && strings.HasPrefix(input, dir) {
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
	retained := make(map[string]catalog.Entry, len(p.Retained))
	for _, entry := range p.Retained {
		if _, duplicate := retained[entry.ID]; duplicate {
			return fmt.Errorf("duplicate retained image %s", entry.ID)
		}
		retained[entry.ID] = entry
	}
	if len(recipes) != len(p.Selected)+len(retained) || len(retained) != len(p.Prepared) || (p.Full && len(retained) != 0) {
		return fmt.Errorf("publishing plan does not cover the allowlist")
	}
	for _, r := range recipes {
		entry, keep := retained[r.ID]
		_, build := p.Selected[r.ID]
		if build == keep {
			return fmt.Errorf("publishing plan must build or retain %s", r.ID)
		}
		if keep {
			if entry.Version != r.Version || !digestPattern.MatchString(entry.Manifest) || !digestPattern.MatchString(p.Prepared[r.ID]) {
				return fmt.Errorf("invalid published baseline for %s; dispatch scope=full to repair it", r.ID)
			}
			for _, pin := range r.Pins {
				if _, selected := p.Selected[pin.ID]; selected {
					return fmt.Errorf("publishing plan retains %s while rebuilding its dependency %s", r.ID, pin.ID)
				}
			}
		}
	}
	return nil
}

func (p Plan) Changed() bool { return p.Full || len(p.Selected) > 0 || len(p.Removed) > 0 }

func (p Plan) Dependencies(r Recipe) []string {
	var ids []string
	for _, pin := range r.Pins {
		if _, selected := p.Selected[pin.ID]; selected {
			ids = append(ids, pin.ID)
		}
	}
	return ids
}

func (p Plan) ExternalPins(recipes []Recipe) []Pin {
	var pins []Pin
	seen := map[Pin]bool{}
	for _, r := range recipes {
		if _, selected := p.Selected[r.ID]; !selected {
			continue
		}
		for _, pin := range r.Pins {
			if _, selected := p.Selected[pin.ID]; !selected && !seen[pin] {
				seen[pin] = true
				pins = append(pins, pin)
			}
		}
	}
	return pins
}
