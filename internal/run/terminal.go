package run

import (
	"encoding/binary"
	"encoding/json"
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

const (
	terminalProtocol       = 1
	jobObjectAssignProcess = 0x0001
)

type terminalHostRequest struct {
	Op            string   `json:"op"`
	Exe           string   `json:"exe,omitempty"`
	CommandLine   string   `json:"command_line,omitempty"`
	EnvBlock      []byte   `json:"env_block,omitempty"`
	Cwd           string   `json:"cwd,omitempty"`
	Mitigations   uint64   `json:"mitigations,omitempty"`
	CreationFlags uint32   `json:"creation_flags,omitempty"`
	Jobs          []uint64 `json:"jobs,omitempty"`
	Cols          int16    `json:"cols,omitempty"`
	Rows          int16    `json:"rows,omitempty"`
	TargetPID     uint32   `json:"target_pid,omitempty"`
}

type terminalHostResponse struct {
	OK    bool   `json:"ok"`
	PID   uint32 `json:"pid,omitempty"`
	Error string `json:"error,omitempty"`
}

func encodeUTF16Bytes(words []uint16) []byte {
	if len(words) == 0 {
		return nil
	}
	out := make([]byte, len(words)*2)
	for i, w := range words {
		binary.LittleEndian.PutUint16(out[i*2:], w)
	}
	return out
}

func decodeUTF16Bytes(raw []byte) []uint16 {
	if len(raw) < 2 {
		return nil
	}
	out := make([]uint16, len(raw)/2)
	for i := range out {
		out[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return out
}

type terminalSession struct {
	handle        uintptr
	helper        *process.Child
	ctrlMu        sync.Mutex
	ctrlIn        *os.File
	ctrlOut       *os.File
	ctrlEnc       *json.Encoder
	ctrlDec       *json.Decoder
	input, output *os.File
	done          chan struct{}
	resizeReady   chan struct{}
	interrupts    chan struct{}
	size          atomic.Uint32
	draining      atomic.Bool
	workers       sync.WaitGroup
	closeOnce     sync.Once
}

func newTerminal(size win32.COORD, token win32.HANDLE) (*terminalSession, error) {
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
	if token != 0 {
		exe, err := os.Executable()
		if err != nil {
			_ = input.Close()
			_ = output.Close()
			return nil, err
		}
		ctrlInR, ctrlInW, err := os.Pipe()
		if err != nil {
			_ = input.Close()
			_ = output.Close()
			return nil, err
		}
		ctrlOutR, ctrlOutW, err := os.Pipe()
		if err != nil {
			_ = ctrlInR.Close()
			_ = ctrlInW.Close()
			_ = input.Close()
			_ = output.Close()
			return nil, err
		}
		nulIn, err := os.OpenFile(`\\.\NUL`, os.O_RDONLY, 0)
		if err != nil {
			_ = ctrlInR.Close()
			_ = ctrlInW.Close()
			_ = ctrlOutR.Close()
			_ = ctrlOutW.Close()
			_ = input.Close()
			_ = output.Close()
			return nil, err
		}
		nulOut, err := os.OpenFile(`\\.\NUL`, os.O_WRONLY, 0)
		if err != nil {
			_ = nulIn.Close()
			_ = ctrlInR.Close()
			_ = ctrlInW.Close()
			_ = ctrlOutR.Close()
			_ = ctrlOutW.Close()
			_ = input.Close()
			_ = output.Close()
			return nil, err
		}
		cmd := process.BuildCommandLine(exe, []string{
			"terminal-host-helper",
			strconv.Itoa(int(size.X)),
			strconv.Itoa(int(size.Y)),
			strconv.FormatUint(uint64(consoleInput), 10),
			strconv.FormatUint(uint64(consoleOutput), 10),
			strconv.FormatUint(uint64(ctrlInR.Fd()), 10),
			strconv.FormatUint(uint64(ctrlOutW.Fd()), 10),
		})
		helper, err := process.Start(process.SpawnSpec{
			Exe:                    exe,
			CommandLine:            cmd,
			Token:                  token,
			Stdio:                  &[3]win32.HANDLE{win32.HANDLE(nulIn.Fd()), win32.HANDLE(nulOut.Fd()), win32.HANDLE(nulOut.Fd())},
			Inherit:                []win32.HANDLE{consoleInput, consoleOutput, win32.HANDLE(ctrlInR.Fd()), win32.HANDLE(ctrlOutW.Fd())},
			BreakawayOk:            true,
			CreationFlags:          win32.CREATE_NO_WINDOW,
			PreserveConsoleHandler: true,
		})
		_ = ctrlInR.Close()
		_ = ctrlOutW.Close()
		_ = nulIn.Close()
		_ = nulOut.Close()
		if err != nil {
			_ = ctrlInW.Close()
			_ = ctrlOutR.Close()
			_ = input.Close()
			_ = output.Close()
			return nil, fmt.Errorf("starting ConPTY helper: %w", err)
		}
		t.helper = helper
		t.ctrlIn = ctrlInW
		t.ctrlOut = ctrlOutR
		t.ctrlEnc = json.NewEncoder(ctrlInW)
		t.ctrlDec = json.NewDecoder(ctrlOutR)
		var ready terminalHostResponse
		if err := t.ctrlDec.Decode(&ready); err != nil || !ready.OK {
			_ = ctrlInW.Close()
			_ = ctrlOutR.Close()
			_ = input.Close()
			_ = output.Close()
			process.EndJob(helper.Job)
			helper.Close()
			if err == nil && ready.Error != "" {
				return nil, errors.New(ready.Error)
			}
			if err != nil {
				return nil, fmt.Errorf("waiting for ConPTY helper: %w", err)
			}
			return nil, errors.New("ConPTY helper failed to initialize")
		}
	} else if hr := win32.CreatePseudoConsole(size, consoleInput, consoleOutput, 0, &t.handle); hr < 0 {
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
				next := win32.COORD{X: int16(value), Y: int16(value >> 16)}
				if t.helper != nil {
					_, _ = t.ctrlCall(terminalHostRequest{Op: "resize", Cols: next.X, Rows: next.Y})
				} else {
					_ = win32.ResizePseudoConsole(t.handle, next)
				}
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

func (t *terminalSession) ctrlCall(req terminalHostRequest) (terminalHostResponse, error) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	if err := t.ctrlEnc.Encode(req); err != nil {
		return terminalHostResponse{}, err
	}
	var resp terminalHostResponse
	if err := t.ctrlDec.Decode(&resp); err != nil {
		return terminalHostResponse{}, err
	}
	return resp, nil
}

func (t *terminalSession) start(spec process.SpawnSpec) (*process.Child, error) {
	job, err := process.NewJobAllowing(spec.BreakawayOk)
	if err != nil {
		return nil, err
	}
	proc, err := t.startIn(job, spec)
	if err != nil {
		win32.CloseHandle(job)
		return nil, err
	}
	return &process.Child{Job: job, Process: proc}, nil
}

func (t *terminalSession) startIn(job win32.HANDLE, spec process.SpawnSpec) (win32.HANDLE, error) {
	if t.helper == nil {
		spec.PseudoConsole = t.handle
		return process.StartIn(job, spec)
	}
	allJobs := append(append([]win32.HANDLE(nil), spec.ParentJobs...), job)
	dupJobs := make([]uint64, 0, len(allJobs))
	self := syscall.Handle(win32.GetCurrentProcess())
	target := syscall.Handle(t.helper.Process)
	for _, j := range allJobs {
		var dup syscall.Handle
		if err := syscall.DuplicateHandle(self, syscall.Handle(j), target, &dup, jobObjectAssignProcess, false, 0); err != nil {
			for _, existing := range dupJobs {
				var unused syscall.Handle
				_ = syscall.DuplicateHandle(target, syscall.Handle(existing), 0, &unused, 0, false, syscall.DUPLICATE_CLOSE_SOURCE)
			}
			return 0, fmt.Errorf("duplicating job handle for ConPTY helper: %w", err)
		}
		dupJobs = append(dupJobs, uint64(dup))
	}
	resp, err := t.ctrlCall(terminalHostRequest{
		Op:            "start",
		Exe:           spec.Exe,
		CommandLine:   spec.CommandLine,
		EnvBlock:      encodeUTF16Bytes(spec.EnvBlock),
		Cwd:           spec.Cwd,
		Mitigations:   spec.Mitigations,
		CreationFlags: uint32(spec.CreationFlags),
		Jobs:          dupJobs,
	})
	if err != nil {
		return 0, err
	}
	if !resp.OK || resp.PID == 0 {
		if resp.Error != "" {
			return 0, errors.New(resp.Error)
		}
		return 0, errors.New("ConPTY helper failed to start process")
	}
	proc, err := win32.OpenProcess(win32.SYNCHRONIZE|win32.PROCESS_QUERY_LIMITED_INFORMATION|win32.PROCESS_TERMINATE, false, win32.DWORD(resp.PID))
	if err != nil {
		return 0, fmt.Errorf("opening process started by ConPTY helper: %w", err)
	}
	return proc, nil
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
		if t.helper != nil {
			t.ctrlMu.Lock()
			if t.ctrlEnc != nil {
				_ = t.ctrlEnc.Encode(terminalHostRequest{Op: "close"})
			}
			_ = t.ctrlIn.Close()
			_ = t.ctrlOut.Close()
			t.ctrlMu.Unlock()
			waitMs := win32.DWORD(2000)
			if drain {
				waitMs = win32.DWORD(attachWriteTimeout / time.Millisecond)
			}
			win32.WaitForSingleObject(t.helper.Process, waitMs)
			process.EndJob(t.helper.Job)
			t.helper.Close()
		} else {
			win32.ClosePseudoConsole(t.handle)
		}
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

func sendTerminalBreakInPseudoConsole(handle uintptr, target win32.DWORD) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := process.BuildCommandLine(exe, []string{"terminal-break-helper", strconv.FormatUint(uint64(target), 10)})
	child, err := process.Start(process.SpawnSpec{Exe: exe, CommandLine: cmd, PseudoConsole: handle})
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

func (t *terminalSession) sendBreak(target win32.DWORD) error {
	if t.helper != nil {
		resp, err := t.ctrlCall(terminalHostRequest{Op: "break", TargetPID: uint32(target)})
		if err != nil {
			return err
		}
		if !resp.OK {
			if resp.Error != "" {
				return errors.New(resp.Error)
			}
			return errors.New("ConPTY helper failed to send Ctrl+Break")
		}
		return nil
	}
	return sendTerminalBreakInPseudoConsole(t.handle, target)
}

// ServeTerminalHost hosts ConPTY inside a child helper so conhost inherits the
// sandbox token's integrity level instead of rejecting Low-IL console input writes.
func ServeTerminalHost(size win32.COORD, consoleInput, consoleOutput, ctrlInHandle, ctrlOutHandle win32.HANDLE) error {
	ctrlIn := os.NewFile(uintptr(ctrlInHandle), "terminal-host-in")
	defer ctrlIn.Close()
	ctrlOut := os.NewFile(uintptr(ctrlOutHandle), "terminal-host-out")
	defer ctrlOut.Close()
	win32.SetStdHandle(win32.STD_INPUT_HANDLE, 0)
	win32.SetStdHandle(win32.STD_OUTPUT_HANDLE, 0)
	win32.SetStdHandle(win32.STD_ERROR_HANDLE, 0)
	enc := json.NewEncoder(ctrlOut)
	dec := json.NewDecoder(ctrlIn)
	var hpc uintptr
	hr := win32.CreatePseudoConsole(size, consoleInput, consoleOutput, 0, &hpc)
	win32.CloseHandle(consoleInput)
	win32.CloseHandle(consoleOutput)
	if hr < 0 {
		err := fmt.Errorf("CreatePseudoConsole: HRESULT 0x%08x", uint32(hr))
		_ = enc.Encode(terminalHostResponse{Error: err.Error()})
		return err
	}
	var children []win32.HANDLE
	defer func() {
		win32.ClosePseudoConsole(hpc)
		for _, h := range children {
			win32.CloseHandle(h)
		}
	}()
	if err := enc.Encode(terminalHostResponse{OK: true}); err != nil {
		return err
	}
	startChild := func(req terminalHostRequest) (win32.HANDLE, error) {
		jobs := make([]win32.HANDLE, len(req.Jobs))
		for i, raw := range req.Jobs {
			jobs[i] = win32.HANDLE(raw)
		}
		defer func() {
			for _, j := range jobs {
				win32.CloseHandle(j)
			}
		}()
		if len(jobs) == 0 {
			return 0, errors.New("terminal host start requires a job handle")
		}
		return process.StartIn(jobs[len(jobs)-1], process.SpawnSpec{
			ParentJobs:             jobs[:len(jobs)-1],
			Exe:                    req.Exe,
			CommandLine:            req.CommandLine,
			EnvBlock:               decodeUTF16Bytes(req.EnvBlock),
			Cwd:                    req.Cwd,
			Mitigations:            req.Mitigations,
			CreationFlags:          win32.DWORD(req.CreationFlags) | win32.CREATE_BREAKAWAY_FROM_JOB,
			PseudoConsole:          hpc,
			PreserveConsoleHandler: true,
		})
	}
	for {
		var req terminalHostRequest
		if err := dec.Decode(&req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch req.Op {
		case "start":
			proc, err := startChild(req)
			if err != nil {
				if encodeErr := enc.Encode(terminalHostResponse{Error: err.Error()}); encodeErr != nil {
					return encodeErr
				}
				continue
			}
			children = append(children, proc)
			if err := enc.Encode(terminalHostResponse{OK: true, PID: uint32(win32.GetProcessId(proc))}); err != nil {
				return err
			}
		case "resize":
			_ = win32.ResizePseudoConsole(hpc, win32.COORD{X: req.Cols, Y: req.Rows})
			if err := enc.Encode(terminalHostResponse{OK: true}); err != nil {
				return err
			}
		case "break":
			err := sendTerminalBreakInPseudoConsole(hpc, win32.DWORD(req.TargetPID))
			resp := terminalHostResponse{OK: err == nil}
			if err != nil {
				resp.Error = err.Error()
			}
			if encodeErr := enc.Encode(resp); encodeErr != nil {
				return encodeErr
			}
		case "close":
			return nil
		default:
			if err := enc.Encode(terminalHostResponse{Error: "unknown terminal host operation"}); err != nil {
				return err
			}
		}
	}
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
