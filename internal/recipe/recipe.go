package recipe

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
)

type Kind string

const (
	KindFile   Kind = "file"
	KindZip    Kind = "zip"
	KindTar    Kind = "tar"
	KindTarGz  Kind = "tar.gz"
	KindTarXz  Kind = "tar.xz"
	KindTarZst Kind = "tar.zst"
)

func (k Kind) IsArchive() bool {
	return k != KindFile
}

type Source struct {
	Context      *ContextSource `json:"context,omitempty"`
	Build        *BuildSource   `json:"build,omitempty"`
	URL          *string        `json:"url,omitempty"`
	Path         *string        `json:"path,omitempty"`
	Image        *string        `json:"image,omitempty"`
	ImageContext string         `json:"image_context,omitempty"`
	ImagePaths   []string       `json:"image_paths,omitempty"`
	Sha256       *string        `json:"sha256,omitempty"`
	Type         *Kind          `json:"type,omitempty"`
	Dest         *string        `json:"dest,omitempty"`
	Strip        uint32         `json:"strip,omitempty"`
	Skip         []string       `json:"skip,omitempty"`
}

// ContextSource selects files using Docker COPY and .dockerignore semantics.
// Root is relative to the recipe; Dockerfile and Paths are relative to Root.
type ContextSource struct {
	Root       string   `json:"root"`
	Dockerfile string   `json:"dockerfile"`
	Paths      []string `json:"paths"`
}

// BuildSource selects files from the completed output of a named build unit.
// Paths are relative to the producing unit's output root, not a build context.
type BuildSource struct {
	Name  string   `json:"name"`
	Paths []string `json:"paths"`
}

func (s Source) Location() string {
	if s.URL != nil {
		return *s.URL
	}
	if s.Path != nil {
		return *s.Path
	}
	return ""
}

func (s Source) FileName() string {
	loc := s.Location()
	end := len(loc)
	for i := 0; i < len(loc); i++ {
		if loc[i] == '?' || loc[i] == '#' {
			end = i
			break
		}
	}
	trimmed := loc[:end]
	start := 0
	for i := len(trimmed) - 1; i >= 0; i-- {
		if trimmed[i] == '/' || trimmed[i] == '\\' {
			start = i + 1
			break
		}
	}
	return trimmed[start:]
}

func (s Source) SourceKind() Kind {
	if s.Type != nil {
		return *s.Type
	}
	name := strings.ToLower(s.FileName())
	suffixes := []struct {
		suffix string
		kind   Kind
	}{
		{".zip", KindZip},
		{".tar", KindTar},
		{".tar.gz", KindTarGz},
		{".tgz", KindTarGz},
		{".tar.xz", KindTarXz},
		{".txz", KindTarXz},
		{".pkg.tar.zst", KindTarZst},
		{".tar.zst", KindTarZst},
		{".tzst", KindTarZst},
		{".crate", KindTarGz},
	}
	for _, entry := range suffixes {
		if strings.HasSuffix(name, entry.suffix) {
			return entry.kind
		}
	}
	return KindFile
}

type Shell string

const (
	ShellSh    Shell = "sh"
	ShellCmd   Shell = "cmd"
	ShellMSYS2 Shell = "msys2"
)

type Vendor struct {
	Commands []string `json:"commands"`
	Dir      string   `json:"dir"`
	Sha256   *string  `json:"sha256,omitempty"`
}

type Entrypoint []string

func (e *Entrypoint) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		if single == "" {
			*e = nil
			return nil
		}
		*e = []string{single}
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("entrypoint must be a string or a string array: %w", err)
	}
	*e = list
	return nil
}

// SecretMount declares a build-time secret injected into a stage's RUN commands.
type SecretMount struct {
	ID       string `json:"id"`
	Target   string `json:"target,omitempty"`
	Env      string `json:"env,omitempty"`
	Required bool   `json:"required,omitempty"`
}

