package buildkitrpc

import (
	stdcontext "context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/filesync"
	"github.com/quasidock/quasidock/internal/buildx"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/tonistiigi/fsutil"
	"github.com/tonistiigi/go-csvvalue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *Server) runExports(
	ctx stdcontext.Context,
	solved *solvedResult,
	sessionID string,
	exporters []*controlapi.Exporter,
	cache *controlapi.CacheOptions,
	bs *buildStatus,
) (map[string]string, error) {
	if solved == nil || solved.res == nil {
		return map[string]string{}, nil
	}
	res := solved.res
	resp := make(map[string]string)
	reqCtx := s.requestContext()

	if res.Image != nil {
		resp["containerimage.digest"] = res.Image.ManifestDigest
		resp["containerimage.config.digest"] = res.Image.Manifest.Config.Digest
		manifestBytes, err := reqCtx.Store.ReadBlob(res.Image.ManifestDigest)
		if err == nil {
			desc := oci.Descriptor{
				MediaType: oci.MediaTypeManifest,
				Digest:    res.Image.ManifestDigest,
				Size:      int64(len(manifestBytes)),
			}
			if descBytes, err := json.Marshal(desc); err == nil {
				resp["containerimage.descriptor"] = base64.StdEncoding.EncodeToString(descBytes)
			}
		}
	}

	var caller session.Caller
	if sessionID != "" {
		var err error
		caller, err = s.sessions.Get(ctx, sessionID, true)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "getting session %q: %v", sessionID, err)
		}
	}

	if cache != nil && len(cache.Exports) > 0 && res.Image != nil {
		cacheVtx := bs.StartVertex("export-cache", "exporting build cache")
		if err := s.runCacheExports(ctx, reqCtx, caller, cache.Exports, res.PortableKey, res.Image, resp); err != nil {
			bs.CompleteVertex(cacheVtx, "exporting build cache", false, err)
			return nil, err
		}
		bs.CompleteVertex(cacheVtx, "exporting build cache", false, nil)
	}

	var exportedNames []string
	seenNames := map[string]bool{}
	addNames := func(names []string) {
		for _, n := range names {
			if n != "" && !seenNames[n] {
				seenNames[n] = true
				exportedNames = append(exportedNames, n)
			}
		}
	}

	for idx, exp := range exporters {
		if exp == nil {
			continue
		}
		names := parseExporterNames(exp.Attrs["name"])
		push := false
		if rawPush := strings.TrimSpace(exp.Attrs["push"]); rawPush != "" {
			b, err := strconv.ParseBool(rawPush)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid push value %q in exporter %q", rawPush, exp.Type)
			}
			push = b
		}

		expVtx := bs.StartVertex(fmt.Sprintf("export-%d", idx), "exporting to "+exp.Type)
		var expErr error
		switch exp.Type {
		case "cacheonly":
		case "moby":
			if res.Image == nil {
				expErr = status.Error(codes.InvalidArgument, "moby exporter requires a built image")
				break
			}
			expErr = s.installImage(reqCtx, res.Image, names)
			if expErr == nil && push {
				expErr = pushImageTags(reqCtx, res.Image, names)
			}
			if expErr == nil {
				addNames(names)
			}
		case "image":
			if res.Image == nil {
				expErr = status.Error(codes.InvalidArgument, "image exporter requires a built image")
				break
			}
			if push {
				expErr = pushImageTags(reqCtx, res.Image, names)
			} else if len(names) > 0 {
				expErr = s.installImage(reqCtx, res.Image, names)
			}
			if expErr == nil {
				addNames(names)
			}
		case "docker":
			if res.Image == nil {
				expErr = status.Error(codes.InvalidArgument, "docker exporter requires a built image")
				break
			}
			if caller != nil && caller.Supports(session.MethodURL(filesync.FileSend_ServiceDesc.ServiceName, "diffcopy")) {
				expErr = sendOCIArchiveToCaller(ctx, reqCtx, caller, idx, res.Image, names)
			} else {
				expErr = s.installImage(reqCtx, res.Image, names)
			}
			if expErr == nil {
				addNames(names)
			}
		case "oci":
			if res.Image == nil {
				expErr = status.Error(codes.InvalidArgument, "oci exporter requires a built image")
				break
			}
			if strings.EqualFold(strings.TrimSpace(exp.Attrs["tar"]), "false") {
				expErr = status.Error(codes.Unimplemented, "oci exporter with tar=false is not supported")
				break
			}
			if caller == nil {
				expErr = status.Error(codes.InvalidArgument, "oci exporter requires an active session")
				break
			}
			expErr = sendOCIArchiveToCaller(ctx, reqCtx, caller, idx, res.Image, names)
			if expErr == nil {
				addNames(names)
			}
		case "tar":
			if caller == nil {
				expErr = status.Error(codes.InvalidArgument, "tar exporter requires an active session")
				break
			}
			t, cleanup, matErr := buildx.MaterializeExportTree(reqCtx.Store, res)
			if matErr != nil {
				expErr = matErr
				break
			}
			wc, openErr := filesync.CopyFileWriter(ctx, nil, idx, caller)
			if openErr != nil {
				cleanup()
				expErr = openErr
				break
			}
			writeErr := buildx.WriteTar(t, wc)
			closeErr := wc.Close()
			cleanup()
			expErr = errors.Join(writeErr, closeErr)
		case "local":
			if caller == nil {
				expErr = status.Error(codes.InvalidArgument, "local exporter requires an active session")
				break
			}
			t, cleanup, matErr := buildx.MaterializeExportTree(reqCtx.Store, res)
			if matErr != nil {
				expErr = matErr
				break
			}
			localDir, dirErr := os.MkdirTemp(solved.workDir, "local-export-*")
			if dirErr != nil {
				cleanup()
				expErr = dirErr
				break
			}
			if writeErr := t.WriteFiles(localDir); writeErr != nil {
				cleanup()
				expErr = writeErr
				break
			}
			cleanup()
			fs, fsErr := fsutil.NewFS(localDir)
			if fsErr != nil {
				expErr = fsErr
				break
			}
			expErr = filesync.CopyToCaller(ctx, fs, idx, caller, nil)
		default:
			expErr = status.Errorf(codes.InvalidArgument, "unsupported exporter type %q", exp.Type)
		}
		bs.CompleteVertex(expVtx, "exporting to "+exp.Type, false, expErr)
		if expErr != nil {
			return nil, expErr
		}
	}

	if len(exportedNames) > 0 {
		resp["image.name"] = strings.Join(exportedNames, ",")
	}
	return resp, nil
}

