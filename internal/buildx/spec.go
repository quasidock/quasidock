package buildx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/tonistiigi/go-csvvalue"
)

// OutputSpec describes a parsed --output / -o exporter destination.
type OutputSpec struct {
	Type        string
	Dest        string
	Names       []string
	Push        bool
	Annotations map[string]string
}

// SecretSpec describes a parsed --secret flag.
type SecretSpec struct {
	ID   string
	Src  string
	Env  string
	Type string
}

// CacheSpec describes a parsed --cache-from or --cache-to entry.
type CacheSpec struct {
	Type string // "local" or "registry"
	Src  string // local import directory
	Dest string // local export directory
	Ref  string // registry reference
	Mode string // "min" or "max"
}

// AnnotationSpec describes a parsed --annotation flag.
type AnnotationSpec struct {
	Scope string // "manifest", "index", or "manifest-descriptor"
	Key   string
	Value string
}

func splitComma(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ParseOutput parses a Buildx --output specification.
func ParseOutput(raw string) (OutputSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return OutputSpec{}, errors.New("--output requires a non-empty value")
	}
	if trimmed == "-" {
		return OutputSpec{Type: "tar", Dest: "-"}, nil
	}
	if !strings.ContainsAny(trimmed, "=,") {
		return OutputSpec{Type: "local", Dest: trimmed}, nil
	}
	fields, err := csvvalue.Fields(trimmed, nil)
	if err != nil {
		return OutputSpec{}, fmt.Errorf("invalid --output %q: %w", raw, err)
	}
	var spec OutputSpec
	for _, field := range fields {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			return OutputSpec{}, fmt.Errorf("invalid --output field %q in %q: expected key=value", field, raw)
		}
		key := strings.ToLower(strings.TrimSpace(k))
		switch key {
		case "type":
			spec.Type = strings.ToLower(strings.TrimSpace(v))
		case "dest":
			spec.Dest = v
		case "name":
			for _, n := range splitComma(v) {
				spec.Names = append(spec.Names, n)
			}
		case "push":
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				return OutputSpec{}, fmt.Errorf("invalid push value %q in --output %q", v, raw)
			}
			spec.Push = b
		default:
			if strings.HasPrefix(key, "annotation.") {
				annKey := strings.TrimSpace(k[len("annotation."):])
				if annKey == "" {
					return OutputSpec{}, fmt.Errorf("empty annotation key in --output %q", raw)
				}
				if spec.Annotations == nil {
					spec.Annotations = map[string]string{}
				}
				spec.Annotations[annKey] = v
				continue
			}
			return OutputSpec{}, fmt.Errorf("unsupported --output attribute %q in %q", k, raw)
		}
	}
	if spec.Type == "" {
		return OutputSpec{}, fmt.Errorf("--output %q requires type=...", raw)
	}
	switch spec.Type {
	case "local":
		if spec.Dest == "" {
			return OutputSpec{}, fmt.Errorf("--output type=local requires dest=DIR")
		}
	case "tar":
		if spec.Dest == "" {
			return OutputSpec{}, fmt.Errorf("--output type=tar requires dest=FILE or dest=-")
		}
	case "oci":
		if spec.Dest == "" {
			return OutputSpec{}, fmt.Errorf("--output type=oci requires dest=FILE or dest=-")
		}
	case "docker":
		// dest="" loads into local store; dest!= "" writes archive
	case "image":
		// valid with optional name/push/annotations
	case "registry":
		spec.Type = "image"
		spec.Push = true
	case "cacheonly":
		// no image/artifact output
	default:
		return OutputSpec{}, fmt.Errorf("unsupported --output type %q (supported: local, tar, oci, docker, image, registry, cacheonly)", spec.Type)
	}
	return spec, nil
}

