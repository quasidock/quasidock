package run

import (
	stdcontext "context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

// ExecStreamOptions configures a non-CLI exec session over the supervisor pipe.
type ExecStreamOptions struct {
	Container   string
	Args        []string
	Env         []string
	User        string
	Workdir     string
	Detach      bool
	Interactive bool
	TTY         bool
	NoEvents    bool
	Rows, Cols  uint16
}

// ExecStream is an active exec session connected to a container supervisor.
type ExecStream struct {
	c      *execStream
	detach bool
	stdin  bool
	tty    bool
}

// StartExecStream validates the target container, dials its exec pipe, and
// waits for supervisor launch acknowledgement before releasing the container lock.
func StartExecStream(ctx *context.Context, opts ExecStreamOptions) (*ExecStream, error) {
	return StartExecStreamContext(stdcontext.Background(), ctx, opts)
}

// StartExecStreamContext is like StartExecStream, bounded by cancel.
func StartExecStreamContext(cancel stdcontext.Context, ctx *context.Context, opts ExecStreamOptions) (*ExecStream, error) {
	if cancel == nil {
		cancel = stdcontext.Background()
	}
	if err := cancel.Err(); err != nil {
		return nil, err
	}
	if len(opts.Args) == 0 || opts.Args[0] == "" {
		return nil, errors.New("exec requires a command")
	}
	if strings.ContainsRune(opts.User, 0) {
		return nil, errors.New("--user must not contain NUL")
	}
	env, err := execEnvironment(ctx.Env, opts.Env)
	if err != nil {
		return nil, err
	}
	rec, op, err := lockTargetContext(cancel, ctx, opts.Container)
	if err != nil {
		return nil, err
	}
	defer op.Release()
	if !rec.State.Running || !ctx.Store.IsContainerRunning(rec.ID) {
		return nil, fmt.Errorf("container %s is not running", rec.ShortID())
	}
	if rec.State.Paused {
		return nil, errors.New("container is paused; unpause it first")
	}
	if rec.State.ExecProtocol != execProtocol {
		return nil, errors.New("container's running supervisor does not support exec; stop and start it with this binary")
	}
	if opts.TTY && rec.State.TerminalProtocol != terminalProtocol {
		return nil, errors.New("container's running supervisor does not support ConPTY; stop and start it with this binary")
	}
	request := execRequest{
		Protocol:    execProtocol,
		RunID:       rec.State.RunID,
		Args:        opts.Args,
		Env:         env,
		User:        opts.User,
		Workdir:     opts.Workdir,
		Detach:      opts.Detach,
		Interactive: opts.Interactive,
		TTY:         opts.TTY,
		NoEvents:    opts.NoEvents,
	}
	if opts.TTY {
		request.Terminal = terminalProtocol
		if opts.Rows > 0 && opts.Cols > 0 {
			size := win32.COORD{X: int16(opts.Cols), Y: int16(opts.Rows)}
			if validTerminalSize(size) {
				request.Size = &size
			}
		}
	}
	data, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(execStartupTimeout)
	if ctxDeadline, ok := cancel.Deadline(); ok {
		deadline = minDeadline(ctxDeadline, deadline)
	}
	pipeName := execPipeName(rec.ID, rec.State.RunID)
	var file *win32.Pipe
	for {
		if err := cancel.Err(); err != nil {
			return nil, err
		}
		attempt := minDeadline(deadline, time.Now().Add(50*time.Millisecond))
		file, err = win32.DialPipe(pipeName, attempt)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) || !time.Now().Before(deadline) {
			if cancel.Err() != nil {
				return nil, cancel.Err()
			}
			return nil, fmt.Errorf("connecting to container exec: %w", err)
		}
	}
	c := &execStream{streamConn: file}
	stopCancel := stdcontext.AfterFunc(cancel, func() { _ = c.Close() })
	defer stopCancel()
	if err := c.SetDeadline(deadline); err != nil {
		_ = c.Close()
		return nil, err
	}
	if err := c.send(execLaunch, data); err != nil {
		_ = c.Close()
		if cancel.Err() != nil {
			return nil, cancel.Err()
		}
		return nil, err
	}
	kind, resp, err := c.receive()
	if err != nil {
		_ = c.Close()
		if cancel.Err() != nil {
			return nil, cancel.Err()
		}
		return nil, fmt.Errorf("waiting for exec launch: %w", err)
	}
	if kind == execError {
		_ = c.Close()
		return nil, errors.New(string(resp))
	}
	if kind != execStarted || opts.TTY && (len(resp) != 1 || resp[0] != terminalProtocol) || !opts.TTY && len(resp) != 0 {
		_ = c.Close()
		return nil, errors.New("invalid exec launch acknowledgement")
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &ExecStream{
		c:      c,
		detach: opts.Detach,
		stdin:  opts.Interactive,
		tty:    opts.TTY,
	}, nil
}

// Resize sends a ConPTY resize frame for an active TTY exec stream.
func (s *ExecStream) Resize(rows, cols uint16) error {
	if s == nil || s.c == nil {
		return os.ErrClosed
	}
	if !s.tty {
		return nil
	}
	size := win32.COORD{X: int16(cols), Y: int16(rows)}
	if !validTerminalSize(size) {
		return errors.New("resize dimensions must be positive")
	}
	var payload [4]byte
	binary.LittleEndian.PutUint16(payload[0:2], uint16(size.X))
	binary.LittleEndian.PutUint16(payload[2:4], uint16(size.Y))
	return s.c.sendWithTimeout(execResize, payload[:], attachWriteTimeout)
}

// Close closes the underlying supervisor pipe.
func (s *ExecStream) Close() error {
	if s == nil || s.c == nil {
		return nil
	}
	return s.c.Close()
}

type readUnblocker interface {
	CloseRead() error
}

// Pump bridges stdin/stdout/stderr between an API caller and the exec pipe.
func (s *ExecStream) Pump(cancel stdcontext.Context, stdin io.Reader, onStdout, onStderr func([]byte) error) (uint32, error) {
	if s.detach {
		return 0, nil
	}
	done := make(chan struct{})
	stopCancel := stdcontext.AfterFunc(cancel, func() { _ = s.c.Close() })
	defer stopCancel()

	var wg sync.WaitGroup
	defer func() {
		close(done)
		if u, ok := stdin.(readUnblocker); ok {
			_ = u.CloseRead()
		}
		_ = s.c.Close()
		wg.Wait()
	}()

	inputAck := make(chan struct{}, 1)
	if s.stdin && stdin != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 32*1024)
			for {
				select {
				case <-done:
					return
				default:
				}
				n, err := stdin.Read(buf)
				if n > 0 {
					if sendErr := s.c.send(execStdin, buf[:n]); sendErr != nil {
						_ = s.c.Close()
						return
					}
					select {
					case <-inputAck:
					case <-done:
						return
					}
				}
				if err != nil {
					select {
					case <-done:
						return
					default:
					}
					if errors.Is(err, io.EOF) {
						_ = s.c.send(execEOF, nil)
					} else {
						_ = s.c.Close()
					}
					return
				}
			}
		}()
	}

	for {
		kind, data, err := s.c.receive()
		if err != nil {
			if cancel.Err() != nil {
				return 0, cancel.Err()
			}
			return 1, fmt.Errorf("reading exec response: %w", err)
		}
		switch kind {
		case execStdout:
			if onStdout != nil {
				if err := onStdout(data); err != nil {
					return 1, err
				}
			}
		case execStderr:
			if onStderr != nil {
				if err := onStderr(data); err != nil {
					return 1, err
				}
			}
		case execInputAck:
			select {
			case inputAck <- struct{}{}:
			default:
				return 1, errors.New("unexpected exec stdin acknowledgement")
			}
		case execExit:
			if len(data) != 4 {
				return 1, errors.New("invalid exec exit status")
			}
			return binary.LittleEndian.Uint32(data), nil
		case execError:
			return 1, errors.New(string(data))
		default:
			return 1, errors.New("invalid exec response")
		}
	}
}

