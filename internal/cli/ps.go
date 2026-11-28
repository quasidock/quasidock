package cli

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/store"
)

const psUsage = "usage: quasidock ps [-a|--all] [-q|--quiet] [-f|--filter KEY=VALUE] [-n|--last N] [-s|--size] [--no-trunc]"

type containerListOptions struct {
	all, quiet, size, noTrunc bool
	last                      int
	filters                   containerListFilters
}

type containerListFilters struct {
	ids           []string
	names         []*regexp.Regexp
	statuses      map[string]bool
	exitCodes     map[int]bool
	before, since []string
}

func (f *containerListFilters) add(raw string) error {
	key, value, ok := strings.Cut(raw, "=")
	if !ok || key == "" || value == "" {
		return fmt.Errorf("invalid ps filter %q: expected KEY=VALUE with a nonempty value", raw)
	}
	switch key {
	case "id":
		f.ids = append(f.ids, strings.ToLower(value))
	case "name":
		pattern, err := regexp.Compile(value)
		if err != nil {
			return fmt.Errorf("invalid ps name filter %q: %w", value, err)
		}
		f.names = append(f.names, pattern)
	case "status":
		switch value {
		case "created", "running", "paused", "restarting", "exited":
		default:
			return fmt.Errorf("invalid ps status %q: use created, running, paused, restarting, or exited", value)
		}
		if f.statuses == nil {
			f.statuses = make(map[string]bool)
		}
		f.statuses[value] = true
	case "exited":
		code, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("invalid ps exited filter %q: expected an integer exit code", value)
		}
		if f.exitCodes == nil {
			f.exitCodes = make(map[int]bool)
		}
		f.exitCodes[code] = true
	case "before":
		f.before = append(f.before, value)
	case "since":
		f.since = append(f.since, value)
	default:
		return fmt.Errorf("unsupported ps filter %q: use id, name, status, exited, before, or since", key)
	}
	return nil
}

func bindContainerListFlags(fs *pflag.FlagSet, opts *containerListOptions) {
	opts.last = -1
	fs.BoolVarP(&opts.all, "all", "a", false, "Show all containers (default shows just running)")
	fs.BoolVarP(&opts.quiet, "quiet", "q", false, "Only display container IDs")
	fs.BoolVarP(&opts.size, "size", "s", false, "Display total private-data file sizes")
	fs.BoolVar(&opts.noTrunc, "no-trunc", false, "Don't truncate output")
	fs.IntVarP(&opts.last, "last", "n", -1, "Show n last created containers (includes all states)")
	fs.VarP(newFuncValue("KEY=VALUE", func(raw string) error {
		return opts.filters.add(raw)
	}), "filter", "f", "Filter output based on conditions provided")
}

func parseContainerListOptions(args []string) (containerListOptions, error) {
	var opts containerListOptions
	fs := newFlagSet("ps", true)
	bindContainerListFlags(fs, &opts)
	if err := parseFlagSet(fs, true, args); err != nil {
		return opts, err
	}
	if fs.NArg() != 0 {
		return opts, errors.New(psUsage)
	}
	return opts, nil
}

func containerFilterStatus(c store.ContainerRecord) string {
	if c.State.Restarting {
		return "restarting"
	}
	if c.State.Paused {
		return "paused"
	}
	if c.State.Running {
		return "running"
	}
	if c.State.Status == "created" {
		return "created"
	}
	return "exited"
}

func (f *containerListFilters) matches(c store.ContainerRecord) bool {
	if len(f.ids) > 0 {
		matched := false
		for _, id := range f.ids {
			matched = matched || strings.HasPrefix(strings.ToLower(c.ID), id)
		}
		if !matched {
			return false
		}
	}
	if len(f.names) > 0 {
		matched := false
		for _, pattern := range f.names {
			matched = matched || pattern.MatchString(c.Name) || pattern.MatchString(c.BareName())
		}
		if !matched {
			return false
		}
	}
	status := containerFilterStatus(c)
	if len(f.statuses) > 0 && !f.statuses[status] {
		return false
	}
	if len(f.exitCodes) > 0 && (status != "exited" || c.State.StartedAt == "" || !f.exitCodes[c.State.ExitCode]) {
		return false
	}
	return true
}

