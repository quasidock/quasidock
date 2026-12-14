package win32

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	pipeAccessInbound         DWORD         = 1
	pipeAccessOutbound        DWORD         = 2
	pipeAccessDuplex          DWORD         = 3
	pipeReadmodeMessage       DWORD         = 2
	pipeTypeMessage           DWORD         = 4
	pipeRejectRemoteClients   DWORD         = 8
	fileFlagFirstPipeInstance DWORD         = 0x00080000
	pipeMaxRW                               = 1 << 30
	errorPipeBusy             syscall.Errno = 231
	errorMoreData             syscall.Errno = 234
	errorPipeConnected        syscall.Errno = 535
)

var (
	procCreateNamedPipeW                = modKernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe                = modKernel32.NewProc("ConnectNamedPipe")
	procSetNamedPipeHandleState         = modKernel32.NewProc("SetNamedPipeHandleState")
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

type pipeAddr string

func (a pipeAddr) Network() string { return "npipe" }
func (a pipeAddr) String() string  { return string(a) }

// Pipe is an overlapped, full-duplex Windows named pipe stream. Read and Write
// may run concurrently; Close and deadline changes cancel blocked I/O without
// touching Go's shared poll.FD offset state.
type Pipe struct {
	name        string
	handle      HANDLE
	messageMode bool

	mu          sync.Mutex
	active      sync.WaitGroup
	closed      bool
	writeClosed bool
	readEOF     bool
	read        pipeHalf
	write       pipeHalf
}

func newPipe(handle HANDLE, name string, messageMode bool) *Pipe {
	p := &Pipe{name: name, handle: handle, messageMode: messageMode}
	runtime.SetFinalizer(p, (*Pipe).finalize)
	return p
}

func (p *Pipe) LocalAddr() net.Addr {
	if p == nil {
		return pipeAddr("")
	}
	return pipeAddr(p.name)
}

func (p *Pipe) RemoteAddr() net.Addr {
	if p == nil {
		return pipeAddr("")
	}
	return pipeAddr(p.name)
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
	if p.readEOF {
		return 0, io.EOF
	}
	if len(buf) > pipeMaxRW {
		buf = buf[:pipeMaxRW]
	}
	n, err := p.transferLocked(&p.read, "read", buf, true, false)
	if errors.Is(err, io.EOF) {
		p.readEOF = true
	}
	return n, err
}

func (p *Pipe) opErr(op string, err error) error {
	return &net.OpError{Op: op, Net: "npipe", Addr: pipeAddr(p.name), Err: err}
}

func (p *Pipe) Write(buf []byte) (int, error) {
	if p == nil {
		return 0, os.ErrInvalid
	}
	p.write.opMu.Lock()
	defer p.write.opMu.Unlock()
	if p.writeClosed {
		return 0, p.opErr("write", os.ErrClosed)
	}

	var ntotal int
	for {
		limit := len(buf)
		if limit-ntotal > pipeMaxRW {
			limit = ntotal + pipeMaxRW
		}
		n, err := p.transferLocked(&p.write, "write", buf[ntotal:limit], false, false)
		ntotal += n
		if ntotal == len(buf) || err != nil {
			return ntotal, err
		}
		if n == 0 {
			return ntotal, p.opErr("write", io.ErrShortWrite)
		}
	}
}

// CloseWrite sends a go-winio-compatible zero-byte EOF message on message-mode
// pipes so clients can finish reading while keeping the read half open.
func (p *Pipe) CloseWrite() error {
	if p == nil {
		return os.ErrInvalid
	}
	if !p.messageMode {
		return errors.ErrUnsupported
	}
	p.write.opMu.Lock()
	defer p.write.opMu.Unlock()
	if p.writeClosed {
		return nil
	}
	p.writeClosed = true
	_, err := p.transferLocked(&p.write, "closewrite", nil, false, true)
	return err
}

func (p *Pipe) transferLocked(h *pipeHalf, op string, buf []byte, isRead, allowZero bool) (int, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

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
		return 0, p.opErr(op, os.ErrClosed)
	}
	if !h.deadline.IsZero() && !time.Now().Before(h.deadline) {
		p.mu.Unlock()
		return 0, p.opErr(op, os.ErrDeadlineExceeded)
	}
	if len(buf) == 0 && !allowZero {
		p.mu.Unlock()
		return 0, nil
	}
	if h.event == 0 {
		ev, evErr := CreateEvent("", true, false)
		if evErr != nil {
			p.mu.Unlock()
			return 0, p.opErr(op, evErr)
		}
		h.event = ev
	}
	if ok, _, resetErr := procResetEvent.Call(h.event); ok == 0 {
		p.mu.Unlock()
		return 0, p.opErr(op, resetErr)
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
		if (err == nil || (isRead && errors.Is(err, errorMoreData))) && qty == 0 {
			// On overlapped handles, synchronous ReadFile returning FALSE with
			// ERROR_MORE_DATA does not write lpNumberOfBytesRead; query the
			// completed byte count from the overlapped structure.
			_, _, _ = procGetOverlappedResult.Call(p.handle, uintptr(unsafe.Pointer(&ov)), uintptr(unsafe.Pointer(&qty)), 0)
		}
		closed := p.closed
		deadline := h.deadline
		h.activeOv = nil
		h.timedOut = false
		p.mu.Unlock()
		p.active.Done()
		return p.finishTransfer(op, isRead, int(qty), err, closed, false, deadline)
	}
	p.mu.Unlock()

	WaitForSingleObject(event, INFINITE)
	ok, _, waitErr := procGetOverlappedResult.Call(p.handle, uintptr(unsafe.Pointer(&ov)), uintptr(unsafe.Pointer(&qty)), 1)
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
	if isRead && p.messageMode && errors.Is(err, errorMoreData) {
		return n, nil
	}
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
		return n, p.opErr(op, err)
	}
	if isRead && (errors.Is(err, syscall.ERROR_HANDLE_EOF) || errors.Is(err, syscall.ERROR_BROKEN_PIPE)) {
		return n, io.EOF
	}
	return n, p.opErr(op, err)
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
		return p.opErr(op, os.ErrClosed)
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
		return p.opErr("close", os.ErrClosed)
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
		return p.opErr("close", closeErr)
	}
	return nil
}

