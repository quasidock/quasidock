package mirrors

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/quasidock/quasidock/internal/credentials"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
)

const (
	DefaultRegistry      = "ghcr.io/quasidock/quasidock"
	RegistryVar          = "QUASIDOCK_REGISTRY"
	DockerHubRedirectVar = "QUASIDOCK_DOCKERHUB_REDIRECT"
	RegistryMirrorsVar   = "QUASIDOCK_REGISTRY_MIRRORS"
	ConfigFileName       = "mirrors.json"
)

// EffectiveRegistry returns envRegistry if non-empty, otherwise DefaultRegistry.
func EffectiveRegistry(envRegistry string) string {
	if trimmed := strings.TrimSpace(envRegistry); trimmed != "" {
		return strings.TrimRight(trimmed, "/")
	}
	return DefaultRegistry
}

// IsDockerHubHost reports whether host names Docker Hub (case-insensitive).
func IsDockerHubHost(host string) bool {
	return strings.EqualFold(host, "docker.io") ||
		strings.EqualFold(host, "index.docker.io") ||
		strings.EqualFold(host, "registry-1.docker.io")
}

// NormalizeDockerHubHost maps Docker Hub host aliases to "docker.io" and
// lowercases all other hosts.
func NormalizeDockerHubHost(host string) string {
	if IsDockerHubHost(host) {
		return "docker.io"
	}
	return strings.ToLower(host)
}

// StartsWithHost reports whether s begins with an explicit registry host.
// For slash-separated references, the first segment is a host when it contains
// '.' or ':' or equals "localhost" (case-insensitive). For single-segment
// strings without '/', host:port, bracketed IPv6, dotted hostnames (without a
// non-port colon), and "localhost" are treated as hosts while repo:tag strings
// like "nginx:alpine" or "mariadb:10.11" are not.
func StartsWithHost(s string) bool {
	if s == "" {
		return false
	}
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		first := s[:slash]
		return strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost")
	}
	return isHostOnly(s)
}

func isHostOnly(s string) bool {
	if s == "" || strings.ContainsRune(s, '/') {
		return false
	}
	if strings.EqualFold(s, "localhost") {
		return true
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return credentials.IsValidHost(s)
	}
	if colon := strings.LastIndexByte(s, ':'); colon != -1 {
		left, right := s[:colon], s[colon+1:]
		if isValidPort(right) && (strings.EqualFold(left, "localhost") || strings.ContainsRune(left, '.') || (strings.HasPrefix(left, "[") && strings.HasSuffix(left, "]"))) {
			return credentials.IsValidHost(s)
		}
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			return credentials.IsValidHost(s)
		}
		return false
	}
	return strings.ContainsRune(s, '.') && credentials.IsValidHost(s)
}

func isValidPort(s string) bool {
	if s == "" {
		return false
	}
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1 && n <= 65535
}

// ParsedInput holds the canonicalized form of a user-supplied image reference.
type ParsedInput struct {
	Raw       string
	Canonical registry.Reference
	BareAppID string
	DockerHub bool
}

