package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

type networkBackend struct {
	list          func() ([]win32.HCNNetwork, error)
	elevated      func() (bool, error)
	createPrivate func(string, func(string) error) (string, error)
	inspect       func(string) (win32.HCNNetworkDetails, error)
	privateSubnet func(string) error
	lockMutation  func() (func(), error)
	hasEndpoints  func(string) (bool, error)
	deleteNetwork func(string) error
}

var (
	windowsNetworkBackend = networkBackend{
		list:          win32.ListHCNNetworks,
		elevated:      win32.ProcessElevated,
		createPrivate: win32.CreatePrivateHCNNetwork,
		inspect:       win32.InspectHCNNetwork,
		privateSubnet: func(id string) error { _, err := win32.PrivateHCNSubnet(id); return err },
		lockMutation:  func() (func(), error) { return win32.LockHCNMutation(30_000) },
		hasEndpoints:  win32.HCNNetworkHasEndpoints,
		deleteNetwork: win32.DeleteHCNNetwork,
	}
	networkNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

func newNetworkCmd(ctx *context.Context, backend networkBackend) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "network",
		Short: "Manage Windows host networks",
		Args:  cobra.NoArgs,
		RunE:  missingSubcommandRunE,
	}

	var lsQuiet bool
	lsCmd := &cobra.Command{
		Use:     "ls [-q|--quiet]",
		Aliases: []string{"list"},
		Short:   "List Windows host networks",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return listNetworks(ctx, backend, lsQuiet)
		},
	}
	lsCmd.Flags().BoolVarP(&lsQuiet, "quiet", "q", false, "Only display network IDs")

	var inspectFormat string
	inspectCmd := &cobra.Command{
		Use:   "inspect [-f TEMPLATE] NAME|ID [NAME|ID...]",
		Short: "Display detailed information on one or more Windows host networks",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return inspectNetworks(ctx, backend, inspectFormat, args)
		},
	}
	bindInspectFlags(inspectCmd.Flags(), &inspectFormat)

	changeNetwork := func(use, short string, connect bool) *cobra.Command {
		return &cobra.Command{
			Use:   use + " NETWORK CONTAINER",
			Short: short,
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				if args[0] == "" || args[1] == "" {
					return fmt.Errorf("usage: quasidock network %s NETWORK CONTAINER", use)
				}
				if err := rejectDashArgs(args, cmd.ArgsLenAtDash(), false, fmt.Sprintf("usage: quasidock network %s NETWORK CONTAINER", use)); err != nil {
					return err
				}
				if err := openNetworkStore(ctx); err != nil {
					return err
				}
				if err := run.ChangeContainerNetwork(ctx, args[1], args[0], connect, backend.list, backend.privateSubnet); err != nil {
					return networkBackendError(err)
				}
				return nil
			},
		}
	}

	cmd.AddCommand(
		&cobra.Command{
			Use:   "create NAME",
			Short: "Create a private Windows network",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				name := args[0]
				if !networkNamePattern.MatchString(name) {
					return fmt.Errorf("invalid network name %q: use 1–128 ASCII letters, digits, dots, underscores or hyphens, starting with a letter or digit", name)
				}
				all, err := backend.list()
				if err != nil {
					return networkBackendError(err)
				}
				for _, network := range all {
					if strings.EqualFold(network.Name, name) {
						return fmt.Errorf("network %q already exists", network.Name)
					}
				}
				if err := openNetworkStore(ctx); err != nil {
					return err
				}
				var trackErr error
				id, err := backend.createPrivate(name, func(id string) error {
					trackErr = ctx.Store.TrackNetwork(id)
					return trackErr
				})
				if trackErr != nil {
					return fmt.Errorf("record ownership for network %q: %w", name, trackErr)
				}
				if errors.Is(err, win32.ErrHCNNetworkExists) {
					return fmt.Errorf("network %q already exists: %w", name, err)
				}
				if err != nil {
					return networkBackendError(err)
				}
				if _, err := fmt.Fprintln(ctx.Stdout, id); err != nil {
					return fmt.Errorf("network %q was created with ID %s: %w", name, id, err)
				}
				return nil
			},
		},
		lsCmd,
		inspectCmd,
		changeNetwork("connect", "Connect a container to a private Windows network", true),
		changeNetwork("disconnect", "Disconnect a container from a private Windows network", false),
		newNetworkRemoveCmd(ctx, backend),
		newNetworkPruneCmd(ctx, backend),
	)
	return cmd
}

