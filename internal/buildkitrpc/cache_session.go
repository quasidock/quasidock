package buildkitrpc

import (
	"bytes"
	stdcontext "context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	cerrdefs "github.com/containerd/errdefs"
	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/session"
	sessioncontent "github.com/moby/buildkit/session/content"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/quasidock/quasidock/internal/buildx"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
)

func (s *Server) importBuildCache(
	ctx stdcontext.Context,
	reqCtx *context.Context,
	caller session.Caller,
	entries []*controlapi.CacheOptionsEntry,
	portableKey string,
) (*oci.Image, error) {
	if portableKey == "" {
		return nil, nil
	}
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		var (
			img *oci.Image
			err error
		)
		switch entry.Type {
		case "registry":
			ref := strings.TrimSpace(entry.Attrs["ref"])
			if ref != "" {
				img, err = buildx.ImportRegistryCache(reqCtx, ref, portableKey)
			}
		case "local":
			srcDir := strings.TrimSpace(entry.Attrs["src"])
			dgst := strings.TrimSpace(entry.Attrs["digest"])
			if srcDir != "" && dgst != "" && caller != nil {
				img, err = importSessionLocalCache(ctx, reqCtx, caller, srcDir, dgst, portableKey)
			}
		default:
			continue
		}
		if err != nil {
			reqCtx.Note("warning: cache-from %s failed: %v", entry.Type, err)
			continue
		}
		if img != nil {
			return img, nil
		}
	}
	return nil, nil
}

func importSessionLocalCache(
	ctx stdcontext.Context,
	reqCtx *context.Context,
	caller session.Caller,
	srcDir, cacheManifestDigest, portableKey string,
) (*oci.Image, error) {
	cs := sessioncontent.NewCallerStore(caller, "local:"+srcDir)
	dgst, err := digest.Parse(cacheManifestDigest)
	if err != nil {
		return nil, fmt.Errorf("invalid cache manifest digest %q: %w", cacheManifestDigest, err)
	}
	cacheManifestBytes, err := content.ReadBlob(ctx, cs, ocispecs.Descriptor{Digest: dgst})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var m oci.Manifest
	if err := json.Unmarshal(cacheManifestBytes, &m); err != nil {
		return nil, err
	}
	if m.Config.MediaType != buildx.MediaTypeBuildCacheConfig {
		return nil, nil
	}
	cfgDgst, err := digest.Parse(m.Config.Digest)
	if err != nil {
		return nil, err
	}
	cfgBytes, err := content.ReadBlob(ctx, cs, ocispecs.Descriptor{
		MediaType: m.Config.MediaType,
		Digest:    cfgDgst,
		Size:      m.Config.Size,
	})
	if err != nil {
		return nil, err
	}
	var idx buildx.CacheIndex
	if err := json.Unmarshal(cfgBytes, &idx); err != nil {
		return nil, err
	}
	entry, ok := idx.Entries[portableKey]
	if !ok || oci.DigestHex(entry.ManifestDigest) == "" {
		return nil, nil
	}

	var manifestSize int64
	for _, l := range m.Layers {
		if l.Digest == entry.ManifestDigest {
			manifestSize = l.Size
			break
		}
	}
	if manifestSize <= 0 {
		manifestSize = entry.ManifestSize
	}
	if manifestSize <= 0 {
		return nil, nil
	}
	manifestDesc := oci.Descriptor{
		MediaType: oci.MediaTypeManifest,
		Digest:    entry.ManifestDigest,
		Size:      manifestSize,
	}
	allDescs := append([]oci.Descriptor{manifestDesc, entry.Config}, entry.Layers...)
	for _, desc := range allDescs {
		if err := importSessionBlob(ctx, reqCtx.Store, cs, desc); err != nil {
			if cerrdefs.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
	}
	loaded, err := reqCtx.Store.ReadCompleteImage(entry.ManifestDigest)
	if err != nil || loaded == nil {
		return nil, err
	}
	return &oci.Image{
		ManifestDigest: entry.ManifestDigest,
		Manifest:       loaded.Manifest,
		Config:         loaded.Config,
	}, nil
}

func importSessionBlob(ctx stdcontext.Context, st *store.Store, cs content.Store, desc oci.Descriptor) error {
	hexDig := oci.DigestHex(desc.Digest)
	if hexDig == "" {
		return fmt.Errorf("invalid cached blob digest %q", desc.Digest)
	}
	if st.HasBlob(desc.Digest) {
		return nil
	}
	d, err := digest.Parse(desc.Digest)
	if err != nil {
		return err
	}
	ra, err := cs.ReaderAt(ctx, ocispecs.Descriptor{
		MediaType: desc.MediaType,
		Digest:    d,
		Size:      desc.Size,
	})
	if err != nil {
		return err
	}
	defer func() { _ = ra.Close() }()

	tmp := st.TmpPath("cache-import")
	defer func() { _ = os.Remove(tmp) }()
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), content.NewReader(ra))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	gotHex := hex.EncodeToString(h.Sum(nil))
	if gotHex != hexDig {
		return fmt.Errorf("cached blob %s digest mismatch (got sha256:%s)", desc.Digest, gotHex)
	}
	if desc.Size > 0 && n != desc.Size {
		return fmt.Errorf("cached blob %s size mismatch (expected %d, got %d)", desc.Digest, desc.Size, n)
	}
	_, err = st.PutBlobFile(tmp, store.FileHash{Hex: gotHex, Size: n}, desc.MediaType)
	return err
}

