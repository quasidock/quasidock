package buildx

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
)

const MediaTypeBuildCacheConfig = "application/vnd.quasidock.buildcache.v1+json"

// CacheIndex maps portable build input digests to cached OCI image descriptors.
type CacheIndex struct {
	Version int                   `json:"version"`
	Entries map[string]CacheEntry `json:"entries"`
}

// CacheEntry records the manifest, config, and layer descriptors for one build.
type CacheEntry struct {
	ManifestDigest string           `json:"manifestDigest"`
	ManifestSize   int64            `json:"manifestSize,omitempty"`
	Config         oci.Descriptor   `json:"config"`
	Layers         []oci.Descriptor `json:"layers"`
	CreatedAt      string           `json:"createdAt"`
}

func importFromCacheSpecs(ctx *context.Context, specs []CacheSpec, portableKey string) (*oci.Image, error) {
	for _, spec := range specs {
		var (
			img *oci.Image
			err error
		)
		switch spec.Type {
		case "local":
			img, err = ImportLocalCache(ctx, spec.Src, portableKey)
		case "registry":
			img, err = ImportRegistryCache(ctx, spec.Ref, portableKey)
		default:
			continue
		}
		if err != nil {
			ctx.Note("warning: cache-from %s failed: %v", spec.Type, err)
			continue
		}
		if img != nil {
			return img, nil
		}
	}
	return nil, nil
}

func exportToCacheSpecs(ctx *context.Context, specs []CacheSpec, portableKey string, img *oci.Image) error {
	if img == nil || portableKey == "" {
		return nil
	}
	for _, spec := range specs {
		switch spec.Type {
		case "local":
			if err := ExportLocalCache(ctx, spec.Dest, portableKey, img); err != nil {
				return fmt.Errorf("cache-to local %s: %w", spec.Dest, err)
			}
		case "registry":
			if err := ExportRegistryCache(ctx, spec.Ref, portableKey, img); err != nil {
				return fmt.Errorf("cache-to registry %s: %w", spec.Ref, err)
			}
		}
	}
	return nil
}

// ImportLocalCache looks up portableKey in srcDir/quasidock-cache.json, verifies
// every referenced blob under srcDir/blobs/sha256, and imports missing blobs into
// ctx.Store. Returns (nil, nil) on a cache miss.
func ImportLocalCache(ctx *context.Context, srcDir, portableKey string) (*oci.Image, error) {
	if ctx == nil || ctx.Store == nil || srcDir == "" || portableKey == "" {
		return nil, nil
	}
	indexPath := filepath.Join(srcDir, "quasidock-cache.json")
	data, err := os.ReadFile(indexPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var idx CacheIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("reading %s: %w", indexPath, err)
	}
	entry, ok := idx.Entries[portableKey]
	if !ok || oci.DigestHex(entry.ManifestDigest) == "" {
		return nil, nil
	}

	manifestHex := oci.DigestHex(entry.ManifestDigest)
	manifestBytes, err := os.ReadFile(filepath.Join(srcDir, "blobs", "sha256", manifestHex))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	manifestDesc := oci.Descriptor{
		MediaType: oci.MediaTypeManifest,
		Digest:    entry.ManifestDigest,
		Size:      int64(len(manifestBytes)),
	}
	allDescs := append([]oci.Descriptor{manifestDesc, entry.Config}, entry.Layers...)
	for _, desc := range allDescs {
		if err := importCacheBlob(ctx.Store, srcDir, desc); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
	}

	loaded, err := ctx.Store.ReadCompleteImage(entry.ManifestDigest)
	if err != nil || loaded == nil {
		return nil, err
	}
	return &oci.Image{
		ManifestDigest: entry.ManifestDigest,
		Manifest:       loaded.Manifest,
		Config:         loaded.Config,
	}, nil
}

func importCacheBlob(st *store.Store, srcDir string, desc oci.Descriptor) error {
	hexDig := oci.DigestHex(desc.Digest)
	if hexDig == "" {
		return fmt.Errorf("invalid cached blob digest %q", desc.Digest)
	}
	if st.HasBlob(desc.Digest) {
		return nil
	}
	srcPath := filepath.Join(srcDir, "blobs", "sha256", hexDig)
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	tmp := st.TmpPath("cache-import")
	defer func() { _ = os.Remove(tmp) }()
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), f)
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

