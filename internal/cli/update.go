package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/run"
)

const renameUsage = "usage: quasidock rename CONTAINER NEW_NAME"
const updateUsage = "usage: quasidock update [--cpus NUMBER] [-m|--memory SIZE] [--pids-limit N] [--restart POLICY] CONTAINER [CONTAINER...]"

func parseUpdateSetting(o *run.UpdateOptions, name, value string) error {
	switch name {
	case "cpus":
		n, err := run.ParseCPUs(value)
		if err != nil {
			return err
		}
		o.NanoCPUs = &n
	case "memory":
		n, err := run.ParseMemory(value)
		if err != nil {
			return err
		}
		o.Memory = &n
	case "pids-limit":
		n, err := run.ParsePidsLimit(value)
		if err != nil {
			return err
		}
		o.PidsLimit = &n
	case "restart":
		p, err := run.ParseRestartPolicy(value)
		if err != nil {
			return err
		}
		o.RestartPolicy = &p
	default:
		return fmt.Errorf("unknown update option --%s", name)
	}
	return nil
}

func bindUpdateFlags(fs *pflag.FlagSet, opts *run.UpdateOptions) {
	fs.Var(newFuncValue("NUMBER", func(val string) error {
		return parseUpdateSetting(opts, "cpus", val)
	}), "cpus", "Logical CPU limit; 0 removes the limit")
	fs.VarP(newFuncValue("SIZE", func(val string) error {
		return parseUpdateSetting(opts, "memory", val)
	}), "memory", "m", "Committed-memory limit; 0 removes the limit")
	fs.Var(newFuncValue("N", func(val string) error {
		return parseUpdateSetting(opts, "pids-limit", val)
	}), "pids-limit", "Process limit; 0 or -1 removes the limit")
	fs.Var(newFuncValue("POLICY", func(val string) error {
		return parseUpdateSetting(opts, "restart", val)
	}), "restart", "Restart policy: no, on-failure[:N], always, or unless-stopped")
}

func finalizeUpdateOptions(opts run.UpdateOptions, targets []string) (run.UpdateOptions, []string, error) {
	if opts.Empty() || len(targets) == 0 {
		return opts, nil, errors.New(updateUsage)
	}
	for _, target := range targets {
		if target == "" {
			return opts, nil, errors.New("container name cannot be empty")
		}
	}
	return opts, targets, nil
}

func parseUpdateOptions(args []string) (run.UpdateOptions, []string, error) {
	var opts run.UpdateOptions
	fs := newFlagSet("update", true)
	bindUpdateFlags(fs, &opts)
	if err := parseFlagSet(fs, true, args); err != nil {
		return opts, nil, err
	}
	return finalizeUpdateOptions(opts, fs.Args())
}

func newUpdateCmd(ctx *context.Context) *cobra.Command {
	var opts run.UpdateOptions
	cmd := &cobra.Command{
		Use:   "update [OPTIONS] CONTAINER [CONTAINER...]",
		Short: "Update configuration of one or more containers",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, targets, err := finalizeUpdateOptions(opts, args)
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			var errs []error
			for _, target := range targets {
				if _, err := run.UpdateContainer(ctx, target, finalized); err != nil {
					errs = append(errs, fmt.Errorf("update %s: %w", target, err))
					continue
				}
				if _, err := fmt.Fprintln(ctx.Stdout, target); err != nil {
					errs = append(errs, err)
				}
			}
			return errors.Join(errs...)
		},
	}
	bindUpdateFlags(cmd.Flags(), &opts)
	return cmd
}

func newRenameCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "rename CONTAINER NEW_NAME",
		Short: "Rename a container",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectDashArgs(args, cmd.ArgsLenAtDash(), false, renameUsage); err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			_, err := run.RenameContainer(ctx, args[0], args[1])
			return err
		},
	}
}
