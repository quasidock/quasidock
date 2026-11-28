package cli

import (
	"bytes"
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
)

func newContainerCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "container",
		Short: "Manage containers",
		Args:  cobra.NoArgs,
		RunE:  missingSubcommandRunE,
	}
	cmd.AddCommand(
		newCreateCmd(ctx, "create"),
		newCommitCmd(ctx),
		newExportCmd(ctx),
		newContainerListCmd(ctx, "ls", []string{"list"}),
		newStatsCmd(ctx),
		newTopCmd(ctx),
		newPortCmd(ctx),
		newContainerInspectCmd(ctx),
		newDiffCmd(ctx),
		newCpCmd(ctx),
		newExecCmd(ctx),
		newAttachCmd(ctx),
		newWaitCmd(ctx),
		newStartCmd(ctx),
		newLifecycleCmd(ctx, "restart"),
		newRenameCmd(ctx),
		newUpdateCmd(ctx),
		newLifecycleCmd(ctx, "pause"),
		newLifecycleCmd(ctx, "unpause"),
		newLifecycleCmd(ctx, "kill"),
		newLifecycleCmd(ctx, "stop"),
		newContainerRemoveCmd(ctx, "rm", []string{"remove"}),
		newLogsCmd(ctx),
		newContainerPruneCmd(ctx),
	)
	return cmd
}

func createCommand(ctx *context.Context, args []string) (uint32, error) {
	opts, err := parseCreateOptions(ctx, args)
	if err != nil {
		return 1, err
	}
	if err := openCommandStore(ctx); err != nil {
		return 1, err
	}
	opts.Image, err = selectContainerImage(ctx, opts)
	if err != nil {
		return 1, err
	}
	rec, err := run.Create(ctx, opts)
	if err != nil {
		return 1, err
	}
	_, err = fmt.Fprintln(ctx.Stdout, rec.ID)
	return 0, err
}

func bindInspectFlags(fs *pflag.FlagSet, format *string) {
	fs.StringVarP(format, "format", "f", "", "Format the output using the given Go template")
}

func renderInspect(out io.Writer, format string, items any) error {
	if format != "" {
		tmpl, err := template.New("inspect").Funcs(template.FuncMap{
			"json": func(v any) (string, error) {
				b, e := json.Marshal(v)
				return string(b), e
			},
		}).Parse(format)
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		switch slice := items.(type) {
		case []*store.ContainerRecord:
			for _, item := range slice {
				if err := tmpl.Execute(&buf, item); err != nil {
					return err
				}
				buf.WriteByte('\n')
			}
		case []any:
			for _, item := range slice {
				if err := tmpl.Execute(&buf, item); err != nil {
					return err
				}
				buf.WriteByte('\n')
			}
		}
		_, err = out.Write(buf.Bytes())
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(items)
}

func containerInspect(ctx *context.Context, args []string) error {
	fs := newFlagSet("container inspect", true)
	var format string
	bindInspectFlags(fs, &format)
	if err := parseFlagSet(fs, true, args); err != nil {
		return err
	}
	names := fs.Args()
	if len(names) == 0 {
		return errors.New("usage: quasidock container inspect [-f TEMPLATE] CONTAINER [CONTAINER...]")
	}
	return runContainerInspect(ctx, format, names)
}

func runContainerInspect(ctx *context.Context, format string, names []string) error {
	recs := make([]*store.ContainerRecord, 0, len(names))
	for _, name := range names {
		rec, err := ctx.Store.ResolveContainer(name)
		if err != nil {
			return err
		}
		recs = append(recs, rec)
	}
	return renderInspect(ctx.Stdout, format, recs)
}

func newContainerInspectCmd(ctx *context.Context) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "inspect [-f TEMPLATE] CONTAINER [CONTAINER...]",
		Short: "Display detailed information on one or more containers",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			return runContainerInspect(ctx, format, args)
		},
	}
	bindInspectFlags(cmd.Flags(), &format)
	return cmd
}

