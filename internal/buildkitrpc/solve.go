package buildkitrpc

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"
	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/filesync"
	"github.com/moby/buildkit/session/secrets"
	"github.com/moby/buildkit/session/upload"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/quasidock/quasidock/internal/builder"
	"github.com/quasidock/quasidock/internal/buildx"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/tonistiigi/go-csvvalue"
	"github.com/ulikunitz/xz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var standardGatewayFrontend = regexp.MustCompile(`^docker/dockerfile(?:-upstream|-experimental)?(?::1(?:\.[0-9]+){0,2})?$`)

type solvedResult struct {
	res     *builder.BuildResult
	workDir string
}

func (sr *solvedResult) Close() {
	if sr == nil {
		return
	}
	if sr.res != nil {
		sr.res.Close()
		sr.res = nil
	}
	if sr.workDir != "" {
		_ = os.RemoveAll(sr.workDir)
		sr.workDir = ""
	}
}

func (s *Server) executeDockerfileBuild(
	ctx stdcontext.Context,
	ref string,
	sessionID string,
	frontend string,
	attrs map[string]string,
	exporters []*controlapi.Exporter,
	cache *controlapi.CacheOptions,
	bs *buildStatus,
) (*solvedResult, error) {
	if err := validateFrontend(frontend, attrs); err != nil {
		return nil, err
	}
	if err := validateUnsupportedFrontendAttrs(attrs); err != nil {
		return nil, err
	}

	var platforms []string
	if rawPlat := strings.TrimSpace(attrs["platform"]); rawPlat != "" {
		platforms = []string{rawPlat}
	}
	if _, err := buildx.ParsePlatforms(platforms); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	reqCtx := s.requestContext()
	workDir, err := reqCtx.Store.MakeTmpDir("buildkit-rpc")
	if err != nil {
		return nil, status.Errorf(codes.Internal, "creating build workspace: %v", err)
	}
	solved := &solvedResult{workDir: workDir}
	keepWorkDir := false
	defer func() {
		if !keepWorkDir {
			solved.Close()
		}
	}()

	getCaller := func(localName string) (session.Caller, error) {
		sid := sessionID
		if localName != "" {
			if override := strings.TrimSpace(attrs["local-sessionid:"+localName]); override != "" {
				sid = override
			}
		}
		if sid == "" {
			return nil, status.Error(codes.InvalidArgument, "build session ID is required")
		}
		caller, err := s.sessions.Get(ctx, sid, false)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "acquiring buildkit session %q: %v", sid, err)
		}
		if caller == nil {
			return nil, status.Errorf(codes.Unavailable, "buildkit session %q not active", sid)
		}
		return caller, nil
	}

	contextLocalName := strings.TrimSpace(attrs["contextkey"])
	if contextLocalName == "" {
		contextLocalName = "context"
	}
	dockerfileLocalName := strings.TrimSpace(attrs["dockerfilekey"])
	if dockerfileLocalName == "" {
		dockerfileLocalName = "dockerfile"
	}
	filename := strings.TrimSpace(attrs["filename"])
	if filename == "" {
		filename = "Dockerfile"
	}
	cleanFilename, err := cleanRelativeSlashPath(filename)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid Dockerfile filename %q: %v", filename, err)
	}

	contextDir := filepath.Join(workDir, "context")
	dockerfileDir := filepath.Join(workDir, "dockerfile")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return nil, status.Errorf(codes.Internal, "creating context dir: %v", err)
	}
	if err := os.MkdirAll(dockerfileDir, 0o755); err != nil {
		return nil, status.Errorf(codes.Internal, "creating dockerfile dir: %v", err)
	}

	var dfCaller session.Caller
	var ctxCaller session.Caller

	rawContext := strings.TrimSpace(attrs[contextLocalName])
	dfVtx := bs.StartVertex("load-dockerfile", "[internal] load build definition from "+cleanFilename)
	var dfBytes []byte
	var recipePath string
	var excludes []string

	switch {
	case isUploadContextURL(rawContext):
		u, err := url.Parse(rawContext)
		if err != nil {
			bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
			return nil, status.Errorf(codes.InvalidArgument, "invalid upload URL %q: %v", rawContext, err)
		}
		ctxCaller, err = getCaller(contextLocalName)
		if err != nil {
			bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
			return nil, err
		}
		ctxVtx := bs.StartVertex("load-context", "[internal] load build context")
		if err := pullAndExtractUpload(ctx, ctxCaller, u, contextDir); err != nil {
			bs.CompleteVertex(ctxVtx, "[internal] load build context", false, err)
			bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
			return nil, status.Errorf(codes.Internal, "reading uploaded build context: %v", err)
		}
		bs.CompleteVertex(ctxVtx, "[internal] load build context", false, nil)

		if strings.TrimSpace(attrs["dockerfilekey"]) != "" {
			dfCaller, err = getCaller(dockerfileLocalName)
			if err != nil {
				bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
				return nil, err
			}
			recipePath, dfBytes, excludes, err = syncDockerfileFromSession(ctx, dfCaller, dockerfileLocalName, cleanFilename, dockerfileDir)
		} else {
			recipePath, dfBytes, err = readDockerfileFromDir(contextDir, cleanFilename)
		}
		if err != nil {
			bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
			return nil, status.Errorf(codes.InvalidArgument, "reading Dockerfile: %v", err)
		}
		bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, nil)

	case isUnsupportedRemoteContext(rawContext):
		err := fmt.Errorf("remote HTTP/Git build contexts are unsupported (%s)", rawContext)
		bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
		return nil, status.Error(codes.Unimplemented, err.Error())

	default:
		dfCaller, err = getCaller(dockerfileLocalName)
		if err != nil {
			bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
			return nil, err
		}
		recipePath, dfBytes, excludes, err = syncDockerfileFromSession(ctx, dfCaller, dockerfileLocalName, cleanFilename, dockerfileDir)
		if err != nil {
			bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, err)
			return nil, status.Errorf(codes.InvalidArgument, "loading Dockerfile: %v", err)
		}
		bs.CompleteVertex(dfVtx, "[internal] load build definition from "+cleanFilename, false, nil)

		ctxCaller, err = getCaller(contextLocalName)
		if err != nil {
			return nil, err
		}
		if len(excludes) == 0 {
			excludes, err = probeDockerignoreFromSession(ctx, ctxCaller, contextLocalName, workDir)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "loading .dockerignore: %v", err)
			}
		}
		ctxVtx := bs.StartVertex("load-context", "[internal] load build context")
		if err := filesync.FSSync(ctx, ctxCaller, filesync.FSSendRequestOpt{
			Name:            contextLocalName,
			ExcludePatterns: excludes,
			DestDir:         contextDir,
		}); err != nil {
			bs.CompleteVertex(ctxVtx, "[internal] load build context", false, err)
			return nil, status.Errorf(codes.Internal, "syncing build context: %v", err)
		}
		bs.CompleteVertex(ctxVtx, "[internal] load build context", false, nil)
	}

	if sub := strings.TrimSpace(attrs["contextsubdir"]); sub != "" {
		cleanSub, err := cleanRelativeSlashPath(sub)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid contextsubdir %q: %v", sub, err)
		}
		subPath := filepath.Join(contextDir, filepath.FromSlash(cleanSub))
		info, err := os.Stat(subPath)
		if err != nil || !info.IsDir() {
			return nil, status.Errorf(codes.InvalidArgument, "contextsubdir %q is not a directory", sub)
		}
		contextDir = subPath
	}

	namedContexts, err := syncNamedContexts(ctx, attrs, workDir, getCaller, bs)
	if err != nil {
		return nil, err
	}

	buildArgs, labels := extractBuildArgsAndLabels(attrs)
	tags, annotations, err := extractExporterTagsAndAnnotations(exporters)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	_, hasNoCache := attrs["no-cache"]
	pull := strings.EqualFold(strings.TrimSpace(attrs["image-resolve-mode"]), "force-pull")
	artifactOnly := isArtifactOnlyExporters(exporters)

	var secretCaller session.Caller
	if ctxCaller != nil {
		secretCaller = ctxCaller
	} else if dfCaller != nil {
		secretCaller = dfCaller
	}

	imageID := ""
	if len(tags) > 0 {
		imageID = buildx.DeriveImageID(tags[0], "")
	} else if secretCaller != nil && secretCaller.SharedKey() != "" {
		imageID = dockerfile.SanitizeImageID(secretCaller.SharedKey())
	} else {
		imageID = "app"
	}

	cacheImports, err := collectCacheImports(attrs, cache)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	buildVtx := bs.StartVertex("build", "building windows/amd64")
	logWriter := &statusLogWriter{bs: bs, dgst: buildVtx}
	runCtx := *reqCtx
	runCtx.Stderr = logWriter

	buildOpts := builder.Options{
		Rebuild:           hasNoCache,
		Clean:             hasNoCache,
		Tags:              tags,
		ContextDir:        contextDir,
		DockerfileContent: dfBytes,
		BuildArgs:         buildArgs,
		BuildContexts:     namedContexts,
		Target:            strings.TrimSpace(attrs["target"]),
		ImageID:           imageID,
		Labels:            labels,
		Annotations:       annotations,
		Pull:              pull,
		ArtifactOnly:      artifactOnly,
		SecretLookup: func(id string) ([]byte, bool, error) {
			if secretCaller == nil {
				var err error
				secretCaller, err = getCaller("")
				if err != nil {
					return nil, false, err
				}
			}
			val, err := secrets.GetSecret(ctx, secretCaller, id)
			if err != nil {
				if errors.Is(err, secrets.ErrNotFound) {
					return nil, false, nil
				}
				return nil, false, err
			}
			return val, true, nil
		},
	}
	if len(cacheImports) > 0 && !artifactOnly {
		buildOpts.ExternalCache = func(portableKey string) (*oci.Image, error) {
			return s.importBuildCache(ctx, &runCtx, secretCaller, cacheImports, portableKey)
		}
	}

	lock, err := runCtx.Store.Lock(false)
	if err != nil {
		bs.CompleteVertex(buildVtx, "building windows/amd64", false, err)
		return nil, status.Errorf(codes.Internal, "locking store: %v", err)
	}
	defer lock.Release()

	res, buildErr := builder.BuildDetailed(&runCtx, recipePath, buildOpts)
	logWriter.Flush()
	if buildErr != nil {
		bs.CompleteVertex(buildVtx, "building windows/amd64", false, buildErr)
		return nil, mapBuildError(buildErr)
	}
	bs.CompleteVertex(buildVtx, "building windows/amd64", res.CacheHit, nil)

	solved.res = res
	keepWorkDir = true
	return solved, nil
}

