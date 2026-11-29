package run

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

// AttachOptions describes one live stream subscription. A nil DetachKeys uses
// Ctrl+P, Ctrl+Q; a pointer to an empty string disables keyboard detachment.
type AttachOptions struct {
	Container  string
	NoStdin    bool
	SigProxy   bool
	DetachKeys *string
}

func ValidateDetachKeys(value string) error { _, err := parseDetachKeys(value); return err }

func parseDetachKeys(value string) ([]byte, error) {
	if value == "" {
		return nil, nil
	}
	var keys []byte
	for _, key := range strings.Split(value, ",") {
		switch {
		case len(key) == 1 && ((key[0] >= 'a' && key[0] <= 'z') || (key[0] >= 'A' && key[0] <= 'Z')):
			keys = append(keys, key[0])
		case len(key) == 6 && strings.HasPrefix(key, "ctrl-") && ((key[5] >= 'a' && key[5] <= 'z') || strings.ContainsRune("@[\\]^_", rune(key[5]))):
			keys = append(keys, key[5]&31)
		default:
			return nil, fmt.Errorf("invalid detach key %q: use comma-separated letters or ctrl- keys", key)
		}
	}
	return keys, nil
}

func (opts AttachOptions) keys() ([]byte, error) {
	if opts.DetachKeys == nil {
		return []byte{16, 17}, nil
	}
	return parseDetachKeys(*opts.DetachKeys)
}

func attachSupported(ctx *context.Context, rec *store.ContainerRecord) error {
	if !rec.State.Running || !ctx.Store.IsContainerRunning(rec.ID) {
		return fmt.Errorf("container %s is not running", rec.ShortID())
	}
	if rec.State.Paused {
		return errors.New("container is paused; unpause it first")
	}
	if rec.State.AttachProtocol != attachProtocol {
		return errors.New("container's supervisor does not support attach; use run -d, or stop and start it with this binary")
	}
	if rec.Config.Tty && rec.State.TerminalProtocol != terminalProtocol {
		return errors.New("container's supervisor does not support ConPTY; stop and start it with this binary")
	}
	return nil
}

func Attach(ctx *context.Context, opts AttachOptions) (uint32, error) {
	if _, err := opts.keys(); err != nil {
		return 1, err
	}
	rec, op, err := lockTarget(ctx, opts.Container)
	if err != nil {
		return 1, err
	}
	defer op.Release()
	if err := attachSupported(ctx, rec); err != nil {
		return 1, err
	}
	c, response, err := dialAttachment(ctx, rec, opts, 0)
	if err != nil {
		return 1, err
	}
	defer func() { _ = c.Close() }()
	op.Release()
	return consumeAttachment(ctx, c, response, opts, nil)
}

// StartAttached subscribes before launching the child. -i also subscribes to
// output; it does not change the saved OpenStdin preference.
func StartAttached(ctx *context.Context, opts AttachOptions) (uint32, error) {
	if _, err := opts.keys(); err != nil {
		return 1, err
	}
	rec, op, err := lockTarget(ctx, opts.Container)
	if err != nil {
		return 1, err
	}
	defer op.Release()
	if ctx.Store.IsContainerRunning(rec.ID) {
		if err := attachSupported(ctx, rec); err != nil {
			return 1, err
		}
		c, response, err := dialAttachment(ctx, rec, opts, 0)
		if err != nil {
			return 1, err
		}
		defer func() { _ = c.Close() }()
		op.Release()
		return consumeAttachment(ctx, c, response, opts, nil)
	}
	rec, err = prepareStart(ctx, rec)
	if err != nil {
		return 1, err
	}
	return startAttachedRecord(ctx, rec, op, opts)
}

