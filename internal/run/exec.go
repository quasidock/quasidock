package run

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/rootfs"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

const execProtocol = 1
const execStartupTimeout = 30 * time.Second
const maxExecFrame = maxStreamFrame
const (
	execLaunch byte = iota
	execStarted
	execStdout
	execStderr
	execStdin
	execEOF
	execExit
	execError
	execCancel
	execInputAck
	commitAcquire
	commitAcquired
	commitRelease
	commitReleased
	statsQuery
	statsResult
	topQuery
	topProcess
	topComplete
	execResize
	execInterrupt
)

type ExecOptions struct {
	Container                string
	Args                     []string
	Env                      []string
	User                     string
	Workdir                  string
	Detach, Interactive, TTY bool
}

type execRequest struct {
	Protocol                 int
	RunID                    string
	Args                     []string
	Env                      map[string]*string
	User                     string `json:",omitempty"`
	Workdir                  string
	Detach, Interactive, TTY bool
	NoEvents                 bool         `json:",omitempty"`
	Terminal                 int          `json:",omitempty"`
	Size                     *win32.COORD `json:",omitempty"`
}

func execPipeName(id, runID string) string { return `\\.\pipe\quasidock-exec-` + id + "-" + runID }

type execStream = framedStream

func execEnvironment(host map[string]string, entries []string) (map[string]*string, error) {
	changes := make(map[string]*string)
	for _, entry := range entries {
		name, value, explicit := strings.Cut(entry, "=")
		if name == "" || strings.ContainsRune(entry, 0) {
			return nil, fmt.Errorf("invalid environment setting %q", entry)
		}
		var replacement *string
		if explicit {
			replacement = &value
		} else {
			for k, v := range host {
				if strings.EqualFold(k, name) {
					replacement = &v
					break
				}
			}
		}
		changes[strings.ToLower(name)] = replacement
	}
	return changes, nil
}

