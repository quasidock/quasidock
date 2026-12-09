package compose

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/services"
)

const extensionKey = "x-quasidock"

// QuasidockExtension captures Quasidock-specific service settings declared
// under `x-quasidock:` in a Compose file.
type QuasidockExtension struct {
	Sandbox         *oci.Sandbox
	Share           []string
	Unshare         []string
	Filesystem      []string
	NoFilesystem    []string
	HighEntropyASLR *bool
	Ports           []string
	Recipe          string
}

// ParseQuasidockExtension parses and validates `x-quasidock` plus standard
// fallback overrides (`security_opt` and `io.quasidock.*` labels) for service.
// Values under `x-quasidock` take precedence over fallbacks.
func ParseQuasidockExtension(service types.ServiceConfig) (QuasidockExtension, error) {
	var ext QuasidockExtension

	// Fallbacks from Docker-compatible fields first.
	if rawSB := strings.TrimSpace(service.Labels["io.quasidock.sandbox"]); rawSB != "" {
		sb, err := parseSandboxValue(rawSB)
		if err != nil {
			return ext, fmt.Errorf("service %s label io.quasidock.sandbox: %w", service.Name, err)
		}
		ext.Sandbox = &sb
	}
	if rawNet := strings.TrimSpace(service.Labels["io.quasidock.network"]); rawNet != "" {
		b, err := strconv.ParseBool(rawNet)
		if err != nil {
			return ext, fmt.Errorf("service %s label io.quasidock.network: %w", service.Name, err)
		}
		if b {
			ext.Share = append(ext.Share, "network")
		} else {
			ext.Unshare = append(ext.Unshare, "network")
		}
	}
	for _, opt := range service.SecurityOpt {
		if val, ok := strings.CutPrefix(opt, "sandbox="); ok {
			sb, err := parseSandboxValue(val)
			if err != nil {
				return ext, fmt.Errorf("service %s security_opt %q: %w", service.Name, opt, err)
			}
			ext.Sandbox = &sb
		}
	}

	raw, exists := service.Extensions[extensionKey]
	if !exists || raw == nil {
		return ext, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return ext, fmt.Errorf("service %s %s: expected mapping, got %T", service.Name, extensionKey, raw)
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		val := m[key]
		switch key {
		case "sandbox":
			s, ok := val.(string)
			if !ok {
				return ext, fmt.Errorf("service %s %s.sandbox: expected string", service.Name, extensionKey)
			}
			sb, err := parseSandboxValue(s)
			if err != nil {
				return ext, fmt.Errorf("service %s %s.sandbox: %w", service.Name, extensionKey, err)
			}
			ext.Sandbox = &sb
		case "share":
			items, err := parseStringList(val)
			if err != nil {
				return ext, fmt.Errorf("service %s %s.share: %w", service.Name, extensionKey, err)
			}
			for _, item := range items {
				if item != "network" && item != "host" {
					return ext, fmt.Errorf("service %s %s.share: expected network or host, got %q", service.Name, extensionKey, item)
				}
			}
			ext.Share = append(ext.Share, items...)
		case "unshare":
			items, err := parseStringList(val)
			if err != nil {
				return ext, fmt.Errorf("service %s %s.unshare: %w", service.Name, extensionKey, err)
			}
			for _, item := range items {
				if item != "network" && item != "host" {
					return ext, fmt.Errorf("service %s %s.unshare: expected network or host, got %q", service.Name, extensionKey, item)
				}
			}
			ext.Unshare = append(ext.Unshare, items...)
		case "filesystem":
			items, err := parseStringList(val)
			if err != nil {
				return ext, fmt.Errorf("service %s %s.filesystem: %w", service.Name, extensionKey, err)
			}
			for _, item := range items {
				g := oci.ParseFsGrant(item)
				if g == nil || g.Where.Type == oci.FsGrantUnknown {
					return ext, fmt.Errorf("service %s %s.filesystem: %q must be cwd or an absolute path", service.Name, extensionKey, item)
				}
			}
			ext.Filesystem = items
		case "nofilesystem":
			items, err := parseStringList(val)
			if err != nil {
				return ext, fmt.Errorf("service %s %s.nofilesystem: %w", service.Name, extensionKey, err)
			}
			for _, item := range items {
				g := oci.ParseFsGrant(item)
				if g == nil || g.Where.Type == oci.FsGrantUnknown {
					return ext, fmt.Errorf("service %s %s.nofilesystem: %q must be cwd or an absolute path", service.Name, extensionKey, item)
				}
				if strings.HasSuffix(item, ":ro") || strings.HasSuffix(item, ":rw") {
					return ext, fmt.Errorf("service %s %s.nofilesystem: %q takes no :ro or :rw", service.Name, extensionKey, item)
				}
			}
			ext.NoFilesystem = items
		case "high_entropy_aslr":
			b, ok := val.(bool)
			if !ok {
				return ext, fmt.Errorf("service %s %s.high_entropy_aslr: expected boolean", service.Name, extensionKey)
			}
			ext.HighEntropyASLR = &b
		case "ports":
			items, err := parseStringList(val)
			if err != nil {
				return ext, fmt.Errorf("service %s %s.ports: %w", service.Name, extensionKey, err)
			}
			for _, item := range items {
				if _, _, ok := services.ParsePort(item); !ok {
					return ext, fmt.Errorf("service %s %s.ports: expected SERVICE=PORT (1-65535), got %q", service.Name, extensionKey, item)
				}
			}
			ext.Ports = items
		case "recipe":
			s, ok := val.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return ext, fmt.Errorf("service %s %s.recipe: expected nonempty string path", service.Name, extensionKey)
			}
			ext.Recipe = strings.TrimSpace(s)
		default:
			return ext, fmt.Errorf("service %s %s: unknown field %q", service.Name, extensionKey, key)
		}
	}
	return ext, nil
}

func parseSandboxValue(raw string) (oci.Sandbox, error) {
	sb := oci.Sandbox(strings.ToLower(strings.TrimSpace(raw)))
	switch sb {
	case oci.SandboxSoft, oci.SandboxLow, oci.SandboxAppContainer:
		return sb, nil
	default:
		return "", fmt.Errorf("invalid sandbox %q: must be soft, low, or appcontainer", raw)
	}
}

func parseStringList(val any) ([]string, error) {
	switch v := val.(type) {
	case []string:
		return append([]string(nil), v...), nil
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d: expected string, got %T", i, item)
			}
			out = append(out, s)
		}
		return out, nil
	case string:
		return []string{v}, nil
	default:
		return nil, fmt.Errorf("expected string or list of strings, got %T", val)
	}
}
