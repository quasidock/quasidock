package buildx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quasidock/quasidock/internal/builder"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/oci"
)

// BuildRequest configures a unified `quasidock build` / `quasidock buildx build` run.
type BuildRequest struct {
	PositionalPath   string
	ContextDir       string
	File             string // Dockerfile/recipe path, or "-" for stdin
	DockerfileInline string
	Stdin            io.Reader
	ImageID          string
	Tags             []string
	Target           string
	BuildArgs        map[string]string
	BuildContexts    []string // raw NAME=VALUE entries
	ResolvedContexts map[string]dockerfile.NamedContext
	Platforms        []string
	Outputs          []string
	Load             bool
	Push             bool
	NoCache          bool
	Pull             bool
	Labels           []string // raw KEY[=VALUE]
	Annotations      []string // raw [TYPE:]KEY=VALUE
	Secrets          []string // raw id=...,src=...|env=...
	CacheFrom        []string
	CacheTo          []string
	IIDFile          string
	MetadataFile     string
	Progress         string
	Quiet            bool
	KeepBuildDir     bool
	Rebuild          bool
	Clean            bool
}

// BuildOutcome reports the completed image and metadata of a build.
type BuildOutcome struct {
	Image       *oci.Image
	Metadata    BuildMetadata
	PortableKey string
	CacheHit    bool
}

