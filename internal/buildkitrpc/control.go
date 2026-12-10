package buildkitrpc

import (
	stdcontext "context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	apitypes "github.com/moby/buildkit/api/types"
	"github.com/moby/buildkit/session/grpchijack"
	"github.com/moby/buildkit/solver/pb"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/version"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const timestampHeaderKey = "buildkit-current-timestamp"

type buildReturn struct {
	refID string
	err   error
}

type activeBuild struct {
	ref      string
	req      *controlapi.SolveRequest
	status   *buildStatus
	returnCh chan buildReturn
	retOnce  sync.Once

	mu      sync.Mutex
	results map[string]*solvedResult
	nextSeq int
}

func newActiveBuild(ref string, req *controlapi.SolveRequest, st *buildStatus) *activeBuild {
	return &activeBuild{
		ref:      ref,
		req:      req,
		status:   st,
		returnCh: make(chan buildReturn, 1),
		results:  make(map[string]*solvedResult),
	}
}

func (ab *activeBuild) deliverReturn(refID string, err error) {
	ab.retOnce.Do(func() {
		ab.returnCh <- buildReturn{refID: refID, err: err}
	})
}

func (ab *activeBuild) putResult(res *solvedResult) string {
	ab.mu.Lock()
	defer ab.mu.Unlock()
	ab.nextSeq++
	id := fmt.Sprintf("%s-ref-%d", ab.ref, ab.nextSeq)
	ab.results[id] = res
	return id
}

func (ab *activeBuild) getResult(id string) (*solvedResult, bool) {
	ab.mu.Lock()
	defer ab.mu.Unlock()
	res, ok := ab.results[id]
	return res, ok
}

func (ab *activeBuild) closeResults() {
	ab.mu.Lock()
	defer ab.mu.Unlock()
	for id, res := range ab.results {
		if res != nil {
			res.Close()
		}
		delete(ab.results, id)
	}
}

func (s *Server) registerBuild(ab *activeBuild) {
	s.mu.Lock()
	s.builds[ab.ref] = ab
	s.buildCond.Broadcast()
	s.mu.Unlock()
}

func (s *Server) unregisterBuild(ref string) {
	s.mu.Lock()
	ab, ok := s.builds[ref]
	if ok {
		delete(s.builds, ref)
	}
	s.buildCond.Broadcast()
	s.mu.Unlock()
	if ab != nil {
		ab.closeResults()
	}
}

func (s *Server) buildkitVersion() *apitypes.BuildkitVersion {
	return &apitypes.BuildkitVersion{
		Package: "github.com/quasidock/quasidock",
		Version: version.Version,
	}
}

func (s *Server) workerRecords() []*apitypes.WorkerRecord {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "localhost"
	}
	return []*apitypes.WorkerRecord{
		{
			ID: "quasidock-windows-amd64",
			Labels: map[string]string{
				"org.mobyproject.buildkit.worker.executor":             "quasidock",
				"org.mobyproject.buildkit.worker.hostname":             hostname,
				"org.mobyproject.buildkit.worker.snapshotter":          "quasidock",
				"org.mobyproject.buildkit.worker.moby.host-gateway-ip": "127.0.0.1",
			},
			Platforms: []*pb.Platform{
				{
					OS:           "windows",
					Architecture: "amd64",
				},
			},
			BuildkitVersion: s.buildkitVersion(),
		},
	}
}

func (s *Server) Info(_ stdcontext.Context, _ *controlapi.InfoRequest) (*controlapi.InfoResponse, error) {
	return &controlapi.InfoResponse{
		BuildkitVersion: s.buildkitVersion(),
	}, nil
}

func (s *Server) ListWorkers(_ stdcontext.Context, _ *controlapi.ListWorkersRequest) (*controlapi.ListWorkersResponse, error) {
	return &controlapi.ListWorkersResponse{
		Record: s.workerRecords(),
	}, nil
}

func (s *Server) Session(stream controlapi.Control_SessionServer) error {
	conn, closeCh, md := grpchijack.Hijack(stream)
	defer func() { _ = conn.Close() }()

	ctx, cancel := stdcontext.WithCancel(stream.Context())
	go func() {
		select {
		case <-closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer cancel()

	return s.sessions.HandleConn(ctx, conn, md)
}

func (s *Server) Status(req *controlapi.StatusRequest, stream controlapi.Control_StatusServer) error {
	if req.GetRef() == "" {
		return status.Error(codes.InvalidArgument, "status ref is required")
	}
	if err := stream.SendHeader(metadata.Pairs(timestampHeaderKey, time.Now().Format(time.RFC3339Nano))); err != nil {
		return err
	}
	bs := s.statusFor(req.GetRef())
	replay, ch, unsub := bs.Subscribe(stream.Context())
	defer unsub()

	for _, item := range replay {
		if err := stream.Send(item); err != nil {
			return err
		}
	}
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case item, ok := <-ch:
			if !ok {
				return nil
			}
			if err := stream.Send(item); err != nil {
				return err
			}
		}
	}
}