func startAttachedRecord(ctx *context.Context, rec *store.ContainerRecord, op *store.ContainerOperation, opts AttachOptions) (uint32, error) {
	det, ready, err := spawnSupervisor(ctx, rec, rec.RunSpec.HostCwd, true)
	if err != nil {
		recordLaunchFailure(ctx.Store, rec.ID, rec.State.RunID, err)
		return 1, err
	}
	defer win32.CloseHandle(det.Process)
	defer win32.CloseHandle(ready)
	c, response, err := dialAttachment(ctx, rec, opts, det.Process)
	if err != nil {
		// Complete the same bounded startup cancellation as an ordinary start.
		startupErr := awaitSupervisor(ctx, rec, det.Process, ready, 1)
		if startupErr != nil {
			recordLaunchFailure(ctx.Store, rec.ID, rec.State.RunID, startupErr)
			return 1, startupErr
		}
		return 1, err
	}
	defer func() { _ = c.Close() }()
	startup := make(chan error, 1)
	go func() {
		err := awaitSupervisor(ctx, rec, det.Process, ready, supervisorStartupTimeout)
		if err != nil {
			_ = c.Close()
		}
		startup <- err
	}()
	code, streamErr := consumeAttachment(ctx, c, response, opts, op.Release)
	_ = c.Close()
	if err := <-startup; err != nil {
		if !ctx.Store.IsContainerRunning(rec.ID) {
			recordLaunchFailure(ctx.Store, rec.ID, rec.State.RunID, err)
		}
		return 1, err
	}
	// Auto-removal finishes after the final exit frame. Wait for that cleanup
	// before returning to scripts that immediately reuse the container's name.
	if rec.HostConfig.AutoRemove && streamErr == nil {
		current, readErr := ctx.Store.ReadContainer(rec.ID)
		if readErr == nil && !current.State.Running {
			win32.WaitForSingleObject(det.Process, 5000)
		}
	}
	return code, streamErr
}

func dialAttachment(ctx *context.Context, rec *store.ContainerRecord, opts AttachOptions, supervisor win32.HANDLE) (*framedStream, attachResponse, error) {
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
			return nil, attachResponse{}, fmt.Errorf("connecting to container attach: %w", err)
		}
		if win32.WaitForSingleObject(supervisor, 0) != win32.WAIT_TIMEOUT {
			if updated, e := ctx.Store.ReadContainer(rec.ID); e == nil && updated.State.Error != "" {
				return nil, attachResponse{}, errors.New(updated.State.Error)
			}
			return nil, attachResponse{}, errors.New("container supervisor exited before attachment")
		}
	}
	c := &framedStream{streamConn: f}
	fail := func(err error) (*framedStream, attachResponse, error) {
		_ = c.Close()
		return nil, attachResponse{}, err
	}
	if err := c.SetDeadline(deadline); err != nil {
		return fail(err)
	}
	req := attachRequest{Protocol: attachProtocol, RunID: rec.State.RunID, Stdin: !opts.NoStdin}
	if rec.Config.Tty {
		req.Terminal = terminalProtocol
		if size := win32.ConsoleViewport(terminalOutputHandle(ctx.Stdout)); validTerminalSize(size) {
			req.Size = &size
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
		// Startup diagnostics can arrive while a cold sandbox is still being
		// prepared. Give it the same bound as awaitSupervisor, until started.
		if err := c.SetDeadline(time.Now().Add(time.Duration(supervisorStartupTimeout) * time.Millisecond)); err != nil {
			return fail(err)
		}
	}
	return c, response, nil
}

type detachFilter struct {
	keys, pending []byte
	encoded       [][]byte
	incomplete    []byte
}

func (f *detachFilter) feed(p []byte) ([]byte, bool) {
	if len(f.keys) == 0 {
		return p, false
	}
	if len(f.incomplete) != 0 {
		p = append(f.incomplete, p...)
		f.incomplete = nil
	}
	var out []byte
	for len(p) != 0 {
		size, key := 1, uint16(p[0])
		if len(p) >= 2 && p[0] == 0x1b && p[1] == '[' {
			event := parseConsoleKey(p)
			if event.incomplete {
				f.incomplete = append([]byte(nil), p...)
				break
			}
			if event.size != 0 {
				size, key = event.size, event.key
				if event.releaseOrModifier {
					if n := len(f.encoded); n > 0 && len(f.encoded[n-1])+size <= 4096 {
						f.encoded[n-1] = append(f.encoded[n-1], p[:size]...)
					} else {
						out = f.flush(out)
						out = append(out, p[:size]...)
					}
					p = p[size:]
					continue
				}
			}
		}
		raw := p[:size]
		p = p[size:]
		if key > 127 {
			out = f.flush(out)
			out = append(out, raw...)
			continue
		}
		if len(f.pending) == 0 && byte(key) != f.keys[0] {
			out = append(out, raw...)
			continue
		}
		f.pending = append(f.pending, byte(key))
		f.encoded = append(f.encoded, append([]byte(nil), raw...))
		for !bytes.HasPrefix(f.keys, f.pending) {
			out = append(out, f.encoded[0]...)
			f.pending = f.pending[1:]
			f.encoded[0] = nil
			f.encoded = f.encoded[1:]
		}
		if bytes.Equal(f.pending, f.keys) {
			f.pending = nil
			f.encoded = nil
			return out, true
		}
	}
	return out, false
}