func parseStopTimeout(option, raw string) (*int, error) {
	seconds, err := strconv.Atoi(raw)
	if err != nil || run.ValidateStopTimeout(seconds) != nil {
		return nil, fmt.Errorf("invalid %s %q: expected -1 or non-negative whole seconds within the supported duration", option, raw)
	}
	return &seconds, nil
}

func bindLifecycleFlags(fs *pflag.FlagSet, command string, timeout **int, killSignal *run.KillSignal) {
	switch command {
	case "stop", "restart":
		fs.VarP(newFuncValue("SECONDS", func(raw string) error {
			parsed, err := parseStopTimeout("--time", raw)
			if err != nil {
				return err
			}
			*timeout = parsed
			return nil
		}), "time", "t", "Seconds to wait for stop before killing the container")
	case "kill":
		fs.VarP(newFuncValue("SIGNAL", func(raw string) error {
			parsed, err := run.ParseKillSignal(raw)
			if err != nil {
				return err
			}
			*killSignal = parsed
			return nil
		}), "signal", "s", "Signal to send to the container (KILL or TERM)")
	}
}

func parseLifecycleArgs(command string, args []string) (*int, run.KillSignal, []string, error) {
	var timeout *int
	killSignal := run.SignalKILL
	fs := newFlagSet(command, true)
	bindLifecycleFlags(fs, command, &timeout, &killSignal)
	if err := parseFlagSet(fs, true, args); err != nil {
		return nil, "", nil, err
	}
	targets := fs.Args()
	if len(targets) == 0 {
		return nil, "", nil, fmt.Errorf("usage: quasidock %s [OPTIONS] CONTAINER [CONTAINER...]", command)
	}
	return timeout, killSignal, targets, nil
}

func executeContainerLifecycle(ctx *context.Context, command string, timeout *int, killSignal run.KillSignal, targets []string) (uint32, error) {
	cancel := stdcontext.Background()
	if command == "stop" || command == "restart" {
		var stop stdcontext.CancelFunc
		cancel, stop = signal.NotifyContext(cancel, os.Interrupt)
		defer stop()
	}
	var errs []error
	for _, target := range targets {
		if cancel.Err() != nil {
			return 130, nil
		}
		var err error
		switch command {
		case "start":
			_, err = run.StartContainer(ctx, target)
		case "restart":
			_, err = run.RestartContainer(cancel, ctx, target, timeout)
		case "pause":
			_, err = run.PauseContainer(ctx, target)
		case "unpause":
			_, err = run.UnpauseContainer(ctx, target)
		case "kill":
			_, err = run.KillContainer(ctx, target, killSignal)
		case "stop":
			_, err = run.StopContainer(cancel, ctx, target, timeout)
		}
		if cancel.Err() != nil {
			return 130, nil
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", command, target, err))
			continue
		}
		fmt.Fprintln(ctx.Stdout, target)
	}
	if err := errors.Join(errs...); err != nil {
		return 1, err
	}
	return 0, nil
}

func newLifecycleCmd(ctx *context.Context, command string) *cobra.Command {
	var timeout *int
	killSignal := run.SignalKILL
	short := map[string]string{
		"restart": "Restart one or more containers",
		"pause":   "Pause all processes within one or more containers",
		"unpause": "Unpause all processes within one or more containers",
		"kill":    "Kill one or more running containers",
		"stop":    "Stop one or more running containers",
	}[command]
	cmd := &cobra.Command{
		Use:   command + " [OPTIONS] CONTAINER [CONTAINER...]",
		Short: short,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := executeContainerLifecycle(ctx, command, timeout, killSignal, args)
			return withCode(code, err)
		},
	}
	bindLifecycleFlags(cmd.Flags(), command, &timeout, &killSignal)
	return cmd
}