func (s *Server) installImage(ctx *context.Context, img *oci.Image, names []string) error {
	lock, err := ctx.Store.Lock(false)
	if err != nil {
		return err
	}
	defer lock.Release()

	clone := *img
	if len(names) > 0 {
		clone.ExtraTags = append([]string(nil), names...)
	}
	return lifecycle.Install(ctx, &clone)
}

func pushImageTags(ctx *context.Context, img *oci.Image, names []string) error {
	if len(names) == 0 {
		return status.Error(codes.InvalidArgument, "push=true requires at least one output name")
	}
	for _, targetTag := range names {
		if err := remote.PushImage(ctx, img, targetTag, remote.PushOptions{}); err != nil {
			return err
		}
	}
	return nil
}

func sendOCIArchiveToCaller(ctx stdcontext.Context, reqCtx *context.Context, caller session.Caller, idx int, img *oci.Image, names []string) error {
	wc, err := filesync.CopyFileWriter(ctx, nil, idx, caller)
	if err != nil {
		return err
	}
	writeErr := buildx.WriteOCIArchive(reqCtx.Store, img, names, wc)
	closeErr := wc.Close()
	return errors.Join(writeErr, closeErr)
}

func parseExporterNames(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	fields, err := csvvalue.Fields(trimmed, nil)
	if err != nil {
		fields = strings.Split(trimmed, ",")
	}
	var out []string
	for _, f := range fields {
		if s := strings.TrimSpace(f); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) runCacheExports(
	ctx stdcontext.Context,
	reqCtx *context.Context,
	caller session.Caller,
	exports []*controlapi.CacheOptionsEntry,
	portableKey string,
	img *oci.Image,
	resp map[string]string,
) error {
	lock, err := reqCtx.Store.Lock(false)
	if err != nil {
		return err
	}
	defer lock.Release()

	for _, entry := range exports {
		if entry == nil {
			continue
		}
		ignoreErr, _ := strconv.ParseBool(entry.Attrs["ignore-error"])
		var err error
		switch entry.Type {
		case "inline":
			continue
		case "registry":
			ref := strings.TrimSpace(entry.Attrs["ref"])
			if ref == "" {
				err = status.Error(codes.InvalidArgument, "registry cache exporter requires ref")
			} else {
				err = buildx.ExportRegistryCache(reqCtx, ref, portableKey, img)
			}
		case "local":
			dest := strings.TrimSpace(entry.Attrs["dest"])
			if dest == "" {
				err = status.Error(codes.InvalidArgument, "local cache exporter requires dest")
			} else if caller == nil {
				err = status.Error(codes.InvalidArgument, "local cache exporter requires an active session")
			} else {
				var manifestJSON string
				manifestJSON, err = exportSessionLocalCache(ctx, reqCtx, caller, dest, portableKey, img)
				if err == nil && manifestJSON != "" {
					resp["cache.manifest"] = manifestJSON
				}
			}
		default:
			err = status.Errorf(codes.Unimplemented, "cache exporter type %q is not supported", entry.Type)
		}
		if err != nil && !ignoreErr {
			return err
		}
	}
	return nil
}
