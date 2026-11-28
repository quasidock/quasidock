package cli

import (
	"bytes"
	stdcontext "context"
	"errors"
	"io"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasidock/quasidock/internal/containercopy"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/win32"
)

const cpUsage = `usage: quasidock cp [--] CONTAINER:SOURCE HOST_DESTINATION|-
       quasidock cp [--] HOST_SOURCE|- CONTAINER:DESTINATION

Copy regular files and directories. Container / means ${data}, including declared
mounts. Use SOURCE/. to copy directory contents. - reads/writes a plain tar
archive; tar input requires an existing destination directory. Running containers
stay running. Links, ownership flags, and progress reporting are unsupported.`

func cpCommand(ctx *context.Context, args []string) (uint32, error) {
	fs := newFlagSet("cp", true)
	if err := parseFlagSet(fs, true, args); err != nil {
		return 1, err
	}
	return runCp(ctx, fs.Args(), fs.ArgsLenAtDash())
}

func runCp(ctx *context.Context, args []string, dash int) (uint32, error) {
	if len(args) != 2 {
		return 1, errors.New(cpUsage)
	}
	if err := rejectDashArgs(args, dash, true, cpUsage); err != nil {
		return 1, err
	}
	signals, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
	defer stop()
	cancel, interrupt := stdcontext.WithCancel(signals)
	defer interrupt()
	streams := &copyStreams{ctx: cancel, interrupt: interrupt, in: os.Stdin, out: ctx.Stdout}
	if args[0] == "-" {
		restore, err := streams.prepareConsoleInput()
		if err != nil {
			return 1, err
		}
		defer restore()
	}
	return runTransfer(cancel, streams, func() error {
		return containercopy.Copy(cancel, ctx.Store, args[0], args[1], streams, streams)
	})
}

func newCpCmd(ctx *context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "cp [--] SOURCE DESTINATION",
		Short: "Copy files/folders between a container and the local filesystem",
		Long:  cpUsage,
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := openCommandStore(ctx); err != nil {
				return err
			}
			code, err := runCp(ctx, args, cmd.ArgsLenAtDash())
			return withCode(code, err)
		},
	}
}

// runTransfer joins the I/O thread before returning, so cancellation cannot
// target a reused thread or outlive a transfer's cleanup.
func runTransfer(cancel stdcontext.Context, streams *copyStreams, transfer func() error) (uint32, error) {
	// Synchronous Windows console/pipe I/O cannot always be interrupted by
	// closing an os.File. Run the transfer on a dedicated cancellation thread,
	// following the attachment reader's cancellation pattern.
	ready := make(chan win32.HANDLE)
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		// Retire this thread on exit; it must not be reused while cancellation
		// can still target it. The caller closes its thread handle after joining.
		thread, err := win32.OpenCurrentThreadForCancellation()
		streams.thread = thread
		ready <- thread
		if err != nil {
			result <- err
			return
		}
		result <- transfer()
	}()
	thread := <-ready
	if thread != 0 {
		defer win32.CloseHandle(thread)
	}
	var err error
	select {
	case err = <-result:
	case <-cancel.Done():
		for {
			streams.cancelIO()
			select {
			case <-result:
				return 130, nil
			case <-time.After(time.Millisecond):
			}
		}
	}
	if cancel.Err() != nil {
		return 130, nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// Only stream I/O may be aborted. Cancelling every syscall on the transfer's
// thread can also abort the staging cleanup or lock release after a read ends.
type copyStreams struct {
	ctx       stdcontext.Context
	interrupt stdcontext.CancelFunc
	in        io.Reader
	out       io.Writer
	console   bool
	thread    win32.HANDLE
	mu        sync.Mutex
	active    bool
}

func (s *copyStreams) prepareConsoleInput() (func(), error) {
	f, ok := s.in.(*os.File)
	if !ok {
		return func() {}, nil
	}
	input := win32.HANDLE(f.Fd())
	var mode win32.DWORD
	if !win32.GetConsoleMode(input, &mode) {
		return func() {}, nil
	}
	// Process Ctrl+C as input. Processed input can end the read before the
	// console event arrives, racing signal.Stop on exit.
	if !win32.SetConsoleMode(input, mode&^(win32.ENABLE_LINE_INPUT|win32.ENABLE_ECHO_INPUT|win32.ENABLE_PROCESSED_INPUT)) {
		return nil, errors.New("setting transfer console mode failed")
	}
	s.console = true
	return func() { win32.SetConsoleMode(input, mode) }, nil
}

func (s *copyStreams) begin() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.active = true
	return nil
}

func (s *copyStreams) end() {
	s.mu.Lock()
	s.active = false
	s.mu.Unlock()
}

func (s *copyStreams) cancelIO() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		win32.CancelSynchronousIo(s.thread)
	}
}

func (s *copyStreams) Read(p []byte) (int, error) {
	if err := s.begin(); err != nil {
		return 0, err
	}
	n, err := s.in.Read(p)
	s.end()
	if s.console && bytes.IndexByte(p[:n], 3) >= 0 {
		s.interrupt()
		return 0, s.ctx.Err()
	}
	return n, err
}

func (s *copyStreams) Write(p []byte) (int, error) {
	if err := s.begin(); err != nil {
		return 0, err
	}
	n, err := s.out.Write(p)
	s.end()
	return n, err
}
