package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/catalog"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/credentials"
	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/grants"
	"github.com/quasidock/quasidock/internal/hkcu"
	"github.com/quasidock/quasidock/internal/lazy"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/mirrors"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/prompt"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/services"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/trust"
	"github.com/quasidock/quasidock/internal/version"
	"github.com/quasidock/quasidock/internal/win32"
)

func init() {
	// Quasidock launches elevated helpers and subprocesses on Windows without
	// interactive Explorer prompts.
	cobra.MousetrapHelpText = ""
	cobra.EnableTraverseRunHooks = true
}

type settingsParser struct {
	settings     run.Settings
	filesystem   []string
	nofilesystem []string
	env          []string
	ports        []string
}

func (p *settingsParser) finish() run.Settings {
	s := p.settings
	s.Filesystem = p.filesystem
	s.NoFilesystem = p.nofilesystem
	s.Env = p.env
	s.Ports = p.ports
	return s
}

type containerFlagState struct {
	opts       run.Options
	parser     settingsParser
	updates    run.UpdateOptions
	envFiles   []string
	labelFiles []string
	labels     []string
	entrypoint string
}

func bindContainerOptionsFlags(fs *pflag.FlagSet, ctx *context.Context, command string, includeVerbose bool) *containerFlagState {
	state := &containerFlagState{
		opts: run.Options{Pull: "missing"},
	}

	fs.Var(newFuncValue("NUMBER", func(val string) error {
		return parseUpdateSetting(&state.updates, "cpus", val)
	}), "cpus", "Logical CPU limit; 0 removes the limit")
	fs.VarP(newFuncValue("SIZE", func(val string) error {
		return parseUpdateSetting(&state.updates, "memory", val)
	}), "memory", "m", "Committed-memory limit; 0 removes the limit")
	fs.Var(newFuncValue("N", func(val string) error {
		return parseUpdateSetting(&state.updates, "pids-limit", val)
	}), "pids-limit", "Process limit; 0 or -1 removes the limit")
	fs.Var(newFuncValue("POLICY", func(val string) error {
		return parseUpdateSetting(&state.updates, "restart", val)
	}), "restart", "Restart policy: no, on-failure[:N], always, or unless-stopped")

	fs.Var(newFuncValue("SIGNAL", func(val string) error {
		sig, err := run.ParseKillSignal(val)
		if err != nil {
			return fmt.Errorf("--stop-signal: %w", err)
		}
		state.opts.StopSignal = sig
		return nil
	}), "stop-signal", "Signal for stop and restart: KILL or TERM")
	fs.Var(newFuncValue("SECONDS", func(val string) error {
		timeout, err := parseStopTimeout("--stop-timeout", val)
		if err != nil {
			return err
		}
		state.opts.StopTimeout = timeout
		return nil
	}), "stop-timeout", "Grace period for stop and restart in seconds (-1 waits indefinitely)")

	fs.Var(newFuncValue("NAME", func(val string) error {
		if val == "" {
			return errors.New("--name needs a value")
		}
		state.opts.Name = val
		return nil
	}), "name", "Assign a name to the container")
	fs.BoolVar(&state.opts.AutoRemove, "rm", false, "Automatically remove the container when it exits")

	if command == "create" {
		detachReject := newFuncValue("bool", func(string) error {
			return errors.New("create does not support --detach; use start to launch the container")
		})
		f := fs.VarPF(detachReject, "detach", "d", "Not supported on create")
		f.NoOptDefVal = "true"
		f.Hidden = true
	} else {
		fs.BoolVarP(&state.opts.Detach, "detach", "d", false, "Run container in background and print container ID")
	}

	fs.BoolVarP(&state.opts.Interactive, "interactive", "i", false, "Keep STDIN open")
	fs.BoolVarP(&state.opts.TTY, "tty", "t", false, "Allocate a Windows pseudoconsole at launch")

	pullVal := newFuncValue("POLICY", func(val string) error {
		if val != "missing" && val != "always" && val != "never" {
			return errors.New("--pull must be missing, always or never")
		}
		state.opts.Pull = val
		return nil
	})
	pullVal.current = "missing"
	fs.Var(pullVal, "pull", "Pull image before creating/running: missing, always, or never")

	fs.StringVar(&state.entrypoint, "entrypoint", "", "Override the entrypoint and clear the default cmd")

	fs.VarP(newFuncValue("DIR", func(val string) error {
		if val == "" || strings.ContainsRune(val, 0) {
			return errors.New("--workdir needs a nonempty value without NUL")
		}
		state.opts.Workdir = val
		return nil
	}), "workdir", "w", "Set an existing startup directory")
	fs.VarP(newFuncValue("ACCOUNT", func(val string) error {
		if val == "" || strings.ContainsRune(val, 0) {
			return errors.New("--user needs a nonempty value without NUL")
		}
		state.opts.User = val
		return nil
	}), "user", "u", "Require the current Windows account name or SID")
	fs.VarP(newFuncValue("NAME[=VALUE]", func(val string) error {
		if val == "" || strings.HasPrefix(val, "=") || strings.ContainsRune(val, '\x00') {
			return fmt.Errorf("--env expects NAME[=VALUE], got %q", val)
		}
		state.parser.env = append(state.parser.env, val)
		return nil
	}), "env", "e", "Set or inherit an environment variable")
	fs.Var(newFuncValue("FILE", func(val string) error {
		if val == "" || strings.ContainsRune(val, 0) {
			return errors.New("--env-file needs a nonempty value without NUL")
		}
		state.envFiles = append(state.envFiles, val)
		return nil
	}), "env-file", "Load environment entries from a file")
	fs.VarP(newFuncValue("KEY[=VALUE]", func(val string) error {
		if !validMetadataKeyValue(val) {
			return errors.New("--label expects KEY[=VALUE] with a nonempty key and no whitespace in the key or NUL characters")
		}
		state.labels = append(state.labels, val)
		return nil
	}), "label", "l", "Set container metadata")
	fs.Var(newFuncValue("FILE", func(val string) error {
		if val == "" || strings.ContainsRune(val, 0) {
			return errors.New("--label-file needs a nonempty value without NUL")
		}
		state.labelFiles = append(state.labelFiles, val)
		return nil
	}), "label-file", "Load container labels from a file")

	fs.VarP(newFuncValue("SPEC", func(val string) error {
		publication, err := services.ParsePublish(val)
		if err != nil {
			return err
		}
		state.opts.Publish = append(state.opts.Publish, publication)
		return nil
	}), "publish", "p", "Publish a TCP port or declared service ([IP:]HOST_PORT:PORT)")
	fs.VarP(newFuncValue("SPEC", func(val string) error {
		m, err := mounts.Parse(val, true)
		if err != nil {
			return err
		}
		state.opts.Mounts = append(state.opts.Mounts, m)
		return nil
	}), "volume", "v", "Mount a volume, host directory (${data}[/PATH]), or named pipe (\\\\.\\pipe\\NAME)")
	fs.Var(newFuncValue("SPEC", func(val string) error {
		m, err := mounts.Parse(val, false)
		if err != nil {
			return err
		}
		state.opts.Mounts = append(state.opts.Mounts, m)
		return nil
	}), "mount", "Attach a filesystem or named pipe (type=volume|bind|npipe) mount to the container")
	fs.Var(newFuncValue("TARGET[:ALIAS]", func(val string) error {
		link, err := store.ParseLinkRequest(val)
		if err != nil {
			return err
		}
		state.opts.Links = append(state.opts.Links, link)
		return nil
	}), "link", "Link to another container's declared TCP services")

	fs.Var(newFuncValue("LEVEL", func(val string) error {
		sb := oci.Sandbox(val)
		if sb != oci.SandboxSoft && sb != oci.SandboxLow && sb != oci.SandboxAppContainer {
			return errors.New("--sandbox must be soft, low or appcontainer")
		}
		state.parser.settings.Sandbox = &sb
		return nil
	}), "sandbox", "Choose the Windows sandbox: soft, low, or appcontainer")
	fs.Var(newFuncValue("BOOL", func(val string) error {
		switch val {
		case "true":
			on := true
			state.parser.settings.HighEntropyASLR = &on
		case "false":
			off := false
			state.parser.settings.HighEntropyASLR = &off
		default:
			return fmt.Errorf("--high-entropy-aslr must be true or false; got %q", val)
		}
		return nil
	}), "high-entropy-aslr", "Override 64-bit high-entropy ASLR under soft and low (true or false)")
	fs.Var(newFuncValue("LOCATION", func(val string) error {
		g := oci.ParseFsGrant(val)
		if g == nil || g.Where.Type == oci.FsGrantUnknown {
			return fmt.Errorf("--filesystem must be cwd or an absolute path; got %q", val)
		}
		state.parser.filesystem = append(state.parser.filesystem, val)
		return nil
	}), "filesystem", "Grant cwd or an absolute host path (<location>[:ro])")
	fs.Var(newFuncValue("LOCATION", func(val string) error {
		g := oci.ParseFsGrant(val)
		if g == nil || g.Where.Type == oci.FsGrantUnknown {
			return fmt.Errorf("--nofilesystem must be cwd or an absolute path; got %q", val)
		}
		if strings.HasSuffix(val, ":ro") || strings.HasSuffix(val, ":rw") {
			return errors.New("--nofilesystem takes away all access to a location; it takes no :ro or :rw")
		}
		state.parser.nofilesystem = append(state.parser.nofilesystem, val)
		return nil
	}), "nofilesystem", "Remove an image's filesystem grant")

	applyShare := func(name string, on bool) *funcValue {
		return newFuncValue("RESOURCE", func(val string) error {
			switch val {
			case "network":
				state.parser.settings.Network = &on
			case "host":
				state.parser.settings.Host = &on
			default:
				return fmt.Errorf("--%s takes network or host; got %q", name, val)
			}
			return nil
		})
	}
	fs.Var(applyShare("share", true), "share", "Grant network or host access")
	fs.Var(applyShare("unshare", false), "unshare", "Remove network or host access")
	fs.Var(newFuncValue("SERVICE=PORT", func(val string) error {
		if _, _, ok := services.ParsePort(val); !ok {
			return fmt.Errorf("--port expects <service>=<port>, a port from 1 to 65535; got %q", val)
		}
		state.parser.ports = append(state.parser.ports, val)
		return nil
	}), "port", "Override a declared service's localhost port")

	if includeVerbose {
		fs.BoolVar(&ctx.Verbose, "verbose", false, "Print runtime diagnostics")
	}

	ephemeralFlag := fs.VarPF(newFuncValue("bool", func(string) error {
		return errors.New("--ephemeral was removed; use --rm")
	}), "ephemeral", "", "")
	ephemeralFlag.NoOptDefVal = "true"
	ephemeralFlag.Hidden = true

	cmdFlag := fs.VarPF(newFuncValue("COMMAND", func(string) error {
		return errors.New("--command was removed; use --entrypoint or a command after IMAGE")
	}), "command", "", "")
	cmdFlag.Hidden = true

	return state
}

