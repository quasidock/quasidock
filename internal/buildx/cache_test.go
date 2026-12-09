package buildx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/testregistry"
)

func putSampleStoredImage(t *testing.T, st *store.Store, id, version string, payload []byte) *oci.Image {
	t.Helper()
	layerDesc, err := st.PutBlob(payload, oci.MediaTypeLayerTar)
	if err != nil {
		t.Fatal(err)
	}
	cfg := oci.AppConfig{
		ID:         id,
		Version:    version,
		Entrypoint: []string{"app.exe"},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc, err := st.PutBlob(cfgBytes, oci.MediaTypeConfigV4)
	if err != nil {
		t.Fatal(err)
	}
	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        []oci.Descriptor{layerDesc},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestDesc, err := st.PutBlob(manifestBytes, oci.MediaTypeManifest)
	if err != nil {
		t.Fatal(err)
	}
	return &oci.Image{
		ManifestDigest: manifestDesc.Digest,
		Manifest:       manifest,
		Config:         cfg,
	}
}

func TestLocalCacheRoundTripAndCorruptionDetection(t *testing.T) {
	srcStore, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	srcCtx := context.New()
	srcCtx.Store = srcStore

	img := putSampleStoredImage(t, srcStore, "cache-app", "1.0.0", []byte("layer-1-bytes"))
	cacheDir := filepath.Join(t.TempDir(), "local-cache")
	const key = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	if err := ExportLocalCache(srcCtx, cacheDir, key, img); err != nil {
		t.Fatalf("ExportLocalCache failed: %v", err)
	}

	dstStore, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	dstCtx := context.New()
	dstCtx.Store = dstStore

	if miss, err := ImportLocalCache(dstCtx, cacheDir, "sha256:0000"); err != nil || miss != nil {
		t.Fatalf("expected cache miss (nil, nil), got (%+v, %v)", miss, err)
	}

	hit, err := ImportLocalCache(dstCtx, cacheDir, key)
	if err != nil || hit == nil {
		t.Fatalf("expected cache hit, got (%+v, %v)", hit, err)
	}
	if hit.ManifestDigest != img.ManifestDigest {
		t.Fatalf("manifest digest mismatch: got %s want %s", hit.ManifestDigest, img.ManifestDigest)
	}

	// Corrupt a blob and ensure a fresh store detects the digest mismatch.
	corruptStore, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	corruptCtx := context.New()
	corruptCtx.Store = corruptStore
	blobPath := filepath.Join(cacheDir, "blobs", "sha256", oci.DigestHex(img.Manifest.Layers[0].Digest))
	if err := os.WriteFile(blobPath, []byte("corrupted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportLocalCache(corruptCtx, cacheDir, key); err == nil {
		t.Fatal("expected digest verification error on corrupted cache blob")
	}
}

func TestRegistryCacheMultiEntryRoundTrip(t *testing.T) {
	reg := testregistry.New()
	defer reg.Close()

	srcStore, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	srcCtx := context.New()
	srcCtx.Store = srcStore
	srcCtx.Env[remote.RegistryVar] = reg.Host() + "/images"

	img1 := putSampleStoredImage(t, srcStore, "app1", "1.0.0", []byte("first-build-layer"))
	img2 := putSampleStoredImage(t, srcStore, "app2", "2.0.0", []byte("second-build-layer"))

	cacheRef := "cache-app:main"
	key1 := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key2 := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	if err := ExportRegistryCache(srcCtx, cacheRef, key1, img1); err != nil {
		t.Fatalf("ExportRegistryCache #1 failed: %v", err)
	}
	if err := ExportRegistryCache(srcCtx, cacheRef, key2, img2); err != nil {
		t.Fatalf("ExportRegistryCache #2 failed: %v", err)
	}

	dstStore, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	dstCtx := context.New()
	dstCtx.Store = dstStore
	dstCtx.Env[remote.RegistryVar] = reg.Host() + "/images"

	hit1, err := ImportRegistryCache(dstCtx, cacheRef, key1)
	if err != nil || hit1 == nil || hit1.ManifestDigest != img1.ManifestDigest {
		t.Fatalf("ImportRegistryCache key1 = (%+v, %v), want %s", hit1, err, img1.ManifestDigest)
	}
	hit2, err := ImportRegistryCache(dstCtx, cacheRef, key2)
	if err != nil || hit2 == nil || hit2.ManifestDigest != img2.ManifestDigest {
		t.Fatalf("ImportRegistryCache key2 = (%+v, %v), want %s", hit2, err, img2.ManifestDigest)
	}
}