// Exec asks the live owner to launch a command using its existing runtime.
func Exec(ctx *context.Context, opts ExecOptions) (uint32, error) {
	if len(opts.Args) == 0 || opts.Args[0] == "" {
		return 1, errors.New("exec requires a command")
	}
	if strings.ContainsRune(opts.User, 0) {
		return 1, errors.New("--user must not contain NUL")
	}
	env, err := execEnvironment(ctx.Env, opts.Env)
	if err != nil {
		return 1, err
	}
	rec, op, err := lockTarget(ctx, opts.Container)
	if err != nil {
		return 1, err
	}
	defer op.Release()
	if !rec.State.Running || !ctx.Store.IsContainerRunning(rec.ID) {
		return 1, fmt.Errorf("container %s is not running", rec.ShortID())
	}
	if rec.State.Paused {
		return 1, errors.New("container is paused; unpause it first")
	}
	if rec.State.ExecProtocol != execProtocol {
		return 1, errors.New("container's running supervisor does not support exec; stop and start it with this binary")
	}
	if opts.TTY && rec.State.TerminalProtocol != terminalProtocol {
		return 1, errors.New("container's running supervisor does not support ConPTY; stop and start it with this binary")
	}
	request := execRequest{
		Protocol: execProtocol, RunID: rec.State.RunID, Args: opts.Args, Env: env,
		User: opts.User, Workdir: opts.Workdir, Detach: opts.Detach, Interactive: opts.Interactive, TTY: opts.TTY,
	}
	outputHandle := terminalOutputHandle(ctx.Stdout)
	input := io.Reader(os.Stdin)
	if opts.TTY {
		request.Terminal = terminalProtocol
		if !opts.Detach {
			if size := win32.ConsoleViewport(outputHandle); validTerminalSize(size) {
				request.Size = &size
			}
			restore, err := enableTerminalOutput(outputHandle)
			if err != nil {
				return 1, err
			}
			defer restore()
			if opts.Interactive {
				reader, restoreInput, err := enableTerminalInput(win32.GetStdHandle(win32.STD_INPUT_HANDLE), true, false)
				if err != nil {
					return 1, err
				}
				input = reader
				if restoreInput != nil {
					defer restoreInput()
				}
			}
		}
	}
	data, err := json.Marshal(request)
	if err != nil {
		return 1, err
	}
	deadline := time.Now().Add(execStartupTimeout)
	file, err := win32.DialPipe(execPipeName(rec.ID, rec.State.RunID), deadline)
	if err != nil {
		return 1, fmt.Errorf("connecting to container exec: %w", err)
	}
	c := &execStream{streamConn: file}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(deadline); err != nil {
		return 1, err
	}
	var interrupts chan os.Signal
	if !opts.Detach {
		// The child can run before the supervisor acknowledges its launch.
		interrupts = make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		defer signal.Stop(interrupts)
	}
	if err := c.send(execLaunch, data); err != nil {
		return 1, err
	}
	kind, data, err := c.receive()
	if err != nil {
		return 1, fmt.Errorf("waiting for exec launch: %w", err)
	}
	if kind == execError {
		return 1, errors.New(string(data))
	}
	if kind != execStarted || opts.TTY && (len(data) != 1 || data[0] != terminalProtocol) || !opts.TTY && len(data) != 0 {
		return 1, errors.New("invalid exec launch acknowledgement")
	}
	if ctx.Verbose {
		ctx.Note("exec %s: %s", rec.ShortID(), process.BuildCommandLine(opts.Args[0], opts.Args[1:]))
	}
	op.Release()
	if opts.Detach {
		return 0, nil
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return 1, err
	}
	done := make(chan struct{})
	var workers sync.WaitGroup
	var stopInput func()
	defer func() {
		close(done)
		_ = c.Close()
		if stopInput != nil {
			stopInput()
		}
		workers.Wait()
	}()
	var interrupted atomic.Bool
	sendTerminalFrame := func(kind byte, data []byte) bool {
		if c.sendWithTimeout(kind, data, attachWriteTimeout) != nil {
			_ = c.Close()
			return false
		}
		return true
	}
	workers.Go(func() {
		for {
			select {
			case <-interrupts:
				if opts.TTY {
					if !sendTerminalFrame(execInterrupt, nil) {
						return
					}
				} else {
					interrupted.Store(true)
					_ = c.Close()
					return
				}
			case <-done:
				return
			}
		}
	})
	if request.Size != nil {
		workers.Go(func() {
			watchTerminalSize(outputHandle, *request.Size, done, func(data []byte) bool {
				return sendTerminalFrame(execResize, data)
			})
		})
	}
	inputAck := make(chan struct{}, 1)
	if opts.Interactive {
		stopInput, err = startInputReader(win32.GetStdHandle(win32.STD_INPUT_HANDLE), func(stop <-chan struct{}) {
			buf := make([]byte, 64*1024)
			for {
				select {
				case <-stop:
					return
				default:
				}
				n, err := input.Read(buf)
				if n > 0 {
					if c.send(execStdin, buf[:n]) != nil {
						return
					}
					select {
					case <-inputAck:
					case <-done:
						return
					}
				}
				if err != nil {
					_ = c.send(execEOF, nil)
					return
				}
			}
		})
		if err != nil {
			return 1, err
		}
	}
	stdout, stderr := ctx.Stdout, ctx.Stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	for {
		kind, data, err = c.receive()
		if err != nil {
			if interrupted.Load() {
				return 130, nil
			}
			return 1, fmt.Errorf("reading exec response: %w", err)
		}
		switch kind {
		case execStdout:
			_, err = stdout.Write(data)
		case execStderr:
			_, err = stderr.Write(data)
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
		if err != nil {
			return 1, err
		}
	}
}

// execRuntime borrows launchContainer's resources. Close joins all workers before
// their tokens, mounts, registry, relays, and write watcher can be released.
type execRuntime struct {
	updateFailure       error
	commitContext       *context.Context
	commitRecord        *store.ContainerRecord
	capturing           bool
	mu                  sync.Mutex
	wg                  sync.WaitGroup
	listener            *win32.PipeListener
	closing             bool
	paused              bool
	network             *networkHelper
	terminal            *terminalSession
	links               *linkRuntime
	baseEnv             []environment.Var
	explicitEnv         []string
	sourceName          string
	runID               string
	primary, job, token win32.HANDLE
	security            *win32.SECURITY_CAPABILITIES
	mitigations         uint64
	env                 []environment.Var
	cwd, systemRoot     string
	placeholders        oci.Placeholders
	rootfsTable         *rootfs.MountTable
	containerDir        string
	deployDir           string
	dataDir             string
	containerMounts     []mounts.Mount
	activeUser          rootfs.ResolvedUser
	hostIdentity        rootfs.HostIdentity
	identityBackend     rootfs.IdentityBackend
	accountWatcher      *rootfs.AccountWatcher
	execRootMu          sync.Mutex
	execRoots           map[string]*rootfs.MountTable
	connections         map[*execStream]struct{}
	children            map[*process.Child]struct{}
}

func (r *execRuntime) start(id, runID string) error {
	l, err := win32.ListenPipe(execPipeName(id, runID))
	if err != nil {
		return err
	}
	r.listener, r.runID = l, runID
	r.connections = make(map[*execStream]struct{})
	r.children = make(map[*process.Child]struct{})
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			file, err := l.Accept()
			if err != nil {
				return
			}
			c := &execStream{streamConn: file}
			r.mu.Lock()
			if r.closing {
				r.mu.Unlock()
				_ = c.Close()
				return
			}
			r.connections[c] = struct{}{}
			r.wg.Add(1)
			r.mu.Unlock()
			go func() { defer r.wg.Done(); r.serve(c) }()
		}
	}()
	return nil
}

