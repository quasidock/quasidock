package buildkitrpc

import (
	"bytes"
	stdcontext "context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sync"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const statusRetention = 30 * time.Second

type statusSubscriber struct {
	ch chan *controlapi.StatusResponse
}

// buildStatus buffers and fans out BuildKit Vertex, VertexLog, and VertexWarning
// events for a single Solve Ref.
type buildStatus struct {
	mu          sync.Mutex
	ref         string
	started     map[string]time.Time
	events      []*controlapi.StatusResponse
	subscribers map[*statusSubscriber]struct{}
	finished    bool
}

func newBuildStatus(ref string) *buildStatus {
	return &buildStatus{
		ref:         ref,
		started:     make(map[string]time.Time),
		subscribers: make(map[*statusSubscriber]struct{}),
	}
}

func (s *Server) statusFor(ref string) *buildStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.statuses[ref]; ok {
		return st
	}
	st := newBuildStatus(ref)
	s.statuses[ref] = st
	return st
}

func (s *Server) scheduleStatusCleanup(ref string) {
	time.AfterFunc(statusRetention, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if st, ok := s.statuses[ref]; ok && st.isFinished() {
			delete(s.statuses, ref)
		}
	})
}

func (bs *buildStatus) isFinished() bool {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	return bs.finished
}

func syntheticVertexDigest(ref, id string) string {
	sum := sha256.Sum256([]byte(ref + "\x00" + id))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (bs *buildStatus) broadcast(resp *controlapi.StatusResponse) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if bs.finished {
		return
	}
	bs.events = append(bs.events, resp)
	for sub := range bs.subscribers {
		select {
		case sub.ch <- resp:
		default:
		}
	}
}

func (bs *buildStatus) StartVertex(id, name string) string {
	dgst := syntheticVertexDigest(bs.ref, id)
	nowTime := time.Now()
	bs.mu.Lock()
	bs.started[dgst] = nowTime
	bs.mu.Unlock()
	now := timestamppb.New(nowTime)
	bs.broadcast(&controlapi.StatusResponse{
		Vertexes: []*controlapi.Vertex{
			{
				Digest:  dgst,
				Name:    name,
				Started: now,
			},
		},
	})
	return dgst
}

func (bs *buildStatus) CompleteVertex(dgst, name string, cached bool, err error) {
	completedTime := time.Now()
	bs.mu.Lock()
	startedTime, ok := bs.started[dgst]
	bs.mu.Unlock()
	if !ok {
		startedTime = completedTime
	}
	vtx := &controlapi.Vertex{
		Digest:    dgst,
		Name:      name,
		Started:   timestamppb.New(startedTime),
		Completed: timestamppb.New(completedTime),
		Cached:    cached,
	}
	if err != nil {
		vtx.Error = err.Error()
	}
	bs.broadcast(&controlapi.StatusResponse{
		Vertexes: []*controlapi.Vertex{vtx},
	})
}

func (bs *buildStatus) EmitLog(dgst string, stream int64, msg []byte) {
	if len(msg) == 0 {
		return
	}
	bs.broadcast(&controlapi.StatusResponse{
		Logs: []*controlapi.VertexLog{
			{
				Vertex:    dgst,
				Timestamp: timestamppb.Now(),
				Stream:    stream,
				Msg:       append([]byte(nil), msg...),
			},
		},
	})
}

func (bs *buildStatus) EmitWarning(dgst string, level int64, short []byte, detail [][]byte, url string) {
	bs.broadcast(&controlapi.StatusResponse{
		Warnings: []*controlapi.VertexWarning{
			{
				Vertex: dgst,
				Level:  level,
				Short:  append([]byte(nil), short...),
				Detail: detail,
				Url:    url,
			},
		},
	})
}

func (bs *buildStatus) Finish() {
	bs.mu.Lock()
	if bs.finished {
		bs.mu.Unlock()
		return
	}
	bs.finished = true
	for sub := range bs.subscribers {
		close(sub.ch)
		delete(bs.subscribers, sub)
	}
	bs.mu.Unlock()
}

func (bs *buildStatus) Subscribe(ctx stdcontext.Context) ([]*controlapi.StatusResponse, <-chan *controlapi.StatusResponse, func()) {
	bs.mu.Lock()
	replay := append([]*controlapi.StatusResponse(nil), bs.events...)
	if bs.finished {
		bs.mu.Unlock()
		ch := make(chan *controlapi.StatusResponse)
		close(ch)
		return replay, ch, func() {}
	}
	sub := &statusSubscriber{ch: make(chan *controlapi.StatusResponse, 64)}
	bs.subscribers[sub] = struct{}{}
	bs.mu.Unlock()

	unsub := func() {
		bs.mu.Lock()
		if _, ok := bs.subscribers[sub]; ok {
			delete(bs.subscribers, sub)
			close(sub.ch)
		}
		bs.mu.Unlock()
	}
	go func() {
		<-ctx.Done()
		unsub()
	}()
	return replay, sub.ch, unsub
}

func (bs *buildStatus) LogWriter(dgst string) io.Writer {
	return &statusLogWriter{bs: bs, dgst: dgst}
}

type statusLogWriter struct {
	mu   sync.Mutex
	bs   *buildStatus
	dgst string
	buf  bytes.Buffer
}

func (w *statusLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		line, err := w.buf.ReadBytes('\n')
		if err != nil {
			w.buf.Write(line)
			break
		}
		w.bs.EmitLog(w.dgst, 2, line)
	}
	return len(p), nil
}

func (w *statusLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		msg := append([]byte(nil), w.buf.Bytes()...)
		w.buf.Reset()
		if msg[len(msg)-1] != '\n' {
			msg = append(msg, '\n')
		}
		w.bs.EmitLog(w.dgst, 2, msg)
	}
}
