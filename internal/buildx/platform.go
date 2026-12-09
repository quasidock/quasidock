package buildx

import (
	"slices"

	"github.com/quasidock/quasidock/internal/dockerfile"
)

// ParsePlatforms parses and validates repeatable/comma-separated --platform values.
// When empty, it defaults to windows/amd64.
func ParsePlatforms(values []string) ([]string, error) {
	if len(values) == 0 {
		return []string{dockerfile.DefaultPlatform}, nil
	}
	var out []string
	for _, raw := range values {
		for _, part := range splitComma(raw) {
			norm, err := dockerfile.NormalizePlatform(part)
			if err != nil {
				return nil, err
			}
			if !slices.Contains(out, norm) {
				out = append(out, norm)
			}
		}
	}
	if len(out) == 0 {
		return []string{dockerfile.DefaultPlatform}, nil
	}
	return out, nil
}