// ParseInput parses a bare Quasidock app ID or an image reference (including
// Docker Hub shorthand like "nginx" vs "library/nginx" vs "org/repo" vs
// "docker.io/nginx"). Bare names without '/' are treated as Quasidock app IDs.
func ParseInput(envRegistry, text string) (ParsedInput, error) {
	if text == "" {
		return ParsedInput{}, fmt.Errorf("%w: empty reference", registry.ErrInvalidReference)
	}
	if oci.DigestHex(text) != "" {
		return ParsedInput{}, fmt.Errorf("%s is a local image ID; use a repository@digest reference for registry operations", text)
	}

	if !strings.ContainsRune(text, '/') {
		idEnd := strings.IndexAny(text, ":@")
		if idEnd < 0 {
			idEnd = len(text)
		}
		id := text[:idEnd]
		if !oci.IsValidID(id) {
			return ParsedInput{}, fmt.Errorf("%q isn't an app id, or an image reference like ghcr.io/owner/app:tag", text)
		}
		full := EffectiveRegistry(envRegistry) + "/" + strings.ToLower(id) + text[idEnd:]
		ref, err := registry.ParseReference(full)
		if err != nil {
			return ParsedInput{}, fmt.Errorf("%s (from %s) isn't a valid image reference: %w", full, text, err)
		}
		return ParsedInput{
			Raw:       text,
			Canonical: ref,
			BareAppID: id,
			DockerHub: false,
		}, nil
	}

	slash := strings.IndexByte(text, '/')
	first, rest := text[:slash], text[slash+1:]
	if !StartsWithHost(text) {
		ref, err := registry.ParseReference("docker.io/" + text)
		if err != nil {
			return ParsedInput{}, fmt.Errorf("%q isn't an image reference like ghcr.io/owner/app:tag or localhost:5000/app@sha256:...: %w", text, err)
		}
		return ParsedInput{
			Raw:       text,
			Canonical: ref,
			DockerHub: true,
		}, nil
	}

	if IsDockerHubHost(first) {
		ref, err := registry.ParseReference("docker.io/" + rest)
		if err != nil {
			return ParsedInput{}, fmt.Errorf("%q isn't an image reference like ghcr.io/owner/app:tag or localhost:5000/app@sha256:...: %w", text, err)
		}
		if !strings.ContainsRune(ref.Repository, '/') {
			ref.Repository = "library/" + ref.Repository
		}
		return ParsedInput{
			Raw:       text,
			Canonical: ref,
			DockerHub: true,
		}, nil
	}

	ref, err := registry.ParseReference(text)
	if err != nil {
		return ParsedInput{}, fmt.Errorf("%q isn't an image reference like ghcr.io/owner/app:tag or localhost:5000/app@sha256:...: %w", text, err)
	}
	return ParsedInput{
		Raw:       text,
		Canonical: ref,
		DockerHub: false,
	}, nil
}

// Rule maps a source registry, namespace prefix, repository, or tagged image to
// a destination registry, prefix, repository, or tagged image.
type Rule struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// File represents persisted mirror and redirection settings in mirrors.json.
type File struct {
	Version           int    `json:"version"`
	DockerHubRedirect *bool  `json:"dockerhub_redirect,omitempty"`
	Rules             []Rule `json:"rules,omitempty"`
}

func validateRuleEndpointCommon(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("mirror endpoint cannot be empty")
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("mirror endpoint %q cannot contain whitespace", raw)
	}
	if strings.Contains(s, "://") {
		return "", fmt.Errorf("mirror endpoint %q must not include a URL scheme", raw)
	}
	if strings.ContainsRune(s, '@') {
		return "", fmt.Errorf("mirror endpoint %q must not include a digest", raw)
	}
	return s, nil
}

// NormalizeFrom normalizes and validates a mirror rule's source pattern.
func NormalizeFrom(raw string) (normalized string, hasTag bool, isWildcard bool, err error) {
	s, err := validateRuleEndpointCommon(raw)
	if err != nil {
		return "", false, false, err
	}
	if strings.HasSuffix(s, "/*") {
		isWildcard = true
		s = strings.TrimSuffix(s, "/*")
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return "", false, false, fmt.Errorf("invalid mirror source %q", raw)
	}

	if !strings.ContainsRune(s, '/') {
		if isWildcard {
			if isHostOnly(s) {
				host, err := credentials.NormalizeHost(s)
				if err != nil {
					return "", false, false, fmt.Errorf("invalid mirror source host %q: %w", raw, err)
				}
				return host, false, true, nil
			}
			ref, err := registry.ParseReference("docker.io/" + s)
			if err != nil || ref.Tag != "" {
				return "", false, false, fmt.Errorf("invalid mirror source prefix %q", raw)
			}
			return "docker.io/" + ref.Repository, false, true, nil
		}
		if isHostOnly(s) {
			host, err := credentials.NormalizeHost(s)
			if err != nil {
				return "", false, false, fmt.Errorf("invalid mirror source host %q: %w", raw, err)
			}
			return host, false, false, nil
		}
		ref, err := registry.ParseReference("docker.io/library/" + s)
		if err != nil {
			return "", false, false, fmt.Errorf("invalid mirror source %q: %w", raw, err)
		}
		return ref.String(), ref.Tag != "", false, nil
	}

	slash := strings.IndexByte(s, '/')
	first, rest := s[:slash], s[slash+1:]
	if StartsWithHost(s) {
		host, err := credentials.NormalizeHost(first)
		if err != nil {
			return "", false, false, fmt.Errorf("invalid mirror source host %q: %w", raw, err)
		}
		ref, err := registry.ParseReference(host + "/" + rest)
		if err != nil {
			return "", false, false, fmt.Errorf("invalid mirror source %q: %w", raw, err)
		}
		if isWildcard && ref.Tag != "" {
			return "", false, false, fmt.Errorf("wildcard mirror source %q cannot include a tag", raw)
		}
		if host == "docker.io" && !strings.ContainsRune(ref.Repository, '/') && ref.Tag != "" {
			ref.Repository = "library/" + ref.Repository
		}
		return ref.String(), ref.Tag != "", isWildcard, nil
	}

	ref, err := registry.ParseReference("docker.io/" + s)
	if err != nil {
		return "", false, false, fmt.Errorf("invalid mirror source %q: %w", raw, err)
	}
	if isWildcard && ref.Tag != "" {
		return "", false, false, fmt.Errorf("wildcard mirror source %q cannot include a tag", raw)
	}
	return ref.String(), ref.Tag != "", isWildcard, nil
}