func finalizeContainerOptions(fs *pflag.FlagSet, ctx *context.Context, state *containerFlagState, posArgs []string, command string) (run.Options, error) {
	opts := state.opts
	if len(posArgs) == 0 {
		return opts, fmt.Errorf("usage: quasidock %s [OPTIONS] IMAGE [COMMAND] [ARG...]", command)
	}
	if fs.Changed("entrypoint") {
		val := state.entrypoint
		opts.Entrypoint = &val
	}
	if ctx.Store != nil && ctx.Verbose {
		ctx.Store.Verbose = true
	}
	opts.ID = posArgs[0]
	opts.Args = posArgs[1:]
	opts.Settings = state.parser.finish()
	if state.updates.NanoCPUs != nil {
		opts.Resources.NanoCPUs = *state.updates.NanoCPUs
	}
	if state.updates.Memory != nil {
		opts.Resources.Memory = *state.updates.Memory
	}
	if state.updates.PidsLimit != nil {
		opts.Resources.PidsLimit = *state.updates.PidsLimit
	}
	if state.updates.RestartPolicy != nil {
		opts.RestartPolicy = *state.updates.RestartPolicy
	}
	if opts.AutoRemove && opts.RestartPolicy.Enabled() {
		return opts, errors.New("--rm and a non-no --restart policy cannot be combined")
	}
	if err := mounts.ValidateParsedTargets(opts.Mounts); err != nil {
		return opts, err
	}
	fileEnv, err := readContainerOptionFiles("env-file", state.envFiles)
	if err != nil {
		return opts, err
	}
	opts.Settings.Env = append(fileEnv, opts.Settings.Env...)
	fileLabels, err := readContainerOptionFiles("label-file", state.labelFiles)
	if err != nil {
		return opts, err
	}
	if entries := append(fileLabels, state.labels...); len(entries) > 0 {
		opts.Labels = make(map[string]string, len(entries))
		for _, entry := range entries {
			key, value, _ := strings.Cut(entry, "=")
			opts.Labels[key] = value
		}
	}
	return opts, nil
}