func selectContainers(st *store.Store, containers []store.ContainerRecord, opts containerListOptions) ([]store.ContainerRecord, error) {
	position := func(target string) (int, error) {
		rec, err := st.ResolveContainer(target)
		if err != nil {
			return 0, err
		}
		for i, c := range containers {
			if c.ID == rec.ID {
				return i, nil
			}
		}
		return 0, fmt.Errorf("%w: %s", store.ErrContainerNotFound, target)
	}
	before, since := -1, len(containers)
	for _, target := range opts.filters.before {
		i, err := position(target)
		if err != nil {
			return nil, fmt.Errorf("ps before=%s: %w", target, err)
		}
		if before == -1 || i < before {
			before = i
		}
	}
	for n, target := range opts.filters.since {
		i, err := position(target)
		if err != nil {
			return nil, fmt.Errorf("ps since=%s: %w", target, err)
		}
		if n == 0 || i > since {
			since = i
		}
	}
	all := opts.all || opts.last > 0 || len(opts.filters.statuses) > 0
	var selected []store.ContainerRecord
	for i, c := range containers {
		if i <= before || i >= since || (!all && !c.State.Running && !c.State.Restarting) || !opts.filters.matches(c) {
			continue
		}
		selected = append(selected, c)
		if opts.last > 0 && len(selected) == opts.last {
			break
		}
	}
	return selected, nil
}

func containerList(ctx *context.Context, args []string) error {
	opts, err := parseContainerListOptions(args)
	if err != nil {
		return err
	}
	return runContainerList(ctx, opts)
}

func runContainerList(ctx *context.Context, opts containerListOptions) error {
	containers, err := ctx.Store.ListContainers(true)
	if err != nil {
		return err
	}
	containers, err = selectContainers(ctx.Store, containers, opts)
	if err != nil {
		return err
	}
	id := func(c store.ContainerRecord) string {
		if opts.noTrunc {
			return c.ID
		}
		return c.ShortID()
	}
	if opts.quiet {
		for _, c := range containers {
			if _, err := fmt.Fprintln(ctx.Stdout, id(c)); err != nil {
				return err
			}
		}
		return nil
	}
	sizes := make([]uint64, len(containers))
	if opts.size {
		for i, c := range containers {
			sizes[i], err = ctx.Store.ContainerSize(c.ID)
			if err != nil {
				return err
			}
		}
	}
	tw := tabwriter.NewWriter(ctx.Stdout, 0, 0, 3, ' ', 0)
	header := "CONTAINER ID\tIMAGE\tCOMMAND\tCREATED\tSTATUS\tNAMES"
	if opts.size {
		header += "\tSIZE"
	}
	if _, err := fmt.Fprintln(tw, header); err != nil {
		return err
	}
	now := time.Now()
	for i, c := range containers {
		img := c.ImageRef
		if img == "" {
			img = c.AppID
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s", id(c), img,
			formatContainerCommand(c, opts.noTrunc), formatRelativeTime(c.Created, now),
			formatContainerStatus(c, now), c.BareName()); err != nil {
			return err
		}
		if opts.size {
			if _, err := fmt.Fprintf(tw, "\t%s", lifecycle.FormatBytes(sizes[i])); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(tw); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func newContainerListCmd(ctx *context.Context, use string, aliases []string) *cobra.Command {
	var opts containerListOptions
	cmd := &cobra.Command{
		Use:     use + " [OPTIONS]",
		Aliases: aliases,
		Short:   "List containers",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			return runContainerList(ctx, opts)
		},
	}
	bindContainerListFlags(cmd.Flags(), &opts)
	return cmd
}
