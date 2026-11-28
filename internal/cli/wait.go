package cli

import (
	stdcontext "context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/run"
)

const waitUsage = "usage: quasidock wait CONTAINER [CONTAINER...]"

func parseWaitOptions(args []string) ([]string, error) {
	fs := newFlagSet("wait", true)
	if err := parseFlagSet(fs, true, args); err != nil {
		return nil, err
	}
	return finalizeWaitOptions(fs.Args(), fs.ArgsLenAtDash())
}

func finalizeWaitOptions(targets []string, dash int) ([]string, error) {
	if len(targets) == 0 {
		return nil, errors.New(waitUsage)
	}
	if err := rejectDashArgs(targets, dash, false, waitUsage); err != nil {
		return nil, err
	}
	return targets, nil
}

func waitContainers(cancel stdcontext.Context, ctx *context.Context, targets []string, wait func(stdcontext.Context, *context.Context, string) (uint32, error)) error {
	cancel, stop := stdcontext.WithCancel(cancel)
	var workers sync.WaitGroup
	defer func() { stop(); workers.Wait() }()
	type result struct {
		code uint32
		err  error
	}
	results := make([]chan result, len(targets))
	for i, target := range targets {
		ch := make(chan result, 1)
		results[i] = ch
		workers.Go(func() {
			code, err := wait(cancel, ctx, target)
			ch <- result{code, err}
		})
	}
	var errs []error
	for i, ch := range results {
		select {
		case <-cancel.Done():
			return cancel.Err()
		case result := <-ch:
			if err := cancel.Err(); err != nil {
				return err
			}
			if result.err != nil {
				errs = append(errs, fmt.Errorf("wait %s: %w", targets[i], result.err))
				continue
			}
			if _, err := fmt.Fprintln(ctx.Stdout, result.code); err != nil {
				return err
			}
		}
	}
	return errors.Join(errs...)
}

func newWaitCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "wait CONTAINER [CONTAINER...]",
		Short: "Block until one or more containers stop, then print their exit codes",
		Long:  waitUsage + "\nPrint each exit code in argument order; waiting succeeds even when a container exits nonzero.\nReturns on the first exit, including before automatic restart. Ctrl+C disconnects without stopping containers.",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targets, err := finalizeWaitOptions(args, cmd.ArgsLenAtDash())
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			cancel, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
			defer stop()
			if err := waitContainers(cancel, ctx, targets, run.WaitContainer); err != nil {
				if cancel.Err() != nil {
					return withCode(130, nil)
				}
				return err
			}
			return nil
		},
	}
}