func parseRunOptions(ctx *context.Context, args []string) (run.Options, error) {
	return parseContainerOptions(ctx, args, "run")
}

func parseCreateOptions(ctx *context.Context, args []string) (run.Options, error) {
	return parseContainerOptions(ctx, args, "create")
}

func parseContainerOptions(ctx *context.Context, args []string, command string) (run.Options, error) {
	fs := newFlagSet(command, false)
	state := bindContainerOptionsFlags(fs, ctx, command, true)
	if err := parseFlagSet(fs, false, args); err != nil {
		return state.opts, err
	}
	return finalizeContainerOptions(fs, ctx, state, fs.Args(), command)
}

func newRunCmd(ctx *context.Context) *cobra.Command {
	var state *containerFlagState
	cmd := &cobra.Command{
		Use:   "run [OPTIONS] IMAGE [COMMAND] [ARG...]",
		Short: "Run an image in a new container",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := finalizeContainerOptions(cmd.Flags(), ctx, state, args, "run")
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := runImage(ctx, opts)
			return withCode(code, err)
		},
	}
	state = bindContainerOptionsFlags(cmd.Flags(), ctx, "run", false)
	setNonInterspersed(cmd)
	return cmd
}

func newCreateCmd(ctx *context.Context, use string) *cobra.Command {
	var state *containerFlagState
	cmd := &cobra.Command{
		Use:   use + " [OPTIONS] IMAGE [COMMAND] [ARG...]",
		Short: "Create a new container without starting it",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := finalizeContainerOptions(cmd.Flags(), ctx, state, args, "create")
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			opts.Image, err = selectContainerImage(ctx, opts)
			if err != nil {
				return err
			}
			rec, err := run.Create(ctx, opts)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(ctx.Stdout, rec.ID)
			return err
		},
	}
	state = bindContainerOptionsFlags(cmd.Flags(), ctx, "create", false)
	setNonInterspersed(cmd)
	return cmd
}