// PipeConfig configures named pipe security and framing for ListenPipeWithConfig.
type PipeConfig struct {
	AllowLowIntegrity bool
	CapabilitySIDs    []string
	MessageMode       bool
}

// PipeListener serves local, current-user-only, overlapped streams. Pipes
// returned by Accept and DialPipe cancel blocked I/O on Close and deadlines.
type PipeListener struct {
	mu          sync.Mutex
	name        string
	sd          uintptr
	pending     HANDLE
	accepting   bool
	closed      bool
	messageMode bool
	rejectLow   bool
}

func ListenPipe(name string) (*PipeListener, error) {
	return ListenPipeWithConfig(name, PipeConfig{})
}

func ListenPipeWithConfig(name string, cfg PipeConfig) (*PipeListener, error) {
	sd, err := pipeSecurity(cfg)
	if err != nil {
		return nil, err
	}
	l := &PipeListener{
		name:        name,
		sd:          sd,
		messageMode: cfg.MessageMode,
		rejectLow:   !cfg.AllowLowIntegrity && len(cfg.CapabilitySIDs) > 0,
	}
	l.pending, err = l.create(true)
	if err != nil {
		LocalFree(sd)
		return nil, err
	}
	return l, nil
}

// NetListener exposes PipeListener as a standard net.Listener for net/http.Server.
func (l *PipeListener) NetListener() net.Listener {
	return &pipeNetListener{l: l}
}

type pipeNetListener struct {
	l *PipeListener
}

func (n *pipeNetListener) Accept() (net.Conn, error) {
	p, err := n.l.Accept()
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return nil, net.ErrClosed
		}
		return nil, err
	}
	return p, nil
}

func (n *pipeNetListener) Close() error   { return n.l.Close() }
func (n *pipeNetListener) Addr() net.Addr { return pipeAddr(n.l.name) }

func localPipeSecurity() (uintptr, error) {
	return pipeSecurity(PipeConfig{})
}

func pipeSecurity(cfg PipeConfig) (uintptr, error) {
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
	var b strings.Builder
	b.WriteString("D:P(A;;GA;;;")
	b.WriteString(sid)
	b.WriteByte(')')
	for _, capSID := range cfg.CapabilitySIDs {
		if err := validateSDDLSid(capSID); err != nil {
			return 0, err
		}
		b.WriteString("(A;;GRGW;;;")
		b.WriteString(capSID)
		b.WriteByte(')')
	}
	if cfg.AllowLowIntegrity || len(cfg.CapabilitySIDs) > 0 {
		b.WriteString("S:(ML;;NW;;;LW)")
	}
	var sd uintptr
	sddl := UTF16Ptr(b.String())
	if ok, _, err := procConvertStringSecurityDescriptor.Call(uintptr(unsafe.Pointer(sddl)), 1, uintptr(unsafe.Pointer(&sd)), 0); ok == 0 {
		return 0, err
	}
	return sd, nil
}

func validateSDDLSid(s string) error {
	if s == "" {
		return errors.New("empty capability SID")
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return fmt.Errorf("invalid SID %q", s)
		}
	}
	psid, err := ConvertStringSidToSid(s)
	if err != nil {
		return fmt.Errorf("invalid SID %q: %w", s, err)
	}
	LocalFree(psid)
	return nil
}

