package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/mirrors"
)

func newMirrorCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mirror",
		Short: "Manage Docker Hub redirection and custom registry mirrors",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMirrorList(ctx)
		},
	}

	cmd.AddCommand(
		&cobra.Command{
			Use:     "ls",
			Aliases: []string{"list"},
			Short:   "Show Docker Hub redirect status and configured mirror rules",
			Args:    cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return runMirrorList(ctx)
			},
		},
		&cobra.Command{
			Use:   "add FROM TO",
			Short: "Add or update a mirror or remap rule",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(true)
				if err != nil {
					return err
				}
				defer lock.Release()
				rule, updated, err := mirrors.AddRule(ctx.Store.Root, args[0], args[1])
				if err != nil {
					return err
				}
				if updated {
					ctx.Note("updated mirror %s -> %s", rule.From, rule.To)
				} else {
					ctx.Note("added mirror %s -> %s", rule.From, rule.To)
				}
				return nil
			},
		},
		&cobra.Command{
			Use:   "rm FROM",
			Short: "Remove a mirror or remap rule",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(true)
				if err != nil {
					return err
				}
				defer lock.Release()
				removed, err := mirrors.RemoveRule(ctx.Store.Root, args[0])
				if err != nil {
					return err
				}
				ctx.Note("removed mirror %s -> %s", removed.From, removed.To)
				return nil
			},
		},
		&cobra.Command{
			Use:   "dockerhub <on|off>",
			Short: "Enable or disable automatic Docker Hub pull redirection",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				var enabled bool
				switch strings.ToLower(strings.TrimSpace(args[0])) {
				case "on", "true", "enable", "enabled":
					enabled = true
				case "off", "false", "disable", "disabled":
					enabled = false
				default:
					return fmt.Errorf("expected on or off, got %q", args[0])
				}
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(true)
				if err != nil {
					return err
				}
				defer lock.Release()
				if err := mirrors.SetDockerHubRedirect(ctx.Store.Root, enabled); err != nil {
					return err
				}
				state := "disabled"
				if enabled {
					state = "enabled"
				}
				ctx.Note("docker.io redirect: %s", state)
				return nil
			},
		},
		&cobra.Command{
			Use:   "resolve IMAGE",
			Short: "Preview how an image reference resolves for pulls",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(false)
				if err != nil {
					return err
				}
				defer lock.Release()
				cfg, err := mirrors.Load(ctx.Store.Root, ctx.Env)
				if err != nil {
					return err
				}
				envReg := ""
				if ctx.Env != nil {
					envReg = ctx.Env[mirrors.RegistryVar]
				}
				res, err := cfg.Resolve(envReg, args[0])
				if err != nil {
					return err
				}
				out := mirrorStdout(ctx)
				if res.Redirected {
					_, err = fmt.Fprintf(out, "%s -> %s (%s)\n", res.Original.String(), res.Target.String(), res.RuleDesc)
					return err
				}
				_, err = fmt.Fprintf(out, "%s (direct)\n", res.Target.String())
				return err
			},
		},
	)
	return cmd
}

func mirrorStdout(ctx *context.Context) io.Writer {
	if ctx != nil && ctx.Stdout != nil {
		return ctx.Stdout
	}
	return os.Stdout
}

func runMirrorList(ctx *context.Context) error {
	if err := openCommandStore(ctx); err != nil {
		return err
	}
	lock, err := ctx.Store.Lock(false)
	if err != nil {
		return err
	}
	defer lock.Release()
	cfg, err := mirrors.Load(ctx.Store.Root, ctx.Env)
	if err != nil {
		return err
	}
	envReg := ""
	if ctx.Env != nil {
		envReg = ctx.Env[mirrors.RegistryVar]
	}
	out := mirrorStdout(ctx)
	if cfg.DockerHubRedirect {
		if _, err := fmt.Fprintf(out, "docker.io redirect: enabled -> %s (%s)\n", mirrors.EffectiveRegistry(envReg), cfg.DockerHubSource); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(out, "docker.io redirect: disabled (%s)\n", cfg.DockerHubSource); err != nil {
			return err
		}
	}
	for _, r := range cfg.FileRules {
		if _, err := fmt.Fprintf(out, "%s -> %s\n", r.From, r.To); err != nil {
			return err
		}
	}
	for _, r := range cfg.EnvRules {
		if _, err := fmt.Fprintf(out, "%s -> %s (env)\n", r.From, r.To); err != nil {
			return err
		}
	}
	return nil
}