func (s *Server) Solve(ctx stdcontext.Context, req *controlapi.SolveRequest) (*controlapi.SolveResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "solve request is required")
	}
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		ref = randomRefID()
		req.Ref = ref
	}
	normalizeSolveRequest(req)

	bs := s.statusFor(ref)
	defer func() {
		bs.Finish()
		s.scheduleStatusCleanup(ref)
	}()

	if req.Definition != nil {
		return nil, status.Error(codes.Unimplemented, "raw LLB definitions are not supported; use the dockerfile.v0 frontend")
	}

	if req.Frontend != "" {
		solved, err := s.executeDockerfileBuild(ctx, ref, req.Session, req.Frontend, req.FrontendAttrs, req.Exporters, req.Cache, bs)
		if err != nil {
			return nil, err
		}
		defer solved.Close()

		expResp, err := s.runExports(ctx, solved, req.Session, req.Exporters, req.Cache, bs)
		if err != nil {
			return nil, err
		}
		return &controlapi.SolveResponse{ExporterResponse: expResp}, nil
	}

	ab := newActiveBuild(ref, req, bs)
	s.registerBuild(ab)
	defer s.unregisterBuild(ref)

	var ret buildReturn
	select {
	case ret = <-ab.returnCh:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if ret.err != nil {
		return nil, ret.err
	}
	if ret.refID == "" {
		return &controlapi.SolveResponse{}, nil
	}
	solved, ok := ab.getResult(ret.refID)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "solved result ref %q not found", ret.refID)
	}
	expResp, err := s.runExports(ctx, solved, req.Session, req.Exporters, req.Cache, bs)
	if err != nil {
		return nil, err
	}
	return &controlapi.SolveResponse{ExporterResponse: expResp}, nil
}

func normalizeSolveRequest(req *controlapi.SolveRequest) {
	if req.Cache == nil {
		req.Cache = &controlapi.CacheOptions{}
	}
	if req.Cache.ExportRefDeprecated != "" {
		attrs := make(map[string]string, len(req.Cache.ExportAttrsDeprecated)+1)
		for k, v := range req.Cache.ExportAttrsDeprecated {
			attrs[k] = v
		}
		attrs["ref"] = req.Cache.ExportRefDeprecated
		req.Cache.Exports = append(req.Cache.Exports, &controlapi.CacheOptionsEntry{
			Type:  "registry",
			Attrs: attrs,
		})
		req.Cache.ExportRefDeprecated = ""
		req.Cache.ExportAttrsDeprecated = nil
	}
	for _, impRef := range req.Cache.ImportRefsDeprecated {
		req.Cache.Imports = append(req.Cache.Imports, &controlapi.CacheOptionsEntry{
			Type:  "registry",
			Attrs: map[string]string{"ref": impRef},
		})
	}
	req.Cache.ImportRefsDeprecated = nil

	if len(req.Exporters) == 0 && req.ExporterDeprecated != "" {
		req.Exporters = append(req.Exporters, &controlapi.Exporter{
			Type:  req.ExporterDeprecated,
			Attrs: req.ExporterAttrsDeprecated,
		})
		req.ExporterDeprecated = ""
		req.ExporterAttrsDeprecated = nil
	}
}

func (s *Server) DiskUsage(ctx stdcontext.Context, req *controlapi.DiskUsageRequest) (*controlapi.DiskUsageResponse, error) {
	reqCtx := s.requestContext()
	st := reqCtx.Store
	lock, err := st.Lock(false)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "locking store: %v", err)
	}
	defer lock.Release()

	now := time.Now()
	var ageCutoff time.Time
	if req != nil && req.AgeLimit > 0 {
		ageCutoff = now.Add(-time.Duration(req.AgeLimit))
	}
	filters := parseUsageFilters(nil)
	if req != nil {
		filters = parseUsageFilters(req.Filter)
	}

	resp := &controlapi.DiskUsageResponse{}
	for _, area := range []string{"builds", "downloads", "images", "tools", "work"} {
		areaDir := st.Path("cache", area)
		entries, err := os.ReadDir(areaDir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, status.Errorf(codes.Internal, "reading cache area %s: %v", area, err)
		}
		recordType := mapCacheAreaRecordType(area)
		for _, entry := range entries {
			fullPath := filepath.Join(areaDir, entry.Name())
			size, modTime, err := measureCacheEntry(fullPath)
			if err != nil {
				continue
			}
			id := area + "/" + entry.Name()
			if !ageCutoff.IsZero() && modTime.After(ageCutoff) {
				continue
			}
			if !matchesUsageFilter(filters, id, recordType, modTime, now) {
				continue
			}
			ts := timestamppb.New(modTime)
			resp.Record = append(resp.Record, &controlapi.UsageRecord{
				ID:          id,
				Mutable:     area == "work" || area == "tools",
				InUse:       false,
				Size:        size,
				CreatedAt:   ts,
				LastUsedAt:  ts,
				UsageCount:  1,
				Description: area + " cache " + entry.Name(),
				RecordType:  recordType,
			})
		}
	}
	return resp, nil
}

