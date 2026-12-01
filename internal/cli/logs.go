package cli

import (
	stdcontext "context"
	"errors"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/containerlog"
	"github.com/quasidock/quasidock/internal/context"
)

const logsUsage = "usage: quasidock logs [-f|--follow] [-n|--tail LINES] [--since TIME] [--until TIME] [-t|--timestamps] [--details] CONTAINER"

type logOptions struct {
	target                      string
	tail                        int
	follow, timestamps, details bool
	since, until                *time.Time
}

func bindLogFlags(fs *pflag.FlagSet, opts *logOptions, now func() time.Time) {
	opts.tail = -1
	fs.BoolVarP(&opts.follow, "follow", "f", false, "Follow log output")
	fs.BoolVarP(&opts.timestamps, "timestamps", "t", false, "Show timestamps")
	fs.BoolVar(&opts.details, "details", false, "Show extra details provided to logs")
	fs.VarP(&tailValue{lines: &opts.tail}, "tail", "n", "Number of lines to show from the end of the logs (default \"all\")")
	fs.Var(newFuncValue("TIME", func(raw string) error {
		ts, err := parseCommandTime(raw, now())
		if err != nil {
			return err
		}
		opts.since = &ts
		return nil
	}), "since", "Show logs since timestamp (e.g., 2013-01-02T13:23:37Z) or relative (e.g., 42m)")
	fs.Var(newFuncValue("TIME", func(raw string) error {
		ts, err := parseCommandTime(raw, now())
		if err != nil {
			return err
		}
		opts.until = &ts
		return nil
	}), "until", "Show logs before a timestamp (e.g., 2013-01-02T13:23:37Z) or relative (e.g., 42m)")
}

func finalizeLogOptions(opts logOptions, targets []string) (logOptions, error) {
	if len(targets) != 1 || targets[0] == "" {
		return opts, errors.New(logsUsage)
	}
	opts.target = targets[0]
	if opts.since != nil && opts.until != nil && opts.since.After(*opts.until) {
		return opts, errors.New("logs --since must not be later than --until")
	}
	return opts, nil
}

func parseLogOptions(args []string, now time.Time) (logOptions, error) {
	var opts logOptions
	fs := newFlagSet("logs", true)
	bindLogFlags(fs, &opts, func() time.Time { return now })
	if err := parseFlagSet(fs, true, args); err != nil {
		return opts, err
	}
	return finalizeLogOptions(opts, fs.Args())
}

func logsCommand(ctx *context.Context, args []string) (uint32, error) {
	opts, err := parseLogOptions(args, time.Now())
	if err != nil {
		return 1, err
	}
	return runLogs(ctx, opts)
}

func runLogs(ctx *context.Context, opts logOptions) (uint32, error) {
	cancel, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
	defer stop()
	rec, err := ctx.Store.ResolveContainerContext(cancel, opts.target)
	if err != nil {
		if cancel.Err() != nil {
			return 130, nil
		}
		return 1, err
	}
	running := func() bool { return ctx.Store.IsContainerRunning(rec.ID) }
	if err := streamLogs(cancel, rec.LogPath, running, opts, ctx.Stdout, ctx.Stderr, 50*time.Millisecond); err != nil {
		if cancel.Err() != nil {
			return 130, nil
		}
		return 1, err
	}
	return 0, nil
}

func newLogsCmd(ctx *context.Context) *cobra.Command {
	var opts logOptions
	cmd := &cobra.Command{
		Use:   "logs [OPTIONS] CONTAINER",
		Short: "Fetch the logs of a container",
		Long:  logsUsage + "\nTimes accept Unix seconds, RFC3339/local dates and Go durations (positive = past).\nSince is inclusive; until is exclusive. Details shows configured attributes (currently none).\nTime flags skip untimestamped history with a warning. -f follows until exit or the until deadline.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeLogOptions(opts, args)
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := runLogs(ctx, finalized)
			return withCode(code, err)
		},
	}
	bindLogFlags(cmd.Flags(), &opts, ctx.Now)
	return cmd
}

func streamLogs(ctx stdcontext.Context, path string, running func() bool, opts logOptions, out, warnings io.Writer, interval time.Duration) error {
	return containerlog.StreamLogs(ctx, path, running, containerlog.StreamOptions{
		Tail:       opts.tail,
		Follow:     opts.follow,
		Timestamps: opts.timestamps,
		Since:      opts.since,
		Until:      opts.until,
	}, out, warnings, interval)
}
