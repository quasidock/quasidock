package win32

import (
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	pipeAccessInbound         DWORD         = 1
	pipeAccessOutbound        DWORD         = 2
	pipeAccessDuplex          DWORD         = 3
	pipeRejectRemoteClients   DWORD         = 8
	fileFlagFirstPipeInstance DWORD         = 0x00080000
	pipeMaxRW                               = 1 << 30
	errorPipeBusy             syscall.Errno = 231
	errorPipeConnected        syscall.Errno = 535
)

var (
	procCreateNamedPipeW                = modKernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe                = modKernel32.NewProc("ConnectNamedPipe")
	procGetOverlappedResult             = modKernel32.NewProc("GetOverlappedResult")
	procResetEvent                      = modKernel32.NewProc("ResetEvent")
	procConvertStringSecurityDescriptor = modAdvapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
)

type pipeHalf struct {
	opMu     sync.Mutex
	event    HANDLE
	deadline time.Time
	timer    *time.Timer
	gen      uint64
	activeOv *syscall.Overlapped
	timedOut bool
}

// Pipe is an overlapped, full-duplex Windows named pipe stream. Read and Write
// may run concurrently; Close and deadline changes cancel blocked I/O without
// touching Go's shared poll.FD offset state.
type Pipe struct {
	name   string
	handle HANDLE

	mu     sync.Mutex
	active sync.WaitGroup
	closed bool
	read   pipeHalf
	write  pipeHalf
}

func newPipe(handle HANDLE, name string) *Pipe {
	p := &Pipe{name: name, handle: handle}
	runtime.SetFinalizer(p, (*Pipe).finalize)
	return p
}

func (p *Pipe) finalize() {
	_ = p.Close()
}

// Fd returns the underlying Windows pipe handle. Unlike os.File.Fd, this does
// not detach the handle from any completion port because Pipe uses per-operation
// overlapped events.
func (p *Pipe) Fd() uintptr {
	if p == nil {
		return uintptr(INVALID_HANDLE_VALUE)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return uintptr(INVALID_HANDLE_VALUE)
	}
	h := uintptr(p.handle)
	runtime.KeepAlive(p)
	return h
}

func (p *Pipe) Read(buf []byte) (int, error) {
	if p == nil {
		return 0, os.ErrInvalid
	}
	p.read.opMu.Lock()
	defer p.read.opMu.Unlock()
	if len(buf) > pipeMaxRW {
		buf = buf[:pipeMaxRW]
	}
	return p.transferLocked(&p.read, "read", buf, true)
}

func (p *Pipe) Write(buf []byte) (int, error) {
	if p == nil {
		return 0, os.ErrInvalid
	}
	p.write.opMu.Lock()
	defer p.write.opMu.Unlock()

	var ntotal int
	for {
		limit := len(buf)
		if limit-ntotal > pipeMaxRW {
			limit = ntotal + pipeMaxRW
		}
		n, err := p.transferLocked(&p.write, "write", buf[ntotal:limit], false)
		ntotal += n
		if ntotal == len(buf) || err != nil {
			return ntotal, err
		}
		if n == 0 {
			return ntotal, &os.PathError{Op: "write", Path: p.name, Err: io.ErrShortWrite}
		}
	}
}

