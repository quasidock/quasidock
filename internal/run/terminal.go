package run

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/win32"
)

const terminalProtocol = 1

type terminalSession struct {
	handle        uintptr
	input, output *os.File
	done          chan struct{}
	resizeReady   chan struct{}
	interrupts    chan struct{}
	size          atomic.Uint32
	draining      atomic.Bool
	workers       sync.WaitGroup
	closeOnce     sync.Once
}

func newTerminal(size win32.COORD) (*terminalSession, error) {
	if !win32.HasPseudoConsole() {
		return nil, errors.New("ConPTY is unavailable on this version of Windows")
	}
	if !validTerminalSize(size) {
		size = win32.COORD{X: 80, Y: 25}
	}
	id, err := newRunID()
	if err != nil {
		return nil, err
	}
	input, consoleInput, err := win32.ConsolePipe("\\\\.\\pipe\\quasidock-terminal-in-"+id, false)
	if err != nil {
		return nil, fmt.Errorf("opening ConPTY input: %w", err)
	}
	defer win32.CloseHandle(consoleInput)
	output, consoleOutput, err := win32.ConsolePipe("\\\\.\\pipe\\quasidock-terminal-out-"+id, true)
	if err != nil {
		_ = input.Close()
		return nil, fmt.Errorf("opening ConPTY output: %w", err)
	}
	defer win32.CloseHandle(consoleOutput)
	t := &terminalSession{
		input: input, output: output, done: make(chan struct{}),
		resizeReady: make(chan struct{}, 1), interrupts: make(chan struct{}, 1),
	}
	if hr := win32.CreatePseudoConsole(size, consoleInput, consoleOutput, 0, &t.handle); hr < 0 {
		_ = input.Close()
		_ = output.Close()
		return nil, fmt.Errorf("CreatePseudoConsole: HRESULT 0x%08x", uint32(hr))
	}
	t.workers.Add(2)
	go func() {
		defer t.workers.Done()
		for {
			select {
			case <-t.resizeReady:
				value := t.size.Load()
				_ = win32.ResizePseudoConsole(t.handle, win32.COORD{X: int16(value), Y: int16(value >> 16)})
			case <-t.done:
				return
			}
		}
	}()
	go func() {
		defer t.workers.Done()
		for {
			select {
			case <-t.interrupts:
				_, _ = t.input.Write([]byte{3})
			case <-t.done:
				return
			}
		}
	}()
	return t, nil
}

func (t *terminalSession) resize(size win32.COORD) {
	t.size.Store(uint32(uint16(size.X)) | uint32(uint16(size.Y))<<16)
	select {
	case t.resizeReady <- struct{}{}:
	default:
	}
}

func (t *terminalSession) interrupt() {
	select {
	case t.interrupts <- struct{}{}:
	default:
	}
}

// close requires either an active output pump or permission to discard output.
// The pump owns its wait and the caller joins it after closing the pseudoconsole.
func (t *terminalSession) close(drain bool) {
	t.closeOnce.Do(func() {
		close(t.done)
		if drain {
			t.draining.Store(true)
			_ = t.output.SetReadDeadline(time.Now().Add(attachWriteTimeout))
		} else {
			_ = t.output.Close()
		}
		// Closing our input handle cancels any blocked forwarding writes.
		_ = t.input.Close()
		t.workers.Wait()
		win32.ClosePseudoConsole(t.handle)
	})
}

