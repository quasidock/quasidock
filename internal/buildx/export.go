package buildx

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/quasidock/quasidock/internal/builder"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/imagearchive"
	"github.com/quasidock/quasidock/internal/lifecycle"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/tree"
)

// BuildMetadata captures Buildx-compatible build result metadata written to --metadata-file.
type BuildMetadata struct {
	Digest     string          `json:"containerimage.digest,omitempty"`
	Config     string          `json:"containerimage.config.digest,omitempty"`
	Descriptor *oci.Descriptor `json:"containerimage.descriptor,omitempty"`
	ImageName  string          `json:"image.name,omitempty"`
	BuildRef   string          `json:"buildx.build.ref,omitempty"`
}

func exportOutputs(ctx *context.Context, res *builder.BuildResult, outputs []OutputSpec, tags []string, load, push bool) (BuildMetadata, error) {
	meta := BuildMetadata{}
	if res.Image != nil {
		meta.Digest = res.Image.ManifestDigest
		meta.Config = res.Image.Manifest.Config.Digest
		manifestBytes, err := ctx.Store.ReadBlob(res.Image.ManifestDigest)
		if err == nil {
			meta.Descriptor = &oci.Descriptor{
				MediaType: oci.MediaTypeManifest,
				Digest:    res.Image.ManifestDigest,
				Size:      int64(len(manifestBytes)),
			}
		}
		meta.BuildRef = "quasidock/default/" + strings.TrimPrefix(oci.ShortDigest(res.Image.ManifestDigest), "sha256:")
	}
	if len(tags) > 0 {
		meta.ImageName = strings.Join(tags, ",")
	}

	effective := slices.Clone(outputs)
	if len(effective) == 0 {
		if push {
			effective = append(effective, OutputSpec{Type: "image", Push: true, Names: slices.Clone(tags)})
			if load {
				effective = append(effective, OutputSpec{Type: "docker", Names: slices.Clone(tags)})
			}
		} else {
			effective = append(effective, OutputSpec{Type: "docker", Names: slices.Clone(tags)})
		}
	} else {
		if load && !hasOutputType(effective, "docker", true) {
			effective = append(effective, OutputSpec{Type: "docker", Names: slices.Clone(tags)})
		}
		if push && !hasPushOutput(effective) {
			effective = append(effective, OutputSpec{Type: "image", Push: true, Names: slices.Clone(tags)})
		}
	}

	for _, out := range effective {
		switch out.Type {
		case "cacheonly":
			continue
		case "local":
			if err := exportLocalDir(ctx.Store, res, out.Dest); err != nil {
				return meta, err
			}
			ctx.Note("exported files to %s", out.Dest)
		case "tar":
			if err := exportTar(ctx, res, out.Dest); err != nil {
				return meta, err
			}
			if out.Dest != "-" {
				ctx.Note("exported tar archive to %s", out.Dest)
			}
		case "oci":
			if res.Image == nil {
				return meta, errors.New("--output type=oci requires a built image")
			}
			names := out.Names
			if len(names) == 0 {
				names = tags
			}
			if err := exportOCIArchive(ctx, res.Image, names, out.Dest); err != nil {
				return meta, err
			}
			if out.Dest != "-" {
				ctx.Note("exported OCI archive to %s", out.Dest)
			}
		case "docker":
			if res.Image == nil {
				return meta, errors.New("--output type=docker requires a built image")
			}
			names := out.Names
			if len(names) == 0 {
				names = tags
			}
			if out.Dest != "" {
				if err := exportOCIArchive(ctx, res.Image, names, out.Dest); err != nil {
					return meta, err
				}
				if out.Dest != "-" {
					ctx.Note("exported archive to %s", out.Dest)
				}
				continue
			}
			if err := lifecycle.Install(ctx, res.Image); err != nil {
				return meta, err
			}
		case "image":
			if res.Image == nil {
				return meta, errors.New("--output type=image requires a built image")
			}
			names := out.Names
			if len(names) == 0 {
				names = tags
			}
			if out.Push {
				if len(names) == 0 {
					return meta, errors.New("--push requires at least one -t/--tag or output name=")
				}
				for _, targetTag := range names {
					if err := remote.PushImage(ctx, res.Image, targetTag, remote.PushOptions{}); err != nil {
						return meta, err
					}
				}
			}
		default:
			return meta, fmt.Errorf("unsupported output type %q", out.Type)
		}
	}

	return meta, nil
}

func hasOutputType(list []OutputSpec, typ string, emptyDestOnly bool) bool {
	for _, out := range list {
		if out.Type == typ && (!emptyDestOnly || out.Dest == "") {
			return true
		}
	}
	return false
}

func hasPushOutput(list []OutputSpec) bool {
	for _, out := range list {
		if out.Type == "image" && out.Push {
			return true
		}
	}
	return false
}

// MaterializeExportTree returns the artifact/filesystem tree for a build result,
// along with a cleanup callback.
func MaterializeExportTree(st *store.Store, res *builder.BuildResult) (*tree.Tree, func(), error) {
	return materializeExportTree(st, res)
}