type pullOptions struct {
	Image string
	Lazy  bool
}

func bindPullFlags(fs *pflag.FlagSet) *pullOptions {
	opts := &pullOptions{}
	fs.BoolVar(&opts.Lazy, "lazy", false, "Stream image files lazily with Cloud Files placeholders")
	yesFlag := fs.Bool("yes", false, "")
	_ = yesFlag
	if f := fs.Lookup("yes"); f != nil {
		f.Hidden = true
	}
	return opts
}

func parsePullOptions(args []string) (pullOptions, error) {
	fs := newFlagSet("pull", true)
	opts := bindPullFlags(fs)
	if err := parseFlagSet(fs, true, args); err != nil {
		return *opts, err
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return *opts, errors.New("usage error")
	}
	if err := rejectDashArgs(fs.Args(), fs.ArgsLenAtDash(), false, "usage error"); err != nil {
		return *opts, err
	}
	opts.Image = fs.Arg(0)
	return *opts, nil
}

type loginOptions struct {
	Registry      string
	Username      *string
	PasswordStdin bool
}

func doLogin(ctx *context.Context, opts loginOptions) error {
	host, err := credentials.NormalizeHost(opts.Registry)
	if err != nil {
		return fmt.Errorf("%q isn't a registry, like ghcr.io or localhost:5000", opts.Registry)
	}

	user := ""
	if opts.Username != nil && *opts.Username != "" {
		user = *opts.Username
	} else {
		u, err := prompt.ConsoleLine("Username: ", prompt.EchoInput)
		if err != nil || u == nil {
			return errors.New("login cancelled")
		}
		user = *u
	}

	secret := ""
	if opts.PasswordStdin {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("reading password from stdin: %w", err)
		}
		secret = strings.TrimRight(string(data), "\r\n")
	} else {
		pw, err := prompt.ConsoleLine("Password: ", prompt.NoEcho)
		if err != nil || pw == nil {
			return errors.New("login cancelled")
		}
		secret = *pw
	}

	// Verify against registry
	cred := credentials.Credential{
		User:   user,
		Secret: secret,
		Source: credentials.SourceCredentialManager,
	}
	check, err := registry.CheckLogin(host, cred, ctx.Verbose)
	if err == nil && check == registry.LoginRefused {
		return fmt.Errorf("%s refused the credentials; nothing was saved", host)
	}

	if err := credentials.Save(host, user, secret); err != nil {
		return err
	}
	context.Note("saved the login for %s in Windows Credential Manager (quasidock:%s)", host, host)
	return nil
}

func doLogout(ctx *context.Context, regStr string) error {
	host, err := credentials.NormalizeHost(regStr)
	if err != nil {
		return fmt.Errorf("%q isn't a registry, like ghcr.io or localhost:5000", regStr)
	}
	removed, err := credentials.Remove(host)
	if err != nil {
		return err
	}
	if removed {
		context.Note("removed the login for %s", host)
	} else {
		context.Note("no login is saved for %s", host)
	}
	return nil
}

func newLoginCmd(ctx *context.Context) *cobra.Command {
	var username string
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:   "login [--username=USER] [--password-stdin] REGISTRY",
		Short: "Save registry credentials in Windows Credential Manager",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := loginOptions{
				Registry:      args[0],
				PasswordStdin: passwordStdin,
			}
			if cmd.Flags().Changed("username") {
				opts.Username = &username
			}
			return doLogin(ctx, opts)
		},
	}
	cmd.Flags().StringVar(&username, "username", "", "Registry username")
	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "Read password from stdin")
	return cmd
}

func newLogoutCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "logout REGISTRY",
		Short: "Remove saved registry credentials",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return doLogout(ctx, args[0])
		},
	}
}

