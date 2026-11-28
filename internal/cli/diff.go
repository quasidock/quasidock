package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/context"
)

func diffCommand(ctx *context.Context, args []string) (uint32, error) {
	fs := newFlagSet("diff", true)
	if err := parseFlagSet(fs, true, args); err != nil {
		return 1, fmt.Errorf("%w\nusage: quasidock diff CONTAINER", err)
	}
	pos := fs.Args()
	if len(pos) != 1 || pos[0] == "" {
		return 1, errors.New("usage: quasidock diff CONTAINER")
	}
	return runDiff(ctx, pos[0])
}

func runDiff(ctx *context.Context, container string) (uint32, error) {
	if container == "" {
		return 1, errors.New("usage: quasidock diff CONTAINER")
	}
	paths, err := ctx.Store.ContainerDiff(container)
	if err != nil {
		return 1, err
	}
	for _, path := range paths {
		if _, err := fmt.Fprintf(ctx.Stdout, "%c %s\n", path.Kind, path.Path); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func newDiffCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "diff CONTAINER",
		Short: "Inspect changes to private data in a container",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := runDiff(ctx, args[0])
			return withCode(code, err)
		},
	}
}
