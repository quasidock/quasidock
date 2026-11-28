package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/store"
)

const imagePruneUsage = "usage: quasidock image prune [-a|--all] [-f|--force] [--dry-run] [--filter FILTER...]"

const imagePruneHelp = imagePruneUsage + `
Remove unnamed, nondefault images; --all also removes unused names and defaults.
Container records and active leases protect images. Build-cache content is retained.
Filters: until=TIME, label=KEY[=VALUE], label!=KEY[=VALUE].
until uses first local cache registration, not image creation time; unknown cache ages are skipped.
Repeated filters within a key use OR; different keys use AND.
--dry-run previews without changing images or containers. Commands never prompt; --force is a compatibility flag.`

type imagePruneOptions struct {
	selection store.ImagePruneOptions
	dry       bool
}

func bindImagePruneFlags(fs *pflag.FlagSet, opts *imagePruneOptions, now func() time.Time) {
	var force bool
	fs.BoolVarP(&opts.selection.All, "all", "a", false, "Remove all unused images, not just dangling ones")
	fs.BoolVarP(&force, "force", "f", false, "Compatibility flag (prune never prompts)")
	fs.BoolVar(&opts.dry, "dry-run", false, "Preview removals without changing images or containers")
	fs.Var(newFuncValue("FILTER", func(raw string) error {
		key, value, ok := strings.Cut(raw, "=")
		if !ok || value == "" {
			return fmt.Errorf("invalid image prune filter %q: expected KEY=VALUE", raw)
		}
		switch key {
		case "until":
			cutoff, err := parseCommandTime(value, now())
			if err != nil {
				return fmt.Errorf("image prune until: %w", err)
			}
			opts.selection.Until = append(opts.selection.Until, cutoff)
		case "label", "label!":
			name, val, hasValue := strings.Cut(value, "=")
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("invalid image prune label filter %q: label key is empty", raw)
			}
			filter := store.ImageLabelFilter{Key: name, Value: val, HasValue: hasValue}
			if key == "label" {
				opts.selection.Labels = append(opts.selection.Labels, filter)
			} else {
				opts.selection.NotLabels = append(opts.selection.NotLabels, filter)
			}
		default:
			return fmt.Errorf("unsupported image prune filter %q: use until, label, or label!", key)
		}
		return nil
	}), "filter", "Provide filter values (e.g. \"until=168h\", \"label=...\")")
}

func parseImagePruneOptions(args []string, now time.Time) (imagePruneOptions, error) {
	var opts imagePruneOptions
	fs := newFlagSet("image prune", true)
	bindImagePruneFlags(fs, &opts, func() time.Time { return now })
	if err := parseFlagSet(fs, true, args); err != nil {
		return opts, err
	}
	if fs.NArg() != 0 {
		return opts, errors.New(imagePruneUsage)
	}
	return opts, nil
}

func newImagePruneCmd(ctx *context.Context) *cobra.Command {
	var opts imagePruneOptions
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Remove unused images",
		Long:  imagePruneHelp,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(true)
			if err != nil {
				return err
			}
			defer lock.Release()
			return lifecycle.PruneImages(ctx, opts.selection, opts.dry)
		},
	}
	bindImagePruneFlags(cmd.Flags(), &opts, ctx.Now)
	return cmd
}