func validateFrontend(frontend string, attrs map[string]string) error {
	switch frontend {
	case "", "dockerfile.v0":
		return nil
	case "gateway.v0":
		src := strings.TrimSpace(attrs["source"])
		trimmed := strings.TrimPrefix(src, "docker.io/")
		ref, digest, pinned := strings.Cut(trimmed, "@")
		if !standardGatewayFrontend.MatchString(ref) || (pinned && oci.DigestHex(digest) == "") {
			return status.Errorf(codes.Unimplemented, "custom Dockerfile frontend %q is not supported", src)
		}
		return nil
	default:
		return status.Errorf(codes.Unimplemented, "frontend %q is not supported; use dockerfile.v0", frontend)
	}
}

func validateUnsupportedFrontendAttrs(attrs map[string]string) error {
	for k, v := range attrs {
		if strings.HasPrefix(k, "attest:") {
			val := strings.TrimSpace(strings.ToLower(v))
			if val != "" && val != "false" {
				return status.Errorf(codes.Unimplemented, "attestations (%s) are not supported", k)
			}
		}
	}
	return nil
}

func isUploadContextURL(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "upload://") || strings.HasPrefix(lower, "http://buildkit-session/")
}

func isUnsupportedRemoteContext(raw string) bool {
	if isUploadContextURL(raw) {
		return false
	}
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "git://") ||
		strings.HasPrefix(lower, "git@")
}

