package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/store"
)

const volumePruneUsage = "usage: quasidock volume prune [-a|--all] [-f|--force] [--dry-run] [--filter FILTER]..."

const volumePruneHelp = volumePruneUsage + `
Remove unused anonymous volumes. Use -a or --all to include unused named volumes.
Saved container references and live mount grants protect volumes.
Use --filter label=KEY[=VALUE] to require a label and --filter label!=KEY[=VALUE]
to protect volumes with a label. Every inclusion must match, and any matching
exclusion protects a volume. Label keys and values are case-sensitive.
Use --dry-run to preview candidates and reclaimable bytes. This command runs
without confirmation. The -f and --force flags are accepted for compatibility.`

type volumePruneOptions struct {
	selection store.VolumePruneOptions
	dry       bool
}

func bindVolumePruneFlags(fs *pflag.FlagSet, opts *volumePruneOptions) {
	var force bool
	fs.BoolVarP(&opts.selection.All, "all", "a", false, "Remove all unused local volumes, not just anonymous ones")
	fs.BoolVarP(&force, "force", "f", false, "Compatibility flag (prune never prompts)")
	fs.BoolVar(&opts.dry, "dry-run", false, "Preview candidates and reclaimable bytes")
	fs.Var(newFuncValue("FILTER", func(raw string) error {
		key, value, ok := strings.Cut(raw, "=")
		if !ok || value == "" {
			return fmt.Errorf("invalid filter %q: expected label=KEY[=VALUE] or label!=KEY[=VALUE]", raw)
		}
		if key != "label" && key != "label!" {
			return fmt.Errorf("unsupported filter %q: use label or label!", key)
		}
		if !validMetadataKeyValue(value) {
			return fmt.Errorf("invalid label filter %q: label key must be nonempty and contain no whitespace, and NUL characters are invalid", raw)
		}
		name, label, hasValue := strings.Cut(value, "=")
		filter := store.LabelFilter{Key: name, Value: label, HasValue: hasValue}
		if key == "label" {
			opts.selection.Labels = append(opts.selection.Labels, filter)
		} else {
			opts.selection.ExcludeLabels = append(opts.selection.ExcludeLabels, filter)
		}
		return nil
	}), "filter", "Provide filter values (e.g. \"label=...\")")
}

func runVolumePrune(ctx *context.Context, opts volumePruneOptions) error {
	if err := openCommandStore(ctx); err != nil {
		return err
	}
	if !opts.dry {
		if err := hkcu.SettleLeftovers(ctx.Store, ""); err != nil {
			return err
		}
		if err := grants.RepairMounts(ctx.Store); err != nil {
			return err
		}
	}
	guard, err := grants.LockMountSources(ctx.Store)
	if err != nil {
		return err
	}
	defer guard.Close()
	volumes, size, err := ctx.Store.PruneVolumes(opts.dry, opts.selection, guard.Protected)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		fmt.Fprintln(ctx.Stdout, v.Name)
	}
	verb := "Reclaimed"
	if opts.dry {
		verb = "Would reclaim"
	}
	fmt.Fprintf(ctx.Stdout, "%s %s in %d volume(s)\n", verb, lifecycle.FormatBytes(size), len(volumes))
	return nil
}

func newVolumePruneCmd(ctx *context.Context) *cobra.Command {
	var opts volumePruneOptions
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Remove unused local volumes",
		Long:  volumePruneHelp,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runVolumePrune(ctx, opts)
		},
	}
	bindVolumePruneFlags(cmd.Flags(), &opts)
	return cmd
}
