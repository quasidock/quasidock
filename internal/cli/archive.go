package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/imagearchive"
)

const (
	saveUsage = "usage: quasidock save [-o FILE|--output FILE] IMAGE [IMAGE...]"
	loadUsage = "usage: quasidock load [-i FILE|--input FILE] [-q|--quiet] [--force]"
)

type saveOptions struct {
	output string
	images []string
}

type loadOptions struct {
	input string
	quiet bool
	force bool
}

func bindSaveFlags(fs *pflag.FlagSet, opts *saveOptions) {
	fs.StringVarP(&opts.output, "output", "o", "-", "Write to a file, instead of STDOUT")
}

func finalizeSaveOptions(opts saveOptions, images []string, dash int) (saveOptions, error) {
	opts.images = images
	if opts.output == "" || len(opts.images) == 0 {
		return opts, errors.New(saveUsage)
	}
	if err := rejectDashArgs(opts.images, dash, false, saveUsage+"; options precede IMAGE"); err != nil {
		return opts, err
	}
	return opts, nil
}

func parseSaveOptions(args []string) (saveOptions, error) {
	var opts saveOptions
	fs := newFlagSet("save", false)
	bindSaveFlags(fs, &opts)
	if err := parseFlagSet(fs, false, args); err != nil {
		return opts, err
	}
	return finalizeSaveOptions(opts, fs.Args(), fs.ArgsLenAtDash())
}

func bindLoadFlags(fs *pflag.FlagSet, opts *loadOptions) {
	fs.StringVarP(&opts.input, "input", "i", "-", "Read from tar archive file, instead of STDIN")
	fs.BoolVarP(&opts.quiet, "quiet", "q", false, "Suppress the load output")
	fs.BoolVar(&opts.force, "force", false, "Replace conflicting local image names")
}

func finalizeLoadOptions(opts loadOptions, posArgs []string) (loadOptions, error) {
	if opts.input == "" || len(posArgs) != 0 {
		return opts, errors.New(loadUsage)
	}
	return opts, nil
}

func parseLoadOptions(args []string) (loadOptions, error) {
	var opts loadOptions
	fs := newFlagSet("load", true)
	bindLoadFlags(fs, &opts)
	if err := parseFlagSet(fs, true, args); err != nil {
		return opts, err
	}
	return finalizeLoadOptions(opts, fs.Args())
}

func imageSave(ctx *context.Context, args []string) error {
	opts, err := parseSaveOptions(args)
	if errors.Is(err, pflag.ErrHelp) {
		_, err = fmt.Fprintln(ctx.Stdout, saveUsage)
		return err
	}
	if err != nil {
		return err
	}
	return runImageSave(ctx, opts)
}

func runImageSave(ctx *context.Context, opts saveOptions) error {
	if opts.output == "-" {
		return imagearchive.Save(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], opts.images, ctx.Stdout)
	}
	// A sibling temporary file permits replacing the output only after every
	// blob and the complete tar stream have been successfully written.
	f, err := os.CreateTemp(filepath.Dir(opts.output), ".quasidock-save-*.tar")
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	if err := imagearchive.Save(ctx.Store, ctx.Env["QUASIDOCK_REGISTRY"], opts.images, f); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), opts.output)
}

func imageLoad(ctx *context.Context, args []string) error {
	opts, err := parseLoadOptions(args)
	if errors.Is(err, pflag.ErrHelp) {
		_, err = fmt.Fprintln(ctx.Stdout, loadUsage)
		return err
	}
	if err != nil {
		return err
	}
	return runImageLoad(ctx, opts)
}

func runImageLoad(ctx *context.Context, opts loadOptions) error {
	var src io.Reader = os.Stdin
	if opts.input != "-" {
		f, err := os.Open(opts.input)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		src = f
	}
	images, err := imagearchive.Load(ctx.Store, src, imagearchive.LoadOptions{Force: opts.force})
	if err != nil {
		return err
	}
	if opts.quiet {
		return nil
	}
	var lines []string
	for _, image := range images {
		if len(image.Names) == 0 {
			lines = append(lines, "Loaded image ID: "+image.Digest)
		} else {
			for _, name := range image.Names {
				lines = append(lines, "Loaded image: "+name)
			}
		}
	}
	sort.Strings(lines)
	for _, line := range lines {
		if _, err := fmt.Fprintln(ctx.Stdout, line); err != nil {
			return err
		}
	}
	return nil
}

func newSaveCmd(ctx *context.Context) *cobra.Command {
	var opts saveOptions
	cmd := &cobra.Command{
		Use:   "save [OPTIONS] IMAGE [IMAGE...]",
		Short: "Save one or more images to a tar archive (streamed to STDOUT by default)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeSaveOptions(opts, args, cmd.ArgsLenAtDash())
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			return runImageSave(ctx, finalized)
		},
	}
	bindSaveFlags(cmd.Flags(), &opts)
	setNonInterspersed(cmd)
	return cmd
}

func newLoadCmd(ctx *context.Context) *cobra.Command {
	var opts loadOptions
	cmd := &cobra.Command{
		Use:   "load [OPTIONS]",
		Short: "Load an image from a tar archive or STDIN",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeLoadOptions(opts, args)
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			return runImageLoad(ctx, finalized)
		},
	}
	bindLoadFlags(cmd.Flags(), &opts)
	return cmd
}