func (t *terminalSession) pumpOutput(write func([]byte)) {
	defer t.output.Close()
	buf := make([]byte, 32*1024)
	for {
		// Bound an idle shutdown read while allowing final output to keep
		// flowing to a client that is still making progress.
		if t.draining.Load() {
			_ = t.output.SetReadDeadline(time.Now().Add(attachWriteTimeout))
		}
		n, err := t.output.Read(buf)
		if n != 0 {
			write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (t *terminalSession) sendBreak(target win32.DWORD) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := process.BuildCommandLine(exe, []string{"terminal-break-helper", strconv.FormatUint(uint64(target), 10)})
	child, err := process.Start(process.SpawnSpec{Exe: exe, CommandLine: cmd, PseudoConsole: t.handle})
	if err != nil {
		return fmt.Errorf("starting ConPTY signal helper: %w", err)
	}
	defer child.Close()
	code, exited, err := child.WaitFor(2000)
	if err != nil {
		return err
	}
	if !exited || code != 0 {
		return errors.New("ConPTY did not accept Ctrl+Break for the primary process")
	}
	return nil
}

var ignoreTerminalBreak = syscall.NewCallback(func(event uint32) uintptr {
	if event == win32.CTRL_BREAK_EVENT {
		return 1
	}
	return 0
})

// SendTerminalBreak runs in a helper launched directly into the private console.
func SendTerminalBreak(target win32.DWORD) error {
	if !win32.SetConsoleCtrlHandler(ignoreTerminalBreak, true) {
		return errors.New("setting ConPTY signal handler failed")
	}
	return win32.SendPrivateConsoleBreak(target)
}

func validTerminalSize(size win32.COORD) bool { return size.X > 0 && size.Y > 0 }

func terminalSize(data []byte) (win32.COORD, bool) {
	if len(data) != 4 {
		return win32.COORD{}, false
	}
	size := win32.COORD{X: int16(binary.LittleEndian.Uint16(data)), Y: int16(binary.LittleEndian.Uint16(data[2:]))}
	return size, validTerminalSize(size)
}

func terminalOutputHandle(stdout io.Writer) win32.HANDLE {
	if stdout == nil {
		stdout = os.Stdout
	}
	if file, ok := stdout.(*os.File); ok {
		return win32.HANDLE(file.Fd())
	}
	return 0
}

func enableTerminalOutput(handle win32.HANDLE) (func(), error) {
	var mode win32.DWORD
	if !win32.GetConsoleMode(handle, &mode) {
		return func() {}, nil
	}
	const processedOutput, vtOutput, disableNewlineAutoReturn = 1, 4, 8
	if !win32.SetConsoleMode(handle, mode|processedOutput|vtOutput|disableNewlineAutoReturn) {
		return nil, errors.New("setting virtual terminal output mode failed")
	}
	return func() { win32.SetConsoleMode(handle, mode) }, nil
}

func watchTerminalSize(handle win32.HANDLE, last win32.COORD, done <-chan struct{}, send func([]byte) bool) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			size := win32.ConsoleViewport(handle)
			if !validTerminalSize(size) || size == last {
				continue
			}
			last = size
			var data [4]byte
			binary.LittleEndian.PutUint16(data[:2], uint16(size.X))
			binary.LittleEndian.PutUint16(data[2:], uint16(size.Y))
			if !send(data[:]) {
				return
			}
		}
	}
}

func enableTerminalInput(handle win32.HANDLE, tty, localInterrupt bool) (io.Reader, func(), error) {
	var mode win32.DWORD
	if !tty || !win32.GetConsoleMode(handle, &mode) {
		return os.Stdin, nil, nil
	}
	const virtualTerminalInput = 0x0200
	raw := mode &^ (win32.ENABLE_LINE_INPUT | win32.ENABLE_ECHO_INPUT | win32.ENABLE_PROCESSED_INPUT)
	if localInterrupt {
		// ConPTY can encode Ctrl+C as a Win32 key record rather than an ETX
		// byte. Let the local console generate the interrupt for detach.
		raw |= win32.ENABLE_PROCESSED_INPUT
	}
	if !win32.SetConsoleMode(handle, raw|virtualTerminalInput) {
		return nil, nil, errors.New("setting virtual terminal input mode failed")
	}
	return &terminalInput{handle: syscall.Handle(handle)}, func() { win32.SetConsoleMode(handle, mode) }, nil
}

// ReadConsoleW preserves Ctrl+Z as a key and produces UTF-16 regardless of the
// local code page. The caller supplies a buffer large enough for one read.
type terminalInput struct {
	handle  syscall.Handle
	words   [4096]uint16
	pending uint16
}

func (r *terminalInput) Read(buf []byte) (int, error) {
	for {
		start := 0
		if r.pending != 0 {
			r.words[0] = r.pending
			start = 1
		}
		var count uint32
		if err := syscall.ReadConsole(r.handle, &r.words[start], uint32(len(r.words)-start), &count, nil); err != nil {
			return 0, err
		}
		if count == 0 {
			return 0, io.EOF
		}
		words := r.words[:int(count)+start]
		r.pending = 0
		if last := words[len(words)-1]; last >= 0xd800 && last <= 0xdbff {
			r.pending = last
			words = words[:len(words)-1]
			if len(words) == 0 {
				continue
			}
		}
		p := buf[:0]
		for _, ch := range utf16.Decode(words) {
			p = utf8.AppendRune(p, ch)
		}
		return len(p), nil
	}
}

// startInputReader owns the Windows thread so a blocked console read can be
// cancelled without closing the caller's standard handle.
func startInputReader(input win32.HANDLE, read func(done <-chan struct{})) (func(), error) {
	type threadResult struct {
		handle win32.HANDLE
		err    error
	}
	ready := make(chan threadResult, 1)
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		runtime.LockOSThread()
		handle, err := win32.OpenCurrentThreadForCancellation()
		ready <- threadResult{handle, err}
		if err == nil {
			read(done)
		}
	}()
	thread := <-ready
	if thread.err != nil {
		return nil, thread.err
	}
	return func() {
		close(done)
		defer win32.CloseHandle(thread.handle)
		for {
			// Cancellation may race with entry into ReadConsole or ReadFile.
			win32.CancelSynchronousIo(thread.handle)
			win32.CancelIoEx(input, nil)
			select {
			case <-finished:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}, nil
}
