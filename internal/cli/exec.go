package cli

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/run"
)

func bindExecFlags(fs *pflag.FlagSet, ctx *context.Context, opts *run.ExecOptions, includeVerbose bool) {
	fs.BoolVarP(&opts.Detach, "detach", "d", false, "Detached mode: run command in the background")
	fs.BoolVarP(&opts.Interactive, "interactive", "i", false, "Keep STDIN open")
	fs.BoolVarP(&opts.TTY, "tty", "t", false, "Allocate a Windows pseudoconsole for this command")
	fs.VarP(newFuncValue("NAME[=VALUE]", func(val string) error {
		opts.Env = append(opts.Env, val)
		return nil
	}), "env", "e", "Set or inherit environment variables")
	fs.VarP(newFuncValue("USER", func(val string) error {
		if val == "" || strings.ContainsRune(val, 0) {
			return errors.New("--user needs a nonempty value without NUL")
		}
		opts.User = val
		return nil
	}), "user", "u", "Username or UID (format: <name|uid>[:<group|gid>])")
	fs.VarP(newFuncValue("DIR", func(val string) error {
		if val == "" {
			return errors.New("--workdir needs a nonempty directory")
		}
		opts.Workdir = val
		return nil
	}), "workdir", "w", "Working directory inside the container")
	if includeVerbose {
		fs.BoolVar(&ctx.Verbose, "verbose", false, "Print runtime diagnostics")
	}
}

func finalizeExecOptions(ctx *context.Context, opts run.ExecOptions, args []string) (run.ExecOptions, error) {
	if len(args) < 2 || args[0] == "" || args[1] == "" {
		return opts, errors.New("usage: quasidock exec [OPTIONS] CONTAINER COMMAND [ARG...]")
	}
	if ctx.Store != nil && ctx.Verbose {
		ctx.Store.Verbose = true
	}
	opts.Container, opts.Args = args[0], args[1:]
	return opts, nil
}

func parseExecOptions(ctx *context.Context, args []string) (run.ExecOptions, error) {
	var opts run.ExecOptions
	fs := newFlagSet("exec", false)
	bindExecFlags(fs, ctx, &opts, true)
	if err := parseFlagSet(fs, false, args); err != nil {
		return opts, err
	}
	return finalizeExecOptions(ctx, opts, fs.Args())
}

func newExecCmd(ctx *context.Context) *cobra.Command {
	var opts run.ExecOptions
	cmd := &cobra.Command{
		Use:   "exec [OPTIONS] CONTAINER COMMAND [ARG...]",
		Short: "Execute a command in a running container",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeExecOptions(ctx, opts, args)
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := run.Exec(ctx, finalized)
			return withCode(code, err)
		},
	}
	bindExecFlags(cmd.Flags(), ctx, &opts, false)
	setNonInterspersed(cmd)
	return cmd
}
