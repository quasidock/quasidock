package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
)

const volumeCreateUsage = "usage: quasidock volume create [--label KEY[=VALUE]]... NAME"

func newVolumeCreateCmd(ctx *context.Context) *cobra.Command {
	labels := make(map[string]string)
	cmd := &cobra.Command{
		Use:   "create [--label KEY[=VALUE]]... NAME",
		Short: "Create a volume",
		Long:  volumeCreateUsage + "\n--label sets metadata on first creation and can be repeated.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectDashArgs(args, cmd.ArgsLenAtDash(), false, volumeCreateUsage); err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			v, err := ctx.Store.CreateVolumeWithLabels(args[0], labels)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(ctx.Stdout, v.Name)
			return err
		},
	}
	cmd.Flags().Var(newFuncValue("KEY[=VALUE]", func(value string) error {
		if !validMetadataKeyValue(value) {
			return errors.New("volume create --label expects KEY[=VALUE] with a nonempty key and no whitespace in the key or NUL characters")
		}
		key, label, _ := strings.Cut(value, "=")
		labels[key] = label
		return nil
	}), "label", "Set metadata for a volume")
	setNonInterspersed(cmd)
	return cmd
}

func newVolumeInspectCmd(ctx *context.Context) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "inspect [-f TEMPLATE] NAME [NAME...]",
		Short: "Display detailed information on one or more volumes",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			items := make([]any, 0, len(args))
			for _, name := range args {
				v, err := ctx.Store.ReadVolume(name)
				if err != nil {
					return err
				}
				items = append(items, v)
			}
			return renderInspect(ctx.Stdout, format, items)
		},
	}
	bindInspectFlags(cmd.Flags(), &format)
	return cmd
}

func newVolumeRemoveCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:     "rm NAME [NAME...]",
		Aliases: []string{"remove"},
		Short:   "Remove one or more volumes",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			if err := hkcu.SettleLeftovers(ctx.Store, ""); err != nil {
				return err
			}
			if err := grants.RepairMounts(ctx.Store); err != nil {
				return err
			}
			guard, err := grants.LockMountSources(ctx.Store)
			if err != nil {
				return err
			}
			defer guard.Close()
			var errs []error
			for _, name := range args {
				if err := ctx.Store.RemoveVolume(name, guard.Protected); err != nil {
					errs = append(errs, err)
				} else {
					fmt.Fprintln(ctx.Stdout, name)
				}
			}
			return errors.Join(errs...)
		},
	}
}

func newVolumeCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "volume",
		Short: "Manage volumes",
		Args:  cobra.NoArgs,
		RunE:  missingSubcommandRunE,
	}
	cmd.AddCommand(
		newVolumeCreateCmd(ctx),
		newVolumeListCmd(ctx),
		newVolumeInspectCmd(ctx),
		newVolumeRemoveCmd(ctx),
		newVolumePruneCmd(ctx),
	)
	return cmd
}
