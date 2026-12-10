package cli

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/info"
	"github.com/quasidock/quasidock/internal/lazy"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/peek"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
)

type inspectedImage struct {
	Id           string
	RepoTags     []string
	RepoDigests  []string
	OS           string `json:"Os"`
	Architecture string
	Size         int64
	Config       struct {
		Labels     map[string]string
		UnsetEnv   []string `json:",omitempty"`
		User       string   `json:",omitempty"`
		WorkingDir string
		Entrypoint []string
		Cmd        []string
		Env        []string
	}
	Quasidock   oci.AppConfig
	Annotations map[string]string `json:",omitempty"`
	Source      string
	CachedAt    string `json:",omitempty"`
	Default     bool
	Lazy        *string `json:"Lazy,omitempty"`
}

func inspectImage(ctx *context.Context, idx *store.ImageIndex, ref store.Ref) (inspectedImage, error) {
	out := inspectedImage{Id: ref.Manifest, OS: "windows", Architecture: "amd64", RepoTags: []string{}, RepoDigests: []string{}}
	img, err := ctx.Store.ReadImage(ref.ID, ref.Manifest)
	if err != nil {
		return out, err
	}
	out.Quasidock = img.Config
	out.Annotations = img.Manifest.Annotations
	out.Config.Labels = img.Config.Labels
	out.Config.UnsetEnv = img.Config.UnsetEnv
	out.Source = ref.Source
	out.CachedAt = ref.CachedAt
	out.Default = idx.Defaults[strings.ToLower(ref.ID)] == ref.Manifest
	out.Config.Entrypoint = append([]string(nil), img.Config.Entrypoint...)
	out.Config.Cmd = append([]string(nil), img.Config.Cmd...)
	out.Config.User = img.Config.User
	out.Config.WorkingDir = img.Config.Workdir
	out.Config.Env = []string{}
	for k, v := range img.Config.Env {
		out.Config.Env = append(out.Config.Env, k+"="+v)
	}
	sort.Strings(out.Config.Env)
	out.Size = imageManifestSize(&img.Manifest)
	seen := map[string]bool{}
	for _, repository := range ref.Repositories {
		d := repository + "@" + ref.Manifest
		out.RepoDigests = append(out.RepoDigests, d)
		seen[d] = true
	}
	for name, digest := range idx.Names {
		if digest != ref.Manifest {
			continue
		}
		r, err := registry.ParseReference(name)
		if err != nil {
			return out, err
		}
		if r.Digest == "" {
			out.RepoTags = append(out.RepoTags, name)
		}
		d := r.Host + "/" + r.Repository + "@" + digest
		if !seen[d] {
			out.RepoDigests = append(out.RepoDigests, d)
			seen[d] = true
		}
	}
	sort.Strings(out.RepoTags)
	sort.Strings(out.RepoDigests)
	out.Lazy = lazy.Describe(ctx.Store, img.Manifest)
	return out, nil
}

func imageManifestSize(manifest *oci.Manifest) int64 {
	size := manifest.Config.Size
	seen := map[string]bool{}
	for _, layer := range manifest.Layers {
		if !seen[layer.Digest] {
			size += layer.Size
			seen[layer.Digest] = true
		}
	}
	return size
}

func imageInspect(ctx *context.Context, args []string) error {
	fs := newFlagSet("image inspect", true)
	var format string
	bindInspectFlags(fs, &format)
	if err := parseFlagSet(fs, true, args); err != nil {
		return err
	}
	names := fs.Args()
	if len(names) == 0 {
		return errors.New("usage: quasidock image inspect [-f TEMPLATE] IMAGE [IMAGE...]")
	}
	return runImageInspect(ctx, format, names)
}

func runImageInspect(ctx *context.Context, format string, names []string) error {
	idx, err := ctx.Store.ImageCatalog()
	if err != nil {
		return err
	}
	items := make([]any, 0, len(names))
	for _, name := range names {
		ref, err := idx.ResolveForStore(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], name)
		if err != nil {
			return err
		}
		out, err := inspectImage(ctx, idx, *ref)
		if err != nil {
			return err
		}
		items = append(items, out)
	}
	return renderInspect(ctx.Stdout, format, items)
}

