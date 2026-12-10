package buildkitrpc

import (
	stdcontext "context"
	"encoding/json"
	"maps"
	"strings"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client/buildid"
	gwapi "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/solver/pb"
	capspb "github.com/moby/buildkit/util/apicaps/pb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type gatewayServer struct {
	gwapi.UnimplementedLLBBridgeServer
	srv *Server
}

func (s *Server) lookupBuild(ctx stdcontext.Context) (*activeBuild, error) {
	bid := buildid.FromIncomingContext(ctx)
	if bid == "" {
		return nil, status.Error(codes.InvalidArgument, "missing buildid in gRPC metadata")
	}

	stop := stdcontext.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.buildCond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()

	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if ab, ok := s.builds[bid]; ok {
			return ab, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		s.buildCond.Wait()
	}
}

func enabledCaps(ids ...string) []*capspb.APICap {
	out := make([]*capspb.APICap, 0, len(ids))
	for _, id := range ids {
		out = append(out, &capspb.APICap{
			ID:      id,
			Enabled: true,
		})
	}
	return out
}

func (g *gatewayServer) Ping(ctx stdcontext.Context, _ *gwapi.PingRequest) (*gwapi.PongResponse, error) {
	if _, err := g.srv.lookupBuild(ctx); err != nil {
		return nil, err
	}
	return &gwapi.PongResponse{
		FrontendAPICaps: enabledCaps(
			string(gwapi.CapSolveBase),
			string(gwapi.CapReturnResult),
			string(gwapi.CapProtoRefArray),
			string(gwapi.CapGatewayEvaluate),
			string(gwapi.CapImportCaches),
			string(gwapi.CapFrontendInputs),
			string(gwapi.CapGatewayWarnings),
		),
		LLBCaps: enabledCaps(
			string(pb.CapFileBase),
			string(pb.CapMultipleExporters),
		),
		Workers: g.srv.workerRecords(),
	}, nil
}

func (g *gatewayServer) Solve(ctx stdcontext.Context, req *gwapi.SolveRequest) (*gwapi.SolveResponse, error) {
	ab, err := g.srv.lookupBuild(ctx)
	if err != nil {
		return nil, err
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "gateway solve request is required")
	}
	if req.Definition != nil {
		return nil, status.Error(codes.Unimplemented, "raw LLB gateway definitions are not supported; use dockerfile.v0 frontend")
	}
	if reqID := strings.TrimSpace(req.FrontendOpt["requestid"]); reqID != "" {
		return nil, status.Errorf(codes.Unimplemented, "frontend subrequest %q is not supported", reqID)
	}

	mergedAttrs := maps.Clone(ab.req.FrontendAttrs)
	if mergedAttrs == nil {
		mergedAttrs = make(map[string]string, len(req.FrontendOpt))
	}
	for k, v := range req.FrontendOpt {
		mergedAttrs[k] = v
	}

	var mergedCache controlapi.CacheOptions
	if ab.req.Cache != nil {
		mergedCache.Imports = append(mergedCache.Imports, ab.req.Cache.Imports...)
		mergedCache.Exports = append(mergedCache.Exports, ab.req.Cache.Exports...)
	}
	for _, ci := range req.CacheImports {
		if ci == nil {
			continue
		}
		mergedCache.Imports = append(mergedCache.Imports, &controlapi.CacheOptionsEntry{
			Type:  ci.Type,
			Attrs: ci.Attrs,
		})
	}

	solved, err := g.srv.executeDockerfileBuild(ctx, ab.ref, ab.req.Session, req.Frontend, mergedAttrs, ab.req.Exporters, &mergedCache, ab.status)
	if err != nil {
		return nil, err
	}

	refID := ab.putResult(solved)
	md := make(map[string][]byte)
	if solved.res != nil && solved.res.Image != nil {
		cfg := solved.res.Image.Config
		ociCfg := ocispecs.Image{
			Platform: ocispecs.Platform{
				OS:           "windows",
				Architecture: "amd64",
			},
			Config: ocispecs.ImageConfig{
				Entrypoint: cfg.Entrypoint,
				WorkingDir: cfg.Workdir,
				Labels:     cfg.Labels,
			},
		}
		if raw, err := json.Marshal(ociCfg); err == nil {
			md["containerimage.config"] = raw
		}
	}

	return &gwapi.SolveResponse{
		Result: &gwapi.Result{
			Result: &gwapi.Result_Ref{
				Ref: &gwapi.Ref{Id: refID},
			},
			Metadata: md,
		},
	}, nil
}