// ExportLocalCache writes an OCI layout + quasidock-cache.json entry to destDir.
func ExportLocalCache(ctx *context.Context, destDir, portableKey string, img *oci.Image) error {
	if ctx == nil || ctx.Store == nil || img == nil || destDir == "" || portableKey == "" {
		return nil
	}
	blobDir := filepath.Join(destDir, "blobs", "sha256")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		return err
	}
	manifestBytes, err := ctx.Store.ReadBlob(img.ManifestDigest)
	if err != nil {
		return err
	}
	manifestDesc := oci.Descriptor{
		MediaType: oci.MediaTypeManifest,
		Digest:    img.ManifestDigest,
		Size:      int64(len(manifestBytes)),
	}
	allDescs := append([]oci.Descriptor{manifestDesc, img.Manifest.Config}, img.Manifest.Layers...)
	for _, desc := range allDescs {
		if err := copyStoreBlobToDir(ctx.Store, destDir, desc); err != nil {
			return err
		}
	}

	idx := CacheIndex{Version: 1, Entries: map[string]CacheEntry{}}
	indexPath := filepath.Join(destDir, "quasidock-cache.json")
	if existing, err := os.ReadFile(indexPath); err == nil {
		var prev CacheIndex
		if json.Unmarshal(existing, &prev) == nil && prev.Version == 1 && prev.Entries != nil {
			idx.Entries = prev.Entries
		}
	}
	idx.Entries[portableKey] = CacheEntry{
		ManifestDigest: img.ManifestDigest,
		ManifestSize:   int64(len(manifestBytes)),
		Config:         img.Manifest.Config,
		Layers:         slices.Clone(img.Manifest.Layers),
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}

	if err := writeAtomicJSON(filepath.Join(destDir, "oci-layout"), map[string]string{"imageLayoutVersion": "1.0.0"}); err != nil {
		return err
	}
	keys := make([]string, 0, len(idx.Entries))
	for k := range idx.Entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	manifests := make([]oci.Descriptor, 0, len(keys))
	seenManifests := map[string]bool{}
	for _, k := range keys {
		e := idx.Entries[k]
		if seenManifests[e.ManifestDigest] {
			continue
		}
		seenManifests[e.ManifestDigest] = true
		info, statErr := os.Stat(filepath.Join(blobDir, oci.DigestHex(e.ManifestDigest)))
		if statErr != nil {
			continue
		}
		manifests = append(manifests, oci.Descriptor{
			MediaType: oci.MediaTypeManifest,
			Digest:    e.ManifestDigest,
			Size:      info.Size(),
		})
	}
	ociIndex := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     manifests,
	}
	if err := writeAtomicJSON(filepath.Join(destDir, "index.json"), ociIndex); err != nil {
		return err
	}
	return writeAtomicJSON(indexPath, idx)
}

