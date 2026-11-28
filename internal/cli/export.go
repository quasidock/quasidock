package cli

import (
	stdcontext "context"
	"errors"
	"os"
	"os/signal"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/containerexport"
	"github.com/quasidock/quasidock/internal/context"
)

const exportUsage = `usage: quasidock export [-o FILE|--output FILE] [-p|--pause[=true|false]] CONTAINER

Export app/, data/, and runtimes/runtime-<alias>/ as an uncompressed filesystem tar.
Options precede CONTAINER. Output defaults to stdout; -o - also selects stdout.
Mounted storage is excluded. Running containers pause only during data capture
(default true); --pause=false captures best effort. All app/runtime blobs must
be local. Archives have canonical permissions and zero timestamps; they contain
no launch configuration. Use image import with --config JSON, or commit/save
to transfer a runnable image with its configuration; load accepts OCI archives.`

type exportOptions struct {
	containerexport.Options
	output string
}

func bindExportFlags(fs *pflag.FlagSet, opts *exportOptions) {
	fs.StringVarP(&opts.output, "output", "o", "-", "Write to a file, instead of STDOUT")
	fs.BoolVarP(&opts.Pause, "pause", "p", true, "Pause the container during private-data capture")
}

func finalizeExportOptions(opts exportOptions, posArgs []string, dash int) (exportOptions, error) {
	if opts.output == "" || len(posArgs) != 1 || posArgs[0] == "" {
		return opts, errors.New(exportUsage)
	}
	if err := rejectDashArgs(posArgs, dash, false, exportUsage); err != nil {
		return opts, err
	}
	opts.Container = posArgs[0]
	return opts, nil
}

func parseExportOptions(args []string) (exportOptions, error) {
	var opts exportOptions
	fs := newFlagSet("export", false)
	bindExportFlags(fs, &opts)
	if err := parseFlagSet(fs, false, args); err != nil {
		return opts, err
	}
	return finalizeExportOptions(opts, fs.Args(), fs.ArgsLenAtDash())
}

func exportCommand(ctx *context.Context, args []string) (uint32, error) {
	opts, err := parseExportOptions(args)
	if err != nil {
		return 1, err
	}
	return runExport(ctx, opts)
}

func runExport(ctx *context.Context, opts exportOptions) (uint32, error) {
	cancel, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
	defer stop()
	streams := &copyStreams{ctx: cancel, out: ctx.Stdout}
	return runTransfer(cancel, streams, func() error {
		if opts.output != "-" {
			return containerexport.ExportFile(cancel, ctx, opts.Options, opts.output)
		}
		return containerexport.Export(cancel, ctx, opts.Options, streams)
	})
}

func newExportCmd(ctx *context.Context) *cobra.Command {
	var opts exportOptions
	cmd := &cobra.Command{
		Use:   "export [OPTIONS] CONTAINER",
		Short: "Export a container's filesystem as a tar archive",
		Long:  exportUsage,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeExportOptions(opts, args, cmd.ArgsLenAtDash())
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := runExport(ctx, finalized)
			return withCode(code, err)
		},
	}
	bindExportFlags(cmd.Flags(), &opts)
	setNonInterspersed(cmd)
	return cmd
}