func (g *gatewayServer) Evaluate(ctx stdcontext.Context, req *gwapi.EvaluateRequest) (*gwapi.EvaluateResponse, error) {
	ab, err := g.srv.lookupBuild(ctx)
	if err != nil {
		return nil, err
	}
	if req == nil || req.Ref == "" {
		return nil, status.Error(codes.InvalidArgument, "evaluate ref is required")
	}
	if _, ok := ab.getResult(req.Ref); !ok {
		return nil, status.Errorf(codes.NotFound, "unknown result ref %q", req.Ref)
	}
	return &gwapi.EvaluateResponse{}, nil
}

func (g *gatewayServer) Return(ctx stdcontext.Context, req *gwapi.ReturnRequest) (*gwapi.ReturnResponse, error) {
	ab, err := g.srv.lookupBuild(ctx)
	if err != nil {
		return nil, err
	}
	if req == nil {
		ab.deliverReturn("", nil)
		return &gwapi.ReturnResponse{}, nil
	}
	if req.Error != nil && req.Error.Code != 0 {
		ab.deliverReturn("", status.FromProto(req.Error).Err())
		return &gwapi.ReturnResponse{}, nil
	}
	ab.deliverReturn(extractReturnRefID(req.Result), nil)
	return &gwapi.ReturnResponse{}, nil
}

func extractReturnRefID(res *gwapi.Result) string {
	if res == nil {
		return ""
	}
	switch r := res.Result.(type) {
	case *gwapi.Result_Ref:
		if r.Ref != nil {
			return r.Ref.Id
		}
	case *gwapi.Result_RefDeprecated:
		return r.RefDeprecated
	case *gwapi.Result_Refs:
		if r.Refs != nil {
			for _, ref := range r.Refs.Refs {
				if ref != nil && ref.Id != "" {
					return ref.Id
				}
			}
		}
	case *gwapi.Result_RefsDeprecated:
		if r.RefsDeprecated != nil {
			for _, id := range r.RefsDeprecated.Refs {
				if id != "" {
					return id
				}
			}
		}
	}
	return ""
}

func (g *gatewayServer) Inputs(ctx stdcontext.Context, _ *gwapi.InputsRequest) (*gwapi.InputsResponse, error) {
	if _, err := g.srv.lookupBuild(ctx); err != nil {
		return nil, err
	}
	return &gwapi.InputsResponse{Definitions: map[string]*pb.Definition{}}, nil
}

func (g *gatewayServer) Warn(ctx stdcontext.Context, req *gwapi.WarnRequest) (*gwapi.WarnResponse, error) {
	ab, err := g.srv.lookupBuild(ctx)
	if err != nil {
		return nil, err
	}
	if req != nil {
		dgst := req.Digest
		if dgst == "" {
			dgst = syntheticVertexDigest(ab.ref, "warning")
		}
		ab.status.EmitWarning(dgst, req.Level, req.Short, req.Detail, req.Url)
	}
	return &gwapi.WarnResponse{}, nil
}

func (g *gatewayServer) ResolveImageConfig(_ stdcontext.Context, _ *gwapi.ResolveImageConfigRequest) (*gwapi.ResolveImageConfigResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ResolveImageConfig is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) ResolveSourceMeta(_ stdcontext.Context, _ *gwapi.ResolveSourceMetaRequest) (*gwapi.ResolveSourceMetaResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ResolveSourceMeta is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) ReadFile(_ stdcontext.Context, _ *gwapi.ReadFileRequest) (*gwapi.ReadFileResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ReadFile is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) ReadDir(_ stdcontext.Context, _ *gwapi.ReadDirRequest) (*gwapi.ReadDirResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ReadDir is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) StatFile(_ stdcontext.Context, _ *gwapi.StatFileRequest) (*gwapi.StatFileResponse, error) {
	return nil, status.Error(codes.Unimplemented, "StatFile is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) NewContainer(_ stdcontext.Context, _ *gwapi.NewContainerRequest) (*gwapi.NewContainerResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NewContainer is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) ReleaseContainer(_ stdcontext.Context, _ *gwapi.ReleaseContainerRequest) (*gwapi.ReleaseContainerResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ReleaseContainer is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) ReadFileContainer(_ stdcontext.Context, _ *gwapi.ReadFileRequest) (*gwapi.ReadFileResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ReadFileContainer is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) ReadDirContainer(_ stdcontext.Context, _ *gwapi.ReadDirRequest) (*gwapi.ReadDirResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ReadDirContainer is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) StatFileContainer(_ stdcontext.Context, _ *gwapi.StatFileRequest) (*gwapi.StatFileResponse, error) {
	return nil, status.Error(codes.Unimplemented, "StatFileContainer is not supported by Quasidock BuildKit RPC")
}

func (g *gatewayServer) ExecProcess(_ gwapi.LLBBridge_ExecProcessServer) error {
	return status.Error(codes.Unimplemented, "ExecProcess is not supported by Quasidock BuildKit RPC")
}
