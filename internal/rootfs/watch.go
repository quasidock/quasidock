package rootfs

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/quasidock/quasidock/internal/win32"
)

type accountSyncTarget struct {
	rootEtcDir string
	userSpec   string
	fallback   ResolvedUser
	host       HostIdentity
	backend    IdentityBackend
}

// AccountWatcher monitors a container's mounted /etc directory for changes to
// passwd, group, or nsswitch.conf and immediately re-projects them into each
// registered root\etc directory (main container root plus any exec -u alt-roots).
type AccountWatcher struct {
	etcSrcDir  string
	port       win32.HANDLE
	handle     win32.HANDLE
	overlapped win32.OVERLAPPED
	buffer     [16 * 1024]byte

	mu      sync.Mutex
	targets map[string]accountSyncTarget
	done    chan struct{}
	once    sync.Once
}

// StartAccountWatcher starts a non-recursive directory watcher on etcSrcDir.
func StartAccountWatcher(etcSrcDir string) (*AccountWatcher, error) {
	dir := filepath.Clean(etcSrcDir)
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
	w := &AccountWatcher{
		etcSrcDir: dir,
		port:      port,
		handle:    h,
		targets:   make(map[string]accountSyncTarget),
		done:      make(chan struct{}),
	}
	if !w.issue() {
		win32.CloseHandle(h)
		win32.CloseHandle(port)
		return nil, syscall.EINVAL
	}
	go w.loop()
	return w, nil
}

// Register adds or updates a root\etc directory kept in sync with etcSrcDir.
func (w *AccountWatcher) Register(rootEtcDir, userSpec string, fallback ResolvedUser, host HostIdentity, backend IdentityBackend) {
	if w == nil {
		return
	}
	if backend == nil {
		backend = DefaultIdentityBackend()
	}
	clean := filepath.Clean(rootEtcDir)
	w.mu.Lock()
	w.targets[strings.ToLower(clean)] = accountSyncTarget{
		rootEtcDir: clean,
		userSpec:   userSpec,
		fallback:   fallback,
		host:       host,
		backend:    backend,
	}
	w.mu.Unlock()
}

// SyncAll forces an immediate synchronization to all registered targets.
func (w *AccountWatcher) SyncAll() {
	if w == nil {
		return
	}
	w.mu.Lock()
	snapshot := make([]accountSyncTarget, 0, len(w.targets))
	for _, t := range w.targets {
		snapshot = append(snapshot, t)
	}
	w.mu.Unlock()

	for _, t := range snapshot {
		user := t.fallback
		if resolved, err := ResolveUserFromEtc(w.etcSrcDir, t.userSpec); err == nil {
			user = resolved
		}
		_ = SyncAccountFilesWithIdentity(w.etcSrcDir, t.rootEtcDir, user, t.host, t.backend)
	}
}

// Close stops the watcher and releases all Windows handles.
func (w *AccountWatcher) Close() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		win32.PostQueuedCompletionStatus(w.port, 0, 0, nil)
		<-w.done
		win32.CancelIoEx(w.handle, nil)
		win32.CloseHandle(w.handle)
		win32.CloseHandle(w.port)
	})
}

func (w *AccountWatcher) issue() bool {
	w.overlapped = win32.OVERLAPPED{}
	filter := win32.FILE_NOTIFY_CHANGE_FILE_NAME | win32.FILE_NOTIFY_CHANGE_LAST_WRITE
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

func (w *AccountWatcher) loop() {
	defer close(w.done)
	for {
		var bytesTransferred win32.DWORD
		var key uintptr
		var overlapped *win32.OVERLAPPED
		ok := win32.GetQueuedCompletionStatus(w.port, &bytesTransferred, &key, &overlapped, win32.INFINITE)
		if key == 0 {
			return
		}
		if ok {
			if bytesTransferred == 0 || w.hasAccountFileChange(bytesTransferred) {
				w.SyncAll()
			}
		}
		if !w.issue() {
			return
		}
	}
}

func (w *AccountWatcher) hasAccountFileChange(bytes win32.DWORD) bool {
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
		name := strings.ToLower(syscall.UTF16ToString(nameU16))
		if name == "passwd" || name == "group" || name == "nsswitch.conf" {
			return true
		}
		if nextOffset == 0 {
			break
		}
		offset += nextOffset
	}
	return false
}
