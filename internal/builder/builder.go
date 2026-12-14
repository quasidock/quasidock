package builder

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/quasidock/quasidock/internal/buildcontext"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerfile"
	"github.com/quasidock/quasidock/internal/environment"
	"github.com/quasidock/quasidock/internal/format"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/process"
	"github.com/quasidock/quasidock/internal/recipe"
	"github.com/quasidock/quasidock/internal/registry"
	"github.com/quasidock/quasidock/internal/remote"
	"github.com/quasidock/quasidock/internal/roots"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/tree"
)

// ExternalCacheLookup resolves a pre-built image from external Buildx cache
// sources using a portable build input digest.
type ExternalCacheLookup func(portableKey string) (*oci.Image, error)

type Options struct {
	KeepBuildDir      bool
	Rebuild           bool
	Clean             bool
	Tags              []string
	ContextDir        string
	DockerfileContent []byte
	BuildArgs         map[string]string
	BuildContexts     map[string]dockerfile.NamedContext
	Target            string
	ImageID           string
	Labels            map[string]string
	Annotations       map[string]string
	Secrets           map[string][]byte
	SecretLookup      func(id string) ([]byte, bool, error)
	Pull              bool
	ArtifactOnly      bool
	ExternalCache     ExternalCacheLookup
}

// BuildResult holds the output of BuildDetailed, including optional materialized
// artifact trees for --output type=local|tar builds.
type BuildResult struct {
	Image         *oci.Image
	AppTree       *tree.Tree
	PortableKey   string
	CacheHit      bool
	ExternalCache bool
	cleanup       func()
}

// Close releases any temporary files retained for ArtifactOnly builds.
func (r *BuildResult) Close() {
	if r != nil && r.cleanup != nil {
		r.cleanup()
		r.cleanup = nil
	}
}

const sourceDateEpoch = "315532800"

func RecipePath(ctx *context.Context, arg string) (string, error) {
	if arg != "" {
		stat, err := os.Stat(arg)
		if err == nil && !stat.IsDir() {
			return arg, nil
		}
	}
	dir := arg
	if dir == "" {
		dir = "."
	}
	manifest := filepath.Join(dir, ManifestName)
	if store.Exists(manifest) {
		return manifest, nil
	}
	dockerfilePath := filepath.Join(dir, "Dockerfile")
	if store.Exists(dockerfilePath) {
		return dockerfilePath, nil
	}
	shown, err := filepath.Abs(dir)
	if err != nil {
		shown = dir
	}
	return "", fmt.Errorf("%s has no %s or Dockerfile; give a recipe, a Dockerfile, or a project directory with one", shown, ManifestName)
}

func Build(ctx *context.Context, recipePath string, opts Options) (*oci.Image, error) {
	res, err := BuildDetailed(ctx, recipePath, opts)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	return res.Image, nil
}

// BuildDetailed executes a recipe or Dockerfile build, returning either a built
// OCI image (with optional local/external cache hits) or an artifact tree when
// opts.ArtifactOnly is true.
func BuildDetailed(ctx *context.Context, recipePath string, opts Options) (*BuildResult, error) {
	envReg := ""
	if ctx != nil && ctx.Env != nil {
		envReg = ctx.Env["QUASIDOCK_REGISTRY"]
	}
	extraTags, err := validateBuildTags(envReg, opts.Tags)
	if err != nil {
		return nil, err
	}
	var bytesRead []byte
	isDockerfile := false
	if opts.DockerfileContent != nil {
		bytesRead = opts.DockerfileContent
		isDockerfile = true
	} else {
		bytesRead, err = os.ReadFile(recipePath)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", recipePath, err)
		}
		isDockerfile = IsDockerfile(recipePath)
	}
	var r *recipe.Recipe
	hashBytes := bytesRead
	if isDockerfile {
		r, err = compileDockerfileForBuild(ctx, recipePath, bytesRead, opts)
		if err != nil {
			return nil, err
		}
		if encoded, encErr := json.Marshal(r); encErr == nil {
			hashBytes = append(append([]byte(nil), bytesRead...), encoded...)
		}
	} else {
		if opts.ArtifactOnly {
			r, err = recipe.ParseArtifact(recipePath, bytesRead)
		} else {
			r, err = recipe.Parse(recipePath, bytesRead)
		}
		if err != nil {
			return nil, err
		}
		if err := applyRecipeImageContexts(r, opts.BuildContexts); err != nil {
			return nil, fmt.Errorf("%s: %w", recipePath, err)
		}
	}
	var streamLookup recipe.StreamLookup
	if !isDockerfile {
		streamLookup, err = recipe.FindStreamTags(recipePath, r.ID, r.Version)
		if err != nil {
			return nil, err
		}
	}
	source, err := filepath.Abs(recipePath)
	if err != nil {
		source = recipePath
	}

	projects, err := TakeSnapshots(ctx, r, recipePath)
	if err != nil {
		return nil, err
	}

	var inputs *string
	portableKey := ""
	if len(r.Host) == 0 {
		h, err := inputHashWithMetadata(ctx, r, hashBytes, recipePath, projects, true, opts.Labels, opts.Annotations, true)
		if err != nil {
			return nil, err
		}
		inputs = &h
		pk, err := inputHashWithMetadata(ctx, r, hashBytes, recipePath, projects, true, opts.Labels, opts.Annotations, false)
		if err != nil {
			return nil, err
		}
		portableKey = pk
	}

	var work *Work
	if len(r.Host) == 0 && wantedWork(r, projects) {
		w, err := initWork(ctx, r, hashBytes, recipePath, source, projects)
		if err != nil {
			return nil, err
		}
		work = w
	}
	if opts.Clean && work != nil {
		if err := work.drop(); err != nil {
			return nil, err
		}
	}

	if opts.ArtifactOnly {
		return buildArtifact(ctx, r, recipePath, source, projects, work, opts, portableKey)
	}

	if inputs != nil && !opts.Rebuild && !opts.Clean && !opts.KeepBuildDir {
		if digest, err := ctx.Store.ReadBuildCache(*inputs); err == nil && digest != "" {
			if loaded, err := ctx.Store.ReadCompleteImage(digest); err == nil && loaded != nil {
				if err := projects.recheckGraph(ctx); err != nil {
					return nil, err
				}
				if ctx.Verbose {
					ctx.Note("%s %s: built before from the same inputs (%s); --rebuild builds it again", r.ID, r.Version, oci.ShortDigest(digest))
				}
				img := &oci.Image{
					ManifestDigest: digest,
					Manifest:       loaded.Manifest,
					Config:         loaded.Config,
					Source:         source,
				}
				attachLocalTags(img, streamLookup, extraTags)
				return &BuildResult{
					Image:       img,
					PortableKey: portableKey,
					CacheHit:    true,
				}, nil
			}
		}
		if opts.ExternalCache != nil && portableKey != "" {
			cachedImg, cacheErr := opts.ExternalCache(portableKey)
			if cacheErr != nil {
				ctx.Note("warning: external cache lookup failed: %v", cacheErr)
			} else if cachedImg != nil {
				if loaded, err := ctx.Store.ReadCompleteImage(cachedImg.ManifestDigest); err == nil && loaded != nil {
					if err := projects.recheckGraph(ctx); err != nil {
						return nil, err
					}
					_ = ctx.Store.WriteBuildCache(*inputs, cachedImg.ManifestDigest)
					img := &oci.Image{
						ManifestDigest: cachedImg.ManifestDigest,
						Manifest:       loaded.Manifest,
						Config:         loaded.Config,
						Source:         source,
					}
					attachLocalTags(img, streamLookup, extraTags)
					ctx.Note("cached %s %s from external cache (%s)", r.ID, r.Version, oci.ShortDigest(cachedImg.ManifestDigest))
					return &BuildResult{
						Image:         img,
						PortableKey:   portableKey,
						CacheHit:      true,
						ExternalCache: true,
					}, nil
				}
			}
		}
	}

	start := ctx.Now()
	img, err := buildImage(ctx, r, recipePath, source, projects, work, opts)
	if err != nil {
		return nil, err
	}
	if r.HasBuildCommands() {
		ctx.Note("built %s %s in %s", r.ID, r.Version, ctx.Since(start))
	}
	if inputs != nil {
		_ = ctx.Store.WriteBuildCache(*inputs, img.ManifestDigest)
	}
	attachLocalTags(img, streamLookup, extraTags)
	return &BuildResult{
		Image:       img,
		PortableKey: portableKey,
	}, nil
}