func (f *detachFilter) flush(out []byte) []byte {
	for _, raw := range f.encoded {
		out = append(out, raw...)
	}
	out = append(out, f.incomplete...)
	f.pending, f.encoded, f.incomplete = nil, nil, nil
	return out
}

type consoleKey struct {
	size              int
	key               uint16
	releaseOrModifier bool
	incomplete        bool
}

// In Win32 input mode ConPTY sends CSI Vk;Sc;Uc;Kd;Cs;Rc_ for each event.
// Decode the character for detach matching and preserve the exact record
// for any key that is forwarded.
func parseConsoleKey(p []byte) consoleKey {
	var params [6]uint16
	field, digits := 0, 0
	for i := 2; i < len(p) && i < 40; i++ {
		c := p[i]
		switch {
		case c >= '0' && c <= '9':
			value := uint32(params[field])*10 + uint32(c-'0')
			if value > 65535 {
				return consoleKey{}
			}
			params[field] = uint16(value)
			digits++
		case c == ';' && field < len(params)-1 && digits > 0:
			field++
			digits = 0
		case c == '_' && field == len(params)-1 && digits > 0 && params[0] <= 255 && params[3] <= 1 && params[5] > 0:
			vk, key := params[0], params[2]
			modifier := vk >= 0x10 && vk <= 0x12 || vk >= 0xa0 && vk <= 0xa5
			if key == 0 && !(vk == '2' && params[4]&0x0c != 0) {
				key = 0xffff
			}
			return consoleKey{size: i + 1, key: key, releaseOrModifier: params[3] == 0 || modifier}
		default:
			return consoleKey{}
		}
	}
	return consoleKey{incomplete: len(p) < 40}
}

