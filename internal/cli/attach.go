package cli

import (
	"errors"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/run"
)

type startOptions struct {
	targets             []string
	attach, interactive bool
	stream              run.AttachOptions
}

func bindStreamFlags(fs *pflag.FlagSet, ctx *context.Context, opts *startOptions, detachKeys *string, start, includeVerbose bool) {
	if start {
		fs.BoolVarP(&opts.attach, "attach", "a", false, "Attach STDOUT/STDERR and forward signals")
		fs.BoolVarP(&opts.interactive, "interactive", "i", false, "Attach container's STDIN")
	} else {
		fs.BoolVar(&opts.stream.NoStdin, "no-stdin", false, "Do not attach STDIN")
	}
	fs.BoolVar(&opts.stream.SigProxy, "sig-proxy", true, "Proxy all received signals to the process")
	fs.Var(newFuncValue("KEYS", func(val string) error {
		if err := run.ValidateDetachKeys(val); err != nil {
			return err
		}
		*detachKeys = val
		return nil
	}), "detach-keys", "Override the key sequence for detaching a container")
	if includeVerbose {
		fs.BoolVar(&ctx.Verbose, "verbose", false, "Print runtime diagnostics")
	}
}

func finalizeStreamOptions(fs *pflag.FlagSet, ctx *context.Context, opts startOptions, detachKeys string, targets []string, start bool) (startOptions, error) {
	if fs.Changed("detach-keys") {
		v := detachKeys
		opts.stream.DetachKeys = &v
	}
	if ctx.Store != nil && ctx.Verbose {
		ctx.Store.Verbose = true
	}
	opts.targets = targets
	if len(opts.targets) == 0 {
		return opts, errors.New("a container name or ID is required")
	}
	if err := rejectDashArgs(opts.targets, fs.ArgsLenAtDash(), false, "a container name or ID cannot be empty or start with '-'"); err != nil {
		return opts, err
	}
	streamFlag := fs.Changed("sig-proxy") || fs.Changed("detach-keys")
	if !start || opts.attach || opts.interactive {
		if len(opts.targets) != 1 {
			return opts, errors.New("attachment requires exactly one container")
		}
		opts.stream.Container = opts.targets[0]
		if start {
			opts.stream.NoStdin = !opts.interactive
		}
	} else if streamFlag {
		return opts, errors.New("--detach-keys and --sig-proxy require start -a or -i")
	}
	return opts, nil
}

func parseStreamOptions(ctx *context.Context, args []string, start bool) (startOptions, error) {
	opts := startOptions{stream: run.AttachOptions{SigProxy: true}}
	var detachKeys string
	name := "attach"
	if start {
		name = "start"
	}
	fs := newFlagSet(name, true)
	bindStreamFlags(fs, ctx, &opts, &detachKeys, start, true)
	if err := parseFlagSet(fs, true, args); err != nil {
		return opts, err
	}
	return finalizeStreamOptions(fs, ctx, opts, detachKeys, fs.Args(), start)
}

func newAttachCmd(ctx *context.Context) *cobra.Command {
	opts := startOptions{stream: run.AttachOptions{SigProxy: true}}
	var detachKeys string
	cmd := &cobra.Command{
		Use:   "attach [OPTIONS] CONTAINER",
		Short: "Attach local standard input, output, and error streams to a running container",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeStreamOptions(cmd.Flags(), ctx, opts, detachKeys, args, false)
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := run.Attach(ctx, finalized.stream)
			return withCode(code, err)
		},
	}
	bindStreamFlags(cmd.Flags(), ctx, &opts, &detachKeys, false, false)
	return cmd
}

func newStartCmd(ctx *context.Context) *cobra.Command {
	opts := startOptions{stream: run.AttachOptions{SigProxy: true}}
	var detachKeys string
	cmd := &cobra.Command{
		Use:   "start [OPTIONS] CONTAINER [CONTAINER...]",
		Short: "Start one or more stopped containers",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeStreamOptions(cmd.Flags(), ctx, opts, detachKeys, args, true)
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			if finalized.attach || finalized.interactive {
				code, err := run.StartAttached(ctx, finalized.stream)
				return withCode(code, err)
			}
			code, err := executeContainerLifecycle(ctx, "start", nil, run.SignalKILL, finalized.targets)
			return withCode(code, err)
		},
	}
	bindStreamFlags(cmd.Flags(), ctx, &opts, &detachKeys, true, false)
	return cmd
}