// RunBuild validates all Buildx options, executes the build, exports caches and
// outputs, and writes any requested side files (--iidfile, --metadata-file).
func RunBuild(ctx *context.Context, req BuildRequest) (*BuildOutcome, error) {
	if ctx == nil || ctx.Store == nil {
		return nil, errors.New("build requires an open store")
	}

	if _, err := ParsePlatforms(req.Platforms); err != nil {
		return nil, err
	}
	progressMode, err := ParseProgress(req.Progress)
	if err != nil {
		return nil, err
	}

	outputs := make([]OutputSpec, 0, len(req.Outputs))
	for _, raw := range req.Outputs {
		spec, err := ParseOutput(raw)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, spec)
	}

	labels := make(map[string]string, len(req.Labels))
	for _, raw := range req.Labels {
		k, v, err := ParseLabel(raw)
		if err != nil {
			return nil, err
		}
		labels[k] = v
	}

	annotations := make(map[string]string)
	for _, raw := range req.Annotations {
		ann, err := ParseAnnotation(raw)
		if err != nil {
			return nil, err
		}
		if ann.Scope == "manifest" || ann.Scope == "manifest-descriptor" {
			annotations[ann.Key] = ann.Value
		}
	}
	for _, out := range outputs {
		for k, v := range out.Annotations {
			annotations[k] = v
		}
	}

	secretSpecs := make([]SecretSpec, 0, len(req.Secrets))
	for _, raw := range req.Secrets {
		spec, err := ParseSecret(raw)
		if err != nil {
			return nil, err
		}
		secretSpecs = append(secretSpecs, spec)
	}

	cacheFrom := make([]CacheSpec, 0, len(req.CacheFrom))
	for _, raw := range req.CacheFrom {
		spec, err := ParseCacheSpec(raw, false)
		if err != nil {
			return nil, err
		}
		cacheFrom = append(cacheFrom, spec)
	}
	cacheTo := make([]CacheSpec, 0, len(req.CacheTo))
	for _, raw := range req.CacheTo {
		spec, err := ParseCacheSpec(raw, true)
		if err != nil {
			return nil, err
		}
		cacheTo = append(cacheTo, spec)
	}

	// Validate push tag requirements up front before acquiring B: or building.
	if req.Push && len(req.Tags) == 0 && !hasNamedPushOutput(outputs) {
		return nil, errors.New("--push requires at least one -t/--tag or output name=")
	}
	for _, out := range outputs {
		if out.Type == "image" && out.Push && len(out.Names) == 0 && len(req.Tags) == 0 {
			return nil, errors.New("--output type=image,push=true requires -t/--tag or name=")
		}
	}

	recipePath, contextDir, dfContent, err := resolveBuildInputs(ctx, req)
	if err != nil {
		return nil, err
	}

	namedContexts := make(map[string]dockerfile.NamedContext, len(req.BuildContexts)+len(req.ResolvedContexts))
	for k, v := range req.ResolvedContexts {
		namedContexts[k] = v
	}
	for _, raw := range req.BuildContexts {
		name, nc, _, err := ParseBuildContext(raw, contextDir, false)
		if err != nil {
			return nil, err
		}
		namedContexts[name] = nc
	}

	secrets, err := ResolveSecrets(secretSpecs, ctx.Env, contextDir)
	if err != nil {
		return nil, err
	}

	allTags := collectAllTags(req.Tags, outputs)
	imageID := req.ImageID
	if imageID == "" {
		if len(allTags) > 0 {
			imageID = deriveImageID(allTags[0], contextDir)
		} else if contextDir != "" {
			imageID = dockerfile.SanitizeImageID(filepath.Base(contextDir))
		}
	}

	artifactOnly := isArtifactOnlyOutputs(outputs, req.Load, req.Push)

	runCtx := *ctx
	if req.Quiet || progressMode == "quiet" {
		runCtx.Stderr = io.Discard
	} else if progressMode == "rawjson" {
		runCtx.Stderr = newRawJSONWriter(ctx.Stderr)
	}

	lock, err := runCtx.Store.Lock(false)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	buildOpts := builder.Options{
		KeepBuildDir:      req.KeepBuildDir,
		Rebuild:           req.Rebuild || req.NoCache,
		Clean:             req.Clean || req.NoCache,
		Tags:              allTags,
		ContextDir:        contextDir,
		DockerfileContent: dfContent,
		BuildArgs:         req.BuildArgs,
		BuildContexts:     namedContexts,
		Target:            req.Target,
		ImageID:           imageID,
		Labels:            labels,
		Annotations:       annotations,
		Secrets:           secrets,
		Pull:              req.Pull,
		ArtifactOnly:      artifactOnly,
	}
	if len(cacheFrom) > 0 && !artifactOnly {
		buildOpts.ExternalCache = func(portableKey string) (*oci.Image, error) {
			return importFromCacheSpecs(&runCtx, cacheFrom, portableKey)
		}
	}

	res, err := builder.BuildDetailed(&runCtx, recipePath, buildOpts)
	if err != nil {
		return nil, err
	}
	defer res.Close()

	if len(cacheTo) > 0 && res.Image != nil {
		if err := exportToCacheSpecs(&runCtx, cacheTo, res.PortableKey, res.Image); err != nil {
			return nil, err
		}
	}

	meta, err := exportOutputs(&runCtx, res, outputs, allTags, req.Load, req.Push)
	if err != nil {
		return nil, err
	}

	if req.IIDFile != "" && res.Image != nil {
		if err := WriteIIDFile(req.IIDFile, res.Image.ManifestDigest); err != nil {
			return nil, fmt.Errorf("writing iidfile %s: %w", req.IIDFile, err)
		}
	}
	if req.MetadataFile != "" {
		if err := WriteMetadataFile(req.MetadataFile, meta); err != nil {
			return nil, fmt.Errorf("writing metadata-file %s: %w", req.MetadataFile, err)
		}
	}
	if req.Quiet && res.Image != nil {
		out := ctx.Stdout
		if out == nil {
			out = os.Stdout
		}
		if _, err := fmt.Fprintln(out, res.Image.ManifestDigest); err != nil {
			return nil, err
		}
	}

	return &BuildOutcome{
		Image:       res.Image,
		Metadata:    meta,
		PortableKey: res.PortableKey,
		CacheHit:    res.CacheHit,
	}, nil
}