func validateBuildTags(envRegistry string, tags []string) ([]string, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		if oci.DigestHex(raw) != "" {
			return nil, fmt.Errorf("invalid build tag %q: tag must be a name:tag reference, not a manifest digest", raw)
		}
		full, err := store.ImageName(envRegistry, raw)
		if err != nil {
			return nil, fmt.Errorf("invalid build tag %q: %w", raw, err)
		}
		parsed, err := registry.ParseReference(full)
		if err != nil || parsed.Digest != "" {
			return nil, fmt.Errorf("invalid build tag %q: tag must be a name:tag reference, not a digest", raw)
		}
		out = append(out, raw)
	}
	return out, nil
}

func attachLocalTags(img *oci.Image, lookup recipe.StreamLookup, extraTags []string) {
	if lookup.Found {
		img.AliasTags = append([]string(nil), lookup.AliasTags...)
		img.KeepExistingDefault = !lookup.IsDefault
	}
	if len(extraTags) > 0 {
		img.ExtraTags = append([]string(nil), extraTags...)
	}
}

func inputHash(ctx *context.Context, r *recipe.Recipe, bytesRead []byte, recipePath string, projects *Snapshots, withProjects bool) (string, error) {
	return inputHashWithMetadata(ctx, r, bytesRead, recipePath, projects, withProjects, nil, nil, true)
}

var (
	selfExeOnce sync.Once
	selfExeHex  string
)

func cachedSelfExeHash() string {
	selfExeOnce.Do(func() {
		selfExe, err := os.Executable()
		if err == nil {
			if fh, err := store.Sha256File(selfExe); err == nil {
				selfExeHex = fh.Hex
			}
		}
	})
	return selfExeHex
}

