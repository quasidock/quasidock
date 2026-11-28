package cli

import (
	stdcontext "context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/imageimport"
)

const importUsage = `usage: quasidock image import --config FILE [-c INSTRUCTION...] [--force] FILE|- [REPOSITORY[:TAG]]

Import a Quasidock export tar (or gzip) containing app/, data/, and runtimes/.
--config requires app-config JSON, as emitted by image inspect's .Quasidock field.
-c/--change supports ENTRYPOINT, CMD, ENV, WORKDIR, and LABEL, in order.
Options precede input. - reads stdin; prefer a file in PowerShell for binary data.
An optional target adds a local alias; config id/version stay unchanged.
Conflicting aliases require --force. Existing app defaults remain selected.
Import works offline and prints the full manifest digest without launching an app.`

type importOptions struct {
	imageimport.Options
	input, config string
}

func bindImportFlags(fs *pflag.FlagSet, opts *importOptions) {
	fs.StringVar(&opts.config, "config", "", "App config JSON file")
	fs.BoolVar(&opts.Force, "force", false, "Replace a conflicting alias")
	fs.VarP(newFuncValue("INSTRUCTION", func(value string) error {
		opts.Changes = append(opts.Changes, value)
		return nil
	}), "change", "c", "Apply launch configuration instruction to the imported image")
}

func finalizeImportOptions(opts importOptions, args []string, dash int) (importOptions, error) {
	if opts.config == "" || opts.config == "-" || len(args) < 1 || len(args) > 2 {
		return opts, errors.New(importUsage)
	}
	if err := rejectDashArgs(args[:1], dash, true, importUsage); err != nil {
		return opts, err
	}
	opts.input = args[0]
	if len(args) == 2 {
		targetDash := -1
		if dash != -1 {
			targetDash = max(0, dash-1)
		}
		if err := rejectDashArgs(args[1:2], targetDash, false, importUsage+"; options precede input"); err != nil {
			return opts, err
		}
		opts.Target = args[1]
	}
	return opts, nil
}

func parseImportOptions(args []string) (importOptions, error) {
	var opts importOptions
	fs := newFlagSet("import", false)
	bindImportFlags(fs, &opts)
	if err := parseFlagSet(fs, false, args); err != nil {
		return opts, err
	}
	return finalizeImportOptions(opts, fs.Args(), fs.ArgsLenAtDash())
}

func runImageImport(ctx *context.Context, opts importOptions) (uint32, error) {
	config, err := os.Open(opts.config)
	if err != nil {
		return 1, err
	}
	defer func() { _ = config.Close() }()
	var src io.Reader = os.Stdin
	if opts.input != "-" {
		f, err := os.Open(opts.input)
		if err != nil {
			return 1, err
		}
		defer func() { _ = f.Close() }()
		src = f
		opts.Source, err = filepath.Abs(opts.input)
		if err != nil {
			return 1, err
		}
	}
	signals, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
	defer stop()
	cancel, interrupt := stdcontext.WithCancel(signals)
	defer interrupt()
	streams := &copyStreams{ctx: cancel, interrupt: interrupt, in: src, out: ctx.Stdout}
	if opts.input == "-" {
		restore, err := streams.prepareConsoleInput()
		if err != nil {
			return 1, err
		}
		defer restore()
	}
	var digest string
	code, err := runTransfer(cancel, streams, func() error {
		var err error
		digest, err = imageimport.Import(cancel, ctx, streams, config, opts.Options)
		return err
	})
	if code != 0 || err != nil {
		return code, err
	}
	_, err = fmt.Fprintln(ctx.Stdout, digest)
	return 0, err
}

func newImportCmd(ctx *context.Context) *cobra.Command {
	var opts importOptions
	cmd := &cobra.Command{
		Use:   "import --config FILE [OPTIONS] FILE|- [REPOSITORY[:TAG]]",
		Short: "Create an image from an export tar and app-config JSON",
		Long:  importUsage,
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeImportOptions(opts, args, cmd.ArgsLenAtDash())
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := runImageImport(ctx, finalized)
			return withCode(code, err)
		},
	}
	bindImportFlags(cmd.Flags(), &opts)
	setNonInterspersed(cmd)
	return cmd
}