func cleanRelativeSlashPath(raw string) (string, error) {
	slashed := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "./")
	if slashed == "" || strings.HasPrefix(slashed, "/") {
		return "", errors.New("path must be relative")
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("path escapes root")
	}
	return cleaned, nil
}

func syncDockerfileFromSession(ctx stdcontext.Context, caller session.Caller, localName, cleanFilename, destDir string) (string, []byte, []string, error) {
	follow := []string{cleanFilename, cleanFilename + ".dockerignore"}
	if path.Base(cleanFilename) == "Dockerfile" {
		follow = append(follow, path.Join(path.Dir(cleanFilename), "dockerfile"))
	}
	if err := filesync.FSSync(ctx, caller, filesync.FSSendRequestOpt{
		Name:        localName,
		FollowPaths: follow,
		DestDir:     destDir,
	}); err != nil {
		return "", nil, nil, err
	}
	dfPath, dfBytes, err := readDockerfileFromDir(destDir, cleanFilename)
	if err != nil {
		return "", nil, nil, err
	}
	var excludes []string
	if ignoreBytes, readErr := os.ReadFile(dfPath + ".dockerignore"); readErr == nil {
		excludes, err = ignorefile.ReadAll(bytes.NewReader(ignoreBytes))
		if err != nil {
			return "", nil, nil, fmt.Errorf("parsing %s.dockerignore: %w", cleanFilename, err)
		}
	}
	return dfPath, dfBytes, excludes, nil
}

