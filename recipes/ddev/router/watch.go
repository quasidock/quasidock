package main

import (
	"encoding/binary"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	fileListDirectory          = 0x0001
	fileFlagBackupSemantics    = 0x02000000
	fileFlagOverlapped         = 0x40000000
	fileNotifyChangeFileName   = 0x00000001
	fileNotifyChangeSize       = 0x00000008
	fileNotifyChangeLastWrite  = 0x00000010
	invalidHandleValue         = ^uintptr(0)
	infiniteWait               = 0xFFFFFFFF
)

var (
	modKernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procCreateFileW                 = modKernel32.NewProc("CreateFileW")
	procCreateIoCompletionPort      = modKernel32.NewProc("CreateIoCompletionPort")
	procGetQueuedCompletionStatus   = modKernel32.NewProc("GetQueuedCompletionStatus")
	procPostQueuedCompletionStatus  = modKernel32.NewProc("PostQueuedCompletionStatus")
	procReadDirectoryChangesW       = modKernel32.NewProc("ReadDirectoryChangesW")
	procCancelIoEx                  = modKernel32.NewProc("CancelIoEx")
	procCloseHandle                 = modKernel32.NewProc("CloseHandle")
)

type dirWatcher struct {
	port       uintptr
	handle     uintptr
	overlapped syscall.Overlapped
	buffer     [16 * 1024]byte
}

func watchConfigDir(stop <-chan struct{}, dir string, trigger func()) {
	w, err := newDirWatcher(dir)
	if err != nil {
		return
	}
	runDirWatcher(stop, w, trigger)
}

func runDirWatcher(stop <-chan struct{}, w *dirWatcher, trigger func()) {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-stop:
		case <-done:
			return
		}
		_, _, _ = procPostQueuedCompletionStatus.Call(w.port, 0, 0, 0)
	}()

	for {
		var bytesTransferred uint32
		var key uintptr
		var overlapped *syscall.Overlapped
		r, _, _ := procGetQueuedCompletionStatus.Call(
			w.port,
			uintptr(unsafe.Pointer(&bytesTransferred)),
			uintptr(unsafe.Pointer(&key)),
			uintptr(unsafe.Pointer(&overlapped)),
			infiniteWait,
		)
		if key == 0 {
			break
		}
		if r != 0 && (bytesTransferred == 0 || hasYAMLChange(w.buffer[:], bytesTransferred)) {
			trigger()
		}
		if !w.issue() {
			break
		}
	}
	_, _, _ = procCancelIoEx.Call(w.handle, 0)
	_, _, _ = procCloseHandle.Call(w.handle)
	_, _, _ = procCloseHandle.Call(w.port)
}

func newDirWatcher(dir string) (*dirWatcher, error) {
	pathPtr, err := syscall.UTF16PtrFromString(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	port, _, err := procCreateIoCompletionPort.Call(invalidHandleValue, 0, 0, 1)
	if port == 0 {
		return nil, err
	}
	handle, _, err := procCreateFileW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		fileListDirectory,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		0,
		syscall.OPEN_EXISTING,
		fileFlagBackupSemantics|fileFlagOverlapped,
		0,
	)
	if handle == invalidHandleValue {
		_, _, _ = procCloseHandle.Call(port)
		return nil, err
	}
	if p, _, err := procCreateIoCompletionPort.Call(handle, port, 1, 0); p == 0 {
		_, _, _ = procCloseHandle.Call(handle)
		_, _, _ = procCloseHandle.Call(port)
		return nil, err
	}
	w := &dirWatcher{port: port, handle: handle}
	if !w.issue() {
		_, _, _ = procCloseHandle.Call(handle)
		_, _, _ = procCloseHandle.Call(port)
		return nil, syscall.EINVAL
	}
	return w, nil
}

func (w *dirWatcher) issue() bool {
	w.overlapped = syscall.Overlapped{}
	const filter = fileNotifyChangeFileName | fileNotifyChangeLastWrite | fileNotifyChangeSize
	r, _, _ := procReadDirectoryChangesW.Call(
		w.handle,
		uintptr(unsafe.Pointer(&w.buffer[0])),
		uintptr(len(w.buffer)),
		0,
		filter,
		0,
		uintptr(unsafe.Pointer(&w.overlapped)),
		0,
	)
	runtime.KeepAlive(w)
	return r != 0
}

func hasYAMLChange(buf []byte, bytes uint32) bool {
	var offset uint32
	for offset+12 <= bytes {
		nextOffset := binary.LittleEndian.Uint32(buf[offset : offset+4])
		nameBytes := binary.LittleEndian.Uint32(buf[offset+8 : offset+12])
		if nameBytes > bytes-offset-12 {
			break
		}
		nameLen := nameBytes / 2
		nameU16 := make([]uint16, nameLen)
		for i := range nameU16 {
			nameU16[i] = binary.LittleEndian.Uint16(buf[int(offset)+12+i*2:])
		}
		ext := strings.ToLower(filepath.Ext(syscall.UTF16ToString(nameU16)))
		if ext == ".yaml" || ext == ".yml" {
			return true
		}
		if nextOffset == 0 {
			break
		}
		offset += nextOffset
	}
	return false
}