// stop prevents launches and cancels I/O without waiting for worker cleanup.
// KILL must acknowledge promptly; the primary-exit path then joins workers.
func (r *execRuntime) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
}

func (r *execRuntime) stopLocked() {
	if r.closing {
		return
	}
	r.closing = true
	if r.listener != nil {
		_ = r.listener.Close()
	}
	for c := range r.connections {
		_ = c.Close()
	}
	for child := range r.children {
		win32.TerminateJobObject(child.Job, 1)
	}
}

func (r *execRuntime) Close() {
	r.stop()
	r.wg.Wait()
}

func (r *execRuntime) command(req execRequest) (process.SpawnSpec, error) {
	if req.Protocol != execProtocol || req.RunID != r.runID {
		return process.SpawnSpec{}, errors.New("exec protocol or container run changed")
	}
	if len(req.Args) == 0 || req.Args[0] == "" {
		return process.SpawnSpec{}, errors.New("exec requires a command")
	}
	for _, arg := range req.Args {
		if strings.ContainsRune(arg, 0) {
			return process.SpawnSpec{}, errors.New("exec argument contains NUL")
		}
	}
	env := append([]environment.Var(nil), r.env...)
	effectiveTable := r.rootfsTable
	if r.rootfsTable != nil && r.accountWatcher != nil {
		// Ensure any account changes written by earlier commands are synced
		// before starting a new exec process.
		r.accountWatcher.SyncAll()
	}
	if req.User != "" {
		if r.rootfsTable == nil {
			if _, err := resolveContainerUser(req.User); err != nil {
				return process.SpawnSpec{}, err
			}
		} else {
			execUser, err := rootfs.ResolveUserFromEtc(r.rootfsTable.EtcSource(), req.User)
			if err != nil {
				return process.SpawnSpec{}, fmt.Errorf("exec user: %w", err)
			}
			backend := r.identityBackend
			if backend == nil {
				backend = rootfs.DefaultIdentityBackend()
			}
			if !execUser.Equal(r.activeUser) && backend.NeedsIsolatedExecRoot() {
				effectiveTable, err = r.ensureExecUserRoot(req.User, execUser, backend)
				if err != nil {
					return process.SpawnSpec{}, fmt.Errorf("preparing exec user root: %w", err)
				}
				rewriteEnvUsrBinPath(&env, r.rootfsTable.RootUsrBin(), effectiveTable.RootUsrBin())
			}
			applyIdentityEnv(&env, execUser, effectiveTable, backend, true)
		}
	}
	for name, value := range req.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") || (value != nil && strings.ContainsRune(*value, 0)) {
			return process.SpawnSpec{}, errors.New("invalid exec environment setting")
		}
		if value != nil {
			environment.Set(&env, name, *value)
		} else {
			kept := env[:0]
			for _, kv := range env {
				if !strings.EqualFold(kv.Name, name) {
					kept = append(kept, kv)
				}
			}
			env = kept
		}
	}
	cwd := r.cwd
	if req.Workdir != "" {
		var err error
		cwd, err = resolveWorkdirWithRootfs(r.placeholders, effectiveTable, r.cwd, req.Workdir)
		if err != nil {
			return process.SpawnSpec{}, fmt.Errorf("exec workdir: %w", err)
		}
	}
	if err := checkWorkdir(cwd); err != nil {
		return process.SpawnSpec{}, fmt.Errorf("exec workdir: %w", err)
	}
	name := req.Args[0]
	if oci.IsPlaceholderPath(name) {
		name = r.placeholders.Expand(name)
	}
	search := []string{r.placeholders.App}
	for _, kv := range env {
		if strings.EqualFold(kv.Name, "PATH") {
			for _, dir := range filepath.SplitList(kv.Value) {
				if dir != "" {
					if !filepath.IsAbs(dir) {
						dir = filepath.Join(cwd, dir)
					}
					search = append(search, dir)
				}
			}
			break
		}
	}
	// System32 is already part of the effective PATH; an override may remove it.
	var executable string
	var ok bool
	if effectiveTable != nil && strings.HasPrefix(name, "/") {
		executable, ok = findPOSIXCommand(effectiveTable, name)
	} else {
		executable, ok = findExecCommand(cwd, name, search, effectiveTable != nil)
		if ok && effectiveTable != nil {
			executable = effectiveTable.RewriteUsrBin(executable)
		}
	}
	if !ok {
		return process.SpawnSpec{}, fmt.Errorf("exec command %q was not found", req.Args[0])
	}
	cmd := newCommand(executable, req.Args[1:])
	args := cmd.Args
	if cmd.Batch {
		executable = filepath.Join(r.systemRoot, "System32", "cmd.exe")
	} else if interp, newArgs, ok := resolveShebang(effectiveTable, executable, args); ok {
		executable = interp
		args = newArgs
	}
	line := process.BuildCommandLine(executable, args)
	if cmd.Batch {
		var err error
		line, err = process.BuildBatchCommandLine(executable, cmd.Exe, args)
		if err != nil {
			return process.SpawnSpec{}, err
		}
	}
	block, err := environment.EncodeBlock(env)
	if err != nil {
		return process.SpawnSpec{}, err
	}
	return process.SpawnSpec{
		Exe: executable, CommandLine: line, EnvBlock: block, Cwd: cwd,
		Security: r.security, Token: r.token, ParentJobs: []win32.HANDLE{r.job},
		Mitigations:            r.mitigations,
		CreationFlags:          win32.CREATE_NEW_PROCESS_GROUP,
		PreserveConsoleHandler: true,
	}, nil
}

