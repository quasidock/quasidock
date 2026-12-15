// Package dockerapi implements a Docker-compatible Engine HTTP/1.1 API backed
// by Quasidock's local store and container runtime.
package dockerapi

import (
	stdcontext "context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quasidock/quasidock/internal/buildkitrpc"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/version"
	"github.com/quasidock/quasidock/internal/win32"
)

const (
	APIVersion    = "1.47"
	MinAPIVersion = "1.24"

	defaultBridgeID   = "quasidock-default"
	defaultBridgeName = "bridge"
)

// NetworkBackend abstracts Windows HCN operations so unit tests can mock them
// without requiring host elevation.
type NetworkBackend struct {
	List          func() ([]win32.HCNNetwork, error)
	Elevated      func() (bool, error)
	CreatePrivate func(string, func(string) error) (string, error)
	Inspect       func(string) (win32.HCNNetworkDetails, error)
	PrivateSubnet func(string) error
	LockMutation  func() (func(), error)
	HasEndpoints  func(string) (bool, error)
	DeleteNetwork func(string) error
}

// DefaultNetworkBackend binds the real Windows HCN APIs.
func DefaultNetworkBackend() NetworkBackend {
	return NetworkBackend{
		List:          win32.ListHCNNetworks,
		Elevated:      win32.ProcessElevated,
		CreatePrivate: win32.CreatePrivateHCNNetwork,
		Inspect:       win32.InspectHCNNetwork,
		PrivateSubnet: func(id string) error { _, err := win32.PrivateHCNSubnet(id); return err },
		LockMutation:  func() (func(), error) { return win32.LockHCNMutation(30_000) },
		HasEndpoints:  win32.HCNNetworkHasEndpoints,
		DeleteNetwork: win32.DeleteHCNNetwork,
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.w == nil {
		return len(p), nil
	}
	return s.w.Write(p)
}

// Server serves the Docker Engine HTTP API over a listener (typically a Windows
// named pipe listener created via win32.ListenPipeWithConfig).
type Server struct {
	base     *context.Context
	stderr   *syncWriter
	network  NetworkBackend
	buildkit *buildkitrpc.Server
	handler  http.Handler

	shutdownMu  sync.RWMutex
	shutdownCtx stdcontext.Context

	execMu sync.Mutex
	execs  map[string]*execRecord

	healthMu      sync.Mutex
	health        map[string]*healthMonitor
	healthContext stdcontext.Context
	stopHealth    stdcontext.CancelFunc
	healthProbeFn func(stdcontext.Context, string, []string, time.Duration) healthResult

	eventWatchMu     sync.Mutex
	eventWatcher     *store.EventWatcher
	eventWatchClosed bool

	attachMu      sync.Mutex
	pendingAttach map[string][]*attachWaiter
	activeAttach  map[string][]*run.AttachStream
}

// NewServer constructs a Docker Engine API server bound to ctx.Store.
func NewServer(ctx *context.Context, network *NetworkBackend) *Server {
	nb := DefaultNetworkBackend()
	if network != nil {
		nb = *network
	}
	stderr := ctx.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	output := &syncWriter{w: stderr}
	buildkitCtx := *ctx
	buildkitCtx.Env = maps.Clone(ctx.Env)
	if buildkitCtx.Store != nil {
		storeCopy := *buildkitCtx.Store
		storeCopy.Env = buildkitCtx.Env
		buildkitCtx.Store = &storeCopy
	}
	buildkitCtx.Stderr = output
	bk, _ := buildkitrpc.New(&buildkitCtx)
	healthContext, stopHealth := stdcontext.WithCancel(stdcontext.Background())
	s := &Server{
		base:          ctx,
		stderr:        output,
		network:       nb,
		buildkit:      bk,
		shutdownCtx:   stdcontext.Background(),
		execs:         make(map[string]*execRecord),
		health:        make(map[string]*healthMonitor),
		healthContext: healthContext,
		stopHealth:    stopHealth,
		pendingAttach: make(map[string][]*attachWaiter),
		activeAttach:  make(map[string][]*run.AttachStream),
	}
	s.handler = s.buildHandler()
	return s
}

// Close releases background resources owned by the server.
func (s *Server) Close() error {
	s.stopHealth()
	s.eventWatchMu.Lock()
	ew := s.eventWatcher
	s.eventWatcher = nil
	s.eventWatchClosed = true
	s.eventWatchMu.Unlock()
	if ew != nil {
		ew.Close()
	}
	if s.buildkit != nil {
		return s.buildkit.Close()
	}
	return nil
}

func (s *Server) subscribeEvents() (<-chan struct{}, func()) {
	if s.base == nil || s.base.Store == nil {
		return nil, nil
	}
	s.eventWatchMu.Lock()
	defer s.eventWatchMu.Unlock()
	if s.eventWatchClosed {
		return nil, nil
	}
	if s.eventWatcher == nil {
		w, err := s.base.Store.StartEventWatcher()
		if err != nil {
			return nil, nil
		}
		s.eventWatcher = w
	}
	ch, unsub := s.eventWatcher.Subscribe()
	if ch == nil {
		return nil, nil
	}
	return ch, unsub
}

func (s *Server) serverContext() stdcontext.Context {
	s.shutdownMu.RLock()
	ctx := s.shutdownCtx
	s.shutdownMu.RUnlock()
	if ctx == nil {
		return stdcontext.Background()
	}
	return ctx
}

// Handler returns the HTTP handler for testing or embedding.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Serve runs the HTTP/1.1 Engine API on ln until ctx is canceled.
func (s *Server) Serve(ctx stdcontext.Context, ln net.Listener) error {
	s.shutdownMu.Lock()
	s.shutdownCtx = ctx
	s.shutdownMu.Unlock()
	defer func() {
		_ = s.Close()
		s.shutdownMu.Lock()
		s.shutdownCtx = stdcontext.Background()
		s.shutdownMu.Unlock()
	}()

	srv := &http.Server{
		Handler:           s.handler,
		ErrorLog:          log.New(s.stderr, "", log.LstdFlags),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) stdcontext.Context { return ctx },
	}
	shutdownDone := make(chan struct{})
	stop := stdcontext.AfterFunc(ctx, func() {
		defer close(shutdownDone)
		shutdownCtx, cancel := stdcontext.WithTimeout(stdcontext.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		_ = srv.Close()
	})
	err := srv.Serve(ln)
	if !stop() {
		<-shutdownDone
	}
	if errors.Is(err, http.ErrServerClosed) || ctx.Err() != nil {
		return nil
	}
	return err
}

func (s *Server) requestContext() *context.Context {
	env := maps.Clone(s.base.Env)
	st := s.base.Store
	if st != nil {
		storeCopy := *st
		storeCopy.Env = env
		st = &storeCopy
	}
	return &context.Context{
		Store:   st,
		Env:     env,
		Verbose: s.base.Verbose,
		Stdout:  io.Discard,
		Stderr:  s.stderr,
	}
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	// System endpoints
	mux.HandleFunc("GET /_ping", s.handlePing)
	mux.HandleFunc("HEAD /_ping", s.handlePing)
	mux.HandleFunc("GET /version", s.handleVersion)
	mux.HandleFunc("GET /info", s.handleInfo)
	mux.HandleFunc("GET /events", s.handleEvents)
	mux.HandleFunc("GET /system/df", s.handleSystemDF)

	// Container endpoints
	mux.HandleFunc("GET /containers/json", s.handleContainerList)
	mux.HandleFunc("POST /containers/create", s.handleContainerCreate)
	mux.HandleFunc("POST /containers/prune", s.handleContainerPrune)
	mux.HandleFunc("GET /containers/{id}/json", s.handleContainerInspect)
	mux.HandleFunc("POST /containers/{id}/start", s.handleContainerStart)
	mux.HandleFunc("POST /containers/{id}/stop", s.handleContainerStop)
	mux.HandleFunc("POST /containers/{id}/restart", s.handleContainerRestart)
	mux.HandleFunc("POST /containers/{id}/kill", s.handleContainerKill)
	mux.HandleFunc("POST /containers/{id}/pause", s.handleContainerPause)
	mux.HandleFunc("POST /containers/{id}/unpause", s.handleContainerUnpause)
	mux.HandleFunc("DELETE /containers/{id}", s.handleContainerDelete)
	mux.HandleFunc("POST /containers/{id}/rename", s.handleContainerRename)
	mux.HandleFunc("POST /containers/{id}/update", s.handleContainerUpdate)
	mux.HandleFunc("POST /containers/{id}/wait", s.handleContainerWait)
	mux.HandleFunc("GET /containers/{id}/top", s.handleContainerTop)
	mux.HandleFunc("GET /containers/{id}/stats", s.handleContainerStats)
	mux.HandleFunc("GET /containers/{id}/changes", s.handleContainerChanges)
	mux.HandleFunc("GET /containers/{id}/logs", s.handleContainerLogs)
	mux.HandleFunc("POST /containers/{id}/attach", s.handleContainerAttach)
	mux.HandleFunc("POST /containers/{id}/resize", s.handleContainerResize)
	mux.HandleFunc("POST /containers/{id}/exec", s.handleExecCreate)
	mux.HandleFunc("HEAD /containers/{id}/archive", s.handleContainerArchiveHead)
	mux.HandleFunc("GET /containers/{id}/archive", s.handleContainerArchiveGet)
	mux.HandleFunc("PUT /containers/{id}/archive", s.handleContainerArchivePut)

	// Exec endpoints
	mux.HandleFunc("POST /exec/{id}/start", s.handleExecStart)
	mux.HandleFunc("GET /exec/{id}/json", s.handleExecInspect)
	mux.HandleFunc("POST /exec/{id}/resize", s.handleExecResize)

	// Image endpoints (names may contain '/', so use prefix dispatcher)
	mux.HandleFunc("GET /images/json", s.handleImageList)
	mux.HandleFunc("POST /images/create", s.handleImageCreate)
	mux.HandleFunc("POST /images/prune", s.handleImagePrune)
	mux.HandleFunc("GET /images/search", s.handleImageSearch)
	mux.HandleFunc("/images/", s.handleImageSubpath)

	// Volume endpoints
	mux.HandleFunc("GET /volumes", s.handleVolumeList)
	mux.HandleFunc("POST /volumes/create", s.handleVolumeCreate)
	mux.HandleFunc("POST /volumes/prune", s.handleVolumePrune)
	mux.HandleFunc("GET /volumes/{name}", s.handleVolumeInspect)
	mux.HandleFunc("DELETE /volumes/{name}", s.handleVolumeDelete)

	// Network endpoints
	mux.HandleFunc("GET /networks", s.handleNetworkList)
	mux.HandleFunc("POST /networks/create", s.handleNetworkCreate)
	mux.HandleFunc("POST /networks/prune", s.handleNetworkPrune)
	mux.HandleFunc("GET /networks/{id}", s.handleNetworkInspect)
	mux.HandleFunc("DELETE /networks/{id}", s.handleNetworkDelete)
	mux.HandleFunc("POST /networks/{id}/connect", s.handleNetworkConnect)
	mux.HandleFunc("POST /networks/{id}/disconnect", s.handleNetworkDisconnect)

	// BuildKit RPC & Build Cache endpoints
	if s.buildkit != nil {
		mux.HandleFunc("POST /grpc", s.buildkit.HandleGRPC)
		mux.HandleFunc("POST /session", s.buildkit.HandleSession)
	}
	mux.HandleFunc("POST /build/prune", s.handleBuildPrune)

	// Fallback returns Docker-style JSON 404.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("page not found: %s %s", r.Method, r.URL.Path))
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", APIVersion)
		w.Header().Set("Ostype", "windows")
		w.Header().Set("Docker-Experimental", "false")
		w.Header().Set("Server", "Quasidock/"+version.Version+" (windows)")

		if stripped, ok := stripAPIVersionPrefix(r.URL.Path); ok {
			cloned := r.Clone(r.Context())
			urlCopy := *r.URL
			urlCopy.Path = stripped
			if r.URL.RawPath != "" {
				if rawStripped, rawOK := stripAPIVersionPrefix(r.URL.RawPath); rawOK {
					urlCopy.RawPath = rawStripped
				}
			}
			cloned.URL = &urlCopy
			r = cloned
		}
		mux.ServeHTTP(w, r)
	})
}