func newBuildCmd(ctx *context.Context) *cobra.Command {
	return newUnifiedBuildCmd(ctx, "build", nil)
}

func newSearchCmd(ctx *context.Context) *cobra.Command {
	var showTags bool
	cmd := &cobra.Command{
		Use:   "search [OPTIONS] [WORDS...]",
		Short: "Search the default registry's catalog",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			envReg := ""
			if ctx.Env != nil {
				envReg = ctx.Env["QUASIDOCK_REGISTRY"]
			}
			matches, err := catalog.Search(ctx.Store, envReg, args, ctx.Verbose)
			if err != nil {
				return err
			}
			if len(matches) == 0 {
				context.Note("no app in catalog matches %s", strings.Join(args, " "))
				return withCode(1, nil)
			}
			if showTags {
				fmt.Fprintf(ctx.Stdout, "%-32s %-20s %-32s %s\n", "ID", "VERSION", "TAGS", "SUMMARY")
				for _, m := range matches {
					if len(m.Entry.Versions) > 0 {
						for _, v := range m.Entry.Versions {
							tagList := strings.Join(v.Tags, ", ")
							if tagList == "" {
								tagList = v.Version
							}
							fmt.Fprintf(ctx.Stdout, "%-32s %-20s %-32s %s\n", m.Entry.ID, v.Version, tagList, v.Describe())
						}
						continue
					}
					tagList := strings.Join(m.Entry.Tags, ", ")
					if tagList == "" {
						tagList = m.Entry.Version + ", latest"
					}
					fmt.Fprintf(ctx.Stdout, "%-32s %-20s %-32s %s\n", m.Entry.ID, m.Entry.Version, tagList, m.Entry.Describe())
				}
				return nil
			}
			fmt.Fprintf(ctx.Stdout, "%-32s %-20s %s\n", "ID", "VERSION", "SUMMARY")
			for _, m := range matches {
				fmt.Fprintf(ctx.Stdout, "%-32s %-20s %s\n", m.Entry.ID, m.Entry.Version, m.Entry.Describe())
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&showTags, "tags", "a", false, "Show all published streams and tags for each app")
	return cmd
}

func newTrustCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trust",
		Short: "Manage trusted signing keys for registries",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			return trust.List(ctx.Store)
		},
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "add REGISTRY/PATH KEY",
			Short: "Trust a signing key for a registry path",
			Args:  cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(false)
				if err != nil {
					return err
				}
				defer lock.Release()
				key, added, err := trust.Add(ctx.Store, args[0], args[1])
				if err != nil {
					return err
				}
				if added {
					ctx.Note("added key %s for %s", key.Fingerprint, strings.TrimRight(args[0], "/"))
				} else {
					ctx.Note("%s already has key %s", strings.TrimRight(args[0], "/"), key.Fingerprint)
				}
				return nil
			},
		},
		&cobra.Command{
			Use:   "rm REGISTRY/PATH [FINGERPRINT]",
			Short: "Remove trusted signing keys for a registry path",
			Args:  cobra.RangeArgs(1, 2),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(false)
				if err != nil {
					return err
				}
				defer lock.Release()
				var fp *string
				if len(args) == 2 {
					fp = &args[1]
				}
				_, err = trust.Remove(ctx.Store, args[0], fp)
				return err
			},
		},
	)
	return cmd
}

func newSignatureCmd(ctx *context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "signature",
		Short: "Inspect and upload image signatures",
		Args:  cobra.NoArgs,
		RunE:  missingSubcommandRunE,
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "payload IMAGE",
			Short: "Print the signing payload for an image",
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
				payload, err := remote.SignaturePayload(ctx, args[0])
				if err != nil {
					return err
				}
				_, err = ctx.Stdout.Write(payload)
				return err
			},
		},
		&cobra.Command{
			Use:   "push IMAGE PAYLOAD SIGNATURE",
			Short: "Upload a signature for an image",
			Args:  cobra.ExactArgs(3),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := openCommandStore(ctx); err != nil {
					return err
				}
				lock, err := ctx.Store.Lock(false)
				if err != nil {
					return err
				}
				defer lock.Release()
				payload, err := os.ReadFile(args[1])
				if err != nil {
					return fmt.Errorf("reading %s: %w", args[1], err)
				}
				sigText, err := os.ReadFile(args[2])
				if err != nil {
					return fmt.Errorf("reading %s: %w", args[2], err)
				}
				return remote.PushSignature(ctx, args[0], payload, sigText)
			},
		},
		&cobra.Command{
			Use:   "check IMAGE",
			Short: "Verify an image's remote signature",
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
				image := args[0]
				envReg := ""
				if ctx.Env != nil {
					envReg = ctx.Env["QUASIDOCK_REGISTRY"]
				}
				target, err := remote.ResolveForStore(ctx.Store, envReg, image)
				if err != nil {
					return err
				}
				reg, err := registry.New(target.Ref, "pull", ctx.Verbose)
				if err != nil {
					return err
				}
				dig, err := remote.ManifestDigest(ctx, image)
				if err != nil {
					return err
				}
				check, err := remote.CheckSignature(ctx.Store, reg, target.Ref, nil, dig)
				if err != nil {
					return err
				}
				switch check.Kind {
				case remote.SigNoKey:
					return fmt.Errorf("%s: no key here for its registry", image)
				case remote.SigMissing:
					return fmt.Errorf("%s: not signed", image)
				case remote.SigWrong:
					return fmt.Errorf("%s: %s", image, check.Why)
				case remote.SigSigned:
					context.Note("%s: signed, by key %s", image, check.Fingerprint)
					return nil
				}
				return errors.New("unexpected signature check result")
			},
		},
	)
	return cmd
}

