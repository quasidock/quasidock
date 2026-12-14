package dockerapi

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quasidock/quasidock/internal/containerlog"
	"github.com/quasidock/quasidock/internal/run"
)

const (
	dockerStreamStdout byte = 1
	dockerStreamStderr byte = 2

	maxRetainedExecs = 256
)

type closeWriter interface {
	CloseWrite() error
}

// stdcopyWriter writes either raw bytes (tty=true) or Docker 8-byte multiplexed
// frames ([streamType, 0, 0, 0, uint32BE(len)]) when tty=false.
type stdcopyWriter struct {
	mu      sync.Mutex
	w       io.Writer
	flusher func() error
	tty     bool
}

func (sw *stdcopyWriter) writeStream(streamType byte, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if !sw.tty {
		var hdr [8]byte
		hdr[0] = streamType
		binary.BigEndian.PutUint32(hdr[4:8], uint32(len(p)))
		if _, err := sw.w.Write(hdr[:]); err != nil {
			return err
		}
	}
	if _, err := sw.w.Write(p); err != nil {
		return err
	}
	if sw.flusher != nil {
		if err := sw.flusher(); err != nil {
			return err
		}
	}
	return nil
}

type streamFuncWriter func([]byte) error

func (f streamFuncWriter) Write(p []byte) (int, error) {
	if err := f(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *Server) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	rec, err := s.base.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}

	wantStdout := queryBool(r, "stdout")
	wantStderr := queryBool(r, "stderr")
	if !wantStdout && !wantStderr {
		writeError(w, http.StatusBadRequest, "you must choose at least one stream (stdout or stderr)")
		return
	}
	follow := queryBool(r, "follow")
	timestamps := queryBool(r, "timestamps")

	tail := -1
	if rawTail := strings.TrimSpace(r.URL.Query().Get("tail")); rawTail != "" && !strings.EqualFold(rawTail, "all") {
		n, parseErr := strconv.Atoi(rawTail)
		if parseErr != nil || n < 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid tail %q", rawTail))
			return
		}
		tail = n
	}

	now := time.Now()
	var since, until *time.Time
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" && raw != "0" {
		ts, parseErr := parseDockerTime(raw, now)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, parseErr.Error())
			return
		}
		since = &ts
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("until")); raw != "" && raw != "0" {
		ts, parseErr := parseDockerTime(raw, now)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, parseErr.Error())
			return
		}
		until = &ts
	}
	if since != nil && until != nil && since.After(*until) {
		writeError(w, http.StatusBadRequest, "since must not be later than until")
		return
	}

	if rec.Config.Tty {
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
	} else {
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
	}
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	sw := &stdcopyWriter{
		w:   w,
		tty: rec.Config.Tty,
		flusher: func() error {
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		},
	}
	if flusher != nil {
		flusher.Flush()
	}

	// Quasidock merges stdout and stderr into container.log; emit on stdout
	// when requested, or stderr if only stderr was requested.
	streamType := dockerStreamStdout
	if !wantStdout {
		streamType = dockerStreamStderr
	}
	out := streamFuncWriter(func(p []byte) error {
		return sw.writeStream(streamType, p)
	})
	running := func() bool { return s.base.Store.IsContainerRunning(rec.ID) }
	_ = containerlog.StreamLogs(r.Context(), rec.LogPath, running, containerlog.StreamOptions{
		Tail:       tail,
		Follow:     follow,
		Timestamps: timestamps,
		Since:      since,
		Until:      until,
	}, out, io.Discard, 50*time.Millisecond)
}