func (r *execRuntime) ensureExecUserRoot(userSpec string, user rootfs.ResolvedUser, backend rootfs.IdentityBackend) (*rootfs.MountTable, error) {
	key := user.RootKey()
	r.execRootMu.Lock()
	defer r.execRootMu.Unlock()

	if r.execRoots == nil {
		r.execRoots = make(map[string]*rootfs.MountTable)
	}
	if existing, ok := r.execRoots[key]; ok {
		if err := rootfs.SyncAccountFilesWithIdentity(existing.EtcSource(), filepath.Join(existing.RootDir, "etc"), user, r.hostIdentity, backend); err != nil {
			return nil, err
		}
		return existing, nil
	}
	altRootDir := filepath.Join(r.containerDir, "root-u", key)
	altTable, err := buildRootfsMountTableWithRoot(altRootDir, r.deployDir, r.dataDir, r.containerMounts)
	if err != nil {
		return nil, err
	}
	prepOpts := rootfs.PrepareOptions{
		DeployDir:    r.deployDir,
		ContainerDir: r.containerDir,
		RootDir:      altRootDir,
		DataDir:      r.dataDir,
		Table:        altTable,
		User:         &user,
		Host:         r.hostIdentity,
		Backend:      backend,
	}
	if err := rootfs.EnsureRoot(prepOpts); err != nil {
		return nil, err
	}
	if err := rootfs.FinalizeStart(prepOpts); err != nil {
		return nil, err
	}
	if r.accountWatcher != nil {
		r.accountWatcher.Register(filepath.Join(altRootDir, "etc"), userSpec, user, r.hostIdentity, backend)
	}
	r.execRoots[key] = altTable
	return altTable, nil
}

