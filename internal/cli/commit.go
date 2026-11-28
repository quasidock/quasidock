package cli

import (
	stdcontext "context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/commit"
	"github.com/quasidock/quasidock/internal/context"
)

const commitUsage = "usage: quasidock commit [--pause=false] [-a AUTHOR] [-m MESSAGE] [-c INSTRUCTION] CONTAINER [REPOSITORY[:TAG]]"

func bindCommitFlags(fs *pflag.FlagSet, opts *commit.Options) {
	fs.BoolVarP(&opts.Pause, "pause", "p", true, "Pause container during commit")
	fs.StringVarP(&opts.Author, "author", "a", "", "Author (e.g., \"Name <email>\")")
	fs.StringVarP(&opts.Message, "message", "m", "", "Commit message")
	fs.VarP(newFuncValue("INSTRUCTION", func(val string) error {
		opts.Changes = append(opts.Changes, val)
		return nil
	}), "change", "c", "Apply launch configuration instruction (CMD, ENTRYPOINT, ENV, WORKDIR, LABEL)")
}

func finalizeCommitOptions(opts commit.Options, posArgs []string, dash int) (commit.Options, error) {
	if len(posArgs) < 1 || len(posArgs) > 2 || posArgs[0] == "" {
		return opts, errors.New(commitUsage)
	}
	if err := rejectDashArgs(posArgs, dash, false, "commit options precede CONTAINER"); err != nil {
		return opts, err
	}
	opts.Container = posArgs[0]
	if len(posArgs) == 2 {
		opts.Target = posArgs[1]
	}
	return opts, nil
}

func parseCommitOptions(args []string) (commit.Options, error) {
	opts := commit.Options{Pause: true}
	fs := newFlagSet("commit", false)
	bindCommitFlags(fs, &opts)
	if err := parseFlagSet(fs, false, args); err != nil {
		return opts, err
	}
	return finalizeCommitOptions(opts, fs.Args(), fs.ArgsLenAtDash())
}

func runCommit(ctx *context.Context, opts commit.Options) (uint32, error) {
	cancel, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
	defer stop()
	digest, err := commit.Commit(cancel, ctx, opts)
	if err != nil {
		if cancel.Err() != nil {
			return 130, nil
		}
		return 1, err
	}
	_, err = fmt.Fprintln(ctx.Stdout, digest)
	return 0, err
}

func newCommitCmd(ctx *context.Context) *cobra.Command {
	opts := commit.Options{Pause: true}
	cmd := &cobra.Command{
		Use:   "commit [OPTIONS] CONTAINER [REPOSITORY[:TAG]]",
		Short: "Create a new image from a container's changes",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeCommitOptions(opts, args, cmd.ArgsLenAtDash())
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := runCommit(ctx, finalized)
			return withCode(code, err)
		},
	}
	bindCommitFlags(cmd.Flags(), &opts)
	setNonInterspersed(cmd)
	return cmd
}