// AttachStreamOptions configures a non-CLI container attach session.
type AttachStreamOptions struct {
	Stdin      bool
	Rows, Cols uint16
}

// AttachStream is a live container stream connection to the supervisor attach pipe.
type AttachStream struct {
	c        *framedStream
	response attachResponse
}

// TTY reports whether the attached container uses a ConPTY terminal.
func (a *AttachStream) TTY() bool {
	return a != nil && a.response.Terminal == terminalProtocol
}

// Stdin reports whether the supervisor accepted stdin ownership for this session.
func (a *AttachStream) Stdin() bool {
	return a != nil && a.response.Stdin
}

// Resize sends an attachResize frame to the container supervisor.
func (a *AttachStream) Resize(rows, cols uint16) error {
	if a == nil || a.c == nil {
		return os.ErrClosed
	}
	if !a.TTY() {
		return nil
	}
	size := win32.COORD{X: int16(cols), Y: int16(rows)}
	if !validTerminalSize(size) {
		return errors.New("resize dimensions must be positive")
	}
	var payload [4]byte
	binary.LittleEndian.PutUint16(payload[0:2], uint16(size.X))
	binary.LittleEndian.PutUint16(payload[2:4], uint16(size.Y))
	return a.c.sendWithTimeout(attachResize, payload[:], attachWriteTimeout)
}