func newGrantsCmd(ctx *context.Context) *cobra.Command {
	var takeBack string
	cmd := &cobra.Command{
		Use:   "grants [APP-ID]",
		Short: "Inspect or revoke host filesystem grants",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			takeBackSet := cmd.Flags().Changed("take-back")
			if len(args) == 1 && takeBackSet {
				return errors.New("grants takes either APP-ID or --take-back PATH, not both")
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			if takeBackSet {
				return grants.TakeBackLabel(ctx, takeBack)
			}
			var id *string
			if len(args) == 1 {
				id = &args[0]
			}
			return grants.Show(ctx, id)
		},
	}
	cmd.Flags().StringVar(&takeBack, "take-back", "", "Revoke grant labels for PATH")
	return cmd
}

func newPruneCmd(ctx *context.Context) *cobra.Command {
	var opts lifecycle.PruneOptions
	cmd := &cobra.Command{
		Use:   "prune [OPTIONS]",
		Short: "Collect stopped containers, unreferenced images, and unused files",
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
			return lifecycle.Prune(ctx, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Preview removals without changing the store")
	cmd.Flags().BoolVar(&opts.Downloads, "downloads", false, "Remove cached build downloads")
	cmd.Flags().BoolVar(&opts.Data, "data", false, "Remove orphan application data")
	return cmd
}

func newRepairCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "repair",
		Short: "Settle obsolete host grants",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			lock, err := ctx.Store.Lock(false)
			if err != nil {
				return err
			}
			defer lock.Release()
			_ = hkcu.SettleLeftovers(ctx.Store, "")
			if err := grants.RepairMounts(ctx.Store); err != nil {
				return err
			}
			unsettled1, _ := grants.SettleAll(ctx)
			unsettled2, _ := grants.SettleOrphans(ctx)
			if (unsettled1 + unsettled2) > 0 {
				return withCode(1, nil)
			}
			return nil
		},
	}
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print quasidock's version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "quasidock %s\n", version.Version)
			return err
		},
	}
}

func addRetiredRootCmd(root *cobra.Command, name, replacement string) {
	root.AddCommand(&cobra.Command{
		Use:                name,
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return fmt.Errorf("%s was removed; use quasidock %s", name, replacement)
		},
	})
}