func inputHashWithMetadata(ctx *context.Context, r *recipe.Recipe, bytesRead []byte, recipePath string, projects *Snapshots, withProjects bool, labels, annotations map[string]string, includeSelfExe bool) (string, error) {
	h := sha256.New()
	switch {
	case !includeSelfExe && withProjects:
		h.Write([]byte("quasidock portable build cache v1\n"))
	case withProjects:
		h.Write([]byte("quasidock build inputs\n"))
	default:
		h.Write([]byte("quasidock work inputs\n"))
	}

	if includeSelfExe {
		if exeHex := cachedSelfExeHash(); exeHex != "" {
			h.Write([]byte(exeHex))
		}
	}
	h.Write(bytesRead)
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		fmt.Fprintf(h, "\nlabel:%s=%s", k, labels[k])
	}
	for _, k := range slices.Sorted(maps.Keys(annotations)) {
		fmt.Fprintf(h, "\nannotation:%s=%s", k, annotations[k])
	}

	scopes := []struct {
		r        *recipe.Recipe
		projects *Snapshots
	}{{r, projects}}
	if len(r.Builds) > 0 {
		order, err := r.ReachableBuilds()
		if err != nil {
			return "", err
		}
		for _, unit := range order {
			scopes = append(scopes, struct {
				r        *recipe.Recipe
				projects *Snapshots
			}{unitRecipe(r, unit), projects.units[strings.ToLower(unit.Name)]})
		}
	}
	for _, scope := range scopes {
		baseDir := filepath.Dir(recipePath)
		if baseDir == "" {
			baseDir = "."
		}
		for _, m := range scope.r.Stages {
			for i, src := range m.Sources {
				if src.ImageContext != "" {
					fmt.Fprintf(h, "\nimage context %q: %q", src.ImageContext, *src.Image)
				}
				if src.Context != nil {
					snap := scope.projects.Get(m.Name, i)
					if snap == nil {
						return "", fmt.Errorf("stage %s: missing context snapshot", m.Name)
					}
					h.Write([]byte(snap.Hash))
					continue
				}
				if src.Path == nil {
					continue
				}
				p := *src.Path
				if snap := scope.projects.Get(m.Name, i); snap != nil {
					if withProjects {
						h.Write([]byte(snap.Hash))
					}
					continue
				}
				full := p
				if !filepath.IsAbs(p) {
					full = filepath.Join(baseDir, p)
				}
				fh, err := store.Sha256File(full)
				if err != nil {
					return "", fmt.Errorf("stage %s: reading %s: %w", m.Name, full, err)
				}
				h.Write([]byte(fh.Hex))
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type Tool struct {
	Image    string
	ID       string
	Version  string
	What     string
	Dir      string
	Path     []string
	Env      map[string]string
	Runtimes []oci.DirPlaceholder
	Brings   int
}

func (t Tool) Placeholders(rootsFile string) oci.Placeholders {
	cachePath := ""
	if oci.UsesCache(t.Path, t.Env) {
		cachePath = fmt.Sprintf("%s\\cache\\%s", DriveLetter, t.ID)
	}
	return oci.Placeholders{
		App:      t.Dir,
		Data:     DriveLetter + `\data`,
		Cache:    cachePath,
		Roots:    rootsFile,
		Runtimes: t.Runtimes,
	}
}

type Tools struct {
	recipePath string
	list       []Tool
}

func (ts *Tools) Add(t Tool) (*int, error) {
	for _, other := range ts.list {
		if other.Image == t.Image {
			return nil, nil
		}
		if strings.EqualFold(other.ID, t.ID) {
			return nil, fmt.Errorf("%s: %s is %s %s (%s), and %s is %s %s (%s); a build can't use two versions of %s",
				ts.recipePath, other.What, other.ID, other.Version, oci.ShortDigest(other.Image),
				t.What, t.ID, t.Version, oci.ShortDigest(t.Image), t.ID)
		}
	}
	ts.list = append(ts.list, t)
	idx := len(ts.list) - 1
	return &idx, nil
}

func buildArtifact(ctx *context.Context, r *recipe.Recipe, recipePath, source string, projects *Snapshots, work *Work, opts Options, portableKey string) (*BuildResult, error) {
	units, err := executeBuildUnits(ctx, r, recipePath, source, projects, opts)
	if err != nil {
		return nil, err
	}
	defer units.close()
	result, err := executeScope(ctx, r, recipePath, projects, work, opts)
	if err != nil {
		return nil, err
	}
	defer result.close(ctx, opts.KeepBuildDir)
	if err := projects.recheckGraph(ctx); err != nil {
		return nil, err
	}
	tmpOut, err := ctx.Store.MakeTmpDir("artifact-output")
	if err != nil {
		return nil, err
	}
	materialized, err := captureUnitOutput(result.tree, tmpOut)
	if err != nil {
		_ = os.RemoveAll(tmpOut)
		return nil, err
	}
	return &BuildResult{
		AppTree:     materialized,
		PortableKey: portableKey,
		cleanup:     func() { _ = os.RemoveAll(tmpOut) },
	}, nil
}

func buildImage(ctx *context.Context, r *recipe.Recipe, recipePath, source string, projects *Snapshots, work *Work, opts Options) (*oci.Image, error) {
	units, err := executeBuildUnits(ctx, r, recipePath, source, projects, opts)
	if err != nil {
		return nil, err
	}
	defer units.close()
	result, err := executeScope(ctx, r, recipePath, projects, work, opts)
	if err != nil {
		return nil, err
	}
	defer result.close(ctx, opts.KeepBuildDir)
	if err := projects.recheckGraph(ctx); err != nil {
		return nil, err
	}
	appTree, from, layers := result.tree, result.from, result.layers
	runtimeDirsList, buildInfo := result.runtimes, result.info
	building := r.HasBuildCommands()
	mergeUnitBuildInfo(buildInfo, units.info)

	config, err := r.AppConfig(from, buildInfo)
	if err != nil {
		return nil, err
	}
	if len(opts.Labels) > 0 {
		if config.Labels == nil {
			config.Labels = make(map[string]string, len(opts.Labels))
		}
		for k, v := range opts.Labels {
			config.Labels[k] = v
		}
		if config.Rootfs == "" && config.FormatVersion < 4 {
			config.FormatVersion = 4
		}
	}
	var dataTree *tree.Tree
	if config.Rootfs == oci.RootfsMSYS2 {
		dt, dataDesc, err := prepareMSYS2DataLayer(ctx, recipePath, appTree)
		if err != nil {
			return nil, err
		}
		dataTree = dt
		config.DataLayer = dataDesc.Digest
		layers = append(layers, dataDesc)
	}

	if err := oci.ValidateConfig(recipePath, config); err != nil {
		return nil, err
	}
	if config.Rootfs == oci.RootfsMSYS2 {
		if err := checkMSYS2Workdir(recipePath, appTree, dataTree, config.Workdir); err != nil {
			return nil, err
		}
	} else if config.Workdir != "" && config.Workdir != "." {
		found := false
		for _, node := range appTree.Sorted() {
			if node.Content.Kind == tree.ContentDir && strings.EqualFold(node.Path, config.Workdir) {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%s: workdir %q is not a directory in the app", recipePath, config.Workdir)
		}
	}

	placeholders := oci.Placeholders{
		App:      "",
		Data:     "",
		Runtimes: runtimeDirsList,
	}
	if config.Rootfs == oci.RootfsMSYS2 {
		defaultCmd := ""
		if len(config.Entrypoint) > 0 {
			defaultCmd = config.Entrypoint[0]
		} else if len(config.Cmd) > 0 {
			defaultCmd = config.Cmd[0]
		}
		if err := checkMSYS2Command(appTree, dataTree, placeholders, config.Path, "entrypoint runs", defaultCmd); err != nil {
			return nil, err
		}
	} else if err := checkCommand(ctx, appTree, placeholders, "entrypoint runs", config.Entrypoint[0]); err != nil {
		return nil, err
	}
	for _, s := range config.Permissions.Services {
		if s.Command != "" {
			if config.Rootfs == oci.RootfsMSYS2 {
				if err := checkMSYS2Command(appTree, dataTree, placeholders, config.Path, fmt.Sprintf("service %s runs", s.Name), s.Command); err != nil {
					return nil, err
				}
			} else if err := checkCommand(ctx, appTree, placeholders, fmt.Sprintf("service %s runs", s.Name), s.Command); err != nil {
				return nil, err
			}
		}
	}

	start := ctx.Now()
	var prefetch []string
	for _, p := range r.Prefetch {
		if actual, ok := appTree.FilePath(p); ok {
			prefetch = append(prefetch, actual)
		} else {
			ctx.Note("warning: prefetch %q isn't a file of the app's; it's left out", p)
		}
	}

	layerTmp := ctx.Store.TmpPath("layer")
	defer func() { _ = os.Remove(layerTmp) }()
	layerTarTmp := ctx.Store.TmpPath("layer-tar")
	defer func() { _ = os.Remove(layerTarTmp) }()

	layerBlob, err := format.WriteLayer(layerTmp, layerTarTmp, r.Layer.Format(), appTree.WriteTar, prefetch)
	if err != nil {
		return nil, fmt.Errorf("writing layer: %w", err)
	}
	ctx.Timed(start, "write layer (%d entries)", len(appTree.Sorted()))

	if !building {
		if err := projects.recheckGraph(ctx); err != nil {
			return nil, err
		}
	}

	hHex := oci.DigestHex(layerBlob.Digest)
	desc, err := ctx.Store.PutBlobFile(layerBlob.Path, store.FileHash{Hex: hHex, Size: layerBlob.Size}, layerBlob.MediaType)
	if err != nil {
		return nil, err
	}
	layers = append(layers, layerBlob.Descriptor(desc))

	configJSON, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	configType := oci.MediaTypeConfig
	if config.Rootfs != "" {
		configType = oci.MediaTypeConfigV5
	} else if len(config.Labels) > 0 || config.DataLayer != "" || len(config.UnsetEnv) > 0 {
		configType = oci.MediaTypeConfigV4
	} else if config.Workdir != "" {
		configType = oci.MediaTypeConfigV3
	}
	cfgDesc, err := ctx.Store.PutBlob(configJSON, configType)
	if err != nil {
		return nil, err
	}

	annotations := map[string]string{
		"org.opencontainers.image.title":   r.ID,
		"org.opencontainers.image.version": r.Version,
	}
	if r.Summary != nil {
		annotations["org.opencontainers.image.description"] = *r.Summary
	}
	if r.License != nil {
		annotations["org.opencontainers.image.licenses"] = *r.License
	}
	if r.Homepage != nil {
		annotations["org.opencontainers.image.url"] = *r.Homepage
	}
	for k, v := range opts.Annotations {
		annotations[k] = v
	}

	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        layers,
		Annotations:   annotations,
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	manifestDesc, err := ctx.Store.PutBlob(manifestJSON, oci.MediaTypeManifest)
	if err != nil {
		return nil, err
	}

	return &oci.Image{
		ManifestDigest: manifestDesc.Digest,
		Manifest:       manifest,
		Config:         *config,
		Source:         source,
	}, nil
}

func checkCommand(ctx *context.Context, appTree *tree.Tree, placeholders oci.Placeholders, what, command string) error {
	if strings.HasPrefix(command, "${app}") {
		sub := command[len("${app}"):]
		sub = strings.TrimPrefix(sub, `\`)
		sub = strings.TrimPrefix(sub, `/`)
		if appTree.IsFile(sub) {
			return nil
		}
	} else if oci.IsPlaceholderPath(command) {
		expanded := placeholders.Expand(command)
		if store.Exists(expanded) {
			return nil
		}
		return fmt.Errorf("%s %q, which is not a file in that runtime", what, command)
	} else if appTree.IsFile(command) {
		return nil
	}
	return fmt.Errorf("%s %q, which is not a file in the app tree the stages produce", what, command)
}

func runtimeDirs(c oci.AppConfig, dirs []string) []oci.DirPlaceholder {
	return oci.RuntimeDirectories(c.From, dirs)
}

type BuildRoot struct {
	path          string
	drive         *Drive
	driveReleased bool
	id            string
	profile       environment.Profile
	pathDirs      []string
	toolVars      []environment.Var
	msvc          *MSVCToolchain
	caches        []string
	secrets       map[string][]byte
	secretLookup  func(id string) ([]byte, bool, error)
	work          *Work
}

func initBuildRoot(ctx *context.Context, r *recipe.Recipe, tools []Tool, secrets map[string][]byte, secretLookup func(id string) ([]byte, bool, error)) (*BuildRoot, error) {
	path, err := ctx.Store.MakeTmpDir(DirPrefix[:len(DirPrefix)-1])
	if err != nil {
		return nil, err
	}

	for _, sub := range []string{"src", "prefix", "cache"} {
		if err := os.MkdirAll(filepath.Join(path, sub), 0755); err != nil {
			_ = os.RemoveAll(path)
			return nil, err
		}
	}
	if err := makeScratchDirs(path, false); err != nil {
		_ = os.RemoveAll(path)
		return nil, err
	}

	profile := environment.NewProfile(DriveLetter + `\`)

	var pathDirs []string
	rootsFile := ""
	for _, t := range tools {
		if oci.UsesRoots(t.Env, nil) {
			rf, err := roots.File(ctx.Store)
			if err == nil {
				rootsFile = rf
				break
			}
		}
	}

	toolVars, err := computeToolVars(tools, rootsFile)
	if err != nil {
		_ = os.RemoveAll(path)
		return nil, err
	}

	var caches []string
	for _, t := range tools {
		p := t.Placeholders(rootsFile)
		if p.Cache != "" && !containsFold(caches, t.ID) {
			caches = append(caches, t.ID)
		}
		pDirs, err := environment.PathDirs(p, t.Path)
		if err == nil {
			pathDirs = append(pathDirs, pDirs...)
		}
	}

	pathDirs = append([]string{DriveLetter + `\prefix\bin`}, pathDirs...)

	setSearchPaths(&toolVars, tools)

	var msvc *MSVCToolchain
	if len(r.Host) > 0 {
		tc, err := FindMSVC(ctx, path)
		if err != nil {
			_ = os.RemoveAll(path)
			return nil, err
		}
		msvc = tc
		pathDirs = append(pathDirs, tc.Path...)
		for _, v := range tc.Vars {
			environment.Set(&toolVars, v.Name, v.Value)
		}
	}

	drv, err := AcquireDrive(ctx, path)
	if err != nil {
		_ = os.RemoveAll(path)
		return nil, err
	}

	clonedSecrets := maps.Clone(secrets)
	if clonedSecrets == nil && secretLookup != nil {
		clonedSecrets = map[string][]byte{}
	}
	br := &BuildRoot{
		path:         path,
		drive:        drv,
		id:           r.ID,
		profile:      profile,
		pathDirs:     pathDirs,
		toolVars:     toolVars,
		msvc:         msvc,
		caches:       caches,
		secrets:      clonedSecrets,
		secretLookup: secretLookup,
	}

	for _, cid := range caches {
		br.takeCache(ctx, cid)
	}

	return br, nil
}

func computeToolVars(tools []Tool, rootsFile string) ([]environment.Var, error) {
	var vars []environment.Var
	i := 0
	for i < len(tools) {
		t := tools[i]
		for _, rt := range tools[i+1 : i+1+t.Brings] {
			if err := environment.Expand(&vars, rt.Placeholders(rootsFile), rt.Env); err != nil {
				return nil, err
			}
		}
		if err := environment.Expand(&vars, t.Placeholders(rootsFile), t.Env); err != nil {
			return nil, err
		}
		i += 1 + t.Brings
	}
	return vars, nil
}

func setSearchPaths(vars *[]environment.Var, tools []Tool) {
	pkgConfig := []string{DriveLetter + `\prefix\lib\pkgconfig`, DriveLetter + `\prefix\share\pkgconfig`}
	cmake := []string{DriveLetter + `\prefix`}

	for _, t := range tools {
		any := false
		for _, sub := range []string{`lib\pkgconfig`, `share\pkgconfig`} {
			dir := filepath.Join(t.Dir, sub)
			if store.Exists(dir) {
				pkgConfig = append(pkgConfig, dir)
				any = true
			}
		}
		if any {
			cmake = append(cmake, t.Dir)
		}
	}
	environment.Set(vars, "PKG_CONFIG_PATH", strings.Join(pkgConfig, ";"))
	environment.Set(vars, "CMAKE_PREFIX_PATH", strings.Join(cmake, ";"))
}

func (b *BuildRoot) takeCache(ctx *context.Context, id string) {
	kept := ctx.Store.Path("cache", "tools", id)
	here := filepath.Join(b.path, "cache", id)
	if store.Exists(kept) {
		if err := store.RenameRetrying(kept, here, 5000); err != nil && ctx.Verbose {
			ctx.Note("couldn't use %s's cache (%v); building without it", id, err)
		}
	}
	_ = os.MkdirAll(here, 0755)
}

// ReleaseBuildDrive returns persistent caches/workdirs and releases B: without
// deleting b.path, so subsequent packaging and deployment can run concurrently.
func (b *BuildRoot) ReleaseBuildDrive(ctx *context.Context, keep bool) {
	if b == nil || b.driveReleased {
		return
	}
	b.driveReleased = true
	if b.drive != nil {
		b.drive.Release()
		b.drive = nil
	}
	_ = mounts.RemoveTree(filepath.Join(b.path, "secrets"))
	for _, id := range b.caches {
		b.keepCache(ctx, id)
	}
	b.caches = nil
	if b.work != nil && !keep {
		for _, mName := range b.work.taken {
			_ = b.work.put(b.path, mName)
		}
		b.work = nil
	}
}

func (b *BuildRoot) Finish(ctx *context.Context, keep bool) {
	b.ReleaseBuildDrive(ctx, keep)
	if keep {
		ctx.Note("kept the build directory: %s", b.path)
		if b.work != nil {
			ctx.Note("its work directories stay there; the project's next build starts afresh")
		}
	} else {
		_ = mounts.RemoveTree(b.path)
	}
}

func (b *BuildRoot) keepCache(ctx *context.Context, id string) {
	here := filepath.Join(b.path, "cache", id)
	kept := ctx.Store.Path("cache", "tools", id)
	_ = os.MkdirAll(filepath.Dir(kept), 0755)
	_ = store.RenameRetrying(here, kept, 5000)
}

func (b *BuildRoot) buildStages(ctx *context.Context, sources *Sources, r *recipe.Recipe, recipePath string, vendorDigests map[string]string) (*tree.Tree, error) {
	prefix := filepath.Join(b.path, "prefix")
	for _, m := range r.Stages {
		// A POSIX vendor command needs the tools installed by earlier rootfs stages.
		if m.Vendor != nil && m.Shell == recipe.ShellMSYS2 {
			digest, err := b.vendor(ctx, m, recipePath, sources.projects, r.ID+":"+r.Version)
			if err != nil {
				return nil, err
			}
			vendorDigests[m.Name] = digest
		}
		msys2Stage := m.Shell == recipe.ShellMSYS2 || r.Rootfs == oci.RootfsMSYS2
		sources.prefix = prefix
		if len(m.Build) > 0 && !msys2Stage {
			sources.prefix = filepath.Join(b.path, "src", m.Name)
		}
		t := tree.New()
		if err := sources.Add(t, m, recipePath); err != nil {
			return nil, err
		}
		if t.HasPendingLinks() {
			if err := t.ResolveLinks(); err != nil {
				return nil, fmt.Errorf("stage %s: %w", m.Name, err)
			}
		}
		if m.Vendor == nil {
			if b.work != nil && keepsWork(m, sources.projects) {
				if err := b.work.take(ctx, b.path, t, m); err != nil {
					return nil, err
				}
			} else {
				dest := prefix
				if len(m.Build) > 0 && !msys2Stage {
					dest = filepath.Join(b.path, "src", m.Name)
				}
				if err := writeSourcesToDisk(t, dest); err != nil {
					return nil, fmt.Errorf("stage %s: unpacking sources: %w", m.Name, err)
				}
			}
			if err := sources.projects.Recheck(ctx, m.Name); err != nil {
				return nil, err
			}
		}
		if len(m.Build) > 0 {
			if err := b.runCommands(ctx, m, stepBuild, false, r.Path); err != nil {
				return nil, err
			}
		}
	}
	if r.Rootfs == oci.RootfsMSYS2 {
		if err := cleanMSYS2BuildPrefix(prefix); err != nil {
			return nil, err
		}
	}
	return buildcontext.ReadOutput(prefix)
}

func writeSourcesToDisk(t *tree.Tree, dest string) error {
	_ = os.MkdirAll(dest, 0755)
	return t.WriteFiles(dest)
}

const (
	stepBuild  = "build"
	stepVendor = "vendor"
)

// POSIX vendor commands need their source directory inside a mounted tree.
func (b *BuildRoot) vendorDir(m recipe.Stage) string {
	if m.Shell == recipe.ShellMSYS2 {
		return filepath.Join(b.path, "msys-tmp", "quasidock-vendor", m.Name)
	}
	return filepath.Join(b.path, "src", m.Name)
}

func (b *BuildRoot) vendor(ctx *context.Context, m recipe.Stage, recipePath string, projects *Snapshots, image string) (string, error) {
	v := m.Vendor
	dest := b.vendorDir(m)
	if err := unpackSources(ctx, m, recipePath, projects, dest); err != nil {
		return "", err
	}

	var cached string
	if v.Sha256 != nil {
		c := ctx.Store.Path("cache", "downloads", *v.Sha256)
		if store.Exists(c) {
			cached = c
			if ctx.Verbose {
				ctx.Note("stage %s: vendored files from the cache (sha256 %s)", m.Name, *v.Sha256)
			}
		}
	}

	if cached == "" {
		err := b.runCommands(ctx, m, stepVendor, v.Sha256 != nil, nil)
		if err == nil {
			made := filepath.Join(dest, v.Dir)
			if !store.Exists(made) {
				return "", fmt.Errorf("module %s: the vendor commands left nothing in %s", m.Name, v.Dir)
			}
			t, err := tree.FromDir(made)
			if err != nil {
				return "", err
			}
			layerTmp := ctx.Store.TmpPath("vendor-layer")
			defer func() { _ = os.Remove(layerTmp) }()
			blob, err := format.WriteLayer(layerTmp, "", format.FormatTar, t.WriteTar, nil)
			if err != nil {
				return "", err
			}
			got := oci.DigestHex(blob.Digest)
			kept := ctx.Store.Path("cache", "downloads", got)
			_ = os.MkdirAll(filepath.Dir(kept), 0755)
			_ = store.RenameRetrying(blob.Path, kept, 5000)

			if v.Sha256 == nil {
				return "", fmt.Errorf("module %s: \"vendor\" has no sha256. Pin what its commands made with:\n  \"sha256\": %q", m.Name, got)
			}
			if !strings.EqualFold(*v.Sha256, got) {
				return "", fmt.Errorf("sha256 mismatch for what module %s's vendor commands made in %s\n  expected %s\n  got      %s", m.Name, v.Dir, *v.Sha256, got)
			}
			_ = os.RemoveAll(dest)
			if err := unpackSources(ctx, m, recipePath, projects, dest); err != nil {
				return "", err
			}
			_ = makeScratchDirs(b.path, true)
			cached = kept
		} else {
			if v.Sha256 == nil {
				return "", err
			}
			ctx.Note("module %s's vendored files: its vendor commands failed; fetching sha256 %.12s", m.Name, *v.Sha256)
			var fallbackErr error
			cached, fallbackErr = remote.FetchSource(ctx.Store, ctx.Env[remote.RegistryVar], image, *v.Sha256, ctx.Verbose)
			if fallbackErr != nil {
				return "", fmt.Errorf("%w; vendor source fallback: %w", err, fallbackErr)
			}
			// A failed command can leave modified inputs behind. Restore the
			// original stage before applying the recovered vendor archive.
			rel, pathErr := filepath.Rel(b.path, dest)
			if pathErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return "", fmt.Errorf("vendor stage is outside build root: %s", dest)
			}
			if err := os.RemoveAll(dest); err != nil {
				return "", err
			}
			if err := unpackSources(ctx, m, recipePath, projects, dest); err != nil {
				return "", err
			}
			if err := makeScratchDirs(b.path, true); err != nil {
				return "", err
			}
		}
	}

	t := tree.New()
	f, err := os.Open(cached)
	if err != nil {
		return "", fmt.Errorf("module %s: reading its vendored files (%s): %w", m.Name, cached, err)
	}
	defer func() { _ = f.Close() }()
	fi, _ := f.Stat()
	entries, err := tree.ListTar(f, fi.Size())
	if err != nil {
		return "", err
	}
	if err := t.AddTarEntries(f, entries, v.Dir, 0); err != nil {
		return "", err
	}
	if err := writeSourcesToDisk(t, dest); err != nil {
		return "", err
	}
	if err := projects.Recheck(ctx, m.Name); err != nil {
		return "", err
	}
	return *v.Sha256, nil
}

func unpackSources(ctx *context.Context, m recipe.Stage, recipePath string, projects *Snapshots, dest string) error {
	sources := NewSources(ctx, filepath.Dir(recipePath), "", projects)
	defer sources.Close()
	t := tree.New()
	if err := sources.Add(t, m, recipePath); err != nil {
		return err
	}
	return writeSourcesToDisk(t, dest)
}

func makeScratchDirs(path string, fresh bool) error {
	profile := environment.NewProfile(path)
	data := filepath.Join(path, "data")
	if fresh {
		_ = os.RemoveAll(profile.Home)
		_ = os.RemoveAll(data)
	}
	for _, dir := range []string{profile.Roaming, profile.Temp, data} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	return nil
}

func (b *BuildRoot) runCommands(ctx *context.Context, m recipe.Stage, step string, warnOnly bool, recipePaths []string) error {
	systemRoot := ""
	if ctx != nil && ctx.Env != nil {
		systemRoot = ctx.Env["SystemRoot"]
	}
	if systemRoot == "" {
		systemRoot = os.Getenv("SystemRoot")
	}
	if systemRoot == "" {
		systemRoot = `C:\Windows`
	}

	if m.Shell == recipe.ShellMSYS2 {
		return b.runMSYS2Commands(ctx, m, step, warnOnly, systemRoot, recipePaths)
	}

	commands := m.Build
	if step == stepVendor && m.Vendor != nil {
		commands = m.Vendor.Commands
	}

	vars := append([]environment.Var(nil), b.toolVars...)
	environment.Set(&vars, "PREFIX", DriveLetter+`\prefix`)
	environment.Set(&vars, "SOURCE_DATE_EPOCH", sourceDateEpoch)
	environment.Set(&vars, "QUASIDOCK_BUILD", "1")
	environment.Set(&vars, "ZIG_LOCAL_CACHE_DIR", fmt.Sprintf(`%s\src\%s\.zig-cache`, DriveLetter, m.Name))
	environment.Set(&vars, "ZIG_PROGRESS", "off")

	if step == stepBuild && !m.Network {
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			environment.Set(&vars, name, "http://127.0.0.1:9")
		}
		environment.Set(&vars, "NO_PROXY", "")
	}

	if err := environment.Expand(&vars, oci.Placeholders{App: DriveLetter + `\prefix`, Data: ""}, m.Env); err != nil {
		return err
	}
	stageSecrets, err := resolveStageSecrets(m, b.secrets, b.secretLookup)
	if err != nil {
		return err
	}
	for _, sec := range stageSecrets {
		if sec.env != "" {
			environment.Set(&vars, sec.env, string(sec.data))
		}
	}
	envBuilt, err := environment.Build(ctx.Env, environment.Spec{
		ID:         b.id,
		Profile:    b.profile,
		Path:       b.pathDirs,
		SystemRoot: systemRoot,
		Vars:       vars,
	})
	if err != nil {
		return err
	}
	envBlock, err := environment.EncodeBlock(envBuilt)
	if err != nil {
		return err
	}

	sh, err := b.findShell(ctx, m, systemRoot)
	if err != nil {
		return err
	}
	cwd := fmt.Sprintf(`%s\src\%s`, DriveLetter, m.Name)
	label := ""
	if step == stepVendor {
		label = " vendor"
	}

	for n, command := range commands {
		ctx.Note("[%s%s %d/%d] %s", m.Name, label, n+1, len(commands), command)
		start := ctx.Now()
		code, err := process.Spawn(process.SpawnSpec{
			Exe:         sh.exe,
			CommandLine: sh.CommandLine(command),
			Cwd:         cwd,
			EnvBlock:    envBlock,
		})
		if err != nil {
			return err
		}
		took := ctx.Since(start)
		if took.Milliseconds() >= 1000 {
			ctx.Note("[%s%s %d/%d] took %s", m.Name, label, n+1, len(commands), took)
		}
		if code != 0 {
			if warnOnly {
				ctx.Note("warning: module %s: %s command %d exited with code %d", m.Name, step, n+1, code)
				return fmt.Errorf("command failed with code %d", code)
			}
			return fmt.Errorf("module %s: %s command %d exited with code %d:\n  %s", m.Name, step, n+1, code, command)
		}
	}
	return nil
}

type ShellKind string

const (
	ShellCmd     ShellKind = "cmd"
	ShellSh      ShellKind = "sh"
	ShellBusybox ShellKind = "busybox"
)

type Shell struct {
	exe  string
	kind ShellKind
}

func (s Shell) CommandLine(command string) string {
	switch s.kind {
	case ShellSh:
		return process.BuildCommandLine(s.exe, []string{"-c", command})
	case ShellBusybox:
		return process.BuildCommandLine(s.exe, []string{"sh", "-c", command})
	default:
		var out strings.Builder
		process.AppendQuoted(&out, s.exe)
		fmt.Fprintf(&out, ` /d /s /c "%s"`, command)
		return out.String()
	}
}

func (b *BuildRoot) findShell(ctx *context.Context, m recipe.Stage, systemRoot string) (*Shell, error) {
	if m.Shell == recipe.ShellCmd {
		return &Shell{exe: filepath.Join(systemRoot, `System32`, `cmd.exe`), kind: ShellCmd}, nil
	}
	for _, candidate := range []struct {
		name string
		kind ShellKind
	}{
		{"sh.exe", ShellSh},
		{"busybox.exe", ShellBusybox},
	} {
		for _, dir := range b.pathDirs {
			exe := filepath.Join(dir, candidate.name)
			if store.Exists(exe) {
				return &Shell{exe: exe, kind: candidate.kind}, nil
			}
		}
	}
	return nil, fmt.Errorf("stage %s: its build commands run in sh, which none of the recipe's sdk or base images provides; add busybox to \"sdk\"", m.Name)
}

func containsFold(list []string, item string) bool {
	for _, x := range list {
		if strings.EqualFold(x, item) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Work directory management
// ---------------------------------------------------------------------------

type Work struct {
	dir   string
	stamp string
	taken []string
}

const stateHeader = "quasidock work 1 "

func wantedWork(r *recipe.Recipe, projects *Snapshots) bool {
	for _, m := range r.Stages {
		if keepsWork(m, projects) {
			return true
		}
	}
	return false
}

func keepsWork(m recipe.Stage, projects *Snapshots) bool {
	if len(m.Build) == 0 || m.Vendor != nil || m.Shell == recipe.ShellMSYS2 {
		return false
	}
	for i := range m.Sources {
		if projects.Get(m.Name, i) != nil {
			return true
		}
	}
	return false
}

func initWork(ctx *context.Context, r *recipe.Recipe, bytesRead []byte, recipePath, source string, projects *Snapshots) (*Work, error) {
	h := sha256.New()
	h.Write([]byte(strings.ToLower(source)))
	h.Write([]byte("\n"))
	h.Write([]byte(strings.ToLower(r.ID)))
	key := hex.EncodeToString(h.Sum(nil))

	stamp, err := inputHash(ctx, r, bytesRead, recipePath, projects, false)
	if err != nil {
		return nil, err
	}
	return &Work{
		dir:   ctx.Store.Path("cache", "work", key[:16]),
		stamp: stamp,
	}, nil
}

func (w *Work) drop() error {
	if store.Exists(w.dir) {
		return os.RemoveAll(w.dir)
	}
	return nil
}

func (w *Work) take(ctx *context.Context, root string, t *tree.Tree, m recipe.Stage) error {
	kept := filepath.Join(w.dir, m.Name)
	statePath := kept + ".state"
	dest := filepath.Join(root, "src", m.Name)

	var previous []string
	needAfresh := true

	if store.Exists(kept) {
		if stateData, err := os.ReadFile(statePath); err == nil {
			lines := strings.Split(string(stateData), "\n")
			if len(lines) > 0 && strings.HasPrefix(lines[0], stateHeader) && strings.TrimSpace(lines[0][len(stateHeader):]) == w.stamp {
				for _, line := range lines[1:] {
					line = strings.TrimSpace(line)
					if line != "" {
						previous = append(previous, line)
					}
				}
				if err := store.RenameRetrying(kept, dest, 5000); err == nil {
					needAfresh = false
				}
			}
		}
	}

	if needAfresh {
		previous = nil
		_ = os.RemoveAll(kept)
	}

	w.taken = append(w.taken, m.Name)
	_ = os.MkdirAll(dest, 0755)

	synced, err := t.SyncFiles(dest, previous)
	if err != nil {
		return fmt.Errorf("module %s: bringing its sources up to date in %s: %w", m.Name, dest, err)
	}

	var out strings.Builder
	fmt.Fprintf(&out, "%s%s\n", stateHeader, w.stamp)
	for _, f := range synced.Files {
		out.WriteString(f)
		out.WriteString("\n")
	}
	_ = os.MkdirAll(w.dir, 0755)
	_ = os.WriteFile(statePath, []byte(out.String()), 0644)
	return nil
}

func (w *Work) put(root, module string) error {
	here := filepath.Join(root, "src", module)
	kept := filepath.Join(w.dir, module)
	_ = os.MkdirAll(w.dir, 0755)
	return store.RenameRetrying(here, kept, 5000)
}

type resolvedSecret struct {
	id     string
	target string
	env    string
	data   []byte
}

func resolveStageSecrets(m recipe.Stage, available map[string][]byte, lookup func(id string) ([]byte, bool, error)) ([]resolvedSecret, error) {
	if len(m.Secrets) == 0 {
		return nil, nil
	}
	var out []resolvedSecret
	for _, sec := range m.Secrets {
		data, ok := available[sec.ID]
		if !ok && lookup != nil {
			fetched, found, err := lookup(sec.ID)
			if err != nil {
				return nil, fmt.Errorf("fetching secret %q: %w", sec.ID, err)
			}
			if found {
				data = fetched
				ok = true
				if available != nil {
					available[sec.ID] = fetched
				}
			}
		}
		if !ok {
			if sec.Required {
				return nil, fmt.Errorf("required secret %q was not provided (use --secret id=%s,...)", sec.ID, sec.ID)
			}
			continue
		}
		out = append(out, resolvedSecret{
			id:     sec.ID,
			target: sec.Target,
			env:    sec.Env,
			data:   data,
		})
	}
	return out, nil
}
