package compose

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/builder"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/lazy"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
)

// BuildOptions configures `compose build`.
type BuildOptions struct {
	Services  []string
	NoCache   bool
	Pull      bool
	Quiet     bool
	BuildArgs map[string]*string
}

// PullOptions configures `compose pull`.
type PullOptions struct {
	Services           []string
	Policy             string // "always" | "missing" | "never"
	IgnorePullFailures bool
	Quiet              bool
	Lazy               bool
}

// ServiceBuildSpec resolves the recipe or Dockerfile and builder.Options for svc.
// When an inline Dockerfile is present, cleanup returns a function removing the temp file.
func ServiceBuildSpec(qdCtx *context.Context, project *types.Project, svc types.ServiceConfig, ext QuasidockExtension, cliOpts BuildOptions) (recipePath string, buildOpts builder.Options, isBuildable bool, cleanup func(), err error) {
	cleanup = func() {}
	if !isServiceBuildable(svc, ext) {
		return "", builder.Options{}, false, cleanup, nil
	}

	targetTag := effectiveImageRef(project.Name, svc)
	noCache := cliOpts.NoCache || (svc.Build != nil && svc.Build.NoCache)
	buildOpts = builder.Options{
		Rebuild: noCache,
		Clean:   noCache,
		Tags:    []string{targetTag},
	}

	if ext.Recipe != "" {
		rp := ext.Recipe
		if !filepath.IsAbs(rp) && project.WorkingDir != "" {
			rp = filepath.Join(project.WorkingDir, rp)
		}
		if svc.Build != nil && len(svc.Build.Tags) > 0 {
			buildOpts.Tags = append(buildOpts.Tags, svc.Build.Tags...)
		}
		return filepath.Clean(rp), buildOpts, true, cleanup, nil
	}

	// Standard Compose `build:` block
	ctxDir := svc.Build.Context
	if ctxDir == "" {
		ctxDir = project.WorkingDir
	} else if !filepath.IsAbs(ctxDir) && project.WorkingDir != "" {
		ctxDir = filepath.Join(project.WorkingDir, ctxDir)
	}
	if ctxDir != "" {
		if abs, absErr := filepath.Abs(ctxDir); absErr == nil {
			ctxDir = abs
		}
	}
	buildOpts.ContextDir = ctxDir
	buildOpts.Target = svc.Build.Target
	buildOpts.ImageID = deriveImageID(project.Name, svc.Name, targetTag)

	// Merge service build args and CLI --build-arg overrides.
	args := make(map[string]string)
	var hostEnv map[string]string
	if qdCtx != nil {
		hostEnv = qdCtx.Env
	}
	for k, v := range svc.Build.Args {
		if v != nil {
			args[k] = *v
		} else if hv, ok := lookupCaseInsensitive(hostEnv, k); ok {
			args[k] = hv
		}
	}
	for k, v := range cliOpts.BuildArgs {
		if v != nil {
			args[k] = *v
		} else if hv, ok := lookupCaseInsensitive(hostEnv, k); ok {
			args[k] = hv
		}
	}
	if len(args) > 0 {
		buildOpts.BuildArgs = args
	}

	if len(svc.Build.Tags) > 0 {
		buildOpts.Tags = append(buildOpts.Tags, svc.Build.Tags...)
	}

	if strings.TrimSpace(svc.Build.DockerfileInline) != "" {
		tmp, tmpErr := os.CreateTemp(ctxDir, "Dockerfile.compose-*")
		if tmpErr != nil {
			tmp, tmpErr = os.CreateTemp("", "Dockerfile.compose-*")
		}
		if tmpErr != nil {
			return "", builder.Options{}, false, cleanup, tmpErr
		}
		tmpName := tmp.Name()
		if _, writeErr := tmp.WriteString(svc.Build.DockerfileInline); writeErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return "", builder.Options{}, false, cleanup, writeErr
		}
		if closeErr := tmp.Close(); closeErr != nil {
			_ = os.Remove(tmpName)
			return "", builder.Options{}, false, cleanup, closeErr
		}
		cleanup = func() { _ = os.Remove(tmpName) }
		return tmpName, buildOpts, true, cleanup, nil
	}

	df := strings.TrimSpace(svc.Build.Dockerfile)
	if df == "" {
		df = strings.TrimSpace(svc.Dockerfile)
	}
	if df != "" {
		if !filepath.IsAbs(df) {
			df = filepath.Join(ctxDir, df)
		}
		return filepath.Clean(df), buildOpts, true, cleanup, nil
	}

	// Prefer Dockerfile if present, else let builder.RecipePath resolve recipe.json / Dockerfile.
	dfPath := filepath.Join(ctxDir, "Dockerfile")
	if store.Exists(dfPath) {
		return dfPath, buildOpts, true, cleanup, nil
	}
	rp, rpErr := builder.RecipePath(qdCtx, ctxDir)
	if rpErr != nil {
		return "", builder.Options{}, false, cleanup, fmt.Errorf("service %s build: %w", svc.Name, rpErr)
	}
	return rp, buildOpts, true, cleanup, nil
}