// Close closes the underlying attach pipe.
func (a *AttachStream) Close() error {
	if a == nil || a.c == nil {
		return nil
	}
	return a.c.Close()
}

// DialRunningAttachStream connects to an already-running container's attach pipe.
func DialRunningAttachStream(ctx *context.Context, target string, opts AttachStreamOptions) (*AttachStream, *store.ContainerRecord, error) {
	rec, op, err := lockTarget(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	defer op.Release()
	if err := attachSupported(ctx, rec); err != nil {
		return nil, nil, err
	}
	stream, err := dialAttachStream(ctx, rec, opts, 0)
	if err != nil {
		return nil, nil, err
	}
	return stream, rec, nil
}

// DialAttachStream dials the supervisor's attach pipe for rec. When supervisor is
// non-zero (pre-start launch), it retries until the supervisor opens the pipe or exits.
func DialAttachStream(ctx *context.Context, rec *store.ContainerRecord, opts AttachStreamOptions, supervisor win32.HANDLE) (*AttachStream, error) {
	return dialAttachStream(ctx, rec, opts, supervisor)
}

func dialAttachStream(ctx *context.Context, rec *store.ContainerRecord, opts AttachStreamOptions, supervisor win32.HANDLE) (*AttachStream, error) {
	deadline := time.Now().Add(execStartupTimeout)
	var f *win32.Pipe
	var err error
	for {
		attempt := deadline
		if supervisor != 0 && time.Until(deadline) > 100*time.Millisecond {
			attempt = time.Now().Add(100 * time.Millisecond)
		}
		f, err = win32.DialPipe(attachPipeName(rec.ID, rec.State.RunID), attempt)
		if err == nil {
			break
		}
		if supervisor == 0 || !os.IsTimeout(err) || !time.Now().Before(deadline) {
			return nil, fmt.Errorf("connecting to container attach: %w", err)
		}
		if win32.WaitForSingleObject(supervisor, 0) != win32.WAIT_TIMEOUT {
			if updated, e := ctx.Store.ReadContainer(rec.ID); e == nil && updated.State.Error != "" {
				return nil, errors.New(updated.State.Error)
			}
			return nil, errors.New("container supervisor exited before attachment")
		}
	}
	c := &framedStream{streamConn: f}
	fail := func(err error) (*AttachStream, error) {
		_ = c.Close()
		return nil, err
	}
	if err := c.SetDeadline(deadline); err != nil {
		return fail(err)
	}
	req := attachRequest{Protocol: attachProtocol, RunID: rec.State.RunID, Stdin: opts.Stdin}
	if rec.Config.Tty {
		req.Terminal = terminalProtocol
		if opts.Rows > 0 && opts.Cols > 0 {
			size := win32.COORD{X: int16(opts.Cols), Y: int16(opts.Rows)}
			if validTerminalSize(size) {
				req.Size = &size
			}
		}
	}
	request, _ := json.Marshal(req)
	if err := c.send(attachHello, request); err != nil {
		return fail(err)
	}
	kind, data, err := c.receive()
	if err != nil {
		return fail(fmt.Errorf("waiting for attachment: %w", err))
	}
	if kind == attachError {
		return fail(errors.New(string(data)))
	}
	var response attachResponse
	if kind != attachReady || json.Unmarshal(data, &response) != nil || response.Terminal != req.Terminal {
		return fail(errors.New("invalid attach acknowledgement"))
	}
	if supervisor != 0 {
		if err := c.SetDeadline(time.Now().Add(time.Duration(supervisorStartupTimeout) * time.Millisecond)); err != nil {
			return fail(err)
		}
	} else {
		if err := c.SetDeadline(time.Time{}); err != nil {
			return fail(err)
		}
	}
	return &AttachStream{c: c, response: response}, nil
}

// StartContainerWithAttach launches a stopped/created container with the
// supervisor's pre-launch attach gate enabled, invokes onDial so waiting attach
// clients subscribe before child launch, and waits until the child launches.
func StartContainerWithAttach(ctx *context.Context, target string, onDial func(rec *store.ContainerRecord, supervisor win32.HANDLE) error) (*store.ContainerRecord, error) {
	rec, op, err := lockTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	defer op.Release()
	if ctx.Store.IsContainerRunning(rec.ID) {
		return rec, nil
	}
	rec, err = prepareStart(ctx, rec)
	if err != nil {
		return nil, err
	}
	det, ready, err := spawnSupervisor(ctx, rec, rec.RunSpec.HostCwd, true)
	if err != nil {
		recordLaunchFailure(ctx.Store, rec.ID, rec.State.RunID, err)
		return rec, err
	}
	defer win32.CloseHandle(det.Process)
	defer win32.CloseHandle(ready)

	if err := onDial(rec, det.Process); err != nil {
		startupErr := awaitSupervisor(ctx, rec, det.Process, ready, 1)
		if startupErr != nil {
			recordLaunchFailure(ctx.Store, rec.ID, rec.State.RunID, startupErr)
			return rec, startupErr
		}
		return rec, err
	}
	if err := awaitSupervisor(ctx, rec, det.Process, ready, supervisorStartupTimeout); err != nil {
		if !ctx.Store.IsContainerRunning(rec.ID) {
			recordLaunchFailure(ctx.Store, rec.ID, rec.State.RunID, err)
		}
		return rec, err
	}
	return ctx.Store.ReadContainer(rec.ID)
}

// Pump bridges stdout/stderr/stdin between an API caller and the attach stream.
func (a *AttachStream) Pump(cancel stdcontext.Context, stdin io.Reader, onStdout, onStderr func([]byte) error) (uint32, error) {
	done := make(chan struct{})
	inputDone := make(chan struct{})
	var inputClosedOnce sync.Once
	closeInput := func() {
		inputClosedOnce.Do(func() {
			close(inputDone)
			if u, ok := stdin.(readUnblocker); ok {
				_ = u.CloseRead()
			}
		})
	}

	stopCancel := stdcontext.AfterFunc(cancel, func() { _ = a.c.Close() })
	defer stopCancel()

	var wg sync.WaitGroup
	defer func() {
		close(done)
		closeInput()
		_ = a.c.Close()
		wg.Wait()
	}()

	inputAck := make(chan struct{}, 1)
	inputStarted := false
	startInput := func() {
		if inputStarted || !a.response.Stdin || stdin == nil {
			return
		}
		inputStarted = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 32*1024)
			for {
				select {
				case <-done:
					return
				case <-inputDone:
					return
				default:
				}
				n, readErr := stdin.Read(buf)
				if n > 0 {
					if err := a.c.sendWithTimeout(attachStdin, buf[:n], attachWriteTimeout); err != nil {
						_ = a.c.Close()
						return
					}
					select {
					case <-inputAck:
					case <-done:
						return
					case <-inputDone:
						return
					}
				}
				if readErr != nil {
					select {
					case <-done:
						return
					case <-inputDone:
						return
					default:
					}
					if errors.Is(readErr, io.EOF) {
						_ = a.c.sendWithTimeout(attachEOF, nil, attachWriteTimeout)
					} else {
						_ = a.c.Close()
					}
					return
				}
			}
		}()
	}

	for {
		kind, data, err := a.c.receive()
		if err != nil {
			if cancel.Err() != nil {
				return 0, cancel.Err()
			}
			return 0, err
		}
		switch kind {
		case attachStarted:
			if err := a.c.SetDeadline(time.Time{}); err != nil {
				return 0, err
			}
			startInput()
		case attachStdout:
			if onStdout != nil {
				if err := onStdout(data); err != nil {
					return 0, err
				}
			}
		case attachStderr:
			if onStderr != nil {
				if err := onStderr(data); err != nil {
					return 0, err
				}
			}
		case attachInputAck:
			select {
			case inputAck <- struct{}{}:
			default:
			}
		case attachInputClosed:
			closeInput()
		case attachExit:
			if len(data) != 4 {
				return 0, errors.New("invalid attach exit status")
			}
			return binary.LittleEndian.Uint32(data), nil
		case attachError:
			return 0, errors.New(string(data))
		case attachSignalError:
			// Ignore non-fatal signal warnings on API attach.
		default:
			return 0, errors.New("invalid attach frame")
		}
	}
}