func stripAPIVersionPrefix(path string) (string, bool) {
	if !strings.HasPrefix(path, "/v") {
		return path, false
	}
	rest := path[2:]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return path, false
	}
	ver := rest[:slash]
	major, minor, ok := strings.Cut(ver, ".")
	if !ok || !allDigits(major) || !allDigits(minor) {
		return path, false
	}
	return rest[slash:], true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"message": msg})
}

func writeMappedError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	status := http.StatusInternalServerError
	msg := err.Error()
	switch {
	case errors.Is(err, store.ErrContainerNotFound),
		errors.Is(err, store.ErrImageNotFound),
		errors.Is(err, win32.ErrHCNNetworkNotFound),
		errors.Is(err, os.ErrNotExist):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrContainerNameInUse),
		errors.Is(err, store.ErrContainerRunning),
		errors.Is(err, win32.ErrHCNNetworkExists):
		status = http.StatusConflict
	case errors.Is(err, store.ErrInvalidContainerName):
		status = http.StatusBadRequest
	case errors.Is(err, fs.ErrPermission):
		status = http.StatusForbidden
	case strings.Contains(msg, "is not running"),
		strings.Contains(msg, "is paused"),
		strings.Contains(msg, "is already paused"),
		strings.Contains(msg, "is not paused"),
		strings.Contains(msg, "cannot remove running"),
		strings.Contains(msg, "referenced by"),
		strings.Contains(msg, "already exists"),
		strings.Contains(msg, "already connected"),
		strings.Contains(msg, "in use"):
		status = http.StatusConflict
	case strings.Contains(msg, "invalid "),
		strings.Contains(msg, "unsupported "),
		strings.Contains(msg, "must be "),
		strings.Contains(msg, "cannot combine"),
		strings.Contains(msg, "requires "):
		status = http.StatusBadRequest
	}
	writeError(w, status, msg)
}

