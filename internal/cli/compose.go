package cli

import (
	stdcontext "context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	composeTypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/compose"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/services"
)

func toComposeNetworkBackend(b networkBackend) compose.NetworkBackend {
	return compose.NetworkBackend{
		List:          b.list,
		Elevated:      b.elevated,
		CreatePrivate: b.createPrivate,
		Inspect:       b.inspect,
		PrivateSubnet: b.privateSubnet,
		LockMutation:  b.lockMutation,
		HasEndpoints:  b.hasEndpoints,
		DeleteNetwork: b.deleteNetwork,
	}
}

func newComposeCmd(ctx *context.Context, backend networkBackend) *cobra.Command {
	var loadOpts compose.LoadOptions

	cmd := &cobra.Command{
		Use:   "compose",
		Short: "Define and run multi-container applications",
		Args:  cobra.NoArgs,
		RunE:  missingSubcommandRunE,
	}

	pf := cmd.PersistentFlags()
	pf.StringArrayVarP(&loadOpts.Files, "file", "f", nil, "Compose configuration files")
	pf.StringVarP(&loadOpts.ProjectName, "project-name", "p", "", "Project name")
	pf.StringVar(&loadOpts.ProjectDirectory, "project-directory", "", "Specify an alternate working directory")
	pf.StringArrayVar(&loadOpts.EnvFiles, "env-file", nil, "Specify an alternate environment file")
	pf.StringArrayVar(&loadOpts.Profiles, "profile", nil, "Specify a profile to enable")

	loadProject := func(cmd *cobra.Command, allowMissingWithProjectName bool) (*composeTypes.Project, string, error) {
		opts := loadOpts
		opts.Stdin = cmd.InOrStdin()
		proj, err := compose.Load(stdcontext.Background(), ctx, opts)
		if err == nil {
			return proj, proj.Name, nil
		}
		if allowMissingWithProjectName && errors.Is(err, compose.ErrNoComposeFile) && strings.TrimSpace(loadOpts.ProjectName) != "" {
			norm, normErr := compose.NormalizeProjectName(loadOpts.ProjectName)
			if normErr != nil {
				return nil, "", normErr
			}
			return nil, norm, nil
		}
		return nil, "", err
	}

	engineFor := func() *compose.Engine {
		return compose.NewEngine(ctx, toComposeNetworkBackend(backend))
	}

	// up
	var upOpts compose.UpOptions
	var upScale []string
	var upTimeout string
	var upWaitTimeout int
	upCmd := &cobra.Command{
		Use:   "up [OPTIONS] [SERVICE...]",
		Short: "Create and start containers",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := upOpts
			opts.Services = args
			if len(upScale) > 0 {
				opts.Scale = make(map[string]int, len(upScale))
				for _, item := range upScale {
					svc, rawN, ok := strings.Cut(item, "=")
					if !ok || svc == "" {
						return fmt.Errorf("invalid --scale %q: expected SERVICE=NUM", item)
					}
					n, err := strconv.Atoi(rawN)
					if err != nil || n < 0 {
						return fmt.Errorf("invalid --scale %q: NUM must be a non-negative integer", item)
					}
					opts.Scale[svc] = n
				}
			}
			if cmd.Flags().Changed("timeout") {
				t, err := parseStopTimeout("--timeout", upTimeout)
				if err != nil {
					return err
				}
				opts.Timeout = t
			}
			if cmd.Flags().Changed("wait-timeout") {
				if upWaitTimeout <= 0 {
					return errors.New("--wait-timeout must be a positive number of seconds")
				}
				opts.WaitTimeout = time.Duration(upWaitTimeout) * time.Second
			}

			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}

			runCtx := stdcontext.Background()
			var stop stdcontext.CancelFunc = func() {}
			if opts.Detach {
				runCtx, stop = signal.NotifyContext(stdcontext.Background(), os.Interrupt)
			}
			defer stop()

			code, err := engineFor().Up(runCtx, proj, opts)
			return withCode(code, err)
		},
	}
	uf := upCmd.Flags()
	uf.BoolVarP(&upOpts.Detach, "detach", "d", false, "Detached mode: Run containers in the background")
	uf.BoolVar(&upOpts.Build, "build", false, "Build images before starting containers")
	uf.BoolVar(&upOpts.NoBuild, "no-build", false, "Don't build an image, even if it's policy")
	uf.BoolVar(&upOpts.ForceRecreate, "force-recreate", false, "Recreate containers even if their configuration and image haven't changed")
	uf.BoolVar(&upOpts.NoRecreate, "no-recreate", false, "If containers already exist, don't recreate them")
	uf.BoolVar(&upOpts.NoDeps, "no-deps", false, "Don't start linked services")
	uf.BoolVar(&upOpts.RemoveOrphans, "remove-orphans", false, "Remove containers for services not defined in the Compose file")
	uf.StringVar(&upOpts.PullPolicy, "pull", "missing", "Pull image before running (always|missing|never|build)")
	uf.StringArrayVar(&upScale, "scale", nil, "Scale SERVICE to NUM instances")
	uf.StringVarP(&upTimeout, "timeout", "t", "", "Use this timeout in seconds for container shutdown when attached or when containers are already running")
	uf.BoolVar(&upOpts.Wait, "wait", false, "Wait for services to be running|healthy. Implies detached mode.")
	uf.IntVar(&upWaitTimeout, "wait-timeout", 0, "Maximum duration in seconds to wait for the project to be running|healthy")
	uf.BoolVar(&upOpts.AbortOnContainerExit, "abort-on-container-exit", false, "Stops all containers if any container was stopped")
	uf.StringVar(&upOpts.ExitCodeFrom, "exit-code-from", "", "Return the exit code of the selected service container (implies --abort-on-container-exit)")
	uf.BoolVar(&upOpts.NoColor, "no-color", false, "Produce monochrome output")
	uf.BoolVar(&upOpts.NoLogPrefix, "no-log-prefix", false, "Don't print prefix in logs")

	// down
	var downOpts compose.DownOptions
	var downTimeout string
	downCmd := &cobra.Command{
		Use:   "down [OPTIONS]",
		Short: "Stop and remove containers, networks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := downOpts
			if cmd.Flags().Changed("timeout") {
				t, err := parseStopTimeout("--timeout", downTimeout)
				if err != nil {
					return err
				}
				opts.Timeout = t
			}
			proj, projName, err := loadProject(cmd, true)
			if err != nil {
				return err
			}
			sigCtx, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
			defer stop()
			return engineFor().Down(sigCtx, proj, projName, opts)
		},
	}
	df := downCmd.Flags()
	df.BoolVarP(&downOpts.RemoveVolumes, "volumes", "v", false, "Remove named volumes declared in the \"volumes\" section of the Compose file and anonymous volumes attached to containers")
	df.BoolVar(&downOpts.RemoveOrphans, "remove-orphans", false, "Remove containers for services not defined in the Compose file")
	df.StringVar(&downOpts.RemoveImages, "rmi", "", "Remove images used by services (local|all)")
	df.StringVarP(&downTimeout, "timeout", "t", "", "Specify a shutdown timeout in seconds")

	// ps
	var psOpts compose.PsOptions
	psCmd := &cobra.Command{
		Use:   "ps [OPTIONS] [SERVICE...]",
		Short: "List containers",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := psOpts
			opts.Services = args
			proj, projName, err := loadProject(cmd, true)
			if err != nil {
				return err
			}
			return engineFor().Ps(proj, projName, opts)
		},
	}
	psf := psCmd.Flags()
	psf.BoolVarP(&psOpts.All, "all", "a", false, "Show all stopped containers (including those created by the run command)")
	psf.BoolVarP(&psOpts.Quiet, "quiet", "q", false, "Only display IDs")
	psf.StringArrayVar(&psOpts.Status, "status", nil, "Filter services by status (paused|restarting|removing|running|dead|created|exited)")
	psf.StringVar(&psOpts.Format, "format", "table", "Format output using a custom template (table|json)")
	psf.BoolVar(&psOpts.ShowServices, "services", false, "Display services")

	// logs
	var logsOpts compose.LogOptions
	var sinceStr, untilStr string
	logsOpts.Tail = -1
	logsCmd := &cobra.Command{
		Use:   "logs [OPTIONS] [SERVICE...]",
		Short: "View output from containers",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := logsOpts
			opts.Services = args
			now := ctx.Now()
			if sinceStr != "" {
				ts, err := parseCommandTime(sinceStr, now)
				if err != nil {
					return err
				}
				opts.Since = &ts
			}
			if untilStr != "" {
				ts, err := parseCommandTime(untilStr, now)
				if err != nil {
					return err
				}
				opts.Until = &ts
			}
			if opts.Since != nil && opts.Until != nil && opts.Since.After(*opts.Until) {
				return errors.New("logs --since must not be later than --until")
			}
			proj, projName, err := loadProject(cmd, true)
			if err != nil {
				return err
			}
			sigCtx, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
			defer stop()
			if err := engineFor().Logs(sigCtx, proj, projName, opts); err != nil {
				if sigCtx.Err() != nil {
					return withCode(130, nil)
				}
				return err
			}
			return nil
		},
	}
	lf := logsCmd.Flags()
	lf.BoolVarP(&logsOpts.Follow, "follow", "f", false, "Follow log output")
	lf.VarP(&tailValue{lines: &logsOpts.Tail}, "tail", "n", "Number of lines to show from the end of the logs for each container (default \"all\")")
	lf.BoolVarP(&logsOpts.Timestamps, "timestamps", "t", false, "Show timestamps")
	lf.StringVar(&sinceStr, "since", "", "Show logs since timestamp or relative duration")
	lf.StringVar(&untilStr, "until", "", "Show logs before a timestamp or relative duration")
	lf.BoolVar(&logsOpts.NoColor, "no-color", false, "Produce monochrome output")
	lf.BoolVar(&logsOpts.NoLogPrefix, "no-log-prefix", false, "Don't print prefix in logs")
	lf.StringArrayVar(&loadOpts.Files, "file", nil, "Compose configuration files")
	_ = lf.MarkHidden("file")

	// config
	var cfgOpts compose.ConfigOptions
	var noInterpolate, noNormalize, noPathResolution bool
	configCmd := &cobra.Command{
		Use:   "config [OPTIONS]",
		Short: "Parse, resolve and render compose file in canonical format",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts := loadOpts
			opts.Stdin = cmd.InOrStdin()
			opts.NoInterpolate = noInterpolate
			opts.NoNormalize = noNormalize
			opts.SkipPathRes = noPathResolution
			proj, err := compose.Load(stdcontext.Background(), ctx, opts)
			if err != nil {
				return err
			}
			return engineFor().Config(proj, cfgOpts)
		},
	}
	cf := configCmd.Flags()
	cf.StringVar(&cfgOpts.Format, "format", "yaml", "Format the output (yaml|json)")
	cf.BoolVarP(&cfgOpts.Quiet, "quiet", "q", false, "Only validate the configuration, don't print anything")
	cf.BoolVar(&cfgOpts.Services, "services", false, "Print the service names, one per line")
	cf.BoolVar(&cfgOpts.Volumes, "volumes", false, "Print the volume names, one per line")
	cf.BoolVar(&cfgOpts.Profiles, "profiles", false, "Print the profile names, one per line")
	cf.StringVar(&cfgOpts.Hash, "hash", "", "Print the service config hash, one per line")
	cf.BoolVar(&noInterpolate, "no-interpolate", false, "Don't interpolate environment variables")
	cf.BoolVar(&noNormalize, "no-normalize", false, "Don't normalize compose model")
	cf.BoolVar(&noPathResolution, "no-path-resolution", false, "Don't resolve file paths")
	cf.StringVarP(&cfgOpts.Output, "output", "o", "", "Save to file (default to stdout)")

	// build
	var buildOpts compose.BuildOptions
	var buildArgsRaw []string
	buildCmd := &cobra.Command{
		Use:   "build [OPTIONS] [SERVICE...]",
		Short: "Build or rebuild services",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := buildOpts
			opts.Services = args
			if len(buildArgsRaw) > 0 {
				opts.BuildArgs = make(map[string]*string, len(buildArgsRaw))
				for _, entry := range buildArgsRaw {
					k, v, hasEq := strings.Cut(entry, "=")
					if k == "" {
						return fmt.Errorf("invalid --build-arg %q", entry)
					}
					if hasEq {
						val := v
						opts.BuildArgs[k] = &val
					} else {
						opts.BuildArgs[k] = nil
					}
				}
			}
			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}
			return engineFor().Build(proj, opts)
		},
	}
	bf := buildCmd.Flags()
	bf.BoolVar(&buildOpts.NoCache, "no-cache", false, "Do not use cache when building the image")
	bf.BoolVar(&buildOpts.Pull, "pull", false, "Always attempt to pull a newer version of the image")
	bf.BoolVarP(&buildOpts.Quiet, "quiet", "q", false, "Don't print anything to STDOUT/STDERR")
	bf.StringArrayVar(&buildArgsRaw, "build-arg", nil, "Set build-time variables for services")

	// pull
	var pullOpts compose.PullOptions
	pullCmd := &cobra.Command{
		Use:   "pull [OPTIONS] [SERVICE...]",
		Short: "Pull service images",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := pullOpts
			opts.Services = args
			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}
			return engineFor().Pull(proj, opts)
		},
	}
	puf := pullCmd.Flags()
	puf.StringVar(&pullOpts.Policy, "policy", "always", "Apply pull policy (always|missing|never)")
	puf.BoolVar(&pullOpts.IgnorePullFailures, "ignore-pull-failures", false, "Pull what it can and ignores images with pull failures")
	puf.BoolVarP(&pullOpts.Quiet, "quiet", "q", false, "Pull without printing progress information")
	puf.BoolVar(&pullOpts.Lazy, "lazy", false, "Stream image files lazily with Cloud Files placeholders")

	// start
	startCmd := &cobra.Command{
		Use:   "start [SERVICE...]",
		Short: "Start services",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}
			return engineFor().Start(proj, compose.StartOptions{Services: args})
		},
	}

	// stop
	var stopTimeout string
	stopCmd := &cobra.Command{
		Use:   "stop [OPTIONS] [SERVICE...]",
		Short: "Stop services",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			var timeout *int
			if cmd.Flags().Changed("timeout") {
				t, err := parseStopTimeout("--timeout", stopTimeout)
				if err != nil {
					return err
				}
				timeout = t
			}
			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}
			sigCtx, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
			defer stop()
			return engineFor().Stop(sigCtx, proj, compose.StopOptions{Services: args, Timeout: timeout})
		},
	}
	stopCmd.Flags().StringVarP(&stopTimeout, "timeout", "t", "", "Specify a shutdown timeout in seconds")

	// restart
	var restartOpts compose.RestartOptions
	var restartTimeout string
	restartCmd := &cobra.Command{
		Use:   "restart [OPTIONS] [SERVICE...]",
		Short: "Restart service containers",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := restartOpts
			opts.Services = args
			if cmd.Flags().Changed("timeout") {
				t, err := parseStopTimeout("--timeout", restartTimeout)
				if err != nil {
					return err
				}
				opts.Timeout = t
			}
			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}
			sigCtx, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
			defer stop()
			return engineFor().Restart(sigCtx, proj, opts)
		},
	}
	restartCmd.Flags().StringVarP(&restartTimeout, "timeout", "t", "", "Specify a shutdown timeout in seconds")
	restartCmd.Flags().BoolVar(&restartOpts.NoDeps, "no-deps", false, "Don't restart dependent services")

	// rm
	var rmOpts compose.RmOptions
	rmCmd := &cobra.Command{
		Use:   "rm [OPTIONS] [SERVICE...]",
		Short: "Removes stopped service containers",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := rmOpts
			opts.Services = args
			proj, projName, err := loadProject(cmd, true)
			if err != nil {
				return err
			}
			return engineFor().Rm(stdcontext.Background(), proj, projName, opts)
		},
	}
	rmf := rmCmd.Flags()
	rmf.BoolVarP(&rmOpts.Force, "force", "f", false, "Don't ask to confirm removal")
	rmf.BoolVarP(&rmOpts.Stop, "stop", "s", false, "Stop the containers, if required, before removing")
	rmf.BoolVarP(&rmOpts.Volumes, "volumes", "v", false, "Remove any anonymous volumes attached to containers")
	rmf.StringArrayVar(&loadOpts.Files, "file", nil, "Compose configuration files")
	_ = rmf.MarkHidden("file")

	// exec
	var execOpts compose.ExecOptions
	execCmd := &cobra.Command{
		Use:   "exec [OPTIONS] SERVICE COMMAND [ARG...]",
		Short: "Execute a command in a running container",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := execOpts
			opts.Service = args[0]
			opts.Args = args[1:]
			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}
			code, err := engineFor().Exec(proj, opts)
			return withCode(code, err)
		},
	}
	ef := execCmd.Flags()
	ef.BoolVarP(&execOpts.Detach, "detach", "d", false, "Detached mode: Run command in the background")
	ef.BoolVarP(&execOpts.NoTTY, "no-TTY", "T", false, "Disable pseudo-TTY allocation")
	ef.StringVarP(&execOpts.User, "user", "u", "", "Run the command as this user")
	ef.StringVarP(&execOpts.Workdir, "workdir", "w", "", "Path to workdir directory for this command")
	ef.StringArrayVarP(&execOpts.Env, "env", "e", nil, "Set environment variables")
	ef.IntVar(&execOpts.Index, "index", 1, "Index of the container if service has multiple replicas")
	setNonInterspersed(execCmd)

	// run
	var runOpts compose.RunOptions
	var runPublish []string
	var runVolumes []string
	var runLabels []string
	runOpts.Interactive = true
	runCmd := &cobra.Command{
		Use:   "run [OPTIONS] SERVICE [COMMAND] [ARG...]",
		Short: "Run a one-off command on a service",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts := runOpts
			opts.Service = args[0]
			opts.Args = args[1:]
			opts.EntrypointSet = cmd.Flags().Changed("entrypoint")
			if cmd.Flags().Changed("interactive") {
				// Use flag value cleanly.
			}
			for _, p := range runPublish {
				spec, err := services.ParsePublish(p)
				if err != nil {
					return err
				}
				opts.Publish = append(opts.Publish, spec)
			}
			for _, v := range runVolumes {
				spec, err := mounts.Parse(v, true)
				if err != nil {
					return err
				}
				opts.Volumes = append(opts.Volumes, spec)
			}
			if len(runLabels) > 0 {
				opts.Labels = make(map[string]string, len(runLabels))
				for _, entry := range runLabels {
					if !validMetadataKeyValue(entry) {
						return errors.New("--label expects KEY[=VALUE] with a nonempty key and no whitespace in the key or NUL characters")
					}
					k, v, _ := strings.Cut(entry, "=")
					opts.Labels[k] = v
				}
			}

			proj, _, err := loadProject(cmd, false)
			if err != nil {
				return err
			}
			sigCtx, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
			defer stop()
			code, err := engineFor().Run(sigCtx, proj, opts)
			return withCode(code, err)
		},
	}
	rf := runCmd.Flags()
	rf.BoolVarP(&runOpts.Detach, "detach", "d", false, "Run container in background and print container ID")
	rf.BoolVar(&runOpts.Remove, "rm", false, "Automatically remove the container when it exits")
	rf.BoolVar(&runOpts.NoDeps, "no-deps", false, "Don't start linked services")
	rf.BoolVar(&runOpts.ServicePorts, "service-ports", false, "Run command with all service's ports enabled and mapped to the host")
	rf.StringArrayVarP(&runPublish, "publish", "p", nil, "Publish a container's port(s) to the host")
	rf.StringArrayVarP(&runVolumes, "volume", "v", nil, "Bind mount a volume")
	rf.StringArrayVarP(&runOpts.Env, "env", "e", nil, "Set environment variables")
	rf.StringArrayVarP(&runLabels, "label", "l", nil, "Add or override a label")
	rf.StringVar(&runOpts.Name, "name", "", "Assign a name to the container")
	rf.StringVarP(&runOpts.Workdir, "workdir", "w", "", "Working directory inside the container")
	rf.StringVarP(&runOpts.User, "user", "u", "", "Run as specified username or UID")
	rf.StringVar(&runOpts.Entrypoint, "entrypoint", "", "Override the entrypoint of the image")
	rf.BoolVarP(&runOpts.NoTTY, "no-TTY", "T", false, "Disable pseudo-TTY allocation")
	rf.BoolVarP(&runOpts.Interactive, "interactive", "i", true, "Keep STDIN open even if not attached")
	rf.BoolVar(&runOpts.Build, "build", false, "Build image before starting container")
	rf.StringVar(&loadOpts.ProjectName, "project-name", "", "Project name")
	_ = rf.MarkHidden("project-name")
	setNonInterspersed(runCmd)

	// ls
	var lsOpts compose.LsOptions
	lsCmd := &cobra.Command{
		Use:   "ls [OPTIONS]",
		Short: "List running compose projects",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			return engineFor().Ls(lsOpts)
		},
	}
	lsf := lsCmd.Flags()
	lsf.BoolVarP(&lsOpts.All, "all", "a", false, "Show all stopped Compose projects")
	lsf.BoolVarP(&lsOpts.Quiet, "quiet", "q", false, "Only display IDs")
	lsf.StringVar(&lsOpts.Format, "format", "table", "Format the output (table|json)")

	cmd.AddCommand(
		upCmd,
		downCmd,
		psCmd,
		logsCmd,
		configCmd,
		buildCmd,
		pullCmd,
		startCmd,
		stopCmd,
		restartCmd,
		rmCmd,
		execCmd,
		runCmd,
		lsCmd,
	)
	return cmd
}