type Stage struct {
	Name    string            `json:"name"`
	Sources []Source          `json:"sources,omitempty"`
	Build   []string          `json:"build,omitempty"`
	Shell   Shell             `json:"shell,omitempty"`
	Workdir string            `json:"workdir,omitempty"`
	User    string            `json:"user,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Secrets []SecretMount     `json:"secrets,omitempty"`
	Network bool              `json:"network,omitempty"`
	Vendor  *Vendor           `json:"vendor,omitempty"`
}

// BuildUnit is an isolated build filesystem and tool scope. Its stages produce
// files for build sources; it does not define a runnable application.
type BuildUnit struct {
	Name        string            `json:"name"`
	Rootfs      oci.Rootfs        `json:"rootfs,omitempty"`
	Executables []string          `json:"executables,omitempty"`
	SDK         map[string]string `json:"sdk,omitempty"`
	From        map[string]string `json:"from,omitempty"`
	Stages      []Stage           `json:"stages"`
}

type LayerKind string

const (
	LayerGzip    LayerKind = "gzip"
	LayerEStargz LayerKind = "estargz"
)

func (l LayerKind) Format() format.Format {
	switch l {
	case LayerEStargz:
		return format.FormatEstargz
	default:
		return format.FormatGzip
	}
}

type Recipe struct {
	Rootfs        oci.Rootfs        `json:"rootfs,omitempty"`
	User          string            `json:"user,omitempty"`
	Workdir       string            `json:"workdir,omitempty"`
	ID            string            `json:"id"`
	Version       string            `json:"version"`
	Name          *string           `json:"name,omitempty"`
	Summary       *string           `json:"summary,omitempty"`
	Homepage      *string           `json:"homepage,omitempty"`
	License       *string           `json:"license,omitempty"`
	Entrypoint    Entrypoint        `json:"entrypoint"`
	Cmd           []string          `json:"cmd,omitempty"`
	Path          []string          `json:"path,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Permissions   oci.Permissions   `json:"permissions,omitempty"`
	Registry      []string          `json:"registry,omitempty"`
	SDK           map[string]string `json:"sdk,omitempty"`
	From          map[string]string `json:"from,omitempty"`
	Layer         LayerKind         `json:"layer,omitempty"`
	Prefetch      []string          `json:"prefetch,omitempty"`
	Cleanup       []string          `json:"cleanup,omitempty"`
	Host          []string          `json:"host,omitempty"`
	SourceMirrors []string          `json:"source_mirrors,omitempty"`
	Builds        []BuildUnit       `json:"builds,omitempty"`
	Executables   []string          `json:"executables,omitempty"`
	Stages        []Stage           `json:"stages"`
}

func (r Recipe) HasBuildCommands() bool {
	for _, s := range r.Stages {
		if len(s.Build) > 0 {
			return true
		}
	}
	return false
}

func (r Recipe) AppConfig(from map[string]oci.Runtime, build *oci.Build) (*oci.AppConfig, error) {
	p := r.Path
	if len(p) == 0 {
		p = []string{"."}
	}

	var b *oci.Build
	if build != nil && (len(build.SDK) > 0 || len(build.Sources) > 0 || len(build.Vendor) > 0 || len(build.Images) > 0 || build.Network || len(build.Host) > 0) {
		b = build
	}

	formatVersion := 0
	if r.Rootfs != "" {
		formatVersion = 5
	} else if len(r.Labels) > 0 {
		formatVersion = 4
	}
	var labels map[string]string
	if len(r.Labels) > 0 {
		labels = maps.Clone(r.Labels)
	}
	return &oci.AppConfig{
		FormatVersion: formatVersion,
		Rootfs:        r.Rootfs,
		User:          r.User,
		Workdir:       r.Workdir,
		ID:            r.ID,
		Version:       r.Version,
		Name:          r.Name,
		Summary:       r.Summary,
		Homepage:      r.Homepage,
		License:       r.License,
		Labels:        labels,
		Entrypoint:    []string(r.Entrypoint),
		Cmd:           r.Cmd,
		Path:          p,
		Env:           r.Env,
		Permissions:   r.Permissions,
		Registry:      r.Registry,
		From:          from,
		Build:         b,
	}, nil
}