// ResizeContainer resizes a running ConPTY container via its attach pipe.
func ResizeContainer(ctx *context.Context, target string, rows, cols uint16) error {
	size := win32.COORD{X: int16(cols), Y: int16(rows)}
	if !validTerminalSize(size) {
		return errors.New("resize dimensions must be positive")
	}
	stream, rec, err := DialRunningAttachStream(ctx, target, AttachStreamOptions{
		Stdin: false,
		Rows:  rows,
		Cols:  cols,
	})
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	if !rec.Config.Tty {
		return nil
	}
	return stream.Resize(rows, cols)
}

// WaitContainerCondition implements Docker's /containers/{id}/wait conditions:
// "not-running" (default), "next-exit", and "removed".
func WaitContainerCondition(cancel stdcontext.Context, ctx *context.Context, target, condition string) (uint32, error) {
	switch condition {
	case "", "not-running":
		return WaitContainer(cancel, ctx, target)
	case "next-exit":
		rec, err := ctx.Store.ResolveContainerContext(cancel, target)
		if err != nil {
			return 0, err
		}
		if rec.State.Running {
			return WaitContainer(cancel, ctx, rec.ID)
		}
		// Wait until a subsequent run exits (die event or WaitContainer once running).
		snap, err := ctx.Store.ReadEventSnapshot(cancel)
		if err != nil {
			return 0, err
		}
		cursor := snap.LastSequence
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-cancel.Done():
				return 0, cancel.Err()
			case <-ticker.C:
			}
			snap, err = ctx.Store.ReadEventSnapshot(cancel)
			if err != nil {
				return 0, err
			}
			for _, entry := range snap.Events {
				if entry.Sequence <= cursor {
					continue
				}
				if entry.Event.Type == "container" && entry.Event.Actor.ID == rec.ID && entry.Event.Action == "die" {
					if raw, ok := entry.Event.Actor.Attributes["exitCode"]; ok {
						if code, convErr := strconv.Atoi(raw); convErr == nil {
							return uint32(code), nil
						}
					}
					return 0, nil
				}
				if entry.Event.Type == "container" && entry.Event.Actor.ID == rec.ID && entry.Event.Action == "destroy" {
					return 0, nil
				}
			}
			cursor = snap.LastSequence
			current, readErr := ctx.Store.ReadContainerContext(cancel, rec.ID)
			if errors.Is(readErr, store.ErrContainerNotFound) {
				return 0, nil
			}
			if readErr == nil && current.State.Running {
				return WaitContainer(cancel, ctx, rec.ID)
			}
		}
	case "removed":
		rec, err := ctx.Store.ResolveContainerContext(cancel, target)
		if err != nil {
			return 0, err
		}
		lastCode := uint32(rec.State.ExitCode)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			current, readErr := ctx.Store.ReadContainerContext(cancel, rec.ID)
			if errors.Is(readErr, store.ErrContainerNotFound) {
				return lastCode, nil
			}
			if readErr != nil {
				return 0, readErr
			}
			lastCode = uint32(current.State.ExitCode)
			select {
			case <-cancel.Done():
				return 0, cancel.Err()
			case <-ticker.C:
			}
		}
	default:
		return 0, fmt.Errorf("invalid wait condition %q: expected not-running, next-exit, or removed", condition)
	}
}