func newImageInspectCmd(ctx *context.Context) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "inspect [-f TEMPLATE] IMAGE [IMAGE...]",
		Short: "Display detailed information on one or more images",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			return runImageInspect(ctx, format, args)
		},
	}
	bindInspectFlags(cmd.Flags(), &format)
	return cmd
}

func newInspectCmd(ctx *context.Context) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "inspect [-f TEMPLATE] NAME|ID [NAME|ID...]",
		Short: "Return low-level information on Quasidock containers or images",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			idx, err := ctx.Store.ImageCatalog()
			if err != nil {
				return err
			}
			items := make([]any, 0, len(args))
			for _, name := range args {
				rec, cerr := ctx.Store.ResolveContainer(name)
				if cerr == nil {
					items = append(items, rec)
					continue
				}
				if !errors.Is(cerr, store.ErrContainerNotFound) {
					return cerr
				}
				ref, ierr := idx.ResolveForStore(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], name)
				if ierr != nil {
					return fmt.Errorf("no such container or image %q", name)
				}
				out, err := inspectImage(ctx, idx, *ref)
				if err != nil {
					return err
				}
				items = append(items, out)
			}
			return renderInspect(ctx.Stdout, format, items)
		},
	}
	bindInspectFlags(cmd.Flags(), &format)
	return cmd
}

func pullImage(ctx *context.Context, image string, isLazy bool) (*oci.Image, error) {
	var prepare func(*registry.Registry, oci.Descriptor) (bool, error)
	if isLazy {
		prepare = func(reg *registry.Registry, desc oci.Descriptor) (bool, error) {
			if !lazy.Eligible(desc) {
				return false, nil
			}
			kind, err := lazy.Prepare(ctx.Store, reg, desc, ctx.Verbose)
			return kind == lazy.PreparedLazy, err
		}
	}
	img, err := remote.FetchPrepared(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], image, ctx.Verbose, prepare)
	if err != nil {
		return nil, err
	}
	if err := lifecycle.Install(ctx, img); err != nil {
		return nil, err
	}
	return img, nil
}

func runImage(ctx *context.Context, opts run.Options) (uint32, error) {
	ref, err := selectContainerImage(ctx, opts)
	if err != nil {
		return 1, err
	}
	opts.Image = ref
	return run.Run(ctx, opts)
}

func selectContainerImage(ctx *context.Context, opts run.Options) (*store.Ref, error) {
	// Exclude GC while selecting or filling the cache. Run and Create reacquire
	// this lock and recheck the selected digest before creating the record.
	lock, err := ctx.Store.Lock(false)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	ref, err := ctx.Store.ResolveLocalImage(ctx.Env["QUASIDOCK_REGISTRY"], opts.ID)
	missing := errors.Is(err, store.ErrImageNotFound)
	if err != nil && !missing {
		return nil, err
	}
	if opts.Pull == "always" || missing && opts.Pull != "never" {
		if oci.DigestHex(opts.ID) != "" {
			return nil, errors.New("pull needs a repository reference; a manifest ID is a local selector")
		}
		img, err := pullImage(ctx, opts.ID, false)
		if err != nil {
			return nil, err
		}
		ref = &store.Ref{ID: img.Config.ID, Version: img.Config.Version, Manifest: img.ManifestDigest, Source: img.Source}
	} else if err != nil {
		return nil, err
	}
	return ref, nil
}

func imageRemove(ctx *context.Context, args []string) error {
	var failures []error
	for _, arg := range args {
		ref, last, err := ctx.Store.RemoveImage(ctx.Env["QUASIDOCK_REGISTRY"], arg)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if last {
			if err := lifecycle.CleanRemovedApp(ctx, ref.ID); err != nil {
				failures = append(failures, err)
			}
		}
		if _, err := lazy.Prune(ctx.Store, ""); err != nil {
			failures = append(failures, err)
		}
		if _, err := ctx.Store.DeleteUnusedDeployments(ref.Manifest); err != nil {
			failures = append(failures, err)
		}
		fmt.Fprintln(ctx.Stdout, "Removed:", arg)
	}
	return errors.Join(failures...)
}