// BuildServices sequentially builds images for selected buildable services.
// Builds NEVER run concurrently because builder.Build mounts B: exclusively.
func BuildServices(qdCtx *context.Context, project *types.Project, opts BuildOptions) error {
	targets, err := selectServices(project, opts.Services)
	if err != nil {
		return err
	}
	for _, svcName := range targets {
		svc := project.Services[svcName]
		ext, err := ParseQuasidockExtension(svc)
		if err != nil {
			return err
		}
		if err := buildOneService(qdCtx, project, svc, ext, opts); err != nil {
			return err
		}
	}
	return nil
}

func buildOneService(qdCtx *context.Context, project *types.Project, svc types.ServiceConfig, ext QuasidockExtension, opts BuildOptions) error {
	rp, buildOpts, buildable, cleanup, err := ServiceBuildSpec(qdCtx, project, svc, ext, opts)
	if err != nil {
		return err
	}
	defer cleanup()
	if !buildable {
		return nil
	}

	runCtx := qdCtx
	if opts.Quiet {
		cloned := *qdCtx
		cloned.Stderr = ioDiscardWriter{}
		runCtx = &cloned
	}

	lock, err := runCtx.Store.Lock(false)
	if err != nil {
		return err
	}
	img, buildErr := builder.Build(runCtx, rp, buildOpts)
	if buildErr == nil {
		buildErr = lifecycle.Install(runCtx, img)
	}
	lock.Release()
	if buildErr != nil {
		return fmt.Errorf("building service %s: %w", svc.Name, buildErr)
	}
	return nil
}

// PullServices fetches configured service images according to opts.Policy.
func PullServices(qdCtx *context.Context, project *types.Project, opts PullOptions) error {
	policy := strings.ToLower(strings.TrimSpace(opts.Policy))
	if policy == "" {
		policy = "always"
	}
	switch policy {
	case "always", "missing", "never":
	default:
		return fmt.Errorf("unsupported pull policy %q (expected always, missing, or never)", opts.Policy)
	}

	targets, err := selectServices(project, opts.Services)
	if err != nil {
		return err
	}
	for _, svcName := range targets {
		svc := project.Services[svcName]
		imgRef := strings.TrimSpace(svc.Image)
		if imgRef == "" || policy == "never" {
			continue
		}
		if oci.DigestHex(imgRef) != "" {
			continue
		}

		if policy == "missing" {
			lock, err := qdCtx.Store.Lock(false)
			if err != nil {
				return err
			}
			_, resErr := qdCtx.Store.ResolveLocalImage(qdCtx.Env["QUASIDOCK_REGISTRY"], imgRef)
			lock.Release()
			if resErr == nil {
				continue
			}
			if !errors.Is(resErr, store.ErrImageNotFound) {
				return resErr
			}
		}

		if err := pullServiceImage(qdCtx, imgRef, opts.Lazy, opts.Quiet); err != nil {
			if opts.IgnorePullFailures {
				qdCtx.Note("warning: failed to pull %s (%s): %v", svc.Name, imgRef, err)
				continue
			}
			return fmt.Errorf("pulling service %s (%s): %w", svc.Name, imgRef, err)
		}
	}
	return nil
}

