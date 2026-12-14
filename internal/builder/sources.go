package builder

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/recipe"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/tree"
	"github.com/quasidock/quasidock/internal/zipfile"
)

func applyRecipeImageContexts(r *recipe.Recipe, contexts map[string]dockerfile.NamedContext) error {
	if len(contexts) == 0 {
		return nil
	}
	units, err := r.ReachableBuilds()
	if err != nil {
		return err
	}
	scopes := [][]recipe.Stage{r.Stages}
	for _, unit := range units {
		scopes = append(scopes, unit.Stages)
	}
	for _, stages := range scopes {
		for _, stage := range stages {
			for i := range stage.Sources {
				source := &stage.Sources[i]
				ctx, ok := contexts[source.ImageContext]
				if source.ImageContext == "" || !ok {
					continue
				}
				if ctx.Kind != dockerfile.ContextKindImage {
					return fmt.Errorf("stage %s: image context %q requires an image reference", stage.Name, source.ImageContext)
				}
				source.Image = &ctx.Value
			}
		}
	}
	return nil
}

type Sources struct {
	prefix               string
	allowUnresolvedLinks bool
	outputs              map[string]*tree.Tree
	ctx                  *context.Context
	fetcher              *Fetcher
	projects             *Snapshots
	openFiles            []*os.File
	releases             []func()
	hashes               []string
	images               []string
}

func NewSources(ctx *context.Context, baseDir, appID string, projects *Snapshots, mirrors ...string) *Sources {
	s := &Sources{
		ctx:      ctx,
		fetcher:  NewFetcher(ctx, baseDir, appID, mirrors...),
		projects: projects,
	}
	if projects != nil {
		s.outputs = projects.outputs
	}
	return s
}

func (s *Sources) Close() {
	for i := len(s.releases) - 1; i >= 0; i-- {
		s.releases[i]()
	}
	s.releases = nil
	for _, f := range s.openFiles {
		_ = f.Close()
	}
	s.openFiles = nil
}

func (s *Sources) Add(t *tree.Tree, m recipe.Stage, recipePath string) error {
	for i, src := range m.Sources {
		copied := tree.New()
		if err := s.addSource(copied, t, m, i, src, recipePath); err != nil {
			return err
		}
		if src.Build == nil && s.projects != nil {
			if err := copied.CheckExecutableCollisions(s.projects.executables, nil); err != nil {
				return fmt.Errorf("stage %s: %w", m.Name, err)
			}
		}
		if err := t.AddTree(copied, ""); err != nil {
			return fmt.Errorf("stage %s: %w", m.Name, err)
		}
	}
	return nil
}