// NormalizeTo normalizes and validates a mirror rule's destination target.
func NormalizeTo(raw string) (normalized string, hasTag bool, isShort bool, err error) {
	s, err := validateRuleEndpointCommon(raw)
	if err != nil {
		return "", false, false, err
	}
	s = strings.TrimSuffix(s, "/*")
	s = strings.TrimRight(s, "/")
	if s == "" {
		return "", false, false, fmt.Errorf("invalid mirror target %q", raw)
	}

	if !strings.ContainsRune(s, '/') {
		if isHostOnly(s) {
			host, err := credentials.NormalizeHost(s)
			if err != nil {
				return "", false, false, fmt.Errorf("invalid mirror target host %q: %w", raw, err)
			}
			return host, false, false, nil
		}
		id, tag, hasColon := strings.Cut(s, ":")
		if !oci.IsValidID(id) {
			return "", false, false, fmt.Errorf("invalid mirror target %q: expected app ID or registry/repository", raw)
		}
		if hasColon && !registry.IsValidTag(tag) {
			return "", false, false, fmt.Errorf("invalid mirror target tag in %q", raw)
		}
		out := strings.ToLower(id)
		if hasColon {
			out += ":" + tag
		}
		return out, hasColon, true, nil
	}

	slash := strings.IndexByte(s, '/')
	first, rest := s[:slash], s[slash+1:]
	if !StartsWithHost(s) {
		return "", false, false, fmt.Errorf("invalid mirror target %q: must be a short app ID or include a registry host", raw)
	}
	host, err := credentials.NormalizeHost(first)
	if err != nil {
		return "", false, false, fmt.Errorf("invalid mirror target host %q: %w", raw, err)
	}
	ref, err := registry.ParseReference(host + "/" + rest)
	if err != nil {
		return "", false, false, fmt.Errorf("invalid mirror target %q: %w", raw, err)
	}
	return ref.String(), ref.Tag != "", false, nil
}

// NormalizeRule normalizes and validates a from -> to rule pair.
func NormalizeRule(from, to string) (Rule, error) {
	normFrom, _, fromWildcard, err := NormalizeFrom(from)
	if err != nil {
		return Rule{}, err
	}
	normTo, toHasTag, _, err := NormalizeTo(to)
	if err != nil {
		return Rule{}, err
	}
	if toHasTag && (fromWildcard || !strings.ContainsRune(normFrom, '/')) {
		return Rule{}, fmt.Errorf("prefix mirror rule %q -> %q cannot target a tagged image", from, to)
	}
	return Rule{From: normFrom, To: normTo}, nil
}

// ParseEnvRules parses comma- or semicolon-separated FROM=TO mirror rules.
func ParseEnvRules(raw string) ([]Rule, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';'
	})
	var rules []Rule
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		from, to, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("invalid mirror rule %q: expected FROM=TO", item)
		}
		rule, err := NormalizeRule(from, to)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// ParseBoolEnv parses a boolean environment variable value.
func ParseBoolEnv(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q (expected true/false, 1/0, yes/no, or on/off)", raw)
	}
}

// ConfigPath returns the path to mirrors.json inside storeRoot.
func ConfigPath(storeRoot string) string {
	if storeRoot == "" {
		return ""
	}
	return filepath.Join(storeRoot, ConfigFileName)
}

// ReadFile reads and validates mirrors.json from storeRoot. If the file does
// not exist, an empty Version=1 File is returned.
func ReadFile(storeRoot string) (*File, error) {
	p := ConfigPath(storeRoot)
	if p == "" {
		return &File{Version: 1}, nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &File{Version: 1}, nil
		}
		return nil, err
	}
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", p, err)
	}
	if f.Version != 0 && f.Version != 1 {
		return nil, fmt.Errorf("%s has unsupported version %d", p, f.Version)
	}
	f.Version = 1
	normalized := make([]Rule, 0, len(f.Rules))
	for _, r := range f.Rules {
		nr, err := NormalizeRule(r.From, r.To)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		normalized = append(normalized, nr)
	}
	f.Rules = normalized
	return &f, nil
}