// NormalizePipeEndpoint normalizes a local Windows named pipe path or npipe:// URL
// into its Win32 path (\\.\pipe\<name>) and Docker endpoint URL (npipe:////./pipe/<name>).
func NormalizePipeEndpoint(raw string) (pipePath, npipeURL string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsRune(s, 0) {
		return "", "", errors.New("pipe endpoint must be nonempty")
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "npipe://") {
		s = s[len("npipe://"):]
	}
	s = strings.ReplaceAll(s, "/", `\`)
	if strings.HasPrefix(strings.ToLower(s), `.\pipe\`) {
		s = `\` + s
	}
	const prefix = `\\.\pipe\`
	if len(s) <= len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", "", fmt.Errorf("named pipe must be a local \\\\.\\pipe\\<name> path, got %q", raw)
	}
	name := s[len(prefix):]
	if name == "" || strings.HasPrefix(name, `\`) || strings.HasSuffix(name, `\`) {
		return "", "", fmt.Errorf("invalid named pipe name %q", raw)
	}
	if len(prefix)+len(name) > 256 {
		return "", "", fmt.Errorf("named pipe path exceeds 256 characters: %q", raw)
	}
	for _, seg := range strings.Split(name, `\`) {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `<>:"|?*`) {
			return "", "", fmt.Errorf("invalid named pipe path %q", raw)
		}
		for _, r := range seg {
			if r < 32 {
				return "", "", fmt.Errorf("invalid named pipe path %q", raw)
			}
		}
	}
	return prefix + name, "npipe:////./pipe/" + strings.ReplaceAll(name, `\`, "/"), nil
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
	mode := pipeRejectRemoteClients
	if l.messageMode {
		mode |= pipeTypeMessage | pipeReadmodeMessage
	}
	name := UTF16Ptr(l.name)
	h, _, err := procCreateNamedPipeW.Call(uintptr(unsafe.Pointer(name)), uintptr(flags), uintptr(mode), 255, 64*1024, 64*1024, 0, uintptr(unsafe.Pointer(&sec)))
	if h == INVALID_HANDLE_VALUE {
		return 0, err
	}
	return h, nil
}

func allowMediumOrAppContainerClient(pipe HANDLE) bool {
	pid, err := PipeClientProcessID(pipe)
	if err != nil || pid == 0 {
		return false
	}
	proc, err := OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer CloseHandle(proc)
	tok, err := OpenProcessToken(proc, TOKEN_QUERY)
	if err != nil {
		return false
	}
	defer CloseHandle(tok)
	isAC, err := GetTokenIsAppContainer(tok)
	if err != nil {
		return false
	}
	if isAC {
		return true
	}
	rid, err := GetTokenIntegrityRid(tok)
	return err == nil && rid >= SECURITY_MANDATORY_MEDIUM_RID
}

// Accept must be called by only one goroutine. Close may run concurrently.
func (l *PipeListener) Accept() (*Pipe, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	event, err := CreateEvent("", true, false)
	if err != nil {
		return nil, err
	}
	defer CloseHandle(event)
	for {
		if ok, _, resetErr := procResetEvent.Call(event); ok == 0 {
			return nil, resetErr
		}
		ov := OVERLAPPED{HEvent: event}
		var transferred DWORD
		var pins runtime.Pinner
		pins.Pin(&ov)
		pins.Pin(&transferred)
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			pins.Unpin()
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
		pins.Unpin()
		l.mu.Lock()
		l.accepting = false
		l.pending = 0
		if l.closed || (ok == 0 && !errors.Is(connectErr, errorPipeConnected)) {
			closed := l.closed
			l.mu.Unlock()
			CloseHandle(h)
			if closed {
				return nil, os.ErrClosed
			}
			return nil, connectErr
		}
		l.pending, err = l.create(false)
		rejectLow := l.rejectLow
		messageMode := l.messageMode
		l.mu.Unlock()
		if err != nil {
			CloseHandle(h)
			return nil, err
		}
		if rejectLow && !allowMediumOrAppContainerClient(h) {
			CloseHandle(h)
			continue
		}
		return newPipe(h, l.name, messageMode), nil
	}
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

// DialPipeMessage dials a message-mode named pipe so CloseWrite() and
// ERROR_MORE_DATA partial reads work identically to go-winio clients.
func DialPipeMessage(name string, deadline time.Time) (*Pipe, error) {
	return dialPipe(name, deadline, 0, true)
}

func DialPipe(name string, deadline time.Time) (*Pipe, error) {
	return dialPipe(name, deadline, 0, false)
}

// DialPipeIdentification lets the server identify the client without granting
// it an impersonation token. Elevated clients use this on user-owned pipes.
func DialPipeIdentification(name string, deadline time.Time) (*Pipe, error) {
	const securityIdentification = 0x00110000 // SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION
	return dialPipe(name, deadline, securityIdentification, false)
}

func dialPipe(name string, deadline time.Time, securityFlags DWORD, messageMode bool) (*Pipe, error) {
	for {
		h, err := CreateFile(name, GENERIC_READ|GENERIC_WRITE, 0, nil, OPEN_EXISTING, FILE_FLAG_OVERLAPPED|securityFlags, 0)
		if err == nil {
			if messageMode {
				mode := pipeReadmodeMessage
				if ok, _, setErr := procSetNamedPipeHandleState.Call(h, uintptr(unsafe.Pointer(&mode)), 0, 0); ok == 0 {
					CloseHandle(h)
					return nil, setErr
				}
			}
			return newPipe(h, name, messageMode), nil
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
