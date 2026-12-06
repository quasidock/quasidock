package recipe

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
)

const (
	TagManifestName = "tags.json"
	MatrixFileName  = "matrix.json"
)

// TagManifest declares the streams and floating alias tags published under one
// OCI repository (recipes/<id>/tags.json).
type TagManifest struct {
	ID      string   `json:"id"`
	Streams []Stream `json:"streams"`
}

// Stream describes one maintained build line within a repository.
type Stream struct {
	Name    string   `json:"name"`
	Recipe  string   `json:"recipe"`
	Tags    []string `json:"tags,omitempty"`
	Default bool     `json:"default,omitempty"`
	Publish *bool    `json:"publish,omitempty"`
}

// ShouldPublish reports whether the stream participates in CI publication.
func (s Stream) ShouldPublish() bool {
	return s.Publish == nil || *s.Publish
}

// StreamLookup describes the tags.json match for a local recipe file.
type StreamLookup struct {
	Found        bool
	Stream       string
	AliasTags    []string
	IsDefault    bool
	ManifestPath string
}

// IsReservedTag reports whether tag uses a prefix or suffix reserved by
// Quasidock's staging, seeding, signing, or source artifact conventions.
func IsReservedTag(tag string) bool {
	lower := strings.ToLower(tag)
	return strings.HasPrefix(lower, "ci-") ||
		strings.HasPrefix(lower, "seed-") ||
		(strings.HasPrefix(lower, "sha256-") && (strings.HasSuffix(lower, ".sig") || strings.HasSuffix(lower, ".sources")))
}

// IsValidPublishedVersion checks that a recipe version can be published as a
// canonical OCI tag and does not collide with reserved tags or "latest".
func IsValidPublishedVersion(version string) bool {
	return registry.IsValidTag(version) && !strings.EqualFold(version, "latest") && !IsReservedTag(version)
}

// ExpandAliasTags substitutes literal {version} placeholders in declared alias
// tags and checks OCI tag validity, reserved prefixes, and duplicates.
func ExpandAliasTags(version string, templates []string) ([]string, error) {
	if !IsValidPublishedVersion(version) {
		return nil, fmt.Errorf("version %q is not a valid publishable OCI tag", version)
	}
	seen := map[string]bool{strings.ToLower(version): true}
	out := make([]string, 0, len(templates))
	for _, raw := range templates {
		tag := strings.ReplaceAll(raw, "{version}", version)
		if !registry.IsValidTag(tag) {
			return nil, fmt.Errorf("alias tag %q (from %q) is not a valid OCI tag", tag, raw)
		}
		if IsReservedTag(tag) {
			return nil, fmt.Errorf("alias tag %q uses a reserved tag pattern", tag)
		}
		lower := strings.ToLower(tag)
		if seen[lower] {
			if strings.EqualFold(tag, version) {
				return nil, fmt.Errorf("alias tag %q duplicates canonical version %q", tag, version)
			}
			return nil, fmt.Errorf("duplicate alias tag %q", tag)
		}
		seen[lower] = true
		out = append(out, tag)
	}
	return out, nil
}

// ParseTagManifest parses and validates a repository tags.json file.
// When expectedID is non-empty, the manifest's id must match it.
func ParseTagManifest(fileName, expectedID string, data []byte) (*TagManifest, error) {
	var m TagManifest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", fileName, err)
	}
	if !oci.IsValidID(m.ID) || strings.EqualFold(m.ID, "catalog") {
		return nil, fmt.Errorf("%s: invalid repository id %q", fileName, m.ID)
	}
	if expectedID != "" && !strings.EqualFold(m.ID, expectedID) {
		return nil, fmt.Errorf("%s: id %q does not match directory %q", fileName, m.ID, expectedID)
	}
	if len(m.Streams) == 0 {
		return nil, fmt.Errorf("%s: streams must not be empty", fileName)
	}

	seenNames := map[string]bool{}
	seenRecipes := map[string]bool{}
	defaultIdx := -1
	latestIdx := -1
	for i := range m.Streams {
		s := &m.Streams[i]
		if !registry.IsValidTag(s.Name) || IsReservedTag(s.Name) || strings.Contains(s.Name, "--") {
			return nil, fmt.Errorf("%s: invalid stream name %q", fileName, s.Name)
		}
		lowerName := strings.ToLower(s.Name)
		if seenNames[lowerName] {
			return nil, fmt.Errorf("%s: duplicate stream name %q", fileName, s.Name)
		}
		seenNames[lowerName] = true

		cleanRecipe, err := cleanStreamRecipePath(s.Recipe)
		if err != nil {
			return nil, fmt.Errorf("%s: stream %s: %w", fileName, s.Name, err)
		}
		s.Recipe = cleanRecipe
		lowerRecipe := strings.ToLower(cleanRecipe)
		if seenRecipes[lowerRecipe] {
			return nil, fmt.Errorf("%s: duplicate stream recipe %q", fileName, s.Recipe)
		}
		seenRecipes[lowerRecipe] = true

		if s.Default {
			if defaultIdx != -1 {
				return nil, fmt.Errorf("%s: multiple streams marked default (%s and %s)", fileName, m.Streams[defaultIdx].Name, s.Name)
			}
			defaultIdx = i
		}
		for _, t := range s.Tags {
			if strings.EqualFold(t, "latest") {
				if latestIdx != -1 && latestIdx != i {
					return nil, fmt.Errorf("%s: multiple streams claim \"latest\" (%s and %s)", fileName, m.Streams[latestIdx].Name, s.Name)
				}
				latestIdx = i
			}
		}
	}
	if defaultIdx != -1 && latestIdx != -1 && defaultIdx != latestIdx {
		return nil, fmt.Errorf("%s: default stream %q conflicts with stream %q owning \"latest\"", fileName, m.Streams[defaultIdx].Name, m.Streams[latestIdx].Name)
	}
	return &m, nil
}