func readDockerfileFromDir(dir, cleanFilename string) (string, []byte, error) {
	dfPath := filepath.Join(dir, filepath.FromSlash(cleanFilename))
	data, err := os.ReadFile(dfPath)
	if err != nil && os.IsNotExist(err) && path.Base(cleanFilename) == "Dockerfile" {
		lowerPath := filepath.Join(dir, filepath.FromSlash(path.Join(path.Dir(cleanFilename), "dockerfile")))
		if lowerData, lowerErr := os.ReadFile(lowerPath); lowerErr == nil {
			return lowerPath, lowerData, nil
		}
	}
	if err != nil {
		return "", nil, err
	}
	return dfPath, data, nil
}

func probeDockerignoreFromSession(ctx stdcontext.Context, caller session.Caller, localName, workDir string) ([]string, error) {
	probeDir := filepath.Join(workDir, "ignore-probe-"+localName)
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		return nil, err
	}
	if err := filesync.FSSync(ctx, caller, filesync.FSSendRequestOpt{
		Name:        localName,
		FollowPaths: []string{".dockerignore"},
		DestDir:     probeDir,
	}); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(probeDir, ".dockerignore"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return ignorefile.ReadAll(bytes.NewReader(data))
}

func syncNamedContexts(
	ctx stdcontext.Context,
	attrs map[string]string,
	workDir string,
	getCaller func(string) (session.Caller, error),
	bs *buildStatus,
) (map[string]dockerfile.NamedContext, error) {
	var keys []string
	for k := range attrs {
		if strings.HasPrefix(k, "context:") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	slices.Sort(keys)
	out := make(map[string]dockerfile.NamedContext, len(keys))
	for _, k := range keys {
		rawName := strings.TrimPrefix(k, "context:")
		ctxName := rawName
		if namePart, platPart, hasPlat := strings.Cut(rawName, "::"); hasPlat {
			if _, err := buildx.ParsePlatforms([]string{platPart}); err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			ctxName = namePart
		}
		val := strings.TrimSpace(attrs[k])
		scheme, rest, ok := strings.Cut(val, ":")
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "invalid named context %q: %s", ctxName, val)
		}
		switch strings.ToLower(scheme) {
		case "docker-image":
			ref := strings.TrimPrefix(rest, "//")
			if ref == "" {
				return nil, status.Errorf(codes.InvalidArgument, "named context %q docker-image requires a reference", ctxName)
			}
			out[ctxName] = dockerfile.NamedContext{Kind: dockerfile.ContextKindImage, Value: ref}
		case "local":
			localName := rest
			caller, err := getCaller(localName)
			if err != nil {
				return nil, err
			}
			excludes, err := probeDockerignoreFromSession(ctx, caller, localName, workDir)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "loading .dockerignore for context %q: %v", ctxName, err)
			}
			destDir := filepath.Join(workDir, "named", fmt.Sprintf("%d-%s", len(out), dockerfile.SanitizeImageID(ctxName)))
			if err := os.MkdirAll(destDir, 0o755); err != nil {
				return nil, status.Errorf(codes.Internal, "creating named context dir: %v", err)
			}
			vtx := bs.StartVertex("context-"+ctxName, "[context "+ctxName+"] load from client")
			if err := filesync.FSSync(ctx, caller, filesync.FSSendRequestOpt{
				Name:            localName,
				ExcludePatterns: excludes,
				DestDir:         destDir,
			}); err != nil {
				bs.CompleteVertex(vtx, "[context "+ctxName+"] load from client", false, err)
				return nil, status.Errorf(codes.Internal, "syncing named context %q: %v", ctxName, err)
			}
			bs.CompleteVertex(vtx, "[context "+ctxName+"] load from client", false, nil)
			out[ctxName] = dockerfile.NamedContext{Kind: dockerfile.ContextKindDir, Value: destDir}
		default:
			return nil, status.Errorf(codes.Unimplemented, "named context source %q for %q is not supported", val, ctxName)
		}
	}
	return out, nil
}