// EnsureServiceImage resolves an image locally, building or pulling it as
// directed by pullPolicy ("", "missing", "always", "never", "build"),
// forceBuild, and noBuild.
func EnsureServiceImage(
	qdCtx *context.Context,
	project *types.Project,
	svc types.ServiceConfig,
	ext QuasidockExtension,
	pullPolicy string,
	forceBuild bool,
	noBuild bool,
) (store.Ref, oci.AppConfig, error) {
	policy := strings.ToLower(strings.TrimSpace(pullPolicy))
	if policy == "" {
		policy = strings.ToLower(strings.TrimSpace(svc.PullPolicy))
	}
	if policy == "" {
		policy = "missing"
	}
	switch policy {
	case "missing", "always", "never", "build":
	default:
		return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s: unsupported pull policy %q", svc.Name, policy)
	}

	buildable := isServiceBuildable(svc, ext)
	if forceBuild || policy == "build" {
		if !buildable {
			if policy == "build" {
				return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s sets pull_policy=build without build configuration", svc.Name)
			}
		} else {
			if noBuild {
				return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s requires build, which is disabled by --no-build", svc.Name)
			}
			if err := buildOneService(qdCtx, project, svc, ext, BuildOptions{}); err != nil {
				return store.Ref{}, oci.AppConfig{}, err
			}
		}
	}

	targetRef := effectiveImageRef(project.Name, svc)
	if policy == "always" && strings.TrimSpace(svc.Image) != "" {
		if err := pullServiceImage(qdCtx, targetRef, false, false); err != nil {
			return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s: %w", svc.Name, err)
		}
	}

	resolveLocal := func() (*store.Ref, error) {
		lock, err := qdCtx.Store.Lock(false)
		if err != nil {
			return nil, err
		}
		defer lock.Release()
		return qdCtx.Store.ResolveLocalImage(qdCtx.Env["QUASIDOCK_REGISTRY"], targetRef)
	}

	ref, err := resolveLocal()
	if errors.Is(err, store.ErrImageNotFound) {
		if buildable && !forceBuild && policy != "build" && policy != "always" {
			if noBuild {
				return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s image %q is missing and --no-build is set", svc.Name, targetRef)
			}
			if bErr := buildOneService(qdCtx, project, svc, ext, BuildOptions{}); bErr != nil {
				return store.Ref{}, oci.AppConfig{}, bErr
			}
			ref, err = resolveLocal()
		} else if strings.TrimSpace(svc.Image) != "" && policy == "missing" {
			if pErr := pullServiceImage(qdCtx, targetRef, false, false); pErr != nil {
				return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s: %w", svc.Name, pErr)
			}
			ref, err = resolveLocal()
		}
	}
	if err != nil {
		return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s image %q: %w", svc.Name, targetRef, err)
	}

	img, err := qdCtx.Store.ReadImage(ref.ID, ref.Manifest)
	if err != nil {
		return store.Ref{}, oci.AppConfig{}, fmt.Errorf("service %s image metadata: %w", svc.Name, err)
	}
	return *ref, img.Config, nil
}

func pullServiceImage(qdCtx *context.Context, imageRef string, isLazy, quiet bool) error {
	runCtx := qdCtx
	if quiet {
		cloned := *qdCtx
		cloned.Stderr = ioDiscardWriter{}
		runCtx = &cloned
	}

	lock, err := runCtx.Store.Lock(false)
	if err != nil {
		return err
	}
	defer lock.Release()

	var prepare func(*registry.Registry, oci.Descriptor) (bool, error)
	if isLazy {
		prepare = func(reg *registry.Registry, desc oci.Descriptor) (bool, error) {
			if !lazy.Eligible(desc) {
				return false, nil
			}
			kind, err := lazy.Prepare(runCtx.Store, reg, desc, runCtx.Verbose)
			return kind == lazy.PreparedLazy, err
		}
	}

	img, err := remote.FetchPrepared(runCtx.Store, runCtx.Env["QUASIDOCK_REGISTRY"], imageRef, runCtx.Verbose, prepare)
	if err != nil {
		return err
	}
	return lifecycle.Install(runCtx, img)
}

func selectServices(project *types.Project, selected []string) ([]string, error) {
	if project == nil {
		return nil, errors.New("compose project is required")
	}
	if len(selected) == 0 {
		out := make([]string, 0, len(project.Services))
		for name := range project.Services {
			out = append(out, name)
		}
		sort.Strings(out)
		return out, nil
	}
	seen := make(map[string]bool, len(selected))
	out := make([]string, 0, len(selected))
	for _, name := range selected {
		if _, ok := project.Services[name]; !ok {
			if _, disabled := project.DisabledServices[name]; disabled {
				return nil, fmt.Errorf("service %q is disabled by profiles", name)
			}
			return nil, fmt.Errorf("no such service: %q", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func deriveImageID(projectName, serviceName, targetTag string) string {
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
	fallback := strings.ToLower(projectName + "-" + serviceName)
	if oci.IsValidID(fallback) {
		return fallback
	}
	return "app"
}

func lookupCaseInsensitive(m map[string]string, key string) (string, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

type ioDiscardWriter struct{}

func (ioDiscardWriter) Write(p []byte) (int, error) { return len(p), nil }