// DefaultStreamIndex returns the index of the repository's default stream:
// the explicit default stream, or the stream owning "latest", or 0.
func (m *TagManifest) DefaultStreamIndex() int {
	for i, s := range m.Streams {
		if s.Default {
			return i
		}
	}
	for i, s := range m.Streams {
		for _, t := range s.Tags {
			if strings.EqualFold(t, "latest") {
				return i
			}
		}
	}
	return 0
}

// ValidateRepoTags checks expanded tag uniqueness across all streams of m and
// verifies that every multi-stream entry owns its own stream name as a tag.
// versionsByStream maps stream name -> recipe version.
func ValidateRepoTags(fileName string, m *TagManifest, versionsByStream map[string]string) (map[string][]string, error) {
	owner := map[string]string{}
	expanded := make(map[string][]string, len(m.Streams))
	multi := len(m.Streams) > 1

	for _, s := range m.Streams {
		ver, ok := versionsByStream[s.Name]
		if !ok {
			return nil, fmt.Errorf("%s: missing version for stream %q", fileName, s.Name)
		}
		aliases, err := ExpandAliasTags(ver, s.Tags)
		if err != nil {
			return nil, fmt.Errorf("%s: stream %s: %w", fileName, s.Name, err)
		}
		all := append([]string{ver}, aliases...)
		if multi && !slices.ContainsFunc(all, func(t string) bool { return strings.EqualFold(t, s.Name) }) {
			return nil, fmt.Errorf("%s: stream %q in multi-stream repository must include %q in its version or tags", fileName, s.Name, s.Name)
		}
		for _, tag := range all {
			lower := strings.ToLower(tag)
			if prev, exists := owner[lower]; exists {
				return nil, fmt.Errorf("%s: tag %q is claimed by both stream %q and stream %q", fileName, tag, prev, s.Name)
			}
			owner[lower] = s.Name
		}
		expanded[s.Name] = aliases
	}
	return expanded, nil
}

// FindStreamTags looks up a sibling or ancestor tags.json (within 2 parent
// directories of recipePath) matching id and recipePath. When no matching
// tags.json exists, Found is false and err is nil. When a matching tags.json
// exists but is malformed, err is non-nil.
func FindStreamTags(recipePath, id, version string) (StreamLookup, error) {
	absRecipe, err := filepath.Abs(recipePath)
	if err != nil {
		return StreamLookup{}, err
	}
	cleanRecipe := filepath.Clean(absRecipe)
	dir := filepath.Dir(cleanRecipe)

	for depth := 0; depth <= 2; depth++ {
		candidate := filepath.Join(dir, TagManifestName)
		data, readErr := os.ReadFile(candidate)
		if readErr == nil {
			rel, relErr := filepath.Rel(dir, cleanRecipe)
			if relErr != nil {
				return StreamLookup{}, relErr
			}
			relSlash := filepath.ToSlash(rel)
			expectedID := filepath.Base(dir)
			manifest, parseErr := ParseTagManifest(candidate, expectedID, data)
			if parseErr != nil {
				// Only fail if this tags.json belongs to this recipe's directory tree
				// (or appears to be for this repository id).
				return StreamLookup{}, parseErr
			}
			if !strings.EqualFold(manifest.ID, id) {
				return StreamLookup{}, fmt.Errorf("%s: recipe %s has id %q, which does not match repository %q", candidate, relSlash, id, manifest.ID)
			}
			defaultIdx := manifest.DefaultStreamIndex()
			for i, s := range manifest.Streams {
				if strings.EqualFold(s.Recipe, relSlash) {
					aliases, err := ExpandAliasTags(version, s.Tags)
					if err != nil {
						return StreamLookup{}, fmt.Errorf("%s: stream %s: %w", candidate, s.Name, err)
					}
					if len(manifest.Streams) > 1 {
						all := append([]string{version}, aliases...)
						if !slices.ContainsFunc(all, func(t string) bool { return strings.EqualFold(t, s.Name) }) {
							return StreamLookup{}, fmt.Errorf("%s: stream %q in multi-stream repository must include %q in its version or tags", candidate, s.Name, s.Name)
						}
					}
					return StreamLookup{
						Found:        true,
						Stream:       s.Name,
						AliasTags:    aliases,
						IsDefault:    i == defaultIdx,
						ManifestPath: candidate,
					}, nil
				}
			}
			// A tags.json exists for this repo id, so check that we didn't leave an
			// untracked recipe silently unvalidated; skip auto-registration if the file
			// isn't listed in streams (e.g. a local scratch copy).
			return StreamLookup{}, nil
		}
		if !os.IsNotExist(readErr) {
			return StreamLookup{}, readErr
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return StreamLookup{}, nil
}

func cleanStreamRecipePath(raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\\:") || strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("recipe path %q must be a '/'-separated relative path", raw)
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || !oci.IsSafeRelPath(clean) {
		return "", fmt.Errorf("recipe path %q must stay inside the repository directory", raw)
	}
	if !strings.HasSuffix(strings.ToLower(clean), ".json") {
		return "", fmt.Errorf("recipe path %q must end in .json", raw)
	}
	base := strings.ToLower(path.Base(clean))
	if base == TagManifestName || base == MatrixFileName {
		return "", fmt.Errorf("recipe path %q cannot reference metadata file %s", raw, base)
	}
	return clean, nil
}