func (s *Sources) addSource(t, current *tree.Tree, m recipe.Stage, i int, src recipe.Source, recipePath string) error {
	dest := "."
	if src.Dest != nil {
		dest = *src.Dest
	}
	normDest := tree.NormalizePath(dest)
	if src.Build != nil {
		output := s.outputs[strings.ToLower(src.Build.Name)]
		if output == nil {
			return fmt.Errorf("stage %s: build %s has no completed output", m.Name, src.Build.Name)
		}
		copied, mapped, err := output.CopyExecutables(src.Build.Paths, dest, s.destinationIsDirectory(current, dest), s.projects.outputExecutables[strings.ToLower(src.Build.Name)])
		if err != nil {
			return fmt.Errorf("stage %s: copying build %s output: %w", m.Name, src.Build.Name, err)
		}
		if err := copied.CheckExecutableCollisions(s.projects.executables, mapped); err != nil {
			return fmt.Errorf("stage %s: %w", m.Name, err)
		}
		if err := t.AddTree(copied, ""); err != nil {
			return fmt.Errorf("stage %s: copying build %s output: %w", m.Name, src.Build.Name, err)
		}
		return nil
	}

	if s.projects != nil {
		if snap := s.projects.Get(m.Name, i); snap != nil {
			s.hashes = append(s.hashes, snap.Hash)
			if src.Context != nil {
				directory := s.destinationIsDirectory(current, dest)
				copied, err := snap.Context.Copy(src.Context.Paths, dest, directory)
				if err != nil {
					return fmt.Errorf("stage %s: %w", m.Name, err)
				}
				if err := t.AddTree(copied, ""); err != nil {
					return err
				}
				return nil
			}
			if err := t.AddTree(snap.Tree, normDest); err != nil {
				return fmt.Errorf("%s: %s is a file in one source and a directory in another: %w", recipePath, t.Conflict(), err)
			}
			return nil
		}
	}

	if src.Image != nil {
		dep, err := ResolveDependency(s.ctx, recipePath, DependencySource, m.Name, *src.Image)
		if err != nil {
			return err
		}
		s.images = append(s.images, dep.ManifestDigest)
		dirs, locks, err := s.ctx.Store.UseLayers([]oci.Descriptor{dep.Layer()})
		if err != nil {
			return err
		}
		s.releases = append(s.releases, func() {
			for _, lock := range locks {
				lock.Release()
			}
		})
		if len(src.ImagePaths) > 0 {
			imgTree := tree.New()
			if err := imgTree.AddDirFiles(dirs[0], ""); err != nil {
				return fmt.Errorf("%s: reading image %s: %w", recipePath, *src.Image, err)
			}
			if dep.Config.Rootfs == oci.RootfsMSYS2 && dep.Config.DataLayer != "" {
				dataDesc := oci.DataDescriptor(&dep.Manifest, &dep.Config)
				dataDirs, dataLocks, err := s.ctx.Store.UseLayers([]oci.Descriptor{dataDesc})
				if err != nil {
					return err
				}
				s.releases = append(s.releases, func() {
					for _, lock := range dataLocks {
						lock.Release()
					}
				})
				for _, sub := range []string{"etc", "var"} {
					srcSub := filepath.Join(dataDirs[0], "posix", sub)
					if store.Exists(srcSub) {
						if err := imgTree.AddDirFiles(srcSub, sub); err != nil {
							return fmt.Errorf("%s: reading image %s %s: %w", recipePath, *src.Image, sub, err)
						}
					}
				}
			}
			copied, err := imgTree.Copy(src.ImagePaths, dest, s.destinationIsDirectory(current, dest))
			if err != nil {
				return fmt.Errorf("stage %s: copying from image %s: %w", m.Name, *src.Image, err)
			}
			if err := t.AddTree(copied, ""); err != nil {
				return fmt.Errorf("%s: %s is a file in one source and a directory in another: %w", recipePath, t.Conflict(), err)
			}
			return nil
		}
		if err := t.AddDirFiles(dirs[0], normDest); err != nil {
			return fmt.Errorf("%s: %s is a file in one source and a directory in another: %w", recipePath, t.Conflict(), err)
		}
		// When copying from a built rootfs image, also bring along its etc/ and var/
		// seed from DataLayer so derived rootfs images inherit /etc and /var.
		if dep.Config.Rootfs == oci.RootfsMSYS2 && dep.Config.DataLayer != "" {
			dataDesc := oci.DataDescriptor(&dep.Manifest, &dep.Config)
			dataDirs, dataLocks, err := s.ctx.Store.UseLayers([]oci.Descriptor{dataDesc})
			if err != nil {
				return err
			}
			s.releases = append(s.releases, func() {
				for _, lock := range dataLocks {
					lock.Release()
				}
			})
			for _, sub := range []string{"etc", "var"} {
				srcSub := filepath.Join(dataDirs[0], "posix", sub)
				if store.Exists(srcSub) {
					dstSub := sub
					if normDest != "" {
						dstSub = normDest + "/" + sub
					}
					if err := t.AddDirFiles(srcSub, dstSub); err != nil {
						return fmt.Errorf("%s: %s is a file in one source and a directory in another: %w", recipePath, t.Conflict(), err)
					}
				}
			}
		}
		return nil
	}

	start := s.ctx.Now()
	file, err := s.fetcher.Fetch(src)
	if err != nil {
		return err
	}
	hash := ""
	if src.Sha256 != nil {
		hash = *src.Sha256
	} else {
		h, err := store.Sha256File(file)
		if err != nil {
			return err
		}
		hash = h.Hex
	}
	s.hashes = append(s.hashes, hash)
	s.ctx.Timed(start, "fetch %s", src.FileName())

	start = s.ctx.Now()
	kind := src.SourceKind()
	switch kind {
	case recipe.KindFile:
		stat, err := os.Stat(file)
		if err != nil {
			return fmt.Errorf("module %s: reading %s: %w", m.Name, src.FileName(), err)
		}
		targetName := src.FileName()
		if src.Dest != nil {
			targetName = *src.Dest
		}
		targetNorm := tree.NormalizePath(targetName)
		if err := t.AddFile(targetNorm, tree.Content{
			Kind:     tree.ContentFile,
			FilePath: file,
			FileSize: stat.Size(),
		}); err != nil {
			return fmt.Errorf("%s: %s is a file in one source and a directory in another: %w", recipePath, t.Conflict(), err)
		}

	case recipe.KindZip:
		f, err := os.Open(file)
		if err != nil {
			return fmt.Errorf("module %s: reading %s: %w", m.Name, src.FileName(), err)
		}
		s.openFiles = append(s.openFiles, f)
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		entries, err := zipfile.List(f, fi.Size())
		if err != nil {
			return fmt.Errorf("module %s: reading %s: %w", m.Name, src.FileName(), err)
		}
		if err := t.AddZipEntries(entries, normDest, int(src.Strip)); err != nil {
			return fmt.Errorf("%s: %s is a file in one source and a directory in another: %w", recipePath, t.Conflict(), err)
		}

	case recipe.KindTar, recipe.KindTarGz, recipe.KindTarXz, recipe.KindTarZst:
		plainTarPath, err := s.plainTar(file, kind, hash)
		if err != nil {
			return fmt.Errorf("module %s: reading %s: %w", m.Name, src.FileName(), err)
		}
		f, err := os.Open(plainTarPath)
		if err != nil {
			return fmt.Errorf("module %s: reading %s: %w", m.Name, src.FileName(), err)
		}
		s.openFiles = append(s.openFiles, f)
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		var entries []tree.TarEntry
		var unresolved []tree.TarLink
		if s.allowUnresolvedLinks {
			entries, unresolved, err = tree.ListTarAllowUnresolved(f, fi.Size())
		} else {
			entries, err = tree.ListTar(f, fi.Size())
		}
		if err != nil {
			return fmt.Errorf("module %s: reading %s: %w", m.Name, src.FileName(), err)
		}
		if err := t.AddTarEntries(f, entries, normDest, int(src.Strip)); err != nil {
			return fmt.Errorf("%s: %s is a file in one source and a directory in another: %w", recipePath, t.Conflict(), err)
		}
		if len(unresolved) > 0 {
			t.AddTarLinks(unresolved, normDest, int(src.Strip))
		}
	}
	s.ctx.Timed(start, "index %s", src.FileName())

	return nil
}