func newRootCmd(ctx *context.Context) *cobra.Command {
	var showVersion bool
	var verbose bool
	dockerHubRedirect := true
	var mirrorFlags []string

	root := &cobra.Command{
		Use:           "quasidock",
		Short:         "Run sandboxed Windows programs from OCI images using a Docker-style CLI",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.NoArgs,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if verbose {
				ctx.Verbose = true
			}
			if ctx.Store != nil && ctx.Verbose {
				ctx.Store.Verbose = true
			}
			if cmd.Flags().Changed("dockerhub-redirect") {
				if ctx.Env == nil {
					ctx.Env = make(map[string]string)
				}
				ctx.Env[mirrors.DockerHubRedirectVar] = strconv.FormatBool(dockerHubRedirect)
			}
			if len(mirrorFlags) > 0 {
				joined := strings.Join(mirrorFlags, ",")
				if _, err := mirrors.ParseEnvRules(joined); err != nil {
					return fmt.Errorf("--mirror: %w", err)
				}
				if ctx.Env == nil {
					ctx.Env = make(map[string]string)
				}
				if prev := strings.TrimSpace(ctx.Env[mirrors.RegistryMirrorsVar]); prev != "" {
					ctx.Env[mirrors.RegistryMirrorsVar] = prev + "," + joined
				} else {
					ctx.Env[mirrors.RegistryMirrorsVar] = joined
				}
			}
			if ctx.Store != nil {
				ctx.Store.Env = ctx.Env
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if showVersion {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "quasidock %s\n", version.Version)
				return err
			}
			origOut := cmd.OutOrStdout()
			cmd.SetOut(cmd.ErrOrStderr())
			_ = cmd.Help()
			cmd.SetOut(origOut)
			return withCode(1, nil)
		},
	}

	if ctx.Stdout != nil {
		root.SetOut(ctx.Stdout)
	} else {
		root.SetOut(os.Stdout)
	}
	if ctx.Stderr != nil {
		root.SetErr(ctx.Stderr)
	} else {
		root.SetErr(os.Stderr)
	}

	root.PersistentFlags().BoolVar(&verbose, "verbose", false, "Print runtime diagnostics")
	root.PersistentFlags().BoolVar(&dockerHubRedirect, "dockerhub-redirect", true, "Redirect Docker Hub pulls to the configured Quasidock registry")
	root.PersistentFlags().Var(newFuncValue("FROM=TO", func(val string) error {
		mirrorFlags = append(mirrorFlags, val)
		return nil
	}), "mirror", "Add a registry mirror or remap rule (FROM=TO)")
	root.Flags().BoolVarP(&showVersion, "version", "V", false, "Print quasidock's version")

	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if cmd == root && strings.Contains(err.Error(), "unknown shorthand flag: 'v'") {
			return errors.New("-v was removed; use quasidock --verbose")
		}
		return err
	})

	root.AddGroup(
		&cobra.Group{ID: "containers", Title: "Container Commands:"},
		&cobra.Group{ID: "images", Title: "Image Commands:"},
		&cobra.Group{ID: "management", Title: "Management Commands:"},
		&cobra.Group{ID: "extensions", Title: "Quasidock Commands:"},
	)

	addGrouped := func(groupID string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = groupID
			root.AddCommand(c)
		}
	}

	addGrouped("management",
		newBuildxCmd(ctx),
		newComposeCmd(ctx, windowsNetworkBackend),
		newContainerCmd(ctx),
		newImageCmd(ctx),
		newNetworkCmd(ctx, windowsNetworkBackend),
		newVolumeCmd(ctx),
		newSystemCmd(ctx),
	)

	addGrouped("containers",
		newRunCmd(ctx),
		newCreateCmd(ctx, "create"),
		newContainerListCmd(ctx, "ps", nil),
		newStatsCmd(ctx),
		newTopCmd(ctx),
		newPortCmd(ctx),
		newDiffCmd(ctx),
		newCpCmd(ctx),
		newCommitCmd(ctx),
		newExportCmd(ctx),
		newLogsCmd(ctx),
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
		newContainerRemoveCmd(ctx, "rm", nil),
	)

	addGrouped("images",
		newImageListCmd(ctx, "images", nil),
		newHistoryCmd(ctx),
		newPullCmd(ctx),
		newTagCmd(ctx),
		newPushCmd(ctx),
		newSaveCmd(ctx),
		newLoadCmd(ctx),
		newImportCmd(ctx),
		newImageRemoveCmd(ctx, "rmi", nil),
	)

	addGrouped("extensions",
		newInspectCmd(ctx),
		newEventsCmd(ctx),
		newServeCmd(ctx),
		newTraefikCmd(ctx),
		newConvertCmd(ctx),
		newBuildCmd(ctx),
		newSearchCmd(ctx),
		newLoginCmd(ctx),
		newLogoutCmd(ctx),
		newTrustCmd(ctx),
		newMirrorCmd(ctx),
		newSignatureCmd(ctx),
		newGrantsCmd(ctx),
		newPruneCmd(ctx),
		newRepairCmd(ctx),
		newVersionCmd(),
	)

	// Hidden internal subprocess entrypoints.
	root.AddCommand(
		&cobra.Command{
			Use:    "terminal-break-helper PID",
			Hidden: true,
			Args:   cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				pid, err := strconv.ParseUint(args[0], 10, 32)
				if err != nil || pid == 0 || run.SendTerminalBreak(uint32(pid)) != nil {
					return withCode(1, nil)
				}
				return nil
			},
		},
		&cobra.Command{
			Use:           "terminal-host-helper COLS ROWS INPUT OUTPUT CTRL_IN CTRL_OUT",
			Hidden:        true,
			SilenceErrors: true,
			SilenceUsage:  true,
			Args:          cobra.ExactArgs(6),
			RunE: func(cmd *cobra.Command, args []string) error {
				cols, err1 := strconv.ParseInt(args[0], 10, 16)
				rows, err2 := strconv.ParseInt(args[1], 10, 16)
				inH, err3 := strconv.ParseUint(args[2], 10, 64)
				outH, err4 := strconv.ParseUint(args[3], 10, 64)
				ctrlIn, err5 := strconv.ParseUint(args[4], 10, 64)
				ctrlOut, err6 := strconv.ParseUint(args[5], 10, 64)
				if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || err6 != nil {
					return withCode(1, nil)
				}
				if err := run.ServeTerminalHost(win32.COORD{X: int16(cols), Y: int16(rows)}, win32.HANDLE(inH), win32.HANDLE(outH), win32.HANDLE(ctrlIn), win32.HANDLE(ctrlOut)); err != nil {
					return withCode(1, nil)
				}
				return nil
			},
		},
		&cobra.Command{
			Use:    "network-helper PID KEY",
			Hidden: true,
			Args:   cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				pid, err := strconv.ParseUint(args[0], 10, 32)
				if err != nil {
					return err
				}
				return run.ServeNetworkHelper(uint32(pid), args[1])
			},
		},
		&cobra.Command{
			Use:    "container-supervisor HOME CONTAINER RUN_ID [attach]",
			Hidden: true,
			Args:   cobra.RangeArgs(3, 4),
			RunE: func(cmd *cobra.Command, args []string) error {
				if len(args) == 4 && args[3] != "attach" {
					return errors.New("usage: quasidock container-supervisor HOME CONTAINER RUN_ID [attach]")
				}
				_ = os.Setenv("QUASIDOCK_HOME", args[0])
				st, err := store.Open(args[0], ctx.Verbose, "")
				if err != nil {
					return err
				}
				ctx.Store = st
				ctx.Store.Verbose = ctx.Verbose
				ctx.Store.EventWarnings = ctx.Stderr
				code, err := run.Supervise(ctx, args[1], args[2], len(args) == 4)
				return withCode(code, err)
			},
		},
		&cobra.Command{
			Use:    "lazy-helper HOME DIGEST",
			Hidden: true,
			Args:   cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				_ = os.Setenv("QUASIDOCK_HOME", args[0])
				st, err := store.Open(args[0], ctx.Verbose, "")
				if err != nil {
					return err
				}
				ctx.Store = st
				return lazy.RunHelper(st, args[1], ctx.Verbose)
			},
		},
	)

	addRetiredRootCmd(root, "list", "images")
	addRetiredRootCmd(root, "info", "image info")
	addRetiredRootCmd(root, "ls", "image files")
	addRetiredRootCmd(root, "cat", "image cat")

	return root
}