func hijackDockerStream(w http.ResponseWriter, r *http.Request, tty bool) (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("server does not support connection hijacking")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	contentType := "application/vnd.docker.multiplexed-stream"
	if tty {
		contentType = "application/vnd.docker.raw-stream"
	}
	upgrade := strings.EqualFold(r.Header.Get("Upgrade"), "tcp") ||
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
	if upgrade {
		_, err = fmt.Fprintf(rw,
			"HTTP/1.1 101 UPGRADED\r\nContent-Type: %s\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nApi-Version: %s\r\n\r\n",
			contentType, APIVersion)
	} else {
		_, err = fmt.Fprintf(rw,
			"HTTP/1.1 200 OK\r\nContent-Type: %s\r\nApi-Version: %s\r\n\r\n",
			contentType, APIVersion)
	}
	if err == nil {
		err = rw.Flush()
	}
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, rw, nil
}

func finishHijackedConn(conn net.Conn, rw *bufio.ReadWriter) {
	if rw != nil {
		_ = rw.Flush()
	}
	if cw, ok := conn.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
	_ = conn.Close()
}

// hijackedStdin drains any bytes buffered by net/http before Hijack and then
// reads directly from the underlying net.Conn. Bypassing net/http's connReader
// prevents a client half-close (CloseWrite -> io.EOF) from canceling r.Context(),
// and CloseRead cancels a blocked stdin read when the container/exec exits.
type hijackedStdin struct {
	r    io.Reader
	conn net.Conn
}

func newHijackedStdin(conn net.Conn, rw *bufio.ReadWriter) *hijackedStdin {
	var r io.Reader = conn
	if rw != nil && rw.Reader != nil {
		if n := rw.Reader.Buffered(); n > 0 {
			r = io.MultiReader(io.LimitReader(rw.Reader, int64(n)), conn)
		}
	}
	return &hijackedStdin{r: r, conn: conn}
}

func (h *hijackedStdin) Read(p []byte) (int, error) {
	return h.r.Read(p)
}

func (h *hijackedStdin) CloseRead() error {
	return h.conn.SetReadDeadline(time.Unix(1, 0))
}

type attachWaiter struct {
	opts run.AttachStreamOptions
	ch   chan attachWaitResult
	once sync.Once
}

type attachWaitResult struct {
	stream *run.AttachStream
	err    error
}

func (w *attachWaiter) deliver(stream *run.AttachStream, err error) {
	w.once.Do(func() {
		w.ch <- attachWaitResult{stream: stream, err: err}
	})
}

func (s *Server) registerPendingAttach(containerID string, w *attachWaiter) {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	s.pendingAttach[containerID] = append(s.pendingAttach[containerID], w)
}