// ParseSecret parses a Buildx --secret specification.
func ParseSecret(raw string) (SecretSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return SecretSpec{}, errors.New("--secret requires id=...")
	}
	fields, err := csvvalue.Fields(trimmed, nil)
	if err != nil {
		return SecretSpec{}, fmt.Errorf("invalid --secret %q: %w", raw, err)
	}
	var spec SecretSpec
	for _, field := range fields {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			return SecretSpec{}, fmt.Errorf("invalid --secret field %q in %q: expected key=value", field, raw)
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "id":
			spec.ID = v
		case "src", "source":
			spec.Src = v
		case "env":
			spec.Env = v
		case "type":
			spec.Type = strings.ToLower(strings.TrimSpace(v))
		default:
			return SecretSpec{}, fmt.Errorf("unsupported --secret attribute %q", k)
		}
	}
	if !isValidSecretID(spec.ID) {
		return SecretSpec{}, fmt.Errorf("invalid secret id %q", spec.ID)
	}
	switch spec.Type {
	case "", "file", "env":
	default:
		return SecretSpec{}, fmt.Errorf("unsupported --secret type %q (expected file or env)", spec.Type)
	}
	if spec.Type == "file" && spec.Src == "" {
		return SecretSpec{}, fmt.Errorf("--secret id=%s,type=file requires src=PATH", spec.ID)
	}
	if spec.Type == "env" && spec.Src != "" {
		return SecretSpec{}, fmt.Errorf("--secret id=%s,type=env cannot combine with src", spec.ID)
	}
	if spec.Src != "" && spec.Env != "" {
		return SecretSpec{}, fmt.Errorf("--secret id=%s cannot set both src and env", spec.ID)
	}
	if spec.Src == "" && spec.Env == "" {
		spec.Env = spec.ID
	}
	return spec, nil
}

