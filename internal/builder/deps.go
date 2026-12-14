package builder

import (
	"fmt"
	"strings"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/lazy"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/remote"
)

type DependencyKind string

const (
	DependencyRuntime DependencyKind = "runtime"
	DependencySDK     DependencyKind = "sdk"
	DependencySource  DependencyKind = "source"
)

type Dependency struct {
	Alias          string
	ManifestDigest string
	Manifest       oci.Manifest
	Config         oci.AppConfig
}

func (d *Dependency) Layer() oci.Descriptor {
	return oci.OwnLayer(&d.Manifest)
}

func (d *Dependency) Runtime() oci.Runtime {
	return oci.Runtime{
		ID:      d.Config.ID,
		Version: d.Config.Version,
		Image:   d.ManifestDigest,
		Layer:   d.Layer().Digest,
		Path:    d.Config.Path,
		Env:     d.Config.Env,
		Uses:    d.Config.Permissions.Uses,
	}
}

var depFlights singleFlight

func ResolveDependency(ctx *context.Context, recipePath string, kind DependencyKind, alias, reference string) (*Dependency, error) {
	envRegistry := ""
	if ctx != nil && ctx.Env != nil {
		envRegistry = ctx.Env["QUASIDOCK_REGISTRY"]
	}

	target, err := remote.ResolveForStore(ctx.Store, envRegistry, reference)
	if err != nil {
		return nil, fmt.Errorf("%s: %s %s: %q isn't an app id or an image reference: %w", recipePath, kind, alias, reference, err)
	}

	if target.Ref.Digest == "" {
		return nil, failUnpinned(ctx, recipePath, kind, alias, reference, target)
	}
	digest := target.Ref.Digest

	var manifest oci.Manifest
	var config oci.AppConfig

	usable, err := ctx.Store.ReadUsableImage(digest)
	if err == nil && usable != nil {
		_ = lazy.EnsureServed(ctx.Store, usable.Manifest.Layers, ctx.Verbose)
		manifest = usable.Manifest
		config = usable.Config
	} else {
		flightKey := strings.ToLower(ctx.Store.Root) + "\x00" + envRegistry + "\x00" + digest
		if _, err := depFlights.Do(flightKey, func() (string, error) {
			if cached, readErr := ctx.Store.ReadUsableImage(digest); readErr == nil && cached != nil {
				_ = lazy.EnsureServed(ctx.Store, cached.Manifest.Layers, ctx.Verbose)
				return "", nil
			}
			fetched, fetchErr := remote.Fetch(ctx.Store, envRegistry, reference, ctx.Verbose)
			if fetchErr != nil {
				return "", fetchErr
			}
			if fetched.ManifestDigest != digest {
				atIdx := strings.IndexByte(reference, '@')
				refPrefix := reference
				if atIdx >= 0 {
					refPrefix = reference[:atIdx]
				}
				return "", fmt.Errorf("%s: %s %s: %s is a multi-platform index; pin its image for windows/amd64:\n  %q@%s",
					recipePath, kind, alias, digest, refPrefix, fetched.ManifestDigest)
			}
			return "", nil
		}); err != nil {
			return nil, err
		}
		usable, err := ctx.Store.ReadUsableImage(digest)
		if err != nil || usable == nil {
			return nil, fmt.Errorf("%s: %s %s: image %s missing after pull: %w", recipePath, kind, alias, digest, err)
		}
		_ = lazy.EnsureServed(ctx.Store, usable.Manifest.Layers, ctx.Verbose)
		manifest = usable.Manifest
		config = usable.Config
	}

	if target.AppID != nil && !strings.EqualFold(*target.AppID, config.ID) {
		return nil, fmt.Errorf("%s: %s %s: %s is %s, not %s", recipePath, kind, alias, digest, config.ID, *target.AppID)
	}
	if config.IsCommitted(&manifest) {
		return nil, fmt.Errorf("%s: %s %s: committed images with private data are not supported as recipe dependencies", recipePath, kind, alias)
	}
	if kind == DependencyRuntime && config.Rootfs != "" {
		return nil, fmt.Errorf("%s: %s %s is a rootfs image (%s), which cannot be used in \"from\" yet; reference it with a stage \"image\" source", recipePath, kind, alias, config.Rootfs)
	}
	if kind == DependencyRuntime && len(config.From) > 0 {
		return nil, fmt.Errorf("%s: %s %s is %s, which has base images of its own; quasidock doesn't support that", recipePath, kind, alias, config.ID)
	}

	_ = ctx.Store.MarkBuildImage(digest)
	return &Dependency{
		Alias:          alias,
		ManifestDigest: digest,
		Manifest:       manifest,
		Config:         config,
	}, nil
}

func failUnpinned(ctx *context.Context, recipePath string, kind DependencyKind, alias, reference string, target remote.Target) error {
	envRegistry := ""
	if ctx != nil && ctx.Env != nil {
		envRegistry = ctx.Env["QUASIDOCK_REGISTRY"]
	}

	digest := ""
	if target.AppID != nil {
		if ref, err := ctx.Store.ReadRef(*target.AppID); err == nil && ref != nil {
			if target.Ref.Tag == "" || target.Ref.Tag == ref.Version {
				digest = ref.Manifest
			}
		}
	}
	if digest == "" {
		info, err := remote.FetchInfo(ctx.Store, envRegistry, reference, false)
		if err == nil && info.ManifestDigest != "" {
			digest = info.ManifestDigest
		}
	}

	key := string(alias)
	if kind == DependencySource {
		key = "image"
	}
	if digest == "" {
		return fmt.Errorf("%s: %s %s %q must be pinned with \"@sha256:...\", and quasidock can't find the digest: build or pull the image first", recipePath, kind, alias, reference)
	}
	return fmt.Errorf("%s: %s %s isn't pinned to a digest. Pin it with:\n  %q: %q", recipePath, kind, alias, key, reference+"@"+digest)
}
