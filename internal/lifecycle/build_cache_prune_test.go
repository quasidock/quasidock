package lifecycle

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
)

func putTestImageInStore(t *testing.T, st *store.Store, id string, layerPayload []byte) *oci.Image {
	t.Helper()
	layerDesc, err := st.PutBlob(layerPayload, oci.MediaTypeLayerTar)
	if err != nil {
		t.Fatal(err)
	}
	cfg := oci.AppConfig{
		ID:         id,
		Version:    "1.0",
		Entrypoint: []string{"app.exe"},
		Path:       []string{"."},
	}
	cfgBytes, err := oci.ToJSON(cfg)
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
	manifestBytes, err := oci.ToJSON(manifest)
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

func TestPruneBuildCachePreservesCatalogImages(t *testing.T) {
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.New()
	ctx.Store = st

	// Catalogued (even untagged/dangling) image must be preserved.
	catImg := putTestImageInStore(t, st, "catapp", []byte("catalog-layer"))
	if err := st.RegisterImage(store.Ref{
		ID:       catImg.Config.ID,
		Version:  catImg.Config.Version,
		Manifest: catImg.ManifestDigest,
		CachedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}, "", false); err != nil {
		t.Fatal(err)
	}

	// Build-only image cached in cache/builds + cache/images must be reclaimed.
	buildImg := putTestImageInStore(t, st, "buildonly", []byte("build-only-layer"))
	if err := st.WriteBuildCache("inputhash123", buildImg.ManifestDigest); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkBuildImage(buildImg.ManifestDigest); err != nil {
		t.Fatal(err)
	}

	// Download and work cache directories.
	dlFile := st.Path("cache", "downloads", "src.tar.gz")
	if err := os.MkdirAll(filepath.Dir(dlFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlFile, []byte("archive-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	workFile := st.Path("cache", "work", "w1", "obj.o")
	if err := os.MkdirAll(filepath.Dir(workFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workFile, []byte("object-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	lock, err := st.Lock(true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	// Future until filter should skip newer entries when nothing qualifies.
	pastOnly, err := PruneBuildCache(ctx, []time.Time{time.Now().Add(-24 * time.Hour)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(pastOnly.Entries) != 0 || pastOnly.Bytes != 0 {
		t.Fatalf("expected 0 entries pruned before cutoff, got %+v", pastOnly)
	}

	res, err := PruneBuildCache(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) == 0 || res.Bytes == 0 {
		t.Fatalf("expected build cache entries and bytes to be reclaimed, got %+v", res)
	}

	// Catalogued image and its blobs must still exist.
	if !st.HasBlob(catImg.ManifestDigest) || !st.HasBlob(catImg.Manifest.Layers[0].Digest) {
		t.Fatal("expected catalogued image blobs to remain after build cache prune")
	}
	// Build-only blobs and cache entries must be removed.
	if st.HasBlob(buildImg.ManifestDigest) || st.HasBlob(buildImg.Manifest.Layers[0].Digest) {
		t.Fatal("expected unreferenced build-only blobs to be removed")
	}
	if store.Exists(dlFile) || store.Exists(workFile) {
		t.Fatal("expected downloads and work cache files to be removed")
	}
}
