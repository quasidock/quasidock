package store

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/quasidock/quasidock/internal/win32"
)

// EventWatcher monitors the store root directory for updates to events.json
// across processes (daemon, container supervisors, and CLI commands) and wakes
// subscribers without polling.
type EventWatcher struct {
	port       win32.HANDLE
	handle     win32.HANDLE
	overlapped win32.OVERLAPPED
	buffer     [16 * 1024]byte

	mu     sync.Mutex
	closed bool
	subs   map[chan struct{}]struct{}
	done   chan struct{}
	once   sync.Once
}

// StartEventWatcher starts a non-recursive directory watcher on s.Root for
// changes to events.json.
func (s *Store) StartEventWatcher() (*EventWatcher, error) {
	dir := filepath.Clean(s.Root)
	port, err := win32.CreateIoCompletionPort(win32.INVALID_HANDLE_VALUE, 0, 0, 1)
	if err != nil {
		return nil, err
	}
	h, err := win32.CreateFile(
		dir,
		win32.FILE_LIST_DIRECTORY,
		win32.FILE_SHARE_READ|win32.FILE_SHARE_WRITE|win32.FILE_SHARE_DELETE,
		nil,
		win32.OPEN_EXISTING,
		win32.FILE_FLAG_BACKUP_SEMANTICS|win32.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		win32.CloseHandle(port)
		return nil, err
	}
	if _, err := win32.CreateIoCompletionPort(h, port, 1, 0); err != nil {
		win32.CloseHandle(h)
		win32.CloseHandle(port)
		return nil, err
	}
	w := &EventWatcher{
		port:   port,
		handle: h,
		subs:   make(map[chan struct{}]struct{}),
		done:   make(chan struct{}),
	}
	if !w.issue() {
		win32.CloseHandle(h)
		win32.CloseHandle(port)
		return nil, syscall.EINVAL
	}
	go w.loop()
	return w, nil
}

// Subscribe registers a coalescing notification channel (buffered size 1) and
// returns a function to remove the subscription.
func (w *EventWatcher) Subscribe() (<-chan struct{}, func()) {
	if w == nil {
		return nil, func() {}
	}
	ch := make(chan struct{}, 1)
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil, func() {}
	}
	w.subs[ch] = struct{}{}
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		delete(w.subs, ch)
		w.mu.Unlock()
	}
}

// Close stops the watcher and releases its Windows handles.
func (w *EventWatcher) Close() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.subs = nil
		w.mu.Unlock()
		win32.PostQueuedCompletionStatus(w.port, 0, 0, nil)
		<-w.done
		win32.CancelIoEx(w.handle, nil)
		win32.CloseHandle(w.handle)
		win32.CloseHandle(w.port)
	})
}

func (w *EventWatcher) issue() bool {
	w.overlapped = win32.OVERLAPPED{}
	filter := win32.FILE_NOTIFY_CHANGE_FILE_NAME | win32.FILE_NOTIFY_CHANGE_LAST_WRITE | win32.FILE_NOTIFY_CHANGE_SIZE
	err := win32.ReadDirectoryChanges(
		w.handle,
		w.buffer[:],
		false,
		filter,
		nil,
		&w.overlapped,
	)
	return err == nil
}

func (w *EventWatcher) loop() {
	defer close(w.done)
	for {
		var bytesTransferred win32.DWORD
		var key uintptr
		var overlapped *win32.OVERLAPPED
		ok := win32.GetQueuedCompletionStatus(w.port, &bytesTransferred, &key, &overlapped, win32.INFINITE)
		if key == 0 {
			return
		}
		if ok && (bytesTransferred == 0 || w.hasEventFileChange(bytesTransferred)) {
			w.notify()
		}
		if !w.issue() {
			return
		}
	}
}

func (w *EventWatcher) notify() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for ch := range w.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (w *EventWatcher) hasEventFileChange(bytes win32.DWORD) bool {
	var offset win32.DWORD
	for offset+12 <= bytes {
		nextOffset := binary.LittleEndian.Uint32(w.buffer[offset : offset+4])
		nameBytes := binary.LittleEndian.Uint32(w.buffer[offset+8 : offset+12])
		if nameBytes > bytes-offset-12 {
			break
		}
		nameLen := nameBytes / 2
		nameU16 := make([]uint16, nameLen)
		for i := range nameU16 {
			nameU16[i] = binary.LittleEndian.Uint16(w.buffer[int(offset)+12+i*2:])
		}
		if strings.EqualFold(syscall.UTF16ToString(nameU16), "events.json") {
			return true
		}
		if nextOffset == 0 {
			break
		}
		offset += nextOffset
	}
	return false
}