func newImageRemoveCmd(ctx *context.Context, use string, aliases []string) *cobra.Command {
	return &cobra.Command{
		Use:     use + " IMAGE [IMAGE...]",
		Aliases: aliases,
		Short:   "Remove one or more images (application data is removed with prune --data)",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(true)
			if err != nil {
				return err
			}
			defer lock.Release()
			return imageRemove(ctx, args)
		},
	}
}

func newPullCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pull [--lazy] IMAGE",
		Short: "Download an image from a registry",
		Args:  cobra.ExactArgs(1),
	}
	opts := bindPullFlags(cmd.Flags())
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := rejectDashArgs(args, cmd.ArgsLenAtDash(), false, "usage: quasidock pull [--lazy] <image>"); err != nil {
			return err
		}
		if err := openCommandStore(ctx); err != nil {
			return err
		}
		lock, err := ctx.Store.Lock(false)
		if err != nil {
			return err
		}
		defer lock.Release()
		_, err = pullImage(ctx, args[0], opts.Lazy)
		return err
	}
	return cmd
}

func newTagCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "tag SOURCE TARGET",
		Short: "Create a tag TARGET that refers to SOURCE",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			return ctx.Store.TagImage(ctx.Env["QUASIDOCK_REGISTRY"], args[0], args[1])
		},
	}
}

func newPushCmd(ctx *context.Context) *cobra.Command {
	var opts remote.PushOptions
	var makeCatalog bool
	cmd := &cobra.Command{
		Use:   "push [--sources] IMAGE",
		Short: "Upload an image or catalog to a registry",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !makeCatalog && len(args) != 1 {
				return errors.New("usage: quasidock push [--sources] IMAGE; to publish elsewhere, tag SOURCE TARGET then push TARGET")
			}
			if makeCatalog && opts.Sources {
				return errors.New("usage: quasidock push [--sources] IMAGE; to publish elsewhere, tag SOURCE TARGET then push TARGET")
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			if makeCatalog {
				return catalog.Push(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], args, ctx.Verbose)
			}
			return remote.Push(ctx, args[0], opts)
		},
	}
	cmd.Flags().BoolVar(&opts.Sources, "sources", false, "Upload reproducible build sources along with the image")
	cmd.Flags().BoolVar(&makeCatalog, "catalog", false, "Publish the default registry's catalog for the given app IDs")
	return cmd
}

func newImageCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "image",
		Short: "Manage images",
		Args:  cobra.NoArgs,
		RunE:  missingSubcommandRunE,
	}
	cmd.AddCommand(
		newImageListCmd(ctx, "ls", []string{"list"}),
		newImageInspectCmd(ctx),
		newHistoryCmd(ctx),
		newPullCmd(ctx),
		newTagCmd(ctx),
		newPushCmd(ctx),
		newSaveCmd(ctx),
		newLoadCmd(ctx),
		newImportCmd(ctx),
		newImageRemoveCmd(ctx, "rm", []string{"remove"}),
		newImagePruneCmd(ctx),
		&cobra.Command{
			Use:   "info IMAGE",
			Short: "Describe an image in a registry",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(false)
				if err != nil {
					return err
				}
				defer lock.Release()
				return info.PrintInfo(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], args[0], ctx.Verbose, ctx.Stdout)
			},
		},
		&cobra.Command{
			Use:   "files IMAGE",
			Short: "List a remote eStargz image's files",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(false)
				if err != nil {
					return err
				}
				defer lock.Release()
				return peek.List(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], args[0], ctx.Verbose, ctx.Stdout)
			},
		},
		&cobra.Command{
			Use:   "cat IMAGE PATH",
			Short: "Read a remote eStargz image's file",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(false)
				if err != nil {
					return err
				}
				defer lock.Release()
				return peek.Cat(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], args[0], args[1], ctx.Verbose, ctx.Stdout)
			},
		},
	)
	return cmd
}

func imageCommand(ctx *context.Context, args []string) (uint32, error) {
	imgCmd := newImageCmd(ctx)
	if ctx.Stdout != nil {
		imgCmd.SetOut(ctx.Stdout)
	}
	if ctx.Stderr != nil {
		imgCmd.SetErr(ctx.Stderr)
	}
	imgCmd.SilenceErrors = true
	imgCmd.SilenceUsage = true
	return executeCobra(imgCmd, args)
}