func (s *Server) removePendingAttach(containerID string, target *attachWaiter) {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	list := s.pendingAttach[containerID]
	for i, w := range list {
		if w == target {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(s.pendingAttach, containerID)
	} else {
		s.pendingAttach[containerID] = list
	}
}

func (s *Server) popPendingAttach(containerID string) []*attachWaiter {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	list := s.pendingAttach[containerID]
	delete(s.pendingAttach, containerID)
	return list
}

func (s *Server) trackActiveAttach(containerID string, stream *run.AttachStream) func() {
	s.attachMu.Lock()
	s.activeAttach[containerID] = append(s.activeAttach[containerID], stream)
	s.attachMu.Unlock()
	return func() {
		s.attachMu.Lock()
		defer s.attachMu.Unlock()
		list := s.activeAttach[containerID]
		for i, item := range list {
			if item == stream {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(s.activeAttach, containerID)
		} else {
			s.activeAttach[containerID] = list
		}
	}
}

func (s *Server) handleContainerAttach(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	reqCtx := s.requestContext()
	rec, err := reqCtx.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}

	wantLogs := queryBool(r, "logs")
	wantStream := queryBool(r, "stream")
	wantStdin := queryBool(r, "stdin")
	wantStdout := queryBool(r, "stdout")
	wantStderr := queryBool(r, "stderr")

	var liveStream *run.AttachStream
	var waiter *attachWaiter
	if wantStream {
		if reqCtx.Store.IsContainerRunning(rec.ID) {
			liveStream, rec, err = run.DialRunningAttachStream(reqCtx, rec.ID, run.AttachStreamOptions{Stdin: wantStdin})
			if err != nil {
				writeMappedError(w, err)
				return
			}
		} else {
			// Support Docker CLI's create -> attach -> start flow.
			waiter = &attachWaiter{
				opts: run.AttachStreamOptions{Stdin: wantStdin},
				ch:   make(chan attachWaitResult, 1),
			}
			s.registerPendingAttach(rec.ID, waiter)
		}
	}

	conn, rw, err := hijackDockerStream(w, r, rec.Config.Tty)
	if err != nil {
		if liveStream != nil {
			_ = liveStream.Close()
		}
		if waiter != nil {
			s.removePendingAttach(rec.ID, waiter)
		}
		writeMappedError(w, err)
		return
	}
	defer finishHijackedConn(conn, rw)

	sw := &stdcopyWriter{
		w:       rw,
		tty:     rec.Config.Tty,
		flusher: rw.Flush,
	}

	srvCtx := s.serverContext()
	if wantLogs && (wantStdout || wantStderr) {
		streamType := dockerStreamStdout
		if !wantStdout {
			streamType = dockerStreamStderr
		}
		_ = containerlog.StreamLogs(srvCtx, rec.LogPath, func() bool { return false }, containerlog.StreamOptions{
			Tail: -1,
		}, streamFuncWriter(func(p []byte) error {
			return sw.writeStream(streamType, p)
		}), io.Discard, 50*time.Millisecond)
	}

	if !wantStream {
		return
	}

	clientInput := newHijackedStdin(conn, rw)

	if waiter != nil {
		defer s.removePendingAttach(rec.ID, waiter)
		// Detect premature client disconnect while waiting for POST /start.
		clientGone := make(chan struct{})
		if !wantStdin {
			go func() {
				var peek [1]byte
				_, _ = clientInput.Read(peek[:])
				close(clientGone)
			}()
		}
		select {
		case res := <-waiter.ch:
			if res.err != nil {
				return
			}
			liveStream = res.stream
		case <-clientGone:
			return
		case <-srvCtx.Done():
			return
		}
	}

	defer func() { _ = liveStream.Close() }()
	untrack := s.trackActiveAttach(rec.ID, liveStream)
	defer untrack()

	var stdinReader io.Reader
	if wantStdin {
		stdinReader = clientInput
	}
	var onStdout, onStderr func([]byte) error
	if wantStdout {
		onStdout = func(p []byte) error { return sw.writeStream(dockerStreamStdout, p) }
	}
	if wantStderr {
		onStderr = func(p []byte) error { return sw.writeStream(dockerStreamStderr, p) }
	}
	_, _ = liveStream.Pump(srvCtx, stdinReader, onStdout, onStderr)
}

func (s *Server) handleContainerResize(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	rows, cols, err := parseResizeQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	reqCtx := s.requestContext()
	rec, err := reqCtx.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	s.attachMu.Lock()
	active := append([]*run.AttachStream(nil), s.activeAttach[rec.ID]...)
	s.attachMu.Unlock()
	if len(active) > 0 {
		for _, stream := range active {
			if err := stream.Resize(rows, cols); err != nil {
				writeMappedError(w, err)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := run.ResizeContainer(reqCtx, rec.ID, rows, cols); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func parseResizeQuery(r *http.Request) (rows, cols uint16, err error) {
	hVal, err := strconv.ParseUint(strings.TrimSpace(r.URL.Query().Get("h")), 10, 16)
	if err != nil || hVal == 0 {
		return 0, 0, errors.New("h query parameter must be a positive integer")
	}
	wVal, err := strconv.ParseUint(strings.TrimSpace(r.URL.Query().Get("w")), 10, 16)
	if err != nil || wVal == 0 {
		return 0, 0, errors.New("w query parameter must be a positive integer")
	}
	return uint16(hVal), uint16(wVal), nil
}

type execRecord struct {
	mu           sync.Mutex
	id           string
	containerID  string
	cmd          []string
	env          []string
	user         string
	workingDir   string
	attachStdin  bool
	attachStdout bool
	attachStderr bool
	tty          bool
	started      bool
	running      bool
	exitCode     *int
	stream       *run.ExecStream
	createdAt    time.Time
}

func (s *Server) handleExecCreate(w http.ResponseWriter, r *http.Request) {
	target := r.PathValue("id")
	var body struct {
		AttachStdin  bool     `json:"AttachStdin"`
		AttachStdout bool     `json:"AttachStdout"`
		AttachStderr bool     `json:"AttachStderr"`
		Tty          bool     `json:"Tty"`
		Env          []string `json:"Env"`
		Cmd          []string `json:"Cmd"`
		User         string   `json:"User"`
		WorkingDir   string   `json:"WorkingDir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid exec create payload: "+err.Error())
		return
	}
	if len(body.Cmd) == 0 || body.Cmd[0] == "" {
		writeError(w, http.StatusBadRequest, "Cmd is required")
		return
	}

	reqCtx := s.requestContext()
	rec, err := reqCtx.Store.ResolveContainer(target)
	if err != nil {
		writeMappedError(w, err)
		return
	}
	if !rec.State.Running || !reqCtx.Store.IsContainerRunning(rec.ID) {
		writeError(w, http.StatusConflict, fmt.Sprintf("container %s is not running", rec.ShortID()))
		return
	}
	if rec.State.Paused {
		writeError(w, http.StatusConflict, fmt.Sprintf("container %s is paused, unpause the container before exec", rec.ShortID()))
		return
	}

	execID, err := randomHexID()
	if err != nil {
		writeMappedError(w, err)
		return
	}
	ex := &execRecord{
		id:           execID,
		containerID:  rec.ID,
		cmd:          append([]string(nil), body.Cmd...),
		env:          append([]string(nil), body.Env...),
		user:         body.User,
		workingDir:   body.WorkingDir,
		attachStdin:  body.AttachStdin,
		attachStdout: body.AttachStdout,
		attachStderr: body.AttachStderr,
		tty:          body.Tty,
		createdAt:    time.Now(),
	}

	s.execMu.Lock()
	if len(s.execs) >= maxRetainedExecs {
		s.evictCompletedExecsLocked()
	}
	s.execs[execID] = ex
	s.execMu.Unlock()

	writeJSON(w, http.StatusCreated, map[string]string{"Id": execID})
}

func (s *Server) evictCompletedExecsLocked() {
	var oldestID string
	var oldestTime time.Time
	for id, ex := range s.execs {
		ex.mu.Lock()
		done := ex.started && !ex.running
		t := ex.createdAt
		ex.mu.Unlock()
		if done && (oldestID == "" || t.Before(oldestTime)) {
			oldestID = id
			oldestTime = t
		}
	}
	if oldestID != "" {
		delete(s.execs, oldestID)
	}
}

func (s *Server) getExec(id string) (*execRecord, bool) {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	ex, ok := s.execs[id]
	return ex, ok
}

func (s *Server) handleExecStart(w http.ResponseWriter, r *http.Request) {
	ex, ok := s.getExec(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "No such exec instance: "+r.PathValue("id"))
		return
	}

	var body struct {
		Detach      bool    `json:"Detach"`
		Tty         bool    `json:"Tty"`
		ConsoleSize *[2]int `json:"ConsoleSize"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid exec start payload: "+err.Error())
		return
	}

	ex.mu.Lock()
	if ex.started {
		ex.mu.Unlock()
		writeError(w, http.StatusConflict, "exec instance already started")
		return
	}
	tty := ex.tty || body.Tty
	ex.tty = tty
	ex.started = true
	ex.running = true
	var rows, cols uint16
	if body.ConsoleSize != nil && body.ConsoleSize[0] > 0 && body.ConsoleSize[1] > 0 {
		rows = uint16(body.ConsoleSize[0])
		cols = uint16(body.ConsoleSize[1])
	}
	opts := run.ExecStreamOptions{
		Container:   ex.containerID,
		Args:        ex.cmd,
		Env:         ex.env,
		User:        ex.user,
		Workdir:     ex.workingDir,
		Detach:      body.Detach,
		Interactive: ex.attachStdin && !body.Detach,
		TTY:         tty,
		Rows:        rows,
		Cols:        cols,
	}
	ex.mu.Unlock()

	stream, err := run.StartExecStream(s.requestContext(), opts)
	if err != nil {
		ex.mu.Lock()
		ex.running = false
		code := 126
		ex.exitCode = &code
		ex.mu.Unlock()
		writeMappedError(w, err)
		return
	}

	if body.Detach {
		_ = stream.Close()
		ex.mu.Lock()
		ex.running = false
		code := 0
		ex.exitCode = &code
		ex.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}

	ex.mu.Lock()
	ex.stream = stream
	ex.mu.Unlock()

	conn, rw, err := hijackDockerStream(w, r, tty)
	if err != nil {
		_ = stream.Close()
		ex.mu.Lock()
		ex.running = false
		ex.stream = nil
		code := 1
		ex.exitCode = &code
		ex.mu.Unlock()
		writeMappedError(w, err)
		return
	}
	defer finishHijackedConn(conn, rw)

	sw := &stdcopyWriter{
		w:       rw,
		tty:     tty,
		flusher: rw.Flush,
	}

	var stdinReader io.Reader
	if ex.attachStdin {
		stdinReader = newHijackedStdin(conn, rw)
	}
	var onStdout, onStderr func([]byte) error
	if ex.attachStdout || tty {
		onStdout = func(p []byte) error { return sw.writeStream(dockerStreamStdout, p) }
	}
	if ex.attachStderr && !tty {
		onStderr = func(p []byte) error { return sw.writeStream(dockerStreamStderr, p) }
	}

	exitCode, pumpErr := stream.Pump(s.serverContext(), stdinReader, onStdout, onStderr)
	_ = stream.Close()

	code := int(exitCode)
	if pumpErr != nil && exitCode == 0 {
		code = 1
	}
	ex.mu.Lock()
	ex.running = false
	ex.stream = nil
	ex.exitCode = &code
	ex.mu.Unlock()
}

func (s *Server) handleExecInspect(w http.ResponseWriter, r *http.Request) {
	ex, ok := s.getExec(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "No such exec instance: "+r.PathValue("id"))
		return
	}
	ex.mu.Lock()
	defer ex.mu.Unlock()

	var entrypoint string
	var args []string
	if len(ex.cmd) > 0 {
		entrypoint = ex.cmd[0]
		args = append([]string(nil), ex.cmd[1:]...)
	} else {
		args = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ID":          ex.id,
		"Running":     ex.running,
		"ExitCode":    ex.exitCode,
		"OpenStdin":   ex.attachStdin,
		"OpenStderr":  ex.attachStderr,
		"OpenStdout":  ex.attachStdout,
		"CanRemove":   false,
		"ContainerID": ex.containerID,
		"DetachKeys":  "",
		"Pid":         0,
		"ProcessConfig": map[string]any{
			"privileged": false,
			"tty":        ex.tty,
			"user":       ex.user,
			"entrypoint": entrypoint,
			"arguments":  args,
		},
	})
}

func (s *Server) handleExecResize(w http.ResponseWriter, r *http.Request) {
	ex, ok := s.getExec(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "No such exec instance: "+r.PathValue("id"))
		return
	}
	rows, cols, err := parseResizeQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ex.mu.Lock()
	stream := ex.stream
	ex.mu.Unlock()
	if stream == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := stream.Resize(rows, cols); err != nil {
		writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