func resolveBuildInputs(ctx *context.Context, req BuildRequest) (recipePath, contextDir string, dfContent []byte, err error) {
	if req.ContextDir != "" {
		contextDir, err = filepath.Abs(req.ContextDir)
		if err != nil {
			return "", "", nil, err
		}
	}
	if req.DockerfileInline != "" {
		if contextDir == "" {
			if req.PositionalPath != "" {
				contextDir, err = filepath.Abs(req.PositionalPath)
				if err != nil {
					return "", "", nil, err
				}
			} else {
				contextDir, err = os.Getwd()
				if err != nil {
					return "", "", nil, err
				}
			}
		}
		return filepath.Join(contextDir, "Dockerfile"), contextDir, []byte(req.DockerfileInline), nil
	}

	if req.File == "-" {
		if contextDir == "" {
			if req.PositionalPath != "" {
				contextDir, err = filepath.Abs(req.PositionalPath)
				if err != nil {
					return "", "", nil, err
				}
			} else {
				contextDir, err = os.Getwd()
				if err != nil {
					return "", "", nil, err
				}
			}
		}
		stdin := req.Stdin
		if stdin == nil {
			stdin = os.Stdin
		}
		data, readErr := io.ReadAll(stdin)
		if readErr != nil {
			return "", "", nil, fmt.Errorf("reading Dockerfile from stdin: %w", readErr)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return "", "", nil, errors.New("Dockerfile read from stdin is empty")
		}
		if !utf8.Valid(data) {
			return "", "", nil, errors.New("Dockerfile from stdin must be UTF-8")
		}
		return filepath.Join(contextDir, "Dockerfile"), contextDir, data, nil
	}

	if req.File != "" {
		absFile, absErr := filepath.Abs(req.File)
		if absErr != nil {
			return "", "", nil, absErr
		}
		if contextDir == "" {
			if req.PositionalPath != "" {
				contextDir, err = filepath.Abs(req.PositionalPath)
				if err != nil {
					return "", "", nil, err
				}
			} else {
				contextDir = filepath.Dir(absFile)
			}
		}
		return absFile, contextDir, nil, nil
	}

	if req.PositionalPath != "" {
		info, statErr := os.Stat(req.PositionalPath)
		if statErr == nil && !info.IsDir() {
			absFile, absErr := filepath.Abs(req.PositionalPath)
			if absErr != nil {
				return "", "", nil, absErr
			}
			if contextDir == "" {
				contextDir = filepath.Dir(absFile)
			}
			return absFile, contextDir, nil, nil
		}
		if contextDir == "" {
			contextDir, err = filepath.Abs(req.PositionalPath)
			if err != nil {
				return "", "", nil, err
			}
		}
	}

	rpArg := req.PositionalPath
	if rpArg == "" {
		rpArg = contextDir
	}
	rp, err := builder.RecipePath(ctx, rpArg)
	if err != nil {
		return "", "", nil, err
	}
	absRP, absErr := filepath.Abs(rp)
	if absErr == nil {
		rp = absRP
	}
	if contextDir == "" {
		contextDir = filepath.Dir(rp)
	}
	return rp, contextDir, nil, nil
}

func isArtifactOnlyOutputs(outputs []OutputSpec, load, push bool) bool {
	if len(outputs) == 0 || load || push {
		return false
	}
	for _, out := range outputs {
		if out.Type != "local" && out.Type != "tar" {
			return false
		}
	}
	return true
}

func hasNamedPushOutput(outputs []OutputSpec) bool {
	for _, out := range outputs {
		if out.Type == "image" && out.Push && len(out.Names) > 0 {
			return true
		}
	}
	return false
}

func collectAllTags(tags []string, outputs []OutputSpec) []string {
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, t := range tags {
		add(t)
	}
	for _, o := range outputs {
		for _, n := range o.Names {
			add(n)
		}
	}
	return out
}

// DeriveImageID derives a valid Quasidock image ID from a target tag or context directory.
func DeriveImageID(targetTag, contextDir string) string {
	return deriveImageID(targetTag, contextDir)
}

func deriveImageID(targetTag, contextDir string) string {
	candidate := strings.TrimSpace(targetTag)
	if at := strings.IndexByte(candidate, '@'); at >= 0 {
		candidate = candidate[:at]
	}
	if lastSlash := strings.LastIndexByte(candidate, '/'); lastSlash >= 0 {
		candidate = candidate[lastSlash+1:]
	}
	if colon := strings.IndexByte(candidate, ':'); colon >= 0 {
		candidate = candidate[:colon]
	}
	if oci.IsValidID(candidate) {
		return strings.ToLower(candidate)
	}
	if contextDir != "" {
		return dockerfile.SanitizeImageID(filepath.Base(contextDir))
	}
	return "app"
}

type rawJSONWriter struct {
	mu  sync.Mutex
	dst io.Writer
	buf bytes.Buffer
}

func newRawJSONWriter(dst io.Writer) *rawJSONWriter {
	if dst == nil {
		dst = os.Stderr
	}
	return &rawJSONWriter{dst: dst}
}

func (w *rawJSONWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		line, err := w.buf.ReadString('\n')
		if err != nil {
			// Put incomplete line back in buffer.
			w.buf.WriteString(line)
			break
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			continue
		}
		payload, mErr := json.Marshal(map[string]string{
			"type":      "status",
			"message":   trimmed,
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		})
		if mErr != nil {
			continue
		}
		payload = append(payload, '\n')
		if _, wErr := w.dst.Write(payload); wErr != nil {
			return len(p), wErr
		}
	}
	return len(p), nil
}
