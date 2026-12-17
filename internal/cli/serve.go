package cli

import (
	stdcontext "context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/appcontainer"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerapi"
	"github.com/quasidock/quasidock/internal/win32"
)

const defaultDockerPipe = `\\.\pipe\docker_engine`

type serveOptions struct {
	pipe         string
	host         string
	lowIntegrity bool
	background   bool
	logFile      string
}

func resolveServeEndpoint(opts serveOptions) (pipePath, npipeURL string, err error) {
	raw := opts.pipe
	if opts.host != "" {
		if opts.pipe != "" && opts.pipe != opts.host {
			return "", "", errors.New("cannot specify different values for --pipe and --host/-H")
		}
		raw = opts.host
	}
	if raw == "" {
		raw = defaultDockerPipe
	}
	return win32.NormalizePipeEndpoint(raw)
}

func newServeCmd(ctx *context.Context) *cobra.Command {
	opts := serveOptions{lowIntegrity: true}
	cmd := &cobra.Command{
		Use:   "serve [--pipe PATH | -H ENDPOINT] [--low-integrity=true|false] [--background] [--log-file PATH]",
		Short: "Serve a Docker-compatible Engine API over a Windows named pipe",
		Long: "Listen on a local Windows named pipe (default \\\\.\\pipe\\docker_engine) and serve a Docker-compatible Engine API (v" + dockerapi.APIVersion + ").\n" +
			"By default, prints the npipe:// endpoint URL once ready. Press Ctrl+C or run 'quasidock serve stop' to stop.\n" +
			"With --background, starts the server as a detached process without a console, prints the endpoint URL once ready, and returns.\n" +
			"By default, current-user Medium and Low integrity clients (including --sandbox=low containers) can connect,\n" +
			"and --sandbox=appcontainer containers opt in via -v \\\\.\\pipe\\<name>:\\\\.\\pipe\\<name> or --mount type=npipe,...",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			pipePath, npipeURL, err := resolveServeEndpoint(opts)
			if err != nil {
				return err
			}

			if opts.background {
				if cmd.Flags().Changed("log-file") {
					if opts.logFile == "" {
						return errors.New("--log-file requires a nonempty path")
					}
					// Fail here rather than silently inside the detached process.
					file, openErr := os.OpenFile(opts.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
					if openErr != nil {
						return fmt.Errorf("opening serve log: %w", openErr)
					}
					if closeErr := file.Close(); closeErr != nil {
						return fmt.Errorf("closing serve log: %w", closeErr)
					}
				}
				return startBackgroundServe(ctx, cmd.OutOrStdout(), opts, pipePath, npipeURL)
			}

			serveCtx := *ctx
			serveCtx.Env = maps.Clone(ctx.Env)
			serveCtx.Stdout = cmd.OutOrStdout()
			if serveCtx.Store != nil {
				storeCopy := *serveCtx.Store
				storeCopy.Env = serveCtx.Env
				serveCtx.Store = &storeCopy
			}
			var output io.Writer
			switch {
			case cmd.Flags().Changed("log-file"):
				if opts.logFile == "" {
					return errors.New("--log-file requires a nonempty path")
				}
				file, openErr := os.OpenFile(opts.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
				if openErr != nil {
					return fmt.Errorf("opening serve log: %w", openErr)
				}
				defer func() {
					if err != nil {
						_, _ = fmt.Fprintf(file, "error: %v\n", err)
					}
					if closeErr := file.Close(); closeErr != nil && err == nil {
						err = fmt.Errorf("closing serve log: %w", closeErr)
					}
				}()
				output = file
			}
			if output != nil {
				serveCtx.Stdout, serveCtx.Stderr = output, output
			}
			if err := openCommandStore(&serveCtx); err != nil {
				return err
			}
			serveCtx.Store.Env = serveCtx.Env
			if output != nil {
				serveCtx.Store.Diagnostics = output
				serveCtx.Store.EventWarnings = output
			}
			parent := cmd.Context()
			if parent == nil {
				parent = stdcontext.Background()
			}
			cancel, stop := signal.NotifyContext(parent, os.Interrupt)
			defer stop()
			return serveDockerPipe(cancel, &serveCtx, pipePath, npipeURL, opts.lowIntegrity, nil)
		},
	}
	cmd.Flags().StringVar(&opts.pipe, "pipe", "", `Windows named pipe path (default \\.\pipe\docker_engine)`)
	cmd.Flags().StringVarP(&opts.host, "host", "H", "", `Docker npipe endpoint or pipe path (e.g. npipe:////./pipe/docker_engine)`)
	cmd.Flags().BoolVar(&opts.lowIntegrity, "low-integrity", true, "Allow current-user --sandbox=low containers to connect to the named pipe")
	cmd.Flags().BoolVar(&opts.background, "background", false, "Run the server as a detached background process; stop it with 'serve stop'")
	cmd.Flags().StringVar(&opts.logFile, "log-file", "", "Append the endpoint and server diagnostics to a file instead of the console")
	cmd.AddCommand(newServeStopCmd(ctx))
	return cmd
}

func serveDockerPipe(cancel stdcontext.Context, ctx *context.Context, pipePath, npipeURL string, allowLow bool, network *dockerapi.NetworkBackend) error {
	capSID, err := appcontainer.PipeCapabilityString(pipePath)
	if err != nil {
		return fmt.Errorf("deriving named pipe capability: %w", err)
	}
	listener, err := win32.ListenPipeWithConfig(pipePath, win32.PipeConfig{
		AllowLowIntegrity: allowLow,
		CapabilitySIDs:    []string{capSID},
		MessageMode:       true,
	})
	if err != nil {
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			return fmt.Errorf("listen on %s: pipe is already in use or access denied (stop Docker Desktop or pass --pipe \\\\.\\pipe\\quasidock_engine): %w", pipePath, err)
		}
		return fmt.Errorf("listen on %s: %w", pipePath, err)
	}
	defer func() { _ = listener.Close() }()

	// `serve stop` signals this event; it also marks the server as ready.
	stopEvent, err := win32.CreateEvent(serveStopEventName(pipePath), true, false)
	if err != nil {
		return fmt.Errorf("creating serve stop event: %w", err)
	}
	serveCtx, stopServe := stdcontext.WithCancel(cancel)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		for serveCtx.Err() == nil {
			if win32.WaitForSingleObject(stopEvent, 100) == win32.WAIT_OBJECT_0 {
				stopServe()
				return
			}
		}
	}()
	defer func() {
		stopServe()
		<-watcherDone
		win32.CloseHandle(stopEvent)
	}()

	if _, err := fmt.Fprintln(ctx.Stdout, npipeURL); err != nil {
		return err
	}
	server := dockerapi.NewServer(ctx, network)
	return server.Serve(serveCtx, listener.NetListener())
}