func queryBool(r *http.Request, name string) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(name)))
	return v == "1" || v == "true" || v == "yes"
}

func queryBoolDefault(r *http.Request, name string, def bool) bool {
	if !r.URL.Query().Has(name) {
		return def
	}
	return queryBool(r, name)
}

func queryInt(r *http.Request, name string, def int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: expected integer", name, raw)
	}
	return v, nil
}

// parseDockerFilters decodes Docker's JSON query filter parameter, accepting
// both map[string]map[string]bool (standard Docker CLI/SDK) and map[string][]string.
func parseDockerFilters(raw string) (map[string][]string, error) {
	out := make(map[string][]string)
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &generic); err != nil {
		return nil, fmt.Errorf("invalid filters JSON: %w", err)
	}
	for k, v := range generic {
		var list []string
		if err := json.Unmarshal(v, &list); err == nil {
			out[k] = append(out[k], list...)
			continue
		}
		var set map[string]bool
		if err := json.Unmarshal(v, &set); err == nil {
			for val, enabled := range set {
				if enabled {
					out[k] = append(out[k], val)
				}
			}
			continue
		}
		return nil, fmt.Errorf("invalid filter value for %q", k)
	}
	return out, nil
}

func parseDockerTime(raw string, now time.Time) (time.Time, error) {
	parts := strings.Split(raw, ".")
	if len(parts) <= 2 {
		if seconds, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
			var nanos int64
			valid := true
			if len(parts) == 2 {
				frac := parts[1]
				valid = len(frac) > 0 && len(frac) <= 9 && allDigits(frac)
				if valid {
					nanos, _ = strconv.ParseInt(frac+strings.Repeat("0", 9-len(frac)), 10, 64)
					if strings.HasPrefix(raw, "-") {
						nanos = -nanos
					}
				}
			}
			if valid {
				return time.Unix(seconds, nanos), nil
			}
		}
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02"} {
		if ts, err := time.ParseInLocation(layout, raw, now.Location()); err == nil {
			return ts, nil
		}
	}
	if d, err := time.ParseDuration(raw); err == nil {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q", raw)
}

func randomHexID() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