func pullAndExtractUpload(ctx stdcontext.Context, caller session.Caller, u *url.URL, destDir string) error {
	up, err := upload.New(ctx, caller, u)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	go func() {
		_, writeErr := up.WriteTo(pw)
		_ = pw.CloseWithError(writeErr)
	}()
	defer func() { _ = pr.Close() }()

	tarStream, closeDecomp, err := decompressUploadStream(pr)
	if err != nil {
		return err
	}
	defer func() { _ = closeDecomp() }()

	tr := tar.NewReader(tarStream)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}
		rel, err := cleanUploadArchivePath(hdr.Name)
		if err != nil {
			return fmt.Errorf("invalid uploaded context entry %q: %w", hdr.Name, err)
		}
		if rel == "" {
			continue
		}
		target := filepath.Join(destDir, filepath.FromSlash(rel))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return err
			}
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("uploaded build context contains unsupported link %q", hdr.Name)
		}
	}
}

func decompressUploadStream(r io.Reader) (io.Reader, func() error, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	magic, err := br.Peek(6)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, func() error { return nil }, err
	}
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, func() error { return nil }, err
		}
		return gz, gz.Close, nil
	case len(magic) >= 3 && magic[0] == 'B' && magic[1] == 'Z' && magic[2] == 'h':
		return bzip2.NewReader(br), func() error { return nil }, nil
	case len(magic) >= 6 && magic[0] == 0xfd && magic[1] == '7' && magic[2] == 'z' && magic[3] == 'X' && magic[4] == 'Z' && magic[5] == 0x00:
		xr, err := xz.NewReader(br)
		if err != nil {
			return nil, func() error { return nil }, err
		}
		return xr, func() error { return nil }, nil
	case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		zr, err := zstd.NewReader(br)
		if err != nil {
			return nil, func() error { return nil }, err
		}
		return zr, func() error { zr.Close(); return nil }, nil
	default:
		return br, func() error { return nil }, nil
	}
}