func (p *Pipe) transferLocked(h *pipeHalf, op string, buf []byte, isRead bool) (int, error) {
	var ov syscall.Overlapped
	var qty uint32
	var pins runtime.Pinner
	pins.Pin(&ov)
	pins.Pin(&qty)
	if len(buf) > 0 {
		pins.Pin(&buf[0])
	}
	defer pins.Unpin()

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, &os.PathError{Op: op, Path: p.name, Err: os.ErrClosed}
	}
	if !h.deadline.IsZero() && !time.Now().Before(h.deadline) {
		p.mu.Unlock()
		return 0, &os.PathError{Op: op, Path: p.name, Err: os.ErrDeadlineExceeded}
	}
	if len(buf) == 0 {
		p.mu.Unlock()
		return 0, nil
	}
	if h.event == 0 {
		ev, evErr := CreateEvent("", true, false)
		if evErr != nil {
			p.mu.Unlock()
			return 0, &os.PathError{Op: op, Path: p.name, Err: evErr}
		}
		h.event = ev
	}
	if ok, _, resetErr := procResetEvent.Call(h.event); ok == 0 {
		p.mu.Unlock()
		return 0, &os.PathError{Op: op, Path: p.name, Err: resetErr}
	}
	event := h.event
	// Low bit suppresses completion-port delivery even if duplicated to another process.
	ov.HEvent = syscall.Handle(event | 1)
	h.activeOv = &ov
	h.timedOut = false
	p.active.Add(1)

	var err error
	if isRead {
		err = syscall.ReadFile(syscall.Handle(p.handle), buf, &qty, &ov)
	} else {
		err = syscall.WriteFile(syscall.Handle(p.handle), buf, &qty, &ov)
	}
	if !errors.Is(err, syscall.ERROR_IO_PENDING) {
		closed := p.closed
		deadline := h.deadline
		h.activeOv = nil
		h.timedOut = false
		p.mu.Unlock()
		p.active.Done()
		return p.finishTransfer(op, isRead, int(qty), err, closed, false, deadline)
	}
	p.mu.Unlock()

	var waitFlag uintptr
	if WaitForSingleObject(event, INFINITE) != WAIT_OBJECT_0 {
		waitFlag = 1
	}
	ok, _, waitErr := procGetOverlappedResult.Call(p.handle, uintptr(unsafe.Pointer(&ov)), uintptr(unsafe.Pointer(&qty)), waitFlag)
	if ok != 0 {
		err = nil
	} else {
		err = waitErr
	}

	p.mu.Lock()
	closed := p.closed
	timedOut := h.timedOut
	deadline := h.deadline
	h.activeOv = nil
	h.timedOut = false
	p.mu.Unlock()
	p.active.Done()
	return p.finishTransfer(op, isRead, int(qty), err, closed, timedOut, deadline)
}

