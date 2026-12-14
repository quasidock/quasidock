// Package buildkitrpc implements BuildKit Control, LLBBridge gateway, and
// session RPC endpoints over Docker Engine HTTP/1.1 h2c upgrades.
package buildkitrpc

import (
	"bufio"
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"

	controlapi "github.com/moby/buildkit/api/services/control"
	gwapi "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/quasidock/quasidock/internal/context"
	"google.golang.org/grpc"
)

const maxGRPCMsgSize = 16 << 20 // 16 MiB

// Server handles BuildKit /grpc and /session upgrades as well as Control and
// LLBBridge gRPC services backed by Quasidock's store and builder.
type Server struct {
	controlapi.UnimplementedControlServer

	base       *context.Context
	ctx        stdcontext.Context
	cancel     stdcontext.CancelFunc
	sessions   *session.Manager
	grpcServer *grpc.Server
	ln         *hijackListener
	serveDone  chan struct{}
	closeOnce  sync.Once

	mu        sync.Mutex
	buildCond *sync.Cond
	builds    map[string]*activeBuild
	statuses  map[string]*buildStatus
}

// New constructs a BuildKit RPC server bound to base.
func New(base *context.Context) (*Server, error) {
	sm, err := session.NewManager()
	if err != nil {
		return nil, fmt.Errorf("creating buildkit session manager: %w", err)
	}
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	s := &Server{
		base:      base,
		ctx:       ctx,
		cancel:    cancel,
		sessions:  sm,
		ln:        newHijackListener(),
		serveDone: make(chan struct{}),
		builds:    make(map[string]*activeBuild),
		statuses:  make(map[string]*buildStatus),
	}
	s.buildCond = sync.NewCond(&s.mu)
	s.grpcServer = grpc.NewServer(
		grpc.MaxRecvMsgSize(maxGRPCMsgSize),
		grpc.MaxSendMsgSize(maxGRPCMsgSize),
		grpc.UnaryInterceptor(grpcerrors.UnaryServerInterceptor),
		grpc.StreamInterceptor(grpcerrors.StreamServerInterceptor),
	)
	controlapi.RegisterControlServer(s.grpcServer, s)
	gwapi.RegisterLLBBridgeServer(s.grpcServer, &gatewayServer{srv: s})

	go func() {
		defer close(s.serveDone)
		_ = s.grpcServer.Serve(s.ln)
	}()
	return s, nil
}

// Close shuts down the gRPC server, session connections, and active status streams.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.ln.Close()
		s.grpcServer.Stop()
		<-s.serveDone

		s.mu.Lock()
		for _, ab := range s.builds {
			ab.closeResults()
		}
		for _, st := range s.statuses {
			st.Finish()
		}
		s.buildCond.Broadcast()
		s.mu.Unlock()
	})
	return nil
}

func (s *Server) requestContext() *context.Context {
	stderr := s.base.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	return &context.Context{
		Store:   s.base.Store,
		Env:     maps.Clone(s.base.Env),
		Verbose: s.base.Verbose,
		Stdout:  io.Discard,
		Stderr:  stderr,
	}
}

// HandleGRPC upgrades POST /grpc to h2c and feeds the connection to the BuildKit gRPC server.
func (s *Server) HandleGRPC(w http.ResponseWriter, r *http.Request) {
	conn, err := upgradeH2C(w, r)
	if err != nil {
		return
	}
	if err := s.ln.Push(conn); err != nil {
		_ = conn.Close()
	}
}

// HandleSession upgrades POST /session to h2c and registers the reverse-gRPC BuildKit session.
func (s *Server) HandleSession(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("X-Docker-Expose-Session-Uuid")) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing X-Docker-Expose-Session-Uuid header")
		return
	}
	conn, err := upgradeH2C(w, r)
	if err != nil {
		return
	}
	ctx, cancel := stdcontext.WithCancel(s.ctx)
	transport := &sessionConn{Conn: conn, cancel: cancel}
	defer func() { _ = transport.Close() }()
	_ = s.sessions.HandleConn(ctx, transport, r.Header)
}

// An upgraded session has a single transport. Cancel it as soon as reads fail
// or gRPC closes the connection so BuildKit can unregister it immediately.
type sessionConn struct {
	net.Conn
	cancel stdcontext.CancelFunc
}

func (c *sessionConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.cancel()
	}
	return n, err
}

func (c *sessionConn) Close() error {
	c.cancel()
	return c.Conn.Close()
}

func upgradeH2C(w http.ResponseWriter, r *http.Request) (net.Conn, error) {
	proto := strings.TrimSpace(r.Header.Get("Upgrade"))
	if !strings.EqualFold(proto, "h2c") {
		msg := fmt.Sprintf("unsupported upgrade protocol %q (expected h2c)", proto)
		if proto == "" {
			msg = "Upgrade: h2c header is required"
		}
		writeJSONError(w, http.StatusBadRequest, msg)
		return nil, errors.New(msg)
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "server does not support connection hijacking")
		return nil, errors.New("hijacker unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to hijack connection: "+err.Error())
		return nil, err
	}
	if _, err := io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return wrapBufferedConn(conn, rw), nil
}

func writeJSONError(w http.ResponseWriter, statusCode int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func wrapBufferedConn(conn net.Conn, rw *bufio.ReadWriter) net.Conn {
	if rw == nil || rw.Reader == nil {
		return conn
	}
	n := rw.Reader.Buffered()
	if n <= 0 {
		return conn
	}
	return &bufferedConn{
		Conn: conn,
		r:    io.MultiReader(io.LimitReader(rw.Reader, int64(n)), conn),
	}
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

type hijackAddr string

func (a hijackAddr) Network() string { return "h2c" }
func (a hijackAddr) String() string  { return string(a) }

type hijackListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newHijackListener() *hijackListener {
	return &hijackListener{
		conns:  make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *hijackListener) Push(conn net.Conn) error {
	select {
	case <-l.closed:
		return net.ErrClosed
	default:
	}
	select {
	case l.conns <- conn:
		return nil
	case <-l.closed:
		return net.ErrClosed
	}
}

func (l *hijackListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *hijackListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
		for {
			select {
			case conn := <-l.conns:
				_ = conn.Close()
			default:
				return
			}
		}
	})
	return nil
}

func (l *hijackListener) Addr() net.Addr {
	return hijackAddr("buildkit-grpc")
}