func copyStoreBlobToDir(st *store.Store, destDir string, desc oci.Descriptor) error {
	hexDig := oci.DigestHex(desc.Digest)
	if hexDig == "" {
		return fmt.Errorf("%w: %s", store.ErrMalformedDig, desc.Digest)
	}
	dst := filepath.Join(destDir, "blobs", "sha256", hexDig)
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	src := st.BlobPath(hexDig)
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".blob-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

// ImportRegistryCache fetches the cache manifest from refStr, checks portableKey,
// downloads missing blobs into ctx.Store, and returns the cached *oci.Image.
func ImportRegistryCache(ctx *context.Context, refStr, portableKey string) (*oci.Image, error) {
	if ctx == nil || ctx.Store == nil || refStr == "" || portableKey == "" {
		return nil, nil
	}
	envReg := ""
	if ctx.Env != nil {
		envReg = ctx.Env[remote.RegistryVar]
	}
	target, err := remote.ResolveForStore(ctx.Store, envReg, refStr)
	if err != nil {
		return nil, err
	}
	reg, err := registry.NewWithDiagnostics(target.Ref, "pull", ctx.Verbose, ctx.Store.DiagnosticWriter())
	if err != nil {
		return nil, err
	}
	res, err := reg.FetchManifestIfThere(target.Ref.ManifestRef())
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	var m oci.Manifest
	if err := json.Unmarshal(res.Bytes, &m); err != nil {
		return nil, nil
	}
	if m.Config.MediaType != MediaTypeBuildCacheConfig {
		return nil, nil
	}
	if err := remote.DownloadBlobs(ctx.Store, reg, []oci.Descriptor{m.Config}, ctx.Verbose); err != nil {
		return nil, err
	}
	cfgBytes, err := ctx.Store.ReadBlob(m.Config.Digest)
	if err != nil {
		return nil, err
	}
	var idx CacheIndex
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
	toFetch := append([]oci.Descriptor{manifestDesc, entry.Config}, entry.Layers...)
	if err := remote.DownloadBlobs(ctx.Store, reg, toFetch, ctx.Verbose); err != nil {
		return nil, err
	}
	loaded, err := ctx.Store.ReadCompleteImage(entry.ManifestDigest)
	if err != nil || loaded == nil {
		return nil, err
	}
	return &oci.Image{
		ManifestDigest: entry.ManifestDigest,
		Manifest:       loaded.Manifest,
		Config:         loaded.Config,
	}, nil
}

// ExportRegistryCache uploads the image blobs and a cache manifest referencing
// portableKey to refStr.
func ExportRegistryCache(ctx *context.Context, refStr, portableKey string, img *oci.Image) error {
	if ctx == nil || ctx.Store == nil || img == nil || refStr == "" || portableKey == "" {
		return nil
	}
	envReg := ""
	if ctx.Env != nil {
		envReg = ctx.Env[remote.RegistryVar]
	}
	name, err := store.ImageName(envReg, refStr)
	if err != nil {
		return err
	}
	ref, err := registry.ParseReference(name)
	if err != nil {
		return err
	}
	if ref.Digest != "" {
		return fmt.Errorf("cache-to registry ref must be a tag, not a digest: %s", refStr)
	}
	reg, err := registry.NewWithDiagnostics(ref, "pull,push", ctx.Verbose, ctx.Store.DiagnosticWriter())
	if err != nil {
		return err
	}

	manifestBytes, err := ctx.Store.ReadBlob(img.ManifestDigest)
	if err != nil {
		return err
	}
	manifestDesc := oci.Descriptor{
		MediaType: oci.MediaTypeManifest,
		Digest:    img.ManifestDigest,
		Size:      int64(len(manifestBytes)),
	}
	allDescs := append([]oci.Descriptor{manifestDesc, img.Manifest.Config}, img.Manifest.Layers...)
	for _, desc := range allDescs {
		bPath := ctx.Store.BlobPath(oci.DigestHex(desc.Digest))
		if err := remote.UploadIfMissing(ctx.Store, reg, desc, bPath, "", ctx.Verbose); err != nil {
			return err
		}
	}

	idx := CacheIndex{
		Version: 1,
		Entries: map[string]CacheEntry{
			portableKey: {
				ManifestDigest: img.ManifestDigest,
				ManifestSize:   int64(len(manifestBytes)),
				Config:         img.Manifest.Config,
				Layers:         slices.Clone(img.Manifest.Layers),
				CreatedAt:      time.Now().UTC().Format(time.RFC3339),
			},
		},
	}
	var prevLayers []oci.Descriptor
	// Merge with existing cache entries at this tag if present.
	if existing, fetchErr := reg.FetchManifestIfThere(ref.ManifestRef()); fetchErr == nil && existing != nil {
		var prevM oci.Manifest
		if json.Unmarshal(existing.Bytes, &prevM) == nil && prevM.Config.MediaType == MediaTypeBuildCacheConfig {
			prevLayers = prevM.Layers
			if err := remote.DownloadBlobs(ctx.Store, reg, []oci.Descriptor{prevM.Config}, ctx.Verbose); err == nil {
				if prevCfg, rErr := ctx.Store.ReadBlob(prevM.Config.Digest); rErr == nil {
					var prevIdx CacheIndex
					if json.Unmarshal(prevCfg, &prevIdx) == nil && prevIdx.Version == 1 && prevIdx.Entries != nil {
						for k, v := range prevIdx.Entries {
							if _, exists := idx.Entries[k]; !exists {
								idx.Entries[k] = v
							}
						}
					}
				}
			}
		}
	}

	cfgBytes, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	cfgDesc, err := ctx.Store.PutBlob(cfgBytes, MediaTypeBuildCacheConfig)
	if err != nil {
		return err
	}
	if err := remote.UploadIfMissing(ctx.Store, reg, cfgDesc, ctx.Store.BlobPath(oci.DigestHex(cfgDesc.Digest)), "", ctx.Verbose); err != nil {
		return err
	}

	seen := map[string]bool{}
	var layers []oci.Descriptor
	for _, desc := range allDescs {
		if !seen[desc.Digest] {
			seen[desc.Digest] = true
			layers = append(layers, desc)
		}
	}
	for _, desc := range prevLayers {
		if !seen[desc.Digest] {
			seen[desc.Digest] = true
			layers = append(layers, desc)
		}
	}
	cacheManifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        layers,
	}
	cacheManifestBytes, err := json.Marshal(cacheManifest)
	if err != nil {
		return err
	}
	if err := reg.PushManifest(ref.ManifestRef(), cacheManifestBytes); err != nil {
		return err
	}
	ctx.Note("exported build cache to %s", ref.String())
	return nil
}

func writeAtomicJSON(dest string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomicBytes(dest, data)
}

func writeAtomicBytes(dest string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".quasidock-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dest)
}