func (p *Pipe) finishTransfer(op string, isRead bool, n int, err error, closed, timedOut bool, deadline time.Time) (int, error) {
	if err == nil {
		if isRead && n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
	if errors.Is(err, syscall.ERROR_OPERATION_ABORTED) {
		if closed {
			err = os.ErrClosed
		} else if timedOut || (!deadline.IsZero() && !time.Now().Before(deadline)) {
			err = os.ErrDeadlineExceeded
		}
		return n, &os.PathError{Op: op, Path: p.name, Err: err}
	}
	if isRead && (errors.Is(err, syscall.ERROR_HANDLE_EOF) || errors.Is(err, syscall.ERROR_BROKEN_PIPE)) {
		return n, io.EOF
	}
	return n, &os.PathError{Op: op, Path: p.name, Err: err}
}

func (p *Pipe) SetDeadline(t time.Time) error {
	return p.setDeadlines("setdeadline", t, &p.read, &p.write)
}

func (p *Pipe) SetReadDeadline(t time.Time) error {
	return p.setDeadlines("setreaddeadline", t, &p.read)
}

func (p *Pipe) SetWriteDeadline(t time.Time) error {
	return p.setDeadlines("setwritedeadline", t, &p.write)
}

func (p *Pipe) setDeadlines(op string, t time.Time, halves ...*pipeHalf) error {
	if p == nil {
		return os.ErrInvalid
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return &os.PathError{Op: op, Path: p.name, Err: os.ErrClosed}
	}
	for _, h := range halves {
		p.setHalfDeadlineLocked(h, t)
	}
	return nil
}

func (p *Pipe) setHalfDeadlineLocked(h *pipeHalf, t time.Time) {
	h.deadline = t
	h.gen++
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	if t.IsZero() {
		return
	}
	d := time.Until(t)
	if d <= 0 {
		if h.activeOv != nil {
			h.timedOut = true
			CancelIoEx(p.handle, (*OVERLAPPED)(unsafe.Pointer(h.activeOv)))
		}
		return
	}
	gen := h.gen
	h.timer = time.AfterFunc(d, func() { p.expireHalf(h, gen) })
}

func (p *Pipe) expireHalf(h *pipeHalf, gen uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || h.gen != gen {
		return
	}
	if h.activeOv != nil {
		h.timedOut = true
		CancelIoEx(p.handle, (*OVERLAPPED)(unsafe.Pointer(h.activeOv)))
	}
}

func (p *Pipe) Close() error {
	if p == nil {
		return os.ErrInvalid
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return &os.PathError{Op: "close", Path: p.name, Err: os.ErrClosed}
	}
	p.closed = true
	for _, h := range []*pipeHalf{&p.read, &p.write} {
		h.gen++
		if h.timer != nil {
			h.timer.Stop()
			h.timer = nil
		}
		if h.activeOv != nil {
			CancelIoEx(p.handle, (*OVERLAPPED)(unsafe.Pointer(h.activeOv)))
		}
	}
	p.mu.Unlock()

	p.active.Wait()
	runtime.SetFinalizer(p, nil)

	closeErr := syscall.CloseHandle(syscall.Handle(p.handle))
	for _, h := range []*pipeHalf{&p.read, &p.write} {
		if h.event != 0 {
			CloseHandle(h.event)
			h.event = 0
		}
	}
	if closeErr != nil {
		return &os.PathError{Op: "close", Path: p.name, Err: closeErr}
	}
	return nil
}

// PipeListener serves local, current-user-only, overlapped byte streams. Pipes
// returned by Accept and DialPipe cancel blocked I/O on Close and deadlines.
type PipeListener struct {
	mu        sync.Mutex
	name      string
	sd        uintptr
	pending   HANDLE
	accepting bool
	closed    bool
}

func ListenPipe(name string) (*PipeListener, error) {
	sd, err := localPipeSecurity()
	if err != nil {
		return nil, err
	}
	l := &PipeListener{name: name, sd: sd}
	l.pending, err = l.create(true)
	if err != nil {
		LocalFree(sd)
		return nil, err
	}
	return l, nil
}

func localPipeSecurity() (uintptr, error) {
	token, err := OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY)
	if err != nil {
		return 0, err
	}
	defer CloseHandle(token)
	sidBytes, userSid, err := GetTokenUserSid(token)
	if err != nil {
		return 0, err
	}
	sid, err := ConvertSidToStringSid(userSid)
	runtime.KeepAlive(sidBytes)
	if err != nil {
		return 0, err
	}
	var sd uintptr
	sddl := UTF16Ptr("D:P(A;;GA;;;" + sid + ")")
	if ok, _, err := procConvertStringSecurityDescriptor.Call(uintptr(unsafe.Pointer(sddl)), 1, uintptr(unsafe.Pointer(&sd)), 0); ok == 0 {
		return 0, err
	}
	return sd, nil
}

// ConsolePipe gives ConPTY a synchronous handle and its host a cancellable
// handle at the opposite end. Neither handle is inheritable by the payload.
func ConsolePipe(name string, hostReads bool) (*os.File, HANDLE, error) {
	sd, err := localPipeSecurity()
	if err != nil {
		return nil, 0, err
	}
	defer LocalFree(sd)
	access, peerAccess := pipeAccessOutbound, GENERIC_READ
	if hostReads {
		access, peerAccess = pipeAccessInbound, GENERIC_WRITE
	}
	sec := SECURITY_ATTRIBUTES{NLength: DWORD(unsafe.Sizeof(SECURITY_ATTRIBUTES{})), LpSecurityDescriptor: sd}
	flags := access | FILE_FLAG_OVERLAPPED | fileFlagFirstPipeInstance
	path := UTF16Ptr(name)
	host, _, createErr := procCreateNamedPipeW.Call(uintptr(unsafe.Pointer(path)), uintptr(flags), uintptr(pipeRejectRemoteClients), 1, 64*1024, 64*1024, 0, uintptr(unsafe.Pointer(&sec)))
	if host == INVALID_HANDLE_VALUE {
		return nil, 0, createErr
	}
	peer, err := CreateFile(name, peerAccess, 0, nil, OPEN_EXISTING, 0, 0)
	if err != nil {
		CloseHandle(host)
		return nil, 0, err
	}
	// CreateFile connected the peer before either end can be used.
	return os.NewFile(host, name), peer, nil
}