func isValidSecretID(id string) bool {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\:`) {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x20 || id[i] == 0x7f {
			return false
		}
	}
	return true
}

// ResolveSecrets reads file and environment secret payloads into memory.
func ResolveSecrets(specs []SecretSpec, env map[string]string, baseDir string) (map[string][]byte, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make(map[string][]byte, len(specs))
	for _, spec := range specs {
		if spec.Src != "" {
			src := spec.Src
			if !filepath.IsAbs(src) && baseDir != "" {
				src = filepath.Join(baseDir, src)
			}
			data, err := os.ReadFile(src)
			if err != nil {
				return nil, fmt.Errorf("reading secret %q from %s: %w", spec.ID, spec.Src, err)
			}
			out[spec.ID] = data
			continue
		}
		if val, ok := lookupEnvCaseInsensitive(env, spec.Env); ok {
			out[spec.ID] = []byte(val)
		}
	}
	return out, nil
}

func lookupEnvCaseInsensitive(env map[string]string, key string) (string, bool) {
	if env == nil {
		return "", false
	}
	if v, ok := env[key]; ok {
		return v, true
	}
	for k, v := range env {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

// ParseBuildContext parses NAME=VALUE where VALUE is a directory path,
// docker-image://REF, or (when allowTarget is true) target:TARGET.
func ParseBuildContext(raw, baseDir string, allowTarget bool) (name string, nc dockerfile.NamedContext, targetRef string, err error) {
	k, v, ok := strings.Cut(raw, "=")
	if !ok {
		return "", dockerfile.NamedContext{}, "", fmt.Errorf("invalid --build-context %q: expected NAME=VALUE", raw)
	}
	name = strings.TrimSpace(k)
	if name == "" || strings.ContainsAny(name, `/\:@`) {
		return "", dockerfile.NamedContext{}, "", fmt.Errorf("invalid --build-context name %q", name)
	}
	val := strings.TrimSpace(v)
	if val == "" {
		return "", dockerfile.NamedContext{}, "", fmt.Errorf("--build-context %s requires a value", name)
	}
	lower := strings.ToLower(val)
	switch {
	case strings.HasPrefix(lower, "docker-image://"):
		ref := strings.TrimSpace(val[len("docker-image://"):])
		if ref == "" {
			return "", dockerfile.NamedContext{}, "", fmt.Errorf("--build-context %s=docker-image:// requires an image reference", name)
		}
		return name, dockerfile.NamedContext{Kind: dockerfile.ContextKindImage, Value: ref}, "", nil
	case strings.HasPrefix(lower, "target:"):
		if !allowTarget {
			return "", dockerfile.NamedContext{}, "", fmt.Errorf("--build-context %s=%s: target: contexts are only supported in buildx bake", name, val)
		}
		tgt := strings.TrimSpace(val[len("target:"):])
		if tgt == "" {
			return "", dockerfile.NamedContext{}, "", fmt.Errorf("bake context %s=target: requires a target name", name)
		}
		return name, dockerfile.NamedContext{}, tgt, nil
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "git://"):
		return "", dockerfile.NamedContext{}, "", fmt.Errorf("--build-context %s=%s: remote URL/git build contexts are unsupported", name, val)
	}

	dir := val
	if !filepath.IsAbs(dir) && baseDir != "" {
		dir = filepath.Join(baseDir, dir)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", dockerfile.NamedContext{}, "", fmt.Errorf("--build-context %s: %w", name, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return "", dockerfile.NamedContext{}, "", fmt.Errorf("--build-context %s: %w", name, err)
	}
	if !info.IsDir() {
		return "", dockerfile.NamedContext{}, "", fmt.Errorf("--build-context %s: %s is not a directory", name, absDir)
	}
	return name, dockerfile.NamedContext{Kind: dockerfile.ContextKindDir, Value: absDir}, "", nil
}

// ParseCacheSpec parses --cache-from (isExport=false) or --cache-to (isExport=true).
func ParseCacheSpec(raw string, isExport bool) (CacheSpec, error) {
	flagName := "--cache-from"
	if isExport {
		flagName = "--cache-to"
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return CacheSpec{}, fmt.Errorf("%s requires a non-empty value", flagName)
	}
	if !strings.ContainsAny(trimmed, "=,") {
		if isExport {
			return CacheSpec{}, fmt.Errorf("invalid %s %q: expected type=local,dest=... or type=registry,ref=...", flagName, raw)
		}
		return CacheSpec{Type: "registry", Ref: trimmed}, nil
	}
	fields, err := csvvalue.Fields(trimmed, nil)
	if err != nil {
		return CacheSpec{}, fmt.Errorf("invalid %s %q: %w", flagName, raw, err)
	}
	var spec CacheSpec
	for _, field := range fields {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			return CacheSpec{}, fmt.Errorf("invalid %s field %q in %q: expected key=value", flagName, field, raw)
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "type":
			spec.Type = strings.ToLower(strings.TrimSpace(v))
		case "src":
			spec.Src = v
		case "dest":
			spec.Dest = v
		case "ref":
			spec.Ref = v
		case "mode":
			mode := strings.ToLower(strings.TrimSpace(v))
			if mode != "min" && mode != "max" {
				return CacheSpec{}, fmt.Errorf("invalid mode %q in %s (expected min or max)", v, flagName)
			}
			spec.Mode = mode
		default:
			return CacheSpec{}, fmt.Errorf("unsupported %s attribute %q", flagName, k)
		}
	}
	switch spec.Type {
	case "local":
		if !isExport && spec.Src == "" {
			return CacheSpec{}, fmt.Errorf("%s type=local requires src=DIR", flagName)
		}
		if isExport && spec.Dest == "" {
			return CacheSpec{}, fmt.Errorf("%s type=local requires dest=DIR", flagName)
		}
	case "registry":
		if spec.Ref == "" {
			return CacheSpec{}, fmt.Errorf("%s type=registry requires ref=IMAGE", flagName)
		}
	case "":
		return CacheSpec{}, fmt.Errorf("%s %q requires type=...", flagName, raw)
	default:
		return CacheSpec{}, fmt.Errorf("unsupported %s type %q (supported: local, registry)", flagName, spec.Type)
	}
	return spec, nil
}

// ParseAnnotation parses [manifest:|index:|manifest-descriptor:]KEY=VALUE.
func ParseAnnotation(raw string) (AnnotationSpec, error) {
	scope := "manifest"
	rest := raw
	for _, prefix := range []string{"manifest:", "index:", "manifest-descriptor:"} {
		if strings.HasPrefix(rest, prefix) {
			scope = strings.TrimSuffix(prefix, ":")
			rest = rest[len(prefix):]
			break
		}
	}
	k, v, ok := strings.Cut(rest, "=")
	if !ok || strings.TrimSpace(k) == "" || strings.ContainsRune(k, 0) || strings.ContainsRune(v, 0) {
		return AnnotationSpec{}, fmt.Errorf("invalid --annotation %q: expected [TYPE:]KEY=VALUE", raw)
	}
	return AnnotationSpec{Scope: scope, Key: k, Value: v}, nil
}

// ParseLabel parses KEY[=VALUE].
func ParseLabel(raw string) (string, string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) {
		return "", "", fmt.Errorf("invalid --label %q", raw)
	}
	k, v, _ := strings.Cut(raw, "=")
	if k == "" || strings.ContainsAny(k, " \t\r\n") {
		return "", "", fmt.Errorf("invalid --label %q: key must be non-empty without whitespace", raw)
	}
	return k, v, nil
}

// ParseProgress validates --progress values.
func ParseProgress(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "", "auto":
		return "auto", nil
	case "plain", "tty", "quiet", "rawjson":
		return norm, nil
	default:
		return "", fmt.Errorf("unsupported --progress %q (supported: auto, plain, tty, quiet, rawjson)", raw)
	}
}