func newContainerRemoveCmd(ctx *context.Context, use string, aliases []string) *cobra.Command {
	var force, volumes, link bool
	cmd := &cobra.Command{
		Use:     use + " [OPTIONS] CONTAINER [CONTAINER...]",
		Aliases: aliases,
		Short:   "Remove one or more containers or saved links",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if link && (force || volumes) {
				return errors.New("rm --link cannot be combined with --force or --volumes")
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			var errs []error
			for _, target := range args {
				var err error
				if link {
					err = run.RemoveContainerLink(ctx, target)
				} else {
					_, err = run.RemoveContainer(ctx, target, force, volumes)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("rm %s: %w", target, err))
					continue
				}
				fmt.Fprintln(ctx.Stdout, target)
			}
			return errors.Join(errs...)
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force the removal of a running container")
	cmd.Flags().BoolVarP(&volumes, "volumes", "v", false, "Remove anonymous volumes associated with the container")
	cmd.Flags().BoolVarP(&link, "link", "l", false, "Remove the specified link (SOURCE/ALIAS)")
	return cmd
}

func newContainerPruneCmd(ctx *context.Context) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "prune [-f|--force]",
		Short: "Remove all stopped containers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			removed, freed, _, err := ctx.Store.PruneContainers(false)
			if err == nil {
				err = grants.RepairMounts(ctx.Store)
			}
			if err != nil {
				return err
			}
			if len(removed) > 0 {
				_ = hkcu.SettleLeftovers(ctx.Store, "")
				fmt.Fprintln(ctx.Stdout, "Deleted Containers:")
				for _, c := range removed {
					fmt.Fprintln(ctx.Stdout, c.ID)
				}
				fmt.Fprintln(ctx.Stdout)
			}
			fmt.Fprintf(ctx.Stdout, "Total reclaimed space: %s\n", lifecycle.FormatBytes(freed))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Compatibility flag (prune never prompts)")
	return cmd
}

func formatContainerCommand(c store.ContainerRecord, noTrunc bool) string {
	var parts []string
	if c.Path != "" {
		path := c.Path
		if !noTrunc {
			path = filepath.Base(path)
		}
		parts = append(parts, path)
		parts = append(parts, c.Args...)
	} else {
		parts = append(parts, c.Config.Entrypoint...)
		if len(c.Args) > 0 {
			parts = append(parts, c.Args...)
		} else {
			parts = append(parts, c.Config.Cmd...)
		}
	}
	text := strings.Join(parts, " ")
	if !noTrunc {
		runes := []rune(text)
		if len(runes) > 28 {
			text = string(runes[:25]) + "..."
		}
	}
	return `"` + text + `"`
}

func formatRelativeTime(ts string, now time.Time) string {
	t, err := parseTimestamp(ts)
	if err != nil {
		return ts
	}
	return humanDuration(now.Sub(t)) + " ago"
}

func formatContainerStatus(c store.ContainerRecord, now time.Time) string {
	if c.State.Restarting {
		return fmt.Sprintf("Restarting (%d)", c.State.ExitCode)
	}
	if c.State.Running {
		status := "Up"
		if t, err := parseTimestamp(c.State.StartedAt); err == nil {
			status += " " + humanDuration(now.Sub(t))
		}
		if c.State.Paused {
			status += " (Paused)"
		}
		return status
	}
	if c.State.Status == "created" {
		return "Created"
	}
	if t, err := parseTimestamp(c.State.FinishedAt); err == nil {
		return fmt.Sprintf("Exited (%d) %s ago", c.State.ExitCode, humanDuration(now.Sub(t)))
	}
	return fmt.Sprintf("Exited (%d)", c.State.ExitCode)
}

func parseTimestamp(ts string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, ts)
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < 2*time.Second:
		return "Less than a second"
	case d < time.Minute:
		return fmt.Sprintf("%d seconds", int(d.Seconds()))
	case d < 2*time.Minute:
		return "About a minute"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 2*time.Hour:
		return "About an hour"
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}