// WriteFile writes f to mirrors.json in storeRoot, or removes mirrors.json if
// f contains only default settings and no rules.
func WriteFile(storeRoot string, f *File) error {
	p := ConfigPath(storeRoot)
	if p == "" {
		return errors.New("mirrors configuration requires a store path")
	}
	if f == nil || (f.DockerHubRedirect == nil && len(f.Rules) == 0) {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	out := File{
		Version:           1,
		DockerHubRedirect: f.DockerHubRedirect,
		Rules:             f.Rules,
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "mirrors-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	var renameErr error
	for i := 0; i < 10; i++ {
		renameErr = os.Rename(tmpPath, p)
		if renameErr == nil {
			keep = true
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return renameErr
}

// AddRule adds or updates a rule in mirrors.json.
func AddRule(storeRoot, from, to string) (rule Rule, updated bool, err error) {
	rule, err = NormalizeRule(from, to)
	if err != nil {
		return Rule{}, false, err
	}
	f, err := ReadFile(storeRoot)
	if err != nil {
		return Rule{}, false, err
	}
	for i := range f.Rules {
		if f.Rules[i].From == rule.From {
			f.Rules[i] = rule
			updated = true
			break
		}
	}
	if !updated {
		f.Rules = append(f.Rules, rule)
	}
	sort.Slice(f.Rules, func(i, j int) bool {
		return f.Rules[i].From < f.Rules[j].From
	})
	if err := WriteFile(storeRoot, f); err != nil {
		return Rule{}, false, err
	}
	return rule, updated, nil
}

// RemoveRule removes the rule matching from from mirrors.json.
func RemoveRule(storeRoot, from string) (Rule, error) {
	normFrom, _, _, err := NormalizeFrom(from)
	if err != nil {
		return Rule{}, err
	}
	f, err := ReadFile(storeRoot)
	if err != nil {
		return Rule{}, err
	}
	idx := -1
	for i := range f.Rules {
		if f.Rules[i].From == normFrom {
			idx = i
			break
		}
	}
	if idx == -1 {
		return Rule{}, fmt.Errorf("mirror rule %q not found", normFrom)
	}
	removed := f.Rules[idx]
	f.Rules = append(f.Rules[:idx], f.Rules[idx+1:]...)
	if err := WriteFile(storeRoot, f); err != nil {
		return Rule{}, err
	}
	return removed, nil
}

// SetDockerHubRedirect persists the Docker Hub automatic redirection toggle.
func SetDockerHubRedirect(storeRoot string, enabled bool) error {
	f, err := ReadFile(storeRoot)
	if err != nil {
		return err
	}
	f.DockerHubRedirect = &enabled
	return WriteFile(storeRoot, f)
}

// Config holds the effective mirror configuration merged from defaults,
// mirrors.json, and environment variables.
type Config struct {
	DockerHubRedirect bool
	DockerHubSource   string
	FileRules         []Rule
	EnvRules          []Rule
	Rules             []Rule
}

func lookupEnv(env map[string]string, key string) (string, bool) {
	if env != nil {
		v, ok := env[key]
		return v, ok
	}
	return os.LookupEnv(key)
}

// Load reads mirrors.json (when storeRoot != "") and overlays environment
// settings from env (or os.LookupEnv when env == nil).
func Load(storeRoot string, env map[string]string) (*Config, error) {
	cfg := &Config{
		DockerHubRedirect: true,
		DockerHubSource:   "default",
	}

	if storeRoot != "" {
		f, err := ReadFile(storeRoot)
		if err != nil {
			return nil, err
		}
		if f.DockerHubRedirect != nil {
			cfg.DockerHubRedirect = *f.DockerHubRedirect
			cfg.DockerHubSource = ConfigFileName
		}
		cfg.FileRules = append([]Rule(nil), f.Rules...)
	}

	if raw, ok := lookupEnv(env, DockerHubRedirectVar); ok && strings.TrimSpace(raw) != "" {
		b, err := ParseBoolEnv(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", DockerHubRedirectVar, err)
		}
		cfg.DockerHubRedirect = b
		cfg.DockerHubSource = "env"
	}

	if raw, ok := lookupEnv(env, RegistryMirrorsVar); ok && strings.TrimSpace(raw) != "" {
		envRules, err := ParseEnvRules(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", RegistryMirrorsVar, err)
		}
		cfg.EnvRules = envRules
	}

	merged := make(map[string]Rule, len(cfg.FileRules)+len(cfg.EnvRules))
	for _, r := range cfg.FileRules {
		merged[r.From] = r
	}
	for _, r := range cfg.EnvRules {
		merged[r.From] = r
	}
	if len(merged) > 0 {
		cfg.Rules = make([]Rule, 0, len(merged))
		for _, r := range merged {
			cfg.Rules = append(cfg.Rules, r)
		}
		sort.Slice(cfg.Rules, func(i, j int) bool {
			return cfg.Rules[i].From < cfg.Rules[j].From
		})
	}
	return cfg, nil
}

// Resolution describes the result of applying mirror and redirect rules to an
// image reference.
type Resolution struct {
	Input      ParsedInput
	Original   registry.Reference
	Target     registry.Reference
	Redirected bool
	Custom     bool
	RuleDesc   string
}

func underPrefix(prefix, target string) bool {
	trimmed := strings.TrimRight(prefix, "/")
	if len(trimmed) == 0 || len(target) < len(trimmed) {
		return false
	}
	if !strings.EqualFold(target[:len(trimmed)], trimmed) {
		return false
	}
	return len(target) == len(trimmed) || target[len(trimmed)] == '/'
}

func splitRepoTag(s string) (repo, tag string, hasTag bool) {
	lastSlash := strings.LastIndexByte(s, '/')
	if colon := strings.LastIndexByte(s, ':'); colon > lastSlash {
		return s[:colon], s[colon+1:], true
	}
	return s, "", false
}

func expandTo(rawTo, envRegistry string) (repo, tag string, hasTag bool) {
	toBase, toTag, toHasTag := splitRepoTag(rawTo)
	if !strings.ContainsRune(toBase, '/') && !isHostOnly(toBase) {
		return EffectiveRegistry(envRegistry) + "/" + toBase, toTag, toHasTag
	}
	return toBase, toTag, toHasTag
}

func sameReference(a, b registry.Reference) bool {
	return strings.EqualFold(a.Host, b.Host) &&
		a.Repository == b.Repository &&
		a.ManifestRef() == b.ManifestRef() &&
		a.Digest == b.Digest
}

func buildTargetRef(repo, tag, digest string) (registry.Reference, error) {
	full := repo
	if tag != "" {
		full += ":" + tag
	}
	if digest != "" {
		full += "@" + digest
	}
	return registry.ParseReference(full)
}

func (c *Config) matchCustomRules(fullRepo, tag, digest, envRegistry string, allowPrefix bool) (target registry.Reference, desc string, matched bool, err error) {
	if len(c.Rules) == 0 {
		return registry.Reference{}, "", false, nil
	}
	effectiveTag := tag
	if effectiveTag == "" && digest == "" {
		effectiveTag = "latest"
	}

	// 1. Exact repo:tag match (skipped when the input is digest-pinned).
	if digest == "" {
		for _, r := range c.Rules {
			fromRepo, fromTag, fromHasTag := splitRepoTag(r.From)
			if !fromHasTag || !strings.EqualFold(fromRepo, fullRepo) || fromTag != effectiveTag {
				continue
			}
			toRepo, toTag, toHasTag := expandTo(r.To, envRegistry)
			outTag := tag
			if toHasTag {
				outTag = toTag
			}
			ref, err := buildTargetRef(toRepo, outTag, "")
			if err != nil {
				return registry.Reference{}, "", false, err
			}
			return ref, r.From + " -> " + r.To, true, nil
		}
	}

	// 2. Exact repo match.
	for _, r := range c.Rules {
		fromRepo, _, fromHasTag := splitRepoTag(r.From)
		if fromHasTag || !strings.EqualFold(fromRepo, fullRepo) {
			continue
		}
		toRepo, toTag, toHasTag := expandTo(r.To, envRegistry)
		if digest != "" && toHasTag {
			// Never drop a digest pin to a mutable tag.
			continue
		}
		outTag := tag
		if toHasTag {
			outTag = toTag
		}
		ref, err := buildTargetRef(toRepo, outTag, digest)
		if err != nil {
			return registry.Reference{}, "", false, err
		}
		return ref, r.From + " -> " + r.To, true, nil
	}

	if !allowPrefix {
		return registry.Reference{}, "", false, nil
	}

	// 3. Longest whole-component prefix match.
	var bestRule *Rule
	for i := range c.Rules {
		r := &c.Rules[i]
		fromRepo, _, fromHasTag := splitRepoTag(r.From)
		if fromHasTag {
			continue
		}
		_, _, toHasTag := expandTo(r.To, envRegistry)
		if toHasTag {
			continue
		}
		if strings.EqualFold(fromRepo, fullRepo) || !underPrefix(fromRepo, fullRepo) {
			continue
		}
		if bestRule == nil || len(r.From) > len(bestRule.From) {
			bestRule = r
		}
	}
	if bestRule == nil {
		return registry.Reference{}, "", false, nil
	}

	remainder := fullRepo[len(bestRule.From)+1:]
	toRepo, _, _ := expandTo(bestRule.To, envRegistry)
	targetHost := toRepo
	if slash := strings.IndexByte(toRepo, '/'); slash >= 0 {
		targetHost = toRepo[:slash]
	}
	if strings.EqualFold(bestRule.From, "docker.io") && (!IsDockerHubHost(targetHost) || strings.ContainsRune(toRepo, '/')) {
		remainder = strings.TrimPrefix(remainder, "library/")
	}
	ref, err := buildTargetRef(toRepo+"/"+remainder, tag, digest)
	if err != nil {
		return registry.Reference{}, "", false, err
	}
	return ref, bestRule.From + " -> " + bestRule.To, true, nil
}

// Resolve applies custom mirror rules and built-in Docker Hub redirection to text.
func (c *Config) Resolve(envRegistry, text string) (Resolution, error) {
	input, err := ParseInput(envRegistry, text)
	if err != nil {
		return Resolution{}, err
	}
	if c == nil {
		c = &Config{DockerHubRedirect: true, DockerHubSource: "default"}
	}

	orig := input.Canonical
	fullRepo := NormalizeDockerHubHost(orig.Host) + "/" + orig.Repository

	if input.BareAppID != "" {
		if target, desc, matched, err := c.matchCustomRules(fullRepo, orig.Tag, orig.Digest, envRegistry, true); err != nil {
			return Resolution{}, err
		} else if matched {
			return Resolution{
				Input:      input,
				Original:   orig,
				Target:     target,
				Redirected: !sameReference(orig, target),
				Custom:     true,
				RuleDesc:   desc,
			}, nil
		}

		dhRepo := "docker.io/library/" + strings.ToLower(input.BareAppID)
		if target, desc, matched, err := c.matchCustomRules(dhRepo, orig.Tag, orig.Digest, envRegistry, false); err != nil {
			return Resolution{}, err
		} else if matched {
			return Resolution{
				Input:      input,
				Original:   orig,
				Target:     target,
				Redirected: !sameReference(orig, target),
				Custom:     true,
				RuleDesc:   desc,
			}, nil
		}

		return Resolution{
			Input:    input,
			Original: orig,
			Target:   orig,
		}, nil
	}

	if target, desc, matched, err := c.matchCustomRules(fullRepo, orig.Tag, orig.Digest, envRegistry, true); err != nil {
		return Resolution{}, err
	} else if matched {
		return Resolution{
			Input:      input,
			Original:   orig,
			Target:     target,
			Redirected: !sameReference(orig, target),
			Custom:     true,
			RuleDesc:   desc,
		}, nil
	}

	if input.DockerHub && c.DockerHubRedirect {
		base := EffectiveRegistry(envRegistry)
		if !underPrefix(base, fullRepo) {
			mappedRepo := orig.Repository
			targetHost := base
			if slash := strings.IndexByte(base, '/'); slash >= 0 {
				targetHost = base[:slash]
			}
			if !strings.EqualFold(targetHost, "docker.io") || strings.ContainsRune(base, '/') {
				mappedRepo = strings.TrimPrefix(mappedRepo, "library/")
			}
			target, err := buildTargetRef(base+"/"+mappedRepo, orig.Tag, orig.Digest)
			if err != nil {
				return Resolution{}, err
			}
			return Resolution{
				Input:      input,
				Original:   orig,
				Target:     target,
				Redirected: !sameReference(orig, target),
				Custom:     false,
				RuleDesc:   "docker.io -> " + base,
			}, nil
		}
	}

	return Resolution{
		Input:    input,
		Original: orig,
		Target:   orig,
	}, nil
}