func networkCommand(ctx *context.Context, args []string, backend networkBackend) (uint32, error) {
	netCmd := newNetworkCmd(ctx, backend)
	if ctx.Stdout != nil {
		netCmd.SetOut(ctx.Stdout)
	}
	if ctx.Stderr != nil {
		netCmd.SetErr(ctx.Stderr)
	}
	netCmd.SilenceErrors = true
	netCmd.SilenceUsage = true
	return executeCobra(netCmd, args)
}

func openNetworkStore(ctx *context.Context) error {
	if ctx.Store != nil {
		return nil
	}
	st, err := store.Open("", ctx.Verbose, "")
	if err != nil {
		return err
	}
	st.EventWarnings = ctx.Stderr
	ctx.Store = st
	return nil
}

func networkBackendError(err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("run this command from an elevated PowerShell session: %w", err)
	}
	if errors.Is(err, win32.ErrHCNUnavailable) {
		return fmt.Errorf("this command requires the Windows Host Network Service (HNS) and Host Compute Network (HCN) API: %w", err)
	}
	return err
}

func listNetworks(ctx *context.Context, backend networkBackend, quiet bool) error {
	all, err := backend.list()
	if err != nil {
		return networkBackendError(err)
	}
	sort.Slice(all, func(i, j int) bool {
		a, b := strings.ToLower(all[i].Name), strings.ToLower(all[j].Name)
		if a == b {
			return all[i].ID < all[j].ID
		}
		return a < b
	})
	if quiet {
		for _, network := range all {
			if _, err := fmt.Fprintln(ctx.Stdout, network.ID); err != nil {
				return err
			}
		}
		return nil
	}
	table := tabwriter.NewWriter(ctx.Stdout, 0, 0, 3, ' ', 0)
	if _, err := fmt.Fprintln(table, "NETWORK ID\tNAME\tDRIVER\tSCOPE"); err != nil {
		return err
	}
	for _, network := range all {
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\tlocal\n", network.ID, network.Name, network.Driver); err != nil {
			return err
		}
	}
	return table.Flush()
}

type inspectedNetwork struct {
	Id         string
	Name       string
	Driver     string
	Scope      string
	Properties map[string]any
}

func inspectNetworks(ctx *context.Context, backend networkBackend, format string, targets []string) error {
	if len(targets) == 0 {
		return errors.New("usage: quasidock network inspect [-f TEMPLATE|--format TEMPLATE] NAME|ID [NAME|ID...]")
	}
	all, err := backend.list()
	if err != nil {
		return networkBackendError(err)
	}
	ids := make([]string, len(targets))
	for i, target := range targets {
		network, err := win32.ResolveHCNNetwork(target, all)
		if err != nil {
			return err
		}
		ids[i] = network.ID
	}

	items := make([]any, 0, len(ids))
	inspected := make(map[string]inspectedNetwork)
	for i, id := range ids {
		item, ok := inspected[id]
		if !ok {
			details, err := backend.inspect(id)
			if errors.Is(err, win32.ErrHCNNetworkNotFound) {
				return fmt.Errorf("network %q not found: %w", targets[i], err)
			}
			if err != nil {
				return fmt.Errorf("inspect Windows network %q: %w", targets[i], networkBackendError(err))
			}
			item = inspectedNetwork{
				Id:         details.ID,
				Name:       details.Name,
				Driver:     details.Driver,
				Scope:      "local",
				Properties: details.Properties,
			}
			inspected[id] = item
		}
		items = append(items, item)
	}
	return renderInspect(ctx.Stdout, format, items)
}
