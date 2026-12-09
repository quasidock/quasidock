package dockerfile

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/quasidock/quasidock/internal/recipe"
)

const DefaultPlatform = "windows/amd64"

// ContextKind identifies the backing source of a named build context.
type ContextKind string

const (
	ContextKindDir   ContextKind = "dir"
	ContextKindImage ContextKind = "image"
)

// NamedContext describes an auxiliary build context passed via --build-context
// or Bake's contexts attribute.
type NamedContext struct {
	Kind  ContextKind
	Value string // absolute local directory path, or image reference (without docker-image://)
}

func lookupNamedContext(contexts map[string]NamedContext, name string) (NamedContext, bool) {
	if len(contexts) == 0 || name == "" {
		return NamedContext{}, false
	}
	if nc, ok := contexts[name]; ok {
		return nc, true
	}
	for k, nc := range contexts {
		if strings.EqualFold(k, name) {
			return nc, true
		}
	}
	return NamedContext{}, false
}

// NormalizePlatform validates a Buildx/Dockerfile platform string against
// Quasidock's supported windows/amd64 target.
func NormalizePlatform(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "", "local", "windows/amd64", "windows/x86_64":
		return DefaultPlatform, nil
	default:
		return "", fmt.Errorf("unsupported --platform %q; quasidock targets %s", raw, DefaultPlatform)
	}
}

// PlatformArgs returns the automatic BuildKit platform ARGs for windows/amd64.
func PlatformArgs() map[string]string {
	return map[string]string{
		"TARGETPLATFORM": DefaultPlatform,
		"TARGETOS":       "windows",
		"TARGETARCH":     "amd64",
		"TARGETVARIANT":  "",
		"BUILDPLATFORM":  DefaultPlatform,
		"BUILDOS":        "windows",
		"BUILDARCH":      "amd64",
		"BUILDVARIANT":   "",
	}
}

func parseRunSecretMounts(cmd *instructions.RunCommand, node *parser.Node, expander func(string) (string, error), msys2 bool) ([]recipe.SecretMount, error) {
	if cmd == nil || node == nil || len(node.Flags) == 0 {
		return nil, nil
	}
	for _, flag := range node.Flags {
		name, _, _ := strings.Cut(flag, "=")
		if !strings.EqualFold(name, "--mount") {
			if msys2 {
				return nil, fmt.Errorf("RUN flag %s is unsupported; only --mount=type=secret is supported", name)
			}
			return nil, errors.New("RUN flags and BuildKit mounts/secrets are unsupported")
		}
	}
	if expander == nil {
		expander = func(w string) (string, error) { return w, nil }
	}
	if err := cmd.Expand(expander); err != nil {
		return nil, err
	}
	mounts := instructions.GetMounts(cmd)
	if len(mounts) == 0 {
		return nil, nil
	}
	out := make([]recipe.SecretMount, 0, len(mounts))
	for _, m := range mounts {
		if m.Type != instructions.MountTypeSecret {
			return nil, fmt.Errorf("RUN --mount=type=%s is unsupported; only type=secret is supported", m.Type)
		}
		id := m.CacheID
		if id == "" {
			id = m.Source
		}
		if id == "" && m.Target != "" {
			id = path.Base(m.Target)
		}
		if id == "" || id == "." || id == "/" {
			return nil, errors.New("RUN --mount=type=secret requires id or target")
		}
		envName := ""
		if m.Env != nil {
			envName = *m.Env
			if envName == "" {
				envName = id
			}
		}
		target := ""
		if m.Target != "" {
			target = path.Clean(m.Target)
		} else if m.Env == nil {
			target = "/run/secrets/" + id
		}
		if !msys2 {
			if envName == "" {
				return nil, errors.New("native Windows RUN --mount=type=secret requires env=...; file-mounted secrets require an MSYS2 rootfs base")
			}
			if m.Target != "" {
				return nil, errors.New("native Windows RUN --mount=type=secret does not support file target=...; use env=...")
			}
		}
		out = append(out, recipe.SecretMount{
			ID:       id,
			Target:   target,
			Env:      envName,
			Required: m.Required,
		})
	}
	return out, nil
}