func (s *Server) Prune(req *controlapi.PruneRequest, stream controlapi.Control_PruneServer) error {
	now := time.Now()
	var until []time.Time
	if req != nil {
		if req.KeepDuration > 0 {
			until = append(until, now.Add(-time.Duration(req.KeepDuration)))
		}
		for _, f := range req.Filter {
			k, v, ok := strings.Cut(strings.TrimSpace(f), "=")
			if !ok {
				continue
			}
			switch strings.ToLower(k) {
			case "until", "unused-for":
				if d, err := time.ParseDuration(v); err == nil {
					until = append(until, now.Add(-d))
				} else if ts, err := time.Parse(time.RFC3339Nano, v); err == nil {
					until = append(until, ts)
				} else {
					return status.Errorf(codes.InvalidArgument, "invalid prune filter %q", f)
				}
			}
		}
	}

	reqCtx := s.requestContext()
	lock, err := reqCtx.Store.Lock(true)
	if err != nil {
		return status.Errorf(codes.Internal, "locking store: %v", err)
	}
	defer lock.Release()

	res, err := lifecycle.PruneBuildCache(reqCtx, until, false)
	if err != nil {
		return status.Errorf(codes.Internal, "pruning build cache: %v", err)
	}
	ts := timestamppb.New(now)
	for _, entry := range res.Entries {
		if sendErr := stream.Send(&controlapi.UsageRecord{
			ID:          entry.Area + "/" + entry.Name,
			Size:        int64(entry.Size),
			CreatedAt:   ts,
			LastUsedAt:  ts,
			Description: entry.Area + " cache " + entry.Name,
			RecordType:  mapCacheAreaRecordType(entry.Area),
		}); sendErr != nil {
			return sendErr
		}
	}
	return nil
}

func (s *Server) ListenBuildHistory(_ *controlapi.BuildHistoryRequest, _ controlapi.Control_ListenBuildHistoryServer) error {
	return status.Error(codes.Unimplemented, "build history API is not supported")
}

func (s *Server) UpdateBuildHistory(_ stdcontext.Context, _ *controlapi.UpdateBuildHistoryRequest) (*controlapi.UpdateBuildHistoryResponse, error) {
	return nil, status.Error(codes.Unimplemented, "build history API is not supported")
}

func mapCacheAreaRecordType(area string) string {
	switch area {
	case "downloads":
		return "source.local"
	case "images", "builds":
		return "exec.cachemount"
	default:
		return "regular"
	}
}

func measureCacheEntry(path string) (int64, time.Time, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, time.Time{}, err
	}
	newest := info.ModTime()
	if !info.IsDir() {
		return info.Size(), newest, nil
	}
	var total int64
	err = filepath.WalkDir(path, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		if fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total, newest, err
}

type usageFilterSet struct {
	ids       []string
	types     []string
	unusedFor []time.Duration
}

func parseUsageFilters(raw []string) usageFilterSet {
	var fs usageFilterSet
	for _, item := range raw {
		if k, v, ok := strings.Cut(item, "=="); ok {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "id":
				fs.ids = append(fs.ids, v)
			case "type":
				fs.types = append(fs.types, v)
			}
			continue
		}
		if k, v, ok := strings.Cut(item, "="); ok {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "id":
				fs.ids = append(fs.ids, v)
			case "type":
				fs.types = append(fs.types, v)
			case "unused-for":
				if d, err := time.ParseDuration(v); err == nil {
					fs.unusedFor = append(fs.unusedFor, d)
				}
			}
		}
	}
	return fs
}

func matchesUsageFilter(f usageFilterSet, id, recordType string, modTime, now time.Time) bool {
	if len(f.ids) > 0 {
		matched := false
		for _, want := range f.ids {
			if id == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.types) > 0 {
		matched := false
		for _, want := range f.types {
			if recordType == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, d := range f.unusedFor {
		if modTime.After(now.Add(-d)) {
			return false
		}
	}
	return true
}

func randomRefID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
