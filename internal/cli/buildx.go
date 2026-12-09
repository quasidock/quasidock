package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/buildx"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/version"
)

func newBuildxCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "buildx",
		Short: "Extended build capabilities with Buildx",
		Args:  cobra.NoArgs,
		RunE:  missingSubcommandRunE,
	}
	cmd.AddCommand(
		newUnifiedBuildCmd(ctx, "build", []string{"b"}),
		newBuildxBakeCmd(ctx),
		newBuildxVersionCmd(),
	)
	return cmd
}

func newUnifiedBuildCmd(ctx *context.Context, use string, aliases []string) *cobra.Command {
	var (
		req       buildx.BuildRequest
		buildArgs []string
	)
	cmd := &cobra.Command{
		Use:     use + " [OPTIONS] [PATH | RECIPE.JSON]",
		Aliases: aliases,
		Short:   "Build an image from a recipe or Dockerfile",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			parsedArgs, err := parseCLIBuildArgs(buildArgs, ctx.Env)
			if err != nil {
				return err
			}
			req.BuildArgs = parsedArgs
			req.Stdin = cmd.InOrStdin()
			if len(args) == 1 {
				req.PositionalPath = args[0]
			}
			_, err = buildx.RunBuild(ctx, req)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVarP(&req.File, "file", "f", "", "Name of the Dockerfile or recipe (use '-' for stdin)")
	flags.StringArrayVarP(&req.Tags, "tag", "t", nil, "Name and optionally a tag in 'name:tag' format")
	flags.StringVar(&req.Target, "target", "", "Set the target build stage to build")
	flags.StringArrayVar(&buildArgs, "build-arg", nil, "Set build-time variables (KEY[=VALUE])")
	flags.StringArrayVar(&req.BuildContexts, "build-context", nil, "Additional build contexts (name=path|docker-image://...)")
	flags.BoolVar(&req.NoCache, "no-cache", false, "Do not use cache when building the image")
	flags.BoolVar(&req.Pull, "pull", false, "Always attempt to pull all referenced images")
	flags.StringArrayVar(&req.Platforms, "platform", nil, "Set target platform for build (windows/amd64)")
	flags.StringArrayVarP(&req.Outputs, "output", "o", nil, "Output destination (format: type=local,dest=path)")
	flags.BoolVar(&req.Load, "load", false, "Shorthand for --output=type=docker")
	flags.BoolVar(&req.Push, "push", false, "Shorthand for --output=type=image,push=true")
	flags.StringArrayVar(&req.Labels, "label", nil, "Set metadata for an image (KEY[=VALUE])")
	flags.StringArrayVar(&req.Annotations, "annotation", nil, "Add annotation to the image")
	flags.StringArrayVar(&req.Secrets, "secret", nil, "Secret to expose to the build (id=...,src=...|env=...)")
	flags.StringArrayVar(&req.CacheFrom, "cache-from", nil, "External cache sources (type=local|registry,...)")
	flags.StringArrayVar(&req.CacheTo, "cache-to", nil, "Cache export destinations (type=local|registry,...)")
	flags.StringVar(&req.IIDFile, "iidfile", "", "Write the image ID to the file")
	flags.StringVar(&req.MetadataFile, "metadata-file", "", "Write build result metadata to the file")
	flags.StringVar(&req.Progress, "progress", "auto", "Set type of progress output (auto, plain, tty, quiet, rawjson)")
	flags.BoolVarP(&req.Quiet, "quiet", "q", false, "Suppress the build output and print image ID on success")
	flags.StringVar(&req.ImageID, "id", "", "Override the resulting Quasidock image ID")
	flags.BoolVar(&req.KeepBuildDir, "keep-build-dir", false, "Retain temporary build directories")
	flags.BoolVar(&req.Rebuild, "rebuild", false, "Ignore cached build outputs")
	flags.BoolVar(&req.Clean, "clean", false, "Clean incremental work directories before building")
	return cmd
}

func newBuildxBakeCmd(ctx *context.Context) *cobra.Command {
	var opts buildx.BakeOptions
	cmd := &cobra.Command{
		Use:     "bake [OPTIONS] [TARGET...]",
		Aliases: []string{"f"},
		Short:   "Build from a file",
		Args:    cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			runCtx := ctx
			if !opts.Print {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
			} else {
				cp := *ctx
				if cp.Stdout == nil {
					cp.Stdout = cmd.OutOrStdout()
				}
				runCtx = &cp
			}
			opts.Targets = args
			opts.Stdin = cmd.InOrStdin()
			_, err := buildx.RunBake(runCtx, opts)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringArrayVarP(&opts.Files, "file", "f", nil, "Build definition file")
	flags.StringArrayVar(&opts.Overrides, "set", nil, "Override target value (e.g., targetpattern.key=value)")
	flags.BoolVar(&opts.Print, "print", false, "Print the options without building")
	flags.BoolVar(&opts.Load, "load", false, "Shorthand for --set=*.output=type=docker")
	flags.BoolVar(&opts.Push, "push", false, "Shorthand for --set=*.output=type=image,push=true")
	flags.BoolVar(&opts.NoCache, "no-cache", false, "Do not use cache when building the image")
	flags.BoolVar(&opts.Pull, "pull", false, "Always attempt to pull all referenced images")
	flags.StringVar(&opts.MetadataFile, "metadata-file", "", "Write build result metadata to the file")
	flags.StringVar(&opts.Progress, "progress", "auto", "Set type of progress output (auto, plain, tty, quiet, rawjson)")
	return cmd
}

func newBuildxVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Show buildx version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "quasidock buildx %s (%s)\n", version.Version, dockerfile.DefaultPlatform)
			return err
		},
	}
}

func parseCLIBuildArgs(raw []string, env map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		k, v, hasEq := strings.Cut(entry, "=")
		if k == "" {
			return nil, fmt.Errorf("invalid --build-arg %q: empty key", entry)
		}
		if hasEq {
			out[k] = v
			continue
		}
		if env != nil {
			if inherited, ok := env[k]; ok {
				out[k] = inherited
			}
		}
	}
	return out, nil
}