func exportSessionLocalCache(
	ctx stdcontext.Context,
	reqCtx *context.Context,
	caller session.Caller,
	destDir, portableKey string,
	img *oci.Image,
) (string, error) {
	if reqCtx == nil || reqCtx.Store == nil || img == nil || destDir == "" || portableKey == "" {
		return "", nil
	}
	cs := sessioncontent.NewCallerStore(caller, "local:"+destDir)

	manifestBytes, err := reqCtx.Store.ReadBlob(img.ManifestDigest)
	if err != nil {
		return "", err
	}
	manifestDesc := oci.Descriptor{
		MediaType: oci.MediaTypeManifest,
		Digest:    img.ManifestDigest,
		Size:      int64(len(manifestBytes)),
	}
	allDescs := append([]oci.Descriptor{manifestDesc, img.Manifest.Config}, img.Manifest.Layers...)
	for _, desc := range allDescs {
		if err := writeStoreBlobToSession(ctx, reqCtx.Store, cs, desc); err != nil {
			return "", err
		}
	}

	idx := buildx.CacheIndex{
		Version: 1,
		Entries: map[string]buildx.CacheEntry{
			portableKey: {
				ManifestDigest: img.ManifestDigest,
				ManifestSize:   int64(len(manifestBytes)),
				Config:         img.Manifest.Config,
				Layers:         slices.Clone(img.Manifest.Layers),
				CreatedAt:      time.Now().UTC().Format(time.RFC3339),
			},
		},
	}
	cfgBytes, err := json.Marshal(idx)
	if err != nil {
		return "", err
	}
	cfgDigest := digest.FromBytes(cfgBytes)
	cfgOCIDesc := ocispecs.Descriptor{
		MediaType: buildx.MediaTypeBuildCacheConfig,
		Digest:    cfgDigest,
		Size:      int64(len(cfgBytes)),
	}
	if err := content.WriteBlob(ctx, cs, "quasidock-cache-cfg-"+cfgDigest.Encoded(), bytes.NewReader(cfgBytes), cfgOCIDesc); err != nil {
		return "", err
	}

	cacheManifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config: oci.Descriptor{
			MediaType: buildx.MediaTypeBuildCacheConfig,
			Digest:    cfgDigest.String(),
			Size:      int64(len(cfgBytes)),
		},
		Layers: allDescs,
	}
	cacheManifestBytes, err := json.Marshal(cacheManifest)
	if err != nil {
		return "", err
	}
	cacheManifestDigest := digest.FromBytes(cacheManifestBytes)
	cacheManifestDesc := ocispecs.Descriptor{
		MediaType: oci.MediaTypeManifest,
		Digest:    cacheManifestDigest,
		Size:      int64(len(cacheManifestBytes)),
	}
	if err := content.WriteBlob(ctx, cs, "quasidock-cache-manifest-"+cacheManifestDigest.Encoded(), bytes.NewReader(cacheManifestBytes), cacheManifestDesc); err != nil {
		return "", err
	}
	descJSON, err := json.Marshal(cacheManifestDesc)
	if err != nil {
		return "", err
	}
	return string(descJSON), nil
}

func writeStoreBlobToSession(ctx stdcontext.Context, st *store.Store, cs content.Store, desc oci.Descriptor) error {
	hexDig := oci.DigestHex(desc.Digest)
	if hexDig == "" {
		return fmt.Errorf("%w: %s", store.ErrMalformedDig, desc.Digest)
	}
	d, err := digest.Parse(desc.Digest)
	if err != nil {
		return err
	}
	bPath := st.BlobPath(hexDig)
	f, err := os.Open(bPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := desc.Size
	if size <= 0 {
		size = info.Size()
	}
	ociDesc := ocispecs.Descriptor{
		MediaType: desc.MediaType,
		Digest:    d,
		Size:      size,
	}
	return content.WriteBlob(ctx, cs, "quasidock-blob-"+hexDig, f, ociDesc)
}
