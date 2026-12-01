package cli

import (
	stdcontext "context"
	"errors"
	"fmt"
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
		Use:   "serve [--pipe PATH | -H ENDPOINT] [--low-integrity=true|false]",
		Short: "Serve a Docker-compatible Engine API over a Windows named pipe",
		Long: "Listen on a local Windows named pipe (default \\\\.\\pipe\\docker_engine) and serve a Docker-compatible Engine API (v" + dockerapi.APIVersion + ").\n" +
			"Prints the npipe:// endpoint URL once ready. Press Ctrl+C to stop.\n" +
			"By default, current-user Medium and Low integrity clients (including --sandbox=low containers) can connect,\n" +
			"and --sandbox=appcontainer containers opt in via -v \\\\.\\pipe\\<name>:\\\\.\\pipe\\<name> or --mount type=npipe,...",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pipePath, npipeURL, err := resolveServeEndpoint(opts)
			if err != nil {
				return err
			}
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			parent := cmd.Context()
			if parent == nil {
				parent = stdcontext.Background()
			}
			cancel, stop := signal.NotifyContext(parent, os.Interrupt)
			defer stop()
			return serveDockerPipe(cancel, ctx, pipePath, npipeURL, opts.lowIntegrity, nil)
		},
	}
	cmd.Flags().StringVar(&opts.pipe, "pipe", "", `Windows named pipe path (default \\.\pipe\docker_engine)`)
	cmd.Flags().StringVarP(&opts.host, "host", "H", "", `Docker npipe endpoint or pipe path (e.g. npipe:////./pipe/docker_engine)`)
	cmd.Flags().BoolVar(&opts.lowIntegrity, "low-integrity", true, "Allow current-user --sandbox=low containers to connect to the named pipe")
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

	if _, err := fmt.Fprintln(ctx.Stdout, npipeURL); err != nil {
		return err
	}
	server := dockerapi.NewServer(ctx, network)
	return server.Serve(cancel, listener.NetListener())
}