func (s *Sources) destinationIsDirectory(t *tree.Tree, dest string) bool {
	if dest == "." || dest == "./" || strings.HasSuffix(dest, "/") {
		return true
	}
	if s.prefix != "" {
		info, err := os.Stat(filepath.Join(s.prefix, filepath.FromSlash(dest)))
		if err == nil && info.IsDir() {
			return true
		}
	}
	for _, node := range t.Sorted() {
		if strings.EqualFold(node.Path, dest) && node.Content.Kind == tree.ContentDir {
			return true
		}
	}
	return false
}

var untarFlights singleFlight

func (s *Sources) plainTar(file string, kind recipe.Kind, hash string) (string, error) {
	if kind == recipe.KindTar {
		return file, nil
	}
	dest := s.ctx.Store.Path("cache", "downloads", hash+".tar")
	if store.Exists(dest) {
		return dest, nil
	}
	return untarFlights.Do(strings.ToLower(dest), func() (string, error) {
		if store.Exists(dest) {
			return dest, nil
		}
		tmp := s.ctx.Store.TmpPath("untar")
		defer func() { _ = os.Remove(tmp) }()

		var err error
		switch kind {
		case recipe.KindTarGz:
			err = format.Inflate(file, tmp)
		case recipe.KindTarXz:
			err = inflateXZ(file, tmp)
		case recipe.KindTarZst:
			err = inflateZst(file, tmp)
		default:
			return "", fmt.Errorf("unsupported tar compression: %s", kind)
		}
		if err != nil {
			return "", err
		}
		_ = os.MkdirAll(filepath.Dir(dest), 0755)
		if _, err := store.RenameOrExistsRetrying(tmp, dest, 60_000); err != nil {
			return "", err
		}
		return dest, nil
	})
}

func inflateXZ(file, dest string) error {
	in, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	reader, err := xz.NewReader(in)
	if err != nil {
		return err
	}
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, reader)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func inflateZst(file, dest string) error {
	in, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	reader, err := zstd.NewReader(in)
	if err != nil {
		return err
	}
	defer reader.Close()
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, reader)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