func Parse(fileName string, bytes []byte) (*Recipe, error) {
	return parseWithOptions(fileName, bytes, false)
}

// ParseArtifact parses a recipe for artifact-only exports (such as --output type=local|tar),
// allowing empty ENTRYPOINT/CMD on FROM scratch stages while validating all other fields.
func ParseArtifact(fileName string, bytes []byte) (*Recipe, error) {
	return parseWithOptions(fileName, bytes, true)
}

func parseWithOptions(fileName string, bytes []byte, artifactOnly bool) (*Recipe, error) {
	var r Recipe
	r.Layer = LayerGzip
	r.Path = []string{"."}
	if err := json.Unmarshal(bytes, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", fileName, err)
	}

	if r.Layer != "" && r.Layer != LayerGzip && r.Layer != LayerEStargz {
		return nil, fmt.Errorf("%s: unknown layer format %q", fileName, r.Layer)
	}
	if r.Layer == "" {
		r.Layer = LayerGzip
	}

	if err := validateDependencies(fileName, r.SDK, r.From); err != nil {
		return nil, err
	}
	for _, mirror := range r.SourceMirrors {
		ref, err := registry.ParseReference(mirror)
		if err != nil || ref.Digest == "" {
			return nil, fmt.Errorf("%s: source mirror %q must be a fully qualified image pinned with @sha256:...", fileName, mirror)
		}
	}

	var fromAliases []string
	for k := range r.From {
		fromAliases = append(fromAliases, k)
	}
	cfg, err := r.AppConfig(nil, nil)
	if err != nil {
		return nil, err
	}
	if artifactOnly && len(cfg.Entrypoint) == 0 && len(cfg.Cmd) == 0 {
		cfg.Entrypoint = []string{"_artifact"}
	}
	for name, value := range r.Labels {
		if name == "" || strings.ContainsRune(name, 0) || strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("%s: invalid label %q", fileName, name)
		}
	}
	if err := oci.ValidateEntryPoints(fileName, cfg, fromAliases); err != nil {
		return nil, err
	}
	if err := validateStages(fileName, r.Stages); err != nil {
		return nil, err
	}
	if err := validateExecutables(fileName, r.Executables); err != nil {
		return nil, err
	}
	if err := validateBuildUnits(fileName, r); err != nil {
		return nil, err
	}
	for _, pattern := range r.Cleanup {
		if !isValidCleanupPattern(pattern) {
			return nil, fmt.Errorf("%s: cleanup pattern %q must be \"/<path>\" inside the app, or a file name pattern without '/' or '\\'", fileName, pattern)
		}
	}
	for _, toolchain := range r.Host {
		if toolchain != "msvc" {
			return nil, fmt.Errorf("%s: host toolchain %q isn't one quasidock knows; only \"msvc\" is", fileName, toolchain)
		}
	}
	if len(r.Host) > 0 && !r.HasBuildCommands() {
		return nil, fmt.Errorf("%s: \"host\" toolchains are for build commands, and no stage has any", fileName)
	}
	if err := validatePrefetch(fileName, r); err != nil {
		return nil, err
	}
	return &r, nil
}

func validatePrefetch(fileName string, r Recipe) error {
	if len(r.Prefetch) == 0 {
		return nil
	}
	if r.Layer != LayerEStargz {
		return fmt.Errorf("%s: \"prefetch\" puts files first in an eStargz layer, so it needs \"layer\": \"estargz\"", fileName)
	}
	seen := make(map[string]struct{})
	for _, p := range r.Prefetch {
		if len(p) == 0 || p[0] == '/' || strings.ContainsAny(p, "\\:") {
			return fmt.Errorf("%s: prefetch %q must be a '/'-separated path inside the app", fileName, p)
		}
		parts := strings.Split(p, "/")
		for _, part := range parts {
			if part == "" || part == "." || part == ".." {
				return fmt.Errorf("%s: prefetch %q must be a '/'-separated path inside the app", fileName, p)
			}
		}
		lower := strings.ToLower(p)
		if _, ok := seen[lower]; ok {
			return fmt.Errorf("%s: prefetch lists %q twice", fileName, p)
		}
		seen[lower] = struct{}{}
	}
	return nil
}