func (l *PipeListener) create(first bool) (HANDLE, error) {
	sec := SECURITY_ATTRIBUTES{NLength: DWORD(unsafe.Sizeof(SECURITY_ATTRIBUTES{})), LpSecurityDescriptor: l.sd}
	flags := pipeAccessDuplex | FILE_FLAG_OVERLAPPED
	if first {
		flags |= fileFlagFirstPipeInstance
	}
	name := UTF16Ptr(l.name)
	h, _, err := procCreateNamedPipeW.Call(uintptr(unsafe.Pointer(name)), uintptr(flags), uintptr(pipeRejectRemoteClients), 255, 64*1024, 64*1024, 0, uintptr(unsafe.Pointer(&sec)))
	if h == INVALID_HANDLE_VALUE {
		return 0, err
	}
	return h, nil
}

// Accept must be called by only one goroutine. Close may run concurrently.
func (l *PipeListener) Accept() (*Pipe, error) {
	event, err := CreateEvent("", true, false)
	if err != nil {
		return nil, err
	}
	defer CloseHandle(event)
	ov := OVERLAPPED{HEvent: event}
	var transferred DWORD
	var pins runtime.Pinner
	pins.Pin(&ov)
	pins.Pin(&transferred)
	defer pins.Unpin()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, os.ErrClosed
	}
	h := l.pending
	l.accepting = true
	ok, _, connectErr := procConnectNamedPipe.Call(h, uintptr(unsafe.Pointer(&ov)))
	l.mu.Unlock()
	if ok == 0 && errors.Is(connectErr, syscall.ERROR_IO_PENDING) {
		WaitForSingleObject(event, INFINITE)
		ok, _, connectErr = procGetOverlappedResult.Call(h, uintptr(unsafe.Pointer(&ov)), uintptr(unsafe.Pointer(&transferred)), 1)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accepting = false
	l.pending = 0
	if l.closed || (ok == 0 && !errors.Is(connectErr, errorPipeConnected)) {
		CloseHandle(h)
		if l.closed {
			return nil, os.ErrClosed
		}
		return nil, connectErr
	}
	l.pending, err = l.create(false)
	if err != nil {
		CloseHandle(h)
		return nil, err
	}
	return newPipe(h, l.name), nil
}

func (l *PipeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		if l.accepting {
			CancelIoEx(l.pending, nil)
		} else if l.pending != 0 {
			CloseHandle(l.pending)
			l.pending = 0
		}
		LocalFree(l.sd)
	}
	return nil
}

func DialPipe(name string, deadline time.Time) (*Pipe, error) {
	return dialPipe(name, deadline, 0)
}

// DialPipeIdentification lets the server identify the client without granting
// it an impersonation token. Elevated clients use this on user-owned pipes.
func DialPipeIdentification(name string, deadline time.Time) (*Pipe, error) {
	const securityIdentification = 0x00110000 // SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION
	return dialPipe(name, deadline, securityIdentification)
}

func dialPipe(name string, deadline time.Time, securityFlags DWORD) (*Pipe, error) {
	for {
		h, err := CreateFile(name, GENERIC_READ|GENERIC_WRITE, 0, nil, OPEN_EXISTING, FILE_FLAG_OVERLAPPED|securityFlags, 0)
		if err == nil {
			return newPipe(h, name), nil
		}
		if !errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) && !errors.Is(err, errorPipeBusy) {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return nil, os.ErrDeadlineExceeded
		}
		time.Sleep(10 * time.Millisecond)
	}
}