func materializeExportTree(st *store.Store, res *builder.BuildResult) (*tree.Tree, func(), error) {
	if res.AppTree != nil {
		return res.AppTree, func() {}, nil
	}
	if res.Image == nil {
		return nil, func() {}, errors.New("no build output available to export")
	}
	workDir, err := st.MakeTmpDir("buildx-export")
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(workDir) }

	appOut := filepath.Join(workDir, "app")
	if err := os.MkdirAll(appOut, 0o755); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	own := oci.OwnLayer(&res.Image.Manifest)
	if err := format.Deploy(false, own, st.BlobPath(oci.DigestHex(own.Digest)), workDir, appOut); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	t, err := tree.FromDir(appOut)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	if res.Image.Config.Rootfs == oci.RootfsMSYS2 && res.Image.Config.DataLayer != "" {
		dataDesc := oci.DataDescriptor(&res.Image.Manifest, &res.Image.Config)
		dataWork := filepath.Join(workDir, "data-work")
		dataOut := filepath.Join(workDir, "data")
		if err := os.MkdirAll(dataWork, 0o755); err != nil {
			cleanup()
			return nil, func() {}, err
		}
		if err := os.MkdirAll(dataOut, 0o755); err != nil {
			cleanup()
			return nil, func() {}, err
		}
		if err := format.Deploy(false, dataDesc, st.BlobPath(oci.DigestHex(dataDesc.Digest)), dataWork, dataOut); err != nil {
			cleanup()
			return nil, func() {}, err
		}
		for _, sub := range []string{"etc", "var", "root", "home"} {
			srcSub := filepath.Join(dataOut, "posix", sub)
			if store.Exists(srcSub) {
				if err := t.AddDirFiles(srcSub, sub); err != nil {
					cleanup()
					return nil, func() {}, err
				}
			}
		}
	}
	return t, cleanup, nil
}

func exportLocalDir(st *store.Store, res *builder.BuildResult, destDir string) error {
	t, cleanup, err := materializeExportTree(st, res)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("creating output directory %s: %w", destDir, err)
	}
	return t.WriteFiles(destDir)
}

func exportTar(ctx *context.Context, res *builder.BuildResult, dest string) error {
	t, cleanup, err := materializeExportTree(ctx.Store, res)
	if err != nil {
		return err
	}
	defer cleanup()

	if dest == "-" {
		stdout := ctx.Stdout
		if stdout == nil {
			stdout = os.Stdout
		}
		return WriteTar(t, stdout)
	}
	return writeAtomicFileFunc(dest, func(w io.Writer) error {
		return WriteTar(t, w)
	})
}

// WriteTar writes the files and directories in t as a PAX tar archive to w.
func WriteTar(t *tree.Tree, w io.Writer) error {
	tw := tar.NewWriter(w)
	for _, node := range t.Sorted() {
		if node.Content.Kind == tree.ContentDir {
			if err := tw.WriteHeader(&tar.Header{
				Name:     node.Path + "/",
				Typeflag: tar.TypeDir,
				Mode:     0o755,
				Format:   tar.FormatPAX,
			}); err != nil {
				return err
			}
			continue
		}
		if node.Content.Kind == tree.ContentBytes {
			if err := tw.WriteHeader(&tar.Header{
				Name:     node.Path,
				Typeflag: tar.TypeReg,
				Mode:     0o644,
				Size:     int64(len(node.Content.Data)),
				Format:   tar.FormatPAX,
			}); err != nil {
				return err
			}
			if _, err := tw.Write(node.Content.Data); err != nil {
				return err
			}
			continue
		}
		if node.Content.Kind == tree.ContentFile {
			f, openErr := os.Open(node.Content.FilePath)
			if openErr != nil {
				return openErr
			}
			err := func() error {
				defer func() { _ = f.Close() }()
				if err := tw.WriteHeader(&tar.Header{
					Name:     node.Path,
					Typeflag: tar.TypeReg,
					Mode:     0o644,
					Size:     node.Content.FileSize,
					Format:   tar.FormatPAX,
				}); err != nil {
					return err
				}
				_, copyErr := io.Copy(tw, f)
				return copyErr
			}()
			if err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// WriteOCIArchive writes an OCI image archive tar stream for img to w.
func WriteOCIArchive(st *store.Store, img *oci.Image, names []string, w io.Writer) error {
	return imagearchive.WriteImage(st, img, names, w)
}

func exportOCIArchive(ctx *context.Context, img *oci.Image, names []string, dest string) error {
	if dest == "-" {
		stdout := ctx.Stdout
		if stdout == nil {
			stdout = os.Stdout
		}
		return WriteOCIArchive(ctx.Store, img, names, stdout)
	}
	return writeAtomicFileFunc(dest, func(w io.Writer) error {
		return WriteOCIArchive(ctx.Store, img, names, w)
	})
}

func writeAtomicFileFunc(dest string, writeFn func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".quasidock-out-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := writeFn(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dest)
}

// WriteIIDFile writes digest atomically to path.
func WriteIIDFile(path, digest string) error {
	if path == "" || digest == "" {
		return nil
	}
	return writeAtomicBytes(path, []byte(digest))
}

// WriteMetadataFile writes indented JSON metadata atomically to path.
func WriteMetadataFile(path string, metadata any) error {
	if path == "" {
		return nil
	}
	return writeAtomicJSON(path, metadata)
}
