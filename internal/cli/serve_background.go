package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/win32"
)

const (
	serveBackgroundReadyTimeout = 30 * time.Second
	serveStopTimeout            = 30 * time.Second
	serveStopPollInterval       = 50 * time.Millisecond
)

// serveStopEventName names the manual-reset event that a running `serve`
// creates once its pipe is listening. Signaling it stops the server cleanly,
// and its existence (it disappears with the process) tells other commands that
// a server owns the pipe.
func serveStopEventName(pipePath string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(pipePath)))
	return `Local\quasidock-serve-` + hex.EncodeToString(sum[:8]) + "-stop"
}

// serveRunning reports whether a quasidock server currently owns pipePath.
func serveRunning(pipePath string) bool {
	h, err := win32.OpenEvent(serveStopEventName(pipePath), win32.SYNCHRONIZE)
	if err != nil {
		return false
	}
	win32.CloseHandle(h)
	return true
}

func newServeStopCmd(_ *context.Context) *cobra.Command {
	var opts serveOptions
	cmd := &cobra.Command{
		Use:   "stop [--pipe PATH | -H ENDPOINT]",
		Short: "Stop a running quasidock serve",
		Long: "Ask the quasidock serve process listening on a named pipe (default \\\\.\\pipe\\docker_engine) to shut down cleanly,\n" +
			"and wait until it has exited. Works for servers started in the foreground or with --background.\n" +
			"The server must have been started by the same Windows logon session.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pipePath, npipeURL, err := resolveServeEndpoint(opts)
			if err != nil {
				return err
			}
			name := serveStopEventName(pipePath)
			h, err := win32.OpenEvent(name, win32.EVENT_MODIFY_STATE|win32.SYNCHRONIZE)
			if err != nil {
				if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
					return fmt.Errorf("no quasidock serve is running on %s", npipeURL)
				}
				return fmt.Errorf("opening serve stop event: %w", err)
			}
			ok := win32.SetEvent(h)
			win32.CloseHandle(h)
			if !ok {
				return errors.New("signaling quasidock serve to stop failed")
			}

			deadline := time.Now().Add(serveStopTimeout)
			for serveRunning(pipePath) {
				if time.Now().After(deadline) {
					return fmt.Errorf("quasidock serve on %s did not stop within %s", npipeURL, serveStopTimeout)
				}
				time.Sleep(serveStopPollInterval)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "stopped %s\n", npipeURL)
			return err
		},
	}
	cmd.Flags().StringVar(&opts.pipe, "pipe", "", `Windows named pipe path (default \\.\pipe\docker_engine)`)
	cmd.Flags().StringVarP(&opts.host, "host", "H", "", `Docker npipe endpoint or pipe path (e.g. npipe:////./pipe/docker_engine)`)
	return cmd
}

// serveBackgroundArgs rebuilds the command line for the detached server. The
// resolved endpoint is passed explicitly, and registry mirror settings travel
// in the environment, so only options that are not environment-derived are
// forwarded.
func serveBackgroundArgs(ctx *context.Context, opts serveOptions, pipePath string) []string {
	var args []string
	if ctx.Verbose {
		args = append(args, "--verbose")
	}
	args = append(args, "serve", "--pipe", pipePath, "--low-integrity="+strconv.FormatBool(opts.lowIntegrity))
	if opts.logFile != "" {
		args = append(args, "--log-file", opts.logFile)
	}
	return args
}

func serveBackgroundEnv(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// startBackgroundServe launches `serve` as a detached process without a
// console, waits until it is listening, and prints the endpoint URL.
func startBackgroundServe(ctx *context.Context, out io.Writer, opts serveOptions, pipePath, npipeURL string) error {
	if serveRunning(pipePath) {
		return fmt.Errorf("a quasidock serve is already running on %s", npipeURL)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating quasidock executable: %w", err)
	}
	args := serveBackgroundArgs(ctx, opts, pipePath)
	newCommand := func(breakaway bool) *exec.Cmd {
		cmd := exec.Command(exe, args...) //nolint:gosec // G204: spawns the current executable as a detached server
		cmd.Env = serveBackgroundEnv(ctx.Env)
		flags := win32.CREATE_NEW_PROCESS_GROUP | win32.DETACHED_PROCESS
		if breakaway {
			flags |= win32.CREATE_BREAKAWAY_FROM_JOB
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: uint32(flags)}
		return cmd
	}
	cmd := newCommand(true)
	if err := cmd.Start(); err != nil {
		if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			return fmt.Errorf("starting background serve: %w", err)
		}
		// The caller's job object forbids breakaway; the server then lives as long as that job.
		cmd = newCommand(false)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("starting background serve: %w", err)
		}
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.Now().Add(serveBackgroundReadyTimeout)
	for !serveRunning(pipePath) {
		select {
		case waitErr := <-exited:
			reason := "exited"
			if waitErr != nil {
				reason = waitErr.Error()
			}
			return fmt.Errorf("background serve %s before listening on %s; run without --background or add --log-file to see why", reason, npipeURL)
		case <-time.After(serveStopPollInterval):
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			return fmt.Errorf("background serve did not start listening on %s within %s", npipeURL, serveBackgroundReadyTimeout)
		}
	}
	_, err = fmt.Fprintln(out, npipeURL)
	return err
}