func validateDependencies(fileName string, sdk, from map[string]string) error {
	groups := []struct {
		what string
		deps map[string]string
	}{
		{"sdk", sdk},
		{"from", from},
	}
	for _, group := range groups {
		for alias := range group.deps {
			if !oci.IsValidAlias(alias) {
				return fmt.Errorf("%s: %s alias %q must be lowercase letters, digits, '-' or '_', start with a letter, and not be app, data or cache", fileName, group.what, alias)
			}
		}
	}
	for alias := range sdk {
		if _, ok := from[alias]; ok {
			return fmt.Errorf("%s: %q is both an sdk and a base image alias", fileName, alias)
		}
	}
	return nil
}

func validateStages(fileName string, stages []Stage) error {
	if len(stages) == 0 {
		return fmt.Errorf("%s: at least one stage is required", fileName)
	}
	for i, m := range stages {
		if !oci.IsValidID(m.Name) {
			return fmt.Errorf("%s: stage name %q must be 1-57 characters of letters, digits, '.', '-', '_'", fileName, m.Name)
		}
		for _, earlier := range stages[:i] {
			if strings.EqualFold(earlier.Name, m.Name) {
				return fmt.Errorf("%s: there are two stages named %s", fileName, m.Name)
			}
		}
		if len(m.Sources) == 0 && len(m.Build) == 0 {
			return fmt.Errorf("%s: stage %s has neither sources nor build commands", fileName, m.Name)
		}
		if len(m.Build) == 0 && (m.Network || len(m.Env) > 0 || m.Workdir != "" || m.User != "" || len(m.Secrets) > 0) {
			return fmt.Errorf("%s: stage %s sets \"network\", \"env\", \"workdir\", \"user\" or \"secrets\", which only apply to build commands", fileName, m.Name)
		}
		if err := validateSecrets(fileName, m); err != nil {
			return err
		}
		if m.Shell != "" && m.Shell != ShellSh && m.Shell != ShellCmd && m.Shell != ShellMSYS2 {
			return fmt.Errorf("%s: stage %s has unknown shell %q", fileName, m.Name, m.Shell)
		}
		if m.User != "" {
			if m.Shell != ShellMSYS2 {
				return fmt.Errorf("%s: stage %s sets \"user\", which requires \"shell\": \"msys2\"", fileName, m.Name)
			}
			if !oci.IsValidPOSIXUser(m.User) {
				return fmt.Errorf("%s: stage %s has invalid user %q", fileName, m.Name, m.User)
			}
		}
		if m.Workdir != "" && !oci.IsSafePOSIXPath(m.Workdir) && !oci.IsSafeRelPath(m.Workdir) {
			return fmt.Errorf("%s: stage %s workdir %q must be a safe POSIX or relative path", fileName, m.Name, m.Workdir)
		}
		if m.Vendor != nil {
			if err := validateVendor(fileName, m, *m.Vendor); err != nil {
				return err
			}
		}
		for n, s := range m.Sources {
			if err := validateSource(fileName, m.Name, n+1, s); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSecrets(fileName string, m Stage) error {
	for _, sec := range m.Secrets {
		if sec.ID == "" || sec.ID == "." || sec.ID == ".." || strings.ContainsAny(sec.ID, `/\:`) {
			return fmt.Errorf("%s: stage %s has invalid secret id %q", fileName, m.Name, sec.ID)
		}
		for i := 0; i < len(sec.ID); i++ {
			if sec.ID[i] < 0x20 || sec.ID[i] == 0x7f {
				return fmt.Errorf("%s: stage %s secret id %q contains control characters", fileName, m.Name, sec.ID)
			}
		}
		if sec.Target != "" {
			if m.Shell != ShellMSYS2 {
				return fmt.Errorf("%s: stage %s secret %q target requires \"shell\": \"msys2\"", fileName, m.Name, sec.ID)
			}
			if !oci.IsSafePOSIXPath(sec.Target) || sec.Target == "/" {
				return fmt.Errorf("%s: stage %s secret %q target %q must be a safe POSIX path", fileName, m.Name, sec.ID, sec.Target)
			}
		}
		if sec.Env != "" {
			if strings.ContainsAny(sec.Env, "=\x00") {
				return fmt.Errorf("%s: stage %s secret %q env %q is invalid", fileName, m.Name, sec.ID, sec.Env)
			}
			for i := 0; i < len(sec.Env); i++ {
				if sec.Env[i] < 0x20 || sec.Env[i] == 0x7f {
					return fmt.Errorf("%s: stage %s secret %q env %q contains control characters", fileName, m.Name, sec.ID, sec.Env)
				}
			}
		}
		if sec.Target == "" && sec.Env == "" {
			return fmt.Errorf("%s: stage %s secret %q needs a target or env", fileName, m.Name, sec.ID)
		}
	}
	return nil
}

func validateVendor(fileName string, m Stage, v Vendor) error {
	if len(m.Build) == 0 {
		return fmt.Errorf("%s: stage %s has a \"vendor\" step, but no build commands to use what it fetches", fileName, m.Name)
	}
	if len(v.Commands) == 0 {
		return fmt.Errorf("%s: stage %s's \"vendor\" step has no commands", fileName, m.Name)
	}
	if !oci.IsSafeRelPath(v.Dir) || len(strings.Trim(v.Dir, "./\\")) == 0 {
		return fmt.Errorf("%s: stage %s's vendor dir %q must be a directory inside the stage's", fileName, m.Name, v.Dir)
	}
	if v.Sha256 != nil && !oci.IsSha256Hex(*v.Sha256) {
		return fmt.Errorf("%s: stage %s's vendor sha256 must be 64 lowercase hex characters", fileName, m.Name)
	}
	return nil
}

func validateSource(fileName, stage string, n int, s Source) error {
	given := 0
	if s.URL != nil {
		given++
	}
	if s.Path != nil {
		given++
	}
	if s.Image != nil {
		given++
	}
	if s.Context != nil {
		given++
	}
	if s.Build != nil {
		given++
	}
	if given != 1 {
		return fmt.Errorf("%s: stage %s source %d needs exactly one of \"url\", \"path\", \"image\", \"context\" or \"build\"", fileName, stage, n)
	}
	if s.ImageContext != "" && s.Image == nil {
		return fmt.Errorf("%s: stage %s source %d: \"image_context\" requires an \"image\" source", fileName, stage, n)
	}
	if s.Build != nil {
		return validateBuildSource(fileName, stage, n, s)
	}
	if c := s.Context; c != nil {
		if c.Root == "" || (c.Dockerfile != "" && !oci.IsSafeRelPath(c.Dockerfile)) || len(c.Paths) == 0 {
			return fmt.Errorf("%s: stage %s: context needs root, a relative dockerfile and paths", fileName, stage)
		}
		for _, p := range c.Paths {
			if !oci.IsSafeRelPath(p) || strings.Contains(p, "\\") {
				return fmt.Errorf("%s: unsafe context path %q", fileName, p)
			}
		}
		if s.Dest == nil || !oci.IsSafeRelPath(*s.Dest) || s.Sha256 != nil || s.Type != nil || s.Strip != 0 || len(s.Skip) != 0 || len(s.ImagePaths) != 0 {
			return fmt.Errorf("%s: context source needs a relative dest; sha256, type, strip and skip do not apply", fileName)
		}
		return nil
	}
	if s.Image != nil {
		if s.Sha256 != nil || s.Type != nil || s.Strip != 0 || len(s.Skip) > 0 {
			return fmt.Errorf("%s: stage %s source %d is an image, pinned by its digest; \"sha256\", \"type\", \"strip\" and \"skip\" don't apply", fileName, stage, n)
		}
		for _, p := range s.ImagePaths {
			if !oci.IsSafeRelPath(p) || strings.Contains(p, "\\") {
				return fmt.Errorf("%s: stage %s source %d unsafe image path %q", fileName, stage, n, p)
			}
		}
		if s.Dest != nil && !oci.IsSafeRelPath(*s.Dest) {
			return fmt.Errorf("%s: stage %s source %d dest %q must be a relative path inside the app", fileName, stage, n, *s.Dest)
		}
		return nil
	}
	if len(s.ImagePaths) > 0 {
		return fmt.Errorf("%s: stage %s source %d \"image_paths\" only applies to an \"image\" source", fileName, stage, n)
	}
	if s.Sha256 != nil && !oci.IsSha256Hex(*s.Sha256) {
		return fmt.Errorf("%s: stage %s source %d sha256 must be 64 lowercase hex characters", fileName, stage, n)
	}
	if s.Dest != nil && !oci.IsSafeRelPath(*s.Dest) {
		return fmt.Errorf("%s: stage %s source %d dest %q must be a relative path inside the app", fileName, stage, n, *s.Dest)
	}
	if s.Strip != 0 && !s.SourceKind().IsArchive() {
		return fmt.Errorf("%s: stage %s source %d uses \"strip\", which only applies to archives", fileName, stage, n)
	}
	if s.URL != nil && s.SourceKind() == KindFile && s.Dest == nil && len(s.FileName()) == 0 {
		return fmt.Errorf("%s: stage %s source %d has no file name; set \"dest\"", fileName, stage, n)
	}
	if len(s.Skip) > 0 && s.Path == nil {
		return fmt.Errorf("%s: stage %s source %d uses \"skip\", which only applies to a directory \"path\"", fileName, stage, n)
	}
	for _, pattern := range s.Skip {
		if !isValidCleanupPattern(pattern) {
			return fmt.Errorf("%s: stage %s source %d skip pattern %q must be \"/<path>\" inside the directory, or a file name pattern without '/' or '\\'", fileName, stage, n, pattern)
		}
	}
	return nil
}

func isValidCleanupPattern(pattern string) bool {
	if len(pattern) == 0 {
		return false
	}
	if pattern[0] == '/' {
		return oci.IsSafeRelPath(pattern[1:])
	}
	return !strings.ContainsAny(pattern, "/\\:")
}

func CleanupMatches(patterns []string, path string) bool {
	for _, pattern := range patterns {
		if len(pattern) > 0 && pattern[0] == '/' {
			want := strings.Trim(pattern, "/")
			if startsWithComponents(path, want) {
				return true
			}
		} else {
			parts := strings.Split(path, "/")
			for _, part := range parts {
				if GlobMatch(pattern, part) {
					return true
				}
			}
		}
	}
	return false
}

func startsWithComponents(path, prefix string) bool {
	wantParts := strings.FieldsFunc(prefix, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	haveParts := strings.Split(path, "/")
	for i, w := range wantParts {
		if i >= len(haveParts) {
			return false
		}
		if !strings.EqualFold(w, haveParts[i]) {
			return false
		}
	}
	return true
}

func GlobMatch(pattern, name string) bool {
	p := 0
	n := 0
	star := -1
	starN := 0
	for n < len(name) {
		if p < len(pattern) && (pattern[p] == '?' || toLower(pattern[p]) == toLower(name[n])) {
			p++
			n++
		} else if p < len(pattern) && pattern[p] == '*' {
			star = p
			starN = n
			p++
		} else if star != -1 {
			p = star + 1
			starN++
			n = starN
		} else {
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

func toLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}