func consumeAttachment(ctx *context.Context, c *framedStream, response attachResponse, opts AttachOptions, onStarted func()) (uint32, error) {
	keys, _ := opts.keys()
	tty := response.Terminal == terminalProtocol
	outputHandle := terminalOutputHandle(ctx.Stdout)
	if tty {
		restore, err := enableTerminalOutput(outputHandle)
		if err != nil {
			return 1, err
		}
		defer restore()
	}
	done := make(chan struct{})
	var workers sync.WaitGroup
	var localExit atomic.Int32 // 1: keyboard detach, 2: Ctrl+C without proxy
	inputErrors := make(chan error, 1)
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	var interruptMu sync.Mutex
	var signalReady, pendingSignal bool
	sendSignal := func() {
		kind := attachTERM
		if tty {
			kind = attachInterrupt
		}
		if c.sendWithTimeout(kind, nil, attachWriteTimeout) != nil {
			_ = c.Close()
		}
	}
	interrupt := func() {
		if !opts.SigProxy {
			localExit.Store(2)
			_ = c.Close()
			return
		}
		interruptMu.Lock()
		if !signalReady {
			// The child can already be running while its state and start event
			// are being persisted. Forward the interrupt after attachStarted,
			// when the supervisor can accept it.
			pendingSignal = true
			interruptMu.Unlock()
			return
		}
		interruptMu.Unlock()
		sendSignal()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			select {
			case <-interrupts:
				interrupt()
			case <-done:
				return
			}
		}
	}()
	var stopReader, restoreInput func()
	inputDone := make(chan struct{})
	var stopInputOnce sync.Once
	stopInput := func() {
		stopInputOnce.Do(func() {
			close(inputDone)
			if stopReader != nil {
				stopReader()
			}
			if restoreInput != nil {
				restoreInput()
			}
		})
	}
	defer func() {
		close(done)
		_ = c.Close()
		stopInput()
		workers.Wait()
	}()
	inputAck := make(chan struct{}, 1)
	startInput := func() error {
		if !response.Stdin {
			return nil
		}
		h := win32.GetStdHandle(win32.STD_INPUT_HANDLE)
		reader, restore, err := enableTerminalInput(h, tty, !opts.SigProxy)
		if err != nil {
			return err
		}
		restoreInput = restore
		console := restore != nil
		frames := make(chan attachFrame, 8)
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case frame := <-frames:
					if c.sendWithTimeout(frame.kind, frame.data, attachWriteTimeout) != nil {
						_ = c.Close()
						return
					}
					select {
					case <-inputAck:
					case <-inputDone:
						return
					case <-done:
						return
					}
				case <-done:
					return
				case <-inputDone:
					return
				}
			}
		}()
		stopReader, err = startInputReader(h, func(_ <-chan struct{}) {
			fail := func(err error) {
				select {
				case inputErrors <- err:
				default:
				}
				_ = c.Close()
			}
			emit := func(kind byte, data []byte) bool {
				frame := attachFrame{kind, append([]byte(nil), data...)}
				if console {
					select {
					case frames <- frame:
						return true
					case <-done:
						return false
					case <-inputDone:
						return false
					default:
						fail(errors.New("attach console input buffer is full"))
						return false
					}
				}
				select {
				case frames <- frame:
					return true
				case <-done:
					return false
				case <-inputDone:
					return false
				}
			}
			filter := detachFilter{keys: keys}
			buf := make([]byte, 64*1024)
			for {
				select {
				case <-done:
					return
				case <-inputDone:
					return
				default:
				}
				n, readErr := reader.Read(buf)
				p := buf[:n]
				detached := false
				if console {
					p, detached = filter.feed(p)
				}
				if console && !opts.SigProxy {
					if i := bytes.IndexByte(p, 3); i >= 0 {
						if i > 0 && !emit(attachStdin, p[:i]) {
							return
						}
						interrupt()
						return
					}
				}
				if len(p) > 0 && !emit(attachStdin, p) {
					return
				}
				if detached {
					localExit.Store(1)
					_ = c.Close()
					return
				}
				if readErr != nil {
					select {
					case <-done:
						return
					case <-inputDone:
						return
					default:
					}
					if !errors.Is(readErr, io.EOF) {
						fail(readErr)
						return
					}
					if console {
						if pending := filter.flush(nil); len(pending) != 0 && !emit(attachStdin, pending) {
							return
						}
					}
					emit(attachEOF, nil)
					return
				}
			}
		})
		return err
	}
	stdout, stderr := ctx.Stdout, ctx.Stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	started := false
	for {
		kind, data, err := c.receive()
		if err != nil {
			switch localExit.Load() {
			case 1:
				return 0, nil
			case 2:
				return 130, nil
			}
			select {
			case inputErr := <-inputErrors:
				return 1, inputErr
			default:
			}
			return 1, fmt.Errorf("attach disconnected before exit status: %w", err)
		}
		switch kind {
		case attachStarted:
			if started || len(data) != 0 {
				return 1, errors.New("invalid attach start acknowledgement")
			}
			started = true
			if err := c.SetDeadline(time.Time{}); err != nil {
				return 1, err
			}
			if onStarted != nil {
				onStarted()
			}
			if err := startInput(); err != nil {
				return 1, err
			}
			if tty && validTerminalSize(win32.ConsoleViewport(outputHandle)) {
				workers.Go(func() {
					watchTerminalSize(outputHandle, win32.COORD{}, done, func(data []byte) bool {
						if c.sendWithTimeout(attachResize, data, attachWriteTimeout) != nil {
							_ = c.Close()
							return false
						}
						return true
					})
				})
			}
			interruptMu.Lock()
			signalReady = true
			pending := pendingSignal
			pendingSignal = false
			interruptMu.Unlock()
			if pending {
				sendSignal()
			}
		case attachStdout:
			_, err = stdout.Write(data)
		case attachStderr:
			_, err = stderr.Write(data)
		case attachInputAck:
			select {
			case inputAck <- struct{}{}:
			default:
				return 1, errors.New("unexpected attach stdin acknowledgement")
			}
		case attachInputClosed:
			if len(data) != 0 {
				return 1, errors.New("invalid attach stdin closure")
			}
			stopInput()
		case attachSignalError:
			_, err = fmt.Fprintf(stderr, "attach: TERM: %s\n", data)
		case attachError:
			return 1, errors.New(string(data))
		case attachExit:
			if len(data) != 4 {
				return 1, errors.New("invalid attach exit status")
			}
			return binary.LittleEndian.Uint32(data), nil
		default:
			return 1, errors.New("invalid attach response")
		}
		if err != nil {
			return 1, err
		}
	}
}