func executeCobra(root *cobra.Command, args []string) (uint32, error) {
	if args == nil {
		args = []string{}
	}
	args = normalizeDispatchArgs(root, args)
	root.SetArgs(args)
	err := root.Execute()
	if err == nil {
		return 0, nil
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code, ee.err
	}
	return 1, err
}

func Dispatch(ctx *context.Context, allArgs []string) (uint32, error) {
	var prevRedirect, prevMirrors string
	var hadRedirect, hadMirrors bool
	if ctx != nil && ctx.Env != nil {
		prevRedirect, hadRedirect = ctx.Env[mirrors.DockerHubRedirectVar]
		prevMirrors, hadMirrors = ctx.Env[mirrors.RegistryMirrorsVar]
		defer func() {
			if hadRedirect {
				ctx.Env[mirrors.DockerHubRedirectVar] = prevRedirect
			} else {
				delete(ctx.Env, mirrors.DockerHubRedirectVar)
			}
			if hadMirrors {
				ctx.Env[mirrors.RegistryMirrorsVar] = prevMirrors
			} else {
				delete(ctx.Env, mirrors.RegistryMirrorsVar)
			}
			if ctx.Store != nil {
				ctx.Store.Env = ctx.Env
			}
		}()
	}
	return executeCobra(newRootCmd(ctx), allArgs)
}

func openCommandStore(ctx *context.Context) error {
	if ctx.Store != nil {
		ctx.Store.Verbose = ctx.Verbose
		ctx.Store.Env = ctx.Env
		return nil
	}
	st, err := store.Open("", ctx.Verbose, "")
	if err != nil {
		return err
	}
	st.EventWarnings = ctx.Stderr
	st.Env = ctx.Env
	ctx.Store = st
	return nil
}

// Run is the main entry point called by cmd/quasidock.
func Run(args []string) uint32 {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if eq := strings.IndexByte(kv, '='); eq != -1 {
			envMap[kv[:eq]] = kv[eq+1:]
		}
	}
	if envMap["QUASIDOCK_ID"] != "" {
		_ = environment.RestoreUser(envMap)
	}

	ctx := context.New()
	for k, v := range envMap {
		ctx.Env[k] = v
	}

	code, err := Dispatch(ctx, args)
	if err != nil {
		context.PrintStderr("error: %v\n", err)
		return 1
	}
	return code
}