func cleanUploadArchivePath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("path contains NUL byte")
	}
	slashed := strings.ReplaceAll(raw, `\`, "/")
	if strings.HasPrefix(slashed, "/") || strings.ContainsRune(slashed, ':') {
		return "", errors.New("archive path must be relative")
	}
	trimmed := strings.TrimPrefix(slashed, "./")
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errors.New("archive path escapes root")
	}
	return cleaned, nil
}

func extractBuildArgsAndLabels(attrs map[string]string) (buildArgs, labels map[string]string) {
	buildArgs = make(map[string]string)
	labels = make(map[string]string)
	for k, v := range attrs {
		if after, ok := strings.CutPrefix(k, "build-arg:"); ok {
			buildArgs[after] = v
		} else if after, ok := strings.CutPrefix(k, "label:"); ok {
			labels[after] = v
		}
	}
	return buildArgs, labels
}

func extractExporterTagsAndAnnotations(exporters []*controlapi.Exporter) (tags []string, annotations map[string]string, err error) {
	seenTags := map[string]bool{}
	annotations = make(map[string]string)
	for _, exp := range exporters {
		if exp == nil {
			continue
		}
		if rawNames := strings.TrimSpace(exp.Attrs["name"]); rawNames != "" {
			fields, fErr := csvvalue.Fields(rawNames, nil)
			if fErr != nil {
				fields = strings.Split(rawNames, ",")
			}
			for _, name := range fields {
				n := strings.TrimSpace(name)
				if n != "" && !seenTags[n] {
					seenTags[n] = true
					tags = append(tags, n)
				}
			}
		}
		for k, v := range exp.Attrs {
			switch {
			case strings.HasPrefix(k, "annotation."):
				annKey := strings.TrimPrefix(k, "annotation.")
				if annKey != "" {
					annotations[annKey] = v
				}
			case strings.HasPrefix(k, "annotation-manifest."):
				annKey := strings.TrimPrefix(k, "annotation-manifest.")
				if annKey != "" {
					annotations[annKey] = v
				}
			case strings.HasPrefix(k, "annotation-manifest-descriptor."):
				annKey := strings.TrimPrefix(k, "annotation-manifest-descriptor.")
				if annKey != "" {
					annotations[annKey] = v
				}
			}
		}
	}
	return tags, annotations, nil
}

func isArtifactOnlyExporters(exporters []*controlapi.Exporter) bool {
	if len(exporters) == 0 {
		return false
	}
	for _, exp := range exporters {
		if exp == nil {
			continue
		}
		if exp.Type != "local" && exp.Type != "tar" {
			return false
		}
	}
	return true
}

func collectCacheImports(attrs map[string]string, cache *controlapi.CacheOptions) ([]*controlapi.CacheOptionsEntry, error) {
	var out []*controlapi.CacheOptionsEntry
	if cache != nil {
		for _, imp := range cache.Imports {
			if imp != nil {
				out = append(out, imp)
			}
		}
	}
	if raw := strings.TrimSpace(attrs["cache-imports"]); raw != "" {
		var entries []*controlapi.CacheOptionsEntry
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			return nil, fmt.Errorf("invalid cache-imports JSON: %w", err)
		}
		for _, e := range entries {
			if e != nil {
				out = append(out, e)
			}
		}
	}
	if raw := strings.TrimSpace(attrs["cache-from"]); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			ref := strings.TrimSpace(part)
			if ref != "" {
				out = append(out, &controlapi.CacheOptionsEntry{
					Type:  "registry",
					Attrs: map[string]string{"ref": ref},
				})
			}
		}
	}
	return out, nil
}

func mapBuildError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	msg := err.Error()
	if strings.Contains(msg, "is unsupported") || strings.Contains(msg, "unsupported") {
		return status.Error(codes.InvalidArgument, msg)
	}
	if strings.Contains(msg, "required secret") || strings.Contains(msg, "invalid ") {
		return status.Error(codes.InvalidArgument, msg)
	}
	return status.Error(codes.Unknown, msg)
}
