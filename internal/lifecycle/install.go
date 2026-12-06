package lifecycle

import (
	"sort"
	"strings"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
)

// Install deploys an image's layers and updates the app's ref.
func Install(ctx *context.Context, image *oci.Image) error {
	cfg := image.Config

	start := ctx.Now()
	for _, l := range image.Manifest.Layers {
		depPath, err := ctx.Store.DeployPath(l.Digest)
		if err != nil {
			return err
		}
		lockPath := store.LockPathFor(depPath)
		inUse, err := store.OpenLock(lockPath, false, true)
		if err != nil {
			return err
		}
		inUse.Release()

		if _, err := ctx.Store.Deploy(l); err != nil {
			return err
		}
	}
	ctx.Timed(start, "deploy")

	envReg := ""
	if ctx != nil && ctx.Env != nil {
		envReg = ctx.Env["QUASIDOCK_REGISTRY"]
	}
	name, err := store.ImageName(envReg, image.Source)
	if err != nil {
		name, err = store.ImageName(envReg, cfg.ID+":"+cfg.Version)
	}
	if err != nil {
		return err
	}
	names := []string{name}
	seenNames := map[string]bool{name: true}
	var displayTags []string
	for _, alias := range image.AliasTags {
		aliasName, err := store.ImageName(envReg, cfg.ID+":"+alias)
		if err != nil {
			return err
		}
		if !seenNames[aliasName] {
			seenNames[aliasName] = true
			names = append(names, aliasName)
		}
		displayTags = append(displayTags, alias)
	}
	for _, extra := range image.ExtraTags {
		extraName, err := store.ImageName(envReg, extra)
		if err != nil {
			return err
		}
		if !seenNames[extraName] {
			seenNames[extraName] = true
			names = append(names, extraName)
		}
		displayTags = append(displayTags, extra)
	}
	policy := store.DefaultAlways
	if image.KeepExistingDefault {
		policy = store.DefaultIfUnset
	}
	if err := ctx.Store.RegisterImageWithTags(store.Ref{
		ID:       cfg.ID,
		Version:  cfg.Version,
		Manifest: image.ManifestDigest,
		Source:   image.Source,
	}, names, policy); err != nil {
		return err
	}

	ctx.Note("installed %s %s\n  manifest %s", cfg.ID, cfg.Version, image.ManifestDigest)
	if len(displayTags) > 0 {
		ctx.Note("  tags     %s", strings.Join(displayTags, ", "))
	}
	for alias, r := range cfg.From {
		ctx.Note("  from     %s: %s %s", alias, r.ID, r.Version)
	}
	ownL := oci.OwnLayer(&image.Manifest)
	ctx.Note("  layer    %s (%d bytes)", ownL.Digest, ownL.Size)
	if cfg.Rootfs != "" {
		ctx.Note("  rootfs   %s", cfg.Rootfs)
	}

	if cfg.Build != nil {
		if cfg.Build.Network {
			ctx.Note("  warning: a build step used the network, so this image may not rebuild the same")
		}
		if len(cfg.Build.Host) > 0 {
			var hostTools []string
			for k := range cfg.Build.Host {
				hostTools = append(hostTools, k)
			}
			sort.Strings(hostTools)
			ctx.Note("  warning: built with the host's %s, so this image won't rebuild the same elsewhere", strings.Join(hostTools, ", "))
		}
	}

	if !image.Described {
		if cfg.Permissions.Services != nil {
			ctx.Note("  serves   %s", oci.DescribeServices(cfg.Permissions.Services))
		}
		ctx.Note("  permits  %s", oci.DescribePermissions(cfg.Permissions))
		access := oci.AccessInfoOf(cfg)
		if len(access.Uses) > 0 {
			ctx.Note("  uses     %s", oci.DescribeUses(access.Uses))
		}
		if len(cfg.Registry) > 0 {
			ctx.Note("  keeps    %s with its data", oci.DescribeRegistry(cfg.Registry))
		}
		if relaxed := oci.DescribeRelaxedConfig(cfg); relaxed != "" {
			ctx.Note("  relaxes  %s", relaxed)
		}
	}

	if _, err := grants.SettleUnlessRunning(ctx, cfg.ID); err != nil {
		ctx.Note("warning: what %s's earlier runs were granted stays until its next run ends, `quasidock repair` or `quasidock rmi`", cfg.ID)
	}
	return nil
}