func findExecCommand(cwd, name string, search []string, posix bool) (string, bool) {
	if filepath.IsAbs(name) || strings.ContainsAny(name, `/\`) {
		if !filepath.IsAbs(name) {
			name = filepath.Join(cwd, name)
		}
		info, err := os.Stat(name)
		return name, err == nil && !info.IsDir()
	}
	exts := commandExtensions(name, posix)
	for _, dir := range append([]string{cwd}, search...) {
		for _, ext := range exts {
			path := filepath.Join(dir, name+ext)
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				return path, true
			}
		}
	}
	return "", false
}

func (r *execRuntime) recordExecEvent(action, id string, attrs map[string]string) {
	if r.commitContext == nil || r.commitRecord == nil {
		return
	}
	if attrs == nil {
		attrs = make(map[string]string)
	}
	attrs["execID"] = id
	r.commitContext.Store.RecordLiveContainerEvent(r.commitRecord, action, attrs)
}

func (r *execRuntime) serve(c *execStream) {
	defer func() {
		_ = c.Close()
		r.mu.Lock()
		delete(r.connections, c)
		r.mu.Unlock()
	}()
	_ = c.SetDeadline(time.Now().Add(execStartupTimeout))
	kind, data, err := c.receive()
	if err != nil {
		return
	}
	if kind == commitAcquire {
		r.serveCapture(c, data)
		return
	}
	if kind == statsQuery {
		r.serveStats(c, data)
		return
	}
	if kind == topQuery {
		r.serveTop(c, data)
		return
	}
	var req execRequest
	if kind != execLaunch || json.Unmarshal(data, &req) != nil {
		_ = c.send(execError, []byte("invalid exec request"))
		return
	}
	spec, err := r.command(req)
	if err != nil {
		_ = c.send(execError, []byte(err.Error()))
		return
	}
	var files []*os.File
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	var stdio [3]win32.HANDLE
	var input *os.File
	var outputs [2]*os.File
	var terminal *terminalSession
	if req.TTY {
		if req.Terminal != terminalProtocol || req.Size != nil && !validTerminalSize(*req.Size) {
			_ = c.send(execError, []byte("ConPTY exec requires a terminal-capable client and valid dimensions"))
			return
		}
		var size win32.COORD
		if req.Size != nil {
			size = *req.Size
		}
		var terminalToken win32.HANDLE
		if r.security == nil {
			terminalToken = r.token
		}
		terminal, err = newTerminal(size, terminalToken)
		if err != nil {
			_ = c.send(execError, []byte(err.Error()))
			return
		}
		defer terminal.close(false)
		// Windows starts new process groups with Ctrl+C disabled.
		spec.CreationFlags &^= win32.CREATE_NEW_PROCESS_GROUP
		if req.Interactive && !req.Detach {
			input = terminal.input
		}
	} else {
		if req.Terminal != 0 || req.Size != nil {
			_ = c.send(execError, []byte("terminal options require exec --tty"))
			return
		}
		for i := range stdio {
			if req.Detach || (i == 0 && !req.Interactive) {
				access := os.O_WRONLY
				if i == 0 {
					access = os.O_RDONLY
				}
				f, e := os.OpenFile(`\\.\NUL`, access, 0)
				if e != nil {
					_ = c.send(execError, []byte(e.Error()))
					return
				}
				files = append(files, f)
				stdio[i] = win32.HANDLE(f.Fd())
			} else {
				read, write, e := os.Pipe()
				if e != nil {
					_ = c.send(execError, []byte(e.Error()))
					return
				}
				files = append(files, read, write)
				switch i {
				case 0:
					stdio[0], input = win32.HANDLE(read.Fd()), write
				case 1:
					stdio[1], outputs[0] = win32.HANDLE(write.Fd()), read
				case 2:
					stdio[2], outputs[1] = win32.HANDLE(write.Fd()), read
				}
			}
		}
		spec.Stdio = &stdio
	}
	execID, err := newRunID()
	if err != nil {
		_ = c.send(execError, []byte(err.Error()))
		return
	}
	r.mu.Lock()
	if r.closing || win32.WaitForSingleObject(r.primary, 0) != win32.WAIT_TIMEOUT {
		r.mu.Unlock()
		_ = c.send(execError, []byte("container is stopping"))
		return
	}
	if r.paused {
		r.mu.Unlock()
		_ = c.send(execError, []byte("container is paused; unpause it first"))
		return
	}
	if !req.NoEvents {
		r.recordExecEvent("exec_create", execID, nil)
	}
	var child *process.Child
	if terminal != nil {
		child, err = terminal.start(spec)
	} else {
		child, err = process.Start(spec)
	}
	if err == nil {
		r.children[child] = struct{}{}
		if !req.NoEvents {
			r.recordExecEvent("exec_start", execID, nil)
		}
	}
	r.mu.Unlock()
	if err != nil {
		if terminal != nil {
			err = fmt.Errorf("starting exec in ConPTY: %w", err)
		}
		_ = c.send(execError, []byte(err.Error()))
		return
	}
	defer func() {
		process.EndJob(child.Job)
		win32.WaitForSingleObject(child.Process, win32.INFINITE)
		if !req.NoEvents {
			attrs := make(map[string]string)
			if code, err := win32.GetExitCodeProcess(child.Process); err == nil {
				attrs["exitCode"] = strconv.FormatUint(uint64(code), 10)
			}
			r.recordExecEvent("exec_die", execID, attrs)
		}
		r.mu.Lock()
		delete(r.children, child)
		child.Close()
		r.mu.Unlock()
	}()
	// Close our copies of the child's pipe endpoints, allowing EOF to propagate.
	for _, f := range files {
		for _, h := range stdio {
			if win32.HANDLE(f.Fd()) == h {
				_ = f.Close()
				break
			}
		}
	}
	var acknowledgement []byte
	if terminal != nil {
		acknowledgement = []byte{terminalProtocol}
	}
	if err := c.send(execStarted, acknowledgement); err != nil {
		return
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return
	}
	if req.Detach {
		_ = c.Close()
		var drain sync.WaitGroup
		if terminal != nil {
			drain.Go(func() { terminal.pumpOutput(func([]byte) {}) })
		}
		win32.WaitForSingleObject(child.Process, win32.INFINITE)
		if terminal != nil {
			process.EndJob(child.Job)
			terminal.close(true)
			drain.Wait()
		}
		return
	}
	cancel := func() { win32.TerminateJobObject(child.Job, 1) }
	var outputWG, inputWG sync.WaitGroup
	if terminal != nil {
		outputWG.Go(func() {
			disconnected := false
			terminal.pumpOutput(func(data []byte) {
				if disconnected {
					return
				}
				timeout := time.Duration(0)
				if terminal.draining.Load() {
					timeout = attachWriteTimeout
				}
				if c.sendWithTimeout(execStdout, data, timeout) != nil {
					disconnected = true
					_ = c.Close()
					cancel()
				}
			})
		})
	} else {
		for i, output := range outputs {
			outputWG.Add(1)
			go func() {
				defer outputWG.Done()
				buf := make([]byte, 64*1024)
				for {
					n, err := output.Read(buf)
					if n > 0 && c.send(byte(int(execStdout)+i), buf[:n]) != nil {
						cancel()
						return
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}
	// One acknowledged stdin frame at a time keeps backpressure bounded while
	// leaving the reader free to observe cancellation or a disconnected caller.
	queue := make(chan []byte, 1)
	var inputPending atomic.Bool
	if input != nil {
		inputWG.Add(1)
		go func() {
			defer inputWG.Done()
			if terminal == nil {
				defer input.Close()
			}
			inputClosed := false
			for chunk := range queue {
				if !inputClosed {
					if _, err := input.Write(chunk); err != nil {
						if terminal != nil {
							_ = c.Close()
							cancel()
							return
						}
						_ = input.Close()
						inputClosed = true
					}
				}
				inputPending.Store(false)
				timeout := time.Duration(0)
				if terminal != nil && terminal.draining.Load() {
					timeout = attachWriteTimeout
				}
				if c.sendWithTimeout(execInputAck, nil, timeout) != nil {
					_ = c.Close()
					cancel()
					return
				}
			}
		}()
	}
	inputWG.Add(1)
	go func() {
		defer inputWG.Done()
		defer close(queue)
		eof := input == nil
		for {
			kind, data, err := c.receive()
			if err != nil {
				cancel()
				return
			}
			switch kind {
			case execResize:
				size, ok := terminalSize(data)
				if terminal == nil || !ok {
					cancel()
					return
				}
				terminal.resize(size)
			case execInterrupt:
				if terminal == nil || len(data) != 0 {
					cancel()
					return
				}
				terminal.interrupt()
			case execStdin:
				if eof || len(data) > 64*1024 || !inputPending.CompareAndSwap(false, true) {
					cancel()
					return
				}
				queue <- data
			case execEOF:
				if eof || len(data) != 0 || inputPending.Load() {
					cancel()
					return
				}
				eof = true
				if terminal == nil {
					_ = input.Close()
				}
			case execCancel:
				cancel()
				return
			default:
				cancel()
				return
			}
		}
	}()
	win32.WaitForSingleObject(child.Process, win32.INFINITE)
	code, waitErr := win32.GetExitCodeProcess(child.Process)
	process.EndJob(child.Job)
	if terminal != nil {
		terminal.close(true)
		_ = c.SetWriteDeadline(time.Now().Add(attachWriteTimeout))
	}
	outputWG.Wait()
	timeout := time.Duration(0)
	if terminal != nil {
		timeout = attachWriteTimeout
	}
	if waitErr == nil {
		var status [4]byte
		binary.LittleEndian.PutUint32(status[:], uint32(code))
		_ = c.sendWithTimeout(execExit, status[:], timeout)
	} else {
		_ = c.sendWithTimeout(execError, []byte(waitErr.Error()), timeout)
	}
	_ = c.Close()
	inputWG.Wait()
}
